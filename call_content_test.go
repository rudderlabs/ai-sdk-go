package rudderstackai

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func textMessage(role, text string) GenAIMessage {
	return GenAIMessage{Role: role, Parts: []GenAIPart{{"type": "text", "content": text}}}
}

func callEvents(t *testing.T, r *recorder) []map[string]any {
	t.Helper()
	Flush(context.Background())
	var out []map[string]any
	for _, m := range r.named("ai_llm_response_received") {
		out = append(out, m.Properties)
	}
	return out
}

func TestCallContentMaskedAndGated(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{
		Provider: "openai", Model: "gpt-4.1-mini", InputTokens: 1, ResponseID: "a",
		InputMessages:   []GenAIMessage{textMessage("user", "mail ann@example.com")},
		OutputText:      "to bob@example.com",
		OutputToolCalls: []GenAIToolCall{{Name: "look", ID: "call_1", Arguments: `{"e":"cy@example.com"}`}, {Name: "noop", ID: "dan@example.com"}, {ID: "unnamed"}},
	})
	i.End(EndOptions{})
	got := callEvents(t, r)
	if len(got) != 1 {
		t.Fatalf("events %v", got)
	}
	p := got[0]
	if p["call_index"] != 1 || p["output_text"] != "to [email]" {
		t.Fatalf("%v", p)
	}
	msgs := p["input_messages"].([]any)
	if msgs[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["content"] != "mail [email]" {
		t.Fatalf("%v", msgs)
	}
	calls := p["output_tool_calls"].([]any)
	if len(calls) != 2 || calls[0].(map[string]any)["arguments"].(map[string]any)["e"] != "[email]" || calls[1].(map[string]any)["arguments"] != nil {
		t.Fatalf("%v", calls)
	}
	if calls[0].(map[string]any)["id"] != "call_1" || calls[1].(map[string]any)["id"] != "[email]" {
		t.Fatalf("tool-call ids not kept and masked: %v", calls)
	}
}

func TestCallContentOffWithoutCapture(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputText: "secret", InputMessages: []GenAIMessage{textMessage("user", "secret")}})
	i.End(EndOptions{})
	p := callEvents(t, r)[0]
	for _, k := range []string{"input_messages", "output_text", "output_tool_calls", "input_truncated"} {
		if _, ok := p[k]; ok {
			t.Fatalf("%s sent: %v", k, p)
		}
	}
	if p["call_index"] != 1 {
		t.Fatal(p)
	}
}

func TestCallIndexSurvivesPauseAndTwin(t *testing.T) {
	for _, restore := range []bool{false, true} {
		r := setupAI(t, WithLLMCallEvents(true))
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "1"})
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "2", CallCount: 3})
		s, ok := i.Pause(PauseOptions{})
		if !ok || s.CallSequence == nil || *s.CallSequence != 4 {
			t.Fatalf("snapshot %+v", s)
		}
		i = round3Resume(t, i, s, restore)
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "3"})
		i.End(EndOptions{})
		var got []any
		for _, p := range callEvents(t, r) {
			got = append(got, p["call_index"])
		}
		if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 5 {
			t.Fatalf("restore=%v call_index %v", restore, got)
		}
	}
}

func TestCallSequenceOnlyWithCallEvents(t *testing.T) {
	setupAI(t)
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m"})
	if s, _ := i.Pause(PauseOptions{}); s.CallSequence != nil {
		t.Fatal("call_sequence written without call events")
	}
}

func TestFoldedCallsHaveNoContent(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithLimits(Limits{MaxCallsPerInteraction: 1}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	for n := 0; n < 3; n++ {
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputText: "hi"})
	}
	i.End(EndOptions{})
	got := callEvents(t, r)
	if len(got) != 3 || got[0]["output_text"] != "hi" || got[1]["call_index"] != 2 || got[2]["call_index"] != 3 {
		t.Fatalf("%v", got)
	}
	for _, p := range got[1:] {
		if _, ok := p["output_text"]; ok {
			t.Fatal("folded event carries content")
		}
	}
}

