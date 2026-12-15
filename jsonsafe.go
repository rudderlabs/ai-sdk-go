package rudderstackai

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

// jsonSafeMap returns a deep copy of m that the RudderStack client encodes without running any
// code of yours: analytics-go encodes on its own goroutine, where a panicking MarshalJSON would
// end the process, and a map shared with your code could change under it. Plain JSON values are
// copied; anything else (a struct, a type with MarshalJSON) is encoded now. A value that fails
// or panics while encoding is dropped and reported.
func jsonSafeMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if c, ok := jsonSafe(v); ok {
			out[k] = c
		} else {
			report(KindUserCallback, "MarshalJSON", errUnencodable)
		}
	}
	return out
}

// jsonSafeProperties is jsonSafeMap with ai_user_action's action_details checked per key, so
// one unencodable detail does not take the others with it.
func jsonSafeProperties(event string, p map[string]any) map[string]any {
	details, ok := p["action_details"].(map[string]any)
	if event != "ai_user_action" || !ok {
		return jsonSafeMap(p)
	}
	rest := maps.Clone(p)
	delete(rest, "action_details")
	out := jsonSafeMap(rest)
	if details = jsonSafeMap(details); len(details) > 0 {
		out["action_details"] = details
	}
	return out
}

var errUnencodable = errors.New("rudderstackai: a value could not be encoded as JSON; it was dropped")

func jsonSafe(v any) (any, bool) { return jsonSafeAt(v, 0) }

// jsonSafeAt encodes what lies past maxWalkDepth instead of copying it: a map an app serializer
// made cyclic while encoding fails there as a cycle, rather than recursing until the stack runs out.
func jsonSafeAt(v any, depth int) (any, bool) {
	if depth >= maxWalkDepth {
		return encodeNow(v)
	}
	switch x := v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return x, true
	case json.Number:
		return encodeNow(x) // an invalid literal fails to encode, and the client would log the message
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return x, !math.IsNaN(float64(x)) && !math.IsInf(float64(x), 0)
	case []string:
		return slices.Clone(x), true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			c, ok := jsonSafeAt(e, depth+1)
			if !ok {
				return nil, false
			}
			out[k] = c
		}
		return out, true
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			c, ok := jsonSafeAt(e, depth+1)
			if !ok {
				return nil, false
			}
			out[n] = c
		}
		return out, true
	case []map[string]any:
		if depth+1 >= maxWalkDepth {
			return encodeNow(x)
		}
		out := make([]map[string]any, len(x))
		for n, e := range x {
			c, ok := jsonSafeAt(e, depth+1)
			if !ok {
				return nil, false
			}
			out[n] = c.(map[string]any)
		}
		return out, true
	}
	return encodeNow(v)
}

// encodeNow encodes v, containing a panic; ok is false when it fails.
func encodeNow(v any) (out any, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	b, err := compactJSON(v)
	if err != nil || !json.Valid(b) {
		return nil, false
	}
	return json.RawMessage(b), true
}

func init() {
	hook.Tracing.AppValueMap = appValueMapFrom
}

// appValueMap keeps the source root on the path before callers merge or filter its keys.
// Containers are copied only on the path to a cut edge; callers that mutate must copy first.
func appValueMap(m map[string]any) map[string]any {
	return appValueMapFrom(m, m)
}

func appValueMapFrom(m, root map[string]any) map[string]any {
	if root == nil {
		root = m
	}
	return appValueMapWalk(m, root, nil, false)
}

type appRoots map[string]map[string]any

func contextRoots(m, root map[string]any, inherited appRoots) appRoots {
	if len(m) == 0 {
		return nil
	}
	out := make(appRoots, len(m))
	for k := range m {
		out[k] = root
		if supplied := inherited[k]; supplied != nil {
			out[k] = supplied
		}
	}
	return out
}

func appValueMapRoots(m map[string]any, roots appRoots) map[string]any {
	return appValueMapWalk(m, m, roots, false)
}

// appValueMapWalk reaches at most maxWalkNodes values of m, counted at each place, so a graph of
// shared references costs what its JSON would; values past that are left out like a cut edge.
func appValueMapWalk(m, root map[string]any, roots appRoots, spanContent bool) map[string]any {
	if len(m) == 0 {
		return m
	}
	var out map[string]any
	w := appWalk{left: maxWalkNodes, spanContent: spanContent}
	for k, v := range m {
		var c any
		var keep, changed bool
		switch v.(type) {
		case map[string]any, []any, []map[string]any, []string:
			if w.left == 0 {
				changed = true // past the bound, left out unwalked
				break
			}
			if w.path == nil {
				w.path, w.clean = map[visit]bool{}, map[appVisit]int{}
			}
			source := roots[k]
			if source == nil {
				source = root
			}
			key, _ := w.enter(reflect.ValueOf(source))
			w.root = key
			c, keep, changed = w.appValue(v)
			w.leave(key)
		default:
			c, keep, changed = w.appValue(v)
		}
		if changed {
			if out == nil {
				out = maps.Clone(m)
			}
			if keep {
				out[k] = c
			} else {
				delete(out, k)
			}
		}
	}
	if out == nil {
		return m
	}
	w.cutAppPayload(out, m)
	return out
}

