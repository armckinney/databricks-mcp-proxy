package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func buildProxyBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "databricks-mcp-proxy")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/databricks-mcp-proxy")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v\n%s", err, out)
	}
	return bin
}

// TestBinaryStdioEndToEndMockGateway exercises the compiled databricks-mcp-proxy
// subprocess over stdio against a realistic Unity Gateway Streamable HTTP mock.
// Skipped in default CI runs unless RUN_INTEGRATION_TESTS=1 is set.
func TestBinaryStdioEndToEndMockGateway(t *testing.T) {
	if testing.Short() || os.Getenv("RUN_INTEGRATION_TESTS") != "1" {
		t.Skip("set RUN_INTEGRATION_TESTS=1 to run binary integration tests")
	}

	var (
		mu         sync.Mutex
		sawDelete  bool
		sawSession string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			sawDelete = r.Header.Get("Mcp-Session-Id") == "gateway-sess-42"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32020,"message":"Header mismatch"}}`))
			return
		}

		var msg map[string]any
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		if err := dec.Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			sawSession = sid
		}
		mu.Unlock()

		switch msg["method"] {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "gateway-sess-42")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"serverInfo":      map[string]any{"name": "mock-gateway", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "notifications/roots/list_changed":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"Unknown method"}}`))
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result":  map[string]any{"tools": []map[string]any{{"name": "ontology_list_domains"}}},
			})
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"General\"}],\"isError\":false}}\n\n"))
		}
	}))
	defer srv.Close()

	bin := buildProxyBinary(t)

	// 1. Verify `check` works with zero Python on PATH.
	checkCmd := exec.Command(bin, "check", "--url", srv.URL, "--no-auth")
	checkCmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	checkOut, err := checkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check failed: %v\n%s", err, checkOut)
	}
	if !strings.Contains(string(checkOut), "url:          "+srv.URL) {
		t.Fatalf("unexpected check output:\n%s", checkOut)
	}

	// 2. Verify `serve` handles handshake, notification filtering, SSE tool call, and EOF teardown.
	stdinLines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"roots":{"listChanged":true}},"clientInfo":{"name":"integration","version":"0.1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ontology_list_domains","arguments":{}}}`,
	}

	serveCmd := exec.Command(bin, "serve", "--url", srv.URL, "--no-auth")
	serveCmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	serveCmd.Stdin = strings.NewReader(strings.Join(stdinLines, "\n") + "\n")
	var stdout, stderr bytes.Buffer
	serveCmd.Stdout = &stdout
	serveCmd.Stderr = &stderr
	if err := serveCmd.Run(); err != nil {
		t.Fatalf("serve failed: %v\nstderr:\n%s", err, stderr.String())
	}

	gotIDs := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("invalid stdout JSON %q: %v", line, err)
		}
		if _, hasMethod := m["method"]; !hasMethod && m["id"] == nil {
			t.Fatalf("unsolicited null-id response on stdout: %v", m)
		}
		if id, ok := m["id"].(json.Number); ok {
			gotIDs[id.String()] = true
		}
	}
	for _, want := range []string{"1", "2", "3"} {
		if !gotIDs[want] {
			t.Fatalf("missing response id %s; got %v\nstdout:\n%s", want, gotIDs, stdout.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if sawSession != "gateway-sess-42" || !sawDelete {
		t.Fatalf("session lifecycle mismatch: sawSession=%q sawDelete=%v", sawSession, sawDelete)
	}
}

// TestLiveDatabricksUnityOntology validates end-to-end authentication and MCP
// tool execution against a real Databricks workspace.
// Skipped in CI/CD unless RUN_LIVE_DATABRICKS_TESTS=1 is explicitly set.
func TestLiveDatabricksUnityOntology(t *testing.T) {
	if testing.Short() || os.Getenv("RUN_LIVE_DATABRICKS_TESTS") != "1" {
		t.Skip("set RUN_LIVE_DATABRICKS_TESTS=1 (with an authenticated Databricks profile) to run live workspace integration tests")
	}

	service := os.Getenv("DATABRICKS_TEST_MCP_SERVICE")
	if service == "" {
		service = "system.ai.genie_one_mcp"
	}

	bin := buildProxyBinary(t)

	// 1. Preflight check against the authenticated Databricks workspace.
	checkOut, err := exec.Command(bin, "check", "--service", service).CombinedOutput()
	if err != nil {
		t.Fatalf("live check failed: %v\n%s", err, checkOut)
	}
	if !strings.Contains(string(checkOut), "/ai-gateway/mcp-services/"+service) {
		t.Fatalf("unexpected live check output:\n%s", checkOut)
	}

	// 2. Live stdio MCP session including notifications/roots/list_changed and read-only ontology calls.
	stdinLines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"roots":{"listChanged":true}},"clientInfo":{"name":"live-integration","version":"0.1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ontology_list_domains","arguments":{"page_size":10}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ontology_search","arguments":{"user_question":"live integration check","search_query":"revenue metric","max_results":3}}}`,
	}

	cmd := exec.Command(bin, "serve", "--service", service)
	cmd.Stdin = strings.NewReader(strings.Join(stdinLines, "\n") + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("live serve failed: %v\nstderr:\n%s", err, stderr.String())
	}

	responses := make(map[string]map[string]any)
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("invalid stdout JSON %q: %v", line, err)
		}
		if _, hasMethod := m["method"]; !hasMethod && m["id"] == nil {
			t.Fatalf("unsolicited null-id response leaked on live workspace: %v", m)
		}
		if id, ok := m["id"].(json.Number); ok {
			responses[id.String()] = m
		}
	}

	for _, id := range []string{"1", "2", "3", "4"} {
		resp, ok := responses[id]
		if !ok {
			t.Fatalf("missing response for id %s (stderr=%q)", id, stderr.String())
		}
		if _, hasResult := resp["result"]; !hasResult {
			t.Fatalf("expected result for id %s, got: %v", id, resp)
		}
	}
}