func TestCallContentHookFailureDropsField(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(func(s string) (string, error) {
		if strings.Contains(s, "boom") {
			return "", context.Canceled
		}
		return s, nil
	}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputText: "boom", InputMessages: []GenAIMessage{textMessage("user", "ok")}})
	i.End(EndOptions{})
	p := callEvents(t, r)[0]
	if _, ok := p["output_text"]; ok {
		t.Fatal("withheld output_text sent")
	}
	if p["input_messages"] == nil {
		t.Fatal("input_messages lost")
	}
}

func TestCallContentLongStringShortened(t *testing.T) {
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputMessages: []GenAIMessage{textMessage("user", strings.Repeat("é", 40000))}})
	i.End(EndOptions{})
	p := callEvents(t, r)[0]
	if p["input_truncated"] != true {
		t.Fatal(p["input_truncated"])
	}
	if byteSize(p) > maxPropertiesBytes {
		t.Fatalf("event %d bytes", byteSize(p))
	}
}

func TestTrimInputMessagesDropsOldestAfterSystem(t *testing.T) {
	msg := func(role, text string) any {
		return map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": text}}}
	}
	in := []any{msg("system", "S"), msg("user", strings.Repeat("a", 100)), msg("assistant", strings.Repeat("b", 100)), msg("user", "last")}
	out, ok := trimInputMessages(in, 150)
	if !ok || len(out) != 3 || out[0].(map[string]any)["role"] != "system" || out[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["content"] != "last" {
		t.Fatalf("%v", out)
	}
}

func TestTrimInputMessagesKeepsNoDroppedMessageAlive(t *testing.T) {
	msg := func(role string) any { return map[string]any{"role": role, "content": strings.Repeat("x", 100)} }
	in := []any{msg("system"), msg("user"), msg("assistant"), msg("user"), msg("assistant"), msg("user")}
	out, ok := trimInputMessages(in, 4*byteSize(in[1]))
	if !ok || len(out) != 2 {
		t.Fatalf("ok=%v len=%d", ok, len(out))
	}
	// The fitted properties hold out for the event's life: past its length, nothing may stay.
	for n, m := range out[len(out):cap(out)] {
		if m != nil {
			t.Fatalf("backing array keeps a dropped message at %d", len(out)+n)
		}
	}
}

func TestTrimInputMessagesShortensSystemLast(t *testing.T) {
	msg := func(role, text string) any {
		return map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": text}}}
	}
	text := func(m any) string { return m.(map[string]any)["parts"].([]any)[0].(map[string]any)["content"].(string) }
	out, ok := trimInputMessages([]any{msg("system", strings.Repeat("s", 50)), msg("user", strings.Repeat("u", 50))}, 10)
	if !ok || text(out[1]) != strings.Repeat("u", 40) || text(out[0]) != strings.Repeat("s", 50) {
		t.Fatalf("%v", out)
	}
	out, ok = trimInputMessages([]any{msg("system", strings.Repeat("s", 50)), msg("user", "u")}, 10)
	if !ok || text(out[1]) != "" || text(out[0]) != strings.Repeat("s", 41) {
		t.Fatalf("%v", out)
	}
}

func TestTrimInputMessagesManyStringsFast(t *testing.T) {
	// Mixed lengths make the sort reorder; equal ones would need no swaps.
	values := make([]any, 20_000)
	for n := range values {
		values[n] = strings.Repeat("v", 1+n%3)
	}
	user := map[string]any{"role": "user", "parts": []any{map[string]any{"type": "text", "content": "hi"}}}
	tool := map[string]any{"role": "tool", "parts": []any{map[string]any{"type": "tool_call_response", "id": "c1", "response": values}}}
	started := time.Now()
	out, ok := trimInputMessages([]any{user, tool}, byteSize(user)+1+15_000)
	if d := time.Since(started); d > 2*time.Second*raceSlowdown {
		t.Fatalf("took %v", d)
	}
	if !ok || len(out) != 1 {
		t.Fatalf("ok=%v len=%d", ok, len(out))
	}
	got := out[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["response"].([]any)
	// 15,000 code points over: the first 5,000 three-character strings, in message order, go empty.
	for n, v := range got {
		want := values[n]
		if n%3 == 2 && n/3 < 5_000 {
			want = ""
		}
		if v != want {
			t.Fatalf("response[%d] = %q, want %q", n, v, want)
		}
	}
}

// trimInputMessagesQuadratic is the trim before SDK-7300: it re-collects every string per cut.
func trimInputMessagesQuadratic(messages []any, over int) ([]any, bool) {
	kept := append([]any(nil), messages...)
	first := len(kept)
	for n, m := range kept {
		if role, _ := m.(map[string]any)["role"].(string); role != "system" {
			first = n
			break
		}
	}
	for over > 0 && len(kept) > first+1 {
		dropped := kept[first]
		kept = append(kept[:first], kept[first+1:]...)
		over -= byteSize(dropped) + 1
	}
	if over <= 0 {
		return kept, true
	}
	copied := deepCopyJSON(kept).([]any)
	for over > 0 {
		var all []leaf
		for _, m := range copied {
			role, _ := m.(map[string]any)["role"].(string)
			collectLeaves(m, &all, role == "system", false)
		}
		longest := func(system bool) *leaf {
			var best *leaf
			for n := range all {
				if all[n].system == system && all[n].length > 0 && (best == nil || all[n].length > best.length) {
					best = &all[n]
				}
			}
			return best
		}
		target := longest(false)
		if target == nil {
			target = longest(true)
		}
		if target == nil {
			return nil, false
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

func TestTrimInputMessagesMatchesQuadratic(t *testing.T) {
	text := func(s string) any { return map[string]any{"type": "text", "content": s} }
	msg := func(role string, parts ...any) any { return map[string]any{"role": role, "parts": parts} }
	inputs := map[string]func() []any{
		"ties and system": func() []any {
			return []any{
				msg("system", text("ssss"), text("tttt")),
				msg("user", text("aaaa"), text("bbbb"), text("cc"), text("dddd")),
			}
		},
		"multibyte and escaped": func() []any {
			return []any{
				msg("system", text("é😀\"\n<")),
				msg("user", text("é😀é😀"), text("\"\"\"\n\n<<"), text("plain"), text(" \x01x")),
			}
		},
		"nested content keys": func() []any {
			return []any{
				msg("user", text("dropped first")),
				msg("tool",
					map[string]any{"type": "tool_call", "id": "c1", "name": "lookup", "arguments": map[string]any{
						"q": "query text", "n": 3.0, "opts": map[string]any{"deep": []any{"x1", "x22", "x333"}},
					}},
					map[string]any{"type": "tool_call", "id": "c2", "name": "raw", "arguments": `{"a":"é"}`},
					map[string]any{"type": "tool_call_response", "id": "c1", "response": []any{
						"r1", map[string]any{"k": "vvvv"}, []any{"nested", "deeper"},
					}},
					text("final"),
				),
			}
		},
		"all system": func() []any { return []any{msg("system", text("abc")), msg("system", text("defgh"))} },
		"system after first and last": func() []any {
			return []any{msg("system", text("s1")), msg("user", text("u1")), msg("system", text("s2")), msg("assistant", text("a1")), msg("system", text("last"))}
		},
	}
	for name, build := range inputs {
		// Every over from below zero to past emptying everything lands mid-string and exactly on
		// each boundary, in both the drop and the shorten phase.
		for over := -1; over <= byteSize(build())+5; over++ {
			want, wantOK := trimInputMessagesQuadratic(build(), over)
			got, gotOK := trimInputMessages(build(), over)
			if gotOK != wantOK || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s over=%d: got %v %v, want %v %v", name, over, got, gotOK, want, wantOK)
			}
		}
	}
}

func TestDataURIPartBecomesBlob(t *testing.T) {
	c := captureCallContent([]GenAIMessage{{Role: "user", Parts: []GenAIPart{
		{"type": "uri", "modality": "image", "uri": "DATA:image/png;base64,AAAA"},
		{"type": "blob", "modality": "audio", "mime_type": "audio/wav", "content": "AAAA"},
	}}}, "", nil)
	parts := c.inputMessages[0].(map[string]any)["parts"].([]any)
	if p := parts[0].(map[string]any); p["type"] != "blob" || p["mime_type"] != "image/png" || p["uri"] != nil {
		t.Fatalf("%v", p)
	}
	if p := parts[1].(map[string]any); p["content"] != nil {
		t.Fatalf("%v", p)
	}
}

type uriText string

// Presigned media URLs carry credentials in the query string: uri parts are sent without it and the
// fragment, with spans on or off. The cut follows masking: where a masked value runs past the ?,
// the URI is masked whole. Typed strings are cut like plain ones.
func TestURIPartsLoseQueryStringAndFragment(t *testing.T) {
	const s3 = "https://bucket.s3.amazonaws.com/a.png?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=SECRETCRED&X-Amz-Signature=SECRETSIG"
	const sas = "https://acct.blob.core.windows.net/c/doc.pdf?sv=2025-01-05&sp=r&sig=SECRETSIG#page=2"
	for _, spans := range []bool{false, true} {
		r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithEmitSpans(spans))
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
		i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputMessages: []GenAIMessage{{Role: "user", Parts: []GenAIPart{
			{"type": "uri", "modality": "image", "uri": s3},
			{"type": "uri", "modality": "document", "uri": sas, "mime_type": "application/pdf"},
			{"type": "uri", "modality": "video", "uri": "gs://b/v.mp4#t=10"},
			{"type": "uri", "modality": "image", "uri": "DATA:image/png;base64,SECRETSIG"},
			{"type": "uri", "modality": "image", "uri": "https://u:pa?ss@h/a.png"},
			{"type": "uri", "modality": "image", "uri": "https://example.com/password=abc?x"},
			{"type": "uri", "modality": "image", "uri": "https://example.com/password=abc?x=1&sig=SECRETSIG"},
			{"type": "uri", "modality": "image", "uri": "https://example.com/password=abcd?x&sig=SECRETSIG"},
			{"type": uriText("uri"), "modality": "image", "uri": uriText(s3)},
			{"type": "uri", "modality": "image", "uri": json.RawMessage(`"` + s3 + `"`)},
		}}}})
		i.End(EndOptions{})
		out, _ := json.Marshal(r.all())
		for _, leaked := range []string{"SECRET", "X-Amz", "sig="} {
			if strings.Contains(string(out), leaked) {
				t.Fatalf("spans=%v: %s sent: %s", spans, leaked, out)
			}
		}
		got := callEvents(t, r)[0]["input_messages"]
		want := []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"type": "uri", "modality": "image", "uri": "https://bucket.s3.amazonaws.com/a.png"},
			map[string]any{"type": "uri", "modality": "document", "uri": "https://acct.blob.core.windows.net/c/doc.pdf", "mime_type": "application/pdf"},
			map[string]any{"type": "uri", "modality": "video", "uri": "gs://b/v.mp4"},
			map[string]any{"type": "blob", "modality": "image", "mime_type": "image/png"},
			map[string]any{"type": "uri", "modality": "image", "uri": "[secret]"},
			map[string]any{"type": "uri", "modality": "image", "uri": "[secret]"},
			map[string]any{"type": "uri", "modality": "image", "uri": "[secret]"},
			map[string]any{"type": "uri", "modality": "image", "uri": "[secret]"},
			map[string]any{"type": "uri", "modality": "image", "uri": "https://bucket.s3.amazonaws.com/a.png"},
			map[string]any{"type": "uri", "modality": "image", "uri": "https://bucket.s3.amazonaws.com/a.png"},
		}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("spans=%v: input_messages %#v", spans, got)
		}
	}
}

