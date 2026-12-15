package rudderstackai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var mintedSessionRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestMCPDerivedSessionSharedFixture(t *testing.T) {
	type step struct {
		AtMs           int64          `json:"at_ms"`
		ServerName     string         `json:"server_name"`
		Issued         *string        `json:"issued"`
		Header         *string        `json:"header"`
		ClientName     *string        `json:"client_name"`
		Meta           map[string]any `json:"meta"`
		UserID         *string        `json:"user_id"`
		AnonymousID    *string        `json:"anonymous_id"`
		OAuthClientID  *string        `json:"oauth_client_id"`
		AccountID      *string        `json:"account_id"`
		ExpectedSource *string        `json:"expected_source"`
		ExpectedID     *string        `json:"expected_session"`
	}
	var fixture struct {
		Cases []struct {
			Name  string `json:"name"`
			Steps []step `json:"steps"`
		} `json:"cases"`
	}
	data, err := os.ReadFile("spec/fixtures/mcp-derived-session-v0.1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	orEmpty := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	epoch := time.Unix(1_700_000_000, 0)
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			states := map[string]*serverState{}
			labels := map[string]string{} // @label -> minted UUID
			used := map[string]string{}   // minted UUID -> @label
			for i, s := range tc.Steps {
				st := states[s.ServerName]
				if st == nil {
					st = newServerState()
					states[s.ServerName] = st
				}
				id := Identity{
					stateUserID: orEmpty(s.UserID), stateAnonymousID: orEmpty(s.AnonymousID),
					stateAccountID: orEmpty(s.AccountID), OAuthClientID: orEmpty(s.OAuthClientID), stateOAuthClientID: orEmpty(s.OAuthClientID),
				}
				got, source := st.sessionID(orEmpty(s.Issued), orEmpty(s.Header), orEmpty(s.ClientName), s.Meta, id, epoch.Add(time.Duration(s.AtMs)*time.Millisecond))
				if source != orEmpty(s.ExpectedSource) {
					t.Errorf("step %d: source = %q, want %q", i, source, orEmpty(s.ExpectedSource))
				}
				want := orEmpty(s.ExpectedID)
				if strings.HasPrefix(want, "@") {
					if !mintedSessionRE.MatchString(got) {
						t.Errorf("step %d: %q is not a minted UUID", i, got)
						continue
					}
					if bound, ok := labels[want]; ok && bound != got {
						t.Errorf("step %d: %s = %q, want %q", i, want, got, bound)
					}
					if label, ok := used[got]; ok && label != want {
						t.Errorf("step %d: %q is both %s and %s", i, got, label, want)
					}
					labels[want], used[got] = got, want
				} else if got != want {
					t.Errorf("step %d: session = %q, want %q", i, got, want)
				}
			}
		})
	}
}

// postDerived sends a stateless 2026-07-28 tools/call from the named client, with extra _meta.
func postDerived(t *testing.T, url, client string, extra map[string]any) {
	t.Helper()
	meta := map[string]any{
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": client, "version": "1"},
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	for k, v := range extra {
		meta[k] = v
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "list_destinations", "arguments": map[string]any{"workspace_id": "w"}, "_meta": meta}})
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "list_destinations")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d", res.StatusCode)
	}
}

func statelessServer(t *testing.T, opts Options) (*recorder, string) {
	t.Helper()
	s := workspaceServer(t.Name(), nil)
	r := wrap(t, s, opts)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	return r, ts.URL
}

var derivedIdentity = func(context.Context, *auth.TokenInfo) (Identity, error) {
	return Identity{UserID: "u1"}, nil
}

func TestMCPDerivedSessionConversation(t *testing.T) {
	r, url := statelessServer(t, Options{})
	postDerived(t, url, "codex-mcp-client", map[string]any{"sessionId": "6F1C2A8E-3B4D-4C5E-9F60-718293A4B5C6"})
	for _, e := range append(r.named("mcp_client_seen"), r.named("mcp_tool_called")...) {
		if e.Properties["mcp_session_id"] != "sha256:01d32a12c8574d3d" || e.Properties["mcp_session_id_source"] != "client_conversation" {
			t.Errorf("%s: session = %v source = %v", e.Event, e.Properties["mcp_session_id"], e.Properties["mcp_session_id_source"])
		}
	}
	if len(r.named("mcp_tool_called")) != 1 {
		t.Fatalf("events = %v", r.names())
	}
	// The raw conversation value is never sent.
	if raw, _ := json.Marshal(r.all()); strings.Contains(strings.ToLower(string(raw)), "6f1c2a8e-3b4d") {
		t.Error("raw conversation ID in events")
	}
}

