package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeAuth struct {
	mu           sync.Mutex
	token        string
	refreshToken string
	refreshes    int
}

func (a *fakeAuth) Authenticate(req *http.Request) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *fakeAuth) Refresh() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshes++
	a.token = a.refreshToken
	return nil
}

func TestProxyHandshakeNotificationFilterAndAuthRefresh(t *testing.T) {
	var (
		mu             sync.Mutex
		seenDelete     bool
		seenSessionIDs []string
		seenProtoVers  []string
		seenMcpMethod  string
		seenMcpName    string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			seenDelete = r.Header.Get("Mcp-Session-Id") == "sess-123"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if r.Header.Get("Authorization") == "Bearer expired-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		seenProtoVers = append(seenProtoVers, r.Header.Get("MCP-Protocol-Version"))
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			seenSessionIDs = append(seenSessionIDs, sid)
		}
		if m := r.Header.Get("Mcp-Method"); m != "" {
			seenMcpMethod = m
			seenMcpName = r.Header.Get("Mcp-Name")
		}
		mu.Unlock()

		switch msg["method"] {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-123")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result":  map[string]any{"protocolVersion": "2025-06-18"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "notifications/roots/list_changed":
			// Simulate Databricks Genie One violating JSON-RPC 2.0 §4.1 with an id:null error.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32601, "message": "Unknown method: notifications/roots/list_changed"},
			})
		case "tools/call":
			// Return SSE with both a server-initiated notification and the tool response.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n"))
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n"))
		case "bad/null-id":
			// Server returns HTTP 400 with id:null for a keyed request (id:0) -> proxy must backfill id:0.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"bad"}}`))
		}
	}))
	defer srv.Close()

	inputLines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ontology_list_domains","_meta":{"modelcontextprotocol.io/protocolVersion":"2025-06-18"}}}`,
		`{"jsonrpc":"2.0","id":0,"method":"bad/null-id"}`,
	}

	var stdout, stderr bytes.Buffer
	auth := &fakeAuth{token: "expired-token", refreshToken: "fresh-token"}

	p := New(Options{
		URL:           srv.URL,
		Authenticator: auth,
		Stdin:         strings.NewReader(strings.Join(inputLines, "\n") + "\n"),
		Stdout:        &stdout,
		Stderr:        &stderr,
	})
	if err := p.Serve(context.Background()); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	if auth.refreshes != 1 {
		t.Fatalf("auth refreshes = %d, want 1", auth.refreshes)
	}

	var received []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := decodeJSON([]byte(line), &m); err != nil {
			t.Fatalf("invalid stdout JSON %q: %v", line, err)
		}
		received = append(received, m)
	}

	// Expected stdout messages: id=1 (init), server notification (notifications/progress), id=2 (tools/call), id=0 (backfilled error).
	// Must NOT contain any response with id==nil.
	var sawInit, sawCall, sawBackfilledZero, sawServerNotif bool
	for _, m := range received {
		if _, hasMethod := m["method"]; hasMethod {
			if m["method"] == "notifications/progress" {
				sawServerNotif = true
			}
			continue
		}
		if m["id"] == nil {
			t.Fatalf("unsolicited null-id response leaked to stdout: %v", m)
		}
		switch m["id"].(json.Number).String() {
		case "1":
			sawInit = true
		case "2":
			sawCall = true
		case "0":
			sawBackfilledZero = true
		}
	}

	if !sawInit || !sawCall || !sawBackfilledZero || !sawServerNotif {
		t.Fatalf("missing expected stdout messages: init=%v call=%v zero=%v notif=%v\nstdout:\n%s",
			sawInit, sawCall, sawBackfilledZero, sawServerNotif, stdout.String())
	}
	if !strings.Contains(stderr.String(), "suppressed upstream error for notification") {
		t.Fatalf("expected notification error to be logged to stderr, got: %q", stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if !seenDelete {
		t.Fatalf("expected best-effort DELETE session teardown on EOF")
	}
	if len(seenSessionIDs) < 3 {
		t.Fatalf("expected Mcp-Session-Id propagated after initialize, got %v", seenSessionIDs)
	}
	for _, v := range seenProtoVers {
		if v != "2025-06-18" {
			t.Fatalf("unexpected MCP-Protocol-Version header %q", v)
		}
	}
	if seenMcpMethod != "tools/call" || seenMcpName != "ontology_list_domains" {
		t.Fatalf("modern routing headers = (%q, %q), want (tools/call, ontology_list_domains)", seenMcpMethod, seenMcpName)
	}
}

func TestProxyLargePayloadAndBatchFiltering(t *testing.T) {
	largeText := strings.Repeat("a", 256*1024) // > 64KB bufio.Scanner limit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"jsonrpc":"2.0","id":10,"result":{"echo":"` + largeText + `"}},{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"drop me"}}]`))
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	p := New(Options{
		URL:    srv.URL,
		Stdin:  strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"big":"` + largeText + `"}}` + "\n"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err := p.Serve(context.Background()); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	var batch []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &batch); err != nil {
		t.Fatalf("unmarshal batch stdout: %v", err)
	}
	if len(batch) != 1 || batch[0]["id"] != float64(10) {
		t.Fatalf("unexpected filtered batch: len=%d", len(batch))
	}
}

func TestProxyConcurrentRequestsAndMalformedStdinRecovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var msg map[string]any
		if err := decodeJSONBody(r, &msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if msg["method"] == "initialize" {
			w.Header().Set("Mcp-Session-Id", "sess-concurrent")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result":  map[string]any{"protocolVersion": "2025-06-18"},
			})
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "sess-concurrent" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg["id"],
			"result":  map[string]any{"echo_id": msg["id"]},
		})
	}))
	defer srv.Close()

	var lines []string
	lines = append(lines, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	lines = append(lines, `{this is not valid json`)
	const count = 20
	for i := 1; i <= count; i++ {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": "tools/call", "params": map[string]any{"name": "echo"}})
		lines = append(lines, string(b))
	}

	var stdout, stderr bytes.Buffer
	p := New(Options{
		URL:    srv.URL,
		Stdin:  strings.NewReader(strings.Join(lines, "\n") + "\n"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err := p.Serve(context.Background()); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	if !strings.Contains(stderr.String(), "invalid JSON from client") {
		t.Fatalf("expected invalid JSON warning on stderr, got: %q", stderr.String())
	}

	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var resp map[string]any
		if err := decodeJSON([]byte(line), &resp); err != nil {
			t.Fatalf("interleaved/invalid stdout line %q: %v", line, err)
		}
		seen[resp["id"].(json.Number).String()] = true
	}
	if len(seen) != count+1 {
		t.Fatalf("got %d unique responses, want %d", len(seen), count+1)
	}
}

func TestProxyHTTP500Repeated401AndClientResponseSuppression(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		_ = decodeJSONBody(r, &msg)
		switch msg["method"] {
		case "fail500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream exploded"))
		case "notifications/fail500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("notification exploded"))
		case "always401":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			// Client-side JSON-RPC response (no method) receiving an unexpected JSON-RPC body.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"unexpected"}}`))
		}
	}))
	defer srv.Close()

	auth := &fakeAuth{token: "still-bad", refreshToken: "still-bad"}
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"fail500"}`,
		`{"jsonrpc":"2.0","method":"notifications/fail500"}`,
		`{"jsonrpc":"2.0","id":2,"method":"always401"}`,
		`{"jsonrpc":"2.0","id":99,"result":{"roots":[]}}`,
	}

	var stdout, stderr bytes.Buffer
	p := New(Options{
		URL:           srv.URL,
		Authenticator: auth,
		Stdin:         strings.NewReader(strings.Join(lines, "\n") + "\n"),
		Stdout:        &stdout,
		Stderr:        &stderr,
	})
	if err := p.Serve(context.Background()); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}

	// Only 1 refresh attempt for always401 (no infinite loop).
	if auth.refreshes != 1 {
		t.Fatalf("auth refreshes = %d, want 1", auth.refreshes)
	}

	gotIDs := make(map[string]map[string]any)
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := decodeJSON([]byte(line), &m); err != nil {
			t.Fatalf("invalid stdout JSON %q: %v", line, err)
		}
		if m["id"] == nil {
			t.Fatalf("unexpected null-id message on stdout: %v", m)
		}
		gotIDs[m["id"].(json.Number).String()] = m
	}

	// Must have JSON-RPC -32000 errors for id=1 (HTTP 500) and id=2 (HTTP 401), and nothing for notification/client response.
	if len(gotIDs) != 2 || gotIDs["1"] == nil || gotIDs["2"] == nil {
		t.Fatalf("expected errors only for ids 1 and 2, got: %v", gotIDs)
	}
}

func decodeJSONBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	return dec.Decode(dst)
}
