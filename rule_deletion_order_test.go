package rudderstackai

import (
	"runtime"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rudderlabs/ai-sdk-go/internal/mcpbridge"
)

func TestRuleDeletionStripsBudgetedBufferBeforeRemovingMarker(t *testing.T) {
	smallBudget(t)
	setupAI(t, WithEmitSpans(true))
	data := make([]any, 2*maxWalkNodes)
	for index := range data {
		data[index] = 1
	}
	data[len(data)-1] = "outside the budget"
	buffer := map[string]any{"a": "kept", "data": data, "type": "Buffer"}
	report := captureValue(buffer)
	seed := captureSeed{memo: report.memo, layouts: report.layouts}
	props := map[string]any{"buffer": buffer}
	before, _ := captureRuleProperties(props, nil, seed)
	delete(buffer, "type")
	after, omitted := captureRuleProperties(props, nil, seed)
	for _, output := range []map[string]any{before, after} {
		if buffer, _ := output["buffer"].(map[string]any); buffer["data"] != nil {
			t.Errorf("buffer data was sent: %.80s", mustJSON(buffer))
		}
	}
	if omitted["buffer"] {
		t.Errorf("unexpected mispaired seed: %v", omitted)
	}
}

func runRejectingPairingRule(t *testing.T, handler, delivered any) {
	t.Helper()
	rule := ToolEventRule{Event: "looked_up",
		When: func(map[string]any, any) bool { return false },
		Properties: func(map[string]any, any) map[string]any {
			t.Fatal("Properties ran after a rejecting When")
			return nil
		},
	}
	rc := &reqCtx{opts: &options{rules: map[string]ToolEventRule{"lookup": rule}},
		toolName: "lookup", rawToolName: "lookup", tool: &toolState{registered: true}, held: &heldEvents{}}
	rc.toolDoneSeed(mcpbridge.Outcome{Result: map[string]any{"structuredContent": delivered}},
		&mcp.CallToolResult{StructuredContent: handler}, false)
}

type aliasZeroProbe struct{ calls *int }

func (probe aliasZeroProbe) IsZero() bool {
	*probe.calls++
	return false
}

func TestRejectingRuleDoesNotRevisitMismatchedAlias(t *testing.T) {
	setupAI(t)
	calls := 0
	shared := map[string]any{"probe": struct {
		Zero aliasZeroProbe `json:"zero,omitzero"`
	}{aliasZeroProbe{&calls}}}
	runRejectingPairingRule(t, []any{shared, shared}, []any{"redacted", map[string]any{"probe": map[string]any{}}})
	if calls != 0 {
		t.Errorf("IsZero ran %d times after the first alias mismatched; want none", calls)
	}
}

func TestRejectingRuleDoesNotReadRemovedMapValue(t *testing.T) {
	setupAI(t)
	type trackedValue struct {
		private map[string]any
		_       [64 << 10]byte
	}
	delivered := map[string]any{"public": 1}
	handler := map[string]trackedValue{"public": {}}
	measure := func() uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 16 {
			runRejectingPairingRule(t, handler, delivered)
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / 16
	}
	_ = measure()
	baseline := measure()
	// MapIter.Value and MapIndex box a copy of this wide value. Reading just its key does not.
	handler["removed"] = trackedValue{private: map[string]any{"secret": true}}
	if got := measure(); got > baseline+(32<<10) {
		t.Errorf("removed key added %d bytes per call; its value must not be read before When", got-baseline)
	}
}
