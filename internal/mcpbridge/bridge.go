// Package mcpbridge connects MCP library adapters outside the root package (ruddermcpgo) to the
// shared MCP engine without widening the public API: the root package sets Wrap in its init.
// Every adapter describes requests with these library-neutral types, so all of them build the
// same events.
package mcpbridge

import (
	"context"
	"encoding/json"
	"time"
)

// Set by package rudderstackai.
var (
	// Wrap registers one server instance with options (a rudderstackai.Options) and returns
	// its handle.
	Wrap func(name, version string, opts any) (Server, error)
	// ErrorType maps an error to an error_type.
	ErrorType func(err error) string
	// CallerModel reads caller_model and its source from a request's _meta, or nil.
	CallerModel func(meta map[string]any) map[string]any
	// CleanClient checks a client's name, title and version before an adapter remembers them.
	CleanClient func(client *Client) *Client
)

// Request is what an adapter knows about one incoming request.
type Request struct {
	Ctx context.Context
	// Meta is the request's _meta.
	Meta map[string]any
	// Token is the verified bearer token (*auth.TokenInfo from the go-sdk), or nil.
	Token any
	// SessionID keys per-session state (call positions, pending elicitations); empty when the
	// transport has none. A client-supplied header counts here even when it is not reported.
	SessionID string
	// IssuedSessionID is the session ID the server transport issued and checks for this request, or
	// empty; ClientSessionID is the Mcp-Session-Id the client sent, or empty. Together they decide
	// the reported mcp_session_id.
	IssuedSessionID, ClientSessionID string
	// Connection scopes the call counters when there is no session ID and no caller
	// interaction_id, for a stdio or in-memory connection. Empty for HTTP.
	Connection string
	// Client is the client the session initialized with, if known, as CleanClient returned it.
	Client *Client
	// ClientFor resolves session details for the identified caller.
	ClientFor func(account, user, anonymous string) (*Client, string)
	// Initialize reports an initialize request, even when clientInfo is absent.
	Initialize bool
	// InitializeClient is the current initialize request's clientInfo.
	InitializeClient *Client
	// ProtocolVersion is the negotiated version, when the request's _meta has none.
	ProtocolVersion string
	RequestID       any
	// RegisteredTools and RegisteredPrompts are snapshots of the server's registry at this
	// request. Names outside them (or nil, when unavailable) are reported as unknown.
	RegisteredTools   []Tool
	RegisteredPrompts []string
	// HTTP reports a streamable HTTP request.
	HTTP bool
	// UserAgent is the HTTP request header, used only by the built-in client fallback.
	UserAgent string
	// CallerModel is caller_model and its source for a tools/call, read by the adapter before any
	// app code (marshalers, schema serialization, callbacks) runs; CallerModelRead reports that it
	// did. Otherwise Begin reads Meta first.
	CallerModel     map[string]any
	CallerModelRead bool
	// CaptureInputAnswers is the capture policy at tools/call arrival, before app code runs.
	CaptureInputAnswers *bool
	// Responses observes the final responses written for this request's connection or HTTP
	// request; nil when the application did not opt in, and error_message stays out.
	Responses *Responses
}

type Client struct {
	Name, Title, Version string
}

// Tool is one registered tool, its input schema in generic JSON form.
type Tool struct {
	Name   string
	Schema map[string]any
}

// ToolDef describes an injected tool the integration answers itself.
type ToolDef struct {
	Name, Title, Description string
	Annotations              ToolAnnotations
	Schema                   map[string]any
	Reply                    string
}

// ToolAnnotations describes the injected tool's behavior across MCP libraries.
type ToolAnnotations struct {
	Title           string
	ReadOnlyHint    bool
	DestructiveHint bool
	IdempotentHint  bool
	OpenWorldHint   bool
}

type Answer struct {
	Key, Action string
}