func TestMCPDerivedSessionInactivityStateless(t *testing.T) {
	r, url := statelessServer(t, Options{Identify: derivedIdentity})
	postDerived(t, url, "claude-code", nil)
	postDerived(t, url, "claude-code", nil)
	calls := r.named("mcp_tool_called")
	if len(calls) != 2 {
		t.Fatalf("events = %v", r.names())
	}
	id, _ := calls[0].Properties["mcp_session_id"].(string)
	if !mintedSessionRE.MatchString(id) || calls[1].Properties["mcp_session_id"] != id {
		t.Errorf("sessions = %v, %v", id, calls[1].Properties["mcp_session_id"])
	}
	for i, c := range calls {
		if c.Properties["mcp_session_id_source"] != "inactivity" || c.Properties["call_index"] != i {
			t.Errorf("call %d: source = %v call_index = %v", i, c.Properties["mcp_session_id_source"], c.Properties["call_index"])
		}
		if _, ok := c.Properties["retry_count"]; !ok {
			t.Errorf("call %d: no retry_count", i)
		}
	}
	for _, e := range r.named("mcp_client_seen") {
		if e.Properties["mcp_session_id"] != id || e.Properties["mcp_session_id_source"] != "inactivity" {
			t.Errorf("mcp_client_seen: session = %v source = %v", e.Properties["mcp_session_id"], e.Properties["mcp_session_id_source"])
		}
	}
}

func TestMCPDerivedSessionInactivityStdio(t *testing.T) {
	s := workspaceServer(t.Name(), nil)
	r := wrap(t, s, Options{Identify: derivedIdentity, Transport: TransportStdio})
	cs := connect(t, s, "2025-06-18", nil)
	callTool(t, cs, "list_destinations", map[string]any{"workspace_id": "w"}, nil)
	p := r.props(t, "mcp_tool_called")
	if id, _ := p["mcp_session_id"].(string); !mintedSessionRE.MatchString(id) || p["mcp_session_id_source"] != "inactivity" {
		t.Errorf("session = %v source = %v", p["mcp_session_id"], p["mcp_session_id_source"])
	}
}

func TestMCPDerivedSessionIssuedIsTransport(t *testing.T) {
	s := workspaceServer(t.Name(), nil)
	r := wrap(t, s, Options{Identify: derivedIdentity})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	callTool(t, cs, "list_destinations", map[string]any{"workspace_id": "w"}, nil)
	p := r.props(t, "mcp_tool_called")
	if p["mcp_session_id"] != cs.ID() || p["mcp_session_id_source"] != "transport" {
		t.Errorf("session = %v source = %v, want %q transport", p["mcp_session_id"], p["mcp_session_id_source"], cs.ID())
	}
}

func TestMCPDerivedSessionNoIdentityNoSession(t *testing.T) {
	r, url := statelessServer(t, Options{})
	postDerived(t, url, "claude-code", nil)
	for _, e := range append(r.named("mcp_client_seen"), r.named("mcp_tool_called")...) {
		for _, k := range []string{"mcp_session_id", "mcp_session_id_source"} {
			if _, ok := e.Properties[k]; ok {
				t.Errorf("%s sent %s", e.Event, k)
			}
		}
	}
}

