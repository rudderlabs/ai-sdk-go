package rudderstackai

// SDK-6951: tool calls past MaxCallsPerInteraction keep their outcome and measured duration.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func sdk6951Setup(t *testing.T) *recorder {
	return setupAI(t, WithLimits(Limits{MaxCallsPerInteraction: 1}), WithToolBreakdown(true), WithOnError(func(error, ErrorInfo) {}))
}

func sdk6951Breakdown(t *testing.T, r *recorder, want ...map[string]any) {
	t.Helper()
	if got := pauseSegmentsJSON(t, lastResponse(t, r)["tool_breakdown"]); !reflect.DeepEqual(got, pauseSegmentsJSON(t, want)) {
		t.Fatalf("tool_breakdown = %v, want %v", got, want)
	}
}

// sdk6951Paused pauses after recording, while the paused response is delivered (so the snapshot
// carries them): "first" stored with its outcome, "second" folded with one, "third" kept past the
// cap and "fourth" folded, both without one.
func sdk6951Paused(t *testing.T, r *recorder) PausedInteraction {
	t.Helper()
	client := &sdk6111ReenterClient{recorder: r, event: "ai_response_received"}
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 10})
	client.reenter = func() {
		i.RecordToolCalls(ToolCall{ID: "first", Name: "lookup", Result: "failed", Error: Ptr(true), Duration: Ptr(100 * time.Millisecond)})
		i.RecordToolCalls(ToolCall{ID: "second", Name: "lookup", Result: "failed", Error: Ptr(true), Duration: Ptr(200 * time.Millisecond)})
		i.RecordToolCalls(ToolCall{ID: "third", Name: "lookup"})
		i.RecordToolCalls(ToolCall{ID: "fourth", Name: "lookup"})
	}
	s, ok := i.Pause(PauseOptions{})
	if !ok {
		t.Fatal("pause")
	}
	return s
}

func TestSDK6951PastCapOutcomesCountInToolBreakdown(t *testing.T) {
	r := sdk6951Setup(t)
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordToolCalls(ToolCall{ID: "t1", Name: "a", Error: Ptr(false)})
	i.RecordToolCalls(ToolCall{ID: "t2", Name: "a", Error: Ptr(true), Duration: Ptr(5 * time.Millisecond)})
	i.RecordToolCalls(ToolCall{ID: "t3", Name: "a", Error: Ptr(true), Duration: Ptr(7 * time.Millisecond)})
	i.End(EndOptions{})
	sdk6951Breakdown(t, r, map[string]any{"tool_name": "a", "call_count": 3, "error_count": 2, "error_types": map[string]any{"api_error": 2},
		"duration_ms": 12, "measured_count": 2, "max_duration_ms": 7})
}

func TestSDK6951SnapshotWritesFoldedGroupTotals(t *testing.T) {
	r := sdk6951Setup(t)
	client := &sdk6111ReenterClient{recorder: r, event: "ai_response_received"}
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 10})
	// Recorded while the paused response is delivered, so the snapshot carries them.
	client.reenter = func() {
		i.RecordToolCalls(ToolCall{ID: "b", Name: "lookup", Error: Ptr(true), Duration: Ptr(100 * time.Millisecond)})
		i.RecordToolCalls(ToolCall{ID: "c", Name: "lookup", Error: Ptr(true), ErrorType: "denied", Duration: Ptr(200 * time.Millisecond)})
		i.RecordToolCalls(ToolCall{ID: "d", Name: "lookup", Error: Ptr(false), Duration: Ptr(300 * time.Millisecond)})
	}
	s, ok := i.Pause(PauseOptions{})
	if !ok {
		t.Fatal("pause")
	}
	var portable struct {
		PendingTools []map[string]any `json:"pending_tools"`
	}
	if err := json.Unmarshal([]byte(mustJSON(s)), &portable); err != nil {
		t.Fatal(err)
	}
	want := []any{
		map[string]any{"tool_name": "lookup", "raw_name": "lookup", "tool_call_id": "b", "call_count": 1.0, "error": true, "error_type": "api_error",
			"duration_ms": 100.0, "settled": true, "fired": false},
		// No error, error_type or duration_ms: the group carries its calls' totals.
		map[string]any{"tool_name": "lookup", "call_count": 2.0, "overflow": true, "settled": false, "fired": false, "error_count": 1.0,
			"error_types": map[string]any{"denied": 1.0}, "measured_count": 2.0, "total_duration_ms": 500.0, "max_duration_ms": 300.0},
	}
	if got := pauseSegmentsJSON(t, portable.PendingTools); !reflect.DeepEqual(got, want) {
		t.Fatalf("pending_tools = %v, want %v", got, want)
	}
}

