package rudderstackai

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"time"
)

func validSnapshotInteger(v any) bool {
	n, ok := pendingSnapshotNumber(v)
	return ok && n >= 0 && n <= 9007199254740991 && math.Trunc(n) == n
}

// The field lists and kinds match Node's validPending; unknown extensions are ignored.
var pendingCallKinds = map[string]string{
	"call_event_pending": "b", "call_event_emitted": "b",
	"provider": "s", "model": "s", "raw_model": "s", "requested_model": "s", "agent_name": "s", "span_id": "s",
	"call_count": "i", "call_index": "i", "report_sequence": "i", "error_count": "i", "input_tokens": "i", "output_tokens": "i",
	"reasoning_tokens": "i", "cached_input_tokens": "i", "cache_write_tokens": "i", "cache_write_1h_tokens": "i",
	"cost_usd": "f", "cost_source": "s", "credits": "f", "credits_explicit": "b", "cost_explicit": "b", "call_purpose": "s", "fallback_used": "b", "byok": "b",
	"latency_ms": "f", "time_to_first_token_ms": "f", "finish_reason": "s", "error_type": "s", "response_id": "s", "service_tier": "s",
	"server_tool_call_count": "i", "server_tool_cost_usd": "f", "usage_known": "b", "from_span": "b", "matched": "b",
	"started_at": "f", "ended_at": "f", "last": "b", "last_ok": "b", "history_only": "b", "unpriced": "b", "fees_unknown": "b",
	"input_truncated": "b", "output_text": "s",
}
var pendingToolKinds = map[string]string{
	"tool_name": "s", "raw_name": "s", "tool_call_id": "s", "agent_name": "s", "agent_key": "s", "mcp_server": "s", "parent_tool": "s",
	"call_count": "i", "error": "b", "error_type": "s", "duration_ms": "f", "settled": "b", "fired": "b",
	"structured_candidate": "b", "result_seen": "b", "tool_event_emitted": "b", "overflow": "b",
	"error_count": "i", "measured_count": "i", "total_duration_ms": "f", "max_duration_ms": "f",
}

func pendingSnapshotNumber(v any) (float64, bool) {
	switch v := v.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	default:
		return 0, false
	}
}

func validPendingRecords(records []map[string]any, kinds map[string]string, calls bool) bool {
	for _, record := range records {
		if record == nil {
			return false
		}
		p := record
		if calls {
			p = maps.Clone(record)
			if _, ok := p["matched"]; !ok {
				if v, exists := p["twin_matched"]; exists {
					p["matched"] = v
				}
			}
			if _, ok := p["usage_known"]; !ok {
				if v, ok := p["usage_unknown"].(bool); ok {
					p["usage_known"] = !v
				}
			}
			for _, edge := range []string{"started", "ended"} {
				key := edge + "_at"
				if v, exists := p[key]; exists {
					if s, ok := v.(string); ok {
						t, err := time.Parse(time.RFC3339Nano, s)
						if err != nil {
							return false
						}
						p[key] = float64(t.Unix())*1000 + float64(t.Nanosecond())/1e6
					}
				} else if n, ok := pendingSnapshotNumber(p[edge+"_ns"]); ok {
					p[key] = n / 1e6
				}
			}
		}
		for key, kind := range kinds {
			v, exists := p[key]
			if !exists {
				continue
			}
			switch kind {
			case "s":
				if _, ok := v.(string); !ok {
					return false
				}
			case "b":
				if _, ok := v.(bool); !ok {
					return false
				}
			case "i":
				if !validSnapshotInteger(v) {
					return false
				}
			case "f":
				n, ok := pendingSnapshotNumber(v)
				if !ok || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
					return false
				}
			}
		}
		if v, exists := p["span_source"]; exists && restoredSpanSource(v) == nil {
			return false
		}
		if v, exists := p["error_types"]; exists && !calls && !validCounts(v) {
			return false
		}
		if calls {
			if v, exists := p["input_messages"]; exists && !validInputMessages(v) {
				return false
			}
			if v, exists := p["output_tool_calls"]; exists && !validToolCalls(v) {
				return false
			}
		}
		if v, exists := p["rule_outcome"]; exists {
			outcome, ok := v.(map[string]any)
			if !ok {
				return false
			}
			if _, ok := outcome["suppressed"].(bool); !ok {
				return false
			}
			if properties, ok := outcome["properties"].(map[string]any); !ok || properties == nil {
				return false
			}
			if v, exists := outcome["omitted_properties"]; exists {
				omitted, ok := v.(map[string]any)
				if !ok || omitted == nil {
					return false
				}
				for _, marked := range omitted {
					if marked != true {
						return false
					}
				}
			}
			if v, exists := outcome["error_type"]; exists && v != "api_error" {
				return false
			}
			if v, exists := outcome["result_size_bytes"]; exists && !validSnapshotInteger(v) {
				return false
			}
		}
	}
	return true
}

// validCounts: an object of nonnegative integer counts, as error_types is written.
func validCounts(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return false
	}
	for _, n := range m {
		if !validSnapshotInteger(n) {
			return false
		}
	}
	return true
}

