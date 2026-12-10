package kit

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	rudderstackai "github.com/rudderlabs/ai-sdk-go"
	"github.com/rudderlabs/ai-sdk-go/internal/hook"
)

// maxCapturedRunes is the masking cap on one string (32,000 code points); output_text is cut to it.
const maxCapturedRunes = 32_000

// End is how a provider stream ended.
type End int

// Stream ends.
const (
	Completed End = iota
	Cancelled
	Errored
)

type streamTool struct {
	id, name, mcpServer string
	args                any
	// chunks collects streamed JSON arguments; appending strings would copy them each time.
	chunks strings.Builder
}

// Observer is the common bookkeeping of one streamed call: usage, tools and text seen so far,
// recorded once when the stream ends. Integrations fill its fields as events arrive.
type Observer struct {
	call           *Call
	Details        rudderstackai.CallDetails
	FirstTokenAt   time.Time
	Interaction    *rudderstackai.Interaction
	Ephemeral      bool
	Provider       string
	Integration    string
	Model          string
	RequestedModel string
	StartedAt      time.Time
	// InputMessages is the request as GenAI messages (see Call.InputMessages).
	InputMessages []rudderstackai.GenAIMessage

	ResponseID      string
	InputTokens     *int
	OutputTokens    *int
	ReasoningTokens *int
	// CallCount is the provider requests the stream spans. Zero means 1.
	CallCount int
	// UsageIncomplete: some of those requests reported no usage.
	UsageIncomplete    bool
	CachedInputTokens  int
	CacheWriteTokens   int
	CacheWrite1hTokens int
	FinishReason       string
	CostUSD            *float64
	ServiceTier        string
	ServerToolCalls    map[string]int
	// Incomplete: the stream ended without the provider's terminal event.
	Incomplete bool
	// Done: the provider's terminal event arrived; closing the stream afterwards completes it.
	Done bool
	// Record, when set, records the call in Finish instead (once); false falls back to the default.
	Record func(end End, errorType string) bool

	mu       sync.Mutex
	tools    []*streamTool
	toolKeys map[string]*streamTool
	text     strings.Builder
	// textRunes counts the code points collected, to stop at maxCapturedRunes.
	textRunes int
	keepText  bool
	// capture: the call's output is sent as output_text and output_tool_calls.
	capture  bool
	first    bool
	finished bool
}

// NewObserver starts the bookkeeping of a streamed call. With spans enabled, the
// captured invocation settles with the stream, even if its interaction ends first.
func NewObserver(c *Call) *Observer {
	o := &Observer{
		call:    c,
		Details: c.Details, StartedAt: c.StartedAt,
		Interaction: c.Interaction, Ephemeral: c.Ephemeral, Provider: c.Provider, Integration: c.Integration,
		Model: c.Model, RequestedModel: c.Model, toolKeys: map[string]*streamTool{},
		keepText: KeepsText(c.Interaction), capture: c.CapturesContent(),
		InputMessages: c.InputMessages,
	}
	if c.Span == nil {
		OnBeforeEnd(c.Interaction, func() {
			if o.Done {
				o.Finish(Completed, "")
				return
			}
			o.Finish(Cancelled, "")
		})
	}
	return o
}

// FirstToken marks the interaction's first streamed token, once.
func (o *Observer) FirstToken() {
	if !o.first {
		o.first = true
		o.FirstTokenAt = time.Now()
		FirstToken(o.Interaction, o.FirstTokenAt)
	}
}

// NoteTool records a tool call under a local key; a later sighting fills it in.
func (o *Observer) NoteTool(key, id, name string, args any, mcpServer string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.toolKeys[key]
	if t == nil {
		t = &streamTool{id: id, name: name, mcpServer: mcpServer, args: args}
		o.toolKeys[key] = t
		o.tools = append(o.tools, t)
		return
	}
	if t.id == "" {
		t.id = id
	}
	if t.name == "" {
		t.name = name
	}
	if t.mcpServer == "" {
		t.mcpServer = mcpServer
	}
	if args != nil {
		t.args = args
		t.chunks.Reset()
	}
}

// NoteToolArgs appends a streamed chunk of a tool call's JSON arguments.
func (o *Observer) NoteToolArgs(key, chunk string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	t := o.toolKeys[key]
	if t == nil || chunk == "" {
		return
	}
	if s, ok := t.args.(string); ok && t.chunks.Len() == 0 {
		t.chunks.WriteString(s)
	}
	t.chunks.WriteString(chunk)
	t.args = nil
}

// NoteText appends streamed answer text, kept only for the classifier, the evaluator and
// output_text.
func (o *Observer) NoteText(s string) {
	if (o.keepText || o.capture) && s != "" {
		o.mu.Lock()
		// Content capture alone keeps no more than the masking cap: the rest is cut anyway.
		if o.keepText || o.textRunes < maxCapturedRunes {
			o.text.WriteString(s)
			o.textRunes += utf8.RuneCountInString(s)
		}
		o.mu.Unlock()
	}
}