func TestURIPartCutWhenRedactHookChangesType(t *testing.T) {
	const s3 = "https://bucket.s3.amazonaws.com/a.png?X-Amz-Signature=SECRETSIG"
	hook := func(text string) (string, error) {
		if text == "uri" {
			return "link", nil
		}
		return text, nil
	}
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(hook))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputMessages: []GenAIMessage{{Role: "user", Parts: []GenAIPart{
		{"type": "uri", "modality": "image", "uri": s3},
	}}}})
	i.End(EndOptions{})
	got := callEvents(t, r)[0]["input_messages"]
	want := []any{map[string]any{"role": "user", "parts": []any{
		map[string]any{"type": "link", "modality": "image", "uri": "https://bucket.s3.amazonaws.com/a.png"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("input_messages %#v", got)
	}
}

func TestURIPartMaskedWholeWhenHookTokenMatchesRawText(t *testing.T) {
	hook := func(text string) (string, error) { return strings.ReplaceAll(text, "[secret]", "abc?MASKED"), nil }
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(hook))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputMessages: []GenAIMessage{{Role: "user", Parts: []GenAIPart{
		{"type": "uri", "modality": "image", "uri": "https://u:abc?tail@h/a.png"},
	}}}})
	i.End(EndOptions{})
	got := callEvents(t, r)[0]["input_messages"]
	want := []any{map[string]any{"role": "user", "parts": []any{
		map[string]any{"type": "uri", "modality": "image", "uri": "[secret]"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("input_messages %#v", got)
	}
}

func TestRedactHookSeesNoPieceOfAValueTheBuiltInPatternsHide(t *testing.T) {
	var seen []string
	hook := func(text string) (string, error) {
		if strings.HasPrefix(text, "https:") || strings.HasPrefix(text, "?") {
			seen = append(seen, text)
		}
		return text, nil
	}
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(hook))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	var parts []GenAIPart
	for _, u := range []string{
		"https://u:pa?ss@h/a.png",
		"https://example.com/password=abc?x",
		"https://example.com/password=abc?x=1&sig=SECRETSIG",
		"https://example.com/password=abcd?x&sig=SECRETSIG",
	} {
		parts = append(parts, GenAIPart{"type": "uri", "modality": "image", "uri": u})
	}
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", InputMessages: []GenAIMessage{{Role: "user", Parts: parts}}})
	i.End(EndOptions{})
	callEvents(t, r)
	want := []string{
		"https://u:[secret]@h/a.png",
		"https://example.com/password=[secret]",
		"https://example.com/password=[secret]&sig=SECRETSIG",
		"https://example.com/password=[secret]&sig=SECRETSIG",
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("redact hook saw %q", seen)
	}
}

func TestInputMessagesLeftOutWhenHookWithholdsURIBeforeQuery(t *testing.T) {
	hook := func(text string) (string, error) {
		if text == "https://example.com/a.png" {
			return "", errors.New("withheld")
		}
		return text, nil
	}
	r := setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(hook), WithOnError(func(error, ErrorInfo) {}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputText: "kept", InputMessages: []GenAIMessage{{Role: "user", Parts: []GenAIPart{
		{"type": "uri", "modality": "image", "uri": "https://example.com/a.png?sig=SECRETSIG"},
	}}}})
	i.End(EndOptions{})
	call := callEvents(t, r)[0]
	if _, ok := call["input_messages"]; ok {
		t.Fatalf("input_messages sent: %#v", call["input_messages"])
	}
	if call["output_text"] != "kept" {
		t.Fatalf("output_text %#v", call["output_text"])
	}
}

