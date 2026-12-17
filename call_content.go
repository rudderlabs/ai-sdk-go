package rudderstackai

import (
	"bytes"
	"cmp"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"
)

// Per-call content uses OpenTelemetry GenAI shapes for inputs, output text and tool calls.
// It requires both WithLLMCallEvents and content capture.

// GenAIPart is one part of a [GenAIMessage]: {"type": "text", "content": "..."}, a "tool_call"
// (id, name, arguments), a "tool_call_response" (id, response), a "uri" (modality, uri,
// mime_type), a "blob" (modality, mime_type; never the bytes) or any other type name.
type GenAIPart map[string]any

// GenAIMessage is one message in the OpenTelemetry GenAI gen_ai.input.messages shape.
type GenAIMessage struct {
	// Role is system, user, assistant or tool.
	Role  string      `json:"role"`
	Parts []GenAIPart `json:"parts"`
}

// GenAIToolCall is a tool call the model requested. ID is the provider's tool-call ID, the
// call's tool_call_id; "" sends none. Arguments is any JSON value; a string that is valid JSON
// is parsed. Nil sends no arguments.
type GenAIToolCall struct {
	Name      string `json:"name"`
	ID        string `json:"id,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
}

// callContent is masked per-call content, ready for the event. Values are generic JSON.
type callContent struct {
	inputMessages []any
	// inputTruncated: strings were shortened before masking; fitProperties adds more.
	inputTruncated  bool
	outputText      string
	hasOutputText   bool
	outputToolCalls []any
}

// parseToolArguments parses a JSON-encoded string; anything else is returned as is.
func parseToolArguments(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	var out any
	if json.Unmarshal([]byte(s), &out) != nil {
		return v
	}
	return out
}

// cutCodePoints cuts s to at most limit code points.
func cutCodePoints(s string, limit int) string {
	if len(s) <= limit { // a string of max bytes has at most limit code points
		return s
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	n := 0
	for i := range s {
		if n == limit {
			return s[:i]
		}
		n++
	}
	return s
}

// capStrings shortens every string longer than the masking cap, so masking never withholds a
// long message; hit reports a cut.
func capStrings(v any, hit *bool) any {
	switch x := v.(type) {
	case string:
		c := cutCodePoints(x, maxMaskedCodePoints)
		if len(c) != len(x) {
			*hit = true
		}
		return c
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			out[n] = capStrings(e, hit)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = capStrings(e, hit)
		}
		return out
	}
	return v
}

// maskValue sends every nested string through the redaction path (built-ins, then the hook). A
// withheld string drops the whole value: ok is false.
func maskValue(v any) (any, bool) {
	if cfg().emitSpans {
		v = stripBinary(v)
	}
	return maskPlainValue(v)
}

func maskPlainValue(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		return redactText(x)
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			m, ok := maskPlainValue(e)
			if !ok {
				return nil, false
			}
			out[n] = m
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			m, ok := maskPlainValue(x[k])
			if !ok {
				return nil, false
			}
			out[k] = m
		}
		return out, true
	}
	return v, true
}

// inlineFree makes a part carry no inline bytes: a blob loses its content, and a data: URI
// (any case) becomes a blob with the part's mime_type, else the URI's media type.
func inlineFree(part map[string]any) map[string]any {
	switch part["type"] {
	case "blob", "image-data", "file-data":
		delete(part, "content")
	case "uri":
		uri, _ := part["uri"].(string)
		if len(uri) >= 5 && strings.EqualFold(uri[:5], "data:") {
			delete(part, "uri")
			part["type"] = "blob"
			delete(part, "content")
			if m, _ := part["mime_type"].(string); m == "" {
				delete(part, "mime_type")
				if m := dataURIMime(uri); m != "" {
					part["mime_type"] = m
				}
			}
		}
	}
	return part
}

// dataURIMime is the media type of a data: URI (data:image/png;base64,...), when it names one.
func dataURIMime(uri string) string {
	rest := uri[5:]
	if end := strings.IndexAny(rest, ";,"); end >= 0 {
		return rest[:end]
	}
	return rest
}

var (
	dataURIPrefix = regexp.MustCompile(`(?i)^data:([a-z0-9!#$&^_.+-]+/[a-z0-9!#$&^_.+-]+)?(;[^,]*)?,`)
	payloadKeys   = map[string]bool{"data": true, "bytes": true, "base64": true, "b64_json": true}
	mediaKeys     = map[string]bool{"mime_type": true, "mimeType": true, "media_type": true, "mediaType": true, "source_type": true}
	mediaTypes    = map[string]bool{"image": true, "audio": true, "video": true, "document": true, "file": true, "media": true, "blob": true, "image-data": true, "file-data": true, "input_audio": true, "input_image": true, "input_file": true}
)

func isByte(v any) bool {
	var f float64
	switch n := v.(type) {
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case float64:
		f = n
	case json.Number:
		f, _ = n.Float64()
	default:
		return false
	}
	return f >= 0 && f <= 255 && f == math.Trunc(f)
}

// isBytes: a native byte slice, a {"0": 1, "1": 2} byte object or a {"type": "Buffer", "data": [...]}.
func isBytes(v any) bool {
	switch x := v.(type) {
	case []byte:
		return true
	case map[string]any:
		if x["type"] == "Buffer" {
			if data, ok := x["data"].([]any); ok {
				for _, b := range data {
					if !isByte(b) {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

// maxWalkDepth is the nesting a walk follows before it drops the value: a backstop for cycles
// that cycle detection cannot see.
const maxWalkDepth = 64

// maxWalkNodes is the values one captured value keeps, counted depth first at each place a value
// is reached: a shared value counts every time, so a graph costs what its JSON would. A var so
// tests can lower it.
var maxWalkNodes = 100_000

// maxWholeValues is the JSON values a whole-value pass (a size) reads as main does; past it the
// pass reads each shared container once.
var maxWholeValues = 64 * maxWalkNodes // a var so tests can lower it

// visit is a container's identity. ptr holds the container, so a key kept past the walk (a
// report's memo, which seeds rule properties) can never match a later object at a freed address.
type visit struct {
	ptr unsafe.Pointer
	typ reflect.Type
	n   int
}

// walk is one traversal of a value: the containers on the current path (to drop a cycle) and the
// depth reached.
type walk struct {
	path           map[visit]bool
	depth          int
	omitted        bool
	legacy         bool
	resolve        bool
	preserve       bool
	serializers    bool
	usedSerializer bool
	incomplete     bool
	memo           map[visit]any

	propertySeedHits  int
	propertyOmissions map[string]bool

	// Pairing an observed MCP handler result with what was written: a handler value with
	// nothing delivered behind it is withheld, within the node budget (nodes counts here).
	pairing bool
	// The pairing stopped early (budget, depth), so an object no seed places is left out.
	unplaced bool
	// The delivered keys a paired handler map did not hold, which no rule deletion removes.
	added map[visit]map[string]bool
	// Work that only runs for an accepted MCP rule. Nil means there is no deferral.
	afterPairing []func()

	budget bool // the walk keeps at most maxWalkNodes values of each captured value
	fields bool // the root map holds separate captured values, each with its own budget
	nodes  int  // values counted in the current captured value; its root counts itself
	cuts   int  // times the budget stopped a loop
	// Containers open when the budget cut: never memoised, so another captured value of the
	// report reads them again within its own budget.
	cutOpen map[visit]bool
	// A serializer's output the budget cut, reused without running the serializer again.
	dumped map[visit]serializerOutput
	// Resolve records where a container left values out and each struct's field order, which a
	// budgeted copy follows and counts.
	layouts map[unsafe.Pointer]*layout
	// Each resolved container is copied once per depth and the copy reused where it appears.
	copies map[copyKey]copied
	// The layouts of the copies a report keeps, for the captures its memo seeds.
	copiedLayouts map[unsafe.Pointer]*layout
	// visits counts the values an unbudgeted walk reached and memoHits the shared ones it reused:
	// with none reused, visits bound every count of the resolved tree.
	visits, memoHits int
	// rejected reports to the parent that a value was left out because encoding/json rejects it,
	// so the original value's encoding fails. written retains a leaf resolution left out;
	// its parent carries the original value to the lazy size fallback in its layout.
	rejected  bool
	written   *reflect.Value
	rawMemo   map[copyKey]copied // decoded RawMessages per depth, separate from rule seeds
	leafSizes map[visit]int      // original leaf encodings, memoised where the leaf has an identity
	// decoded is > 0 inside JSON the SDK decoded (serializer output, raw JSON): fresh objects no
	// app value is, so they are never memoised as seeds.
	decoded int
	// A copy counts the values its resolve left out once each, where it first reaches them.
	countsLeftOut bool
	leftOut       map[unsafe.Pointer]bool
	layoutsOn     bool                         // resolve records layouts; a report's copy keeps them in copiedLayouts
	orders        map[unsafe.Pointer]*mapOrder // a copy orders each resolved map with a layout once
}

// mapEntry is a map entry under its JSON name; a left-out one has no value.
type mapEntry struct {
	name  string
	value reflect.Value
}

// mapOrder is a resolved map's entries in walk order. A reference that counts the left-out
// entries walks all; the others walk kept, so they cost the entries the map holds.
type mapOrder struct {
	all, kept []mapEntry
	dropped   int // keys with no JSON name
}

// layout is what a resolved container no longer shows but a copy of it must still count: its
// entries in walk order with the ones left out, keys left out before any order, and the list
// positions where items were left out.
type layout struct {
	names     []string
	lead      int
	skips     []int
	original  reflect.Value // unusual map keys: lazy encoding of the original map
	orderOnly bool          // a struct's static field order: names it lacks were never values
	index     map[string]int
	rejected  bool                     // it held a value encoding/json rejects: the original encoding fails
	refused   []string                 // the entries whose own value encoding/json rejects
	written   map[string]reflect.Value // original entries resolution left out
	items     []writtenItem            // original list items resolution left out
}

type writtenItem struct {
	at          int
	value       reflect.Value
	placeholder bool // resolution kept null at this position
}

func (lay *layout) writtenSizes() map[string]reflect.Value {
	if lay == nil {
		return nil
	}
	return lay.written
}

// fieldOrder is a struct type's JSON field names in declaration order, shared by every value of
// the type that leaves nothing out.
var fieldOrder sync.Map // reflect.Type -> *layout

func structOrder(t reflect.Type) *layout {
	if lay, ok := fieldOrder.Load(t); ok {
		return lay.(*layout)
	}
	fields := cachedJSONFields(t)
	names := make([]string, len(fields))
	for n, f := range fields {
		names[n] = f.name
	}
	index := make(map[string]int, len(names))
	for n, name := range names {
		index[name] = n
	}
	lay, _ := fieldOrder.LoadOrStore(t, &layout{names: names, orderOnly: true, index: index})
	return lay.(*layout)
}

// position is a name's place in a struct's field order; names it lacks go last.
func (lay *layout) position(name string) int {
	if n, ok := lay.index[name]; ok {
		return n
	}
	return len(lay.names)
}

// keepLayout records a layout where this walk keeps it: resolve in layouts, a report's copy in
// copiedLayouts.
func (w *walk) keepLayout(container any, lay *layout) {
	if w.resolve {
		w.setLayout(container, lay)
		return
	}
	if w.copiedLayouts == nil {
		w.copiedLayouts = map[unsafe.Pointer]*layout{}
	}
	if lay.original.IsValid() || len(lay.written) > 0 || len(lay.items) > 0 {
		lay = &layout{names: lay.names, lead: lay.lead, skips: lay.skips, orderOnly: lay.orderOnly, index: lay.index}
	}
	w.copiedLayouts[reflect.ValueOf(container).UnsafePointer()] = lay
}

// setLayout records a resolved container's layout, allocating the table on first use.
func (w *walk) setLayout(container any, lay *layout) {
	if w.layouts == nil {
		w.layouts = map[unsafe.Pointer]*layout{}
	}
	w.layouts[reflect.ValueOf(container).UnsafePointer()] = lay
}

type serializerOutput struct {
	decoded any
	raw     []byte
}

type copyKey struct {
	visit
	depth int
}

// take counts one more value; false once the budget is spent, so the walk stops and leaves the
// rest out like values past the depth cap.
func (w *walk) take() bool {
	if !w.budget {
		w.visits++
		return true
	}
	if w.nodes >= maxWalkNodes-1 {
		w.cuts++
		if w.cutOpen == nil {
			w.cutOpen = map[visit]bool{}
		}
		for key := range w.path {
			w.cutOpen[key] = true
		}
		return false
	}
	w.nodes++
	return true
}

// newRoot starts the budget of another captured value of the same walk.
func (w *walk) newRoot() {
	w.nodes = 0
	clear(w.cutOpen)
	clear(w.leftOut)
}

// enter marks a pointer, map or slice as on the path; false when it is already there (a cycle) or
// the walk is too deep. Every true must be followed by leave.
func (w *walk) enter(rv reflect.Value) (visit, bool) {
	if w.depth >= maxWalkDepth {
		return visit{}, false
	}
	var key visit
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if rv.IsNil() || (rv.Kind() == reflect.Slice && rv.Len() == 0) {
			w.depth++
			return key, true
		}
		key = visit{rv.UnsafePointer(), rv.Type(), 0}
		if rv.Kind() == reflect.Slice {
			key.n = rv.Len()
		}
		if w.path[key] {
			return key, false
		}
		w.path[key] = true
	}
	w.depth++
	return key, true
}

func (w *walk) leave(key visit) {
	w.depth--
	if key.ptr != nil {
		delete(w.path, key)
	}
}

// stripBinary removes inline binary from any value: byte arrays are deleted (from their object or
// array), a data: URI string becomes data:<media type>, and an object that looks like media (a
// mime_type, mimeType, media_type, mediaType or source_type key, or a media type) loses its data,
// bytes, base64 and b64_json keys. Typed values (structs, map[string][]byte...) are walked to
// plain JSON values with byte slices dropped, so they are never encoded as base64. A cyclic or
// too deeply nested value is dropped (nil).
func stripBinary(v any) any {
	if !cfg().emitSpans {
		out, _ := (&walk{path: map[visit]bool{}, legacy: true}).strip(v)
		return out
	}
	out, _ := normalizeSpanValue(v)
	return out
}

func normalizeSpanValue(v any) (any, bool) {
	out, keep := (&walk{path: map[visit]bool{}}).strip(v)
	return out, keep && !isBytes(out)
}

// strip returns the stripped value; keep is false when the value is bytes or cannot be sent.
func (w *walk) strip(v any) (out any, keep bool) {
	switch x := v.(type) {
	case string:
		if m := dataURIPrefix.FindStringSubmatch(x); !w.resolve && m != nil {
			return "data:" + m[1], true
		}
		return x, true
	case nil, bool, int, int64, float64, json.Number:
		return v, true
	case []byte:
		if w.resolve {
			w.visits += len(x)
			return append([]byte(nil), x...), true
		}
		return nil, false
	}
	// Plain containers and typed values alike go through the reflective walk; it never panics.
	return w.typed(reflect.ValueOf(v))
}

// stripMap applies the media-object rules to an already generic map.
func stripMap(x map[string]any) map[string]any {
	media := false
	for k := range x {
		if mediaKeys[k] {
			media = true
		}
	}
	if t, ok := x["type"].(string); ok && mediaTypes[t] {
		media = true
	}
	if media {
		for k := range payloadKeys {
			delete(x, k)
		}
	}
	return x
}

var (
	rawMessageType = reflect.TypeFor[json.RawMessage]()
	jsonNumberType = reflect.TypeFor[json.Number]()
	textType       = reflect.TypeFor[encoding.TextMarshaler]()
	marshalerType  = reflect.TypeFor[json.Marshaler]()
)

// customTarget follows encoding/json's addressability and JSON-before-Text precedence.
func customTarget(rv reflect.Value) (reflect.Value, bool) {
	t := rv.Type()
	switch {
	case t.Kind() != reflect.Pointer && rv.CanAddr() && reflect.PointerTo(t).Implements(marshalerType):
		return rv.Addr(), true
	case t.Implements(marshalerType):
		return rv, true
	case t.Kind() != reflect.Pointer && rv.CanAddr() && reflect.PointerTo(t).Implements(textType):
		return rv.Addr(), true
	case t.Implements(textType):
		return rv, true
	}
	return reflect.Value{}, false
}

// captureReport holds detached content and the size measured before byte stripping; its memo keys
// hold the app objects they were captured from.
type captureSeed struct {
	original, captured any
	memo               map[visit]any
	layouts            map[unsafe.Pointer]*layout // the layouts of the copies in memo
	pairing            *walk
}

type omitRuleSeed struct{ value any }

// undelivered stands in for the delivered value of a handler value that has none. A seed that
// omits it is a withheld mark: it sends nothing, and a real pair replaces it.
type undelivered struct{}

// seedValue wraps only values that enter the memo, so scalars in a seeded list allocate nothing.
func seedValue(captured any, omit bool) any {
	if omit {
		return omitRuleSeed{captured}
	}
	return captured
}

type captureReport struct {
	value   any
	whole   any // the whole value, copied without a budget, for rule seeds; never sent
	size    int
	sizes   map[string]int
	memo    map[visit]any
	layouts map[unsafe.Pointer]*layout // the layouts of the copies in memo and whole
}

// The recursion guard contains only identities while app code is on the current stack. It
// never caches an output or receiver, and concurrent goroutines never wait on one another.
var captureActive = struct {
	sync.Mutex
	callers map[uint64]map[visit]int
	passes  map[uint64]int
}{callers: map[uint64]map[visit]int{}, passes: map[uint64]int{}}

func captureRunning() bool {
	id := callbackCaller()
	captureActive.Lock()
	defer captureActive.Unlock()
	return captureActive.passes[id] > 0
}

func captureValue(v any, seeds ...captureSeed) captureReport {
	return captureResolved(v, nil, seeds...)
}

// enterCapture marks a capture pass on this goroutine, so an app serializer it runs is refused
// pause and end like any callback.
func enterCapture() (leave func()) {
	id := callbackCaller()
	captureActive.Lock()
	captureActive.passes[id]++
	captureActive.Unlock()
	return func() {
		captureActive.Lock()
		captureActive.passes[id]--
		if captureActive.passes[id] == 0 {
			delete(captureActive.passes, id)
		}
		captureActive.Unlock()
	}
}

// captureEncoded is base's encoding of a report value that stores no content, such as an MCP
// result without a declared rule: one serializer run, for classification and size only.
func captureEncoded(v any) (b []byte, err error) {
	defer enterCapture()()
	defer func() {
		if r := recover(); r != nil {
			b, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return compactJSON(v)
}

// resolveCapture resolves v in one pass: each app serializer runs once and each container is
// memoised. budget bounds a walk whose output is only captured content; fields makes each value
// of the root map a captured value of its own.
func resolveCapture(v any, seeds []captureSeed, budget, fields bool) (any, *walk) {
	w := newCaptureWalk(seeds, budget, fields)
	resolved, _ := w.strip(v)
	return resolved, w
}

func newCaptureWalk(seeds []captureSeed, budget, fields bool) *walk {
	w := &walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, resolve: true, serializers: true, memo: map[visit]any{},
		budget: budget, fields: fields, layoutsOn: true}
	for _, seed := range seeds {
		for p, lay := range seed.layouts {
			if w.layouts == nil {
				w.layouts = make(map[unsafe.Pointer]*layout, len(seed.layouts))
			}
			w.layouts[p] = lay
		}
		w.seed(reflect.ValueOf(seed.original), seed.captured, 0)
		w.unplaced = w.unplaced || (seed.pairing != nil && seed.pairing.unplaced)
		if len(seed.memo) > 0 {
			w.usedSerializer = true
		}
		for key, value := range seed.memo {
			w.memo[key] = value
		}
	}
	return w
}

// contentWalk is a budgeted copy of resolved captured content, the only form a report sends.
func (w *walk) contentWalk() *walk {
	return &walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, preserve: true, budget: true, layouts: w.layouts, countsLeftOut: true}
}

// entry copies one value of a holder map as stripping the holder would: false when it is left out.
func (w *walk) entry(value any) (any, bool) {
	out, keep := w.strip(value)
	return out, keep && !w.isBytes(out)
}

// plain is whether a value is a scalar, which no app code can encode.
func plain(value any) bool {
	switch value.(type) {
	case nil, string, bool, int, int64, float64:
		return true
	}
	return false
}

// capturePropertiesWithOmissions captures custom event properties under one budget, in key order.
// Each property is stripped on its own; marked properties still count toward event size limits.
func capturePropertiesWithOmissions(p map[string]any, seeds ...captureSeed) (map[string]any, map[string]bool) {
	// Plain values run no app code and are copied as they are; the rest resolve in one pass.
	var typed, resolved map[string]any
	for k, value := range p {
		if !plain(value) {
			if typed == nil {
				typed = map[string]any{}
			}
			typed[k] = value
		}
	}
	var c *walk
	var omitted map[string]bool
	if typed != nil {
		defer enterCapture()()
		w := newCaptureWalk(seeds, true, false)
		if len(seeds) > 0 {
			w.propertyOmissions = make(map[string]bool)
		}
		r, _ := w.strip(typed)
		resolved, _ = r.(map[string]any)
		omitted = w.propertyOmissions
		if len(seeds) > 0 && w.memoHits > 0 {
			// A reused report copy loses the keys the rule deleted from the value it returned.
			// An omitted property is not sent: it keeps the size it counts with.
			d := &deletions{w: w, done: map[prunedPair]any{}}
			for _, seed := range seeds {
				if seed.pairing != nil && seed.pairing.added != nil {
					d.added = seed.pairing.added
				}
			}
			for _, k := range slices.Sorted(maps.Keys(resolved)) {
				if !omitted[k] {
					d.failed = false
					value, _ := d.prune(resolved[k], reflect.ValueOf(typed[k]), 0)
					if d.failed {
						omitted[k] = true
						clear(d.done)
					} else {
						resolved[k] = value
					}
				}
			}
		}
		c = w.contentWalk()
	} else {
		c = (&walk{}).contentWalk()
	}
	out := make(map[string]any, len(p))
	for _, k := range slices.Sorted(maps.Keys(p)) {
		if !c.take() {
			break
		}
		value, ok := p[k], true
		if _, isTyped := typed[k]; isTyped {
			value, ok = resolved[k] // one the capture left out still took its place in the budget
		}
		if !ok {
			continue
		}
		if v, keep := c.strip(value); keep {
			out[k] = v
		}
	}
	return out, omitted
}

// finishReasons is the span attribute the span summary reads. It is captured whole, as on main
// and as the Node.js SDK's summary reads it, since the summary is not content.
const finishReasons = "gen_ai.response.finish_reasons"

// captureAttributes captures span attributes in one pass, each its own captured value with its
// own budget.
func captureAttributes(p map[string]any) map[string]any {
	out := make(map[string]any, len(p))
	c := (&walk{}).contentWalk()
	copyOne := func(k string, value any) {
		c.newRoot()
		c.budget = k != finishReasons
		if v, keep := c.strip(value); keep {
			out[k] = v
		}
	}
	var typed map[string]any
	for k, value := range p {
		if plain(value) {
			copyOne(k, value)
			continue
		}
		if typed == nil {
			typed = map[string]any{}
		}
		typed[k] = value
	}
	if typed != nil {
		defer enterCapture()()
		r, w := resolveCapture(typed, nil, true, true)
		c.layouts = w.layouts
		m, _ := r.(map[string]any)
		for k, value := range m {
			copyOne(k, value)
		}
	}
	return out
}

// captureContent is the detached snapshot of a report that needs no sizes and seeds no later
// capture, such as span context.
func captureContent(v any) any {
	defer enterCapture()()
	resolved, w := resolveCapture(v, nil, true, false)
	out, _ := w.contentWalk().strip(resolved)
	return out
}

// captureFields is captureContent for a map whose values are separate captured values, such as
// call content: each has its own budget, so a large one cannot cut another.
func captureFields(v map[string]any) map[string]any {
	defer enterCapture()()
	r, w := resolveCapture(v, nil, true, true)
	return w.fieldsContent(r)
}

func (w *walk) fieldsContent(resolved any) map[string]any {
	m, _ := resolved.(map[string]any)
	out := make(map[string]any, len(m))
	c := w.contentWalk()
	for k, value := range m {
		c.newRoot()
		c.depth = holderDepth
		if v, keep := c.entry(value); keep {
			out[k] = v
		}
	}
	return out
}

// holderDepth is the depth a value of a holder map starts at: the map and the interface holding
// the value, as copying the whole holder counted them.
const holderDepth = 2

// consume reads the resolved tree synchronously, for base wire-shaped callback inputs. The
// report stores only the stripped snapshot; neither this tree nor its bytes survive the pass.
func captureResolved(v any, consume func(any), seeds ...captureSeed) captureReport {
	return captureResolvedWith(v, false, consume, seeds)
}

// captureValueFields is captureValue for a map whose values are separate captured values, such as
// a tool call's arguments and result.
func captureValueFields(v map[string]any) captureReport {
	return captureResolvedWith(v, true, nil, nil)
}

func captureResolvedWith(v any, fields bool, consume func(any), seeds []captureSeed) captureReport {
	defer enterCapture()()
	// Whole, as on main: sizes, status and rule seeds read all of it. The walk is memoised, so
	// linear in distinct containers; only the content copy below is budgeted.
	resolved, w := resolveCapture(v, seeds, false, false)
	if consume != nil {
		consume(resolved)
	}
	if fields {
		// The holder is the SDK's own map: no app value is it, so it seeds nothing.
		if key, ok := serializerIdentity(reflect.ValueOf(v)); ok {
			delete(w.memo, key)
		}
	}
	// Nothing was shared, so the walk's visits bound every count: when they fit, the sizes are
	// main's encodings without counting.
	z := wholeSizes{leaves: w, layouts: w.layouts, fits: w.memoHits == 0 && w.visits+1 <= maxWholeValues}
	sizes := map[string]int{}
	var size int
	if !w.usedSerializer && !w.incomplete {
		// The complete walk proved that no serializer can run. Measure the base JSON encoding,
		// preserving float32 precision, struct tags and encoding failures without another app call.
		size = z.original(v, resolved)
		// Main also encoded each value of a map root. A holder's fields are sized as their own values;
		// another map's only within the root's allowance, so app code its encodes reach runs as on main.
		if m, ok := v.(map[string]any); ok && (fields || z.within(resolved)) {
			r, _ := resolved.(map[string]any)
			for k, value := range m {
				sizes[k] = z.original(value, r[k])
			}
		}
	} else {
		size = z.resolved(v, resolved)
		if m, ok := resolved.(map[string]any); ok && fields {
			original, _ := v.(map[string]any)
			for k, value := range m {
				sizes[k] = z.resolved(original[k], value)
			}
		}
	}
	var out any
	if fields {
		out = w.fieldsContent(resolved)
	} else {
		out, _ = w.contentWalk().strip(resolved)
	}
	// One pass copies each memoised container once per depth and reuses the copy where it appears,
	// so the work is linear in distinct containers. The copies are whole: a later captured value
	// that reuses one keeps its own budget.
	shared := &walk{path: map[visit]bool{}, legacy: !cfg().emitSpans, preserve: true, layouts: w.layouts, layoutsOn: true,
		copies: map[copyKey]copied{}}
	memo := make(map[visit]any, len(w.memo))
	for key, value := range w.memo {
		memo[key], _ = shared.strip(value)
	}
	var whole any
	if consume != nil { // only an MCP result seeds rule properties from its whole copy
		whole, _ = shared.strip(resolved)
	}
	return captureReport{value: out, whole: whole, size: size, sizes: sizes, memo: memo, layouts: shared.copiedLayouts}
}

// wholeSizes measures sizes as main did, by encoding, while the measured value's JSON holds at most
// maxWholeValues values; past that, from the resolved tree with each shared container sized once,
// to the same bytes main's encoding has. Each measured value has its own allowance, so a report
// encodes at most its root and two fields' worth, or a map root and, within its allowance, its values.
type wholeSizes struct {
	leaves  *walk // lazy original leaf measurements shared by all sizes of this report
	fits    bool  // proven within the allowance without counting
	layouts map[unsafe.Pointer]*layout
	counts  map[visit]int
	sized   [2]map[visit]int // by path: resolved, original
}

// original is main's size of a value no serializer reached: its own encoding.
func (z *wholeSizes) original(original, resolved any) int {
	counted := resolved
	if resolved == nil && original != nil {
		// Resolution omitted the leaf, but its original work still counts toward this value's allowance.
		counted = rawJSON{original: reflect.ValueOf(original)}
	}
	if _, text := original.(string); text || z.within(counted) {
		return captureSize(original)
	}
	if resolved == nil {
		return z.leafSize(reflect.ValueOf(original))
	}
	return z.size(resolved, true)
}

// resolved is base's encoded size: serializer output counts as the bytes encoding/json wrote for
// it, HTML escapes included.
func (z *wholeSizes) resolved(original, resolved any) int {
	if _, ok := original.(string); ok {
		return captureSize(resolved)
	}
	if z.within(resolved) {
		if b, err := compactJSON(resolved); err == nil {
			return len(b)
		}
		return -1
	}
	return z.size(resolved, false)
}

func (z *wholeSizes) within(resolved any) bool {
	if z.fits {
		return true
	}
	if z.counts == nil {
		z.counts = map[visit]int{}
	}
	return z.count(resolved) <= maxWholeValues
}

// count is the values of a resolved tree's JSON, a shared container counted at each place,
// saturating past maxWholeValues.
func (z *wholeSizes) count(v any) int {
	switch x := v.(type) {
	case serialized:
		return max(1, len(x.raw)) // encoding writes every raw byte, even past the depth its copy keeps
	case rawJSON:
		return leafCount(x.original)
	case []byte:
		return max(1, len(x))
	case byteArray:
		return max(1, len(x)) // a [N]byte encodes as N numbers
	case map[string]any:
		key, ok := treeIdentity(x)
		if n, seen := z.counts[key]; ok && seen {
			return n
		}
		n := 1
		for _, e := range x {
			n = min(n+z.count(e), maxWholeValues+1)
		}
		if lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]; lay != nil {
			for _, value := range lay.written {
				n = min(n+leafCount(value), maxWholeValues+1)
			}
			for _, item := range lay.items {
				n = min(n+leafCount(item.value), maxWholeValues+1)
			}
		}
		if ok {
			z.counts[key] = n
		}
		return n
	case []any:
		key, ok := treeIdentity(x)
		if n, seen := z.counts[key]; ok && seen {
			return n
		}
		n := 1
		for _, e := range x {
			n = min(n+z.count(e), maxWholeValues+1)
		}
		if lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]; lay != nil {
			for _, value := range lay.written {
				n = min(n+leafCount(value), maxWholeValues+1)
			}
			for _, item := range lay.items {
				n = min(n+leafCount(item.value), maxWholeValues+1)
			}
		}
		if ok {
			z.counts[key] = n
		}
		return n
	}
	return 1
}

// size is the encoded size of a resolved tree, -1 when encoding/json fails, sizing each distinct
// container once: the resolved tree's own encoding, or with original the original value's, which
// the tree keeps what it needs for (byte arrays, raw JSON, values encoding/json rejects). Leaves
// and keys are encoded by encoding/json itself.
func (z *wholeSizes) size(v any, original bool) int {
	n, ok := z.measure(v, original)
	if !ok {
		return -1
	}
	return n
}

func (z *wholeSizes) measure(v any, original bool) (int, bool) {
	path := 0
	if original {
		path = 1
	}
	if z.sized[path] == nil {
		z.sized[path] = map[visit]int{}
	}
	sized := z.sized[path]
	remember := func(key visit, shared bool, n int) (int, bool) {
		if shared {
			sized[key] = n
		}
		return n, n >= 0
	}
	// rejected is whether the original encoding fails at this container.
	rejected := func(x any) bool {
		lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]
		return original && lay != nil && lay.rejected
	}
	var key visit
	var shared bool
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return len("null"), true
		}
		if key, shared = treeIdentity(x); shared {
			if n, seen := sized[key]; seen {
				return n, n >= 0
			}
		}
		if rejected(x) {
			return remember(key, shared, -1)
		}
		if original {
			if lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]; lay != nil && lay.original.IsValid() {
				return remember(key, shared, z.leafSize(lay.original))
			}
		}
		n := len("{}")
		for k, e := range x {
			if original {
				if _, replaced := z.layouts[reflect.ValueOf(x).UnsafePointer()].writtenSizes()[k]; replaced {
					continue
				}
			}
			b, err := compactJSON(k)
			m, ok := z.measure(e, original)
			if err != nil || !ok {
				return remember(key, shared, -1)
			}
			n = addSize(n, len(b)+len(":")+m)
		}
		entries := len(x)
		if original {
			for k, value := range z.layouts[reflect.ValueOf(x).UnsafePointer()].writtenSizes() {
				m := z.leafSize(value)
				if m < 0 {
					return remember(key, shared, -1)
				}
				b, err := compactJSON(k)
				if err != nil {
					return remember(key, shared, -1)
				}
				n = addSize(n, len(b)+len(":")+m)
				if _, present := x[k]; !present {
					entries++
				}
			}
		}
		if entries > 1 {
			n = addSize(n, entries-1) // commas
		}
		return remember(key, shared, n)
	case serialized:
		return len(x.raw), true // encoding/json writes the compact bytes it produced, as they are
	case rawJSON:
		if original {
			if x.quoted {
				b, err := compactJSON(x.original.Interface())
				if err != nil {
					return 0, false
				}
				quoted, err := compactJSON(string(b))
				return len(quoted), err == nil
			}
			n := z.leafSize(x.original)
			return n, n >= 0
		}
		return z.measure(x.value, false)
	case byteArray:
		if key, shared = treeIdentity(x); shared {
			if n, seen := sized[key]; seen {
				return n, n >= 0
			}
		}
		if !original {
			b, err := compactJSON(x)
			if err != nil {
				return remember(key, shared, -1)
			}
			return remember(key, shared, len(b))
		}
		// Original byte arrays are retained in rawJSON; this is the resolved base64 value.
		b, err := compactJSON(x)
		if err != nil {
			return remember(key, shared, -1)
		}
		return remember(key, shared, len(b))
	case []byte:
		if key, shared = treeIdentity(x); shared {
			if n, seen := sized[key]; seen {
				return n, n >= 0
			}
		}
		b, err := compactJSON(x)
		if err != nil {
			return remember(key, shared, -1)
		}
		return remember(key, shared, len(b))
	case []any:
		if x == nil {
			return len("null"), true
		}
		if key, shared = treeIdentity(x); shared {
			if n, seen := sized[key]; seen {
				return n, n >= 0
			}
		}
		if cap(x) > 0 && rejected(x) {
			return remember(key, shared, -1)
		}
		n := len("[]")
		var items []writtenItem
		if original && cap(x) > 0 {
			if lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]; lay != nil {
				items = lay.items
			}
		}
		itemAt := 0
		for at, e := range x {
			for itemAt < len(items) && (!items[itemAt].placeholder || items[itemAt].at < at) {
				itemAt++
			}
			var m int
			var ok bool
			if itemAt < len(items) && items[itemAt].at == at {
				m = z.leafSize(items[itemAt].value)
				ok = m >= 0
				itemAt++
			} else {
				m, ok = z.measure(e, original)
			}
			if !ok {
				return remember(key, shared, -1)
			}
			n = addSize(n, m)
		}
		entries := len(x)
		if original && cap(x) > 0 {
			if lay := z.layouts[reflect.ValueOf(x).UnsafePointer()]; lay != nil {
				for _, item := range lay.items {
					if item.placeholder {
						continue
					}
					m := z.leafSize(item.value)
					if m < 0 {
						return remember(key, shared, -1)
					}
					entries++
					n = addSize(n, m)
				}
			}
		}
		if entries > 1 {
			n = addSize(n, entries-1)
		}
		return remember(key, shared, n)
	}
	b, err := compactJSON(v)
	return len(b), err == nil
}