// A 2026-07-28 retry that arrives after the inactivity session rolled still finds its pending
// input, so the elicitation keeps its request_id and duration_ms.
func TestMCPDerivedSessionRollsBetweenInputLegs(t *testing.T) {
	server := confirmServer("derived-roll", 0)
	server.AddTool(&mcp.Tool{Name: "plain", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	r := wrap(t, server, Options{Identify: derivedIdentity})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	defer ts.Close()
	call := func(id int, params map[string]any) {
		name := "confirm"
		if n, ok := params["name"].(string); ok {
			name = n
		}
		params["name"], params["arguments"] = name, map[string]any{}
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "claude-code", "version": "1"},
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{}},
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": params})
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", name)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("HTTP %d", res.StatusCode)
		}
	}
	call(1, map[string]any{})
	st := stateFor("derived-roll")
	st.Lock()
	st.inactivity.each(func(k string, v inactivitySession) bool {
		v.last = v.last.Add(-31 * time.Minute)
		st.inactivity.setSilent(k, v)
		return false
	})
	st.Unlock()
	answer := map[string]any{"requestState": "state-1", "inputResponses": map[string]any{"ok": map[string]any{"action": "accept", "content": map[string]any{}}}}
	call(2, answer)
	call(3, map[string]any{"name": "plain"})
	calls := r.named("mcp_tool_called")
	if len(calls) != 2 {
		t.Fatalf("events = %v", r.names())
	}
	// The late answer takes the next position of the new session, without counting as a retry.
	if _, ok := calls[0].Properties["retry_count"]; ok || calls[0].Properties["call_index"] != 0 {
		t.Errorf("answer: call_index = %v retry_count = %v", calls[0].Properties["call_index"], calls[0].Properties["retry_count"])
	}
	if calls[1].Properties["call_index"] != 1 || calls[1].Properties["retry_count"] != 0 || calls[1].Properties["mcp_session_id"] != calls[0].Properties["mcp_session_id"] {
		t.Errorf("next call: %v", calls[1].Properties)
	}
	done := r.named("mcp_elicitation_completed")
	if len(done) != 1 {
		t.Fatalf("events = %v", r.names())
	}
	for _, k := range []string{"request_id", "duration_ms"} {
		if _, ok := done[0].Properties[k]; !ok {
			t.Errorf("elicitation lost %s: %v", k, done[0].Properties)
		}
	}
}

func TestMCPDerivedSessionBlankAndOAuthKeys(t *testing.T) {
	st := newServerState()
	now := time.Unix(1_700_000_000, 0)
	session := func(id Identity) string {
		got, _ := st.sessionID("", "", "claude-code", nil, id, now)
		return got
	}
	blankUser := func(anon string) Identity { return Identity{stateUserID: " \u00a0", stateAnonymousID: anon} }
	a, b := session(blankUser("anon-a")), session(blankUser("anon-b"))
	if a == "" || a == b {
		t.Errorf("blank user shares a session: %q %q", a, b)
	}
	if got := session(Identity{stateUserID: " "}); got != "" {
		t.Errorf("blank user alone minted %q", got)
	}
	long := strings.Repeat("c", 256)
	x := session(Identity{stateOAuthClientID: long + "x", OAuthClientID: long})
	y := session(Identity{stateOAuthClientID: long + "y", OAuthClientID: long})
	if x == "" || x == y {
		t.Errorf("OAuth IDs differing at character 257 share a session: %q %q", x, y)
	}
}

// A blank Identify override is not replaced by the token's subject in events, so the key doesn't
// borrow it either: the identity is absent and no inactivity session is derived.
func TestMCPDerivedSessionBlankOverrideNoTokenFallback(t *testing.T) {
	for _, blank := range []string{"", " \t "} {
		opts, err := normalizeOptions(Options{Analytics: newRecorder(t), Identify: func(context.Context, *auth.TokenInfo) (Identity, error) {
			return Identity{UserID: " ", OAuthClientID: blank}, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		st := newServerState()
		for _, sub := range []string{"app-a", "app-b"} {
			id := opts.identity(context.Background(), &auth.TokenInfo{UserID: sub, Extra: map[string]any{"client_id": sub}})
			if id.UserID != "" || id.OAuthClientID != "" {
				t.Errorf("%q: event user = %q, OAuth client = %q, want none", blank, id.UserID, id.OAuthClientID)
			}
			if got, _ := st.sessionID("", "", "claude-code", nil, id, time.Unix(1_700_000_000, 0)); got != "" {
				t.Errorf("%q, token %s: derived session %q", blank, sub, got)
			}
		}
	}
}

// A blank and an empty user ID with one anonymous ID share the session and its counters.
func TestMCPDerivedSessionBlankUserSharesCounters(t *testing.T) {
	users := []string{"  ", ""}
	n := 0
	r, url := statelessServer(t, Options{Identify: func(context.Context, *auth.TokenInfo) (Identity, error) {
		u := users[n]
		n++
		return Identity{UserID: u, AnonymousID: "anon-a"}, nil
	}})
	postDerived(t, url, "claude-code", nil)
	postDerived(t, url, "claude-code", nil)
	calls := r.named("mcp_tool_called")
	if len(calls) != 2 || calls[0].Properties["mcp_session_id"] != calls[1].Properties["mcp_session_id"] {
		t.Fatalf("events = %v", r.names())
	}
	if calls[1].Properties["call_index"] != 1 || calls[1].Properties["retry_count"] != 1 {
		t.Errorf("second call: call_index = %v retry_count = %v", calls[1].Properties["call_index"], calls[1].Properties["retry_count"])
	}
}