// HasTools reports whether any tool call was seen.
func (o *Observer) HasTools() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.tools) > 0
}

// toolCalls are the tools seen so far as output_tool_calls, only when the call's content is captured.
func (o *Observer) toolCalls() []rudderstackai.GenAIToolCall {
	if !o.capture {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []rudderstackai.GenAIToolCall
	for _, t := range o.tools {
		if t.name != "" {
			out = append(out, rudderstackai.GenAIToolCall{Name: t.name, ID: t.id, Arguments: ParseToolValue(t.argsValue())})
		}
	}
	return out
}

func (o *Observer) recordTools() {
	o.mu.Lock()
	calls := make([]rudderstackai.ToolCall, 0, len(o.tools))
	for _, t := range o.tools {
		calls = append(calls, rudderstackai.ToolCall{ID: t.id, Name: t.name, MCPServer: t.mcpServer, Args: ParseToolValue(t.argsValue())})
	}
	o.mu.Unlock()
	if len(calls) > 0 {
		if o.call != nil {
			o.call.RecordToolCalls(calls...)
		} else {
			o.Interaction.RecordToolCalls(calls...)
		}
	}
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// Finish records the call once: a completed stream with its usage, a cancelled one unpriced, a
// failed or cut-off one with the tokens seen so far, unpriced.
func (o *Observer) Finish(end End, errorType string) {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.finished = true
	o.mu.Unlock()
	if o.Record != nil && o.Record(end, errorType) {
		return
	}
	if end == Completed && o.Incomplete {
		end, errorType = Errored, "api_error"
	}
	if end == Errored && errorType == "cancelled" {
		end = Cancelled
	}
	if end == Errored {
		call := rudderstackai.LLMCall{
			Provider: o.Provider, Model: o.Model, RequestedModel: o.RequestedModel, ResponseID: o.ResponseID,
			ErrorType: errorType, Integration: o.Integration,
			InputTokens: deref(o.InputTokens), OutputTokens: deref(o.OutputTokens), ReasoningTokens: o.ReasoningTokens,
			CachedInputTokens: o.CachedInputTokens, CacheWriteTokens: o.CacheWriteTokens, CacheWrite1hTokens: o.CacheWrite1hTokens,
			UsageUnknown: true,
		}
		// What arrived before the failure or cut-off.
		o.mu.Lock()
		call.OutputText = o.text.String()
		o.mu.Unlock()
		call.OutputToolCalls = o.toolCalls()
		o.RecordCall(call)
		// Tools the model already invoked still count.
		o.recordTools()
		if o.Ephemeral {
			EndEphemeral(o.Interaction, errorType)
		}
		return
	}
	cancelled := end == Cancelled
	call := rudderstackai.LLMCall{
		Integration: o.Integration, Provider: o.Provider, Model: o.Model, RequestedModel: o.RequestedModel,
		InputTokens: deref(o.InputTokens), OutputTokens: deref(o.OutputTokens), ReasoningTokens: o.ReasoningTokens,
		CallCount: o.CallCount, CachedInputTokens: o.CachedInputTokens, CacheWriteTokens: o.CacheWriteTokens,
		CacheWrite1hTokens: o.CacheWrite1hTokens, ServiceTier: o.ServiceTier, ServerToolCalls: o.ServerToolCalls,
		ResponseID: o.ResponseID, FinishReason: o.FinishReason,
		UsageUnknown: cancelled || o.UsageIncomplete || (o.InputTokens == nil && o.OutputTokens == nil),
	}
	if !cancelled {
		call.CostUSD = o.CostUSD
	} else {
		call.ErrorType = "cancelled"
	}
	o.mu.Lock()
	call.OutputText = o.text.String()
	o.mu.Unlock()
	call.OutputToolCalls = o.toolCalls()
	if o.RecordCall(call) {
		o.recordTools()
	}
	if o.Ephemeral {
		EndEphemeral(o.Interaction, "")
	}
}

// argsValue is the tool call's arguments: the streamed chunks, else what NoteTool gave.
func (t *streamTool) argsValue() any {
	if t.chunks.Len() > 0 {
		return t.chunks.String()
	}
	return t.args
}

// RecordCall preserves this stream's boundaries and metadata.
func (o *Observer) RecordCall(call rudderstackai.LLMCall) bool {
	call.StartedAt, call.FirstTokenAt = o.StartedAt, o.FirstTokenAt
	call.CallPurpose = o.Details.CallPurpose
	call.FallbackUsed, call.BYOK = o.Details.FallbackUsed, o.Details.BYOK
	call.InputMessages = o.InputMessages
	if o.call != nil {
		call.EndedAt = time.Now()
		return hook.Tracing.RecordWrapper(o.Interaction, call, o.call.Span, o.call.HTTPStatus)
	}
	return o.Interaction.RecordCall(call)
}
