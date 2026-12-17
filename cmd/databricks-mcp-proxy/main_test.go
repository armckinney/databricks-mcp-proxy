package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunVersionAndHelp(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("version exit = %d, stderr = %q", code, errBuf.String())
	}
	if !strings.HasPrefix(out.String(), "databricks-mcp-proxy ") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"--help"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("--help exit = %d", code)
	}
	if !strings.Contains(out.String(), "serve") || !strings.Contains(out.String(), "check") {
		t.Fatalf("unexpected help output: %q", out.String())
	}
}

func TestRunUnknownCommandAndBadFlags(t *testing.T) {
	cases := []struct {
		args []string
		want int
	}{
		{args: nil, want: 2},
		{args: []string{"bogus"}, want: 2},
		{args: []string{"check", "--unknown-flag"}, want: 2},
		{args: []string{"check", "extra-positional"}, want: 2},
		{args: []string{"check"}, want: 1},
		{args: []string{"check", "--url", "not-a-url"}, want: 1},
	}

	t.Setenv("DATABRICKS_MCP_URL", "")
	for _, tc := range cases {
		var out, errBuf bytes.Buffer
		if got := run(tc.args, strings.NewReader(""), &out, &errBuf); got != tc.want {
			t.Errorf("run(%v) = %d, want %d (stderr=%q)", tc.args, got, tc.want, errBuf.String())
		}
	}
}

func TestRunCheckLocalURL(t *testing.T) {
	t.Setenv("DATABRICKS_MCP_URL", "http://localhost:8080/api/2.1/unity-catalog/mcp/ontology")
	t.Setenv("DATABRICKS_CONFIG_PROFILE", "")

	var out, errBuf bytes.Buffer
	if code := run([]string{"check", "--service", "system.ai.genie_one_mcp"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("check exit = %d, stderr = %q", code, errBuf.String())
	}
	got := out.String()
	for _, want := range []string{
		"mode:         local-url",
		"url:          http://localhost:8080/api/2.1/unity-catalog/mcp/ontology",
		"auth_enabled: false",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("check output missing %q:\n%s", want, got)
		}
	}
}

func TestRunServeEndToEndLocalURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg["id"],
			"result":  map[string]any{"ok": true},
		})
	}))
	defer srv.Close()

	t.Setenv("DATABRICKS_MCP_URL", "")
	t.Setenv("DATABRICKS_CONFIG_PROFILE", "")

	var out, errBuf bytes.Buffer
	stdin := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	if code := run([]string{"serve", "--url", srv.URL, "--no-auth"}, stdin, &out, &errBuf); code != 0 {
		t.Fatalf("serve exit = %d, stderr = %q", code, errBuf.String())
	}

	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp); err != nil {
		t.Fatalf("invalid JSON response %q: %v", out.String(), err)
	}
	if resp["id"] != float64(1) {
		t.Fatalf("unexpected response id: %v", resp)
	}
}
