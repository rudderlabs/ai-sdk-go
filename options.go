package rudderstackai

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	analytics "github.com/rudderlabs/analytics-go/v4"

	"github.com/rudderlabs/ai-sdk-go/internal/capture"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Transport values for [Options.Transport], as sent in mcp_client_seen.
const (
	TransportStdio          = "stdio"
	TransportStreamableHTTP = "streamable_http"
	TransportSSE            = "sse"
)

// Identity is who a request is for, as returned by [Options.Identify].
type Identity struct {
	// State uses original identified values even when emitted IDs are capped.
	stateAccountID, stateUserID, stateAnonymousID, stateOAuthClientID string
	// UserID is the OAuth subject. Defaults to the token's UserID.
	UserID string
	// AnonymousID is used when there is no UserID. Defaults to "ai_system".
	AnonymousID string
	// AccountID is the workspace or tenant, sent as account_id.
	AccountID string
	// OAuthClientID is the registered OAuth app behind the token.
	OAuthClientID string
	// TokenScopes are the granted scopes. Default to the token's scopes.
	TokenScopes []string
	// AuthMethod is, for example, "oauth", "api_key" or "none". Defaults to "oauth" with a
	// token, else "none".
	AuthMethod string
	// Country is a coarse country, if you derive one from the request IP. The IP is never sent.
	Country string
}

// RequestContextOptions configures the optional request_context argument, off by default.
type RequestContextOptions struct {
	// Enabled adds request_context to tool schemas and removes it before the tool runs.
	// The zero value leaves schemas and arguments unchanged.
	Enabled bool
	// Intents is the closed list the agent picks intent from; "other" is always added. Without
	// a list, intent is not offered. Applies only when Enabled is true. Avoid sensitive
	// categories: the label alone can reveal them.
	Intents []string
	// DisableUserSentiment stops offering user_sentiment (negative, neutral, positive).
	// Applies only when Enabled is true.
	DisableUserSentiment bool
}

// CapabilityRequestOptions configures the injected request_capability tool.
//
// Deprecated: use FeedbackRequestOptions with Options.FeedbackRequests.
type CapabilityRequestOptions struct {
	// Capabilities are the known gaps the agent picks from, for example "bulk_export";
	// "other" is always added.
	Capabilities []string
}

// FeedbackRequestOptions configures the opt-in injected submit_feedback tool.
type FeedbackRequestOptions struct {
	// Capabilities are the known gaps for feature_request; "other" is always added.
	Capabilities []string
	// Arguments are extra optional string arguments, name to description, for example "workspace_id".
	// Identify reads them with ToolCallFromContext; the SDK never sends their values itself.
	Arguments map[string]string
}

// ToolEventRule turns calls of one tool into a customer-named track event. For idempotent write
// tools, use a result-aware When predicate to count actual writes: created:false, status "skipped",
// "already_*" or "blocked" may be successful no-op results. Apply the same rules to every endpoint
// exposing those tools (stdio, authenticated HTTP and stateless HTTP, for example).
//
//	ToolEventRule{Event: "audience_created", When: func(_ map[string]any, result any) bool {
//		value, ok := result.(map[string]any)
//		return ok && value["created"] == true
//	}}
type ToolEventRule struct {
	// Event is the event name, for example "audience_created". Names starting with "ai_" or
	// "mcp_" are reserved.
	Event string
	// Properties returns extra properties from the call's arguments (without injected
	// request_context when enabled; unchanged when off or declared by the tool)
	// and result (structuredContent, else the single text block parsed as JSON). SDK-owned
	// property names are ignored. If it panics, or its output would take the event over the
	// 30,000-byte properties budget, the event is sent without them.
	Properties func(args map[string]any, result any) map[string]any
	// When sends the event only when it returns true. It sees the same arguments and decoded
	// result as Properties. Nil sends the event for every call, including failures and no-ops;
	// there is no automatic success or write check. If it panics, the event is not sent.
	When func(args map[string]any, result any) bool
}

// EventRules declares customer-named events.
type EventRules struct {
	// Tools maps a tool name to its rule.
	Tools map[string]ToolEventRule
}

