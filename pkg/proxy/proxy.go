package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultProtocolVersion is sent when neither the client nor env specifies one.
	DefaultProtocolVersion = "2025-06-18"
	// DefaultTimeout is the per-request HTTP timeout (matching long-running Genie tool calls).
	DefaultTimeout = 5 * time.Minute
	// DefaultMaxWorkers bounds concurrent upstream HTTP requests.
	DefaultMaxWorkers = 8
	// ModernProtocolMetaKey is the per-request protocol version metadata key.
	ModernProtocolMetaKey = "modelcontextprotocol.io/protocolVersion"
)

var nameBearingMethods = map[string]string{
	"tools/call":            "name",
	"prompts/get":           "name",
	"resources/read":        "uri",
	"resources/subscribe":   "uri",
	"resources/unsubscribe": "uri",
}

// Authenticator signs outgoing HTTP requests and can refresh stale credentials on 401.
type Authenticator interface {
	Authenticate(req *http.Request) error
	Refresh() error
}

// Options configures a StreamableHTTPProxy instance.
type Options struct {
	URL             string
	Authenticator   Authenticator
	ProtocolVersion string
	Timeout         time.Duration
	MaxWorkers      int
	HTTPClient      *http.Client
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// StreamableHTTPProxy bridges newline-delimited JSON-RPC over stdio to a Streamable HTTP MCP endpoint.
type StreamableHTTPProxy struct {
	url             string
	auth            Authenticator
	defaultProtoVer string
	maxWorkers      int
	httpClient      *http.Client
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
	stateMu         sync.RWMutex
	stdoutMu        sync.Mutex
	stderrMu        sync.Mutex
	protocolVersion string
	sessionID       string
}

// New constructs a StreamableHTTPProxy with sensible defaults.
func New(opts Options) *StreamableHTTPProxy {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxWorkers := opts.MaxWorkers
	if maxWorkers <= 0 {
		maxWorkers = DefaultMaxWorkers
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConnsPerHost = maxWorkers
		httpClient = &http.Client{
			Transport: transport,
			Timeout:   timeout,
		}
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	return &StreamableHTTPProxy{
		url:             opts.URL,
		auth:            opts.Authenticator,
		defaultProtoVer: strings.TrimSpace(opts.ProtocolVersion),
		maxWorkers:      maxWorkers,
		httpClient:      httpClient,
		stdin:           stdin,
		stdout:          stdout,
		stderr:          stderr,
	}
}

// Serve reads JSON-RPC messages from stdin until EOF or ctx cancellation and proxies each to the upstream URL.
func (p *StreamableHTTPProxy) Serve(ctx context.Context) error {
	reader := bufio.NewReaderSize(p.stdin, 64*1024)
	sem := make(chan struct{}, p.maxWorkers)
	var wg sync.WaitGroup

	for {
		if ctx.Err() != nil {
			break
		}
		rawLine, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			wg.Wait()
			return fmt.Errorf("read stdin: %w", err)
		}

		line := bytes.TrimSpace(rawLine)
		if len(line) > 0 {
			var message any
			if jerr := decodeJSON(line, &message); jerr != nil {
				p.logErr("invalid JSON from client: %v", jerr)
			} else if isInitializeRequest(message) {
				// Process `initialize` synchronously so negotiated protocolVersion and Mcp-Session-Id
				// are captured before any subsequent concurrent requests are dispatched.
				p.postMessage(ctx, line, message)
			} else {
				payload := append([]byte(nil), line...)
				sem <- struct{}{}
				wg.Add(1)
				go func(body []byte, msg any) {
					defer wg.Done()
					defer func() { <-sem }()
					p.postMessage(ctx, body, msg)
				}(payload, message)
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
	}

	wg.Wait()
	p.closeSession()
	return nil
}

func (p *StreamableHTTPProxy) closeSession() {
	p.stateMu.RLock()
	sid := p.sessionID
	proto := p.effectiveProtocolVersionLocked()
	p.stateMu.RUnlock()
	if sid == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Mcp-Session-Id", sid)
	req.Header.Set("MCP-Protocol-Version", proto)
	if p.auth != nil {
		if err := p.auth.Authenticate(req); err != nil {
			return
		}
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func (p *StreamableHTTPProxy) postMessage(ctx context.Context, rawBody []byte, message any) {
	expectResponse := expectsJSONRPCResponse(message)
	var msgID any
	if m, ok := message.(map[string]any); ok && expectResponse {
		msgID = m["id"]
	}

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(rawBody))
		if err != nil {
			p.logErr("build request: %v", err)
			p.emitError(msgID, -32000, err.Error())
			return
		}

		p.applyHeaders(req, message)
		if p.auth != nil {
			if attempt == 1 {
				if rerr := p.auth.Refresh(); rerr != nil {
					p.logErr("auth refresh failed: %v", rerr)
					p.emitError(msgID, -32000, rerr.Error())
					return
				}
			}
			if aerr := p.auth.Authenticate(req); aerr != nil {
				p.logErr("authentication failed: %v", aerr)
				p.emitError(msgID, -32000, aerr.Error())
				return
			}
		}

		resp, err := p.httpClient.Do(req)
		if err != nil {
			p.logErr("connection error: %v", err)
			p.emitError(msgID, -32000, fmt.Sprintf("Connection error: %v", err))
			return
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && p.auth != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			continue
		}

		p.captureResponseHeaders(resp.Header)

		if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return
		}

		if resp.StatusCode >= 400 {
			errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			errBody := strings.TrimSpace(string(errBytes))
			if errBody != "" {
				p.logErr("remote MCP server returned HTTP %d %s: %s", resp.StatusCode, resp.Status, truncate(errBody, 500))
			} else {
				p.logErr("remote MCP server returned HTTP %d %s", resp.StatusCode, resp.Status)
			}
			if !expectResponse {
				return
			}
			if errBody != "" {
				var parsed map[string]any
				if json.Unmarshal([]byte(errBody), &parsed) == nil && parsed["jsonrpc"] == "2.0" {
					if _, hasErr := parsed["error"]; hasErr {
						p.emitStdout(errBody, msgID, true)
						return
					}
				}
			}
			p.emitError(msgID, -32000, fmt.Sprintf("HTTP %d %s: %s", resp.StatusCode, resp.Status, truncate(errBody, 300)))
			return
		}

		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(contentType, "text/event-stream") {
			p.readSSEStream(resp.Body, msgID, expectResponse)
		} else {
			bodyBytes, rerr := io.ReadAll(resp.Body)
			if rerr != nil {
				p.logErr("read upstream response: %v", rerr)
				p.emitError(msgID, -32000, fmt.Sprintf("Read error: %v", rerr))
			} else if trimmed := strings.TrimSpace(string(bodyBytes)); trimmed != "" {
				p.emitStdout(trimmed, msgID, expectResponse)
			}
		}
		_ = resp.Body.Close()
		return
	}
}

func (p *StreamableHTTPProxy) applyHeaders(req *http.Request, message any) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	var protoVer string
	modernEnvelope := false

	if m, ok := message.(map[string]any); ok {
		method, _ := m["method"].(string)
		params, _ := m["params"].(map[string]any)
		meta, _ := params["_meta"].(map[string]any)

		// 1. Modern per-request envelope (`params._meta["modelcontextprotocol.io/protocolVersion"]`).
		if mv := firstNonEmptyString(meta[ModernProtocolMetaKey], meta["protocolVersion"]); mv != "" {
			protoVer = mv
			modernEnvelope = true
		} else if method == "initialize" {
			// 2. Classic `initialize` handshake (`params.protocolVersion`).
			if iv, ok := params["protocolVersion"].(string); ok && strings.TrimSpace(iv) != "" {
				protoVer = strings.TrimSpace(iv)
				p.stateMu.Lock()
				p.protocolVersion = protoVer
				p.stateMu.Unlock()
			}
		}

		if modernEnvelope && method != "" {
			req.Header.Set("Mcp-Method", method)
			if key, ok := nameBearingMethods[method]; ok {
				if val, ok := params[key].(string); ok && val != "" {
					req.Header.Set("Mcp-Name", val)
				}
			}
		}
	}

	p.stateMu.RLock()
	if protoVer == "" {
		protoVer = p.effectiveProtocolVersionLocked()
	}
	sid := p.sessionID
	p.stateMu.RUnlock()

	req.Header.Set("MCP-Protocol-Version", protoVer)
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
}

func (p *StreamableHTTPProxy) effectiveProtocolVersionLocked() string {
	if p.defaultProtoVer != "" {
		return p.defaultProtoVer
	}
	if p.protocolVersion != "" {
		return p.protocolVersion
	}
	return DefaultProtocolVersion
}

func (p *StreamableHTTPProxy) captureResponseHeaders(h http.Header) {
	if sid := strings.TrimSpace(h.Get("Mcp-Session-Id")); sid != "" {
		p.stateMu.Lock()
		p.sessionID = sid
		p.stateMu.Unlock()
	}
}

func (p *StreamableHTTPProxy) readSSEStream(r io.Reader, requestID any, expectResponse bool) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var dataLines []string

	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		p.emitStdout(strings.Join(dataLines, "\n"), requestID, expectResponse)
		dataLines = dataLines[:0]
	}

	for {
		rawLine, err := reader.ReadString('\n')
		if len(rawLine) > 0 {
			line := strings.TrimRight(rawLine, "\r\n")
			if line == "" {
				flush()
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimPrefix(line[5:], " "))
			}
		}
		if err != nil {
			break
		}
	}
	flush()
}