// resolvedObject is the resolved value as main read an MCP result, json.Unmarshal of its
// compactJSON into a map: by encoding while its JSON holds at most maxWholeValues values; past
// that, by decoding each shared container once, with leaves and keys round-tripped through
// encoding/json. Nil when it is not an object or cannot be encoded.
func resolvedObject(resolved any) map[string]any {
	var out map[string]any
	if (&wholeSizes{}).within(resolved) {
		b, _ := compactJSON(resolved)
		_ = json.Unmarshal(b, &out)
		return out
	}
	if v, ok := (jsonViews{}).view(resolved); ok {
		out, _ = v.(map[string]any)
	}
	return out
}

// jsonViews memoises the decoded form of each shared resolved container; a nil entry failed.
type jsonViews map[visit]*decodedView

type decodedView struct{ value any }

func (j jsonViews) view(v any) (any, bool) {
	switch x := v.(type) {
	case serialized:
		return j.container(x.raw, func() (any, bool) { return decodeJSON(x.raw) })
	case rawJSON:
		return j.view(x.value)
	case byteArray:
		return j.container(x, func() (any, bool) {
			b, err := compactJSON(x)
			if err != nil {
				return nil, false
			}
			return decodeJSON(b)
		})
	case []byte:
		return j.container(x, func() (any, bool) {
			b, err := compactJSON(x)
			if err != nil {
				return nil, false
			}
			return decodeJSON(b)
		})
	case map[string]any:
		if x == nil {
			return nil, true
		}
		return j.container(x, func() (any, bool) {
			out := make(map[string]any, len(x))
			for _, k := range slices.Sorted(maps.Keys(x)) { // encoding/json's order: a repeated name keeps the last
				name, ok := j.view(k)
				value, valid := j.view(x[k])
				if !ok || !valid {
					return nil, false
				}
				out[name.(string)] = value
			}
			return out, true
		})
	case []any:
		if x == nil {
			return nil, true
		}
		return j.container(x, func() (any, bool) {
			out := make([]any, len(x))
			for n, e := range x {
				value, ok := j.view(e)
				if !ok {
					return nil, false
				}
				out[n] = value
			}
			return out, true
		})
	}
	b, err := compactJSON(v)
	if err != nil {
		return nil, false
	}
	return decodeJSON(b)
}