func TestCallIndexPersistsInPendingCall(t *testing.T) {
	for _, restore := range []bool{false, true} {
		r := setupAI(t, WithLLMCallEvents(true))
		client := &pauseReentrantClient{recorder: r}
		_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u", Analytics: client})
		i.RecordCall(LLMCall{Provider: "openai", Model: "closing", ResponseID: "0"})
		// Accepted while the pause finishes: carried in the snapshot, not emitted yet.
		client.reenter = func() {
			i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "1", CallCount: 2})
			i.RecordCall(LLMCall{Provider: "openai", Model: "m", ResponseID: "2"})
		}
		s, ok := i.Pause(PauseOptions{})
		if !ok {
			t.Fatal("pause")
		}
		var indexes []int
		for _, p := range s.PendingCalls {
			indexes = append(indexes, int(pendingNumber(p, "call_index")))
		}
		if len(indexes) != 2 || indexes[0] != 2 || indexes[1] != 4 {
			t.Fatalf("snapshot call_index %v", indexes)
		}
		i = round3Resume(t, i, s, restore)
		if len(i.calls) != 2 || i.calls[0].callIndex != 2 || i.calls[1].callIndex != 4 {
			t.Fatalf("restore=%v: %+v", restore, i.calls)
		}
	}
}

func TestCallContentNotMaskedForEndedInteraction(t *testing.T) {
	calls := 0
	setupAI(t, WithLLMCallEvents(true), WithCaptureContent(true), WithRedactHook(func(s string) (string, error) {
		calls++
		return s, nil
	}))
	_, i := StartInteraction(context.Background(), InteractionOptions{UserID: "u"})
	i.End(EndOptions{})
	i.RecordCall(LLMCall{Provider: "openai", Model: "m", OutputText: "late"})
	if calls != 0 {
		t.Fatalf("redact hook ran %d times for an ended interaction", calls)
	}
}