// Options configures [WrapMCPServer].
type Options struct {
	// Analytics is the RudderStack client. Required.
	Analytics analytics.Client
	// Identify maps a request's verified bearer token (nil without auth) to the user and
	// workspace. Called once per request; if it fails or panics, the request is anonymous.
	// ToolCallFromContext(ctx) exposes the current tool name and original arguments.
	Identify func(ctx context.Context, token *auth.TokenInfo) (Identity, error)
	// ClientInfo resolves client name and version only when initialize, per-call metadata
	// and session state provide none, before remembered clients. Panics are swallowed.
	ClientInfo func(ctx context.Context, token *auth.TokenInfo) (name, version string)
	// ClientInfoFallback resolves client name and version only when initialize, per-call
	// metadata, session state and ClientInfo provide none. Remembered clients take
	// precedence only on non-initialize requests. Panics are swallowed. Its result feeds
	// mcp_client_seen under the same conditions as ClientInfo. Without a result, HTTP
	// requests fall back to the User-Agent; the raw header is never sent.
	ClientInfoFallback func(ctx context.Context, token *auth.TokenInfo) (name, version string)
	// ClassifyToolError classifies an isError result. Only spec MCP error categories are used;
	// panics and other values fall back to status and argument validation.
	ClassifyToolError func(toolName string, result *mcp.CallToolResult) string
	// ResolveToolName names the tool a registered tool dispatches to (a run tool that takes the real
	// tool's name as an argument), sent as resolved_tool_name on mcp_tool_called. Called once per
	// tools/call of a registered tool with a copy of the call's arguments as sent (without the injected
	// request_context). Empty sends nothing; a value outside [A-Za-z0-9_./-]{1,128} or masked by the
	// built-in rules is sent as "unknown". Panics are swallowed.
	ResolveToolName func(toolName string, args map[string]any) string
	// EventRules declares tool events. Names starting with "ai_" or "mcp_" are rejected.
	EventRules EventRules
	// RequestContext configures the optional request_context argument, off by default.
	RequestContext RequestContextOptions
	// ClientSeenWindow is the window in which a (client, OAuth client, user) is reported once
	// by mcp_client_seen, per server name and process. Also sets remembered client expiry
	// at initialize receipt time; later changes do not affect existing entries. Zero means 24 hours.
	ClientSeenWindow time.Duration
	// CaptureContent sends masked call_reason and capability_detail capped at 200 characters,
	// and feedback_text capped at 2000. Failed requests also carry error_message (masked, 200
	// characters) when the final response is observed: see ObserveMCPTransport,
	// ruddermcpgo.ObserveHTTP and ruddermcpgo.ObserveStdio. False (the default) follows the global
	// setting ([WithCaptureContent], [WithContentCapture]); turn it off for this server with
	// ContentCapture: &ContentCapture{Default: Ptr(false)}.
	CaptureContent bool
	// ContentCapture is the policy per kind (CallReason, FeedbackText, ErrorMessage); unset keys
	// fall back to CaptureContent, then to the global setting, read on every request.
	ContentCapture *ContentCapture
	// CapabilityRequests adds the request_capability tool, recorded as
	// mcp_capability_requested. Nil (the default) leaves it out.
	//
	// Deprecated: use FeedbackRequests.
	CapabilityRequests *CapabilityRequestOptions
	// FeedbackRequests adds submit_feedback, recorded as mcp_feedback_submitted.
	// Nil leaves it out. Cannot be combined with CapabilityRequests.
	FeedbackRequests *FeedbackRequestOptions
	// MCPEvents enables the experimental MCP Events helpers [TrackMCPEventSubscription] and
	// [WrapMCPEventSender]. Off by default.
	MCPEvents bool
	// Transport names the transport for mcp_client_seen. Streamable HTTP is detected; stdio
	// and SSE cannot be told apart from inside the server, so set TransportStdio or
	// TransportSSE for those.
	Transport string
	// ServerName overrides the name read from the server, sent as server_name. State is kept
	// per server name, so give each distinct server its own name.
	ServerName string
	// Redact runs after the built-in masking of call_reason, capability_detail and feedback_text, for what
	// the patterns cannot catch.
	// If it returns an error or panics, the field is not sent.
	Redact func(text string) (string, error)
	// DisableRedaction turns redaction off: the built-in masking and Redact.
	DisableRedaction bool
}

// options is the validated form of Options.
type options struct {
	Options
	rules                map[string]ToolEventRule
	intents              []string
	userSentiment        bool
	capabilities         []string
	feedbackCapabilities []string
	feedbackArguments    map[string]string
	// name is ServerName, else reflectedName (the server's own), else "unknown".
	name          string
	reflectedName string
	// rawVersion is the server's own version as given; version is its normalised form. A rewrap
	// normalises rawVersion again, never version, so a cap ending in white space keeps it.
	rawVersion string
	version    string
}

// resolveName sets the server name and version from the server's own.
func (o *options) resolveName(reflected, version string) {
	o.reflectedName, o.rawVersion, o.version = reflected, version, capID(version)
	o.name = capID(o.ServerName)
	if o.name == "" {
		o.name = capID(reflected)
	}
	if o.name == "" {
		o.name = "unknown"
	}
}