// decodeJSON is json.Unmarshal into any. As for the whole result, a value it cannot represent (a
// number past float64) is left nil and the rest is kept.
func decodeJSON(b []byte) (any, bool) {
	var out any
	err := json.Unmarshal(b, &out)
	var typeErr *json.UnmarshalTypeError
	return out, err == nil || errors.As(err, &typeErr)
}

func (j jsonViews) container(x any, decode func() (any, bool)) (any, bool) {
	key, shared := treeIdentity(x)
	if shared {
		if d, seen := j[key]; seen {
			if d == nil {
				return nil, false
			}
			return d.value, true
		}
	}
	out, ok := decode()
	if shared {
		j[key] = nil
		if ok {
			j[key] = &decodedView{out}
		}
	}
	return out, ok
}

// addSize adds without overflowing: a shared graph can describe more bytes than an int holds.
func addSize(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// treeIdentity is a resolved container's identity: the same map, or the same slice of a
// backing array, appears at every place it is shared. An empty one keeps it while it owns an
// allocation (a non-nil map, a list with capacity), since its layout may hold every left-out
// value; zero-capacity slices may all share one address.
func treeIdentity(v any) (visit, bool) {
	rv := reflect.ValueOf(v)
	if (rv.Kind() == reflect.Map && rv.IsNil()) || (rv.Kind() == reflect.Slice && rv.Cap() == 0) {
		return visit{}, false
	}
	key := visit{ptr: rv.UnsafePointer(), typ: rv.Type()}
	if rv.Kind() == reflect.Slice {
		key.n = rv.Len()
	}
	return key, true
}

// serialized is a serializer's output inside a resolved tree: its decoded value, and the bytes
// encoding/json wrote for it, which only sizes read. Stripping unwraps it.
type serialized struct {
	value any
	raw   []byte
}

func (s serialized) MarshalJSON() ([]byte, error) { return s.raw, nil }

var serializedType = reflect.TypeFor[serialized]()

// byteArray is a [N]byte inside a resolved tree. It encodes as base64 like the []byte main's
// resolved tree held, while the original value's encoding, a JSON array of numbers, is what sizes
// read on the original path.
type byteArray []byte

// rawJSON keeps a leaf's resolved value and its original encoding input. Content and MCP
// decoding use only value; the bounded original-size fallback encodes original lazily.
type rawJSON struct {
	value    any
	original reflect.Value
	quoted   bool // resolved ,string content keeps main's HTML escaping
}

func (r rawJSON) MarshalJSON() ([]byte, error) { return compactJSON(r.value) }

var rawJSONType = reflect.TypeFor[rawJSON]()

// binaryItem is whether a list item is bytes, which a copy leaves out as main's did: a byte slice
// or array, or one resolve wrapped with its original ([N]byte, nil []byte), which main held as []byte.
func binaryItem(item reflect.Value) bool {
	if item.Type() == rawJSONType {
		item = reflect.ValueOf(item.Interface().(rawJSON).value)
	}
	return (item.Kind() == reflect.Slice || item.Kind() == reflect.Array) && item.Type().Elem().Kind() == reflect.Uint8
}

func captureSize(v any) int {
	if text, ok := v.(string); ok {
		return len(text)
	}
	if b, err := compactJSON(v); err == nil {
		return len(b)
	}
	return -1
}

// Seeds pair base-retained rule inputs with their report snapshots. They are inspected only
// during this pass, and are never added to retained capture state.
func (w *walk) seed(rv reflect.Value, captured any, depth int) {
	w.seedPair(rv, captured, depth, false)
}

// Each rule property is captured exactly as on main or left out if it reads a mispaired seed.
// With pairing on, it is also left out if it reads a value nothing was delivered for.
func (w *walk) seedPair(rv reflect.Value, captured any, depth int, omit bool) {
	if !rv.IsValid() {
		return
	}
	if w.pairing {
		if depth >= maxWalkDepth || w.spent() {
			w.unplaced = true
			return
		}
		w.nodes++
	}
	if depth >= maxWalkDepth {
		return
	}
	if _, none := captured.(undelivered); none && w.afterPairing != nil {
		w.afterPairing = append(w.afterPairing, func() { w.seedPair(rv, captured, depth, omit) })
		return
	}
	if target, custom := customTarget(rv); custom {
		w.usedSerializer = true
		if key, stable := serializerMemoIdentity(rv, target); stable && !w.claim(key, captured, omit) {
			return
		}
		if w.pairing {
			w.withholdUnder(rv, depth) // only its output was delivered, not what it holds
		}
		return
	}
	if rv.Kind() == reflect.Interface {
		if !rv.IsNil() {
			w.seedPair(rv.Elem(), captured, depth+1, omit)
		}
		return
	}
	if w.pairing && !sameShape(rv, captured) {
		captured = undelivered{} // delivered as a scalar or the other container: nothing to pair
		if w.afterPairing != nil {
			w.afterPairing = append(w.afterPairing, func() { w.seedPair(rv, captured, depth, omit) })
			return
		}
	}
	key, stable := serializerIdentity(rv)
	if _, none := captured.(undelivered); none && rv.Kind() == reflect.Slice && rv.Len() == 0 {
		return // empty lists share one address: a mark would withhold every empty list
	}
	if stable && !w.claim(key, captured, omit) {
		return
	}
	// With pairing on, what has no delivered counterpart is withheld with all it holds.
	absent := func(child reflect.Value) {
		if w.pairing {
			w.seedPair(child, undelivered{}, depth+1, omit)
		}
	}
	switch rv.Kind() {
	case reflect.Pointer:
		if !rv.IsNil() {
			w.seedPair(rv.Elem(), captured, depth+1, omit)
		}
	case reflect.Map:
		m, isMap := captured.(map[string]any)
		if !isMap && !w.pairing {
			return
		}
		var matched map[string]bool
		if stable && len(m) != 0 && rv.Len() != 0 {
			matched = make(map[string]bool)
		}
		for it := rv.MapRange(); it.Next(); {
			if w.spent() {
				if stable && len(matched) < len(m) {
					w.memo[key] = seedValue(captured, true)
				}
				return
			}
			// Only keys named without app code; a missing entry is never seeded as null.
			if name, ok := jsonKeyName(it.Key()); ok {
				if child, present := m[name]; present {
					if matched != nil {
						matched[name] = true
					}
					w.seedPair(it.Value(), child, depth+1, omit)
					continue
				}
			}
			absent(it.Value())
		}
		if stable && len(matched) < len(m) {
			// The captured keys this map does not hold: no deletion of the rule's removes them.
			if w.afterPairing != nil {
				w.afterPairing = append(w.afterPairing, func() { w.recordAdded(key, m, matched) })
			} else {
				w.recordAdded(key, m, matched)
			}
		}
	case reflect.Struct:
		m, isMap := captured.(map[string]any)
		if !isMap {
			if w.pairing {
				w.withholdUnder(rv, depth)
			}
			return
		}
		for _, f := range cachedJSONFields(rv.Type()) {
			if w.spent() {
				return
			}
			fv, ok := jsonFieldValue(rv, f)
			if child, present := m[f.name]; ok && (present || !w.pairing) {
				w.seedPair(fv, child, depth+1, omit)
			} else {
				absent(fv)
			}
		}
		if w.pairing {
			w.withholdNonJSONFields(rv, depth)
		}
	case reflect.Slice, reflect.Array:
		if w.pairing && plainItems(rv.Type().Elem()) {
			return // nothing in it has an identity to pair
		}
		list, _ := captured.([]any)
		paired := min(rv.Len(), len(list))
		firstSkipped, skipped := paired, 0
		if lay := w.layouts[reflect.ValueOf(list).UnsafePointer()]; lay != nil && len(lay.skips) > 0 {
			firstSkipped, skipped = lay.skips[0], len(lay.skips)
		}
		// A delivered list of another length pairs nothing by position.
		shifted := w.pairing && rv.Len() != len(list)+skipped
		for index := range rv.Len() {
			if w.spent() {
				return
			}
			switch {
			case index < paired && (index >= firstSkipped || !shifted):
				w.seedPair(rv.Index(index), list[index], depth+1, omit || index >= firstSkipped)
			case w.pairing:
				absent(rv.Index(index))
			default:
				return
			}
		}
	}
}

func (w *walk) recordAdded(key visit, captured map[string]any, matched map[string]bool) {
	if w.pairing {
		if len(captured) > maxWalkNodes-w.nodes {
			w.unplaced = true
			w.memo[key] = seedValue(captured, true)
			return
		}
		w.nodes += len(captured)
	}
	added := make(map[string]bool, len(captured)-len(matched))
	for name := range captured {
		if !matched[name] {
			added[name] = true
		}
	}
	if w.added == nil {
		w.added = map[visit]map[string]bool{}
	}
	w.added[key] = added
}

// spent is whether the pairing has used its node budget: what is left stays unplaced.
func (w *walk) spent() bool {
	if w.pairing && w.nodes >= maxWalkNodes {
		w.unplaced = true
		return true
	}
	return false
}

// sameShape is whether captured can be what was delivered for a handler value: an object for a
// map or struct, a list for a list. A value app code encodes pairs with any shape.
func sameShape(rv reflect.Value, captured any) bool {
	for range maxWalkDepth {
		if rv.Kind() != reflect.Pointer && rv.Kind() != reflect.Interface {
			break
		}
		if rv.IsNil() {
			return true
		}
		rv = rv.Elem()
		if _, custom := customTarget(rv); custom {
			return true
		}
	}
	switch rv.Kind() {
	case reflect.Map, reflect.Struct:
		_, object := captured.(map[string]any)
		return object
	case reflect.Slice, reflect.Array:
		_, list := captured.([]any)
		return list || plainItems(rv.Type().Elem())
	}
	return true
}

// withholdUnder marks what a value with an app serializer holds as having nothing delivered.
// Its fields, unexported ones too, are read by reflection alone, so no app code runs.
func (w *walk) withholdUnder(rv reflect.Value, depth int) {
	if w.afterPairing != nil {
		w.afterPairing = append(w.afterPairing, func() { w.withholdUnder(rv, depth) })
		return
	}
	for range maxWalkDepth {
		if rv.Kind() != reflect.Pointer && rv.Kind() != reflect.Interface {
			break
		}
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.Struct:
		if rv.Type() == reflect.TypeFor[time.Time]() {
			return // holds no app value
		}
		for index := range rv.NumField() {
			if w.spent() {
				return
			}
			w.seedPair(rv.Field(index), undelivered{}, depth+1, false)
		}
	case reflect.Map:
		for it := rv.MapRange(); it.Next(); {
			if w.spent() {
				return
			}
			w.seedPair(it.Value(), undelivered{}, depth+1, false)
		}
	case reflect.Slice, reflect.Array:
		if plainItems(rv.Type().Elem()) {
			return
		}
		for index := range rv.Len() {
			if w.spent() {
				return
			}
			w.seedPair(rv.Index(index), undelivered{}, depth+1, false)
		}
	}
}

func (w *walk) withholdNonJSONFields(rv reflect.Value, depth int) {
	if w.afterPairing != nil {
		w.afterPairing = append(w.afterPairing, func() { w.withholdNonJSONFields(rv, depth) })
		return
	}
	if depth >= maxWalkDepth {
		w.unplaced = true
		return
	}
	for index := range rv.NumField() {
		if w.spent() {
			return
		}
		w.nodes++
		field := rv.Type().Field(index)
		typ := field.Type
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		embedded := field.Anonymous && typ.Kind() == reflect.Struct
		tag := field.Tag.Get("json")
		if tag == "-" || (!field.IsExported() && !embedded) {
			w.seedPair(rv.Field(index), undelivered{}, depth+1, false)
		} else if embedded && tagName(tag) == "" {
			child := rv.Field(index)
			if child.Kind() == reflect.Pointer {
				child = child.Elem()
			}
			if child.IsValid() {
				w.withholdNonJSONFields(child, depth+1)
			}
		}
	}
}

// claim records the captured value a seeded one reuses; false when the walk stops here. The
// first seed wins, except that a withheld mark gives way to a pair.
func (w *walk) claim(key visit, captured any, omit bool) bool {
	_, none := captured.(undelivered)
	if prior, seen := w.memo[key]; seen {
		mark, _ := prior.(omitRuleSeed)
		if _, withheld := mark.value.(undelivered); none || !withheld {
			return false
		}
	}
	w.memo[key] = seedValue(captured, omit || none)
	return true
}

// plainItems is whether a list's items are scalars no app code encodes.
func plainItems(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.String, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		p := reflect.PointerTo(t)
		return !t.Implements(marshalerType) && !t.Implements(textType) && !p.Implements(marshalerType) && !p.Implements(textType)
	}
	return false
}

