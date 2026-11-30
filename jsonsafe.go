package rudderstackai

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"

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

var errUnencodable = errors.New("rudderstackai: a value could not be encoded as JSON; it was dropped")

func jsonSafe(v any) (any, bool) {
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
			c, ok := jsonSafe(e)
			if !ok {
				return nil, false
			}
			out[k] = c
		}
		return out, true
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			c, ok := jsonSafe(e)
			if !ok {
				return nil, false
			}
			out[n] = c
		}
		return out, true
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for n, e := range x {
			c, ok := jsonSafe(e)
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
func appValueMap(m map[string]any) map[string]any {
	return appValueMapFrom(m, m)
}

func appValueMapFrom(m, root map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	if root == nil {
		root = m
	}
	return appValueMapRoots(m, contextRoots(m, root, nil))
}

type appRoots map[string]map[string]any

func contextRoots(m, root map[string]any, inherited appRoots) appRoots {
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
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	w := &walk{path: map[visit]bool{}}
	for k, v := range m {
		root := roots[k]
		if root == nil {
			root = m
		}
		key, _ := w.enter(reflect.ValueOf(root))
		if c, keep := w.appValue(v); keep {
			out[k] = c
		}
		w.leave(key)
	}
	return out
}

func (w *walk) appValue(v any) (any, bool) {
	switch v.(type) {
	case map[string]any, []any, []map[string]any, []string:
	default:
		return v, true
	}
	key, ok := w.enter(reflect.ValueOf(v))
	if !ok {
		return nil, false
	}
	defer w.leave(key)
	switch x := v.(type) {
	case []string:
		return slices.Clone(x), true
	case map[string]any:
		if x == nil {
			return x, true
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			if c, keep := w.appValue(e); keep {
				out[k] = c
			}
		}
		return out, true
	case []any:
		if x == nil {
			return x, true
		}
		out := make([]any, 0, len(x))
		for _, e := range x {
			if c, keep := w.appValue(e); keep {
				out = append(out, c)
			}
		}
		return out, true
	case []map[string]any:
		if x == nil {
			return x, true
		}
		out := make([]map[string]any, 0, len(x))
		for _, e := range x {
			if c, keep := w.appValue(e); keep {
				out = append(out, c.(map[string]any))
			}
		}
		return out, true
	}
	return v, true
}