func TestSDK6951RejectsMalformedGroupTotals(t *testing.T) {
	const snapshot = `{"interaction_id":"old","conversation_id":"c","trigger":"user","pause_count":1,"total_paused_ms":0,"paused_at":1,` +
		`"pending_tools":[{"tool_name":"lookup","call_count":3,"overflow":true,%s}]}`
	restore := func(field string) *Interaction {
		var s PausedInteraction
		if err := json.Unmarshal(fmt.Appendf(nil, snapshot, field), &s); err != nil {
			t.Fatal(err)
		}
		_, i := StartInteraction(context.Background(), InteractionOptions{Resume: &s, UserID: "u"})
		return i
	}
	for _, field := range []string{
		`"error_count":1.5`, `"error_count":null`, `"measured_count":-1`, `"total_duration_ms":"5"`, `"max_duration_ms":-1`,
		`"error_types":[]`, `"error_types":null`, `"error_types":{"api_error":1.5}`, `"error_types":{"api_error":-1}`,
	} {
		sdk6951Setup(t)
		if i := restore(field); i.ID() == "old" {
			t.Errorf("accepted %s", field)
		} else {
			i.End(EndOptions{})
		}
	}
	// Valid totals restore, with unknown categories read as api_error.
	r := sdk6951Setup(t)
	i := restore(`"error_count":3,"error_types":{"denied":2,"bogus":1},"measured_count":1,"total_duration_ms":2.5,"max_duration_ms":2.5`)
	if i.ID() != "old" {
		t.Fatal("rejected valid totals")
	}
	i.End(EndOptions{})
	sdk6951Breakdown(t, r, map[string]any{"tool_name": "lookup", "call_count": 3, "error_count": 3, "error_types": map[string]any{"denied": 2, "api_error": 1},
		"duration_ms": 3, "measured_count": 1, "max_duration_ms": 3})
}

// sdk6951MainSnapshot is sdk6951Paused's snapshot as main wrote it before SDK-6951: its group has
// no outcome, and the outcome folded with "second" was dropped.
const sdk6951MainSnapshot = `{"interaction_id":"31cc7fa5-31fa-4150-9140-ca1cc7b922fc",` +
	`"conversation_id":"22fa1624-8215-486f-8f82-59cdb94c08a4","trigger":"user","pause_count":1,"total_paused_ms":0,"paused_at":1796036262794,` +
	`"user_id":"u","pending_tools":[{"call_count":1,"duration_ms":100,"error":true,"error_type":"api_error","fired":false,"raw_name":"lookup",` +
	`"result_seen":true,"settled":true,"tool_call_id":"first","tool_name":"lookup"},{"call_count":1,"fired":false,"overflow":true,"raw_name":"lookup",` +
	`"settled":false,"tool_call_id":"third","tool_name":"lookup"},{"call_count":2,"fired":false,"overflow":true,"settled":false,"tool_name":"lookup"}],` +
	`"report_count":1,"successful_call_sequence":1}`

func TestSDK6951RestoresASnapshotWrittenBeforeIt(t *testing.T) {
	r := sdk6951Setup(t)
	var s PausedInteraction
	if err := json.Unmarshal([]byte(sdk6951MainSnapshot), &s); err != nil {
		t.Fatal(err)
	}
	_, i := StartInteraction(context.Background(), InteractionOptions{Resume: &s})
	if i.ID() != "31cc7fa5-31fa-4150-9140-ca1cc7b922fc" {
		t.Fatal("not restored")
	}
	// Which IDs route outcomes to a group is not written: a later outcome for a call folded before the snapshot is not counted.
	i.RecordToolResult("fourth", ToolResult{Error: Ptr(true), Duration: Ptr(300 * time.Millisecond)})
	i.End(EndOptions{})
	// The old group adds its calls and no outcome.
	sdk6951Breakdown(t, r, map[string]any{"tool_name": "lookup", "call_count": 4, "error_count": 1, "error_types": map[string]any{"api_error": 1},
		"duration_ms": 100, "measured_count": 1, "max_duration_ms": 100})
}

// main's reader before SDK-6951: pending_tools decode into maps with these kinds checked and other
// keys ignored, and a restored record's outcome is read from error, error_type and duration_ms only.
var sdk6951MainToolKinds = map[string]string{
	"tool_name": "s", "raw_name": "s", "tool_call_id": "s", "agent_name": "s", "agent_key": "s", "mcp_server": "s", "parent_tool": "s",
	"call_count": "i", "error": "b", "error_type": "s", "duration_ms": "f", "settled": "b", "fired": "b",
	"structured_candidate": "b", "result_seen": "b", "tool_event_emitted": "b", "overflow": "b",
}