// deletions drops from a rule property's captured copy the keys the rule deleted from the value
// it returned. Only map keys and struct fields are read, so no app code runs. Copies are shared
// with the report: a changed one is cloned, and each copy is read once per live container.
type deletions struct {
	w       *walk // holds the layouts, which a clone keeps
	added   map[visit]map[string]bool
	done    map[prunedPair]any
	scanned int  // entries visited or copied across the pass
	failed  bool // the budget ran out before every deletion was seen
}

type prunedPair struct {
	copied unsafe.Pointer
	live   visit
}

func (d *deletions) scan(entries int) bool {
	if d.failed || entries > maxWalkNodes-d.scanned {
		d.failed = true
		return false
	}
	d.scanned += entries
	return true
}

func (d *deletions) prune(captured any, live reflect.Value, depth int) (out any, changed bool) {
	var at unsafe.Pointer
	switch c := captured.(type) {
	case map[string]any:
		at = reflect.ValueOf(c).UnsafePointer()
	case []any:
		at = reflect.ValueOf(c).UnsafePointer()
	}
	if at == nil || depth >= maxWalkDepth || d.failed {
		return captured, false
	}
	// App serializer output is not the value's own keys: it is kept as captured.
	var key visit
	for range maxWalkDepth {
		if !live.IsValid() {
			return captured, false
		}
		if _, custom := customTarget(live); custom {
			return captured, false
		}
		if id, stable := serializerIdentity(live); stable {
			key = id
		}
		if live.Kind() != reflect.Interface && live.Kind() != reflect.Pointer {
			break
		}
		if live.IsNil() {
			return captured, false
		}
		live = live.Elem()
	}
	pair := prunedPair{at, key}
	if key.ptr != nil {
		if pruned, seen := d.done[pair]; seen {
			if pruned == nil {
				return captured, false
			}
			return pruned, true
		}
		defer func() {
			d.done[pair] = nil
			if changed {
				d.done[pair] = out
			}
		}()
	}
	keep := func(clone any) {
		if lay := d.w.layouts[at]; lay != nil {
			d.w.setLayout(clone, lay) // the clone counts what its copy left out
		}
	}
	switch c := captured.(type) {
	case map[string]any:
		pruned := c
		set := func(name string, value any, present bool) {
			if !changed {
				if !d.scan(len(c)) {
					return
				}
				pruned, changed = maps.Clone(c), true
				keep(pruned)
			}
			if present {
				pruned[name] = value
			} else {
				delete(pruned, name)
			}
		}
		switch live.Kind() {
		case reflect.Map:
			keys := live.Type().Key()
			if keys.Kind() == reflect.String {
				if !d.scan(len(c)) {
					return captured, false
				}
				// One lookup per copied key: the live map may have grown without bound.
				holds := func(name string) reflect.Value {
					return live.MapIndex(reflect.ValueOf(name).Convert(keys))
				}
				for name, child := range c {
					if d.failed {
						return captured, false
					}
					if held := holds(name); held.IsValid() {
						if value, cut := d.prune(child, held, depth+1); cut {
							set(name, value, true)
						}
						continue
					}
					// A data: URI part's copy names the media type itself.
					inlined := name == "mime_type" && c["type"] == "blob" && holds("uri").IsValid()
					if !inlined && !d.added[key][name] {
						set(name, nil, false)
					}
				}
				break
			}
			if keys.Implements(textType) {
				return captured, false // app code names its keys
			}
			// Other keys are named by reading every entry, within the node budget.
			if !d.scan(live.Len()) {
				return captured, false
			}
			matched := make(map[string]bool)
			holdsURI := false
			for it := live.MapRange(); it.Next(); {
				if d.failed {
					return captured, false
				}
				name, named := heldName(it.Key())
				holdsURI = holdsURI || (named && name == "uri")
				if child, present := c[name]; named && present {
					matched[name] = true
					if value, cut := d.prune(child, it.Value(), depth+1); cut {
						set(name, value, true)
					}
				}
			}
			if len(matched) == len(c) {
				break
			}
			if !d.scan(len(c)) {
				return captured, false
			}
			for name := range c {
				if d.failed {
					return captured, false
				}
				inlined := name == "mime_type" && c["type"] == "blob" && holdsURI
				if !matched[name] && !inlined && !d.added[key][name] {
					set(name, nil, false)
				}
			}
		case reflect.Struct:
			fields := cachedJSONFields(live.Type())
			if !d.scan(len(fields)) {
				return captured, false
			}
			for _, f := range fields {
				if d.failed {
					return captured, false
				}
				if child, present := c[f.name]; present {
					if value, cut := d.prune(child, fieldAt(live, f.index), depth+1); cut {
						set(f.name, value, true)
					}
				}
			}
		}
		if d.failed {
			return captured, false
		}
		return pruned, changed
	case []any:
		if (live.Kind() != reflect.Slice && live.Kind() != reflect.Array) || live.Len() != len(c) || plainItems(live.Type().Elem()) {
			return captured, false
		}
		if lay := d.w.layouts[at]; lay != nil && len(lay.skips) > 0 {
			return captured, false // items were left out, so positions no longer match
		}
		if !d.scan(len(c)) {
			return captured, false
		}
		pruned := c
		for index, child := range c {
			if value, cut := d.prune(child, live.Index(index), depth+1); cut {
				if !changed {
					if !d.scan(len(c)) {
						return captured, false
					}
					pruned, changed = slices.Clone(c), true
					keep(pruned)
				}
				pruned[index] = value
			}
			if d.failed {
				return captured, false
			}
		}
		return pruned, changed
	}
	return captured, false
}