func TestStripBinary(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	got := stripBinary(map[string]any{
		"type": "image", "mime_type": "image/png", "data": "AAAA", "bytes": []byte{1}, "name": "x",
		"raw":  map[string]any{"0": 1, "1": 255},
		"buf":  map[string]any{"type": "Buffer", "data": []any{1, 2}},
		"url":  "DATA:image/png;base64,AAAA",
		"keep": map[string]any{"data": "kept", "n": 1},
		"list": []any{[]byte{1}, "ok", map[string]any{"0": 1}},
	}).(map[string]any)
	if _, ok := got["data"]; ok || got["name"] != "x" || got["url"] != "data:image/png" {
		t.Fatalf("%v", got)
	}
	for _, k := range []string{"bytes", "buf"} {
		if _, ok := got[k]; ok {
			t.Fatalf("%s kept: %v", k, got)
		}
	}
	if got["keep"].(map[string]any)["data"] != "kept" {
		t.Fatalf("%v", got["keep"])
	}
	if l := got["list"].([]any); len(l) != 2 || l[0] != "ok" || mustJSON(l[1]) != `{"0":1}` {
		t.Fatalf("%v", l)
	}
}

func TestToolArgumentsAreStripped(t *testing.T) {
	c := captureCallContent(nil, "", []GenAIToolCall{{Name: "t", Arguments: `{"image":{"media_type":"image/png","data":"AAAA"}}`}})
	args := c.outputToolCalls[0].(map[string]any)["arguments"].(map[string]any)["image"].(map[string]any)
	if _, ok := args["data"]; ok {
		t.Fatalf("%v", args)
	}
}