func TestSDK6951SnapshotStaysReadableByMain(t *testing.T) {
	s := sdk6951Paused(t, sdk6951Setup(t))
	var old struct {
		PendingTools []map[string]any `json:"pending_tools"`
	}
	if err := json.Unmarshal([]byte(mustJSON(s)), &old); err != nil {
		t.Fatalf("main can't decode the snapshot: %v", err)
	}
	if !validPendingRecords(old.PendingTools, sdk6951MainToolKinds, false) {
		t.Fatalf("main rejects pending_tools %v", old.PendingTools)
	}
	var group map[string]any
	for _, p := range old.PendingTools {
		if p["overflow"] == true && p["tool_call_id"] == nil {
			group = p
		}
	}
	if group["error_count"] != 1.0 || group["call_count"] != 2.0 {
		t.Fatalf("group = %v, want its totals", group)
	}
	// So main restores the group without an outcome, as before.
	for _, key := range []string{"error", "error_type", "duration_ms"} {
		if _, has := group[key]; has {
			t.Errorf("group has %s, which main reads as the outcome of all its calls", key)
		}
	}
}

// A settled call kept past the cap restores into its group, so its outcome is written as group
// totals: main ignores them, as it ignored that outcome, instead of multiplying it by later calls.
func TestSDK6951WritesSettledPastCapOutcomeAsGroupTotals(t *testing.T) {
	r := sdk6951Setup(t)
	client := &sdk6111ReenterClient{recorder: r, event: "ai_response_received"}
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputTokens: 10})
	client.reenter = func() {
		i.RecordToolCalls(ToolCall{ID: "x", Name: "lookup"})
		// Kept past the cap, as a pause may wait on it; its failure arrives in the same delivery.
		i.RecordToolCalls(ToolCall{ID: "y", Name: "lookup"})
		i.RecordToolResult("y", ToolResult{Error: Ptr(true), Duration: Ptr(100 * time.Millisecond)})
	}
	paused, ok := i.Pause(PauseOptions{})
	if !ok {
		t.Fatal("pause")
	}
	var s PausedInteraction
	if err := json.Unmarshal([]byte(mustJSON(paused)), &s); err != nil {
		t.Fatal(err)
	}
	var kept map[string]any
	for _, p := range s.PendingTools {
		if p["tool_call_id"] == "y" {
			kept = p
		}
	}
	want := map[string]any{"overflow": true, "settled": true, "error_count": 1.0, "error_types": map[string]any{"api_error": 1.0},
		"measured_count": 1.0, "total_duration_ms": 100.0, "max_duration_ms": 100.0}
	for key, v := range want {
		if !reflect.DeepEqual(kept[key], v) {
			t.Errorf("y[%s] = %v, want %v", key, kept[key], v)
		}
	}
	for _, key := range []string{"error", "error_type", "duration_ms"} {
		if _, has := kept[key]; has {
			t.Errorf("y has %s, which main reads as the outcome of its whole group", key)
		}
	}
	r = sdk6951Setup(t)
	_, restored := StartInteraction(context.Background(), InteractionOptions{Resume: &s})
	restored.RecordToolCalls(ToolCall{ID: "z", Name: "lookup", Error: Ptr(false)})
	restored.RecordToolCalls(ToolCall{ID: "w", Name: "lookup", Error: Ptr(false)})
	restored.End(EndOptions{})
	sdk6951Breakdown(t, r, map[string]any{"tool_name": "lookup", "call_count": 4, "error_count": 1, "error_types": map[string]any{"api_error": 1},
		"duration_ms": 100, "measured_count": 1, "max_duration_ms": 100})
}

// Released readers ignore an error_types key on a pending call record; so does this one.
func TestSDK6951IgnoresErrorTypesOnPendingCalls(t *testing.T) {
	r := sdk6951Setup(t)
	var s PausedInteraction
	if err := json.Unmarshal([]byte(`{"interaction_id":"old","conversation_id":"c","trigger":"user","pause_count":1,"total_paused_ms":0,"paused_at":1,`+
		`"pending_calls":[{"provider":"openai","model":"gpt-4o","call_count":1,"input_tokens":10,"error_types":null}]}`), &s); err != nil {
		t.Fatal(err)
	}
	_, i := StartInteraction(context.Background(), InteractionOptions{Resume: &s, UserID: "u"})
	if i.ID() != "old" {
		t.Fatal("rejected the snapshot")
	}
	i.End(EndOptions{})
	if got := lastResponse(t, r)["llm_call_count"]; got != 1 {
		t.Fatalf("llm_call_count = %v, want 1", got)
	}
}