// heldName is the name a copy holds a live map's key under, for a key no app code names.
func heldName(k reflect.Value) (string, bool) {
	if name, ok := jsonKeyName(k); ok {
		return name, true
	}
	return mapKey(k)
}

func serializerIdentity(rv reflect.Value) (visit, bool) {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if rv.IsNil() {
			return visit{}, false
		}
		key := visit{ptr: rv.UnsafePointer(), typ: rv.Type()}
		if rv.Kind() == reflect.Slice {
			key.n = rv.Len()
		}
		return key, true
	}
	return visit{}, false
}

func (w *walk) lookupMemo(key visit) (any, bool) {
	value, seen := w.memo[key]
	if seen {
		w.memoHits++
		if seed, omit := value.(omitRuleSeed); omit {
			w.propertySeedHits++
			if _, none := seed.value.(undelivered); none {
				return nil, true
			}
			return seed.value, true
		}
	}
	return value, seen
}

type staticTextProbe struct{}

func (staticTextProbe) MarshalJSON() ([]byte, error) { return []byte(`"json"`), nil }
func (staticTextProbe) MarshalText() ([]byte, error) { return []byte("text"), nil }

// staticText is whether the running encoding/json encodes a field typed encoding.TextMarshaler
// with MarshalText even when its value has MarshalJSON: Go 1.26 does, Go 1.27's encoder uses the
// value's MarshalJSON.
var staticText = sync.OnceValue(func() bool {
	b, _ := json.Marshal(struct{ F encoding.TextMarshaler }{staticTextProbe{}})
	return string(b) == `{"F":"text"}`
})

// textByStaticType is whether encoding/json encodes target, an interface-typed value whose type
// has no MarshalJSON, with MarshalText although its value may have one.
func textByStaticType(target reflect.Value) bool {
	return target.Kind() == reflect.Interface && !target.Type().Implements(marshalerType) && staticText()
}

// jsonKeyName is encoding/json's name for a map key that needs no MarshalText call.
func jsonKeyName(k reflect.Value) (string, bool) {
	switch {
	case k.Kind() == reflect.String:
		return k.String(), true
	case k.Type().Implements(textType):
		return "", false
	case k.CanInt():
		return strconv.FormatInt(k.Int(), 10), true
	case k.CanUint():
		return strconv.FormatUint(k.Uint(), 10), true
	}
	return "", false
}

// Addressable pointer receivers have identity; promoted by-value methods do not.
func serializerMemoIdentity(rv, target reflect.Value) (visit, bool) {
	if target.Kind() == reflect.Interface {
		// A pointer behind an interface-typed field keeps its identity. A text selection on a
		// value that also has MarshalJSON gets its own key, so the two outputs never mix.
		if target.IsNil() {
			return visit{}, false
		}
		elem := target.Elem()
		key, stable := serializerIdentity(elem)
		if stable && textByStaticType(target) && elem.Type().Implements(marshalerType) {
			key.n = -1
		}
		return key, stable
	}
	key, stable := serializerIdentity(target)
	if rv.Kind() != reflect.Pointer {
		valueReceiver := rv.Type().Implements(marshalerType)
		if !target.Type().Implements(marshalerType) {
			valueReceiver = rv.Type().Implements(textType)
		}
		if valueReceiver && rv.Kind() != reflect.Map && rv.Kind() != reflect.Slice {
			stable = false
		}
	}
	return key, stable
}