// capture is the content capture policy in force now: the global setting, then this server's.
func (o *options) capture() capture.Resolved {
	var on *bool
	if o.CaptureContent {
		on = Ptr(true)
	}
	return capture.Resolve(cfg().captureLevel(), capture.Level(on, o.ContentCapture))
}

// mask masks one opt-in text field; ok is false when it must not be sent.
func (o *options) mask(text string) (out string, ok bool) {
	if o.DisableRedaction {
		return text, true
	}
	if out, ok = MaskText(text); !ok {
		return "", false
	}
	if o.Redact == nil || out == redactionTimedOut {
		return out, true
	}
	var redacted string
	if !callback("Options.Redact", func() (err error) { redacted, err = o.Redact(out); return err }) {
		return "", false
	}
	return redacted, true
}

func normalizeOptions(o Options) (*options, error) {
	if o.Analytics == nil {
		return nil, errors.New("rudderstackai: Options.Analytics is required")
	}
	if o.CapabilityRequests != nil && o.FeedbackRequests != nil {
		return nil, errors.New("rudderstackai: Options.CapabilityRequests and Options.FeedbackRequests cannot both be set")
	}
	if o.ClientSeenWindow < 0 {
		return nil, errors.New("rudderstackai: Options.ClientSeenWindow must not be negative")
	}
	if o.ClientSeenWindow == 0 {
		o.ClientSeenWindow = 24 * time.Hour
	}
	switch o.Transport {
	case "", TransportStdio, TransportStreamableHTTP, TransportSSE:
	default:
		return nil, fmt.Errorf("rudderstackai: unknown Options.Transport %q", o.Transport)
	}
	rules := map[string]ToolEventRule{}
	for tool, rule := range o.EventRules.Tools {
		if rule.Event == "" {
			return nil, fmt.Errorf("rudderstackai: EventRules.Tools[%q]: event must be a non-empty string", tool)
		}
		if strings.HasPrefix(rule.Event, "ai_") || strings.HasPrefix(rule.Event, "mcp_") {
			return nil, fmt.Errorf("rudderstackai: EventRules.Tools[%q]: event names starting with ai_ or mcp_ are reserved (%s)", tool, rule.Event)
		}
		rules[tool] = rule
	}
	n := &options{Options: o, rules: rules, userSentiment: !o.RequestContext.DisableUserSentiment}
	n.ContentCapture = capture.Clone(o.ContentCapture) // read on every request: not the caller's values
	if len(o.RequestContext.Intents) > 0 {
		n.intents = closedList(o.RequestContext.Intents)
	}
	if o.CapabilityRequests != nil {
		n.capabilities = closedList(o.CapabilityRequests.Capabilities)
	}
	if o.FeedbackRequests != nil {
		n.feedbackCapabilities = closedList(o.FeedbackRequests.Capabilities)
		for name := range o.FeedbackRequests.Arguments {
			if name == "" || name == requestContext || slices.Contains(feedbackFields, name) {
				return nil, fmt.Errorf("rudderstackai: FeedbackRequests.Arguments: %q is empty or already used by the SDK", name)
			}
		}
		n.feedbackArguments = maps.Clone(o.FeedbackRequests.Arguments)
	}
	return n, nil
}

// identity calls Identify and fills the defaults. A failing or panicking Identify makes the
// request anonymous: no user or scopes, not even the token's.
func (o *options) identity(ctx context.Context, token *auth.TokenInfo) (id Identity) {
	failed := false
	if o.Identify != nil {
		if !callback("Options.Identify", func() (err error) { id, err = o.Identify(ctx, token); return err }) {
			id, failed = Identity{}, true
		}
	}
	if token != nil && !failed {
		if id.UserID == "" {
			id.UserID = token.UserID
		}
		if id.TokenScopes == nil {
			id.TokenScopes = token.Scopes
		}
	}
	if id.AuthMethod == "" {
		id.AuthMethod = "none"
		if token != nil {
			id.AuthMethod = "oauth"
		}
	}
	id.stateAccountID, id.stateUserID, id.stateAnonymousID, id.stateOAuthClientID = id.AccountID, id.UserID, id.AnonymousID, id.OAuthClientID
	id.UserID, id.AnonymousID, id.AccountID = capID(id.UserID), capID(id.AnonymousID), capID(id.AccountID)
	id.OAuthClientID, id.AuthMethod, id.Country = capID(id.OAuthClientID), capLabel(id.AuthMethod), capLabel(id.Country)
	if id.TokenScopes != nil {
		scopes := make([]string, 0, len(id.TokenScopes))
		for _, s := range id.TokenScopes {
			if s = strings.TrimSpace(s); s != "" {
				scopes = append(scopes, s)
			}
		}
		id.TokenScopes = names(scopes)
	}
	return id
}
