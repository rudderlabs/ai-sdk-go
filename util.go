package rudderstackai

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const (
	// maxMetaLength caps every _meta value, ID and name copied into an event.
	maxMetaLength = 256
	// maxLabelLength caps short labels: protocol_version, auth_method, country,
	// delivery_mode, failure_reason.
	maxLabelLength = 64
	// maxTextLength caps agent-written text (call_reason, capability_detail), in code points.
	maxTextLength = 200
	// maxListItems caps name lists: argument_keys, client_capabilities, invalid_arguments, token_scopes.
	maxListItems = 100

	metaInteractionID      = "com.rudderstack/interaction_id"
	metaTraceID            = "com.rudderstack/trace_id"
	metaTraceparent        = "traceparent"
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo         = "io.modelcontextprotocol/clientInfo"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	// Only `model` is read under these, in order: SEP-2817, then Codex CLI.
	metaAIInvocation = "io.modelcontextprotocol/aiInvocation"
	metaCodexTurn    = "x-codex-turn-metadata"
)

var callerModelPattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_-]*/)?[A-Za-z0-9][A-Za-z0-9._:+-]*(@[0-9]+)?$`)
var callerModelUnknownPrefixes = []string{"arn:"}
var callerModelUnknownExtensions = []string{".gguf", ".ggml", ".bin", ".safetensors", ".onnx", ".pt", ".pth", ".ckpt", ".tflite", ".mlmodel", ".mlpackage"}

// callerModel is caller_model and caller_model_source from the known _meta keys' `model` only
// (spec/fixtures/mcp-caller-model-v0.1.json), or nil. Client-asserted.
func callerModel(meta map[string]any) map[string]any {
	for _, key := range []string{metaAIInvocation, metaCodexTurn} {
		holder, _ := meta[key].(map[string]any)
		model, ok := holder["model"].(string)
		if !ok {
			continue
		}
		value := strings.TrimSpace(model)
		if value == "" {
			continue
		}
		lower := strings.ToLower(value)
		if len(value) > maxLabelLength || !callerModelPattern.MatchString(value) ||
			slices.ContainsFunc(callerModelUnknownPrefixes, func(prefix string) bool { return strings.HasPrefix(lower, prefix) }) ||
			slices.ContainsFunc(callerModelUnknownExtensions, func(extension string) bool { return strings.HasSuffix(lower, extension) }) ||
			hasSensitive(value) {
			value = "unknown"
		}
		return map[string]any{"caller_model": value, "caller_model_source": "client_metadata"}
	}
	return nil
}

// capText cuts s to limit code points.
func capText(s string, limit int) string {
	if len(s) <= limit {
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

func str(v any) string {
	s, _ := v.(string)
	return s
}

// clientIDPattern is a UUID (any version) or 32 hex digits, in either case.
var clientIDPattern = regexp.MustCompile(`^(?:[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)

// clientID reads a client-supplied _meta ID (spec/fixtures/mcp-traceparent-v0.1.json): trimmed,
// and kept only when it is a UUID or 32 hex digits, not all zeros, so free text never becomes one.
func clientID(v any) string {
	s := strings.TrimSpace(str(v))
	if !clientIDPattern.MatchString(s) || strings.Trim(s, "0-") == "" {
		return ""
	}
	return s
}

// reportedSessionID is the mcp_session_id to send (spec/fixtures/mcp-session-id-v0.1.json): the ID
// the server transport issued, whatever its shape, else the client-supplied one only if it is ID-shaped.
func reportedSessionID(issued, clientSent string) string {
	if id := capID(issued); id != "" {
		return id
	}
	return clientID(clientSent)
}

// conversationKeys maps a lowercased client_name to the _meta key that client sends its
// conversation ID in (spec/fixtures/mcp-derived-session-v0.1.json); uuid marks keys whose value must be a UUID.
var conversationKeys = map[string]struct {
	key  string
	uuid bool
}{
	"openai-mcp":                    {"openai/session", false},
	"codex-mcp-client":              {"sessionId", true},
	"visual studio code":            {"vscode.conversationId", true},
	"visual studio code - insiders": {"vscode.conversationId", true},
	"claude-code":                   {"com.anthropic/session", false},
	"anthropic/claudeai":            {"com.anthropic/session", false},
	"cursor":                        {"gen_ai.conversation.id", false},
	"cursor-vscode":                 {"gen_ai.conversation.id", false},
}

var uuidPattern = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

const maxConversationChars = 128

// conversationSessionID derives mcp_session_id from the conversation ID the client sends in
// _meta: sha256: and 16 hex digits of the hash of "<key>:<value>", so the raw value is never
// sent. "" when the client has no known key or the value fails.
func conversationSessionID(clientName string, meta map[string]any) string {
	k, ok := conversationKeys[asciiLower(clientName)]
	if !ok {
		return ""
	}
	v, _ := meta[k.key].(string)
	v = strings.TrimSpace(v)
	if v == "" || len(v) > maxConversationChars {
		return ""
	}
	for _, c := range []byte(v) {
		if c < 0x20 || c > 0x7e {
			return ""
		}
	}
	if k.uuid {
		if !uuidPattern.MatchString(v) || strings.Trim(v, "0-") == "" {
			return ""
		}
		v = strings.ToLower(v)
	}
	sum := sha256.Sum256([]byte(k.key + ":" + v))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// capID trims and caps an ID or name read off the wire or from Identify.
// blank reports an identity value that is empty or only Unicode White_Space.
func blank(s string) bool { return strings.TrimSpace(s) == "" }

func capID(s string) string { return capText(strings.TrimSpace(s), maxMetaLength) }

// capLabel trims and caps a short label, such as a protocol version or a delivery mode.
func capLabel(s string) string { return capText(strings.TrimSpace(s), maxLabelLength) }

var traceparentRE = regexp.MustCompile(`(?s)^([0-9a-f]{2})-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}(-.*)?$`)

// traceIDFromTraceparent returns the trace-id of a W3C traceparent
// (spec/fixtures/mcp-traceparent-v0.1.json): never version ff or an all-zero ID; only a version
// after 00 may add fields after the flags.
func traceIDFromTraceparent(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	m := traceparentRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil || m[1] == "ff" || (m[1] == "00" && m[4] != "") || strings.Trim(m[2], "0") == "" || strings.Trim(m[3], "0") == "" {
		return ""
	}
	return m[2]
}

// joinIDs reads interaction_id and trace_id from a request's _meta; nothing else is read.
func joinIDs(meta map[string]any) (interactionID, traceID string) {
	if meta == nil {
		return "", ""
	}
	interactionID = clientID(meta[metaInteractionID])
	traceID = traceIDFromTraceparent(meta[metaTraceparent])
	if traceID == "" {
		traceID = clientID(meta[metaTraceID])
	}
	return interactionID, traceID
}

func mintID() string { return uuid.NewString() }

// encodeObserver, set only by tests, sees each compactJSON input: encode counts are exact where
// allocations vary with encoding/json's buffer pool. Atomic since other goroutines encode too.
var encodeObserver atomic.Pointer[func(any)]

// compactJSON is the JSON encoding of v without HTML escaping or a trailing newline.
func compactJSON(v any) ([]byte, error) {
	if observe := encodeObserver.Load(); observe != nil {
		(*observe)(v)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// byteSize is the UTF-8 size of v's JSON.
func byteSize(v any) int {
	b, err := compactJSON(v)
	if err != nil {
		return 0
	}
	return len(b)
}

// toJSONValue converts v to its generic JSON form (maps, slices, float64, string, bool, nil).
func toJSONValue(v any) any {
	b, err := compactJSON(v)
	if err != nil {
		return nil
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}

// argumentsHash hashes a tool name and its arguments; encoding/json sorts map keys, so equal
// arguments hash equally.
func argumentsHash(tool string, args map[string]any) string {
	if args == nil {
		args = map[string]any{}
	}
	b, _ := compactJSON(args)
	sum := sha256.Sum256(append([]byte(tool+"\x00"), b...))
	return hex.EncodeToString(sum[:])
}

// knownCapabilities are the MCP client capability names; any other name is client-controlled
// text and is reported as "unknown".
var knownCapabilities = set("roots", "sampling", "elicitation", "tasks", "experimental", "extensions")

// capabilityNames lists the declared capabilities, sorted by code point, unrecognized names
// replaced by "unknown" and deduplicated. A null value is not a declared capability; none
// declared is nil.
func capabilityNames(v any) []string {
	m, ok := toJSONValue(v).(map[string]any)
	if !ok {
		return nil
	}
	declared := make([]string, 0, len(m))
	for k, c := range m {
		if c != nil {
			declared = append(declared, k)
		}
	}
	slices.Sort(declared)
	var out []string
	for _, k := range declared {
		if !knownCapabilities[k] {
			k = "unknown"
		}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out[:min(len(out), maxListItems)]
}

// names keeps the first maxListItems names, each capped at maxLabelLength code points.
func names(list []string) []string {
	list = list[:min(len(list), maxListItems)]
	for i, n := range list {
		list[i] = capText(n, maxLabelLength)
	}
	return list
}

var contentTypes = map[string]bool{"text": true, "image": true, "audio": true, "resource_link": true, "resource": true}

// resultStats returns the size, rough tokens, content types and pagination of a tools/call
// result. Never its content.
func resultStats(result map[string]any, size int) map[string]any {
	types := []string{}
	blocks, _ := result["content"].([]any)
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		t := str(block["type"])
		if contentTypes[t] && !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	structured, hasStructured := result["structuredContent"]
	if hasStructured && structured != nil {
		types = append(types, "structured")
	}
	sc, _ := structured.(map[string]any)
	paginated := str(result["nextCursor"]) != "" || str(sc["nextCursor"]) != "" || str(sc["next_cursor"]) != ""
	return map[string]any{
		"result_size_bytes":      size,
		"result_tokens_estimate": size / 4,
		"result_content_types":   types,
		"result_paginated":       paginated,
	}
}

func typeMatches(t any, v any) bool {
	switch tt := t.(type) {
	case []any:
		for _, x := range tt {
			if typeMatches(x, v) {
				return true
			}
		}
		return false
	case string:
		switch tt {
		case "string":
			_, ok := v.(string)
			return ok
		case "number":
			_, ok := v.(float64)
			return ok
		case "integer":
			f, ok := v.(float64)
			return ok && f == math.Trunc(f)
		case "boolean":
			_, ok := v.(bool)
			return ok
		case "array":
			_, ok := v.([]any)
			return ok
		case "object":
			_, ok := v.(map[string]any)
			return ok
		case "null":
			return v == nil
		}
	}
	return true
}

func jsonEqual(a, b any) bool {
	x, _ := compactJSON(a)
	y, _ := compactJSON(b)
	return bytes.Equal(x, y)
}

// invalidArguments names the supplied or required arguments that fail the tool's input schema,
// one level deep (presence, type, enum, const, additionalProperties: false). Never values.
func invalidArguments(schema map[string]any, args map[string]any) []string {
	if schema == nil {
		return nil
	}
	props, _ := schema["properties"].(map[string]any)
	var out []string
	add := func(k string) {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	required, _ := schema["required"].([]any)
	for _, r := range required {
		if k, ok := r.(string); ok {
			if _, present := args[k]; !present {
				add(k)
			}
		}
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := args[k]
		prop, ok := props[k].(map[string]any)
		if !ok {
			if ap, isBool := schema["additionalProperties"].(bool); isBool && !ap {
				add(k)
			}
			continue
		}
		if t, has := prop["type"]; has && !typeMatches(t, v) {
			add(k)
			continue
		}
		if enum, has := prop["enum"].([]any); has && !slices.ContainsFunc(enum, func(e any) bool { return jsonEqual(e, v) }) {
			add(k)
			continue
		}
		if c, has := prop["const"]; has && !jsonEqual(c, v) {
			add(k)
		}
	}
	return out
}

var templateExpr = regexp.MustCompile(`\{[^}]*\}`)

// templateMatcher matches an RFC 6570 URI template: every {...} expression matches one or more
// characters.
func templateMatcher(template string) *regexp.Regexp {
	parts := templateExpr.Split(template, -1)
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".+?") + "$")
}

// errorTypeForCode maps a JSON-RPC or MCP error code to an error_type.
func errorTypeForCode(code int64) string {
	switch code {
	case -32700, -32600, -32601, -32602,
		-32020, // header mismatch
		-32021, // missing required client capability
		-32022: // unsupported protocol version
		return "invalid_request"
	case -32001:
		return "timeout"
	case -32000:
		return "connection_error"
	case -32042: // a URL elicitation, such as a sign-in, is required first
		return "auth_error"
	default:
		return "api_error"
	}
}

// errorType maps an error returned by a handler or the client to an error_type. An error that
// maps to nothing more specific than api_error follows the errors it wraps.
func errorType(err error) string {
	if err == nil {
		return ""
	}
	var wire *jsonrpc.Error
	var coded interface{ ErrorCode() int64 }
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &wire):
		return errorTypeForCode(wire.Code)
	case errors.As(err, &coded):
		return errorTypeForCode(coded.ErrorCode())
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET), errors.Is(err, net.ErrClosed),
		errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_error"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	seen := 0
	for todo := []error{err}; len(todo) > 0 && seen < 32; seen++ {
		e := todo[0]
		todo = todo[1:]
		if kind := errorTypeOf(e); kind != "api_error" {
			return kind
		}
		switch u := e.(type) {
		case interface{ Unwrap() error }:
			if next := u.Unwrap(); next != nil {
				todo = append(todo, next)
			}
		case interface{ Unwrap() []error }:
			todo = append(todo, u.Unwrap()...)
		}
	}
	return "api_error"
}

// errorTypeOf maps one error by its HTTP status and type name, as the Node.js and Python SDKs do.
func errorTypeOf(err error) string {
	status := 0
	switch s := err.(type) {
	case interface{ StatusCode() int }:
		status = s.StatusCode()
	case interface{ HTTPStatusCode() int }:
		status = s.HTTPStatusCode()
	}
	name := strings.ToLower(reflect.TypeOf(err).String())
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(name, p) })
	}
	switch {
	case status == 429 || has("ratelimit", "throttling"):
		return "rate_limit"
	case status == 408 || status == 504 || has("timeout"):
		return "timeout"
	case has("cancel", "abort"):
		return "cancelled"
	case status == 401 || status == 403 || has("authentication", "permissiondenied", "accessdenied"):
		return "auth_error"
	case status == 400 || status == 422 || has("badrequest", "unprocessable", "validationexception"):
		return "invalid_request"
	case has("connection"):
		return "connection_error"
	default:
		return "api_error"
	}
}