// decodeSerializer runs the method encoding/json selects for target and returns its decoded
// output and the bytes encoding/json writes for it. Failure is null, including panic or invalid
// JSON; never walk the receiver's fields.
func decodeSerializer(target reflect.Value) (decoded any, raw []byte) {
	defer func() {
		if recover() != nil {
			decoded, raw = nil, nil
		}
	}()
	var err error
	if textByStaticType(target) {
		var text []byte
		if text, err = target.Interface().(encoding.TextMarshaler).MarshalText(); err == nil {
			raw, err = compactJSON(string(text))
		}
	} else {
		raw, err = compactJSON(target.Interface())
	}
	if err != nil {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&decoded) != nil {
		return nil, nil
	}
	return decoded, raw
}

func (w *walk) custom(rv reflect.Value) (any, bool) {
	target, ok := customTarget(rv)
	if !ok {
		return nil, false
	}
	w.usedSerializer = true
	if target.Kind() == reflect.Pointer && target.IsNil() {
		return nil, true
	}
	key, stable := serializerMemoIdentity(rv, target)
	if stable {
		if value, seen := w.lookupMemo(key); seen {
			return value, true
		}
		if d, seen := w.dumped[key]; seen {
			return w.finishCustom(key, stable, d.decoded, d.raw), true
		}
		w.memo[key] = nil
	}
	id := callbackCaller()
	runningKey := key
	if !stable {
		runningKey = visit{typ: target.Type()}
	}
	captureActive.Lock()
	running := captureActive.callers[id]
	if running == nil {
		running = map[visit]int{}
		captureActive.callers[id] = running
	}
	if running[runningKey] > 0 {
		captureActive.Unlock()
		return nil, true
	}
	running[runningKey]++
	captureActive.Unlock()
	defer func() {
		captureActive.Lock()
		delete(running, runningKey)
		if len(running) == 0 {
			delete(captureActive.callers, id)
		}
		captureActive.Unlock()
	}()
	decoded, raw := decodeSerializer(target)
	return w.finishCustom(key, stable, decoded, raw), true
}

// finishCustom captures a serializer's output. An output the budget cut is not memoised: another
// captured value of the report reads it again, whole, without running the serializer again.
func (w *walk) finishCustom(key visit, stable bool, decoded any, raw []byte) any {
	cuts := w.cuts
	w.visits += len(raw) // encoding writes every raw byte, even past the depth its copy keeps
	w.decoded++
	out, _ := w.strip(decoded)
	w.decoded--
	if w.resolve && raw != nil {
		out = serialized{value: out, raw: raw}
	}
	if stable {
		if w.cuts == cuts {
			w.memo[key] = out
		} else {
			delete(w.memo, key)
			if w.dumped == nil {
				w.dumped = map[visit]serializerOutput{}
			}
			w.dumped[key] = serializerOutput{decoded, raw}
		}
	}
	return out
}

// Primitive map keys use Node String() conventions; other keys are dropped.
func primitiveFloatKey(f float64) string {
	if f == 0 {
		return "0"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if math.IsNaN(f) {
		return "NaN"
	}
	format := byte('f')
	if math.Abs(f) >= 1e21 || math.Abs(f) < 1e-6 {
		format = 'e'
	}
	s := strconv.FormatFloat(f, format, -1, 64)
	if mantissa, exponent, ok := strings.Cut(s, "e"); ok {
		sign := ""
		if len(exponent) > 0 && (exponent[0] == '+' || exponent[0] == '-') {
			sign, exponent = exponent[:1], exponent[1:]
		}
		return mantissa + "e" + sign + strings.TrimLeft(exponent, "0")
	}
	return s
}

func mapKey(k reflect.Value) (string, bool) {
	for k.Kind() == reflect.Interface {
		if k.IsNil() {
			return "", false
		}
		k = k.Elem()
	}
	switch k.Kind() {
	case reflect.String:
		return k.String(), true
	case reflect.Bool:
		return strconv.FormatBool(k.Bool()), true
	case reflect.Float32, reflect.Float64:
		return primitiveFloatKey(k.Float()), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(k.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(k.Uint(), 10), true
	}
	return "", false
}

// typed converts a Go value to plain JSON values. keep is false for a byte slice or array (never
// sent), a cycle, a value nested too deeply and a value json could not encode (channels, funcs,
// complex numbers, maps with unsupported key types). A json.RawMessage that is valid JSON is
// decoded; other containers are inspected without invoking serializers that could encode bytes.
// A panic drops the value.
func (w *walk) typed(rv reflect.Value) (out any, keep bool) {
	defer func() {
		if r := recover(); r != nil {
			out, keep = nil, false
		}
	}()
	if !rv.IsValid() {
		return nil, true
	}
	w.omitted = false
	w.rejected = false
	w.written = nil
	if w.serializers && w.decoded == 0 {
		if key, stable := serializerIdentity(rv); stable {
			if value, seen := w.lookupMemo(key); seen {
				return value, true
			}
			if w.unplaced && w.depth > 0 {
				// Nothing tells whether this object was delivered: what reads it is left out.
				w.propertySeedHits++
				return nil, true
			}
		}
	}
	t := rv.Type()
	if t == serializedType {
		return w.strip(rv.Interface().(serialized).value)
	}
	if t == rawJSONType {
		return w.strip(rv.Interface().(rawJSON).value)
	}
	if w.serializers {
		if t == reflect.TypeFor[time.Time]() || t == reflect.TypeFor[*time.Time]() {
			if out, custom := w.custom(rv); custom {
				return out, true
			}
		}
	}
	if t == reflect.TypeFor[time.Time]() {
		if w.legacy {
			return jsonSafe(rv.Interface())
		}
		return rv.Interface().(time.Time).UTC().Format("2006-01-02T15:04:05.000Z"), true
	}
	if t == rawMessageType {
		key, shared := serializerIdentity(rv)
		if w.resolve && !w.budget && shared {
			// The depth cap cuts the decoded value where it is reached, as main decoded it at
			// each place: reuse it only at the same depth.
			at := copyKey{key, w.depth}
			if value, seen := w.rawMemo[at]; seen {
				w.memoHits++
				w.omitted = value.omitted
				if !value.keep {
					w.refuse(rv)
				}
				return value.out, value.keep
			}
			defer func() {
				if w.rawMemo == nil {
					w.rawMemo = map[copyKey]copied{}
				}
				w.rawMemo[at] = copied{out: out, keep: keep, omitted: w.omitted}
			}()
		}
		var decoded any
		if json.Unmarshal(rv.Bytes(), &decoded) != nil {
			w.refuse(rv)
			return nil, false
		}
		w.decoded++
		out, keep := w.strip(decoded)
		w.decoded--
		if !w.resolve || w.budget {
			return out, keep
		}
		w.visits += leafCount(rv)
		return rawJSON{value: out, original: rv}, keep
	}
	if w.serializers {
		if out, custom := w.custom(rv); custom {
			return out, true
		}
	}
	key, ok := w.enter(rv)
	if !ok {
		w.omitted = true
		w.incomplete = true
		return nil, false
	}
	defer w.leave(key)
	cacheKey := key
	if cacheKey.ptr == nil && rv.Kind() == reflect.Slice && rv.Cap() > 0 {
		cacheKey = visit{ptr: rv.UnsafePointer(), typ: t} // an empty list can still carry a layout
	}
	if w.copies != nil && cacheKey.ptr != nil {
		// A copy depends only on the depth left, so each container is copied once per depth.
		at := copyKey{cacheKey, w.depth}
		if c, ok := w.copies[at]; ok {
			w.omitted = c.omitted
			return c.out, c.keep
		}
		defer func() { w.copies[at] = copied{out, keep, w.omitted} }()
	}
	if w.serializers && key.ptr != nil && w.decoded == 0 {
		hits := w.propertySeedHits
		defer func() {
			if keep && !w.cutOpen[key] {
				value := out
				if w.propertySeedHits != hits {
					value = omitRuleSeed{out}
				}
				w.memo[key] = value
			}
		}()
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil, true
		}
		return w.typed(rv.Elem())
	case reflect.String:
		if t == jsonNumberType {
			return json.Number(rv.String()), true
		}
		str, _ := w.strip(rv.String())
		return str, true
	case reflect.Bool:
		return rv.Bool(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if w.resolve || w.preserve {
			return rv.Interface(), true
		}
		return rv.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if w.resolve || w.preserve {
			return rv.Interface(), true
		}
		return rv.Uint(), true
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if (w.resolve || w.preserve) && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return rv.Interface(), true
		}
		keep := !w.legacy || (!math.IsNaN(f) && !math.IsInf(f, 0))
		w.rejected = !keep
		return f, keep
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			if w.resolve {
				if t.Elem() != reflect.TypeFor[byte]() {
					// Main's reflect.Copy to []byte fails for named elements. Keep its omission,
					// but remember what encoding/json writes without encoding the whole report.
					leaf := rv
					if rv.Kind() == reflect.Array && rv.CanAddr() {
						leaf = rv.Addr() // preserve encoding/json's element addressability
					}
					w.refuse(leaf)
					return nil, false
				}
				w.visits += rv.Len() // a [N]byte encodes as N numbers
				b := make([]byte, rv.Len())
				reflect.Copy(reflect.ValueOf(b), rv)
				if rv.Kind() == reflect.Array {
					if w.budget {
						return byteArray(b), true
					}
					return rawJSON{value: byteArray(b), original: rv}, true
				}
				if rv.IsNil() && !w.budget {
					return rawJSON{value: b, original: rv}, true
				}
				return b, true
			}
			return nil, false
		}
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil, true
		}
		rejected := false // resolve: an item encoding/json rejects
		var items []writtenItem
		var skips []int // resolve, or a report's copy: where items were left out
		var lay *layout // a copy: where resolve left items out, still counted here
		var src *layout // a report's copy: where resolve left items out, carried to the copy
		if !w.resolve && rv.Kind() == reflect.Slice && rv.Cap() > 0 {
			if w.layoutsOn {
				src = w.layouts[rv.UnsafePointer()]
			} else {
				lay = w.countLeftOut(rv.UnsafePointer())
			}
		}
		size := w.capacity(rv.Len())
		if size == 0 && src != nil {
			size = 1 // an empty list keyed by its own array
		}
		list := make([]any, 0, size)
		at, carried := 0, 0
		for n := 0; n <= rv.Len(); n++ {
			if lay != nil && !w.takeSkips(lay, &at, n) {
				break
			}
			for ; src != nil && carried < len(src.skips) && src.skips[carried] == n; carried++ {
				skips = append(skips, len(list))
			}
			if n == rv.Len() || !w.take() {
				break
			}
			item := rv.Index(n)
			// Binary items are stripped; other unrepresentable values keep their positions.
			if item.Kind() == reflect.Interface && !item.IsNil() {
				item = item.Elem()
			}
			if !w.resolve && binaryItem(item) {
				if w.layoutsOn {
					skips = append(skips, len(list))
				}
				continue
			}
			e, ok := w.typed(rv.Index(n))
			rejected = rejected || w.rejected
			if w.resolve && w.written != nil {
				items = append(items, writtenItem{at: len(list), value: *w.written, placeholder: !ok && !w.omitted && !w.legacy})
			}
			if !ok && !w.omitted && !w.legacy {
				list = append(list, nil)
			} else if ok && !w.isBytes(e) {
				list = append(list, e)
			} else if w.layoutsOn {
				skips = append(skips, len(list))
			}
		}
		w.rejected = false
		w.written = nil
		if (len(skips) > 0 || len(items) > 0 || rejected && w.resolve) && cap(list) > 0 && w.layoutsOn {
			w.keepLayout(list, &layout{skips: skips, items: items, rejected: rejected && w.resolve})
		}
		return list, true
	case reflect.Map:
		rejected := false
		if w.legacy && !legacyValidMapKey(t.Key()) {
			w.refuse(rv)
			return nil, false
		}
		w.written = nil
		if rv.IsNil() {
			if w.resolve && !legacyValidMapKey(t.Key()) {
				w.refuse(rv)
				return nil, true
			}
			w.rejected = rejected
			return nil, true
		}
		m := make(map[string]any, w.capacity(rv.Len()))
		// A resolved map this copy already ordered: its other references reuse that order.
		order := w.orders[rv.UnsafePointer()]
		var entries []mapEntry
		dropped := 0
		if order != nil {
			entries, dropped = order.all, order.dropped
		} else {
			// Resolve key names before visiting values, as encoding/json does.
			entries = make([]mapEntry, 0, rv.Len())
			for it := rv.MapRange(); it.Next(); {
				name, ok := mapKey(it.Key())
				if w.serializers && legacyValidMapKey(it.Key().Type()) {
					if it.Key().Kind() != reflect.String && it.Key().Type().Implements(textType) {
						w.usedSerializer = true
					}
					name, ok = legacyMapKey(it.Key())
				}
				if !ok {
					if w.legacy {
						return nil, false
					}
					dropped++
					continue
				}
				entries = append(entries, mapEntry{name, it.Value()})
			}
		}
		var lay *layout
		count := false // whether the entries resolve left out count here
		if !w.resolve {
			if lay = w.layouts[rv.UnsafePointer()]; lay != nil && !lay.orderOnly {
				count = w.countLeftOut(rv.UnsafePointer()) != nil
			}
		}
		if order == nil && lay != nil && lay.orderOnly {
			// A resolved struct: its fields in declaration order; keys a copy added follow, sorted.
			slices.SortFunc(entries, func(a, b mapEntry) int {
				if d := lay.position(a.name) - lay.position(b.name); d != 0 {
					return d
				}
				return strings.Compare(a.name, b.name)
			})
		} else if order == nil {
			slices.SortFunc(entries, func(a, b mapEntry) int { return strings.Compare(a.name, b.name) })
		}
		if order == nil && lay != nil && !lay.orderOnly && (count || len(entries) > 0) {
			// A resolved container: its entries in walk order, the ones it left out included,
			// which count without being copied. An empty one whose left-out entries counted
			// elsewhere has nothing to order, so its other references never read its layout.
			present := make(map[string]reflect.Value, len(entries))
			for _, e := range entries {
				present[e.name] = e.value
			}
			sorted := entries
			entries = make([]mapEntry, 0, len(lay.names)) // keys a copy added are rare: append grows for them
			for _, name := range lay.names {
				entries = append(entries, mapEntry{name, present[name]})
				delete(present, name)
			}
			for _, e := range sorted { // keys a copy added (inlineFree's mime_type) follow, sorted
				if _, extra := present[e.name]; extra {
					entries = append(entries, e)
				}
			}
			order = &mapOrder{all: entries, dropped: dropped}
			for _, e := range entries {
				if e.value.IsValid() {
					order.kept = append(order.kept, e)
				}
			}
			if w.orders == nil {
				w.orders = map[unsafe.Pointer]*mapOrder{}
			}
			w.orders[rv.UnsafePointer()] = order
		}
		walked := entries // a reference that does not count the left-out entries walks only the kept ones
		if count {
			dropped = lay.lead
		} else if order != nil {
			walked = order.kept
		}
		cuts := w.cuts
		visited := 0 // entries reached, a prefix of entries
		omitted, lead := false, dropped
		var refused []string
		var written map[string]reflect.Value
		properties := w.propertyOmissions != nil && w.depth == 1
		// Entries whose keys are left out still count; with no place in the order they count first.
		for ; dropped > 0; dropped-- {
			if !w.take() {
				break
			}
		}
		for _, entry := range walked {
			if !entry.value.IsValid() && !count {
				continue // left out where it was resolved, and counted there
			}
			if w.fields && w.depth == 1 {
				w.newRoot() // each value of the root is a captured value of its own
				w.budget = entry.name != finishReasons
			} else if !w.take() {
				break
			}
			visited++
			if !entry.value.IsValid() {
				continue // left out where it was resolved: counts once, here
			}
			if properties {
				w.propertySeedHits = 0
			}
			if e, ok := w.typed(entry.value); ok && !w.isBytes(e) {
				m[entry.name] = e
			} else {
				omitted = true
			}
			if properties && w.propertySeedHits > 0 {
				w.propertyOmissions[entry.name] = true
			}
			if w.resolve && w.written != nil {
				if written == nil {
					written = map[string]reflect.Value{}
				}
				written[entry.name] = *w.written
			}
			if w.rejected && w.resolve {
				refused = append(refused, entry.name)
			}
			rejected = rejected || w.rejected
		}
		w.rejected = false
		w.written = nil
		if w.resolve && w.layoutsOn && (omitted || lead > 0 || rejected || len(written) > 0) {
			names := make([]string, visited)
			for n := range names {
				names[n] = entries[n].name
			}
			w.setLayout(m, &layout{names: names, lead: lead, rejected: rejected, refused: refused, written: written})
		}
		if w.cuts != cuts && (!w.fields || w.depth != 1) { // the fields root only holds captured values
			media, blob := false, false
			for _, entry := range entries {
				m, b := markers(entry.name, entry.value)
				media, blob = media || m, blob || b
			}
			w.cutPayload(m, media, blob)
		}
		if !w.resolve && !w.legacy && isBytes(m) {
			w.omitted = true
			return nil, false
		}
		if !w.resolve && !w.legacy {
			m = inlineFree(m)
		}
		if w.resolve {
			if !w.budget && !legacyValidMapKey(t.Key()) {
				lay := w.layouts[reflect.ValueOf(m).UnsafePointer()]
				if lay == nil {
					lay = &layout{}
					w.setLayout(m, lay)
				}
				lay.original = rv
			}
			return m, true
		}
		if w.layoutsOn { // a report's copy keeps what it and resolve left out for the captures it seeds
			switch {
			case omitted:
				kept := &layout{}
				for _, e := range entries {
					if e.value.IsValid() || (lay != nil && !lay.orderOnly) {
						kept.names = append(kept.names, e.name)
					}
				}
				if lay != nil {
					kept.lead = lay.lead
				}
				w.keepLayout(m, kept)
			case lay != nil:
				w.keepLayout(m, lay)
			}
		}
		return stripMap(m), true
	case reflect.Struct:
		m := map[string]any{}
		cuts := w.cuts
		names, omitted, rejected, written := w.structFields(rv, m)
		if w.cuts != cuts {
			media, blob := structMarkers(rv)
			w.cutPayload(m, media, blob)
		}
		if w.resolve && w.layoutsOn && omitted {
			w.setLayout(m, &layout{names: names, rejected: rejected, written: written})
		} else if w.resolve && w.layoutsOn && len(m) > 1 {
			w.setLayout(m, structOrder(rv.Type()))
		}
		if !w.resolve && !w.legacy && isBytes(m) {
			w.omitted = true
			return nil, false
		}
		if !w.resolve && !w.legacy {
			m = inlineFree(m)
		}
		if w.resolve {
			return m, true
		}
		return stripMap(m), true
	}
	// Channels, funcs, complex numbers, unsafe pointers: json cannot encode them either.
	w.refuse(rv)
	return nil, false
}

