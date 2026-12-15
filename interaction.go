package rudderstackai

import (
	"cmp"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	analytics "github.com/rudderlabs/analytics-go/v4"

	"github.com/rudderlabs/ai-sdk-go/internal/capture"
	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

// InteractionOptions configures [StartInteraction] and [RunInteraction].
type InteractionOptions struct {
	// UserID is your user ID. Falls back to the context ([WithValues]).
	UserID string
	// AnonymousID is used when there is no user ID. Falls back to the context.
	AnonymousID string
	// ConversationID is the conversation (thread, chat) ID. Minted when missing: every event
	// needs one.
	ConversationID string
	// OneShot uses the interaction ID when no explicit or context conversation ID exists. Default false.
	OneShot bool
	// InteractionID replaces the generated UUID. To join MCP server events through
	// com.rudderstack/interaction_id, use a UUID or 32 hex digits: MCP servers ignore other shapes.
	InteractionID string
	// Feature is the AI feature, for example "support_bot".
	Feature string
	// Surface is where the user met the AI. Falls back to the context.
	Surface Surface
	// Intent is what the user wants, when known up front, for example "refund_request".
	Intent string
	// TraceID links the interaction to a trace (Langfuse, LangSmith, OpenTelemetry). Defaults to
	// what [WithTraceIDFrom] finds in the context, such as the active OpenTelemetry span's trace.
	// MCP servers keep it from com.rudderstack/trace_id only as a UUID or 32 hex digits.
	TraceID string
	// Trigger is TriggerUser (the default) or TriggerSystem for app-initiated runs.
	Trigger Trigger
	// AccountID is the customer, workspace or tenant the work is for. Falls back to the context.
	AccountID string
	// OnBehalfOf is the human who requested or owns the work; not the actor. Falls back to the
	// context.
	OnBehalfOf string
	// AgentVersion names the app release or configuration; Variant names its experiment arm.
	AgentVersion string
	Variant      string
	// TriggerSource is why the run started: "schedule", "webhook", "slack", "queue", "agent"...
	TriggerSource string
	// TaskName is the job or task being run, for example "alert-triage".
	TaskName string
	// TriggerEventID is the ID of the update that started the run, for example the event_id of an
	// MCP Events delivery.
	TriggerEventID string
	// ParentInteractionID is the interaction that started this one: agent hand-offs, sub-tasks.
	ParentInteractionID string
	// Resume continues a paused run from the snapshot [Interaction.Pause] returned, in this or
	// another process: its IDs, identity and background fields win over these options, no prompt
	// event or ai_task_started is sent, and its pause count and paused time carry on to the final
	// answer. Its message context and cookie session carry on too: Context (else the context's)
	// wins for the keys it sets.
	Resume *PausedInteraction
	// Analytics is the RudderStack client for this interaction. Wins over the context and the
	// global client.
	Analytics analytics.Client
	// CaptureContent overrides the global setting for this interaction: every kind of text.
	CaptureContent *bool
	// ContentCapture overrides the global setting per kind; unset keys fall back to
	// CaptureContent, then to the global setting. See [ContentCapture].
	ContentCapture *ContentCapture
	// ToolBreakdown overrides the global setting for this interaction.
	ToolBreakdown *bool
	// Classify classifies this interaction when a classifier is configured. Default: on for
	// user-triggered interactions, off for system-triggered ones.
	Classify *bool
	// Context is extra message context merged into every event of this interaction.
	Context map[string]any
	// Request is the incoming request, whose RudderStack JavaScript SDK cookies supply identity.
	Request *http.Request
	// Cookies is the same cookies as a raw Cookie header. Wins over Request.
	Cookies string
	// CookieValues is the same cookies by name (raw values). Wins over Cookies.
	CookieValues map[string]string
	// IdentityFromCookies overrides the global setting for this interaction.
	IdentityFromCookies *bool

	// InputMethod is how the prompt was entered, for example "text", "voice" or "button".
	InputMethod string
	// PromptText is the user's prompt. Sent as prompt_text only with content capture on.
	PromptText string
	// NoPromptEvent skips ai_user_prompt_created (sent by default for user-triggered
	// interactions).
	NoPromptEvent bool
	// AttachmentCount is the number of files attached to the prompt. Never names or content.
	AttachmentCount *int
	// AttachmentTypes are the kinds attached: image, audio, video, pdf, or file for any other
	// document (unknown kinds become file). Each kind is sent once.
	AttachmentTypes []string

	// startedAt is when an integration that opens the interaction after the fact saw it start.
	startedAt time.Time
	// adapterAnalytics is the client an integration was set up with.
	adapterAnalytics analytics.Client
}

// LLMCall is one model call (or several aggregated ones) reported into an interaction.
type LLMCall struct {
	spanSource  *hook.SpanSource
	wrapperSpan *Span
	httpStatus  int
	// Credits overrides the configured credit pricing hook. Nil means unknown.
	Credits *float64
	// CallPurpose, FallbackUsed and BYOK are app-set call details.
	CallPurpose        string
	FallbackUsed, BYOK *bool
	// StartedAt, EndedAt and FirstTokenAt describe observed call boundaries. EndedAt defaults to now.
	// With StartedAt set, a successful call's FirstTokenAt within the call also marks the answer's first token.
	StartedAt, EndedAt, FirstTokenAt time.Time
	// Provider as an OpenTelemetry gen_ai.provider.name value (openai, anthropic, aws.bedrock).
	Provider string
	// Model that served the call (or the requested model when the provider reports none).
	// Claude IDs are reported without cloud prefixes, deployment versions or snapshot dates.
	Model string
	// RequestedModel is the model the application asked for; sent only when another model
	// served the call.
	RequestedModel string
	// InputTokens includes cached and cache-write tokens.
	InputTokens  int
	OutputTokens int
	// ReasoningTokens (a subset of OutputTokens); nil when the provider reports none.
	ReasoningTokens *int
	// CachedInputTokens are cache-read input tokens (a subset of InputTokens).
	CachedInputTokens int
	// CacheWriteTokens are cache-write input tokens (a subset of InputTokens).
	CacheWriteTokens int
	// CacheWrite1hTokens are Anthropic 1-hour cache writes (a subset of CacheWriteTokens).
	CacheWrite1hTokens int
	// CostUSD is a cost the provider, gateway or framework reported. Wins over estimated prices.
	CostUSD *float64
	// ServiceTier as the provider reports it (default, flex, priority, batch...); normalised to
	// batch, flex, standard, fast or other.
	ServiceTier string
	// ServerToolCalls counts provider-hosted tool calls billed per call, by kind: {"web_search": 2}.
	ServerToolCalls map[string]int
	// CallCount is the number of calls this record stands for. Zero means 1.
	CallCount int
	// ErrorCount is the failed calls of an aggregate. Nil: CallCount when ErrorType is set.
	ErrorCount *int
	// AgentName labels the agent or step in usage_breakdown.
	AgentName string
	// ResponseID is the provider response ID; a repeated ID is counted once.
	ResponseID   string
	FinishReason string
	// ErrorType is set for a failed call, which stays unpriced unless CostUSD is given.
	ErrorType string
	// UsageUnknown marks tokens as unknown or partial, so the call stays unpriced.
	UsageUnknown bool
	// Integration reporting the call; the first one tags every event of the interaction.
	// Empty means manual. "tracing" identifies a span report, which can match an
	// overlapping wrapper report even when there is no shared ResponseID.
	Integration string
	// OutputText is the answer text for a classifier or evaluator. A tracing report also supplies
	// response_text when content capture is on and End supplies no ResponseText.
	OutputText string
	// InputMessages is what was sent on this call (system prompt, history, tool results) as GenAI
	// messages. OutputToolCalls are the tool calls the model requested. With OutputText they are
	// sent as input_messages, input_truncated, output_text and output_tool_calls, only with
	// [WithLLMCallEvents] and content capture, masked like prompt_text.
	InputMessages   []GenAIMessage
	OutputToolCalls []GenAIToolCall
}

// capLocked queues a notice, once per interaction; unlock reports it after publishing usage.
func (i *Interaction) capLocked() {
	if !i.capped {
		i.capped = true
		i.capPending = true
	}
}

// foldCallLocked folds a call past MaxCallsPerInteraction into its usage group's overflow
// record, so totals and usage_breakdown keep counting without storing the call.
func (i *Interaction) foldCallLocked(r *recordedCall) {
	foldCallInto(r, &i.overflow)
}

func foldCallInto(r *recordedCall, calls *[]*recordedCall) {
	var dst *recordedCall
	for _, c := range *calls {
		if c.agentName == r.agentName && c.callPurpose == r.callPurpose && c.provider == r.provider && c.model == r.model && c.requestedModel == r.requestedModel && c.serviceTier == r.serviceTier {
			dst = c
			break
		}
	}
	if dst == nil {
		first := *r // a copy: lastCall and lastOK may point at r
		*calls = append(*calls, &first)
		return
	}
	dst.order = r.order
	if (dst.credits == nil && dst.errorType == "") || (r.credits == nil && r.errorType == "") {
		dst.uncredited = true
	}
	if r.credits != nil {
		dst.credits = Ptr(round8(derefFloat(dst.credits) + *r.credits))
	}
	dst.callCount += r.callCount
	dst.errorCount += r.errorCount
	dst.inputTokens += r.inputTokens
	dst.outputTokens += r.outputTokens
	if r.reasoningTokens != nil {
		dst.reasoningTokens = Ptr(derefInt(dst.reasoningTokens) + *r.reasoningTokens)
	}
	dst.cachedInputTokens += r.cachedInputTokens
	dst.cacheWriteTokens += r.cacheWriteTokens
	dst.cacheWrite1 += r.cacheWrite1
	if dst.serverToolCallCount > 0 && dst.serverToolCostUSD == nil {
		dst.feesUnknown = true
	}
	if r.serverToolCallCount > 0 {
		dst.serverToolCallCount += r.serverToolCallCount
		if r.serverToolCostUSD == nil {
			dst.feesUnknown = true
		} else {
			dst.serverToolCostUSD = Ptr(round8(derefFloat(dst.serverToolCostUSD) + *r.serverToolCostUSD))
		}
	}
	if dst.costUSD == nil && dst.errorType == "" {
		dst.unpriced = true
	}
	switch {
	case r.costUSD != nil:
		dst.costUSD = Ptr(round8(derefFloat(dst.costUSD) + *r.costUSD))
		dst.costSource = leastCertainCost(dst.costSource, r.costSource)
	case r.errorType == "":
		dst.unpriced = true
	}
	// Read as one call by the totals: successful when any was.
	if r.errorType == "" {
		dst.errorType = ""
	}
}

// foldToolLocked counts a tool call past MaxCallsPerInteraction in its tool_breakdown identity,
// with its outcome, and returns that identity's group.
func (i *Interaction) foldToolLocked(t *recordedTool) *recordedTool {
	for _, g := range i.toolOverflow {
		if g.name == t.name && g.mcpServer == t.mcpServer && g.parentTool == t.parentTool && g.agentName == t.agentName {
			g.calls += t.calls
			foldRecord(g, t)
			return g
		}
	}
	g := asFoldedTotals(t)
	i.toolOverflow = append(i.toolOverflow, g)
	return g
}

// asFoldedTotals is a copy of t with its outcome moved into folded group totals. A settled call kept
// past the cap restores into its group, so it is written this way: released readers ignore those
// keys, as they ignored that outcome.
func asFoldedTotals(t *recordedTool) *recordedTool {
	g := new(recordedTool)
	*g = *t
	g.err, g.errorType, g.duration = nil, "", nil
	g.foldErrors, g.foldErrorTypes, g.foldMeasured, g.foldMS, g.foldMaxMS = nil, nil, 0, 0, 0
	foldRecord(g, t)
	return g
}

// foldedCall is a tool call folded past the cap whose ID routes a later outcome to its group.
type foldedCall struct {
	group            *recordedTool
	failed, measured bool
}

// fold adds the call's outcome to its group once, by mergeToolResult's rule: a failure sticks
// (its first category counts) and the first measured duration wins.
func (f *foldedCall) fold(failed *bool, errorType string, d *time.Duration) {
	g := f.group
	if failed != nil {
		if g.foldErrors == nil {
			g.foldErrors = new(int)
		}
		if *failed && !f.failed {
			*g.foldErrors++
			addFoldErrorType(g, normalizeToolErrorType(errorType), 1)
		}
		f.failed = f.failed || *failed
	}
	if d != nil && *d >= 0 && !f.measured {
		f.measured = true
		ms := float64(*d) / float64(time.Millisecond)
		g.foldMeasured++
		g.foldMS += ms
		g.foldMaxMS = max(g.foldMaxMS, ms)
	}
}

// foldRecord adds a record's outcome to a folded group's totals, as toolBreakdown counts it.
func foldRecord(g, t *recordedTool) {
	failures := 0
	if t.err != nil && *t.err {
		failures += t.calls
		addFoldErrorType(g, cmp.Or(t.errorType, "api_error"), t.calls)
	}
	if t.foldErrors != nil {
		failures += *t.foldErrors
	}
	for errorType, n := range t.foldErrorTypes {
		addFoldErrorType(g, errorType, n)
	}
	if t.err != nil || t.foldErrors != nil {
		if g.foldErrors == nil {
			g.foldErrors = new(int)
		}
		*g.foldErrors += failures
	}
	measured, ms, maxMS := 0, 0.0, 0.0
	if t.duration != nil {
		ms = float64(*t.duration) / float64(time.Millisecond)
		measured, maxMS = t.calls, ms
	}
	if t.foldMeasured > 0 {
		measured += t.foldMeasured
		ms += t.foldMS
		maxMS = max(maxMS, t.foldMaxMS)
	}
	if measured > 0 {
		g.foldMeasured += measured
		g.foldMS += ms
		g.foldMaxMS = max(g.foldMaxMS, maxMS)
	}
}

func addFoldErrorType(g *recordedTool, errorType string, n int) {
	if g.foldErrorTypes == nil {
		g.foldErrorTypes = map[string]int{}
	}
	g.foldErrorTypes[errorType] += n
}

// routeFoldedLocked remembers a folded call's ID so a later report adds its outcome to its group.
// Insertion order, oldest evicted first, as countToolIDLocked.
func (i *Interaction) routeFoldedLocked(id string, f foldedCall) {
	limit := cfg().limits.MaxCallsPerInteraction
	if id == "" || limit < 1 {
		return
	}
	if i.foldedByID == nil {
		i.foldedByID = map[string]foldedCall{}
	}
	if _, known := i.foldedByID[id]; !known {
		i.foldedIDs = append(i.foldedIDs, id)
	}
	i.foldedByID[id] = f
	for len(i.foldedIDs) > limit {
		delete(i.foldedByID, i.foldedIDs[0])
		i.foldedIDs = i.foldedIDs[1:]
	}
}

// countToolIDLocked remembers an ID an earlier segment counted, so a later report of it cannot
// count it again. Insertion order, oldest evicted first; adding a known ID changes nothing.
func (i *Interaction) countToolIDLocked(id string) {
	limit := cfg().limits.MaxCallsPerInteraction
	if id == "" || limit < 1 {
		return
	}
	if _, ok := i.countedToolSet[id]; ok {
		return
	}
	if i.countedToolSet == nil {
		i.countedToolSet = map[string]struct{}{}
	}
	i.countedToolSet[id] = struct{}{}
	i.countedToolIDs = append(i.countedToolIDs, id)
	for len(i.countedToolIDs) > limit {
		delete(i.countedToolSet, i.countedToolIDs[0])
		i.countedToolIDs = i.countedToolIDs[1:]
	}
}

// ignoredToolLocked: a report for an ID an earlier segment counted creates no record.
func (i *Interaction) ignoredToolLocked(id string) bool {
	if id == "" || i.toolsByID[id] != nil {
		return false
	}
	_, counted := i.countedToolSet[id]
	return counted
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// ToolCall is one tool call the model made, for [Interaction.RecordToolCalls].
type ToolCall struct {
	// StructuredCandidate marks a matching response call to the request's forced single named tool.
	// Provider integrations set this; final End excludes it only without a result or emitted event.
	StructuredCandidate bool
	// ID is the provider tool-call ID: a call already recorded under it is merged, not counted
	// again.
	ID string
	// Name is the tool name. Flat mcp__server__tool names are split.
	Name string
	// MCPServer is the MCP server of an MCP tool. Usually inferred from mcp__server__tool.
	MCPServer string
	// ParentTool is the enclosing tool of a nested or sub-agent tool.
	ParentTool string
	// AgentName is the agent that made the call.
	AgentName string
	// Error says whether the call failed, when known.
	Error *bool
	// ErrorType is a fixed error category of a failed call.
	ErrorType string
	// Duration is the measured execution time; never an estimate.
	Duration *time.Duration
	// StartedAt is the start of a tracing tool execution; used to resume a paused run.
	StartedAt time.Time
	// Args are the call's arguments, given to declared tool rules only; never sent.
	Args any
	// Result is the tool's output, given to declared tool rules only; never sent. Seeing one
	// settles the call.
	Result any
}

// ToolResult is the outcome of a tool call, for [Interaction.RecordToolResult].
type ToolResult struct {
	Error     *bool
	ErrorType string
	Duration  *time.Duration
	// Result is the observed output. Nil means absent; json.RawMessage("null") represents explicit JSON null.
	Result any
}

// EndOptions configures [Interaction.End].
type EndOptions struct {
	// Status is the final status. Derived from the recorded calls when empty.
	// StatusError with ErrorType "app_error" preserves the latest call's provider failure
	// classification. A successful retry clears that failure; other explicit statuses and
	// more specific error types override the derived outcome.
	Status    ResponseStatus
	ErrorType string
	// PauseReason is what a paused run waits for. Defaults to PauseOther.
	PauseReason PauseReason
	// BlockReason explains a StatusBlocked answer; defaults to BlockOther.
	BlockReason BlockReason
	// ClientDisconnected: the client went away before the answer finished.
	ClientDisconnected bool
	// ResponseText is the answer. Sent as response_text only with content capture on.
	ResponseText string
	// ExtraProperties are custom properties for ai_response_received. SDK-owned names are
	// ignored.
	ExtraProperties map[string]any

	// endReason is set when the SDK ends the interaction itself (end_reason).
	endReason string
	// afterPause makes a wrapper-owned terminal end wait for an in-flight pause instead of being dropped.
	afterPause bool
	// preferCallError lets a task callback's generic error use a settled provider failure.
	preferCallError bool
}

// PauseOptions configures [Interaction.Pause].
type PauseOptions struct {
	// Reason is what the run waits for (pause_reason). Defaults to PauseOther.
	Reason PauseReason
	// ResponseText is what the run said before it paused, such as the question. Sent as
	// response_text only with content capture on.
	ResponseText string
	// ExtraProperties are custom properties for this ai_response_received. SDK-owned names are
	// ignored.
	ExtraProperties map[string]any
}

// PausedInteraction is a paused run, as JSON: store it with the run's own state and pass it as
// [InteractionOptions.Resume] or [TaskOptions.Resume] to continue the same interaction later, in
// any process. Except for PauseToken, keys match the event properties.
type PausedInteraction struct {
	invalidSnapshot bool
	// PauseToken identifies this specific pause for saved-context routing in the same process.
	// Older snapshots without it still restore, without linking a saved context or paused slot.
	PauseToken     string  `json:"pause_token,omitempty"`
	InteractionID  string  `json:"interaction_id"`
	ConversationID string  `json:"conversation_id"`
	Trigger        Trigger `json:"trigger"`
	// PauseCount is the pauses so far, this one included.
	PauseCount int `json:"pause_count"`
	// TotalPausedMS is the time spent paused before this pause.
	TotalPausedMS int64 `json:"total_paused_ms"`
	// PausedAt is when this pause started (Unix milliseconds).
	PausedAt            int64      `json:"paused_at"`
	UserID              string     `json:"user_id,omitempty"`
	AnonymousID         string     `json:"anonymous_id,omitempty"`
	Feature             string     `json:"feature,omitempty"`
	Surface             Surface    `json:"surface,omitempty"`
	AccountID           string     `json:"account_id,omitempty"`
	OnBehalfOf          string     `json:"on_behalf_of,omitempty"`
	AgentVersion        string     `json:"agent_version,omitempty"`
	Variant             string     `json:"variant,omitempty"`
	Confidence          Confidence `json:"confidence,omitempty"`
	CompactionCount     int        `json:"compaction_count,omitempty"`
	TriggerSource       string     `json:"trigger_source,omitempty"`
	TaskName            string     `json:"task_name,omitempty"`
	TriggerEventID      string     `json:"trigger_event_id,omitempty"`
	ParentInteractionID string     `json:"parent_interaction_id,omitempty"`
	Intent              string     `json:"intent,omitempty"`
	TraceID             string     `json:"trace_id,omitempty"`
	SDKTraceID          string     `json:"sdk_trace_id,omitempty"`
	// Primary and OutcomeHint use Node's object encoding; readers also accept legacy lists.
	Primary     any    `json:"primary,omitempty"`
	OutcomeHint any    `json:"outcome_hint,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
	Integration string `json:"integration,omitempty"`
	// SeenResponseIDs retains provider/response ID pairs already counted.
	SeenResponseIDs [][2]string `json:"seen_response_ids,omitempty"`
	// LastFailedCallType retains the latest failed model call's category for resumed RunTask errors.
	LastFailedCallType string `json:"last_failed_call_type,omitempty"`
	// PendingCalls and PendingTools carry usage accepted after the paused segment closed.
	PendingCalls []map[string]any `json:"pending_calls,omitempty"`
	PendingTools []map[string]any `json:"pending_tools,omitempty"`
	// ReportCount orders reports independently of aggregate call totals.
	ReportCount *int `json:"report_count,omitempty"`
	// SuccessfulCallSequence is the report number of the latest successful call.
	SuccessfulCallSequence *int `json:"successful_call_sequence,omitempty"`
	// PendingCompactions carries compactions recorded after the paused response captured totals.
	PendingCompactions *int `json:"pending_compactions,omitempty"`
	// CallSequence is the model calls reported across all segments, so call_index continues after
	// restoration. Written only with WithLLMCallEvents and above 0.
	CallSequence *int `json:"call_sequence,omitempty"`
	// CountedToolIDs are the tool-call IDs earlier segments counted, oldest first: a later report
	// for one adds no count or event, as in process.
	CountedToolIDs []string `json:"counted_tool_ids,omitempty"`
	// Context is the message context as events send it, without the cookie session and the keys
	// the SDK sets itself; left out from 32,768 bytes of JSON, which no event can carry. On restore
	// the restoring call's context wins and Context fills only the keys it does not set.
	Context map[string]any `json:"context,omitempty"`
	// SessionID is the session ID read from RudderStack cookies: context.sessionId after a restore
	// unless the context sets one, and the spans' session.id.
	SessionID int64 `json:"session_id,omitempty"`
}

// sdkContextKeys are message context keys the SDK sets itself: never written to a snapshot or
// restored from one. An outer layer's wrapperLibrary is app data and stays: emit nests it inside
// this SDK's own.
var sdkContextKeys = []string{"library"}

// restoredFill is the snapshot's message context as the restored interaction keeps it: a deep copy
// without the SDK's own keys, nil when nothing is left. It fills only the keys the restoring
// call's context does not set, at every send.
func restoredFill(saved map[string]any) map[string]any {
	if len(saved) == 0 {
		return nil
	}
	out, _ := deepCopyJSON(appValueMap(saved)).(map[string]any)
	for _, key := range sdkContextKeys {
		delete(out, key)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// fillContext is own over fill: own wins per key, fill only fills gaps. Own itself when there is no fill.
func fillContext(own, fill map[string]any) map[string]any {
	if len(fill) == 0 {
		return own
	}
	out := maps.Clone(fill)
	for k := range own {
		delete(out, k)
	}
	maps.Copy(out, own)
	return out
}

// messageContext is the message context events send: the restoring call's live context over the
// snapshot's, then the session. Without a snapshot context it is the one built at start.
func (i *Interaction) messageContext() map[string]any {
	return i.messageContextWalk(false)
}

func (i *Interaction) messageContextWalk(spanContent bool) map[string]any {
	if len(i.ctxFill) == 0 {
		return appValueMapWalk(i.msgContext, i.msgContext, i.ctxRoots, spanContent)
	}
	roots := contextRoots(i.ctxFill, i.ctxFill, nil)
	for k, root := range contextRoots(i.ctxOwn, i.ctxOwn, i.ctxRoots) {
		roots[k] = root
	}
	m := withSessionID(fillContext(i.ctxOwn, i.ctxFill), i.sessionID)
	return appValueMapWalk(m, m, roots, spanContent)
}

// snapshotContext is the message context in the JSON form events send it, without the cookie
// session and the keys the SDK sets itself. It can run app MarshalJSON: never call it under i.mu.
func (i *Interaction) snapshotContext() (form map[string]any, sessionHidden bool) {
	raw := i.msgContext
	if len(i.ctxFill) > 0 {
		raw = fillContext(i.ctxOwn, i.ctxFill)
	}
	_, sessionSet := raw["sessionId"]
	// A resumed span cannot classify a payload whose marker the walk cut, so the snapshot omits it.
	msgContext := i.messageContextWalk(true)
	_, sessionKept := msgContext["sessionId"]
	sessionHidden = sessionSet && !sessionKept
	if len(msgContext) == 0 {
		return nil, sessionHidden
	}
	leave := i.enterCallback(false) // a serializer that pauses is refused, as during delivery
	defer leave()
	out := map[string]any{}
	for k, v := range msgContext {
		// withSessionID added the cookie session, which the snapshot keeps as session_id.
		if slices.Contains(sdkContextKeys, k) || (k == "sessionId" && i.sessionID != 0 && v == any(i.sessionID)) {
			continue
		}
		// Values the events drop (and report) are dropped here too.
		if c, ok := jsonSafe(v); ok {
			out[k] = c
		} else if k == "sessionId" {
			// The app's key hides the cookie session in events; the restore must not bring it back.
			sessionHidden = true
		}
	}
	if len(out) == 0 {
		return nil, sessionHidden
	}
	// No event can carry a larger one: fitMessage drops it.
	if b, err := compactJSON(out); err != nil || len(b) >= maxMessageBytes {
		return nil, sessionHidden
	}
	return out, sessionHidden
}

// resumeFrom applies a Resume snapshot's fields to o; false (with a warning) when it is not one.
func resumeFrom(o *InteractionOptions) bool {
	r := o.Resume
	if r == nil {
		return false
	}
	if r.InteractionID == "" || r.ConversationID == "" ||
		(r.Trigger != TriggerUser && r.Trigger != TriggerSystem) ||
		!validPendingSnapshot(r) || r.PauseCount < 1 || int64(r.PauseCount) > 9007199254740991 ||
		r.TotalPausedMS < 0 || r.TotalPausedMS > 9007199254740991 || r.PausedAt < 0 || r.PausedAt > 9007199254740991 {
		warnOnce("invalid-resume", "Resume: not a paused interaction snapshot; starting a new interaction", 0)
		return false
	}
	o.InteractionID, o.ConversationID, o.Trigger = r.InteractionID, r.ConversationID, r.Trigger
	o.UserID, o.AnonymousID, o.Feature, o.Surface = r.UserID, r.AnonymousID, r.Feature, r.Surface
	o.AccountID, o.OnBehalfOf, o.TriggerSource, o.TaskName = r.AccountID, r.OnBehalfOf, r.TriggerSource, r.TaskName
	o.AgentVersion, o.Variant = r.AgentVersion, r.Variant
	o.TriggerEventID, o.ParentInteractionID, o.Intent, o.TraceID = r.TriggerEventID, r.ParentInteractionID, r.Intent, r.TraceID
	return true
}

type recordedCall struct {
	spanSource                                       *hook.SpanSource
	callEventEmitted                                 bool
	answerText                                       string
	answerFiltered                                   bool
	spanID                                           string
	finishSpan                                       func()
	startedAt, endedAt                               time.Time
	fromSpan, twinMatched, usageUnknown              bool
	callEventPending                                 bool
	pricingRevision                                  int
	pricingActive                                    bool
	reportSequence                                   int
	creditsExplicit                                  bool
	costExplicit                                     bool
	costSource                                       string
	credits                                          *float64
	callPurpose                                      string
	fallbackUsed, byok                               *bool
	latency, ttft                                    *time.Duration
	uncredited                                       bool
	provider, model, requestedModel, agentName       string
	rawModel                                         string
	callCount, errorCount                            int
	inputTokens, outputTokens                        int
	reasoningTokens                                  *int
	cachedInputTokens, cacheWriteTokens, cacheWrite1 int
	serviceTier                                      string
	serverToolCallCount                              int
	serverToolCostUSD, costUSD                       *float64
	finishReason, errorType, responseID              string
	// callIndex is the 1-based order of the call in its interaction (the first call a folded or
	// aggregate report stands for); content is its masked input and output until the event is sent.
	callIndex int
	content   *callContent
	// order is its stamp in the segment's order of model and tool calls.
	order int
	// firstTokenAt is a successful report's first token, the answer's too while the call stays successful;
	// zero (none) is before any segment start.
	firstTokenAt time.Time
	// Past MaxCallsPerInteraction, calls are folded into an overflow record per group: unpriced
	// (a successful call had no cost) and feesUnknown (server-tool fees missing) then stick.
	unpriced, feesUnknown bool
}

type recordedTool struct {
	structuredCandidate, resultSeen, eventEmitted       bool
	rawName, name, mcpServer, parentTool, agentName, id string
	calls                                               int
	err                                                 *bool
	errorType                                           string
	duration                                            *time.Duration
	args, result                                        any
	argsContent, resultContent                          captureReport
	hasResult, settled, fired                           bool
	ruleOutcome                                         *toolRuleOutcome
	// agentKey is its own agent, else the latest model call's when it was recorded: that agent's
	// next call settles the wait. order is its place in the segment; carried tools restart at 0.
	agentKey string
	order    int
	// keyCall is the stamp of the model call whose agent it took (0: none, or its own agent), so a
	// merge that names that agent re-keys it.
	keyCall int
	// capped: recorded past the cap but possibly waiting on an approval, so kept for a pause to carry.
	// Until then it counts by identity only, with its outcome but no event, as folded tools do.
	capped bool
	// A folded group's totals: failures among its calls with a known outcome (nil when none was
	// known) by category, and its measured calls' count, summed and longest milliseconds. The
	// group's own err, errorType and duration stay unset.
	foldErrors        *int
	foldErrorTypes    map[string]int
	foldMeasured      int
	foldMS, foldMaxMS float64
	// unkeyed: restored from a snapshot written before agent_key, so keyed by its own agent.
	unkeyed bool
	// outputFailure: the vendor output convention failed the call (api_error).
	outputFailure bool
}

type pendingEvent struct {
	event string
	props func() map[string]any
	at    time.Time
	// rates is the snapshot a fitted event was sampled under, when pinned.
	rates  map[string]float64
	pinned bool
}

type primarySelection struct {
	model, provider string
	calls           int
	persistent      bool
}

type outcomeHint struct {
	status      ResponseStatus
	errorType   string
	calls       int
	pauseReason PauseReason
}

// Interaction is one user prompt and the one answer it gets, however many model calls, tools or
// agents that takes. Integrations report each call into the interaction carried by the request
// context; it sends ai_user_prompt_created, a response for each pause and one final response. Safe for
// concurrent use.
type Interaction struct {
	callbackEntries  map[uint64]uint64
	pricingTokens    map[uint64][]*pricingReservation
	callbackMu       sync.Mutex
	callbackCallers  map[uint64]int
	pricingCount     int
	pricingSettled   *sync.Cond
	pausePricingWait time.Duration

	agentVersion, variant                                                  string
	confidence                                                             Confidence
	compactions                                                            int
	id, conversationID, userID, anonymousID, feature                       string
	surface                                                                Surface
	trigger                                                                Trigger
	accountID, onBehalfOf, triggerSource, taskName, triggerEventID, parent string
	toolBreakdown, classify                                                bool
	// capture is the content capture policy, resolved when the interaction started.
	capture           capture.Resolved
	explicitAnalytics analytics.Client
	msgContext        map[string]any
	// ctxRoots keeps each supplying app root until the event walk.
	ctxRoots appRoots
	// ctxOwn is the restoring call's context (or the enclosing one), live; ctxFill the snapshot's
	// own copy, which fills only its gaps. Both nil unless the snapshot carried a context.
	ctxOwn, ctxFill map[string]any
	sessionID       int64
	// pauseContext is the snapshot context taken when the current pause started; pauseContextSet
	// says it was. Guarded by mu.
	pauseContext    map[string]any
	pauseContextSet bool
	// pauseSessionHidden: the app's sessionId key hides the cookie session and the form leaves it out.
	pauseSessionHidden bool
	// scope is the context values in effect when it started, restored by JoinInteraction.
	scope *contextValues
	// resumed: continued from a Resume snapshot.
	resumed bool
	// pauseToken names the snapshot's paused slot; a fresh token is minted for each pause.
	// Guarded by open.mu; snapshot reads also hold mu, as does holdPausedSlot when writing it.
	pauseToken string
	// cont, once a snapshot of this run is restored in this process, names its newest segment.
	cont atomic.Pointer[continuation]
	// untracked: refused at MaxOpenInteractions; it and its calls are not tracked.
	untracked bool
	// retirementCapPending defers pruning's map notice until Pause releases i.mu.
	retirementCapPending bool
	// opened and elem place it among the open interactions (guarded by open.mu).
	opened time.Time
	// ownerOrder preserves lookup precedence across pause and resume (guarded by open.mu).
	ownerOrder uint64
	// pauseCleanup: the paused-slot cleanup is registered for this object (guarded by open.mu).
	pauseCleanup bool
	elem         *list.Element

	mu sync.Mutex
	// started is the start of the current segment: the run, or its latest resume.
	started time.Time
	// pausedAt is when the current pause started; zero while running.
	pausedAt               time.Time
	pausing                bool
	pauseGuard             atomic.Bool   // checked before mu, including callback reentry
	pendingMu              sync.Mutex    // orders pauseGuard release against pendingEnd
	pendingEnd             *EndOptions   // wrapper end that arrived mid-pause; sent when the pause finishes
	pendingDone            chan struct{} // closed once pendingEnd is delivered; RunTask's flush waits on it
	pendingRunning         int           // queued ends being delivered; pendingDone stays until zero
	pauseCount             int
	pausedTotal            time.Duration
	adapterAnalytics       analytics.Client
	intent, outcome        string
	traceID                string
	sdkTraceID             string
	restored               bool // from a snapshot: the request context never supplies the trace ID
	integration            string
	ended                  bool
	ending                 bool // capture callbacks may record calls while finalization is in progress
	firstToken             time.Duration
	calls                  []*recordedCall
	callCount              int
	successfulCallSequence int
	lastCall, lastOK       *recordedCall
	acceptedCall           *recordedCall // its length cap no longer decides the outcome (AcceptOutput)
	lastFailedCallType     string
	isTask                 bool
	seen                   map[string]*recordedCall
	tools                  []*recordedTool
	overflow               []*recordedCall // calls past MaxCallsPerInteraction, one per usage group
	pendingOverflowCalls   []*recordedCall // un-emitted overflow usage behind the call barrier
	toolOverflow           []*recordedTool // tool calls past it, one per tool_breakdown identity
	capped                 bool
	capPending             bool
	buildErrors            []error
	toolsByID              map[string]*recordedTool
	countedToolIDs         []string              // IDs earlier segments counted, oldest first, at most MaxCallsPerInteraction
	countedToolSet         map[string]struct{}   // same IDs, for lookup
	foldedByID             map[string]foldedCall // this segment's tool calls folded with an ID, for later outcomes
	foldedIDs              []string              // same IDs, oldest first, at most MaxCallsPerInteraction
	primary                *primarySelection
	hint                   *outcomeHint
	clientDisconnected     bool
	disconnected           func() bool
	pending                []pendingEvent
	outbox                 []outgoing
	settled                bool
	beforeEnd              []func()
	spanParents            map[string]string
	spanParentOrder        []string
	eventClock             func() time.Time
	prompt, answer         string
	spanAnswer             string // opt-in response text of the last successful span call
	messages               any
	background             chan struct{}
	// Sources remain identifiable even when their call is folded into totals.
	answerSource, spanAnswerSource *recordedCall

	// callErrors are errors wrapped calls failed with, newest last, so the app returning one
	// keeps its call's error_type.
	callErrors []callError

	// callSeq is the calls reported so far across pauses: the base of call_index.
	callSeq int

	// order is that of the latest model or tool call in this segment, agentCalls that of each
	// agent's latest model call, and lastAgent the latest call's agent ("" when it had none).
	order      int
	agentCalls map[string]int
	lastAgent  string
}

type callError struct {
	err       error
	errorType string
}

// maxCallErrors bounds callErrors; the newest are kept.
const maxCallErrors = 8

// noteCallError remembers the error a wrapped call failed with, as recorded under errorType.
func (i *Interaction) noteCallError(err error, errorType string) {
	if err == nil || errorType == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.callErrors) == maxCallErrors {
		i.callErrors = i.callErrors[1:]
	}
	i.callErrors = append(i.callErrors, callError{err, errorType})
}

// answerErrorType is the error_type of an answer the app's code ended with err: a wrapped call's
// own error keeps that call's type, anything else is classified ([appErrorType]).
func (i *Interaction) answerErrorType(err error) string {
	i.mu.Lock()
	noted := slices.Clone(i.callErrors)
	i.mu.Unlock()
	for n := len(noted) - 1; n >= 0; n-- {
		if errors.Is(err, noted[n].err) {
			return noted[n].errorType
		}
	}
	return appErrorType(err)
}

// continuation is shared by the segments of one run restored from its snapshots in this process,
// so a context saved before a restore follows the run without keeping every segment alive.
type continuation struct{ current atomic.Pointer[Interaction] }

// continueAs makes next, restored from i's snapshot, the segment that contexts carrying i or an
// earlier segment report into, as in Node.js. Called under open.mu.
func (i *Interaction) continueAs(next *Interaction) {
	if i == nil || i == next {
		return
	}
	c := i.cont.Load()
	if c == nil {
		c = &continuation{}
		i.cont.Store(c)
	}
	c.current.Store(next)
	next.cont.Store(c)
}

// latest is the newest segment of i's run in this process: i, unless its snapshot was restored
// here. A restored segment that ended stays the newest, so later calls are separate answers.
func (i *Interaction) latest() *Interaction {
	if i == nil {
		return nil
	}
	if c := i.cont.Load(); c != nil {
		if next := c.current.Load(); next != nil {
			return next
		}
	}
	return i
}

// ID is the interaction ID (interaction_id): return it to your client for feedback events.
func (i *Interaction) ID() string { return i.id }

func (i *Interaction) ConversationID() string { return i.conversationID }

func (i *Interaction) Trigger() Trigger { return i.trigger }

// Ended reports whether ai_response_received was sent.
func (i *Interaction) Ended() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.ended
}

func surfaceOf(s Surface) Surface {
	if s == "" {
		return ""
	}
	if surfaces[s] {
		return s
	}
	warnOnce("invalid-surface", fmt.Sprintf("invalid surface of type %T; not sent", s), 0)
	return ""
}

func first(values ...string) string {
	return cmp.Or(values...)
}

func boolOr(v *bool, fallback bool) bool {
	if v != nil {
		return *v
	}
	return fallback
}

func newInteraction(ctx context.Context, o InteractionOptions) *Interaction {
	snapshot := o.Resume
	resumed := resumeFrom(&o)
	c := cfg()
	cv := valuesFrom(ctx)
	if cv == nil {
		cv = &contextValues{}
	}
	header := o.Cookies
	if header == "" {
		header = requestCookies(o.Request)
	}
	in := identityInputs{
		userID: o.UserID, anonymousID: o.AnonymousID,
		cookies: rudderstackCookies(header, o.CookieValues), fromCookies: o.IdentityFromCookies,
		newInteraction: true,
	}
	if resumed {
		in.fromCookies = Ptr(false) // the snapshot's identity wins, and this request's session is not its
	}
	id := resolveIdentity(in, cv, c)
	trigger := o.Trigger
	if trigger != TriggerSystem {
		trigger = TriggerUser
	}
	now := time.Now()
	started := now
	if !o.startedAt.IsZero() && o.startedAt.Before(now) {
		started = now.Add(-now.Sub(o.startedAt))
	}
	msgContext := o.Context
	roots := contextRoots(msgContext, msgContext, nil)
	if msgContext == nil {
		msgContext, roots = cv.appContext(), cv.appRoots()
	}
	var ctxOwn, ctxFill map[string]any
	if resumed {
		id.sessionID = snapshot.SessionID
		ctxFill = restoredFill(snapshot.Context)
		if _, set := snapshot.Context["sessionId"]; set {
			if _, kept := ctxFill["sessionId"]; !kept {
				// A cut stored override still hides the cookie session, including when
				// nothing else remains to fill or a later JSON restore loses the key.
				id.sessionID = 0
			}
		}
		if ctxFill != nil {
			ctxOwn = msgContext
			msgContext = fillContext(ctxOwn, ctxFill)
		}
	}
	analyticsClient := o.Analytics
	if analyticsClient == nil {
		analyticsClient = cv.analytics
	}
	interactionID := first(o.InteractionID, uuid.NewString())
	conversationID := first(o.ConversationID, cv.conversationID)
	if conversationID == "" {
		if o.OneShot {
			conversationID = interactionID
		} else {
			conversationID = uuid.NewString()
		}
	}
	i := &Interaction{
		scope:             valuesFrom(ctx),
		id:                interactionID,
		conversationID:    conversationID,
		userID:            id.userID,
		anonymousID:       id.anonymousID,
		sessionID:         id.sessionID,
		feature:           first(o.Feature, cv.feature),
		surface:           first2(surfaceOf(o.Surface), surfaceOf(cv.surface)),
		trigger:           trigger,
		accountID:         first(o.AccountID, cv.accountID),
		onBehalfOf:        first(o.OnBehalfOf, cv.onBehalfOf),
		agentVersion:      first(o.AgentVersion, cv.agentVersion),
		variant:           first(o.Variant, cv.variant),
		triggerSource:     o.TriggerSource,
		taskName:          o.TaskName,
		triggerEventID:    o.TriggerEventID,
		parent:            o.ParentInteractionID,
		capture:           capture.Resolve(c.captureLevel(), capture.Level(o.CaptureContent, o.ContentCapture)),
		toolBreakdown:     boolOr(o.ToolBreakdown, c.toolBreakdown),
		classify:          boolOr(o.Classify, trigger == TriggerUser),
		explicitAnalytics: analyticsClient,
		adapterAnalytics:  o.adapterAnalytics,
		msgContext:        withSessionID(msgContext, id.sessionID),
		ctxRoots:          roots,
		ctxOwn:            ctxOwn,
		ctxFill:           ctxFill,
		started:           started,
		intent:            o.Intent,
		traceID:           o.TraceID,
		seen:              map[string]*recordedCall{},
		toolsByID:         map[string]*recordedTool{},
		agentCalls:        map[string]int{},
		firstToken:        -1,
		disconnected:      cv.disconnected,
		resumed:           resumed,
	}
	if resumed {
		i.pauseToken = snapshot.PauseToken
		i.userID, i.anonymousID = snapshot.UserID, snapshot.AnonymousID
		i.feature, i.surface = snapshot.Feature, surfaceOf(snapshot.Surface)
		i.accountID, i.onBehalfOf = snapshot.AccountID, snapshot.OnBehalfOf
		i.agentVersion, i.variant = snapshot.AgentVersion, snapshot.Variant
		i.confidence, i.compactions = snapshot.Confidence, nonNegative(snapshot.CompactionCount)
		if snapshot.PendingCompactions != nil {
			i.compactions = *snapshot.PendingCompactions
		}
		i.outcome, i.integration = snapshot.Outcome, snapshot.Integration
		i.restored = true
		i.pauseCount = max(snapshot.PauseCount, 0)
		for _, pair := range snapshot.SeenResponseIDs {
			if _, exists := i.seen[pair[0]+"\x00"+pair[1]]; exists {
				continue
			}
			if len(i.seen) >= cfg().limits.MaxCallsPerInteraction {
				break
			}
			i.seen[pair[0]+"\x00"+pair[1]] = nil
		}
		i.restorePending(snapshot)
		i.pausedTotal = time.Duration(max(snapshot.TotalPausedMS, 0))*time.Millisecond +
			max(now.Sub(time.UnixMilli(snapshot.PausedAt)), 0)
	}
	i.fillTraceID(ctx)
	return i
}

func first2(a, b Surface) Surface {
	return cmp.Or(a, b)
}

// fillTraceID takes the trace ID [WithTraceIDFrom] finds in the context, unless one is set.
func (i *Interaction) fillTraceID(ctx context.Context) {
	i.mu.Lock()
	needed := i.traceID == "" && !i.ended && !i.restored && ctx != nil
	i.mu.Unlock()
	if !needed {
		return
	}
	if from := cfg().traceIDFrom; from != nil {
		var traceID string
		callback("WithTraceIDFrom", func() error { traceID = from(ctx); return nil })
		i.mu.Lock()
		if i.traceID == "" && !i.ended {
			i.traceID = traceID
		}
		i.mu.Unlock()
	}
}

func (i *Interaction) analytics() analytics.Client {
	if i.explicitAnalytics != nil {
		return i.explicitAnalytics
	}
	if i.adapterAnalytics != nil {
		return i.adapterAnalytics
	}
	return cfg().analytics
}

// StartInteraction starts an interaction and, for a user-triggered one, holds its
// ai_user_prompt_created until the first model call. Pass the returned context to the model
// calls, then call [Interaction.End].
//
//	ctx, in := rudderstackai.StartInteraction(ctx, rudderstackai.InteractionOptions{UserID: id})
//	defer in.End(rudderstackai.EndOptions{})
func StartInteraction(ctx context.Context, o InteractionOptions) (context.Context, *Interaction) {
	if ctx == nil {
		ctx = context.Background()
	}
	var i *Interaction
	safely(func() {
		sweepExpired()
		i = newInteraction(ctx, o)
		register(i)
	})
	if i == nil || i.untracked {
		// Untracked (tracking failed, or MaxOpenInteractions): a detached interaction keeps the
		// caller's code working, and its calls are not tracked either.
		if i == nil {
			i = &Interaction{id: uuid.NewString(), conversationID: uuid.NewString(), trigger: TriggerUser, ended: true, untracked: true, seen: map[string]*recordedCall{}, toolsByID: map[string]*recordedTool{}}
		}
		return context.WithValue(ctx, keyInteraction, i), i
	}
	i.mu.Lock()
	if i.keepsTextLocked() && o.PromptText != "" {
		i.prompt = o.PromptText
	}
	i.mu.Unlock()
	if !o.NoPromptEvent && i.trigger == TriggerUser && !i.resumed {
		i.emitPrompt(o)
	}
	return context.WithValue(ctx, keyInteraction, i), i
}

// RunInteraction runs fn with a new interaction in its context (and the interaction's identity
// as context values), then ends it. An error returned by fn ends it with an error status and is
// returned unchanged; a panic ends it the same way (app_error for a value that is not an error)
// and continues to panic. An error no wrapped call failed with and that carries no provider
// signal (integration error type, error code, HTTP status) is app_error.
//
//	err := rudderstackai.RunInteraction(ctx, rudderstackai.InteractionOptions{UserID: id},
//		func(ctx context.Context, in *rudderstackai.Interaction) error {
//			_, err := client.Chat.Completions.New(ctx, params)
//			return err
//		})
func RunInteraction(ctx context.Context, o InteractionOptions, fn func(context.Context, *Interaction) error) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = WithValues(ctx, ContextValues{
		UserID: o.UserID, AnonymousID: o.AnonymousID, ConversationID: o.ConversationID, Feature: o.Feature,
		Surface: o.Surface, AccountID: o.AccountID, OnBehalfOf: o.OnBehalfOf, AgentVersion: o.AgentVersion, Variant: o.Variant, Analytics: o.Analytics,
		Context: o.Context, Request: o.Request, Cookies: o.Cookies, CookieValues: o.CookieValues,
	})
	if o.IdentityFromCookies != nil {
		cv := *valuesFrom(ctx)
		cv.identityFromCookies = o.IdentityFromCookies
		ctx = context.WithValue(ctx, keyValues, &cv)
	}
	ctx, i := StartInteraction(ctx, o)
	if i.resumed {
		cv := *valuesFrom(ctx)
		cv.userID, cv.anonymousID, cv.conversationID = i.userID, i.anonymousID, i.conversationID
		cv.feature, cv.surface = i.feature, i.surface
		cv.accountID, cv.onBehalfOf = i.accountID, i.onBehalfOf
		cv.agentVersion, cv.variant = i.agentVersion, i.variant
		cv.cookies, cv.disconnected = nil, nil
		cv.identityFromCookies = Ptr(false)
		// What an in-process run's scope holds: the app context (the snapshot's filling its gaps at
		// every send), never the cookie session, which only helpers' own events add.
		cv.contextFill, cv.contextRoots, cv.sessionID = i.ctxFill, i.ctxRoots, i.sessionID
		ctx = context.WithValue(ctx, keyValues, &cv)
	} else if cv := valuesFrom(ctx); cv != nil && cv.sessionID != 0 {
		// An enclosing restored run's session is not this run's, for its helpers either.
		c := *cv
		c.sessionID = 0
		ctx = context.WithValue(ctx, keyValues, &c)
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		r := recover()
		t := "app_error"
		if e, ok := r.(error); ok {
			t = i.answerErrorType(e)
		}
		i.End(EndOptions{Status: statusForErrorType(t), ErrorType: t, afterPause: true})
		// nil: runtime.Goexit (t.FailNow), which must keep unwinding rather than become a panic.
		if r != nil {
			panic(r)
		}
	}()
	err = fn(ctx, i)
	completed = true
	if err != nil {
		t := i.answerErrorType(err)
		i.End(EndOptions{Status: statusForErrorType(t), ErrorType: t, afterPause: true, preferCallError: true})
		return err
	}
	// A paused run stays open for its resume.
	if !i.Paused() {
		i.End(EndOptions{})
	}
	return nil
}

// SetIntent sets the intent. After the prompt event was sent it lands on ai_response_received
// only.
func (i *Interaction) SetIntent(intent string) {
	i.mu.Lock()
	i.intent = intent
	i.mu.Unlock()
}

// SetOutcome sets the outcome (for example "resolved", "escalated") before the interaction ends.
func (i *Interaction) SetOutcome(outcome string) {
	i.mu.Lock()
	i.outcome = outcome
	i.mu.Unlock()
}

// SetTraceID links the interaction to a trace in Langfuse, LangSmith or OpenTelemetry.
func (i *Interaction) SetTraceID(traceID string) {
	i.mu.Lock()
	i.traceID = traceID
	i.mu.Unlock()
}

func (i *Interaction) emitPrompt(o InteractionOptions) {
	attachments := -1
	if o.AttachmentCount != nil && *o.AttachmentCount >= 0 {
		attachments = *o.AttachmentCount
	}
	var kinds []string
	for _, t := range o.AttachmentTypes {
		if t == "" {
			continue
		}
		k := strings.ToLower(t)
		if !attachmentKinds[k] {
			k = "file"
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	// Masked now, outside the lock.
	var promptText string
	var promptOK bool
	if o.PromptText != "" && i.capture.AnswerText {
		promptText, promptOK = redactText(o.PromptText)
	}
	i.mu.Lock()
	defer i.unlock()
	i.sendLocked("ai_user_prompt_created", func() map[string]any {
		p := i.baseLocked()
		put(p, "input_method", o.InputMethod)
		if attachments >= 0 {
			p["attachment_count"] = attachments
		}
		if len(kinds) > 0 {
			p["attachment_types"] = kinds
		}
		put(p, "intent", i.intent)
		if promptOK {
			p["prompt_text"] = promptText
		}
		return p
	})
}

func nonNegative(n int) int { return max(n, 0) }

// enrichRepeatLocked prices new metadata against the retained response's usage. Lock held.
func (i *Interaction) enrichRepeatLocked(earlier *recordedCall, call LLMCall, hook CreditsFunc) {
	// Same-source repeats can supply answer text; successful calls can also accept late credits.
	if call.ErrorType == "" && call.Integration != "tracing" {
		i.keepAnswerLocked(call.OutputText, false)
	}
	if call.Credits != nil && earlier.errorType == "" {
		earlier.credits = creditsOf(call.Credits)
		earlier.creditsExplicit = true
	}
	enriches := (earlier.agentName == "" && call.AgentName != "") ||
		(earlier.callPurpose == "" && call.CallPurpose != "") ||
		(call.FallbackUsed != nil && (earlier.fallbackUsed == nil || *earlier.fallbackUsed != *call.FallbackUsed)) ||
		(call.BYOK != nil && (earlier.byok == nil || *earlier.byok != *call.BYOK))
	if !enriches {
		return
	}
	agent, purpose := first(earlier.agentName, call.AgentName), first(earlier.callPurpose, call.CallPurpose)
	fallback, byok := earlier.fallbackUsed, earlier.byok
	if call.FallbackUsed != nil {
		fallback = copyCreditPointer(call.FallbackUsed)
	}
	if call.BYOK != nil {
		byok = copyCreditPointer(call.BYOK)
	}
	credits := creditsOf(call.Credits)
	if earlier.errorType == "cancelled" {
		credits = nil
	}
	explicit := credits != nil
	priced := false
	if credits == nil && earlier.errorType != "" && (earlier.errorType != "cancelled" || earlier.creditsExplicit) {
		credits = earlier.credits
	}
	earlier.pricingRevision++
	// Publish before unlocking so nested repeats see the combined metadata.
	named := earlier.agentName == "" && agent != ""
	earlier.agentName, earlier.callPurpose = agent, purpose
	if named {
		i.restampCallLocked(earlier)
	}
	earlier.fallbackUsed, earlier.byok = fallback, byok
	if credits == nil && !earlier.creditsExplicit && !earlier.pricingActive && hook != nil && earlier.errorType == "" && !earlier.usageUnknown {
		for attempt := 0; attempt < 3; attempt++ {
			if earlier.errorType != "" || earlier.usageUnknown {
				credits = nil
				break
			}
			if earlier.creditsExplicit {
				return
			}
			version := earlier.pricingRevision
			basis := CreditCall{
				Provider: earlier.provider, Model: first(earlier.rawModel, earlier.model),
				InputTokens: earlier.inputTokens, OutputTokens: earlier.outputTokens,
				ReasoningTokens: earlier.reasoningTokens, CachedInputTokens: earlier.cachedInputTokens,
				CacheWriteTokens: earlier.cacheWriteTokens, ServiceTier: earlier.serviceTier,
				CostUSD: earlier.costUSD, CostSource: earlier.costSource, CallCount: earlier.callCount,
				AgentName: earlier.agentName, CallPurpose: earlier.callPurpose, FallbackUsed: earlier.fallbackUsed, BYOK: earlier.byok,
			}
			earlier.pricingActive = true
			earlier.credits = nil
			i.mu.Unlock()
			var failed bool
			priced = true
			credits, failed = priceCreditsAttempt(hook, basis)
			i.mu.Lock()
			earlier.pricingActive = false
			if earlier.errorType != "" || earlier.usageUnknown {
				credits = nil
				break
			}
			if failed || version == earlier.pricingRevision {
				break
			}
			if attempt == 2 {
				credits = nil
				i.mu.Unlock()
				i.settlePricing()
				report("credits_unstable", "credits", fmt.Errorf("pricing basis changed during three credits attempts"))
				i.mu.Lock()
			}
		}
	}
	if i.ended || !slices.Contains(i.calls, earlier) {
		return
	}
	if priced && earlier.errorType != "" {
		credits = nil
	}
	if !earlier.creditsExplicit {
		earlier.credits, earlier.creditsExplicit = credits, explicit
	}
	if !i.pausedAt.IsZero() || i.pausing {
		return
	}
	i.emitReadyCallsLocked()
}

// RecordCall reports one model call (or CallCount aggregated calls). It returns false when the
// call was ignored: a repeated provider response ID, or the interaction already ended.
// A merged wrapper is accepted so it can record tools; a merged span returns false.
func (i *Interaction) RecordCall(call LLMCall) (recorded bool) {
	safely(func() { recorded = i.recordCall(call) })
	return recorded
}

func (i *Interaction) recordCall(call LLMCall) bool {
	leave := i.enterCallback(cfg().credits != nil)
	defer leave()
	call.FallbackUsed = copyCreditPointer(call.FallbackUsed)
	call.BYOK = copyCreditPointer(call.BYOK)
	c := cfg()
	// Freeze the provider boundary before pricing or waiting for the interaction lock.
	if !call.StartedAt.IsZero() && call.EndedAt.IsZero() {
		call.EndedAt = time.Now()
	}
	call.Provider = routedProvider(call.Provider, call.Model)
	call.RequestedModel = routedModel(call.RequestedModel, call.Model)
	// Masked before the lock, so an event never holds unmasked content and the redact hook runs
	// outside it; sent and dropped with the call event.
	var content *callContent

	i.mu.Lock()
	// Sent on the call event only with LLMCalls; a wrapper span may carry it without.
	eventContent := i.capture.LLMCalls && !i.untracked && !i.ended && c.emitLLMCalls
	i.mu.Unlock()
	build := eventContent
	if call.wrapperSpan != nil {
		build = call.wrapperSpan.capturesContent()
		eventContent = call.wrapperSpan.llmCalls
	}
	if build {
		content = captureCallContent(call.InputMessages, call.OutputText, call.OutputToolCalls)
	}
	i.mu.Lock()
	defer func() { i.settlePricing(); i.unlockSpan(func() { finishWrapperSpan(call.wrapperSpan, call, content) }) }()
	if i.ended {
		debugf("call reported after interaction ended", "interaction_id", i.id)
		return false
	}
	i.settled = true
	if i.integration == "" {
		i.integration = call.Integration
	}
	if call.ResponseID != "" {
		if earlier, seen := i.seen[call.Provider+"\x00"+call.ResponseID]; seen && earlier == nil {
			return false
		}
	}
	if call.ResponseID != "" {
		earlier := i.seen[call.Provider+"\x00"+call.ResponseID]
		if earlier != nil && (earlier.fromSpan == (call.Integration == "tracing") || earlier.twinMatched) {
			i.enrichRepeatLocked(earlier, call, c.credits)
			return false
		}
	}
	input, output := nonNegative(call.InputTokens), nonNegative(call.OutputTokens)
	var reasoning *int
	if call.ReasoningTokens != nil {
		// Never more than output, which already holds it, unless output is 0: a call with
		// reasoning has output, so 0 means its total is unknown.
		r := nonNegative(*call.ReasoningTokens)
		if output > 0 {
			r = min(r, output)
		}
		reasoning = &r
	}
	cacheWrite := nonNegative(call.CacheWriteTokens)
	tier := normalizeServiceTier(call.Provider, call.ServiceTier)
	serverTools := map[string]int{}
	serverToolCalls := 0
	for kind, n := range call.ServerToolCalls {
		if n > 0 {
			serverTools[kind] = n
			serverToolCalls += n
		}
	}
	var cost, serverToolCost *float64
	var costSource string
	if call.CostUSD != nil && validRate(*call.CostUSD) {
		cost = Ptr(*call.CostUSD)
		costSource = costReported
	}
	costExplicit := cost != nil
	if call.ErrorType == "" && cost == nil && !call.UsageUnknown {
		if priced, fees, source := priceCall(call.Provider, call.Model, input, output, nonNegative(call.CachedInputTokens), cacheWrite, min(nonNegative(call.CacheWrite1hTokens), cacheWrite), tier, serverTools); source != "" {
			cost, serverToolCost, costSource = &priced, fees, source
		}
	}
	callCount := max(call.CallCount, 1)
	pricingCallCount := callCount
	// Price aggregate twins with the shared count and authoritative usage.
	twinKey := recordedCall{
		provider: call.Provider, model: canonicalModel(call.Model), responseID: call.ResponseID, agentName: call.AgentName,
		fromSpan: call.Integration == "tracing", startedAt: call.StartedAt, endedAt: call.EndedAt,
	}
	pricingTwin := i.callTwinLocked(&twinKey)
	if pricingTwin != nil {
		pricingCallCount = max(callCount, pricingTwin.callCount)
	}
	useTwinUsage := pricingCallCount > 1 && pricingTwin != nil && !pricingTwin.fromSpan &&
		!pricingTwin.usageUnknown && call.Integration == "tracing"
	errorCount := 0
	if call.ErrorCount != nil {
		errorCount = nonNegative(*call.ErrorCount)
	} else if call.ErrorType != "" {
		errorCount = callCount
	}
	// Retain the pre-hook response entry so a pause during the callback can be
	// distinguished from a duplicate first recorded by the callback itself.
	responseBeforeCredits := i.seen[call.Provider+"\x00"+call.ResponseID]
	liveTwin := responseBeforeCredits != nil && responseBeforeCredits.fromSpan != (call.Integration == "tracing") && !responseBeforeCredits.twinMatched
	credits := creditsOf(call.Credits)
	hookPriced := false
	var pricedReportedCost *float64
	// Retained credits apply only when the new report keeps the retained usage.
	replacesTwin := pricingTwin != nil && !call.UsageUnknown && call.ErrorType == "" &&
		(call.Integration != "tracing" || pricingTwin.usageUnknown)
	// A successful wrapper may supersede a failure already reported by its span.
	// A failure learned while the hook runs still invalidates that hook result.
	pricingTwinRevision := 0
	if pricingTwin != nil {
		pricingTwinRevision = pricingTwin.pricingRevision
	}
	twinBlocksCredits := func(twin *recordedCall) bool {
		return twin != nil && twin.errorType != "" &&
			(twin != pricingTwin || call.Integration == "tracing" || !replacesTwin || twin.twinMatched || twin.pricingRevision != pricingTwinRevision)
	}
	newReportedCost := pricingTwin != nil && costSource == costReported && pricingTwin.costSource != costReported
	if call.Credits == nil && call.ResponseID != "" && !replacesTwin && !newReportedCost {
		if earlier := i.seen[call.Provider+"\x00"+call.ResponseID]; earlier != nil {
			credits = earlier.credits
		}
	}
	if useTwinUsage && pricingTwin.callCount < pricingCallCount && !pricingTwin.creditsExplicit {
		credits = creditsOf(call.Credits)
	}
	explicitTwin := pricingTwin != nil && pricingTwin.creditsExplicit
	knownReportedTwinUsage := newReportedCost && !pricingTwin.usageUnknown
	if credits == nil && c.credits != nil && call.ErrorType == "" && (!call.UsageUnknown || useTwinUsage || knownReportedTwinUsage) && !explicitTwin && (pricingTwin == nil || !pricingTwin.pricingActive) {
		// App callbacks may inspect, update or end this interaction.
		own := CreditCall{
			Provider: call.Provider, Model: call.Model, InputTokens: input, OutputTokens: output,
			ReasoningTokens: reasoning, CachedInputTokens: nonNegative(call.CachedInputTokens), CacheWriteTokens: cacheWrite,
			ServiceTier: tier, CostUSD: cost, CostSource: costSource, CallCount: callCount, AgentName: call.AgentName,
			CallPurpose: call.CallPurpose, FallbackUsed: call.FallbackUsed, BYOK: call.BYOK,
		}
		creditBasis := func(twin *recordedCall, replaces bool) CreditCall {
			creditCall := own
			if twin != nil {
				creditCall.AgentName = first(twin.agentName, own.AgentName)
				creditCall.CallPurpose = first(twin.callPurpose, own.CallPurpose)
				if twin.fallbackUsed != nil {
					creditCall.FallbackUsed = twin.fallbackUsed
				}
				if twin.byok != nil {
					creditCall.BYOK = twin.byok
				}
				creditCall.CallCount = max(callCount, twin.callCount)
				if !replaces || twin.twinMatched {
					creditCall.Model = first(twin.rawModel, twin.model)
					creditCall.InputTokens, creditCall.OutputTokens = twin.inputTokens, twin.outputTokens
					creditCall.ReasoningTokens, creditCall.CachedInputTokens = twin.reasoningTokens, twin.cachedInputTokens
					creditCall.CacheWriteTokens, creditCall.ServiceTier, creditCall.CostUSD = twin.cacheWriteTokens, twin.serviceTier, twin.costUSD
					creditCall.CostSource = twin.costSource
				}
				if !twin.twinMatched && creditCall.CostSource != costReported {
					switch {
					case twin.costSource == costReported:
						creditCall.CostUSD, creditCall.CostSource = twin.costUSD, costReported
					case own.CostSource == costReported:
						creditCall.CostUSD, creditCall.CostSource = own.CostUSD, costReported
					}
				}
			}
			return creditCall
		}
		for attempt := 0; attempt < 3; attempt++ {
			if twinBlocksCredits(pricingTwin) {
				credits = nil
				break
			}
			version := 0
			creditCall := creditBasis(pricingTwin, replacesTwin)
			if pricingTwin != nil {
				version = pricingTwin.pricingRevision
				pricingTwin.pricingActive = true
			}
			i.mu.Unlock()
			hookPriced = true
			pricedReportedCost = nil
			if creditCall.CostSource == costReported {
				pricedReportedCost = creditCall.CostUSD
			}
			var failed bool
			credits, failed = priceCreditsAttempt(c.credits, creditCall)
			i.mu.Lock()
			if pricingTwin != nil {
				pricingTwin.pricingActive = false
				// A concurrent report may have failed the retained call while pricing
				// ran outside the lock. Neither this result nor a retry may bill it.
				if twinBlocksCredits(pricingTwin) {
					credits = nil
					break
				}
			}
			if failed || (pricingTwin != nil && pricingTwin.creditsExplicit) {
				break
			}
			if pricingTwin == nil && !call.UsageUnknown && (!twinKey.fromSpan || costSource == costReported) {
				late := i.callTwinLocked(&twinKey)
				if late == nil || late.errorType != "" || late.creditsExplicit {
					break
				}
				if twinKey.fromSpan {
					if late.costSource == costReported || late.usageUnknown {
						break
					}
				} else if late.costSource != costReported {
					break
				}
				replacesTwin = !twinKey.fromSpan
				if reflect.DeepEqual(creditCall, creditBasis(late, replacesTwin)) {
					break
				}
				pricingTwin, pricingTwinRevision = late, late.pricingRevision
			} else if pricingTwin == nil || version == pricingTwin.pricingRevision {
				break
			}
			if attempt == 2 {
				credits = nil
				i.mu.Unlock()
				i.settlePricing()
				report("credits_unstable", "credits", fmt.Errorf("pricing basis changed during three credits attempts"))
				i.mu.Lock()
			}
		}
		if i.ended {
			return false
		}

	}
	if call.ResponseID != "" {
		// The other source's unmatched twin turned into a tombstone while the hook ran:
		// its segment closed, so admit this in-flight report in the current one.
		// A same-source repeat stays one, and a live entry still deduplicates this segment's reports.
		if earlier, ok := i.seen[call.Provider+"\x00"+call.ResponseID]; ok && (earlier != nil || !liveTwin) &&
			(earlier == nil || earlier.fromSpan == (call.Integration == "tracing") || earlier.twinMatched) {
			if earlier == nil {
				return false
			}
			// Wrapper duplicates can supply classifier text; rejected spans must
			// leave the saved response from the latest accepted call intact.
			if call.ErrorType == "" && call.Integration != "tracing" {
				i.keepAnswerLocked(call.OutputText, false)
			}
			if earlier.agentName == "" && call.AgentName != "" {
				earlier.agentName = call.AgentName
				i.restampCallLocked(earlier)
			}
			fillString(&earlier.callPurpose, call.CallPurpose)
			if call.BYOK != nil && (earlier != pricingTwin || !earlier.twinMatched) {
				earlier.byok = copyCreditPointer(call.BYOK)
			}
			if call.FallbackUsed != nil && (earlier != pricingTwin || !earlier.twinMatched) {
				earlier.fallbackUsed = copyCreditPointer(call.FallbackUsed)
			}
			// A nested authoritative twin can become matched while this hook is pricing it.
			// The retry used its current basis; publish that amount with the retained metadata.
			if earlier == pricingTwin && earlier.twinMatched && !earlier.creditsExplicit && c.credits != nil {
				if earlier.errorType == "" {
					earlier.credits = credits
				} else {
					earlier.credits = nil
				}
			}
			// Hook-derived credits on a different basis cannot merge.
			if call.Credits != nil {
				earlier.credits = creditsOf(call.Credits)
			}
			return false
		}
	}
	// Read before the resume clears it: a call recorded while paused does not time the resumed answer.
	recordedWhilePaused := !i.pausedAt.IsZero()
	if call.Integration == "tracing" {
		i.resumeAtLocked(call.StartedAt)
	} else {
		i.resumeLocked()
	}
	var latency, ttft *time.Duration
	var firstTokenAt time.Time
	if !call.StartedAt.IsZero() {
		ended := call.EndedAt
		if ended.IsZero() {
			ended = time.Now()
		}
		latency = Ptr(max(ended.Sub(call.StartedAt), 0))
		if !call.FirstTokenAt.IsZero() && !call.FirstTokenAt.Before(call.StartedAt) && !call.FirstTokenAt.After(ended) {
			ttft = Ptr(call.FirstTokenAt.Sub(call.StartedAt))
			// The answer's first token, as a wrapper marks it; a failed attempt's is not the answer's, nor is
			// one before the segment start, which would hide a twin's valid one.
			if call.ErrorType == "" && !recordedWhilePaused && !i.pausing && !call.FirstTokenAt.Before(i.started) {
				firstTokenAt = call.FirstTokenAt
			}
		}
	}
	r := &recordedCall{
		startedAt: call.StartedAt, endedAt: call.EndedAt,
		fromSpan: call.Integration == "tracing", usageUnknown: call.UsageUnknown,
		costExplicit: costExplicit, creditsExplicit: call.Credits != nil, credits: credits, callPurpose: call.CallPurpose, fallbackUsed: call.FallbackUsed, byok: call.BYOK,
		latency: latency, ttft: ttft, firstTokenAt: firstTokenAt,
		provider: call.Provider, model: canonicalModel(call.Model), requestedModel: call.RequestedModel, agentName: call.AgentName,
		rawModel:  call.Model,
		callCount: callCount, errorCount: min(errorCount, callCount),
		inputTokens: input, outputTokens: output, reasoningTokens: reasoning,
		cachedInputTokens: nonNegative(call.CachedInputTokens), cacheWriteTokens: cacheWrite,
		cacheWrite1: min(nonNegative(call.CacheWrite1hTokens), cacheWrite), serviceTier: tier,
		serverToolCallCount: serverToolCalls, serverToolCostUSD: serverToolCost, costUSD: cost, costSource: costSource,
		finishReason: call.FinishReason, errorType: call.ErrorType, responseID: call.ResponseID,
		spanSource: call.spanSource,
		answerText: func() string {
			if i.capture.AnswerText || i.keepsTextLocked() {
				return call.OutputText
			}
			return ""
		}(),
		content: func() *callContent {
			if eventContent {
				return content
			}
			return nil
		}(),
		spanID: func() string {
			if call.wrapperSpan != nil {
				return call.wrapperSpan.SpanID
			}
			return ""
		}(),
	}

	if call.wrapperSpan != nil {
		r.finishSpan = func() { finishWrapperSpan(call.wrapperSpan, call, content) }
		// The ordinary deferred completion handles held events. Do not retain callback content.
		defer func() {
			for _, stored := range i.calls {
				if stored.spanID == call.wrapperSpan.SpanID {
					stored.finishSpan = nil
				}
			}
			for _, stored := range i.pendingOverflowCalls {
				if stored.spanID == call.wrapperSpan.SpanID {
					stored.finishSpan = nil
				}
			}
			r.finishSpan = nil
		}()
	}
	if call.ErrorType == "" {
		i.keepAnswerLocked(call.OutputText, r.fromSpan)
		if r.fromSpan && i.capture.AnswerText {
			i.spanAnswerSource = r
		}
		if call.OutputText != "" && i.keepsTextLocked() {
			i.answerSource = r
		}
	}
	// Select after the credit callback, which may itself record another report.
	if twin := i.callTwinLocked(r); twin != nil {
		// A twin may have first appeared while the hook ran, so re-read its
		// outcome at publication even when there was no pre-hook pricing twin.
		if hookPriced && twinBlocksCredits(twin) {
			r.credits = nil
		}
		// A twin that stands for more calls takes more places in call_index.
		i.callSeq += max(0, r.callCount-twin.callCount)
		if i.answerSource == r {
			i.answerSource = twin
		}
		if i.spanAnswerSource == r {
			i.spanAnswerSource = twin
		}
		named := twin.agentName == ""
		mergeCallTwin(twin, r, pricedReportedCost)
		// A filtered twin is not read at the answer, so this report's token marks now.
		if !slices.Contains(i.calls, twin) {
			i.firstTokenAtLocked(r.firstTokenAt)
		}
		if named && twin.agentName != "" {
			i.restampCallLocked(twin)
		}
		// A merge does not advance callCount, so discard a generic app hint that
		// would otherwise hide the newly learned provider classification.
		if twin == i.lastCall && i.hint != nil && i.hint.errorType == "app_error" && first(twin.errorType, i.finishErrorLocked(twin)) != "" {
			i.hint = nil
		}
		i.noteCallOutcomeLocked(twin)
		if twin.responseID != "" {
			i.admitSeenLocked(twin.provider+"\x00"+twin.responseID, twin)
		}
		i.emitReadyCallsLocked()
		return !r.fromSpan
	}
	i.callCount++
	i.stampCallLocked(r)
	r.reportSequence = i.callCount
	r.callIndex = i.callSeq + 1
	i.callSeq += callCount
	i.noteCallOutcomeLocked(r)
	if len(i.calls) < cfg().limits.MaxCallsPerInteraction {
		i.calls = append(i.calls, r)
		if call.ResponseID != "" {
			i.admitSeenLocked(call.Provider+"\x00"+call.ResponseID, r)
		}
	} else {
		// Calls past the cap only keep totals: no content.
		r.content = nil
		r.spanID = ""
		r.spanSource = nil
		r.answerText = ""
		i.capLocked()
		i.foldCallLocked(r)
		// A folded call can no longer merge with a twin, so its outcome is final.
		i.firstTokenAtLocked(r.firstTokenAt)
	}
	if c.emitLLMCalls {
		r.callEventPending = true
		// Spans and unknown usage can still acquire authoritative wrapper data.
		// Keep later call events behind them to preserve the call order.
		if len(i.calls) == 0 || i.calls[len(i.calls)-1] != r {
			foldCallInto(r, &i.pendingOverflowCalls)
			i.emitReadyCallsLocked()
		} else {
			i.emitReadyCallsLocked()
			i.flushLocked()
		}
	} else {
		i.flushLocked()
	}
	return true
}

// Outcome bookkeeping follows the first report of each logical call.
func (i *Interaction) noteCallOutcomeLocked(r *recordedCall) {
	if i.lastCall == nil || r.reportSequence >= i.lastCall.reportSequence {
		i.lastCall = r
		if r.errorType != "" {
			i.lastFailedCallType = r.errorType
		}
	}
	if r.errorType == "" {
		if i.lastOK == nil || r.reportSequence >= i.lastOK.reportSequence {
			i.lastOK = r
			i.successfulCallSequence = r.reportSequence
		}
		return
	}
	if i.lastOK == r {
		i.lastOK = nil
		i.successfulCallSequence = 0
		for _, prior := range i.calls {
			if prior != r && prior.errorType == "" && prior.reportSequence > i.successfulCallSequence {
				i.lastOK = prior
				i.successfulCallSequence = prior.reportSequence
			}
		}
	}
}

// stampCallLocked: a model call by an agent settles the wait on that agent's earlier tool calls.
func (i *Interaction) stampCallLocked(c *recordedCall) {
	i.order++
	c.order = i.order
	i.lastAgent = c.agentName
	i.agentCalls[c.agentName] = i.order
}

// Move the call and its tools to the agent identified by the merge.
func (i *Interaction) restampCallLocked(c *recordedCall) {
	// A folded call keeps only totals, under the agent it was folded with.
	if c.agentName == "" || c.order == 0 || !slices.Contains(i.calls, c) {
		return
	}
	if i.agentCalls[i.lastAgent] == c.order {
		i.lastAgent = c.agentName
	}
	latest := 0
	for _, o := range append(slices.Clone(i.calls), i.overflow...) {
		if o.agentName == "" {
			latest = max(latest, o.order)
		}
	}
	if latest > 0 {
		i.agentCalls[""] = latest
	} else {
		delete(i.agentCalls, "")
	}
	i.agentCalls[c.agentName] = max(i.agentCalls[c.agentName], c.order)
	for _, t := range i.tools {
		if t.keyCall == c.order {
			t.agentKey = c.agentName
		}
	}
}

func (i *Interaction) emitPendingCallLocked(r *recordedCall) {
	if !r.callEventPending {
		return
	}
	r.callEventPending = false
	r.callEventEmitted = true
	props := i.callEventLocked(r)
	r.content = nil
	i.sendLocked("ai_llm_response_received", func() map[string]any { return props })
	// Deliver each claimed call before selecting the next: a callback may drain later
	// ready calls, whose pending flags the outer pass must then observe.
	finishSpan := r.finishSpan
	r.finishSpan = nil
	i.unlockSpan(finishSpan)
	i.mu.Lock()
}

func (i *Interaction) emitPendingOverflowLocked() {
	pending := i.pendingOverflowCalls
	i.pendingOverflowCalls = nil
	for _, r := range pending {
		i.emitPendingCallLocked(r)
	}
}

func (i *Interaction) emitPendingCallsLocked() {
	for _, r := range i.calls {
		i.emitPendingCallLocked(r)
	}
	i.emitPendingOverflowLocked()
}

func (i *Interaction) emitReadyCallsLocked() {
	for _, r := range i.calls {
		if r.pricingActive {
			return
		}
		if r.callEventPending && !r.twinMatched && (r.fromSpan || r.usageUnknown) && !r.startedAt.IsZero() && !r.endedAt.IsZero() {
			return
		}
		i.emitPendingCallLocked(r)
	}
	i.emitPendingOverflowLocked()
}

// callTwinLocked pairs each span with at most one wrapper from the same provider.
// A shared response ID identifies the call; otherwise compatible models and agents
// must have overlapping windows.
func (i *Interaction) callTwinLocked(call *recordedCall) *recordedCall {
	if call.responseID != "" {
		if earlier := i.seen[call.provider+"\x00"+call.responseID]; earlier != nil && earlier.fromSpan != call.fromSpan && !earlier.twinMatched {
			return earlier
		}
	}
	if call.startedAt.IsZero() || call.endedAt.IsZero() {
		return nil
	}
	var best *recordedCall
	var bestDistance time.Duration
	for _, earlier := range i.calls {
		if earlier.fromSpan == call.fromSpan || earlier.twinMatched || earlier.provider != call.provider ||
			(earlier.responseID != "" && call.responseID != "") ||
			(earlier.agentName != "" && call.agentName != "" && earlier.agentName != call.agentName) ||
			!sameModel(earlier.model, call.model) ||
			earlier.startedAt.IsZero() || earlier.endedAt.IsZero() ||
			earlier.startedAt.After(call.endedAt.Add(time.Millisecond)) || call.startedAt.After(earlier.endedAt.Add(time.Millisecond)) {
			continue
		}
		distance := earlier.startedAt.Sub(call.startedAt).Abs() + earlier.endedAt.Sub(call.endedAt).Abs()
		if best == nil || distance < bestDistance {
			best, bestDistance = earlier, distance
		}
	}
	return best
}

// sameModel reports whether two model names can be one call's: equal, or one extends the other
// (gpt-4o-2024-08-06). Claude IDs must match exactly, since their family names prefix each other.
func sameModel(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	x, y := strings.ToLower(canonicalModel(a)), strings.ToLower(canonicalModel(b))
	if strings.Contains(x, "claude") || strings.Contains(y, "claude") {
		return x == y
	}
	// A version suffix only: gpt-4o-mini is another model, not a dated gpt-4o.
	return isVersionOf(x, y) || isVersionOf(y, x)
}

func mergeCallTwin(kept, later *recordedCall, pricedReportedCost *float64) {
	// Save explicit provider amounts before authoritative usage replaces twin pricing.
	adapter, span := kept, later
	if !later.fromSpan {
		adapter, span = later, kept
	}
	var explicitCost, explicitCredits *float64
	for _, report := range []*recordedCall{adapter, span} {
		if explicitCost == nil && report.costSource == costReported {
			explicitCost = report.costUSD
		}
		if explicitCredits == nil && report.creditsExplicit {
			explicitCredits = report.credits
		}
	}
	var keptReportedCredits *float64
	if kept.costSource == costReported && later.costSource != costReported {
		keptReportedCredits = kept.credits
	}
	keptReportedCreditsExplicit := keptReportedCredits != nil && kept.creditsExplicit
	if later.finishSpan != nil {
		kept.finishSpan = later.finishSpan
	}
	kept.pricingRevision++
	if kept.spanSource == nil {
		kept.spanSource = later.spanSource
	}
	if later.answerText != "" {
		kept.answerText = later.answerText
	}
	if kept.spanID == "" {
		kept.spanID = later.spanID
	}
	kept.twinMatched = true
	// The adapter's view of the call wins; a span fills in what it lacks.
	if later.fromSpan {
		if kept.content == nil {
			kept.content = later.content
		}
	} else if later.content != nil {
		kept.content = later.content
	}
	if later.callCount > kept.callCount && !kept.creditsExplicit {
		kept.credits = later.credits
	}
	kept.callCount = max(kept.callCount, later.callCount)
	// Known wrapper usage supersedes span usage; otherwise fill unknown usage.
	if (!later.fromSpan && !later.usageUnknown && later.errorType == "") || (kept.usageUnknown && !later.usageUnknown) {
		// Keep the deployed ID with the authoritative usage; emitted models remain canonical.
		kept.rawModel = later.rawModel
		kept.inputTokens, kept.outputTokens = later.inputTokens, later.outputTokens
		kept.reasoningTokens = later.reasoningTokens
		kept.cachedInputTokens, kept.cacheWriteTokens, kept.cacheWrite1 = later.cachedInputTokens, later.cacheWriteTokens, later.cacheWrite1
		kept.serverToolCallCount, kept.serverToolCostUSD = later.serverToolCallCount, later.serverToolCostUSD
		// Amounts belong to the authoritative usage, including an unknown price.
		kept.costUSD, kept.costExplicit, kept.costSource = later.costUSD, later.costExplicit, later.costSource
		kept.credits, kept.usageUnknown, kept.creditsExplicit = later.credits, false, later.creditsExplicit
	}
	if kept.costUSD == nil && kept.usageUnknown && kept.errorType == "" {
		kept.costUSD, kept.costExplicit, kept.costSource = later.costUSD, later.costExplicit, later.costSource
	}
	// An unset or successful span cannot erase a wrapper's failure (native
	// instrumentation may leave cancelled spans unset). A wrapper can still
	// supersede its span's outcome; otherwise the latest failure wins.
	if later.errorType != "" || !later.fromSpan || kept.errorType == "" {
		kept.errorType, kept.errorCount = later.errorType, later.errorCount
	}
	if later.errorType != "" && later.errorCount == later.callCount {
		kept.errorCount = kept.callCount
	}
	if later.finishReason != "" && finishErrors[kept.finishReason] != "length" {
		kept.finishReason = later.finishReason
	}
	if kept.errorType != "" {
		kept.costUSD, kept.costExplicit = explicitCost, explicitCost != nil
		kept.costSource = ""
		if explicitCost != nil {
			kept.costSource = costReported
		}
		kept.credits, kept.creditsExplicit = explicitCredits, explicitCredits != nil
		kept.serverToolCostUSD = nil
	} else if kept.costSource != costReported && explicitCost != nil {
		kept.costUSD, kept.costExplicit, kept.costSource = explicitCost, true, costReported
		kept.serverToolCostUSD = nil
		if !kept.creditsExplicit {
			if later.creditsExplicit || (!keptReportedCreditsExplicit && pricedReportedCost != nil && *pricedReportedCost == *explicitCost) {
				kept.credits, kept.creditsExplicit = later.credits, later.creditsExplicit
			} else {
				kept.credits, kept.creditsExplicit = keptReportedCredits, keptReportedCreditsExplicit
			}
		}
	}
	if !kept.creditsExplicit && explicitCredits != nil {
		kept.credits, kept.creditsExplicit = explicitCredits, true
	}
	fillString(&kept.model, later.model)
	fillString(&kept.requestedModel, later.requestedModel)
	fillString(&kept.agentName, later.agentName)
	fillString(&kept.responseID, later.responseID)
	fillString(&kept.serviceTier, later.serviceTier)
	fillString(&kept.callPurpose, later.callPurpose)
	if kept.fallbackUsed == nil {
		kept.fallbackUsed = later.fallbackUsed
	}
	if kept.byok == nil {
		kept.byok = later.byok
	}
	if kept.latency == nil {
		kept.latency = later.latency
	}
	if kept.ttft == nil {
		kept.ttft = later.ttft
	}
	if kept.firstTokenAt.IsZero() || (!later.firstTokenAt.IsZero() && later.firstTokenAt.Before(kept.firstTokenAt)) {
		kept.firstTokenAt = later.firstTokenAt
	}
}

// RecordToolCalls reports tool calls the model made. A call already recorded under the same
// provider ID is not counted again, but its name and outcome fill in.
func (i *Interaction) RecordToolCalls(calls ...ToolCall) {
	leave := i.enterCallback(false)
	defer leave()
	i.recordToolCalls(false, false, calls...)
}

// outputFailure: an integration failed the calls under the vendor output convention.
func (i *Interaction) recordToolCalls(fromSpan, outputFailure bool, calls ...ToolCall) {
	leave := i.enterCallback(false)
	defer leave()
	if len(calls) == 0 {
		return
	}
	safely(func() {
		// Report snapshots are detached before taking the interaction lock. Originals remain
		// available to the rules for as long as base retained them.
		i.mu.Lock()
		ended, captureOn := i.ended, i.capture.Any
		// Rules fire on the recorded name: a report with only an ID uses the name stored for it.
		names := make([]string, len(calls))
		for n, call := range calls {
			name, _ := normalizeTool(call.Name, call.MCPServer)
			names[n] = first(call.Name, name)
			if tool := i.toolsByID[call.ID]; names[n] == "" && call.ID != "" && tool != nil {
				names[n] = first(tool.rawName, tool.name)
			}
		}
		i.mu.Unlock()
		if ended {
			return
		}
		captured := make([]captureReport, len(calls))
		for n, call := range calls {
			_, rule := cfg().toolRules[names[n]]
			if captureOn || rule {
				captured[n] = captureValueFields(map[string]any{"args": call.Args, "result": call.Result})
			}
		}
		var fire []*recordedTool
		i.mu.Lock()
		if i.ended {
			i.mu.Unlock()
			return
		}
		if fromSpan {
			i.resumeAtLocked(calls[0].StartedAt)
		} else {
			i.resumeLocked()
		}
		for n, call := range calls {
			if i.ignoredToolLocked(call.ID) {
				continue
			}
			name, server := normalizeTool(call.Name, call.MCPServer)
			var tool *recordedTool
			if call.ID != "" {
				tool = i.toolsByID[call.ID]
			}
			// A measured span without a provider ID settles a wrapper's pending call.
			if tool == nil && fromSpan && call.ID == "" && name != "" {
				for _, candidate := range i.tools {
					if candidate.name == name && candidate.mcpServer == server &&
						(candidate.agentName == "" || call.AgentName == "" || candidate.agentName == call.AgentName) &&
						(candidate.parentTool == "" || call.ParentTool == "" || candidate.parentTool == call.ParentTool) &&
						!candidate.settled {
						tool = candidate
						break
					}
				}
			}
			ran := fromSpan || call.Error != nil || call.Result != nil
			if tool != nil && tool.capped {
				// Counted when it was recorded; past the cap it keeps its outcome but sends no event.
				mergeToolOutcome(tool, ToolResult{Error: call.Error, ErrorType: call.ErrorType, Duration: call.Duration})
				tool.settled = tool.settled || ran
				continue
			}
			if f, folded := i.foldedByID[call.ID]; tool == nil && folded {
				// Folded when first recorded: not counted again, its outcome joins its identity.
				f.fold(call.Error, call.ErrorType, call.Duration)
				i.foldedByID[call.ID] = f
				continue
			}
			if tool == nil {
				limit := cfg().limits.MaxCallsPerInteraction
				capped := len(i.tools) >= limit
				// One that may wait on an approval is still stored past the cap, as many again at
				// most, so that a pause can carry it instead of counting it twice.
				if capped && (call.ID == "" || ran || call.StructuredCandidate || len(i.tools) >= 2*limit) {
					// Counted in its tool_breakdown identity with its outcome: no declared event.
					i.capLocked()
					f := foldedCall{group: i.foldToolLocked(&recordedTool{name: name, mcpServer: server, parentTool: call.ParentTool, agentName: call.AgentName, calls: 1})}
					f.fold(call.Error, call.ErrorType, call.Duration)
					i.routeFoldedLocked(call.ID, f)
					continue
				}
				if capped {
					i.capLocked()
				}
				// Wrappers record a call's tools right after it, so those take that call's agent.
				i.order++
				tool = &recordedTool{calls: 1, agentKey: first(call.AgentName, i.lastAgent), order: i.order, capped: capped}
				if call.AgentName == "" {
					tool.keyCall = i.agentCalls[i.lastAgent]
				}
				i.tools = append(i.tools, tool)
				if call.ID != "" {
					i.toolsByID[call.ID] = tool
				}
			}
			tool.structuredCandidate = tool.structuredCandidate || call.StructuredCandidate
			if fromSpan || call.Result != nil {
				tool.resultSeen = true
			}
			fillString(&tool.id, call.ID)
			fillString(&tool.rawName, call.Name)
			fillString(&tool.name, name)
			fillString(&tool.mcpServer, server)
			fillString(&tool.parentTool, call.ParentTool)
			fillString(&tool.agentName, call.AgentName)
			if tool.args == nil {
				tool.args = call.Args
				m, _ := captured[n].value.(map[string]any)
				tool.argsContent = captureReport{value: m["args"], size: captured[n].sizes["args"], memo: captured[n].memo, layouts: captured[n].layouts}
			}
			if call.Result != nil && !tool.hasResult {
				m, _ := captured[n].value.(map[string]any)
				tool.resultContent = captureReport{value: m["result"], size: captured[n].sizes["result"], memo: captured[n].memo, layouts: captured[n].layouts}
			}
			mergeToolResult(tool, ToolResult{Error: call.Error, ErrorType: call.ErrorType, Duration: call.Duration, Result: call.Result}, call.Result != nil, outputFailure)
			if tool.fired || tool.ruleOutcome != nil {
				tool.releaseRuleInputs() // its rule ran: nothing reads its inputs again
			}
			fire = append(fire, tool)
		}
		i.unlock()
		i.fireToolEvents(fire, false)
	})
}

// RecordToolCallCount counts n tool calls without IDs or names.
func (i *Interaction) RecordToolCallCount(n int) {
	if n <= 0 {
		return
	}
	i.mu.Lock()
	i.resumeLocked()
	if len(i.tools) < cfg().limits.MaxCallsPerInteraction {
		i.tools = append(i.tools, &recordedTool{calls: n})
	} else {
		i.capLocked()
		i.foldToolLocked(&recordedTool{calls: n})
	}
	i.unlock()
}

// RecordToolResult reports how a tool call recorded under id went. Results for IDs this
// interaction never recorded (earlier turns) are ignored.
func (i *Interaction) RecordToolResult(id string, result ToolResult) {
	leave := i.enterCallback(false)
	defer leave()
	i.recordToolResult(id, result, result.Result != nil, false)
}

// name is Gemini's fallback for a forced candidate whose call and result omit IDs.
// Ordinary id-less calls keep their existing outcome accounting.
func (i *Interaction) recordToolResult(id string, result ToolResult, hasResult, outputFailure bool, name ...string) {
	leave := i.enterCallback(false)
	defer leave()
	safely(func() {
		if id == "" && (len(name) == 0 || name[0] == "") {
			return
		}
		i.mu.Lock()
		tool := i.toolsByID[id]
		if id == "" {
			for _, candidate := range i.tools {
				if candidate.id == "" && candidate.rawName == name[0] && candidate.structuredCandidate && !candidate.settled {
					tool = candidate
					break
				}
			}
		}
		if f, folded := i.foldedByID[id]; tool == nil && folded {
			// Folded past the cap when recorded: its outcome joins its identity.
			f.fold(result.Error, result.ErrorType, result.Duration)
			i.foldedByID[id] = f
		}
		needed := false
		if tool != nil && !i.ended && !tool.capped {
			_, rule := cfg().toolRules[first(tool.rawName, tool.name)]
			needed = i.capture.Any || rule
		}
		i.mu.Unlock()
		var content captureReport
		if needed && hasResult {
			content = captureValue(result.Result)
		}
		i.mu.Lock()
		if tool != nil && tool.capped {
			// It ran: counted when it was recorded, with its outcome; no event past the cap.
			mergeToolOutcome(tool, result)
			tool.settled = true
		} else if tool != nil {
			tool.resultSeen = true
			if hasResult && !tool.hasResult {
				tool.resultContent = content
			}
			mergeToolResult(tool, result, hasResult, outputFailure)
			if tool.fired || tool.ruleOutcome != nil {
				tool.releaseRuleInputs() // its rule ran: nothing reads its inputs again
			}
		}
		i.mu.Unlock()
		if tool != nil {
			i.fireToolEvents([]*recordedTool{tool}, false)
		}
	})
}

func fillString(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

// normalizeTool splits Claude-style mcp__server__tool names; an explicit server wins.
func normalizeTool(name, server string) (string, string) {
	if !strings.HasPrefix(name, "mcp__") {
		return name, server
	}
	rest := name[len("mcp__"):]
	sep := strings.Index(rest, "__")
	if sep <= 0 || sep+2 >= len(rest) {
		return name, server
	}
	return rest[sep+2:], first(server, rest[:sep])
}

// mergeToolResult: a failure from any source sticks; the first measured duration and output win.
func mergeToolResult(tool *recordedTool, r ToolResult, hasResult, outputFailure bool) {
	tool.outputFailure = tool.outputFailure || outputFailure
	if r.Error != nil {
		tool.settled = true
	}
	if hasResult && !tool.hasResult {
		tool.result, tool.hasResult, tool.settled = r.Result, true, true
	}
	mergeToolOutcome(tool, r)
}

// mergeToolOutcome merges a report's failure and measured duration only, as a call past the cap keeps them.
func mergeToolOutcome(tool *recordedTool, r ToolResult) {
	if r.Error != nil {
		failed := (tool.err != nil && *tool.err) || *r.Error
		tool.err = &failed
		if *r.Error && tool.errorType == "" {
			tool.errorType = normalizeToolErrorType(r.ErrorType)
		}
	}
	if tool.duration == nil && r.Duration != nil && *r.Duration >= 0 {
		d := *r.Duration
		tool.duration = &d
	}
}

// New optional server fields are merged over app extras only when the SDK sets them.
// Properties owned by the SDK: extra properties with these names are ignored.
var reservedProperties = set(
	"spec_version", "conversation_id", "interaction_id", "feature", "response_status", "trigger",
	"primary_model", "primary_provider", "latency_ms", "time_to_first_token_ms", "llm_call_count",
	"tool_call_count", "total_input_tokens", "total_output_tokens", "total_reasoning_tokens",
	"total_tokens", "total_cached_input_tokens", "total_cache_write_tokens", "total_cost_usd", "total_cost_source",
	"finish_reason", "error_type", "intent", "outcome", "usage_breakdown", "tool_breakdown",
	"response_text", "prompt_text", "input_method", "trace_id", "account_id", "on_behalf_of",
	"trigger_source", "task_name", "parent_interaction_id", "trigger_event_id", "source", "surface",
	"pause_reason", "client_disconnected", "attachment_count", "attachment_types", "end_reason",
	"pause_count", "total_paused_ms",
)

// customProperties are the extra properties without SDK-owned names.
func customProperties(extra map[string]any, capture capture.Resolved, owned map[string]any) map[string]any {
	props := map[string]any{}
	for k, v := range extra {
		name := propertyName(k)
		_, sdkOwned := owned[name]
		if !dropContentProperty(k, capture) && !reservedProperties[name] && !sdkOwned {
			props[k] = v
		}
	}
	return appValueMapFrom(props, extra)
}

var toolEventReserved = func() map[string]bool {
	m := set("sample_rate", "agent_name", "tool_name", "tool_call_id", "tool_status", "tool_duration_ms")
	for k := range reservedProperties {
		m[k] = true
	}
	return m
}()

func allowToolEventProperty(key string, capture capture.Resolved) bool {
	return !dropContentProperty(key, capture) && !toolEventReserved[propertyName(key)]
}

// releaseRuleInputs drops what only rule callbacks read: the originals and the seed memos, whose
// keys hold the app objects they were captured from.
func (t *recordedTool) releaseRuleInputs() {
	t.args, t.result = nil, nil
	t.argsContent.memo, t.resultContent.memo = nil, nil
}

// fireToolEvents sends the declared tool event of each settled call (any call when final), once.
// Rules run without the lock held.
func (i *Interaction) fireToolEvents(tools []*recordedTool, final bool) {
	leave := i.enterCallback(false)
	defer leave()
	rules := cfg().toolRules
	i.mu.Lock()
	// Original rule inputs are needed only until their callback runs. A tool without a name yet
	// keeps them: a later report may name it.
	for _, tool := range tools {
		name := first(tool.rawName, tool.name)
		if _, needed := rules[name]; !needed && name != "" {
			tool.releaseRuleInputs()
		}
	}
	jobs := i.toolEventJobsLocked(tools, final)
	i.mu.Unlock()
	i.runToolEvents(jobs)
}

type toolEventJob struct {
	rule     ToolEventRule
	tool     recordedTool
	original *recordedTool
}

// toolEventJobsLocked selects the tools whose declared event is due and marks them fired.
func (i *Interaction) toolEventJobsLocked(tools []*recordedTool, final bool) []toolEventJob {
	rules := cfg().toolRules
	var jobs []toolEventJob
	for _, t := range tools {
		// A tool the pause waits on fires in the segment that runs it, or as unknown at a resumed
		// run's final End; an End while still paused never ran it, so it never fires.
		// While paused, a settled tool's event waits for the run to go on, as in Node.
		if i.ended || (i.pausing && !i.pausedAt.IsZero()) || (!final && !i.pausedAt.IsZero()) || t.fired || t.capped || t.name == "" || (final && t.structuredPending()) ||
			(final && (i.pausing || !i.pausedAt.IsZero()) && i.awaitedLocked(t)) || (!t.settled && !final) {
			continue
		}
		rule, ok := rules[first(t.rawName, t.name)]
		if !ok {
			continue
		}
		t.fired = true
		jobs = append(jobs, toolEventJob{rule, *t, t})
	}
	return jobs
}

// runToolEvents sends the selected events; rules run without the lock held.
func (i *Interaction) runToolEvents(jobs []toolEventJob) {
	for _, j := range jobs {
		i.toolEvent(j.rule, j.tool, j.original)
	}
}

type toolRuleOutcome struct {
	suppressed bool
	properties map[string]any
	resultSize int
	// errorType keeps the vendor output failure's category once pause discards the raw output.
	errorType string
}

// eventErrorType is a declared event's category: the frozen outcome's, or that of a vendor
// failure merged after the outcome froze.
func eventErrorType(frozen string, t *recordedTool) string {
	if t.outputFailure && t.errorType == "api_error" {
		return t.errorType
	}
	return frozen
}

func evaluateToolRule(rule ToolEventRule, t recordedTool, capture capture.Resolved) *toolRuleOutcome {
	errorType := eventErrorType("", &t)
	args, _ := t.args.(map[string]any)
	if rule.When != nil {
		send := false
		callback("ToolEventRule.When", func() error { send = rule.When(args, t.result); return nil })
		if !send {
			return &toolRuleOutcome{suppressed: true, properties: map[string]any{}, resultSize: -1, errorType: errorType}
		}
	}
	custom := map[string]any{}
	if rule.Properties != nil {
		var out map[string]any
		if callback("ToolEventRule.Properties", func() error { out = rule.Properties(args, t.result); return nil }) {
			for k, v := range out {
				if allowToolEventProperty(k, capture) {
					custom[k] = v
				}
			}
		}
	}
	// Rule callbacks see the originals above. Encoding sees their detached report snapshots.
	properties := captureProperties(custom, captureSeed{memo: t.argsContent.memo, layouts: t.argsContent.layouts}, captureSeed{memo: t.resultContent.memo, layouts: t.resultContent.layouts})
	resultSize := -1
	if t.hasResult {
		resultSize = t.resultContent.size
	}
	return &toolRuleOutcome{properties: jsonSafeMap(properties), resultSize: resultSize, errorType: errorType}
}

// Freeze deferred rules after paused-event delivery. Callbacks and encoding run outside mu.
// done runs under mu once nothing is left to prepare, so no tool slips in before the snapshot.
// A tool the pause waits on now, whenever it was recorded, is left out: its rules run when it settles.
// settledOnly also leaves out tools without an outcome, for a later snapshot of a paused run.
func (i *Interaction) preparePendingRules(settledOnly bool, done func()) {
	for {
		i.mu.Lock()
		// Delivery can record calls and tools: order them as a JSON restore does, which also
		// decides the tools that still wait.
		i.restartOrderLocked()
		var selected *recordedTool
		var rule ToolEventRule
		for _, t := range i.tools {
			r, ok := cfg().toolRules[first(t.rawName, t.name)]
			if !t.structuredPending() && !i.awaitedLocked(t) && (t.settled || !settledOnly) && !t.fired && t.ruleOutcome == nil && ok && (r.When != nil || r.Properties != nil || t.hasResult) {
				selected, rule = t, r
				break
			}
		}
		if selected == nil {
			done()
			i.mu.Unlock()
			return
		}
		tool := *selected
		// Reserve it against reentrant preparation; final outcome is installed after evaluation.
		selected.ruleOutcome = &toolRuleOutcome{suppressed: true, properties: map[string]any{}, resultSize: -1}
		i.mu.Unlock()
		outcome := func() *toolRuleOutcome {
			leave := i.enterCallback(false)
			defer leave()
			return evaluateToolRule(rule, tool, i.capture)
		}()
		i.mu.Lock()
		selected.ruleOutcome = outcome
		selected.releaseRuleInputs()
		selected.hasResult = false
		i.mu.Unlock()
	}
}

func (i *Interaction) toolEvent(rule ToolEventRule, t recordedTool, original *recordedTool) {
	defer func() { i.mu.Lock(); original.releaseRuleInputs(); i.mu.Unlock() }()
	leave := i.enterCallback(false)
	defer leave()
	outcome := t.ruleOutcome
	if outcome == nil {
		outcome = evaluateToolRule(rule, t, i.capture)
	}
	if outcome.suppressed {
		return
	}
	custom, resultSize := outcome.properties, outcome.resultSize
	i.mu.Lock()
	p := i.baseLocked()
	p["trigger"] = string(i.trigger)
	put(p, "agent_name", t.agentName)
	p["tool_name"] = t.name
	put(p, "tool_call_id", t.id)
	if t.err != nil && *t.err && t.errorType == "denied" {
		p["tool_status"] = "denied"
	} else {
		p["tool_status"] = toolStatus(t.err)
	}
	put(p, "mcp_server", t.mcpServer)
	put(p, "error_type", eventErrorType(outcome.errorType, &t))
	if resultSize >= 0 {
		p["result_size_bytes"] = resultSize
	}

	// An unknown outcome never reports a 0 duration.
	if t.duration != nil && (t.err != nil || *t.duration != 0) {
		p["tool_duration_ms"] = roundMS(*t.duration)
	}
	// SDK overrides are no longer custom properties and must survive size trimming.
	keys := make([]string, 0, len(custom))
	for k, v := range custom {
		if _, sdkOwned := p[propertyName(k)]; !sdkOwned {
			p[k] = v
			keys = append(keys, k)
		}
	}
	rates := cfg().sampleRates
	i.mu.Unlock()
	p = fitToolEventProperties(rule.Event, jsonSafeMap(p), keys, rates)
	i.mu.Lock()
	defer i.unlock()
	original.eventEmitted = true
	i.sendLockedRates(rule.Event, func() map[string]any { return p }, rates, true)
}

func toolStatus(err *bool) string {
	switch {
	case err == nil:
		return "unknown"
	case *err:
		return "error"
	}
	return "success"
}

func roundMS(d time.Duration) int64 {
	return int64(math.Floor(float64(d)/float64(time.Millisecond) + 0.5))
}

// sendLocked queues an event; the prompt event is held until the first call or the end, so it
// carries that call's integration tag and an integration's client.
func (i *Interaction) sendLocked(event string, props func() map[string]any) {
	i.sendLockedRates(event, props, nil, false)
}

func (i *Interaction) sendLockedRates(event string, props func() map[string]any, rates map[string]float64, pinned bool) {
	now := time.Now()
	if i.eventClock != nil {
		now = i.eventClock()
	}
	i.pending = append(i.pending, pendingEvent{event, props, now, rates, pinned})
	if event != "ai_user_prompt_created" {
		i.settled = true
	}
	i.flushLocked()
}

// outgoing is an event built under the lock, sent after it is released.
type outgoing struct {
	client      analytics.Client
	event       string
	props       map[string]any
	integration string
	at          time.Time
	rates       map[string]float64
	pinned      bool
}

// flushLocked builds the pending events; unlock sends them.
func (i *Interaction) flushLocked() {
	if !i.settled || len(i.pending) == 0 {
		return
	}
	client := i.analytics()
	for _, e := range i.pending {
		i.outbox = append(i.outbox, outgoing{client, e.event, e.props(), i.integration, e.at, e.rates, e.pinned})
	}
	i.pending = nil
}

// unlock releases i.mu, then sends what flushLocked built: Enqueue blocks when the RudderStack
// client's queue is full, and that must hold up only the caller, never the interaction.
func (i *Interaction) unlock() { i.unlockSpan(nil) }

func (i *Interaction) unlockSpan(sendSpan func()) {
	out := i.outbox
	i.outbox = nil
	capped := i.capPending
	i.capPending = false
	errors := i.buildErrors
	i.buildErrors = nil
	retirementCapped := i.retirementCapPending
	i.retirementCapPending = false
	i.mu.Unlock()
	if retirementCapped {
		limitReached("MaxMapEntries (retired interactions)")
	}
	if sendSpan != nil {
		sendSpan()
	}
	for _, e := range out {
		func() {
			leave := i.enterCallback(false)
			defer leave()
			if e.pinned {
				emitPreparedAIRates(e.client, e.event, i.userID, i.anonymousID, e.props, i.messageContext(), e.integration, e.at, e.rates)
				return
			}
			emitPreparedAI(e.client, e.event, i.userID, i.anonymousID, e.props, i.messageContext(), e.integration, e.at)
		}()
	}
	if capped {
		limitReached("MaxCallsPerInteraction")
	}
	for _, err := range errors {
		report(KindInternal, "interaction.build", err)
	}
}

// buildSafelyLocked contains a builder panic but leaves reporting to unlock. Even an
// internal failure must never call the application's error handler with i.mu held.
func (i *Interaction) buildSafelyLocked(fn func()) {
	defer func() {
		if value := recover(); value != nil {
			i.buildErrors = append(i.buildErrors, recovered(value))
		}
	}()
	fn()
}

func (i *Interaction) baseLocked() map[string]any {
	p := map[string]any{"conversation_id": i.conversationID, "interaction_id": i.id}
	put(p, "feature", i.feature)
	put(p, "surface", string(i.surface))
	put(p, "account_id", i.accountID)
	put(p, "on_behalf_of", i.onBehalfOf)
	put(p, "agent_version", i.agentVersion)
	put(p, "variant", i.variant)
	put(p, "trigger_source", i.triggerSource)
	put(p, "task_name", i.taskName)
	put(p, "trigger_event_id", i.triggerEventID)
	put(p, "parent_interaction_id", i.parent)
	return p
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (i *Interaction) callEventLocked(c *recordedCall) map[string]any {
	p := i.baseLocked()
	put(p, "agent_name", c.agentName)
	p["provider"] = nullable(c.provider)
	p["model"] = nullable(c.model)
	put(p, "requested_model", c.requestedModel)
	p["input_tokens"] = c.inputTokens
	p["output_tokens"] = c.outputTokens
	if c.reasoningTokens != nil {
		p["reasoning_tokens"] = *c.reasoningTokens
	}
	p["total_tokens"] = c.inputTokens + c.outputTokens
	p["cached_input_tokens"] = c.cachedInputTokens
	p["cache_write_tokens"] = c.cacheWriteTokens
	if c.cacheWrite1 > 0 {
		p["cache_write_1h_tokens"] = c.cacheWrite1
	}
	put(p, "service_tier", c.serviceTier)
	if c.serverToolCallCount > 0 {
		p["server_tool_call_count"] = c.serverToolCallCount
	}
	// A folded overflow group sends a sum only when every call in it had one.
	if c.serverToolCostUSD != nil && !c.feesUnknown {
		p["server_tool_cost_usd"] = *c.serverToolCostUSD
	}
	if c.costUSD != nil && !c.unpriced {
		p["cost_usd"] = *c.costUSD
		p["cost_source"] = c.costSource
	}
	if c.credits != nil && !c.uncredited {
		p["credits"] = *c.credits
	}
	put(p, "call_purpose", c.callPurpose)
	if c.fallbackUsed != nil {
		p["fallback_used"] = *c.fallbackUsed
	}
	if c.byok != nil {
		p["byok"] = *c.byok
	}
	if c.latency != nil {
		p["latency_ms"] = roundMS(*c.latency)
	}
	if c.ttft != nil {
		p["time_to_first_token_ms"] = roundMS(*c.ttft)
	}
	put(p, "response_id", c.responseID)
	put(p, "finish_reason", c.finishReason)
	put(p, "error_type", c.errorType)
	if c.callIndex > 0 {
		p["call_index"] = c.callIndex
	}
	put(p, "span_id", c.spanID)
	if content := c.content; content != nil {
		if content.inputMessages != nil {
			p["input_messages"] = content.inputMessages
			if content.inputTruncated {
				p["input_truncated"] = true
			}
		}
		if content.hasOutputText {
			p["output_text"] = content.outputText
		}
		if content.outputToolCalls != nil {
			p["output_tool_calls"] = content.outputToolCalls
		}
	}
	return p
}

// A last call's finish_reason that ends the answer, as its error_type.
var finishErrors = map[string]string{"length": "length", "max_tokens": "length", "content_filter": "content_filter"}

// Pause refuses same-goroutine SDK callback re-entry with KindPauseRefused and reason
// in_callback, leaving the interaction unchanged. Other goroutines wait for pricing for
// at most 5 s; expiry refuses with reason pricing_in_flight. Error handlers may pause.
// Pause pauses the run while it waits for something outside it (an approval, a person's answer):
// it sends ai_response_received with response_status paused and this segment's totals, then starts
// the next segment's totals from zero, so summing the segments counts each call once. It returns
// the snapshot to [Interaction.Resume] from, or to pass as [InteractionOptions.Resume] in another
// process; ok is false once the interaction ended or while pause finalization is in progress.
// Callers, including callbacks, can retry after finalization; Pause never waits on another pause.
// A paused run is never ended by the TTL or [Shutdown], but it keeps counting toward
// [Limits.MaxOpenInteractions] until it ends or is garbage-collected; resuming a run that counts always succeeds.
// [RunInteraction] and [RunTask] leave it paused when fn returns nil. Pausing again before a resume sends nothing.
func (i *Interaction) Pause(o PauseOptions) (paused PausedInteraction, ok bool) {
	safely(func() { paused, ok = i.pause(o) })
	return paused, ok
}

func (i *Interaction) pause(o PauseOptions) (snapshot PausedInteraction, ok bool) {
	bound := i.pausePricingWait
	if bound == 0 {
		bound = pausePricingWaitBound
	}
	deadline := time.Now().Add(bound)
	if reason := i.waitPricing(deadline); reason != "" {
		reportPauseRefused(reason)
		return PausedInteraction{}, false
	}

	// Reentry must return even if the caller already holds mu. Delivery and deferred
	// error reporting remain part of this flight until all of its defers finish.
	if !i.pauseGuard.CompareAndSwap(false, true) {
		return PausedInteraction{}, false
	}
	defer i.releasePause()
	// Recheck under the state lock so a new pricing reservation cannot slip between
	// condition settlement and segment closure. All waits share the original deadline.
	for {
		i.mu.Lock()
		id := callbackCaller()
		i.callbackMu.Lock()
		exempt := inErrorHandler(id, i.callbackEntries[id])
		busy := i.pricingCount > 0 && (!exempt || i.callbackCallers[id] == 0)
		i.callbackMu.Unlock()
		if !busy {
			break
		}
		i.mu.Unlock()
		if reason := i.waitPricing(deadline); reason != "" {
			reportPauseRefused(reason)
			return PausedInteraction{}, false
		}
	}
	if i.ended || i.ending {
		defer i.mu.Unlock()
		return i.snapshotLocked()
	}
	if !i.pausedAt.IsZero() {
		// A tool settled since the pause has its result only here: its rules freeze into the snapshot.
		// One still without an outcome keeps them for its result.
		i.pausing = true
		i.mu.Unlock()
		i.preparePendingRules(true, func() {
			snapshot, ok = i.snapshotLocked()
			i.pausing = false
		})
		return snapshot, ok
	}
	i.pausing = true
	i.pauseCount++
	i.pauseContext, i.pauseContextSet, i.pauseSessionHidden = nil, false, false // this pause takes its own form
	hooks := i.beforeEnd
	i.beforeEnd = nil
	// Move to the paused slot now, so callbacks below never see a free slot.
	holdPausedSlot(i)
	i.mu.Unlock()
	defer func() {
		// The snapshot's context, taken as the paused response's was: after the totals, outside
		// the lock (it can run app MarshalJSON), inside the callback guard. Repeated snapshots of
		// this pause reuse it.
		i.mu.Lock()
		taking := !i.ended && !i.pausedAt.IsZero()
		i.mu.Unlock()
		if taking {
			form, hidden := i.snapshotContext()
			i.mu.Lock()
			i.pauseContext, i.pauseContextSet, i.pauseSessionHidden = form, true, hidden
			i.mu.Unlock()
		}
		// Includes writes accepted while unlocked delivery was in progress.
		i.preparePendingRules(false, func() {
			i.completeSpanAncestryLocked()
			snapshot, ok = i.snapshotLocked()
			i.pausing = false
		})
	}()
	i.checkDisconnected()
	for _, fn := range hooks {
		safely(fn)
	}
	i.mu.Lock()
	responseText, responseOK := i.captureResponseLocked(o.ResponseText, true)
	defer i.unlock()
	if i.ended {
		snapshot, ok = i.snapshotLocked()
		return snapshot, ok
	}
	// As in Node and Python, deliver held call events after redaction but before the totals: a call
	// or tool the app records during delivery joins this segment (pausedAt is still zero), and its
	// events go too.
	for {
		// Every tool, under the lock that captures the totals: a call recorded since the last pass,
		// by a callback or another goroutine, can end the wait on a carried one, which then counts
		// here and must fire here.
		if jobs := i.toolEventJobsLocked(i.tools, true); len(jobs) > 0 {
			i.mu.Unlock()
			i.runToolEvents(jobs)
			i.mu.Lock()
			continue
		}
		i.filterSpanCallsLocked()
		i.emitPendingCallsLocked()
		if len(i.outbox) == 0 && len(i.pendingOverflowCalls) == 0 &&
			!slices.ContainsFunc(i.calls, func(call *recordedCall) bool { return call.callEventPending }) {
			// A tool recorded while those events went out fires in this segment too.
			if jobs := i.toolEventJobsLocked(i.tools, true); len(jobs) > 0 {
				i.mu.Unlock()
				i.runToolEvents(jobs)
				i.mu.Lock()
				continue
			}
			break
		}
		i.unlock()
		i.mu.Lock()
	}
	var props map[string]any
	i.buildSafelyLocked(func() {
		owned := i.buildLocked(EndOptions{Status: StatusPaused, PauseReason: o.Reason}, responseText, responseOK, false)
		props = customProperties(o.ExtraProperties, i.capture, owned)
		maps.Copy(props, owned)
	})
	// Finalization belongs to segment latency, not the subsequent paused interval.
	i.pausedAt = time.Now()
	if props != nil {
		i.sendLocked("ai_response_received", func() map[string]any { return props })
	}
	i.calls, i.overflow, i.lastCall, i.lastOK = nil, nil, nil, nil
	for key := range i.seen {
		i.seen[key] = nil
	}
	carried := make([]*recordedTool, 0)
	for _, tool := range i.tools {
		if i.carriedLocked(tool) {
			carried = append(carried, tool)
		} else {
			// Counted here: a later report of its ID must not count it again.
			i.countToolIDLocked(tool.id)
		}
	}
	i.tools, i.toolOverflow, i.toolsByID = carried, nil, map[string]*recordedTool{}
	i.foldedByID, i.foldedIDs = nil, nil // a later outcome for a call folded here no longer counts
	for _, tool := range carried {
		// Carried into a new segment, it is an ordinary tool there, as after a JSON restore.
		tool.capped = false
		if tool.id != "" {
			i.toolsByID[tool.id] = tool
		}
	}
	i.restartOrderLocked()
	i.primary, i.hint, i.clientDisconnected, i.firstToken = nil, nil, false, -1
	i.answerSource, i.spanAnswerSource = nil, nil
	i.prompt, i.answer, i.spanAnswer, i.messages = "", "", "", nil // not in the snapshot, so not in an in-process resume
	i.compactions = 0
	snapshot, ok = i.snapshotLocked()
	// The flight stays in progress until unlock finishes delivery and deferred reporting.
	return snapshot, ok
}

// admitSeenLocked remembers a response ID of the current segment. At the limit it evicts the
// smallest completed-segment key (nil value), so earlier segments never crowd out new IDs.
func (i *Interaction) admitSeenLocked(key string, r *recordedCall) {
	if len(i.seen) >= cfg().limits.MaxCallsPerInteraction {
		evict, found := "", false
		for k, v := range i.seen {
			if v == nil && (!found || compareUTF16(k, evict) < 0) {
				evict, found = k, true
			}
		}
		if !found {
			return
		}
		delete(i.seen, evict)
	}
	i.seen[key] = r
}

// checkDisconnected runs the request callback without holding the interaction lock.
func (i *Interaction) checkDisconnected() {
	leave := i.enterCallback(false)
	defer leave()
	i.mu.Lock()
	fn, known := i.disconnected, i.clientDisconnected
	i.mu.Unlock()
	if known || fn == nil {
		return
	}
	var disconnected bool
	safely(func() { disconnected = fn() })
	if disconnected {
		i.mu.Lock()
		i.clientDisconnected = true
		i.mu.Unlock()
	}
}

// Resume resumes a paused run in this process: the next segment starts now. A model or tool call
// recorded while paused resumes it too. It does nothing unless the run is paused.
func (i *Interaction) Resume() {
	if i.pauseGuard.Load() {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.resumeLocked()
}

func (i *Interaction) resumeLocked() {
	i.resumeAtLocked(time.Time{})
}

// Late span reports resume at their start, when it belongs to the paused interval.
func (i *Interaction) resumeAtLocked(start time.Time) {
	if i.pausedAt.IsZero() || i.ended || i.pausing {
		return
	}
	if start.IsZero() || start.Before(i.pausedAt) {
		start = time.Now()
	}
	i.pausedTotal += max(start.Sub(i.pausedAt), 0)
	i.pausedAt = time.Time{}
	i.started = start
	reopen(i)
}

// Paused reports whether the run is paused and not resumed or ended yet.
func (i *Interaction) Paused() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.pausing || !i.pausedAt.IsZero()
}

// snapshotLocked is the paused run's snapshot; not ok unless it is paused.
func (i *Interaction) snapshotLocked() (PausedInteraction, bool) {
	if i.ended || i.pausedAt.IsZero() {
		return PausedInteraction{}, false
	}
	snapshot := PausedInteraction{
		PauseToken:    i.pauseToken,
		InteractionID: i.id, ConversationID: i.conversationID, Trigger: i.trigger,
		PauseCount: i.pauseCount, TotalPausedMS: roundMS(i.pausedTotal), PausedAt: i.pausedAt.UnixMilli(),
		UserID: i.userID, AnonymousID: i.anonymousID, SessionID: i.sessionID, Feature: i.feature, Surface: i.surface,
		AccountID: i.accountID, OnBehalfOf: i.onBehalfOf, TriggerSource: i.triggerSource, TaskName: i.taskName,
		AgentVersion: i.agentVersion, Variant: i.variant, Confidence: i.confidence,
		TriggerEventID: i.triggerEventID, ParentInteractionID: i.parent, Intent: i.intent, TraceID: i.traceID, SDKTraceID: i.sdkTraceID,
		Outcome: i.outcome, Integration: i.integration, LastFailedCallType: i.lastFailedCallType,
	}
	if i.primary != nil {
		p := map[string]any{"model": i.primary.model, "calls": i.primary.calls}
		put(p, "provider", i.primary.provider)
		if i.primary.persistent {
			p["persistent"] = true
		}
		snapshot.Primary = p
	}
	if i.hint != nil {
		h := map[string]any{"status": string(i.hint.status), "calls": i.hint.calls}
		put(h, "errorType", i.hint.errorType)
		put(h, "pauseReason", string(i.hint.pauseReason))
		snapshot.OutcomeHint = h
	}
	if i.callCount > 0 {
		snapshot.ReportCount = Ptr(i.callCount)
	}
	if i.successfulCallSequence > 0 {
		snapshot.SuccessfulCallSequence = Ptr(i.successfulCallSequence)
	}
	if i.compactions > 0 {
		snapshot.PendingCompactions = Ptr(i.compactions)
	}
	// Only call_index needs it, which is sent with WithLLMCallEvents.
	if i.callSeq > 0 && cfg().emitLLMCalls {
		snapshot.CallSequence = Ptr(i.callSeq)
	}
	for key := range i.seen {
		provider, responseID, _ := strings.Cut(key, "\x00")
		snapshot.SeenResponseIDs = append(snapshot.SeenResponseIDs, [2]string{provider, responseID})
	}
	slices.SortFunc(snapshot.SeenResponseIDs, func(a, b [2]string) int {
		if n := compareUTF16(a[0], b[0]); n != 0 {
			return n
		}
		return compareUTF16(a[1], b[1])
	})
	calls := append(slices.Clone(i.calls), i.overflow...)
	for _, c := range calls {
		p := i.pendingCallLocked(c)
		if c == i.lastCall {
			p["last"] = true
		}
		if c == i.lastOK {
			p["last_ok"] = true
		}
		snapshot.PendingCalls = append(snapshot.PendingCalls, p)
	}
	for _, role := range []struct {
		c   *recordedCall
		key string
	}{{i.lastCall, "last"}, {i.lastOK, "last_ok"}} {
		if role.c != nil && !slices.Contains(calls, role.c) {
			p := i.pendingCallLocked(role.c)
			p["history_only"], p[role.key] = true, true
			snapshot.PendingCalls = append(snapshot.PendingCalls, p)
		}
	}
	// A folded group's unsent call event: it restores as that event and adds no totals.
	for _, c := range i.pendingOverflowCalls {
		p := i.pendingCallLocked(c)
		p["history_only"] = true
		snapshot.PendingCalls = append(snapshot.PendingCalls, p)
	}
	for _, t := range i.tools {
		w := t
		if t.capped && t.settled {
			w = asFoldedTotals(t)
		}
		p := pendingTool(w)
		if t.capped {
			p["overflow"] = true
		}
		snapshot.PendingTools = append(snapshot.PendingTools, p)
	}
	for _, t := range i.toolOverflow {
		p := pendingTool(t)
		p["overflow"] = true
		snapshot.PendingTools = append(snapshot.PendingTools, p)
	}
	snapshot.CountedToolIDs = slices.Clone(i.countedToolIDs)
	if i.pauseSessionHidden {
		snapshot.SessionID = 0
	}
	if i.pauseContextSet && i.pauseContext != nil {
		snapshot.Context, _ = deepCopyJSON(i.pauseContext).(map[string]any) // never the live form
	}
	return snapshot, true
}

// Snapshot records hold usage and tool metadata, and the stored content of a call whose event is
// still pending; never callback objects.
func pendingNumber(p map[string]any, key string) float64 {
	var n float64
	switch v := p[key].(type) {
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case float64:
		n = v
	case json.Number: // a snapshot decoded with Decoder.UseNumber
		n, _ = v.Float64()
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return 0
	}
	return n
}
func pendingText(p map[string]any, key string) string { s, _ := p[key].(string); return s }
func pendingBool(p map[string]any, key string) bool   { b, _ := p[key].(bool); return b }

func pendingCall(c *recordedCall) map[string]any {
	p := map[string]any{}
	put(p, "span_id", c.spanID)
	// Preserve event deferral and twin identity across a JSON round trip.
	p["call_event_pending"] = c.callEventPending
	p["call_event_emitted"] = c.callEventEmitted
	if c.spanSource != nil {
		p["span_source"] = spanSourceSnapshot(c.spanSource)
	}
	// Shared twin keys; keep RFC3339Nano UTC timestamps for released Go readers.
	p["from_span"], p["matched"], p["usage_known"] = c.fromSpan, c.twinMatched, !c.usageUnknown
	p["credits_explicit"] = c.creditsExplicit
	if c.costExplicit {
		p["cost_explicit"] = true
	}

	p["report_sequence"] = c.reportSequence
	if c.callIndex > 0 {
		p["call_index"] = c.callIndex
	}
	if !c.startedAt.IsZero() {
		p["started_at"] = c.startedAt.UTC().Format(time.RFC3339Nano)
	}
	if !c.endedAt.IsZero() {
		p["ended_at"] = c.endedAt.UTC().Format(time.RFC3339Nano)
	}
	// A folded group's partial sums are unknown to the other SDKs: written only when complete.
	if c.credits != nil && !c.uncredited {
		p["credits"] = *c.credits
	}
	put(p, "call_purpose", c.callPurpose)
	if c.fallbackUsed != nil {
		p["fallback_used"] = *c.fallbackUsed
	}
	if c.byok != nil {
		p["byok"] = *c.byok
	}
	if c.latency != nil {
		p["latency_ms"] = float64(*c.latency) / float64(time.Millisecond)
	}
	if c.ttft != nil {
		p["time_to_first_token_ms"] = float64(*c.ttft) / float64(time.Millisecond)
	}
	if c.unpriced {
		p["unpriced"] = true
	}
	if c.feesUnknown {
		p["fees_unknown"] = true
	}
	put(p, "provider", c.provider)
	put(p, "model", c.model)
	put(p, "raw_model", c.rawModel)
	put(p, "requested_model", c.requestedModel)
	put(p, "agent_name", c.agentName)
	p["call_count"] = c.callCount
	p["error_count"] = c.errorCount
	p["input_tokens"] = c.inputTokens
	p["output_tokens"] = c.outputTokens
	if c.reasoningTokens != nil {
		p["reasoning_tokens"] = *c.reasoningTokens
	}
	p["cached_input_tokens"] = c.cachedInputTokens
	p["cache_write_tokens"] = c.cacheWriteTokens
	p["cache_write_1h_tokens"] = c.cacheWrite1
	if c.costUSD != nil && !c.unpriced {
		p["cost_usd"] = *c.costUSD
		p["cost_source"] = c.costSource
	}
	put(p, "finish_reason", c.finishReason)
	put(p, "error_type", c.errorType)
	put(p, "response_id", c.responseID)
	put(p, "service_tier", c.serviceTier)
	p["server_tool_call_count"] = c.serverToolCallCount
	if c.serverToolCostUSD != nil && !c.feesUnknown {
		p["server_tool_cost_usd"] = *c.serverToolCostUSD
	}
	return p
}

// pendingCallLocked is the call's snapshot record. A call whose event is still pending also holds
// the content that event sends at this pause: built as callEventLocked builds it and fitted as
// emit fits it, with no side effect (nothing sent, no warning, no state touched), and copied.
func (i *Interaction) pendingCallLocked(c *recordedCall) map[string]any {
	p := pendingCall(c)
	if c.content == nil || !c.callEventPending {
		return p
	}
	props := i.callEventLocked(c)
	for _, key := range []string{"input_messages", "output_tool_calls"} {
		if v, ok := props[key]; ok {
			// Plain values only, so no app code runs here; what the event drops is dropped here too.
			if safe, ok := jsonSafe(v); ok {
				props[key] = safe
			} else {
				delete(props, key)
				if key == "input_messages" {
					delete(props, "input_truncated")
				}
			}
		}
	}
	fitted := fitPropertiesQuiet("ai_llm_response_received", props)
	// Older readers decode every number as float64 and fail the whole snapshot on one it can't hold.
	for _, key := range []string{"input_messages", "output_tool_calls"} {
		if v, ok := fitted[key]; ok && !float64Readable(v) {
			delete(fitted, key)
			if key == "input_messages" {
				delete(fitted, "input_truncated")
			}
		}
	}
	for _, key := range []string{"input_messages", "input_truncated", "output_text", "output_tool_calls"} {
		if v, ok := fitted[key]; ok {
			p[key] = deepCopyJSON(v)
		}
	}
	return p
}

// float64Readable reports whether v's JSON decodes with plain encoding/json.
func float64Readable(v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	var decoded any
	return json.Unmarshal(b, &decoded) == nil
}

// restoredContent is a pending call's stored content, copied; nil when it has none.
func restoredContent(p map[string]any) *callContent {
	content := &callContent{inputTruncated: pendingBool(p, "input_truncated")}
	content.inputMessages, _ = deepCopyJSON(p["input_messages"]).([]any)
	content.outputText, content.hasOutputText = p["output_text"].(string)
	content.outputToolCalls, _ = deepCopyJSON(p["output_tool_calls"]).([]any)
	if content.inputMessages == nil && !content.hasOutputText && content.outputToolCalls == nil {
		return nil
	}
	return content
}

// Older snapshots use RFC 3339 or nanoseconds instead of epoch milliseconds.
func pendingTime(p map[string]any, edge string) time.Time {
	switch at := p[edge+"_at"].(type) {
	case string:
		t, _ := time.Parse(time.RFC3339Nano, at)
		return t
	case nil:
		if _, present := p[edge+"_at"]; present {
			return time.Time{}
		}
		// Nanoseconds exceed pendingNumber's safe-integer range.
		switch ns := p[edge+"_ns"].(type) {
		case float64:
			return time.Unix(0, int64(ns))
		case int64:
			return time.Unix(0, ns)
		case json.Number:
			n, _ := ns.Int64()
			return time.Unix(0, n)
		}
		return time.Time{}
	}
	seconds, fraction := math.Modf(pendingNumber(p, edge+"_at") / 1000)
	return time.Unix(int64(seconds), int64(math.Round(fraction*1e9)))
}

func pendingTool(c *recordedTool) map[string]any {
	p := map[string]any{}
	put(p, "tool_name", c.name)
	put(p, "raw_name", c.rawName)
	put(p, "tool_call_id", c.id)
	put(p, "agent_name", c.agentName)
	// An empty key differs from an agent named later: restore must not fall back to that name.
	if c.agentKey != "" || (c.agentName != "" && !c.unkeyed) {
		p["agent_key"] = c.agentKey
	}
	put(p, "mcp_server", c.mcpServer)
	put(p, "parent_tool", c.parentTool)
	p["call_count"] = c.calls
	if c.err != nil {
		p["error"] = *c.err
	}
	put(p, "error_type", c.errorType)
	if c.duration != nil {
		p["duration_ms"] = float64(*c.duration) / float64(time.Millisecond)
	}
	// A folded group's totals; its own error, error_type and duration_ms stay absent.
	if c.foldErrors != nil {
		p["error_count"] = *c.foldErrors
	}
	if len(c.foldErrorTypes) > 0 {
		types := make(map[string]any, len(c.foldErrorTypes))
		for errorType, n := range c.foldErrorTypes {
			types[errorType] = n
		}
		p["error_types"] = types
	}
	if c.foldMeasured > 0 {
		p["measured_count"], p["total_duration_ms"], p["max_duration_ms"] = c.foldMeasured, c.foldMS, c.foldMaxMS
	}
	if c.ruleOutcome != nil {
		outcome := map[string]any{"suppressed": c.ruleOutcome.suppressed, "properties": maps.Clone(c.ruleOutcome.properties)}
		if c.ruleOutcome.resultSize >= 0 {
			outcome["result_size_bytes"] = c.ruleOutcome.resultSize
		}
		if errorType := eventErrorType(c.ruleOutcome.errorType, c); errorType != "" {
			outcome["error_type"] = errorType
		}
		p["rule_outcome"] = outcome
	}
	// Seen without an outcome (a duration-only result) still ends a wait: restore needs it.
	if c.resultSeen {
		p["result_seen"] = true
	}
	if c.structuredCandidate {
		p["structured_candidate"] = true
		if c.eventEmitted {
			p["tool_event_emitted"] = true
		}
	}
	p["settled"] = c.settled
	p["fired"] = c.fired
	return p
}

// selectionObject normalizes positional metadata in older Python snapshots.
func selectionObject(value any, primary bool) map[string]any {
	if object, ok := value.(map[string]any); ok {
		return object
	}
	list, ok := value.([]any)
	if !ok || len(list) < 3 || len(list) > 4 {
		return nil
	}
	if primary {
		p := map[string]any{"provider": list[0], "model": list[1], "calls": list[2]}
		if len(list) == 4 {
			p["persistent"] = list[3]
		}
		return p
	}
	h := map[string]any{"status": list[0], "errorType": list[1], "calls": list[2]}
	if len(list) == 4 {
		h["pauseReason"] = list[3]
	}
	return h
}

func selectionCalls(p map[string]any) (int, bool) {
	switch value := p["calls"].(type) {
	case int:
		return value, value >= 0
	case float64:
		return int(value), value >= 0 && value <= 9007199254740991 && math.Trunc(value) == value
	default:
		return 0, false
	}
}

func (i *Interaction) restorePending(snapshot *PausedInteraction) {
	i.lastFailedCallType = snapshot.LastFailedCallType
	if validSDKTrace(snapshot.SDKTraceID) {
		i.sdkTraceID = snapshot.SDKTraceID
	}
	for _, p := range snapshot.PendingCalls {
		c := &recordedCall{}
		c.callEventPending = pendingBool(p, "call_event_pending")
		c.callEventEmitted = pendingBool(p, "call_event_emitted")
		c.spanSource = restoredSpanSource(p["span_source"])
		c.callIndex = int(pendingNumber(p, "call_index"))
		c.spanID = pendingText(p, "span_id")
		// Older Go snapshots used twin_matched and usage_unknown.
		c.fromSpan = pendingBool(p, "from_span")
		if _, present := p["matched"]; present {
			c.twinMatched = pendingBool(p, "matched")
		} else {
			c.twinMatched = pendingBool(p, "twin_matched")
		}
		if _, present := p["usage_known"]; present {
			c.usageUnknown = !pendingBool(p, "usage_known")
		} else {
			c.usageUnknown = pendingBool(p, "usage_unknown")
		}
		c.creditsExplicit = pendingBool(p, "credits_explicit")
		if _, present := p["credits_explicit"]; !present {
			c.creditsExplicit = p["credits"] != nil
		}
		c.startedAt, c.endedAt = pendingTime(p, "started"), pendingTime(p, "ended")
		if p["credits"] != nil {
			c.credits = Ptr(pendingNumber(p, "credits"))
		}
		c.uncredited = pendingBool(p, "uncredited")
		c.callPurpose = pendingText(p, "call_purpose")
		if v, ok := p["fallback_used"].(bool); ok {
			c.fallbackUsed = Ptr(v)
		}
		if v, ok := p["byok"].(bool); ok {
			c.byok = Ptr(v)
		}
		if p["latency_ms"] != nil {
			c.latency = Ptr(time.Duration(pendingNumber(p, "latency_ms") * float64(time.Millisecond)))
		} else {
			// Node.js and Python stamp an untimed call with its report time; here untimed is a zero start.
			c.startedAt = time.Time{}
		}
		if p["time_to_first_token_ms"] != nil {
			c.ttft = Ptr(time.Duration(pendingNumber(p, "time_to_first_token_ms") * float64(time.Millisecond)))
		}
		c.unpriced = pendingBool(p, "unpriced")
		c.feesUnknown = pendingBool(p, "fees_unknown")
		c.provider = pendingText(p, "provider")
		c.model = canonicalModel(pendingText(p, "model"))
		c.rawModel = first(pendingText(p, "raw_model"), pendingText(p, "model"))
		c.requestedModel = pendingText(p, "requested_model")
		c.agentName = pendingText(p, "agent_name")
		c.callCount = int(pendingNumber(p, "call_count"))
		c.errorCount = int(pendingNumber(p, "error_count"))
		c.inputTokens = int(pendingNumber(p, "input_tokens"))
		c.outputTokens = int(pendingNumber(p, "output_tokens"))
		if p["reasoning_tokens"] != nil {
			c.reasoningTokens = Ptr(int(pendingNumber(p, "reasoning_tokens")))
		}
		c.cachedInputTokens = int(pendingNumber(p, "cached_input_tokens"))
		c.cacheWriteTokens = int(pendingNumber(p, "cache_write_tokens"))
		c.cacheWrite1 = int(pendingNumber(p, "cache_write_1h_tokens"))
		if p["cost_usd"] != nil {
			c.costUSD = Ptr(pendingNumber(p, "cost_usd"))
		}
		c.finishReason = pendingText(p, "finish_reason")
		c.errorType = pendingText(p, "error_type")
		c.costExplicit = pendingBool(p, "cost_explicit")
		if _, present := p["cost_explicit"]; !present {
			c.costExplicit = c.costUSD != nil && c.errorType != ""
		}
		if c.errorType != "" {
			if !c.costExplicit {
				c.costUSD = nil
			}
			if !c.creditsExplicit {
				c.credits = nil
			}
		}
		if c.unpriced {
			c.costUSD = nil
			c.errorType = ""
		}
		if c.costUSD != nil {
			c.costSource = leastCertainCost(pendingText(p, "cost_source"), "")
			if c.costSource == "" {
				c.costSource = costRegistered
				if c.costExplicit {
					c.costSource = costReported
				}
			}
		}
		c.responseID = pendingText(p, "response_id")
		c.serviceTier = pendingText(p, "service_tier")
		c.serverToolCallCount = int(pendingNumber(p, "server_tool_call_count"))
		if p["server_tool_cost_usd"] != nil && !c.feesUnknown {
			c.serverToolCostUSD = Ptr(pendingNumber(p, "server_tool_cost_usd"))
		}
		c.callCount = max(c.callCount, 1)
		// Already masked: sent as is, only when this interaction sends call content.
		if c.callEventPending && i.capture.LLMCalls && cfg().emitLLMCalls {
			c.content = restoredContent(p)
		}
		// Neither marker: a folded group's unsent call event, not the last call's outcome.
		if pendingBool(p, "history_only") && c.callEventPending && !pendingBool(p, "last") && !pendingBool(p, "last_ok") {
			i.pendingOverflowCalls = append(i.pendingOverflowCalls, c)
			continue
		}
		if !pendingBool(p, "history_only") {
			if key := c.provider + "\x00" + c.responseID; c.responseID != "" {
				if _, seen := i.seen[key]; seen {
					i.seen[key] = c
				}
			}
			i.calls = append(i.calls, c)
			i.callCount++ // report order is independent of aggregate call counts
			c.reportSequence = i.callCount
		}
		if _, ok := p["report_sequence"]; ok {
			c.reportSequence = int(pendingNumber(p, "report_sequence"))
		}
		if pendingBool(p, "last") {
			i.lastCall = c
		}
		if pendingBool(p, "last_ok") {
			i.lastOK = c
		}
	}
	if snapshot.CallSequence != nil {
		i.callSeq = *snapshot.CallSequence
	}
	if snapshot.ReportCount != nil {
		i.callCount = *snapshot.ReportCount
	}
	if i.lastCall != nil {
		i.lastCall.reportSequence = i.callCount
	}
	if snapshot.SuccessfulCallSequence != nil {
		i.successfulCallSequence = *snapshot.SuccessfulCallSequence
		if i.lastOK != nil {
			i.lastOK.reportSequence = i.successfulCallSequence
		}
	} else if i.lastOK != nil {
		i.successfulCallSequence = i.callCount
	}
	if p := selectionObject(snapshot.Primary, true); p != nil {
		if calls, ok := selectionCalls(p); ok {
			if model, valid := p["model"].(string); valid {
				i.primary = &primarySelection{model: model, provider: pendingText(p, "provider"), calls: calls, persistent: pendingBool(p, "persistent")}
			}
		}
	}
	if h := selectionObject(snapshot.OutcomeHint, false); h != nil {
		status := ResponseStatus(pendingText(h, "status"))
		if calls, ok := selectionCalls(h); ok && responseStatuses[status] {
			errorKey, reasonKey := "errorType", "pauseReason"
			if _, present := h[errorKey]; !present {
				errorKey = "error_type"
			}
			if _, present := h[reasonKey]; !present {
				reasonKey = "pause_reason"
			}
			i.hint = &outcomeHint{status: status, errorType: pendingText(h, errorKey), calls: calls, pauseReason: PauseReason(pendingText(h, reasonKey))}
		}
	}
	for _, p := range snapshot.PendingTools {
		c := &recordedTool{}
		c.name = pendingText(p, "tool_name")
		c.rawName = pendingText(p, "raw_name")
		c.id = pendingText(p, "tool_call_id")
		c.agentName = pendingText(p, "agent_name")
		var keyed bool
		c.agentKey, keyed = p["agent_key"].(string)
		c.unkeyed = !keyed
		c.mcpServer = pendingText(p, "mcp_server")
		c.parentTool = pendingText(p, "parent_tool")
		c.calls = int(pendingNumber(p, "call_count"))
		if v, ok := p["error"].(bool); ok {
			c.err = Ptr(v)
		}
		c.errorType = pendingText(p, "error_type")
		if p["duration_ms"] != nil {
			c.duration = Ptr(time.Duration(pendingNumber(p, "duration_ms") * float64(time.Millisecond)))
		}
		if p["error_count"] != nil {
			c.foldErrors = Ptr(int(pendingNumber(p, "error_count")))
		}
		c.foldErrorTypes = restoreErrorTypes(p["error_types"])
		c.foldMeasured = int(pendingNumber(p, "measured_count"))
		c.foldMS, c.foldMaxMS = pendingNumber(p, "total_duration_ms"), pendingNumber(p, "max_duration_ms")
		c.settled = pendingBool(p, "settled")
		c.fired = pendingBool(p, "fired")
		c.structuredCandidate = pendingBool(p, "structured_candidate")
		c.resultSeen = pendingBool(p, "result_seen")
		c.eventEmitted = pendingBool(p, "tool_event_emitted")
		c.calls = max(c.calls, 1)
		if outcome, ok := p["rule_outcome"].(map[string]any); ok {
			c.ruleOutcome = &toolRuleOutcome{suppressed: pendingBool(outcome, "suppressed"), properties: maps.Clone(outcome["properties"].(map[string]any)), resultSize: -1}
			if _, ok := outcome["result_size_bytes"]; ok {
				c.ruleOutcome.resultSize = int(pendingNumber(outcome, "result_size_bytes"))
			}
			c.ruleOutcome.errorType, _ = outcome["error_type"].(string)
		}
		if pendingBool(p, "overflow") {
			// An overflow record with an ID that never ran was kept past the cap, in case a pause waits on it.
			c.capped = c.id != "" && !c.settled
			if !c.capped {
				i.foldToolLocked(c)
				continue
			}
		}
		i.tools = append(i.tools, c)
		if c.id != "" {
			i.toolsByID[c.id] = c
		}
	}
	for _, id := range snapshot.CountedToolIDs {
		i.countToolIDLocked(id)
	}
	i.restartOrderLocked()
}

// restartOrderLocked: a segment after a pause starts with its carried and pending tools, then the
// calls recorded during pause delivery: the order a JSON snapshot can rebuild, so both resume paths agree.
func (i *Interaction) restartOrderLocked() {
	i.order, i.lastAgent = 0, ""
	clear(i.agentCalls)
	for _, t := range i.tools {
		t.order, t.keyCall = 0, 0
	}
	for _, c := range append(slices.Clone(i.calls), i.overflow...) {
		i.stampCallLocked(c)
	}
}

// taskStarted marks a task and sends ai_task_started when enabled and the run did not resume.
func (i *Interaction) taskStarted() {
	i.mu.Lock()
	defer i.unlock()
	i.isTask = true
	if !cfg().emitTaskStarted || i.resumed {
		return
	}
	if !i.ended {
		i.sendLocked("ai_task_started", i.baseLocked)
	}
}

// End sends the segment response. A paused end can resume; a final end is idempotent.
func (i *Interaction) End(o EndOptions) {
	if i != nil && i.untracked {
		// Nothing to send; a run refused at the cap leaves product span lookup.
		safely(func() { forgetRefused(i) })
		return
	}
	// App serializers obey the same capture callback boundary as Pause.
	if i != nil && captureRunning() {
		i.callbackMu.Lock()
		same := i.callbackCallers[callbackCaller()] > 0
		i.callbackMu.Unlock()
		if same {
			return
		}
	}
	safely(func() { i.end(o) })
}

// releasePause ends the pause flight, then sends the wrapper end that arrived during it.
func (i *Interaction) releasePause() {
	i.pendingMu.Lock()
	i.pauseGuard.Store(false)
	pending := i.pendingEnd
	i.pendingEnd = nil
	if pending != nil {
		i.pendingRunning++
	}
	i.pendingMu.Unlock()
	if pending == nil {
		return
	}
	// pendingDone stays discoverable until the end is delivered, unless another pause requeued one.
	defer func() {
		i.pendingMu.Lock()
		defer i.pendingMu.Unlock()
		i.pendingRunning--
		if i.pendingRunning == 0 && i.pendingEnd == nil && i.pendingDone != nil {
			close(i.pendingDone)
			i.pendingDone = nil
		}
	}()
	i.end(*pending)
}

// queueEndLocked holds a wrapper end until the in-flight pause finishes; pendingMu is held.
func (i *Interaction) queueEndLocked(o EndOptions) {
	i.pendingEnd = &o
	if i.pendingDone == nil {
		i.pendingDone = make(chan struct{})
	}
}

// endBlockedLocked releases mu after end found the run busy or settled. A wrapper-owned end that
// met a pause started since the first guard waits for that pause instead of being dropped.
func (i *Interaction) endBlockedLocked(o EndOptions) {
	wait := o.afterPause && i.pausing && !i.ended
	i.mu.Unlock()
	if !wait {
		return
	}
	i.pendingMu.Lock()
	if i.pauseGuard.Load() {
		i.queueEndLocked(o)
		i.pendingMu.Unlock()
		return
	}
	i.pendingMu.Unlock()
	// The pause finished in between: evaluate the end again.
	i.end(o)
}

func (i *Interaction) end(o EndOptions) {
	if i.pauseGuard.Load() {
		if o.afterPause {
			i.pendingMu.Lock()
			if i.pauseGuard.Load() {
				i.queueEndLocked(o)
				i.pendingMu.Unlock()
				return
			}
			i.pendingMu.Unlock()
		} else {
			return
		}
	}
	i.mu.Lock()
	if i.ended || i.ending || i.pausing || (o.endReason != "" && !i.pausedAt.IsZero()) || (o.endReason == endReasonTTL && !ttlSelected(i)) {
		i.endBlockedLocked(o)
		return
	}
	pausingHint := o.Status == "" && i.hint != nil && i.hint.calls == i.callCount && i.hint.status == StatusPaused
	if o.endReason == "" && (o.Status == StatusPaused || pausingHint) {
		if o.PauseReason == "" && pausingHint {
			o.PauseReason = i.hint.pauseReason
		}
		if o.ClientDisconnected {
			i.clientDisconnected = true
		}
		i.mu.Unlock()
		i.pause(PauseOptions{Reason: o.PauseReason, ResponseText: o.ResponseText, ExtraProperties: o.ExtraProperties})
		return
	}
	hooks := i.beforeEnd
	i.beforeEnd = nil
	i.mu.Unlock()
	for _, fn := range hooks {
		safely(fn)
	}
	// Calls whose outcome never arrived are sent now, as unknown. Drain tools
	// appended by callbacks before applying the span rules, as Node does.
	for nextTool := 0; ; {
		i.mu.Lock()
		if nextTool >= len(i.tools) {
			i.mu.Unlock()
			break
		}
		tools := slices.Clone(i.tools[nextTool:])
		nextTool = len(i.tools)
		i.mu.Unlock()
		i.fireToolEvents(tools, true)
	}

	if o.Status != "" && !responseStatuses[o.Status] {
		warnOnce("invalid-status", fmt.Sprintf("End: invalid status of type %T; using the status derived from the calls", o.Status), 0)
		o.Status = ""
	}
	i.mu.Lock()
	if i.ended || i.ending || i.pausing || (o.endReason != "" && !i.pausedAt.IsZero()) || (o.endReason == endReasonTTL && !ttlSelected(i)) {
		i.endBlockedLocked(o)
		return
	}
	if o.ClientDisconnected {
		i.clientDisconnected = true
	}
	hintedPause := o.Status == "" && i.hint != nil && i.hint.calls == i.callCount && i.hint.status == StatusPaused
	if o.endReason == "" && (o.Status == StatusPaused || hintedPause) {
		if o.PauseReason == "" && hintedPause {
			o.PauseReason = i.hint.pauseReason
		}
		i.mu.Unlock()
		i.pause(PauseOptions{Reason: o.PauseReason, ResponseText: o.ResponseText, ExtraProperties: o.ExtraProperties})
		return
	}
	i.filterSpanCallsLocked()
	var excluded []*recordedTool
	// Never resumed: a tool the pause still waits on never ran, so nothing counts it.
	neverResumed := !i.pausedAt.IsZero()
	i.tools = slices.DeleteFunc(i.tools, func(tool *recordedTool) bool {
		unrun := neverResumed && i.awaitedLocked(tool)
		if !tool.structuredPending() && !unrun {
			return false
		}
		if !unrun {
			excluded = append(excluded, tool)
		}
		if tool.id != "" {
			delete(i.toolsByID, tool.id)
		}
		return true
	})
	i.ending = true
	i.settled = true
	// Ended while paused: the wait counts as paused time and the final segment starts now.
	if !i.pausedAt.IsZero() {
		i.pausedTotal += max(time.Since(i.pausedAt), 0)
		i.pausedAt = time.Time{}
		i.started = time.Now()
	}
	i.mu.Unlock()
	for _, tool := range excluded {
		debugf("structured output: forced tool with no result", "tool_name", first(tool.rawName, tool.name), "tool_call_id", tool.id)
	}
	i.checkDisconnected()
	i.mu.Lock()
	responseText, responseOK := i.captureResponseLocked(o.ResponseText, false)
	i.ended, i.ending = true, false
	var props map[string]any
	i.emitPendingCallsLocked()
	i.buildSafelyLocked(func() {
		owned := i.buildLocked(o, responseText, responseOK, true)
		props = customProperties(o.ExtraProperties, i.capture, owned)
		maps.Copy(props, owned)
	})
	if props != nil {
		i.sendLocked("ai_response_received", func() map[string]any { return props })
	}
	answer := first(o.ResponseText, i.answer)
	snap := turnSnapshot{prompt: i.prompt, answer: answer, messages: i.messages}
	for _, t := range append(slices.Clone(i.tools), i.toolOverflow...) {
		if t.name != "" {
			snap.toolNames = append(snap.toolNames, t.name)
		}
	}
	i.answerSource, i.spanAnswerSource = nil, nil
	i.prompt, i.answer, i.spanAnswer, i.messages = "", "", "", nil
	i.unlock()
	unregister(i)
	sweepExpired()

	if props == nil || props["response_status"] != string(StatusSuccess) {
		return
	}
	c := cfg()
	var done []chan struct{}
	if i.classify && c.classifier != nil {
		if ch := scheduleClassification(i, snap, c.classifier); ch != nil {
			done = append(done, ch)
		}
	}
	if c.evaluator != nil {
		if ch := scheduleEvaluation(i, snap, c.evaluator); ch != nil {
			done = append(done, ch)
		}
	}
	if len(done) > 0 {
		all := make(chan struct{})
		go func() {
			for _, ch := range done {
				<-ch
			}
			close(all)
		}()
		i.mu.Lock()
		i.background = all
		i.mu.Unlock()
	}
}

// sendBackground sends a classification or score of an ended interaction.
func (i *Interaction) sendBackground(event string, extra map[string]any) {
	i.mu.Lock()
	defer i.unlock()
	p := i.baseLocked()
	p["trigger"] = string(i.trigger)
	maps.Copy(p, extra)
	i.sendLocked(event, func() map[string]any { return p })
}

// waitBackground waits for this interaction's classification and scores until ctx ends; false
// when they did not finish.
func (i *Interaction) waitBackground(ctx context.Context) bool {
	i.pendingMu.Lock()
	queued := i.pendingDone
	i.pendingMu.Unlock()
	if queued != nil {
		// A final end queued behind a concurrent pause is sent by that pause's goroutine.
		select {
		case <-queued:
		case <-ctx.Done():
			return false
		}
	}
	i.mu.Lock()
	ch := i.background
	i.mu.Unlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

func (i *Interaction) buildLocked(o EndOptions, responseText string, responseOK, final bool) map[string]any {
	calls := append(slices.Clone(i.calls), i.overflow...)
	last, lastOK := i.lastCall, i.lastOK
	status, errorType, pauseReason := o.Status, o.ErrorType, o.PauseReason
	// Generic application errors must not replace an unresolved provider classification.
	if (status == StatusError || status == "") && errorType == "app_error" {
		if providerStatus, providerError := i.providerFailureLocked(); providerError != "" {
			errorType = providerError
			status = providerStatus
		}
	}
	// Held provider failures settle in beforeEnd hooks. Preserve the task fallback only
	// when no current hint or successful retry has superseded the failure.
	if o.preferCallError && i.isTask && errorType == "app_error" && i.lastFailedCallType != "" &&
		i.successfulCallSequence < i.callCount &&
		(i.hint == nil || i.hint.calls != i.callCount) {
		errorType = i.lastFailedCallType
		status = statusForErrorType(errorType)
	}
	if status == "" && i.hint != nil && i.hint.calls == i.callCount {
		status = i.hint.status
		errorType = first(errorType, i.hint.errorType)
		if pauseReason == "" {
			pauseReason = i.hint.pauseReason
		}
	}
	if status == "" {
		finished := ""
		if last != nil {
			finished = i.finishErrorLocked(last)
		}
		switch {
		case last != nil && last.errorType != "":
			status = statusForErrorType(last.errorType)
			errorType = first(errorType, last.errorType)
		case finished != "":
			errorType = first(errorType, finished)
			status = statusForErrorType(finished)
		default:
			status = StatusSuccess
		}
	}
	if status == StatusCancelled {
		errorType = first(errorType, "cancelled")
	}
	p := i.baseLocked()
	p["response_status"] = string(status)
	if status == StatusPaused {
		if pauseReason != "" && !pauseReasons[pauseReason] {
			warnOnce("invalid-pause-reason", fmt.Sprintf("invalid pause reason of type %T", pauseReason), 0)
			pauseReason = ""
		}
		p["pause_reason"] = string(cmp.Or(pauseReason, PauseOther))
	}
	if status == StatusBlocked {
		reason := o.BlockReason
		if reason != "" && !blockReasons[reason] {
			warnOnce("invalid-block-reason", fmt.Sprintf("invalid block reason of type %T", reason), 0)
			reason = ""
		}
		p["block_reason"] = string(cmp.Or(reason, BlockOther))
	}
	p["trigger"] = string(i.trigger)
	if i.clientDisconnected {
		p["client_disconnected"] = true
	}
	named := lastOK
	if named == nil {
		named = last
	}
	if i.primary != nil && (i.primary.persistent || i.successfulCallSequence <= i.primary.calls) {
		put(p, "primary_model", i.primary.model)
		put(p, "primary_provider", i.primary.provider)
	} else if named != nil {
		put(p, "primary_model", named.model)
		put(p, "primary_provider", named.provider)
	}
	p["latency_ms"] = roundMS(time.Since(i.started))
	firstToken := i.firstToken
	// Recorded calls count by their merged outcome: one a later report failed leaves the mark to a successful retry.
	for _, c := range i.calls {
		if d := c.firstTokenAt.Sub(i.started); c.errorType == "" && d >= 0 && (firstToken < 0 || d < firstToken) {
			firstToken = d
		}
	}
	if firstToken >= 0 {
		p["time_to_first_token_ms"] = roundMS(firstToken)
	}
	sum := func(f func(*recordedCall) int) int {
		n := 0
		for _, c := range calls {
			n += f(c)
		}
		return n
	}
	p["llm_call_count"] = sum(func(c *recordedCall) int { return c.callCount })
	allTools := append(slices.Clone(i.tools), i.toolOverflow...)
	// Pending forced tools and tools the pause waits on stay in the snapshot; a later segment counts them.
	if status == StatusPaused {
		allTools = slices.DeleteFunc(allTools, i.carriedLocked)
	}
	tools := 0
	for _, t := range allTools {
		tools += t.calls
	}
	p["tool_call_count"] = tools
	// A cancelled turn with no recorded call has unknown usage: omitted, not a free turn.
	if status != StatusCancelled || len(calls) > 0 {
		in := sum(func(c *recordedCall) int { return c.inputTokens })
		out := sum(func(c *recordedCall) int { return c.outputTokens })
		p["total_input_tokens"] = in
		p["total_output_tokens"] = out
		if slices.ContainsFunc(calls, func(c *recordedCall) bool { return c.reasoningTokens != nil }) {
			p["total_reasoning_tokens"] = sum(func(c *recordedCall) int {
				if c.reasoningTokens == nil {
					return 0
				}
				return *c.reasoningTokens
			})
		}
		p["total_tokens"] = in + out
		p["total_cached_input_tokens"] = sum(func(c *recordedCall) int { return c.cachedInputTokens })
		p["total_cache_write_tokens"] = sum(func(c *recordedCall) int { return c.cacheWriteTokens })
	}
	if total, source := pricedTotal(calls); source != "" {
		p["total_cost_usd"] = total
		p["total_cost_source"] = source
	}
	if lastOK != nil {
		put(p, "finish_reason", lastOK.finishReason)
	}
	if status != StatusSuccess && status != StatusBlocked {
		put(p, "error_type", errorType)
	}
	put(p, "intent", i.intent)
	put(p, "outcome", i.outcome)
	put(p, "confidence", string(i.confidence))
	if i.compactions > 0 {
		p["compaction_count"] = i.compactions
	}
	if credits, ok := creditedTotal(calls); ok {
		p["total_credits"] = credits
	}
	if b := usageBreakdown(calls); len(b) > 0 {
		p["usage_breakdown"] = b
	}
	if i.toolBreakdown && len(allTools) > 0 {
		p["tool_breakdown"] = toolBreakdown(allTools)
	}
	if responseOK {
		p["response_text"] = responseText
	}
	put(p, "trace_id", i.traceID)
	put(p, "end_reason", o.endReason)
	if final && i.pauseCount > 0 {
		p["pause_count"] = i.pauseCount
		p["total_paused_ms"] = roundMS(i.pausedTotal)
	}
	return p
}

// pricedTotal sums the known costs; the source is empty when no call was priced or a successful call was not.
func pricedTotal(calls []*recordedCall) (float64, string) {
	var source string
	total := 0.0
	for _, c := range calls {
		if c.unpriced {
			return 0, ""
		}
		if c.costUSD == nil {
			if c.errorType == "" {
				return 0, ""
			}
			continue
		}
		source = leastCertainCost(source, c.costSource)
		total += *c.costUSD
	}
	return round8(total), source
}

func usageBreakdown(calls []*recordedCall) []map[string]any {
	type group struct {
		first                                                    *recordedCall
		calls                                                    []*recordedCall
		callCount, input, output, cached, write, write1h, server int
		errors                                                   int
		reasoning                                                *int
	}
	var order []string
	groups := map[string]*group{}
	for _, c := range calls {
		key, _ := json.Marshal([]string{c.agentName, c.callPurpose, c.provider, c.model, c.requestedModel, c.serviceTier})
		g := groups[string(key)]
		if g == nil {
			g = &group{first: c}
			groups[string(key)] = g
			order = append(order, string(key))
		}
		g.calls = append(g.calls, c)
		g.callCount += c.callCount
		g.input += c.inputTokens
		g.output += c.outputTokens
		if c.reasoningTokens != nil {
			g.reasoning = Ptr(*c.reasoningTokens + derefInt(g.reasoning))
		}
		g.cached += c.cachedInputTokens
		g.write += c.cacheWriteTokens
		g.write1h += c.cacheWrite1
		g.server += c.serverToolCallCount
		g.errors += c.errorCount
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		g := groups[k]
		e := map[string]any{}
		put(e, "agent_name", g.first.agentName)
		put(e, "call_purpose", g.first.callPurpose)
		e["provider"] = nullable(g.first.provider)
		e["model"] = nullable(g.first.model)
		put(e, "requested_model", g.first.requestedModel)
		e["call_count"] = g.callCount
		e["input_tokens"] = g.input
		e["output_tokens"] = g.output
		if g.reasoning != nil {
			e["reasoning_tokens"] = *g.reasoning
		}
		e["total_tokens"] = g.input + g.output
		e["cached_input_tokens"] = g.cached
		e["cache_write_tokens"] = g.write
		if g.write1h > 0 {
			e["cache_write_1h_tokens"] = g.write1h
		}
		put(e, "service_tier", g.first.serviceTier)
		if g.server > 0 {
			e["server_tool_call_count"] = g.server
			fees, all := 0.0, true
			for _, c := range g.calls {
				if c.serverToolCallCount == 0 {
					continue
				}
				if c.serverToolCostUSD == nil || c.feesUnknown {
					all = false
					break
				}
				fees += *c.serverToolCostUSD
			}
			if all {
				e["server_tool_cost_usd"] = round8(fees)
			}
		}
		e["error_count"] = g.errors
		if cost, source := pricedTotal(g.calls); source != "" {
			e["cost_usd"] = cost
			e["cost_source"] = source
		}
		if credits, ok := creditedTotal(g.calls); ok {
			e["credits"] = credits
		}
		out = append(out, e)
	}
	return out
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func toolBreakdown(tools []*recordedTool) []map[string]any {
	type totals struct {
		name, agent, server, parent string
		calls, errors, measured     int
		known                       bool
		ms, maxMS                   float64
		errorTypes                  map[string]int
	}
	groups := map[[4]string]*totals{}
	for _, t := range tools {
		name := cmp.Or(t.name, "unknown")
		key := [4]string{t.agentName, t.mcpServer, name, t.parentTool}
		g := groups[key]
		if g == nil {
			g = &totals{name: name, agent: t.agentName, server: t.mcpServer, parent: t.parentTool, errorTypes: map[string]int{}}
			groups[key] = g
		}
		g.calls += t.calls
		if t.err != nil {
			g.known = true
			if *t.err {
				g.errors += t.calls
				g.errorTypes[cmp.Or(t.errorType, "api_error")] += t.calls
			}
		}
		if t.duration != nil {
			ms := float64(*t.duration) / float64(time.Millisecond)
			g.ms += ms
			g.measured += t.calls
			g.maxMS = max(g.maxMS, ms)
		}
		// A folded group's totals.
		if t.foldErrors != nil {
			g.known = true
			g.errors += *t.foldErrors
		}
		for errorType, n := range t.foldErrorTypes {
			g.errorTypes[errorType] += n
		}
		if t.foldMeasured > 0 {
			g.ms += t.foldMS
			g.measured += t.foldMeasured
			g.maxMS = max(g.maxMS, t.foldMaxMS)
		}
	}
	keys := make([][4]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	// UTF-16 code-unit order, as the Node.js and Python SDKs sort.
	slices.SortFunc(keys, func(a, b [4]string) int {
		for n := range a {
			if c := compareUTF16(a[n], b[n]); c != 0 {
				return c
			}
		}
		return 0
	})
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		g := groups[k]
		e := map[string]any{"tool_name": g.name, "call_count": g.calls}
		put(e, "agent_name", g.agent)
		put(e, "mcp_server", g.server)
		put(e, "parent_tool", g.parent)
		if g.known {
			e["error_count"] = g.errors
		}
		if g.errors > 0 {
			types := map[string]any{}
			for t, n := range g.errorTypes {
				types[t] = n
			}
			e["error_types"] = types
		}
		if g.measured > 0 {
			e["duration_ms"] = int64(math.Floor(g.ms + 0.5))
			e["measured_count"] = g.measured
			e["max_duration_ms"] = int64(math.Floor(g.maxMS + 0.5))
		}
		out = append(out, e)
	}
	return out
}

func compareUTF16(a, b string) int {
	ua, ub := []rune(a), []rune(b)
	ea, eb := utf16Units(ua), utf16Units(ub)
	return slices.Compare(ea, eb)
}

func utf16Units(rs []rune) []uint16 {
	out := make([]uint16, 0, len(rs))
	for _, r := range rs {
		if r >= 0x10000 {
			r -= 0x10000
			out = append(out, uint16(0xD800+(r>>10)), uint16(0xDC00+(r&0x3FF)))
			continue
		}
		out = append(out, uint16(r))
	}
	return out
}

func (i *Interaction) keepsTextLocked() bool {
	if i.ended || i.pausing || !i.pausedAt.IsZero() {
		return false
	}
	c := cfg()
	return (i.classify && c.classifier != nil) || c.evaluator != nil
}

func (i *Interaction) keepAnswerLocked(text string, fromSpan bool) {
	if fromSpan && i.capture.AnswerText {
		i.spanAnswer = text
		i.spanAnswerSource = nil
	}
	if text != "" && i.keepsTextLocked() {
		i.answer = text
		i.answerSource = nil
	}
}

// adoptAnalytics uses the client an integration was set up with when nothing more specific is.
func (i *Interaction) adoptAnalytics(c analytics.Client) {
	if c == nil {
		return
	}
	i.mu.Lock()
	defer i.unlock()
	if i.adapterAnalytics == nil {
		i.adapterAnalytics = c
		i.flushLocked()
	}
}

// callStarted: a model call of this interaction starts; the held prompt event goes out now.
func (i *Interaction) callStarted(ctx context.Context, integration string) {
	i.mu.Lock()
	if i.ended {
		i.mu.Unlock()
		return
	}
	i.resumeLocked()
	if i.integration == "" {
		i.integration = integration
	}
	i.mu.Unlock()
	i.fillTraceID(ctx)
	i.mu.Lock()
	defer i.unlock()
	if i.ended {
		return
	}
	// The trace callback can pause the run; the call has started, so it continues.
	i.resumeLocked()
	i.settled = true
	i.flushLocked()
}

// forCall is the interaction a model call starting now reports into: the context's active one,
// or a new ephemeral one the integration must end. Nil for the SDK's own (untracked) calls.
func forCall(ctx context.Context, integration string, client analytics.Client) (*Interaction, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if isUntracked(ctx) {
		return nil, false
	}
	active := FromContext(ctx)
	if active != nil && active.untracked {
		return nil, false
	}
	if active != nil && !active.Ended() {
		active.adoptAnalytics(client)
		active.callStarted(ctx, integration)
		return active, false
	}
	if active != nil {
		warnOnce("call-after-end", "a model call ran after its interaction ended, so it is reported as a separate answer", 0)
	}
	id := resolveIdentity(identityInputs{}, valuesFrom(ctx), cfg())
	trigger := TriggerSystem
	if id.userID != "" || id.anonymousID != "" {
		trigger = TriggerUser
	}
	o := InteractionOptions{Trigger: trigger, Classify: Ptr(false), adapterAnalytics: client}
	if active != nil {
		o.ParentInteractionID = active.id
	}
	var i *Interaction
	safely(func() {
		sweepExpired()
		if i = newInteraction(ctx, o); !register(i) {
			i = nil
		}
	})
	if i == nil {
		return nil, false
	}
	i.mu.Lock()
	i.integration = integration
	i.mu.Unlock()
	return i, true
}

func (i *Interaction) keepMessages(messages any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if messages != nil && i.keepsTextLocked() {
		i.messages = messages
	}
}

// capturesCallContent: integrations should hand over each call's input and output
// (input_messages, output_text, output_tool_calls): call events and content capture are both on.
func (i *Interaction) capturesCallContent() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return !i.ended && !i.untracked &&
		((i.capture.LLMCalls && cfg().emitLLMCalls) || (i.capture.Spans.Content() && cfg().emitSpans))
}

func (i *Interaction) keepsText() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.keepsTextLocked()
}

// firstTokenAt marks the first streamed token; the earliest mark wins.
func (i *Interaction) firstTokenAt(at time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.firstTokenAtLocked(at)
}

func (i *Interaction) firstTokenAtLocked(at time.Time) {
	if i.ended || i.pausing || !i.pausedAt.IsZero() {
		return
	}
	d := at.Sub(i.started)
	if d < 0 {
		return
	}
	if i.firstToken < 0 || d < i.firstToken {
		i.firstToken = d
	}
}

// providerFailureLocked respects a current hint before falling back to the latest call.
// Explicit hints without a failure classification suppress older call failures.
func (i *Interaction) providerFailureLocked() (ResponseStatus, string) {
	if i.hint != nil && i.hint.calls == i.callCount {
		if i.hint.status != StatusSuccess && i.hint.errorType != "" && i.hint.errorType != "app_error" {
			return i.hint.status, i.hint.errorType
		}
		return "", ""
	}
	if i.lastCall != nil {
		errorType := first(i.lastCall.errorType, i.finishErrorLocked(i.lastCall))
		if errorType != "" && errorType != "app_error" {
			return statusForErrorType(errorType), errorType
		}
	}
	return "", ""
}

// hintOutcome sets the status End reports unless a call is recorded afterwards.
// Generic application errors preserve the current provider or finish-reason classification.
func (i *Interaction) hintOutcome(status ResponseStatus, errorType string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if status == StatusError && errorType == "app_error" {
		if _, providerError := i.providerFailureLocked(); providerError != "" {
			return
		}
	}
	i.hint = &outcomeHint{status: status, errorType: errorType, calls: i.callCount}
}

// onBeforeEnd runs fn just before ai_response_received is built.
func (i *Interaction) onBeforeEnd(fn func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.ended {
		i.beforeEnd = append(i.beforeEnd, fn)
	}
}

// AcceptOutput marks the latest call's output as accepted although it stopped at the output
// token cap, so that cap no longer makes the answer incomplete or turns a later app_error into
// length. The call keeps its finish_reason. A later call that hits the cap counts again.
func (i *Interaction) AcceptOutput() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.acceptedCall = i.lastCall
	// An adapter may have reported the same cap as a hint for this call.
	if i.hint != nil && i.hint.errorType == "length" && i.hint.calls == i.callCount {
		i.hint = nil
	}
}

// finishErrorLocked is the error type c's finish reason gives the answer.
func (i *Interaction) finishErrorLocked(c *recordedCall) string {
	if t := finishErrors[c.finishReason]; t != "length" || c != i.acceptedCall {
		return t
	}
	return ""
}

// SetConfidence sets the app's confidence; invalid levels are ignored with a warning.
func (i *Interaction) SetConfidence(level Confidence) {
	if level != "" && !confidences[level] {
		warnOnce("invalid-confidence", fmt.Sprintf("invalid confidence of type %T", level), 0)
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.confidence = level
}

// RecordCompaction counts context compactions; with no argument it records one.
func (i *Interaction) RecordCompaction(count ...int) {
	n := 1
	if len(count) > 0 {
		n = nonNegative(count[0])
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.ended {
		i.compactions += n
	}
}

func creditedTotal(calls []*recordedCall) (float64, bool) {
	known := false
	total := 0.0
	for _, call := range calls {
		if call.uncredited || (call.errorType == "" && call.credits == nil) {
			return 0, false
		}
		if call.credits != nil {
			known = true
			total += *call.credits
		}
	}
	return round8(total), known
}

// structuredPending is decided only by final End; pause retains these calls.
func (t *recordedTool) structuredPending() bool {
	return t.structuredCandidate && !t.resultSeen && !t.eventEmitted
}

// A tool awaiting approval counts in the segment that runs it, unless its agent made a later call.
func (i *Interaction) awaitedLocked(t *recordedTool) bool {
	key := t.agentKey
	if t.unkeyed {
		key = t.agentName
	}
	return t.id != "" && !t.settled && !t.resultSeen && !t.fired && !t.structuredCandidate && i.agentCalls[key] <= t.order
}

// carriedLocked tools are left out of a paused segment and kept for the next one.
func (i *Interaction) carriedLocked(t *recordedTool) bool {
	return t.structuredPending() || i.awaitedLocked(t)
}

// hasStructuredTools reports whether model spans may complete a pending candidate.
func (i *Interaction) hasStructuredTools() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.ContainsFunc(i.tools, func(t *recordedTool) bool { return t.structuredCandidate })
}