type typedPayload struct {
	Name string `json:"name"`
	Blob []byte `json:"blob"`
	Raw  json.RawMessage
	Skip string `json:"-"`
}

func TestTypedContainersNeverEncodeBytes(t *testing.T) {
	typed := map[string][]byte{"payload": []byte("PRIVATE")}
	nested := []map[string][]byte{{"p": []byte("PRIVATE")}}
	st := typedPayload{Name: "n", Blob: []byte("PRIVATE"), Raw: json.RawMessage(`{"k":1}`), Skip: "x"}
	c := captureCallContent(
		[]GenAIMessage{{Role: "tool", Parts: []GenAIPart{
			{"type": "tool_call_response", "id": "1", "response": typed},
			{"type": "text", "content": "hi", "extra": nested},
			{"type": "tool_call_response", "response": &st},
			{"type": "text", "content": [3]byte{1, 2, 3}},
		}}},
		"", []GenAIToolCall{{Name: "t", Arguments: typed}, {Name: "u", Arguments: map[string]any{"deep": []any{typed, st}}}},
	)
	b, _ := json.Marshal(map[string]any{"in": c.inputMessages, "out": c.outputToolCalls})
	got := string(b)
	for _, leaked := range []string{"PRIVATE", "UFJJVkFURQ", "AQID"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("%s leaked: %s", leaked, got)
		}
	}
	if !strings.Contains(got, `"name":"n"`) || !strings.Contains(got, `"Raw":{"k":1}`) || strings.Contains(got, `"Skip"`) {
		t.Fatalf("struct lost: %s", got)
	}
}

type textKey string

func (k textKey) MarshalText() ([]byte, error) { return []byte("k-" + string(k)), nil }

type badKey struct{ A int }

type selfRef struct {
	Name string
	Next *selfRef
}

type inner struct {
	Inside []byte
	Shown  string
}

type outer struct {
	inner    // unexported embedded struct: its exported fields are promoted by encoding/json
	*selfRef // embedded pointer
	Ch       chan int
	Fn       func()
	C        complex128
	Any      any
	hidden   []byte
}