// refuse retains a leaf main's resolve leaves out. Only the bounded original-size fallback
// encodes it; content-only resolves never probe app values.
func (w *walk) refuse(rv reflect.Value) {
	if !w.resolve || w.budget {
		return
	}
	w.written = &rv
	w.visits += leafCount(rv)
}

// leafCount bounds the work a leaf's original encode needs without running that encode.
func leafCount(rv reflect.Value) int {
	if !rv.IsValid() {
		return 1
	}
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map, reflect.String:
		return max(1, rv.Len())
	}
	return 1
}

func (z *wholeSizes) leafSize(rv reflect.Value) int {
	if z.leaves == nil {
		z.leaves = &walk{}
	}
	if !rv.IsValid() {
		return len("null")
	}
	if !rv.CanInterface() {
		return -1
	}
	return z.leaves.leafSize(rv)
}

// leafSize asks encoding/json about this specific leaf, once per stable identity. It does not
// mark an app serializer as used: byte elements and left-out values are absent from main's resolve.
func (w *walk) leafSize(rv reflect.Value) int {
	key, shared := serializerIdentity(rv)
	if !shared && rv.Kind() == reflect.Array && rv.CanAddr() {
		// An array reached through a pointer is shared wherever that pointer is.
		key, shared = visit{ptr: rv.Addr().UnsafePointer(), typ: rv.Type()}, true
	}
	if shared {
		if size, seen := w.leafSizes[key]; seen {
			return size
		}
	}
	size := -1
	if b, err := compactJSON(rv.Interface()); err == nil {
		size = len(b)
	}
	if shared {
		if w.leafSizes == nil {
			w.leafSizes = map[visit]int{}
		}
		w.leafSizes[key] = size
	}
	return size
}

// structFields follows encoding/json selection, promotion, conflicts and omission rules. It
// returns the names of the fields it visited, in field order, and whether it left any out.
func (w *walk) structFields(rv reflect.Value, m map[string]any) (names []string, omitted, rejected bool, written map[string]reflect.Value) {
	fields := cachedJSONFields(rv.Type())
	var at [16]int
	visited := at[:0]
	defer func() {
		w.written = nil
		if omitted {
			names = make([]string, len(visited))
			for n, i := range visited {
				names[n] = fields[i].name
			}
		}
	}()
	for i, f := range fields {
		fv, ok := jsonFieldValue(rv, f)
		if !ok {
			continue
		}
		if !w.take() {
			break
		}
		visited = append(visited, i)
		e, ok := w.typed(fv)
		rejected = rejected || w.rejected
		w.rejected = false
		if w.resolve && w.written != nil {
			if written == nil {
				written = map[string]reflect.Value{}
			}
			written[f.name] = *w.written
		}
		if !ok || w.isBytes(e) {
			omitted = true
			continue
		}
		// encoding/json ignores ,string on fields with custom JSON/Text encoders.
		_, custom := customTarget(fv)
		if f.quoted && !custom && e != nil {
			if b, err := json.Marshal(e); err == nil {
				e = string(b)
				if w.resolve && !w.budget {
					e = rawJSON{value: e, original: fv, quoted: true}
				}
			}
		}
		m[f.name] = e
	}
	return names, omitted, rejected, written
}

// countLeftOut is the layout of a resolved container whose left-out values this copy still has to
// count: only the first time the copy reaches it.
func (w *walk) countLeftOut(p unsafe.Pointer) *layout {
	lay := w.layouts[p]
	if lay == nil || !w.countsLeftOut || w.leftOut[p] {
		return nil
	}
	if w.leftOut == nil {
		w.leftOut = map[unsafe.Pointer]bool{}
	}
	w.leftOut[p] = true
	return lay
}

// takeSkips counts the items resolve left out of a list before its position n.
func (w *walk) takeSkips(lay *layout, at *int, n int) bool {
	for ; *at < len(lay.skips) && lay.skips[*at] == n; *at++ {
		if !w.take() {
			return false
		}
	}
	return true
}

// cutURI is a masked URI without its query string and fragment: the URI's part before the first ?
// or #, masked on its own, when masking the rest on its own as well gives the masked URI. Otherwise
// a masked value runs across the cut and the URI is sent as [secret]. ok is false when masking
// withholds either part.
func cutURI(raw, masked string) (string, bool) {
	at := strings.IndexAny(raw, "?#")
	if at < 0 {
		return masked, true
	}
	// Built-in patterns first, so WithRedactHook never sees a piece of a value they hide whole.
	if cfg().redact && maskBuiltIn(raw[:at])+maskBuiltIn(raw[at:]) != maskBuiltIn(raw) {
		return "[secret]", true
	}
	head, ok := redactText(raw[:at])
	rest, restOK := redactText(raw[at:])
	if !ok || !restOK {
		return "", false
	}
	if head+rest != masked {
		return "[secret]", true
	}
	return head, true
}