func (p *StreamableHTTPProxy) emitStdout(payload string, requestID any, expectResponse bool) {
	text := strings.TrimSpace(payload)
	if text == "" {
		return
	}

	var parsed any
	var outLine string
	if err := decodeJSON([]byte(text), &parsed); err != nil {
		if !expectResponse {
			return
		}
		outLine = text
	} else {
		filtered := p.filterServerMessage(parsed, requestID, expectResponse)
		if filtered == nil {
			return
		}
		encoded, err := json.Marshal(filtered)
		if err != nil {
			p.logErr("marshal upstream response: %v", err)
			return
		}
		outLine = string(encoded)
	}

	p.stdoutMu.Lock()
	_, _ = io.WriteString(p.stdout, outLine+"\n")
	p.stdoutMu.Unlock()
}

func (p *StreamableHTTPProxy) emitError(msgID any, code int, message string) {
	if msgID == nil {
		p.logErr("%s", message)
		return
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      msgID,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	p.stdoutMu.Lock()
	_, _ = io.WriteString(p.stdout, string(encoded)+"\n")
	p.stdoutMu.Unlock()
}

// filterServerMessage enforces JSON-RPC 2.0 §4.1: never emit responses to notifications
// or unsolicited `id: null` response frames that break strict stdio MCP clients.
func (p *StreamableHTTPProxy) filterServerMessage(message any, requestID any, expectResponse bool) any {
	if batch, ok := message.([]any); ok {
		kept := make([]any, 0, len(batch))
		for _, item := range batch {
			if f := p.filterServerMessage(item, nil, expectResponse); f != nil {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		return kept
	}

	m, ok := message.(map[string]any)
	if !ok {
		return message
	}

	p.observeServerMessage(m)
	if !isJSONRPCResponse(m) {
		return m
	}

	if !expectResponse {
		if errVal, hasErr := m["error"]; hasErr {
			p.logErr("suppressed upstream error for notification: %v", errVal)
		}
		return nil
	}

	if m["id"] == nil {
		if requestID != nil {
			patched := make(map[string]any, len(m)+1)
			for k, v := range m {
				patched[k] = v
			}
			patched["id"] = requestID
			return patched
		}
		if errVal, hasErr := m["error"]; hasErr {
			p.logErr("suppressed unsolicited null-id error: %v", errVal)
		}
		return nil
	}

	return m
}

func (p *StreamableHTTPProxy) observeServerMessage(m map[string]any) {
	res, ok := m["result"].(map[string]any)
	if !ok {
		return
	}
	if ver, ok := res["protocolVersion"].(string); ok && strings.TrimSpace(ver) != "" {
		p.stateMu.Lock()
		p.protocolVersion = strings.TrimSpace(ver)
		p.stateMu.Unlock()
	}
}

func (p *StreamableHTTPProxy) logErr(format string, args ...any) {
	p.stderrMu.Lock()
	_, _ = fmt.Fprintf(p.stderr, "databricks-mcp-proxy: "+format+"\n", args...)
	p.stderrMu.Unlock()
}

func isInitializeRequest(message any) bool {
	m, ok := message.(map[string]any)
	return ok && m["method"] == "initialize"
}

func isJSONRPCResponse(m map[string]any) bool {
	if _, hasMethod := m["method"]; hasMethod {
		return false
	}
	_, hasResult := m["result"]
	_, hasError := m["error"]
	return hasResult || hasError
}

func expectsJSONRPCResponse(message any) bool {
	m, ok := message.(map[string]any)
	if !ok {
		return true
	}
	if _, hasMethod := m["method"]; !hasMethod {
		return false
	}
	return m["id"] != nil
}

func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func decodeJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(dst)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