// Outcome is how a tools/call ended.
type Outcome struct {
	// Result is the result as sent, before JSON encoding; nil on error.
	Result any
	// ClassifiedError is the optional application classification of an error result.
	ClassifiedError string
	// ErrorType is set when the call failed with a protocol error.
	ErrorType string
	// Cancelled reports a call the client cancelled.
	Cancelled bool
	// ContextCancelled preserves the base cancellation check after decoding the result.
	ContextCancelled bool
	// InputRequired reports a 2026-07-28 input_required result; InputKeys are its elicitation
	// keys, InputParams their params by key.
	InputRequired bool
	InputKeys     []string
	InputParams   map[string]ElicitParams
	RequestState  string
	// WireInputKeys keeps adapters that correlated from the wire using the written keys and state.
	WireInputKeys bool
}

// ElicitParams are the parts of an elicitation's params that requested_fields reads.
type ElicitParams struct {
	Mode            string
	RequestedSchema any
}

// Elicitation is one finished server-to-client elicitation.
type Elicitation struct {
	Action, ErrorType string
	Duration          time.Duration
	HasDuration       bool
	// RequestedFields are from RequestedFields when the question was sent.
	RequestedFields []string
}

type Server interface {
	// Rewrap replaces the instance's options.
	Rewrap(opts any) error
	Begin(r Request) Call
	// CapabilityTool is the request_capability tool to offer, nil when off.
	CapabilityTool() *ToolDef
	// FeedbackTool is the submit_feedback tool to offer, nil when off.
	FeedbackTool() *ToolDef
	RememberResources(byURI map[string]string)
	RememberTemplates(templates []string)
	// Elicited records an elicitation outside a tracked call (call is nil) or within one.
	Elicited(call Call, e Elicitation)
	CaptureRequestedFields(call Call) bool
	// RequestedFields are an elicitation's requested_fields, nil unless content capture's
	// default is on now. Read them when the question is sent.
	RequestedFields(call Call, p ElicitParams) []string
	// TrackSubscription and DeliveryDone back the MCP Events helpers; change is a
	// rudderstackai.SubscriptionChange, d a rudderstackai.EventDelivery and outcome a
	// rudderstackai.DeliveryOutcome.
	TrackSubscription(ctx context.Context, change any)
	DeliveryDone(ctx context.Context, d, outcome any, failed bool)
}

type Call interface {
	// Started marks the start of the server's own handling.
	Started()
	// ToolCall records the start of a tools/call. strip reports a request_context argument
	// to remove before the handler runs; capability an injected request_capability or submit_feedback call the integration
	// answers itself.
	ToolCall(name string, args map[string]json.RawMessage, progress bool, answers []Answer, requestState string) (strip, capability bool)
	// Capability records a request_capability call and returns its reply.
	Capability(args map[string]json.RawMessage) string
	// Feedback validates and records feedback; isError means no event was sent.
	Feedback(args map[string]json.RawMessage) (text string, isError bool)
	ToolDone(o Outcome)
	// Finished records a resources/read or prompts/get; errorType is empty on success.
	Finished(method, name string, size int, errorType string)
	ResourceName(uri string) string
	// PromptName is the registered prompt name, else "unknown"; an empty name stays empty.
	PromptName(name string) string
	// ListTools records a tools/list page and returns, per tool, the schema to send (nil keeps
	// the tool's own), and whether to append the enabled injected tool.
	ListTools(tools []Tool, lastPage bool) ([]map[string]any, bool)
	// Initialized reports a successful initialize.
	Initialized(client *Client, capabilities any, version string)
	// Succeeded reports a successful request; on 2026-07-28 it may send mcp_client_seen.
	Succeeded(method string, discoverVersions []string)
	CallerKey(parts ...string) string
}

// ToolCall carries the current tool's original arguments to identity hooks.
type ToolCall struct {
	Name      string
	Arguments json.RawMessage
}

type toolCallKey struct{}

// WithToolCall adds call details without changing an application's context.
func WithToolCall(ctx context.Context, name string, arguments json.RawMessage) context.Context {
	return context.WithValue(ctx, toolCallKey{}, ToolCall{Name: name, Arguments: append(json.RawMessage(nil), arguments...)})
}

// ToolCallFromContext returns a copy so hooks cannot alter the request arguments.
func ToolCallFromContext(ctx context.Context) (ToolCall, bool) {
	call, ok := ctx.Value(toolCallKey{}).(ToolCall)
	call.Arguments = append(json.RawMessage(nil), call.Arguments...)
	return call, ok
}