// closedList returns the non-empty, unique values plus "other".
func closedList(values []string) []string {
	out := []string{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if !slices.Contains(out, "other") {
		out = append(out, "other")
	}
	return out
}

// boundedMap forgets its least recently set entries past max. Not safe for concurrent use.
type boundedMap[V any] = keyedBoundedMap[string, V]

// keyedBoundedMap supports unambiguous comparable composite keys.
type keyedBoundedMap[K comparable, V any] struct {
	max   int
	order *list.List
	items map[K]*list.Element
	// evicted, when set, sees each value dropped for the cap.
	evicted func(V)
}

type boundedEntry[K comparable, V any] struct {
	key   K
	value V
}

func newBoundedMap[V any](limit int) *boundedMap[V] {
	return newKeyedBoundedMap[string, V](limit)
}

func newKeyedBoundedMap[K comparable, V any](limit int) *keyedBoundedMap[K, V] {
	return &keyedBoundedMap[K, V]{max: limit, order: list.New(), items: map[K]*list.Element{}}
}

func (m *keyedBoundedMap[K, V]) get(k K) (V, bool) {
	if e, ok := m.items[k]; ok {
		return e.Value.(*boundedEntry[K, V]).value, true
	}
	var zero V
	return zero, false
}

func (m *keyedBoundedMap[K, V]) set(k K, v V) {
	if notice := m.setSilent(k, v); notice != nil {
		notice()
	}
}

// setSilent settles eviction under the caller's lock and detaches all callbacks.
func (m *keyedBoundedMap[K, V]) setSilent(k K, v V) func() {
	if e, ok := m.items[k]; ok {
		m.order.Remove(e)
	}
	m.items[k] = m.order.PushBack(&boundedEntry[K, V]{key: k, value: v})
	var evicted []V
	for m.order.Len() > m.max {
		oldest := m.order.Front()
		m.order.Remove(oldest)
		e := oldest.Value.(*boundedEntry[K, V])
		delete(m.items, e.key)
		evicted = append(evicted, e.value)
	}
	if len(evicted) == 0 {
		return nil
	}
	onEvicted := m.evicted
	return func() {
		for _, v := range evicted {
			if onEvicted != nil {
				onEvicted(v)
			}
			limitReached("MCP map cap")
		}
	}
}

func deliverMapNotices(notices []func()) {
	for _, fn := range notices {
		if fn != nil {
			fn()
		}
	}
}

func (m *keyedBoundedMap[K, V]) remove(k K) {
	if e, ok := m.items[k]; ok {
		m.order.Remove(e)
		delete(m.items, k)
	}
}

// each calls f for every entry, least recently set first, until f returns false.
func (m *keyedBoundedMap[K, V]) each(f func(k K, v V) bool) {
	for e := m.order.Front(); e != nil; e = e.Next() {
		be := e.Value.(*boundedEntry[K, V])
		if !f(be.key, be.value) {
			return
		}
	}
}

func (m *keyedBoundedMap[K, V]) size() int { return m.order.Len() }

func (m *keyedBoundedMap[K, V]) clear() {
	m.order.Init()
	m.items = map[K]*list.Element{}
}