func leaks(t *testing.T, v any) string {
	t.Helper()
	c := captureCallContent(nil, "", []GenAIToolCall{{Name: "t", Arguments: v}})
	if c == nil {
		return ""
	}
	b, _ := json.Marshal(c.outputToolCalls)
	return string(b)
}

func TestTypedMapKeys(t *testing.T) {
	setupAI(t, WithEmitSpans(true))
	secret := []byte("PRIVATE")
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"int keys", map[int][]byte{1: secret}, `"arguments":{}`},
		{"int8 keys", map[int8]any{2: secret, 3: "x"}, `"3":"x"`},
		{"uint keys", map[uint16]string{7: "v"}, `"7":"v"`},
		{"named string keys", map[textKey]string{"a": "v"}, `"a":"v"`},
		{"text marshaler keys", map[textKeyPtr]string{{"b"}: "v"}, `"arguments":{"k-b":"v"}`},
		{"unsupported float keys", map[float64][]byte{1.5: secret}, ``},
		{"unsupported struct keys", map[badKey]string{{1}: "v"}, ``},
		{"unsupported bool keys", map[bool]string{true: "v"}, ``},
		{"interface holding bytes", map[string]any{"a": any(secret)}, `"arguments":{}`},
		{"slice of byte-named type", map[string]any{"a": []namedByte{1, 2}}, `"arguments":{}`},
		{"nil map and slice", map[string]any{"a": map[int]string(nil), "b": []string(nil)}, `"a":null`},
	}
	for _, c := range cases {
		got := leaks(t, c.in)
		for _, bad := range []string{"PRIVATE", "UFJJVkFURQ"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s: leaked %s in %s", c.name, bad, got)
			}
		}
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: %s lacks %s", c.name, got, c.want)
		}
	}
}

type textKeyPtr struct{ s string }

func (k textKeyPtr) MarshalText() ([]byte, error) { return []byte("k-" + k.s), nil }

type namedByte byte

func TestTypedCyclesAndDepth(t *testing.T) {
	loop := &selfRef{Name: "loop"}
	loop.Next = loop
	cyclicMap := map[string]any{"a": 1}
	cyclicMap["self"] = cyclicMap
	cyclicSlice := []any{1}
	cyclicSlice = append(cyclicSlice, cyclicSlice)
	ptrMap := map[string]*selfRef{}
	ptrMap["p"] = loop
	var deep any = "bottom"
	for n := 0; n < 5000; n++ {
		deep = []any{deep}
	}
	var deepTyped any = "bottom"
	for n := 0; n < 5000; n++ {
		deepTyped = map[string]any{"d": deepTyped}
	}
	for name, v := range map[string]any{
		"self pointer": loop, "cyclic map": cyclicMap, "cyclic slice": cyclicSlice, "typed map of cyclic": ptrMap,
		"deep slices": deep, "deep maps": deepTyped,
	} {
		got := leaks(t, map[string]any{"v": v, "ok": "kept"})
		if !strings.Contains(got, `"ok":"kept"`) {
			t.Errorf("%s: sibling lost: %.200s", name, got)
		}
	}
	// A shared (non-cyclic) value is not a cycle.
	shared := &selfRef{Name: "s"}
	if got := leaks(t, []any{shared, shared}); strings.Count(got, `"Name":"s"`) != 2 {
		t.Errorf("shared value dropped: %s", got)
	}
}

func TestTypedStructShapes(t *testing.T) {
	v := outer{inner: inner{Inside: []byte("PRIVATE"), Shown: "yes"}, Ch: make(chan int), Fn: func() {}, C: 1 + 2i, Any: []byte("PRIVATE"), hidden: []byte("PRIVATE")}
	got := leaks(t, map[string]any{"s": v, "p": &v})
	if strings.Contains(got, "PRIVATE") || strings.Contains(got, "UFJJVkFURQ") {
		t.Fatalf("leaked: %s", got)
	}
	if !strings.Contains(got, `"Shown":"yes"`) {
		t.Fatalf("embedded fields not promoted: %s", got)
	}
}