// restoreErrorTypes reads valid error_types with keys normalized to the known categories; nil
// when none counts.
func restoreErrorTypes(v any) map[string]int {
	m, _ := v.(map[string]any)
	var types map[string]int
	for errorType := range m {
		if n := int(pendingNumber(m, errorType)); n > 0 {
			if types == nil {
				types = map[string]int{}
			}
			types[normalizeToolErrorType(errorType)] += n
		}
	}
	return types
}

// objectList: a JSON array whose elements are all objects, each passing check.
func objectList(v any, check func(map[string]any) bool) bool {
	list, ok := v.([]any)
	if !ok {
		return false
	}
	for _, e := range list {
		if m, ok := e.(map[string]any); !ok || m == nil || !check(m) {
			return false
		}
	}
	return true
}

func hasString(m map[string]any, key string) bool {
	_, ok := m[key].(string)
	return ok
}

// validInputMessages: stored input messages as the event schema has them, each an object with a
// string role and an array of parts, each an object with a string type.
func validInputMessages(v any) bool {
	return objectList(v, func(m map[string]any) bool {
		parts, ok := m["parts"]
		return hasString(m, "role") && ok && objectList(parts, func(part map[string]any) bool { return hasString(part, "type") })
	})
}

// validToolCalls: stored output tool calls, each an object with a string name.
func validToolCalls(v any) bool {
	return objectList(v, func(m map[string]any) bool { return hasString(m, "name") })
}

func validPendingSnapshot(s *PausedInteraction) bool {
	if s.invalidSnapshot || s.SessionID < 0 || s.SessionID > 9007199254740991 {
		return false
	}
	for _, v := range []*int{s.ReportCount, s.SuccessfulCallSequence, s.PendingCompactions, s.CallSequence} {
		if v != nil && !validSnapshotInteger(*v) {
			return false
		}
	}
	for _, id := range s.CountedToolIDs {
		if id == "" {
			return false
		}
	}
	return validPendingRecords(s.PendingCalls, pendingCallKinds, true) && validPendingRecords(s.PendingTools, pendingToolKinds, false)
}

// jsonNumbers decodes raw keeping numbers as json.Number, so none loses precision; nil when invalid.
func jsonNumbers(raw []byte) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	return v
}

// UnmarshalJSON distinguishes an omitted optional counter from an explicit null.
func (s *PausedInteraction) UnmarshalJSON(data []byte) error {
	type snapshot PausedInteraction
	var decoded struct {
		snapshot
		// Read below, so a malformed value makes the snapshot unusable instead of failing to decode.
		Context   json.RawMessage `json:"context"`
		SessionID json.RawMessage `json:"session_id"`
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		*s = PausedInteraction{invalidSnapshot: true}
		return err
	}
	// Stored call content is read losslessly below, so a number float64 can't hold doesn't fail the rest.
	var records []map[string]json.RawMessage
	first := data
	recordsOK := json.Unmarshal(fields["pending_calls"], &records) == nil
	if recordsOK && hasPendingContent(records) {
		stripped := make([]map[string]json.RawMessage, len(records))
		for n, record := range records {
			if record != nil {
				stripped[n] = maps.Clone(record)
				delete(stripped[n], "input_messages")
				delete(stripped[n], "output_tool_calls")
			}
		}
		rest := maps.Clone(fields)
		rest["pending_calls"], _ = json.Marshal(stripped)
		first, _ = json.Marshal(rest)
	}
	if err := json.Unmarshal(first, &decoded); err != nil {
		*s = PausedInteraction{invalidSnapshot: true}
		return err
	}
	*s = PausedInteraction(decoded.snapshot)
	if decoded.Context != nil {
		if m, ok := jsonNumbers(decoded.Context).(map[string]any); ok {
			s.Context = m
		} else {
			s.invalidSnapshot = true
		}
	}
	if decoded.SessionID != nil {
		n, _ := jsonNumbers(decoded.SessionID).(json.Number)
		if f, err := n.Float64(); err == nil && f > 0 && validSnapshotInteger(n) {
			s.SessionID = int64(f)
		} else {
			s.invalidSnapshot = true
		}
	}
	// Stored call content keeps its numbers exact; the other pending fields decode as before.
	if recordsOK && len(records) == len(s.PendingCalls) {
		for n, record := range records {
			for _, key := range []string{"input_messages", "output_tool_calls"} {
				if raw, ok := record[key]; ok && s.PendingCalls[n] != nil {
					s.PendingCalls[n][key] = jsonNumbers(raw)
				}
			}
		}
	}
	// A missing or null timing field would decode as zero and count the wait from the Unix epoch.
	for _, key := range []string{"paused_at", "total_paused_ms"} {
		if raw := bytes.TrimSpace(fields[key]); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			s.invalidSnapshot = true
		}
	}
	for _, key := range []string{"report_count", "successful_call_sequence", "pending_compactions", "call_sequence", "pending_calls", "pending_tools", "counted_tool_ids"} {
		if bytes.Equal(bytes.TrimSpace(fields[key]), []byte("null")) {
			s.invalidSnapshot = true
		}
	}
	return nil
}

func hasPendingContent(records []map[string]json.RawMessage) bool {
	for _, record := range records {
		if record["input_messages"] != nil || record["output_tool_calls"] != nil {
			return true
		}
	}
	return false
}