// withoutURIQueries is the masked messages with each uri part's URL cut at its query string and
// fragment. raw is the same messages before masking: it says which parts are uri parts (a redact
// hook can change type). ok is false when masking withholds a cut URL, as for any withheld string.
func withoutURIQueries(raw, masked []any) ([]any, bool) {
	for i, m := range masked {
		if i >= len(raw) {
			break
		}
		msg, _ := m.(map[string]any)
		rawMsg, _ := raw[i].(map[string]any)
		parts, _ := msg["parts"].([]any)
		rawParts, _ := rawMsg["parts"].([]any)
		for j, p := range parts {
			if j >= len(rawParts) {
				break
			}
			part, _ := p.(map[string]any)
			rawPart, _ := rawParts[j].(map[string]any)
			uri, ok := part["uri"].(string)
			rawURI, rawOK := rawPart["uri"].(string)
			if ok && rawOK && rawPart["type"] == "uri" {
				cut, kept := cutURI(rawURI, uri)
				if !kept {
					return nil, false
				}
				part["uri"] = cut
			}
		}
	}
	return masked, true
}

// genAIMessagesValue is the messages as generic JSON: parts without a string type are skipped, and
// a value that cannot be encoded drops its part.
func genAIMessagesValue(messages []GenAIMessage) []any {
	var out []any
	for _, m := range messages {
		if m.Role == "" {
			continue
		}
		parts := []any{}
		for _, p := range m.Parts {
			if t, _ := p["type"].(string); t == "" {
				continue
			}
			if c, ok := stripBinary(map[string]any(p)).(map[string]any); ok {
				parts = append(parts, inlineFree(c))
			}
		}
		out = append(out, map[string]any{"role": m.Role, "parts": parts})
	}
	return out
}

// captureCallContent is the call's content as it will be sent: strings past the masking cap
// shortened, then every string masked like prompt_text. A field with a withheld string (hook
// failure) is left out whole. Nil when nothing is left.
func captureCallContent(inputMessages []GenAIMessage, outputText string, outputToolCalls []GenAIToolCall) *callContent {
	// Resolve the whole report in one pass, before masking or projection.
	rawCalls := make([]GenAIToolCall, len(outputToolCalls))
	copy(rawCalls, outputToolCalls)
	for n := range rawCalls {
		original := rawCalls[n].Arguments
		rawCalls[n].Arguments = parseToolArguments(original)
		if original != nil && rawCalls[n].Arguments == nil {
			rawCalls[n].Arguments = json.RawMessage("null")
		}
	}
	resolved := captureFields(map[string]any{"messages": inputMessages, "calls": rawCalls})
	inputMessages = nil
	if messages, ok := resolved["messages"].([]any); ok {
		for _, value := range messages {
			m, _ := value.(map[string]any)
			role, _ := m["role"].(string)
			message := GenAIMessage{Role: role}
			if parts, ok := m["parts"].([]any); ok {
				for _, value := range parts {
					if p, ok := value.(map[string]any); ok {
						message.Parts = append(message.Parts, GenAIPart(p))
					}
				}
			}
			inputMessages = append(inputMessages, message)
		}
	}
	outputToolCalls = nil
	if calls, ok := resolved["calls"].([]any); ok {
		for _, value := range calls {
			m, _ := value.(map[string]any)
			name, _ := m["name"].(string)
			id, _ := m["id"].(string)
			args, present := m["arguments"]
			if present && args == nil {
				args = json.RawMessage("null")
			}
			outputToolCalls = append(outputToolCalls, GenAIToolCall{Name: name, ID: id, Arguments: args})
		}
	}
	content := &callContent{}
	has := false
	if messages := genAIMessagesValue(inputMessages); len(messages) > 0 {
		hit := false
		capped := capStrings(messages, &hit)
		if masked, ok := maskValue(capped); ok {
			if sent, kept := withoutURIQueries(capped.([]any), masked.([]any)); kept {
				content.inputMessages = sent
				content.inputTruncated = hit
				has = true
			}
		}
	}
	if outputText != "" {
		if text, ok := redactText(cutCodePoints(outputText, maxMaskedCodePoints)); ok {
			content.outputText, content.hasOutputText = text, true
			has = true
		}
	}
	var calls []any
	for _, t := range outputToolCalls {
		if t.Name == "" {
			continue
		}
		call := map[string]any{"name": t.Name}
		if t.ID != "" {
			call["id"] = t.ID
		}
		if t.Arguments != nil {
			call["arguments"] = stripBinary(t.Arguments)
		}
		calls = append(calls, call)
	}
	if len(calls) > 0 {
		hit := false
		keep := true
		for _, value := range calls {
			call := value.(map[string]any)
			// Tool-call fields follow GenAIToolCall's order: name, id, then arguments.
			masked, ok := maskValue(capStrings([]any{call["name"], call["id"], call["arguments"]}, &hit))
			if !ok {
				keep = false
				break
			}
			fields := masked.([]any)
			call["name"] = fields[0]
			if _, present := call["id"]; present {
				call["id"] = fields[1]
			}
			if _, present := call["arguments"]; present {
				call["arguments"] = fields[2]
			}
		}
		if keep {
			content.outputToolCalls = calls
			has = true
		}
	}
	if !has {
		return nil
	}
	return content
}

// leaf is a string a trim may shorten, and where it lives.
type leaf struct {
	holder any // map[string]any or []any
	key    any // string or int
	length int
	system bool
}

// contentKeys name the strings that count as content: a part's content, response and arguments,
// at any depth.
var contentKeys = map[string]bool{"content": true, "response": true, "arguments": true}

func collectLeaves(v any, out *[]leaf, system, inContent bool) {
	visit := func(holder, key, e any) {
		k, isKey := key.(string)
		content := inContent || (isKey && contentKeys[k])
		switch x := e.(type) {
		case string:
			if content {
				*out = append(*out, leaf{holder, key, utf8.RuneCountInString(x), system})
			}
		case []any, map[string]any:
			collectLeaves(x, out, system, content)
		}
	}
	switch x := v.(type) {
	case []any:
		for n, e := range x {
			visit(x, n, e)
		}
	case map[string]any:
		// Keys in the order Go encodes them, so document order is the emitted order.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			visit(x, k, x[k])
		}
	}
}

func deepCopyJSON(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			out[n] = deepCopyJSON(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopyJSON(e)
		}
		return out
	}
	return v
}

// jsonBytes is the UTF-8 bytes one code point takes inside a compact JSON string (escapes counted).
func jsonBytes(r rune) int { return byteSize(string(r)) - 2 }

// trimInputMessages returns input messages within over bytes of the budget (the event's compact
// JSON, in UTF-8 bytes). First the oldest messages after the leading system ones go, one at a
// time, each saving its compact JSON bytes + 1; the last message always stays. Then the longest
// content string loses its tail, only as many code points as their encoded bytes need to cover
// over; ties go to the first in message order, and strings of system messages are shortened only
// when no other string has anything left to cut. ok is false when every string is empty and it
// still does not fit.
func trimInputMessages(messages []any, over int) ([]any, bool) {
	kept := append([]any(nil), messages...)
	first := len(kept)
	for n, m := range kept {
		if role, _ := m.(map[string]any)["role"].(string); role != "system" {
			first = n
			break
		}
	}
	// Count the drops, then splice once: a splice per drop is quadratic in messages. Delete zeroes
	// the vacated tail, so the result keeps no dropped message alive.
	dropped := 0
	for over > 0 && len(kept)-dropped > first+1 {
		over -= byteSize(kept[first+dropped]) + 1
		dropped++
	}
	kept = slices.Delete(kept, first, first+dropped)
	if over <= 0 {
		return kept, true
	}
	copied := deepCopyJSON(kept).([]any)
	var all []leaf
	for _, m := range copied {
		role, _ := m.(map[string]any)["role"].(string)
		collectLeaves(m, &all, role == "system", false)
	}
	// Cutting one string never changes another's length (the copy shares nothing), so a single
	// pass in pick order matches re-picking the longest after each cut. The index tiebreak keeps
	// ties in message order without a stable sort, which takes O(n log² n) swaps.
	order := make([]int, len(all))
	for n := range order {
		order[n] = n
	}
	slices.SortFunc(order, func(a, b int) int {
		if all[a].system != all[b].system {
			if all[a].system {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(all[b].length, all[a].length); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	for n := 0; over > 0; n++ {
		if n == len(order) {
			return nil, false
		}
		target := &all[order[n]]
		if target.length == 0 {
			continue
		}
		var text string
		switch h := target.holder.(type) {
		case map[string]any:
			text = h[target.key.(string)].(string)
		case []any:
			text = h[target.key.(int)].(string)
		}
		runes := []rune(text)
		for len(runes) > 0 && over > 0 {
			over -= jsonBytes(runes[len(runes)-1])
			runes = runes[:len(runes)-1]
		}
		switch h := target.holder.(type) {
		case map[string]any:
			h[target.key.(string)] = string(runes)
		case []any:
			h[target.key.(int)] = string(runes)
		}
	}
	return copied, true
}

// Legacy product normalization remains exactly as before emitSpans was introduced.
func (w *walk) isBytes(v any) bool {
	if w.resolve {
		return false
	}
	if isBytes(v) {
		return true
	}
	if !w.legacy {
		return false
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return false
	}
	for k, value := range m {
		if k == "" || !isByte(value) {
			return false
		}
		for _, c := range k {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}
func legacyValidMapKey(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return t.Implements(textType)
}
func legacyMapKey(k reflect.Value) (string, bool) {
	if k.Kind() == reflect.String {
		return k.String(), true
	}
	if k.Type().Implements(textType) {
		if k.Kind() == reflect.Pointer && k.IsNil() {
			return "", false
		}
		value, err := k.Interface().(encoding.TextMarshaler).MarshalText()
		return string(value), err == nil
	}
	switch k.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(k.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(k.Uint(), 10), true
	}
	return "", false
}

// copied is a container's copy at one depth, and how the walk left it.
type copied struct {
	out           any
	keep, omitted bool
}

// capacity bounds a list's preallocation by the budget left.
func (w *walk) capacity(n int) int {
	if w.budget {
		return min(n, maxWalkNodes-w.nodes)
	}
	return n
}

// cutPayload removes what a cut value may still hold of a payload, since its marker may be among
// the values the budget left out: media and Buffer values lose their payload keys, and a blob part
// its content, as inlineFree removes it.
func (w *walk) cutPayload(m map[string]any, media, blob bool) {
	if media {
		for k := range payloadKeys {
			delete(m, k)
		}
	}
	if blob && !w.legacy {
		delete(m, "content")
	}
}

// markers is what one entry of a cut map or struct says about its payload. The `type` value is
// read through pointers and interfaces without running app code; one with its own encoder counts
// as a marker, since its text is unknown.
func markers(name string, value reflect.Value) (media, blob bool) {
	if mediaKeys[name] {
		return true, false
	}
	if name != "type" {
		return false, false
	}
	text, known := typeText(value)
	return !known || mediaTypes[text] || text == "Buffer", !known || text == "blob" || text == "image-data" || text == "file-data"
}

func typeText(v reflect.Value) (text string, known bool) {
	for range maxWalkDepth {
		if !v.IsValid() {
			return "", true
		}
		if v.Type() == serializedType {
			v = reflect.ValueOf(v.Interface().(serialized).value)
			continue
		}
		if v.Type() == rawJSONType {
			v = reflect.ValueOf(v.Interface().(rawJSON).value)
			continue
		}
		if _, custom := customTarget(v); custom {
			return "", false
		}
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if v.IsNil() {
				return "", true
			}
			v = v.Elem()
			continue
		case reflect.String:
			if v.Type() == jsonNumberType {
				return "", true
			}
			return v.String(), true
		}
		return "", true
	}
	return "", true
}

// structMarkers is markers over a struct's JSON fields, read without their omission rules, so no
// app IsZero runs.
func structMarkers(rv reflect.Value) (media, blob bool) {
	for _, f := range cachedJSONFields(rv.Type()) {
		m, b := markers(f.name, fieldAt(rv, f.index))
		media, blob = media || m, blob || b
	}
	return media, blob
}

// fieldAt follows a field's promotion path; invalid past a nil embedded pointer.
func fieldAt(rv reflect.Value, index []int) reflect.Value {
	for _, n := range index {
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return reflect.Value{}
			}
			rv = rv.Elem()
		}
		rv = rv.Field(n)
	}
	return rv
}