// Only fully traversed, unchanged subtrees are memoized, within this invocation, with the values
// they counted. Root and depth keep supplying-root provenance and the depth limit in the cache key.
// A clean subtree cannot reach another ancestor on its path without itself containing a cycle.
type appVisit struct {
	container visit
	root      visit
	depth     int
}

type appWalk struct {
	walk
	root        visit
	clean       map[appVisit]int
	left        int // values the walk may still reach
	spanContent bool
}

func (w *appWalk) cutAppPayload(out, original map[string]any) {
	if !w.spanContent {
		return
	}
	// Capture classifies the entries kept; only markers this walk cut are lost to it.
	cut := func(k string) bool {
		_, had := original[k]
		_, kept := out[k]
		return had && !kept
	}
	media, blob := false, false
	for k, e := range original {
		if cut(k) {
			m, b := markers(k, reflect.ValueOf(e))
			media, blob = media || m, blob || b
		}
	}
	w.cutPayload(out, media, blob)
	// A data: URI part whose type or uri was cut loses its URI and content; with both kept,
	// inlineFree turns it into a blob as before. An unknown type may encode as "uri".
	if kind, known := typeText(reflect.ValueOf(original["type"])); (kind == "uri" || !known) && (cut("type") || cut("uri")) {
		uri, known := typeText(reflect.ValueOf(original["uri"]))
		if !known || len(uri) >= 5 && strings.EqualFold(uri[:5], "data:") {
			delete(out, "uri")
			delete(out, "content")
		}
	}
}

// appValue reports whether an edge was cut in this subtree. Unchanged containers retain
// their identity so the capture resolver can reuse a shared container's serializers.
func (w *appWalk) appValue(v any) (value any, keep, changed bool) {
	if w.left == 0 {
		return nil, false, true
	}
	w.left--
	switch v.(type) {
	case map[string]any, []any, []map[string]any, []string:
	default:
		return v, true, false
	}
	key, ok := w.enter(reflect.ValueOf(v))
	if !ok {
		return nil, false, true
	}
	defer w.leave(key)
	memoKey := appVisit{key, w.root, w.depth}
	// A reuse costs what the first walk counted; one that does not fit is walked again, to cut.
	if n, ok := w.clean[memoKey]; ok && n <= w.left {
		w.left -= n
		return v, true, false
	}
	left := w.left
	defer func() {
		if !changed && key.ptr != nil {
			w.clean[memoKey] = left - w.left
		}
	}()
	switch x := v.(type) {
	case map[string]any:
		var out map[string]any
		for k, e := range x {
			c, keep, changed := w.appValue(e)
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(x)
			}
			if keep {
				out[k] = c
			} else {
				delete(out, k)
			}
		}
		if out != nil {
			w.cutAppPayload(out, x)
			return out, true, true
		}
	case []any:
		var out []any
		for n, e := range x {
			if w.left == 0 { // the rest is past the bound
				if out == nil {
					out = append(make([]any, 0, n), x[:n]...)
				}
				break
			}
			c, keep, changed := w.appValue(e)
			if changed && out == nil {
				// Each kept element costs at least one value.
				out = make([]any, n, min(len(x), n+1+w.left))
				copy(out, x[:n])
			}
			if out != nil && keep {
				out = append(out, c)
			}
		}
		if out != nil {
			return out, true, true
		}
	case []map[string]any:
		var out []map[string]any
		for n, e := range x {
			if w.left == 0 { // the rest is past the bound
				if out == nil {
					out = append(make([]map[string]any, 0, n), x[:n]...)
				}
				break
			}
			c, keep, changed := w.appValue(e)
			if changed && out == nil {
				// Each kept element costs at least one value.
				out = make([]map[string]any, n, min(len(x), n+1+w.left))
				copy(out, x[:n])
			}
			if out != nil && keep {
				out = append(out, c.(map[string]any))
			}
		}
		if out != nil {
			return out, true, true
		}
	}
	return v, true, false
}
