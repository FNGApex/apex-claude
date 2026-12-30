package vaultmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/vault"
	"apex/internal/config"
	"apex/internal/sandbox"
)

type fakeBackend struct {
	mu sync.Mutex

	lastFilter       vault.ListFilter
	lastRunReq       vault.RunRequest
	lastHTTPReq      vault.HTTPRequest
	lastAuthCall     [4]any // idOrNameOrDomain, rawURL, caller, minRemainingSec
	lastPasswordCall [3]string
	lastDomainURL    string

	listItems   []vault.CredentialSummary
	runRes      vault.RunResult
	runErr      error
	httpRes     vault.HTTPResult
	httpErr     error
	authRes     vault.AuthCodeResult
	authErr     error
	passwordRes vault.PasswordResult
	passwordErr error
	domainRes   vault.DomainMatchResult
}

func (f *fakeBackend) List(filter vault.ListFilter) []vault.CredentialSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastFilter = filter
	return f.listItems
}

func (f *fakeBackend) RunWithSecrets(_ context.Context, req vault.RunRequest) (vault.RunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastRunReq = req
	return f.runRes, f.runErr
}

func (f *fakeBackend) HTTPWithSecrets(_ context.Context, req vault.HTTPRequest) (vault.HTTPResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastHTTPReq = req
	return f.httpRes, f.httpErr
}

func (f *fakeBackend) GetAuthCode(_ context.Context, idOrNameOrDomain, rawURL, caller string, minRemainingSec int) (vault.AuthCodeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastAuthCall = [4]any{idOrNameOrDomain, rawURL, caller, minRemainingSec}
	return f.authRes, f.authErr
}

func (f *fakeBackend) GetPasswordForAgent(idOrName, rawURL, caller string) (vault.PasswordResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPasswordCall = [3]string{idOrName, rawURL, caller}
	return f.passwordRes, f.passwordErr
}

func (f *fakeBackend) ResolveForDomain(rawURL string) vault.DomainMatchResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDomainURL = rawURL
	return f.domainRes
}

func postRPC(t *testing.T, endpoint, token string, body any) (*http.Response, []byte) {
	t.Helper()
	var payload []byte
	switch v := body.(type) {
	case []byte:
		payload = v
	case string:
		payload = []byte(v)
	default:
		var err error
		payload, err = json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal rpc: %v", err)
		}
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func decodeCallResult(t *testing.T, raw []byte) (callToolResult, *rpcError) {
	t.Helper()
	var env struct {
		Result callToolResult `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal response %s: %v", string(raw), err)
	}
	return env.Result, env.Error
}

func TestServerProtocolAndGuards(t *testing.T) {
	fb := &fakeBackend{}
	srv, err := Start(fb, Options{InternalEnabled: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	if !strings.HasPrefix(srv.InternalURL(), "http://127.0.0.1:") || !strings.HasSuffix(srv.InternalURL(), "/mcp") {
		t.Fatalf("unexpected InternalURL: %q", srv.InternalURL())
	}

	url, tok, err := srv.IssueThreadToken("thread-1")
	if err != nil {
		t.Fatalf("IssueThreadToken: %v", err)
	}

	// Reserved caller name cannot be issued to internal thread.
	if _, _, err := srv.IssueThreadToken(CallerExternalMCP); err == nil {
		t.Fatal("expected error issuing token for reserved external-mcp threadId")
	}

	// Missing auth -> 401.
	resp, _ := postRPC(t, url, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("missing WWW-Authenticate Bearer header")
	}

	// Wrong token -> 401.
	badTok, _ := GenerateToken()
	resp, _ = postRPC(t, url, badTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}

	// DNS-rebinding Host guard -> 403.
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Host = "evil.example.com:9999"
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("host guard request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad host status = %d, want 403", resp.StatusCode)
	}

	// CSRF Origin guard -> 403.
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("origin guard request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad origin status = %d, want 403", resp.StatusCode)
	}

	// Localhost Origin allowed -> 200.
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("localhost origin request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("localhost origin status = %d, want 200", resp.StatusCode)
	}

	// GET -> 405, DELETE -> 204, unknown path -> 404.
	req, _ = http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodDelete, url, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, strings.TrimSuffix(url, "/mcp")+"/other", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp.StatusCode)
	}

	// Unsupported media type -> 415.
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "text/plain")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status = %d, want 415", resp.StatusCode)
	}

	// Oversized body (> 1 MiB) -> 413.
	big := make([]byte, maxRequestBytes+10)
	for i := range big {
		big[i] = 'a'
	}
	resp, _ = postRPC(t, url, tok, big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", resp.StatusCode)
	}

	// Notification -> 202.
	resp, _ = postRPC(t, url, tok, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	// Initialize version negotiation & instructions.
	for _, tc := range []struct {
		ask  string
		want string
	}{
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"2024-11-05", "2024-11-05"},
		{"1999-01-01", DefaultProtocolVersion},
	} {
		resp, data := postRPC(t, url, tok, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": tc.ask},
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status = %d", resp.StatusCode)
		}
		var out struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
				Instructions    string `json:"instructions"`
				ServerInfo      struct {
					Name string `json:"name"`
				} `json:"serverInfo"`
			} `json:"result"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal initialize: %v", err)
		}
		if out.Result.ProtocolVersion != tc.want {
			t.Fatalf("negotiated version = %q, want %q", out.Result.ProtocolVersion, tc.want)
		}
		if out.Result.ServerInfo.Name != ServerName {
			t.Fatalf("serverInfo.name = %q, want %q", out.Result.ServerInfo.Name, ServerName)
		}
		for _, word := range []string{"secret", "password", "auth_code", "vault_run", "vault_http", "vault_get_auth_code", "vault_request_entry"} {
			if !strings.Contains(out.Result.Instructions, word) {
				t.Fatalf("instructions missing %q", word)
			}
		}
	}

	// tools/list contains exact 7 tools.
	_, data := postRPC(t, url, tok, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	gotNames := make([]string, 0, len(listResp.Result.Tools))
	for _, tool := range listResp.Result.Tools {
		gotNames = append(gotNames, tool.Name)
	}
	wantNames := []string{
		ToolVaultList,
		ToolVaultRun,
		ToolVaultHTTP,
		ToolVaultGetAuthCode,
		ToolVaultGetPassword,
		ToolVaultDescribeForDomain,
		ToolVaultRequestEntry,
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("tools/list = %v, want %v", gotNames, wantNames)
	}

	// Revoke token -> 401.
	srv.RevokeThreadToken("thread-1")
	resp, _ = postRPC(t, url, tok, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", resp.StatusCode)
	}
}

func TestServerToolDispatchAndCallerIsolation(t *testing.T) {
	fb := &fakeBackend{
		listItems: []vault.CredentialSummary{{ID: "c1", Name: "Stripe", Kind: vault.KindSecret, HasSecret: true}},
		runRes:    vault.RunResult{ExitCode: 0, Stdout: "[REDACTED]", ScrubbedCount: 1},
		httpRes:   vault.HTTPResult{StatusCode: 200, Body: "ok", ScrubbedCount: 1},
		authRes:   vault.AuthCodeResult{CredentialID: "a1", Name: "GH", Code: "123456", ExpiresInSeconds: 20, Period: 30},
		domainRes: vault.DomainMatchResult{Host: "github.com", Valid: true},
	}
	srv, err := Start(fb, Options{
		InternalEnabled: true,
		WorkspaceResolver: func(caller string) string {
			if caller == "thread-ws" {
				return "ws-42"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	inURL, inTok, err := srv.IssueThreadToken("thread-ws")
	if err != nil {
		t.Fatalf("IssueThreadToken: %v", err)
	}
	extPort := freePort(t)
	extTok, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	extURL, err := srv.StartExternal(extPort, extTok)
	if err != nil {
		t.Fatalf("StartExternal: %v", err)
	}

	// Cross-listener token isolation.
	resp, _ := postRPC(t, extURL, inTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("internal token accepted on external listener: %d", resp.StatusCode)
	}
	resp, _ = postRPC(t, inURL, extTok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("external token accepted on internal listener: %d", resp.StatusCode)
	}

	// 1. vault_list
	_, data := postRPC(t, inURL, inTok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultList, "arguments": map[string]any{"kind": "secret", "domain": "api.stripe.com", "query": "str"}},
	})
	res, rpcErr := decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_list failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if fb.lastFilter.Kind != vault.KindSecret || fb.lastFilter.Domain != "api.stripe.com" || fb.lastFilter.Query != "str" {
		t.Fatalf("unexpected list filter: %+v", fb.lastFilter)
	}

	// 2. vault_run (internal caller gets threadId + workspaceId)
	_, data = postRPC(t, inURL, inTok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultRun, "arguments": map[string]any{"command": "env", "secrets": []string{"Stripe"}, "timeoutSeconds": 999}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_run failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if fb.lastRunReq.Caller != "thread-ws" || fb.lastRunReq.WorkspaceID != "ws-42" || fb.lastRunReq.Timeout != maxRunTimeout {
		t.Fatalf("unexpected internal run req: %+v", fb.lastRunReq)
	}

	// 3. vault_http (external caller gets "external-mcp" + empty workspaceId)
	_, data = postRPC(t, extURL, extTok, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultHTTP, "arguments": map[string]any{"method": "GET", "url": "https://api.example.com", "secrets": []string{"Stripe"}}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_http failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if fb.lastHTTPReq.Caller != CallerExternalMCP || fb.lastHTTPReq.WorkspaceID != "" || fb.lastHTTPReq.Timeout != defaultHTTPTimeout {
		t.Fatalf("unexpected external http req: %+v", fb.lastHTTPReq)
	}

	// 4. vault_get_auth_code
	_, data = postRPC(t, inURL, inTok, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultGetAuthCode, "arguments": map[string]any{"credential": "GH", "url": "https://github.com", "minRemainingSeconds": 5}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_get_auth_code failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if fb.lastAuthCall[2] != "thread-ws" || fb.lastAuthCall[3] != 5 {
		t.Fatalf("unexpected auth code call: %+v", fb.lastAuthCall)
	}

	// 5. vault_get_password fails cleanly when backend denies
	fb.passwordErr = vault.ErrAgentReadDenied
	_, data = postRPC(t, inURL, inTok, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultGetPassword, "arguments": map[string]any{"credential": "GHPass", "url": "https://github.com"}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || !res.IsError || !strings.Contains(res.Content[0].Text, vault.ErrAgentReadDenied.Error()) {
		t.Fatalf("expected isError with ErrAgentReadDenied, got rpcErr=%v res=%+v", rpcErr, res)
	}

	// 6. vault_describe_for_domain
	_, data = postRPC(t, inURL, inTok, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultDescribeForDomain, "arguments": map[string]any{"url": "https://github.com/login"}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError || fb.lastDomainURL != "https://github.com/login" {
		t.Fatalf("vault_describe_for_domain failed: rpcErr=%v res=%+v url=%q", rpcErr, res, fb.lastDomainURL)
	}

	// Strict validation failures.
	invalidCalls := []map[string]any{
		{"name": ToolVaultList, "arguments": map[string]any{"kind": "bogus"}},
		{"name": ToolVaultList, "arguments": map[string]any{"unknown": true}},
		{"name": ToolVaultRun, "arguments": map[string]any{"command": "ls", "secrets": []string{}, "timeoutSeconds": -1}},
		{"name": ToolVaultGetAuthCode, "arguments": map[string]any{}},
		{"name": ToolVaultGetPassword, "arguments": map[string]any{"credential": "x"}},
		{"name": ToolVaultDescribeForDomain, "arguments": map[string]any{}},
		{"name": "unknown_tool", "arguments": map[string]any{}},
	}
	for i, params := range invalidCalls {
		_, data = postRPC(t, inURL, inTok, map[string]any{"jsonrpc": "2.0", "id": 100 + i, "method": "tools/call", "params": params})
		_, rpcErr = decodeCallResult(t, data)
		if rpcErr == nil || rpcErr.Code != codeInvalidParams {
			t.Fatalf("case %d (%v): want codeInvalidParams, got %+v", i, params["name"], rpcErr)
		}
	}
}

func TestServerLifecycleAndExternalRotation(t *testing.T) {
	fb := &fakeBackend{}
	srv, err := Start(fb, Options{InternalEnabled: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	if srv.InternalEnabled() || srv.InternalURL() != "" {
		t.Fatal("expected internal disabled initially")
	}
	if _, _, err := srv.IssueThreadToken("t1"); !errors.Is(err, ErrInternalDisabled) {
		t.Fatalf("IssueThreadToken when disabled = %v, want ErrInternalDisabled", err)
	}

	// Enable internal, issue token, then disable -> old listener stops & tokens revoked.
	if err := srv.SetInternalEnabled(true); err != nil {
		t.Fatalf("SetInternalEnabled(true): %v", err)
	}
	if _, _, err := srv.IssueThreadToken("t1"); err != nil {
		t.Fatalf("IssueThreadToken after enable: %v", err)
	}
	if err := srv.SetInternalEnabled(false); err != nil {
		t.Fatalf("SetInternalEnabled(false): %v", err)
	}
	if srv.InternalEnabled() || srv.InternalURL() != "" {
		t.Fatal("expected internal stopped after disable")
	}

	// Invalid port / token rejected.
	tok1, _ := GenerateToken()
	if _, err := srv.StartExternal(80, tok1); err == nil {
		t.Fatal("expected error for port 80")
	}
	if _, err := srv.StartExternal(freePort(t), "short"); err == nil {
		t.Fatal("expected error for invalid token")
	}

	// Start external, rotate token in place.
	port := freePort(t)
	extURL, err := srv.StartExternal(port, tok1)
	if err != nil {
		t.Fatalf("StartExternal: %v", err)
	}
	resp, _ := postRPC(t, extURL, tok1, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tok1 ping status = %d, want 200", resp.StatusCode)
	}

	tok2, _ := GenerateToken()
	if err := srv.SetExternalToken(tok2); err != nil {
		t.Fatalf("SetExternalToken: %v", err)
	}
	resp, _ = postRPC(t, extURL, tok1, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("rotated old tok1 status = %d, want 401", resp.StatusCode)
	}
	resp, _ = postRPC(t, extURL, tok2, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("new tok2 ping status = %d, want 200", resp.StatusCode)
	}

	// Failing to bind an occupied port leaves previous external listener running.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blocker: %v", err)
	}
	defer blocker.Close()
	blockedPort := blocker.Addr().(*net.TCPAddr).Port
	if _, err := srv.StartExternal(blockedPort, tok2); err == nil {
		t.Fatal("expected error binding occupied port")
	}
	if !srv.ExternalRunning() || srv.ExternalPort() != port {
		t.Fatalf("expected previous listener on port %d to remain running", port)
	}

	// Stop external and verify closed idempotency.
	if err := srv.StopExternal(); err != nil {
		t.Fatalf("StopExternal: %v", err)
	}
	if srv.ExternalRunning() || srv.ExternalURL() != "" {
		t.Fatal("expected external stopped")
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, _, err := srv.IssueThreadToken("t2"); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("IssueThreadToken after Close = %v, want ErrServerClosed", err)
	}
}

func TestSSHKeyBlockedOverMCP(t *testing.T) {
	store, err := vault.NewStore("", vault.NewMemoryKeyProvider())
	if err != nil {
		t.Fatalf("vault.NewStore: %v", err)
	}
	const privKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmU=\n-----END OPENSSH PRIVATE KEY-----"
	const passphrase = "ssh-mcp-never-leak-passphrase!"
	sshSum, err := store.Upsert(vault.CredentialInput{
		Name:          "prod-ssh",
		Kind:          vault.KindSSHKey,
		Scope:         "ws-1",
		Username:      "deploy",
		SSHPrivateKey: privKey,
		SSHPassphrase: passphrase,
		SSHPublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMCPTEST deploy@prod",
		AllowedHosts:  []string{"prod.internal"},
	})
	if err != nil {
		t.Fatalf("Upsert ssh_key: %v", err)
	}
	if _, err := store.Upsert(vault.CredentialInput{
		Name:   "visible-secret",
		Kind:   vault.KindSecret,
		Scope:  "ws-1",
		EnvVar: "VISIBLE_SECRET",
		Value:  "top-secret-value-not-in-list",
	}); err != nil {
		t.Fatalf("Upsert secret: %v", err)
	}

	srv, err := Start(store, Options{
		InternalEnabled: true,
		WorkspaceResolver: func(string) string {
			return "ws-1"
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	endpoint, tok, err := srv.IssueThreadToken("thread-ssh")
	if err != nil {
		t.Fatalf("IssueThreadToken: %v", err)
	}

	// 1. vault_list with kind="ssh_key" is rejected as invalid params.
	_, data := postRPC(t, endpoint, tok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultList, "arguments": map[string]any{"kind": "ssh_key"}},
	})
	_, rpcErr := decodeCallResult(t, data)
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("expected invalid params for vault_list kind=ssh_key, got %+v", rpcErr)
	}

	// 2. vault_list with no filter completely excludes KindSSHKey records (including metadata).
	_, data = postRPC(t, endpoint, tok, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultList, "arguments": map[string]any{}},
	})
	res, rpcErr := decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_list failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if !strings.Contains(string(data), "visible-secret") {
		t.Fatalf("vault_list did not return non-SSH credential: %s", string(data))
	}
	for _, needle := range []string{
		sshSum.ID,
		"prod-ssh",
		"prod.internal",
		"ssh-ed25519",
		"deploy",
		sshSum.SSHKeyFingerprint,
		privKey,
		passphrase,
		"BEGIN OPENSSH",
		"sshPrivateKey",
		"sshPassphrase",
	} {
		if strings.Contains(string(data), needle) {
			t.Fatalf("vault_list leaked SSH credential data %q: %s", needle, string(data))
		}
	}

	// 3. vault_run, vault_http, vault_get_password, vault_get_auth_code MUST reject ssh_key by ID and name.
	deniedCalls := []map[string]any{
		{"name": ToolVaultRun, "arguments": map[string]any{"command": "echo", "args": []string{"hi"}, "secrets": []string{sshSum.ID}}},
		{"name": ToolVaultRun, "arguments": map[string]any{"command": "echo", "args": []string{"hi"}, "secrets": []string{"prod-ssh"}}},
		{"name": ToolVaultHTTP, "arguments": map[string]any{"method": "GET", "url": "https://example.com", "headers": map[string]string{"Authorization": "Bearer {{vault:prod-ssh}}"}, "secrets": []string{"prod-ssh"}}},
		{"name": ToolVaultHTTP, "arguments": map[string]any{"method": "GET", "url": "https://example.com", "secrets": []string{sshSum.ID}}},
		{"name": ToolVaultGetPassword, "arguments": map[string]any{"credential": sshSum.ID, "url": "https://prod.internal"}},
		{"name": ToolVaultGetPassword, "arguments": map[string]any{"credential": "prod-ssh", "url": "https://prod.internal"}},
		{"name": ToolVaultGetAuthCode, "arguments": map[string]any{"credential": sshSum.ID}},
		{"name": ToolVaultGetAuthCode, "arguments": map[string]any{"credential": "prod-ssh", "url": "https://prod.internal"}},
	}
	for i, params := range deniedCalls {
		_, data = postRPC(t, endpoint, tok, map[string]any{
			"jsonrpc": "2.0", "id": 10 + i, "method": "tools/call", "params": params,
		})
		res, rpcErr = decodeCallResult(t, data)
		if rpcErr != nil || !res.IsError {
			t.Fatalf("call %d (%v) expected isError=true, got rpcErr=%v res=%+v", i, params["name"], rpcErr, res)
		}
		if !strings.Contains(res.Content[0].Text, vault.ErrWrongKind.Error()) {
			t.Fatalf("call %d (%v) expected ErrWrongKind, got %q", i, params["name"], res.Content[0].Text)
		}
		for _, needle := range []string{privKey, passphrase, "BEGIN OPENSSH"} {
			if strings.Contains(string(data), needle) {
				t.Fatalf("call %d leaked %q: %s", i, needle, string(data))
			}
		}
	}

	// 4. vault_describe_for_domain never returns ssh_key credentials.
	_, data = postRPC(t, endpoint, tok, map[string]any{
		"jsonrpc": "2.0", "id": 99, "method": "tools/call",
		"params": map[string]any{"name": ToolVaultDescribeForDomain, "arguments": map[string]any{"url": "https://prod.internal"}},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("vault_describe_for_domain failed: rpcErr=%v res=%+v", rpcErr, res)
	}
	if strings.Contains(string(data), "prod-ssh") || strings.Contains(string(data), privKey) || strings.Contains(string(data), passphrase) {
		t.Fatalf("vault_describe_for_domain unexpectedly included ssh_key: %s", string(data))
	}
}

func TestVaultRunEmptySecretsAndRunPolicy(t *testing.T) {
	fb := &fakeBackend{}
	var gotPolicyCaller, gotPolicyCwd string
	wsRoot := t.TempDir()
	srv, err := Start(fb, Options{
		InternalEnabled: true,
		WorkspaceResolver: func(caller string) string {
			return "ws-1"
		},
		RunPolicy: func(callerID, cwd string) (bool, *sandbox.Policy, string) {
			gotPolicyCaller = callerID
			gotPolicyCwd = cwd
			if callerID == "t-remote" {
				return false, nil, "vault_run disabled for non-local remote threads"
			}
			return true, &sandbox.Policy{
				WorkspaceRoot: wsRoot,
				Mode:          config.SandboxWorkspace,
				Network:       config.NetworkLoopback,
			}, ""
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	endpoint, tokRemote, err := srv.IssueThreadToken("t-remote")
	if err != nil {
		t.Fatal(err)
	}
	_, tokLocal, err := srv.IssueThreadToken("t-local")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Empty secrets list rejected with -32602.
	_, data := postRPC(t, endpoint, tokLocal, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      ToolVaultRun,
			"arguments": map[string]any{"command": "id", "secrets": []string{}},
		},
	})
	_, rpcErr := decodeCallResult(t, data)
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("expected -32602 for empty secrets, got rpcErr=%+v data=%s", rpcErr, string(data))
	}

	// 2. RunPolicy denial rejects non-local thread without executing backend.
	_, data = postRPC(t, endpoint, tokRemote, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      ToolVaultRun,
			"arguments": map[string]any{"command": "id", "secrets": []string{"API_KEY"}},
		},
	})
	res, rpcErr := decodeCallResult(t, data)
	if rpcErr != nil || !res.IsError || !strings.Contains(res.Content[0].Text, "non-local") {
		t.Fatalf("expected RunPolicy denial, got rpcErr=%v res=%+v", rpcErr, res)
	}
	if fb.lastRunReq.Command != "" {
		t.Fatalf("backend RunWithSecrets must not be invoked when RunPolicy denies: %+v", fb.lastRunReq)
	}

	// 3. RunPolicy sandbox policy is propagated onto RunRequest and defaults Cwd to WorkspaceRoot.
	_, data = postRPC(t, endpoint, tokLocal, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name":      ToolVaultRun,
			"arguments": map[string]any{"command": "env", "secrets": []string{"API_KEY"}},
		},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("expected sandboxed RunPolicy call to succeed, got rpcErr=%v res=%+v", rpcErr, res)
	}
	if gotPolicyCaller != "t-local" || gotPolicyCwd != "" {
		t.Fatalf("unexpected policy args: caller=%q cwd=%q", gotPolicyCaller, gotPolicyCwd)
	}
	if fb.lastRunReq.SandboxPolicy == nil || fb.lastRunReq.SandboxPolicy.WorkspaceRoot != wsRoot || fb.lastRunReq.Cwd != wsRoot {
		t.Fatalf("expected SandboxPolicy and WorkspaceRoot Cwd on RunRequest, got %+v", fb.lastRunReq)
	}
}

func TestVaultRequestEntryApprovalDenialTimeoutValidationAndMissingBroker(t *testing.T) {
	// 1. Missing broker fails closed.
	fb := &fakeBackend{}
	srvNoBroker, err := Start(fb, Options{InternalEnabled: true})
	if err != nil {
		t.Fatalf("Start without broker: %v", err)
	}
	defer func() { _ = srvNoBroker.Close() }()
	noBrokerURL, noBrokerTok, err := srvNoBroker.IssueThreadToken("thread-nobroker")
	if err != nil {
		t.Fatal(err)
	}
	_, data := postRPC(t, noBrokerURL, noBrokerTok, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": ToolVaultRequestEntry,
			"arguments": map[string]any{
				"kind":   "secret",
				"name":   "OpenAI Key",
				"reason": "Needed to run API integration tests",
				"envVar": "OPENAI_API_KEY",
			},
		},
	})
	res, rpcErr := decodeCallResult(t, data)
	if rpcErr != nil || !res.IsError || !strings.Contains(res.Content[0].Text, ErrRequestBrokerUnavailable.Error()) {
		t.Fatalf("expected fail-closed missing broker error, got rpcErr=%+v res=%+v", rpcErr, res)
	}

	// 2. Live broker covering approval (metadata-only!), denial, timeout/cancellation, and strict validation.
	const rawSecretNeverReturned = "sk_live_NEVER_RETURN_IN_MCP_RESPONSE_999"
	var (
		mu       sync.Mutex
		lastReq  VaultEntryRequest
		nextMode string
	)
	srv, err := Start(fb, Options{
		InternalEnabled: true,
		WorkspaceResolver: func(caller string) string {
			if caller == "thread-req" {
				return "ws-req"
			}
			return ""
		},
		RequestEntryBroker: func(ctx context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
			mu.Lock()
			lastReq = req
			mode := nextMode
			mu.Unlock()
			switch mode {
			case "approve":
				return VaultEntryRequestResult{
					Approved: true,
					Credential: &vault.CredentialSummary{
						ID:        "cred_approved_1",
						Name:      req.Name,
						Kind:      req.Kind,
						Scope:     req.Scope,
						EnvVar:    req.EnvVar,
						Domains:   req.Domains,
						Username:  req.Username,
						HasSecret: true,
					},
				}, nil
			case "deny":
				return VaultEntryRequestResult{
					Approved: false,
					Reason:   "not needed right now",
				}, nil
			case "block":
				<-ctx.Done()
				return VaultEntryRequestResult{}, ctx.Err()
			default:
				return VaultEntryRequestResult{}, errors.New("unexpected mode")
			}
		},
	})
	if err != nil {
		t.Fatalf("Start with broker: %v", err)
	}
	defer func() { _ = srv.Close() }()

	endpoint, tok, err := srv.IssueThreadToken("thread-req")
	if err != nil {
		t.Fatal(err)
	}

	// Approval returns safe metadata only and populates threadId + default workspace scope.
	mu.Lock()
	nextMode = "approve"
	mu.Unlock()
	_, data = postRPC(t, endpoint, tok, map[string]any{
		"jsonrpc": "2.0", "id": 10, "method": "tools/call",
		"params": map[string]any{
			"name": ToolVaultRequestEntry,
			"arguments": map[string]any{
				"kind":     "password",
				"name":     "GitHub Work",
				"reason":   "Need GitHub login for blind browser autofill",
				"domains":  []string{"https://github.com/login"},
				"username": "octocat",
			},
		},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("approve call failed: rpcErr=%+v res=%+v", rpcErr, res)
	}
	if strings.Contains(string(data), rawSecretNeverReturned) {
		t.Fatalf("response leaked raw secret: %s", string(data))
	}
	var out vaultRequestEntryToolResult
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("unmarshal tool text: %v", err)
	}
	if !out.Approved || out.ID != "cred_approved_1" || out.Name != "GitHub Work" || out.Kind != vault.KindPassword || out.Username != "octocat" || !slices.Equal(out.Domains, []string{"github.com"}) {
		t.Fatalf("unexpected approved metadata: %+v", out)
	}
	mu.Lock()
	gotReq := lastReq
	mu.Unlock()
	if gotReq.ID == "" || gotReq.ThreadID != "thread-req" || gotReq.Scope != "ws-req" || gotReq.CreatedAt.IsZero() {
		t.Fatalf("unexpected broker VaultEntryRequest: %+v", gotReq)
	}

	// Denial returns approved=false with reason (not an unhandled RPC error).
	mu.Lock()
	nextMode = "deny"
	mu.Unlock()
	_, data = postRPC(t, endpoint, tok, map[string]any{
		"jsonrpc": "2.0", "id": 11, "method": "tools/call",
		"params": map[string]any{
			"name": ToolVaultRequestEntry,
			"arguments": map[string]any{
				"kind":   "secret",
				"name":   "Prod Stripe Key",
				"reason": "Check billing",
				"envVar": "STRIPE_KEY",
			},
		},
	})
	res, rpcErr = decodeCallResult(t, data)
	if rpcErr != nil || res.IsError {
		t.Fatalf("deny call failed unexpectedly: rpcErr=%+v res=%+v", rpcErr, res)
	}
	var denyOut vaultRequestEntryToolResult
	if err := json.Unmarshal([]byte(res.Content[0].Text), &denyOut); err != nil {
		t.Fatalf("unmarshal deny text: %v", err)
	}
	if denyOut.Approved || denyOut.Reason != "not needed right now" || denyOut.ID != "" {
		t.Fatalf("unexpected deny output: %+v", denyOut)
	}

	// Timeout / client cancellation unblocks broker via ctx.Done().
	mu.Lock()
	nextMode = "block"
	mu.Unlock()
	cancelCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 12, "method": "tools/call",
		"params": map[string]any{
			"name": ToolVaultRequestEntry,
			"arguments": map[string]any{
				"kind":   "ssh_key",
				"name":   "Staging SSH",
				"reason": "Connect to staging VM",
			},
		},
	})
	httpReq, _ := http.NewRequestWithContext(cancelCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+tok)
	if _, err := http.DefaultClient.Do(httpReq); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded on blocked broker, got %v", err)
	}

	// Strict validation: reject unknown kinds, empty name/reason, control chars, invalid envVar, raw secret fields.
	invalidArgs := []map[string]any{
		{"kind": "bogus", "name": "X", "reason": "R"},
		{"kind": "secret", "name": "", "reason": "R"},
		{"kind": "secret", "name": "X", "reason": "   "},
		{"kind": "secret", "name": "Bad\nName", "reason": "R"},
		{"kind": "secret", "name": "X", "reason": "Bad\x00Reason"},
		{"kind": "secret", "name": "X", "reason": "R", "envVar": "123BAD"},
		{"kind": "secret", "name": "X", "reason": "R", "value": "raw-secret-rejected"},
		{"kind": "password", "name": "X", "reason": "R", "password": "raw-password-rejected"},
		{"kind": "auth_code", "name": "X", "reason": "R", "seed": "JBSWY3DPEHPK3PXP"},
		{"kind": "ssh_key", "name": "X", "reason": "R", "sshPrivateKey": "-----BEGIN"},
		{"kind": "secret", "name": "X", "reason": "R", "unknownField": true},
	}
	for i, args := range invalidArgs {
		_, data = postRPC(t, endpoint, tok, map[string]any{
			"jsonrpc": "2.0", "id": 200 + i, "method": "tools/call",
			"params": map[string]any{"name": ToolVaultRequestEntry, "arguments": args},
		})
		_, rpcErr = decodeCallResult(t, data)
		if rpcErr == nil || rpcErr.Code != codeInvalidParams {
			t.Fatalf("invalid case %d (%v): want codeInvalidParams, got %+v", i, args, rpcErr)
		}
	}
}

// closeErrListener closes the wrapped listener and then reports err.
type closeErrListener struct {
	net.Listener
	err error
}

func (l closeErrListener) Close() error {
	_ = l.Listener.Close()
	return l.err
}

func newTestListenerInstance(t *testing.T, handler http.HandlerFunc) *listenerInstance {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	inst := &listenerInstance{ln: ln, srv: &http.Server{Handler: handler}}
	t.Cleanup(func() {
		_ = inst.srv.Close()
		_ = ln.Close()
	})
	return inst
}

// serveTestListener runs Serve and returns once it has answered a request, so
// the http.Server is known to own the listener.
func serveTestListener(t *testing.T, inst *listenerInstance) <-chan error {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- inst.srv.Serve(inst.ln) }()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Get(inst.url())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	return served
}

func wantServeClosed(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

func wantListenerClosed(t *testing.T, ln net.Listener) {
	t.Helper()
	// A deadline keeps a still-open listener from hanging the test.
	if tcp, ok := ln.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(time.Second))
	}
	conn, err := ln.Accept()
	if err == nil {
		_ = conn.Close()
	}
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept = %v, want net.ErrClosed", err)
	}
}

func TestListenerShutdownBeforeServe(t *testing.T) {
	inst := newTestListenerInstance(t, func(http.ResponseWriter, *http.Request) {})
	if err := inst.shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	wantListenerClosed(t, inst.ln)

	served := make(chan error, 1)
	go func() { served <- inst.srv.Serve(inst.ln) }()
	wantServeClosed(t, served)
	if err := inst.shutdown(); err != nil {
		t.Fatalf("shutdown after late Serve: %v", err)
	}
}

func TestListenerShutdownConcurrentAndRepeated(t *testing.T) {
	inst := newTestListenerInstance(t, func(http.ResponseWriter, *http.Request) {})
	served := serveTestListener(t, inst)

	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- inst.shutdown() }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("concurrent shutdown: %v", err)
		}
	}
	wantServeClosed(t, served)
	wantListenerClosed(t, inst.ln)
	if err := inst.shutdown(); err != nil {
		t.Fatalf("repeated shutdown: %v", err)
	}
}

func TestListenerShutdownAlreadyClosedListener(t *testing.T) {
	inst := newTestListenerInstance(t, func(http.ResponseWriter, *http.Request) {})
	served := serveTestListener(t, inst)
	if err := inst.ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := inst.shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// Serve may report either the closed listener or the shutdown.
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

func TestListenerShutdownReportsCloseError(t *testing.T) {
	for _, serving := range []bool{false, true} {
		inst := newTestListenerInstance(t, func(http.ResponseWriter, *http.Request) {})
		wantErr := errors.New("close failed")
		inst.ln = closeErrListener{Listener: inst.ln, err: wantErr}
		var served <-chan error
		if serving {
			served = serveTestListener(t, inst)
		}
		for range 2 {
			if err := inst.shutdown(); !errors.Is(err, wantErr) {
				t.Fatalf("serving=%v: shutdown = %v, want %v", serving, err, wantErr)
			}
		}
		if serving {
			wantServeClosed(t, served)
		}
	}
}

func TestListenerShutdownTimeoutClosesHungConnection(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{})
	inst := newTestListenerInstance(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hang" {
			return
		}
		close(entered)
		<-r.Context().Done() // Only closing the connection ends this request.
		close(released)
	})
	served := serveTestListener(t, inst)

	conn, err := net.Dial("tcp", inst.addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := io.WriteString(conn, "GET /hang HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("handler not reached")
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := inst.shutdownContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown = %v, want context.DeadlineExceeded", err)
	}
	if err := inst.shutdown(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("repeated shutdown = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("hung request not cancelled")
	}
	var netErr net.Error
	if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
		t.Fatalf("Read = %d, %v, want closed connection", n, err)
	}
	wantServeClosed(t, served)
	wantListenerClosed(t, inst.ln)
}

func assertNoVaultSecretLeak(t *testing.T, label, wire string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		for _, needle := range []string{
			secret,
			base64.StdEncoding.EncodeToString([]byte(secret)),
			base64.RawStdEncoding.EncodeToString([]byte(secret)),
			base64.URLEncoding.EncodeToString([]byte(secret)),
			base64.RawURLEncoding.EncodeToString([]byte(secret)),
			url.QueryEscape(secret),
			url.PathEscape(secret),
		} {
			if needle != "" && strings.Contains(wire, needle) {
				t.Fatalf("%s leaked secret variant %q in wire payload:\n%s", label, needle, wire)
			}
		}
	}
}

func postVaultStreamReq(t *testing.T, ctx context.Context, endpoint, token, accept string, body any) *http.Response {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestVaultRequestEntryStreamsProgressKeepAliveAndJSONFallbackWithoutLeakingSecret(t *testing.T) {
	const operatorSecret = "sk_live_V4ult_Op3r4t0r_S3cr3t!+/=999"

	store, err := vault.NewStore("", vault.NewMemoryKeyProvider())
	if err != nil {
		t.Fatalf("vault.NewStore: %v", err)
	}

	var (
		mu          sync.Mutex
		releaseCh   chan struct{}
		errToReturn error
	)
	srv, err := Start(store, Options{
		InternalEnabled: true,
		WorkspaceResolver: func(caller string) string {
			if caller == "thread-stream" {
				return "ws-stream"
			}
			return ""
		},
		RequestEntryBroker: func(ctx context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
			mu.Lock()
			rel := releaseCh
			retErr := errToReturn
			mu.Unlock()
			if rel != nil {
				select {
				case <-rel:
				case <-ctx.Done():
					return VaultEntryRequestResult{}, ctx.Err()
				}
			}
			if retErr != nil {
				return VaultEntryRequestResult{}, retErr
			}
			summary, err := store.Upsert(vault.CredentialInput{
				Name:   req.Name,
				Kind:   req.Kind,
				Scope:  req.Scope,
				EnvVar: req.EnvVar,
				Value:  operatorSecret,
			})
			if err != nil {
				return VaultEntryRequestResult{}, err
			}
			return VaultEntryRequestResult{
				Approved:   true,
				Credential: &summary,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()
	srv.keepAlive = 5 * time.Millisecond

	endpoint, tok, err := srv.IssueThreadToken("thread-stream")
	if err != nil {
		t.Fatalf("IssueThreadToken: %v", err)
	}

	t.Run("progress_notifications_with_token", func(t *testing.T) {
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		errToReturn = nil
		mu.Unlock()

		resp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json, text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      41,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Streamed API Key",
					"reason": "Needed for authenticated CLI call",
					"envVar": "STREAMED_API_KEY",
				},
				"_meta": map[string]any{"progressToken": "vtok-1"},
			},
		})
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}

		var (
			raw      strings.Builder
			comments int
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				comments++
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			messages = append(messages, data)
			if !released && len(messages) == 2 {
				released = true
				close(rel)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if comments < 1 {
			t.Fatalf("expected initial keepalive comment, got %d", comments)
		}
		if len(messages) < 3 {
			t.Fatalf("expected >= 2 progress notifications + final response, got %d: %q", len(messages), messages)
		}
		for i := range 2 {
			if !strings.Contains(messages[i], `"method":"notifications/progress"`) ||
				!strings.Contains(messages[i], `"progressToken":"vtok-1"`) ||
				!strings.Contains(messages[i], `"message":"Waiting for the operator"`) {
				t.Fatalf("progress[%d] = %s", i, messages[i])
			}
		}
		last := messages[len(messages)-1]
		if !strings.Contains(last, `"id":41`) || !strings.Contains(last, `"approved":true`) {
			t.Fatalf("final message = %s", last)
		}
		res, rpcErr := decodeCallResult(t, []byte(last))
		if rpcErr != nil || res.IsError {
			t.Fatalf("decode final SSE result: rpcErr=%+v res=%+v", rpcErr, res)
		}
		assertNoVaultSecretLeak(t, "progress_with_token", raw.String(), operatorSecret)
	})

	t.Run("keepalive_comments_without_progress_token", func(t *testing.T) {
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		errToReturn = nil
		mu.Unlock()

		resp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      42,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "KeepAlive API Key",
					"reason": "Needed for background verification",
					"envVar": "KEEPALIVE_API_KEY",
				},
			},
		})
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}

		var (
			raw      strings.Builder
			comments int
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				comments++
				if !released && comments >= 3 {
					released = true
					close(rel)
				}
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				messages = append(messages, data)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if comments < 3 {
			t.Fatalf("expected initial + >= 2 periodic SSE keepalive comments, got %d", comments)
		}
		if len(messages) != 1 {
			t.Fatalf("expected only final JSON-RPC message without progressToken, got %d: %q", len(messages), messages)
		}
		if strings.Contains(raw.String(), "notifications/progress") {
			t.Fatalf("unexpected progress notification without progressToken:\n%s", raw.String())
		}
		if !strings.Contains(messages[0], `"id":42`) || !strings.Contains(messages[0], `"approved":true`) {
			t.Fatalf("final message = %s", messages[0])
		}
		assertNoVaultSecretLeak(t, "keepalive_without_token", raw.String(), operatorSecret)
	})

	t.Run("errors_and_rejected_secret_fields_over_sse_never_leak", func(t *testing.T) {
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		errToReturn = context.DeadlineExceeded
		mu.Unlock()

		resp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      43,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Timed Out Key",
					"reason": "Testing timeout over SSE",
				},
				"_meta": map[string]any{"progressToken": 7},
			},
		})
		var (
			raw      strings.Builder
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				messages = append(messages, data)
				if !released && len(messages) == 2 {
					released = true
					close(rel)
				}
			}
		}
		if len(messages) < 3 {
			t.Fatalf("messages = %q", messages)
		}
		last := messages[len(messages)-1]
		res, rpcErr := decodeCallResult(t, []byte(last))
		if rpcErr != nil || !res.IsError {
			t.Fatalf("expected tool isError=true, got rpcErr=%+v res=%+v", rpcErr, res)
		}
		assertNoVaultSecretLeak(t, "timeout_error_over_sse", raw.String(), operatorSecret)

		// Forbidden raw secret field sent over SSE must return -32602 without echoing the secret value.
		const attemptedRawArg = "sk_attempted_agent_arg_NEVER_ECHO!+/="
		badResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      44,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Bad Secret Arg",
					"reason": "Should fail validation",
					"value":  attemptedRawArg,
				},
			},
		})
		badBytes, err := io.ReadAll(badResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(badBytes), "-32602") {
			t.Fatalf("expected -32602 validation error, got %s", string(badBytes))
		}
		assertNoVaultSecretLeak(t, "forbidden_arg_over_sse", string(badBytes), operatorSecret, attemptedRawArg)
	})

	t.Run("json_fallback_without_event_stream_accept", func(t *testing.T) {
		mu.Lock()
		releaseCh = nil
		errToReturn = nil
		mu.Unlock()

		for i, accept := range []string{"", "application/json"} {
			resp := postVaultStreamReq(t, context.Background(), endpoint, tok, accept, map[string]any{
				"jsonrpc": "2.0",
				"id":      45 + i,
				"method":  "tools/call",
				"params": map[string]any{
					"name": ToolVaultRequestEntry,
					"arguments": map[string]any{
						"kind":   "secret",
						"name":   fmt.Sprintf("JSON Fallback Key %d", i),
						"reason": "Client without SSE Accept",
						"envVar": "JSON_FALLBACK_KEY",
					},
					"_meta": map[string]any{"progressToken": "vtok-json"},
				},
			})
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("accept=%q: Content-Type = %q, want application/json", accept, ct)
			}
			bodyBytes, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(bodyBytes), "event: message") {
				t.Fatalf("accept=%q: unexpected SSE framing in JSON fallback: %s", accept, string(bodyBytes))
			}
			res, rpcErr := decodeCallResult(t, bodyBytes)
			if rpcErr != nil || res.IsError || !strings.Contains(res.Content[0].Text, `"approved":true`) {
				t.Fatalf("accept=%q: unexpected JSON response rpcErr=%+v res=%+v", accept, rpcErr, res)
			}
			assertNoVaultSecretLeak(t, "json_fallback", string(bodyBytes), operatorSecret)
		}
	})
}

func TestVaultRequestEntryClientDisconnectCancelsStreamedCall(t *testing.T) {
	for _, accept := range []string{"", "text/event-stream"} {
		t.Run(fmt.Sprintf("accept=%s", accept), func(t *testing.T) {
			started, cancelled := make(chan struct{}), make(chan struct{})
			srv, err := Start(&fakeBackend{}, Options{
				InternalEnabled: true,
				RequestEntryBroker: func(ctx context.Context, _ VaultEntryRequest) (VaultEntryRequestResult, error) {
					close(started)
					<-ctx.Done()
					close(cancelled)
					return VaultEntryRequestResult{}, ctx.Err()
				},
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = srv.Close() }()
			srv.keepAlive = 5 * time.Millisecond

			endpoint, tok, err := srv.IssueThreadToken("t-cancel")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      50,
				"method":  "tools/call",
				"params": map[string]any{
					"name": ToolVaultRequestEntry,
					"arguments": map[string]any{
						"kind":   "secret",
						"name":   "Cancel Key",
						"reason": "Client disconnects mid-wait",
					},
				},
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			if accept != "" {
				req.Header.Set("Accept", accept)
			}
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			<-started
			cancel()
			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("RequestEntryBroker call outlived its client")
			}
		})
	}
}

type failingVaultSSEWriter struct {
	mu             sync.Mutex
	header         http.Header
	writes         int
	failOnWrite    int
	writeErr       error
	flushErr       error
	deadlineSet    bool
	writesAfterErr int
}

func newFailingVaultSSEWriter(failOnWrite int, writeErr, flushErr error) *failingVaultSSEWriter {
	return &failingVaultSSEWriter{
		header:      make(http.Header),
		failOnWrite: failOnWrite,
		writeErr:    writeErr,
		flushErr:    flushErr,
	}
}

func (w *failingVaultSSEWriter) Header() http.Header { return w.header }
func (w *failingVaultSSEWriter) WriteHeader(int)     {}

func (w *failingVaultSSEWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !deadline.IsZero() {
		w.deadlineSet = true
	}
	return nil
}

func (w *failingVaultSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.failOnWrite > 0 && w.writes >= w.failOnWrite && w.writeErr != nil {
		if w.writes > w.failOnWrite {
			w.writesAfterErr++
		}
		return 0, w.writeErr
	}
	return len(p), nil
}

func (w *failingVaultSSEWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failOnWrite > 0 && w.writes >= w.failOnWrite && w.flushErr != nil {
		return w.flushErr
	}
	return nil
}

func TestVaultRequestEntryBackendErrorSanitizationAndEventStreamHardening(t *testing.T) {
	const canarySecret = "sk_vault_ErrCanary_S3cr3t!+/=7654321"

	t.Run("backend_errors_sanitized_over_sse_and_json", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want string
		}{
			{
				name: "unexpected_error_with_canary",
				err:  fmt.Errorf("keychain failed storing %s", canarySecret),
				want: "vault entry request failed",
			},
			{
				name: "wrapped_canceled_with_canary",
				err:  fmt.Errorf("cancelled %s: %w", canarySecret, context.Canceled),
				want: "vault entry request cancelled",
			},
			{
				name: "wrapped_deadline_with_canary",
				err:  fmt.Errorf("timed out %s: %w", canarySecret, context.DeadlineExceeded),
				want: "vault entry request timed out",
			},
			{
				name: "wrapped_broker_unavailable_with_canary",
				err:  fmt.Errorf("unavailable %s: %w", canarySecret, ErrRequestBrokerUnavailable),
				want: ErrRequestBrokerUnavailable.Error(),
			},
			{
				name: "wrapped_server_closed_with_canary",
				err:  fmt.Errorf("closed %s: %w", canarySecret, ErrServerClosed),
				want: ErrServerClosed.Error(),
			},
		}

		for _, tc := range cases {
			for _, accept := range []string{"application/json", "text/event-stream"} {
				t.Run(tc.name+"_"+accept, func(t *testing.T) {
					srv, err := Start(&fakeBackend{}, Options{
						InternalEnabled: true,
						RequestEntryBroker: func(context.Context, VaultEntryRequest) (VaultEntryRequestResult, error) {
							return VaultEntryRequestResult{}, tc.err
						},
					})
					if err != nil {
						t.Fatalf("Start: %v", err)
					}
					defer func() { _ = srv.Close() }()
					srv.keepAlive = 5 * time.Millisecond

					endpoint, tok, err := srv.IssueThreadToken("t-err")
					if err != nil {
						t.Fatal(err)
					}
					resp := postVaultStreamReq(t, context.Background(), endpoint, tok, accept, map[string]any{
						"jsonrpc": "2.0",
						"id":      61,
						"method":  "tools/call",
						"params": map[string]any{
							"name": ToolVaultRequestEntry,
							"arguments": map[string]any{
								"kind":   "secret",
								"name":   "Err Test Key",
								"reason": "Verify backend error sanitization",
							},
						},
					})
					rawBytes, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					wire := string(rawBytes)
					assertNoVaultSecretLeak(t, tc.name, wire, canarySecret)
					if !strings.Contains(wire, `"isError":true`) || !strings.Contains(wire, tc.want) {
						t.Fatalf("expected sanitized error %q in wire response:\n%s", tc.want, wire)
					}
				})
			}
		}
	})

	t.Run("accept_q_weight_and_progress_token_validation", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
		)
		srv, err := Start(&fakeBackend{}, Options{
			InternalEnabled: true,
			RequestEntryBroker: func(ctx context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
				mu.Lock()
				rel := releaseCh
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return VaultEntryRequestResult{}, ctx.Err()
					}
				}
				return VaultEntryRequestResult{
					Approved: true,
					Credential: &vault.CredentialSummary{
						ID:        "cred_q_1",
						Name:      req.Name,
						Kind:      req.Kind,
						Scope:     req.Scope,
						HasSecret: true,
					},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = srv.Close() }()
		srv.keepAlive = 5 * time.Millisecond

		endpoint, tok, err := srv.IssueThreadToken("t-hardening")
		if err != nil {
			t.Fatal(err)
		}

		body := map[string]any{
			"jsonrpc": "2.0",
			"id":      62,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Q Test Key",
					"reason": "Test Accept q weight",
				},
			},
		}

		for _, rejectAccept := range []string{
			"text/event-stream;q=0",
			"text/event-stream;q=0.0",
			"text/event-stream;q=0.000",
			"application/json, text/event-stream;q=0.0",
			"text/event-stream;q=-0.2",
			"text/event-stream;q=NaN",
			"text/event-stream;q=Inf",
			"text/event-stream;q=1.5",
			"text/event-stream;q=invalid",
		} {
			resp := postVaultStreamReq(t, context.Background(), endpoint, tok, rejectAccept, body)
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Accept %q: Content-Type = %q, want application/json", rejectAccept, ct)
			}
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "event: message") {
				t.Fatalf("Accept %q unexpectedly streamed SSE: %s", rejectAccept, string(raw))
			}
		}

		for _, okAccept := range []string{
			"text/event-stream;q=0.5",
			"application/json;q=0.9, text/event-stream;q=0.2",
			"text/event-stream;q=0.0, text/event-stream;q=0.7",
		} {
			resp := postVaultStreamReq(t, context.Background(), endpoint, tok, okAccept, body)
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Fatalf("Accept %q: Content-Type = %q, want text/event-stream", okAccept, ct)
			}
		}

		// Invalid non-primitive progressTokens must fall back to SSE comment keepalives and never be reflected.
		const reflectCanary = "vault_reflect_canary_54321"
		for _, badTok := range []any{
			map[string]any{"secret": reflectCanary},
			[]any{reflectCanary, 2},
			true,
			false,
			nil,
		} {
			rel := make(chan struct{})
			mu.Lock()
			releaseCh = rel
			mu.Unlock()

			resp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
				"jsonrpc": "2.0",
				"id":      63,
				"method":  "tools/call",
				"params": map[string]any{
					"name": ToolVaultRequestEntry,
					"arguments": map[string]any{
						"kind":   "secret",
						"name":   "Token Validation Key",
						"reason": "Reject non-primitive progress tokens",
					},
					"_meta": map[string]any{"progressToken": badTok},
				},
			})
			var (
				wire     strings.Builder
				comments int
				messages []string
				released bool
			)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				wire.WriteString(line)
				wire.WriteByte('\n')
				if strings.HasPrefix(line, ":") {
					comments++
					if !released && comments >= 3 {
						released = true
						close(rel)
					}
					continue
				}
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					messages = append(messages, data)
				}
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("badTok=%v scan: %v", badTok, err)
			}
			if strings.Contains(wire.String(), "notifications/progress") || strings.Contains(wire.String(), reflectCanary) {
				t.Fatalf("badTok=%v was reflected in SSE stream:\n%s", badTok, wire.String())
			}
			if len(messages) != 1 || !strings.Contains(messages[0], `"id":63`) {
				t.Fatalf("badTok=%v unexpected messages: %q", badTok, messages)
			}
		}
		if validProgressToken(json.RawMessage(`1e9999`)) != nil {
			t.Fatal("expected overflow numeric progressToken 1e9999 to be rejected")
		}
	})

	t.Run("write_and_flush_failures_cancel_backend_and_recorder_supported", func(t *testing.T) {
		for _, mode := range []string{"write_err", "flush_err"} {
			var wFail *failingVaultSSEWriter
			if mode == "write_err" {
				wFail = newFailingVaultSSEWriter(2, errors.New("write failed"), nil)
			} else {
				wFail = newFailingVaultSSEWriter(2, nil, errors.New("flush failed"))
			}
			cancelled := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				serveEventStream(context.Background(), wFail, json.RawMessage("71"), json.RawMessage(`"vtok"`), 5*time.Millisecond, func(callCtx context.Context) rpcResponse {
					<-callCtx.Done()
					close(cancelled)
					return rpcErrResp(json.RawMessage("71"), codeInternalError, "cancelled")
				})
			}()
			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: callCtx was not cancelled on SSE failure", mode)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: serveEventStream did not exit on SSE failure", mode)
			}
			if !wFail.deadlineSet {
				t.Fatalf("%s: expected SetWriteDeadline to be set", mode)
			}
		}

		rec := httptest.NewRecorder()
		serveEventStream(context.Background(), rec, json.RawMessage("72"), nil, 5*time.Millisecond, func(context.Context) rpcResponse {
			return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("72"), Result: map[string]string{"ok": "recorder"}}
		})
		if !strings.Contains(rec.Body.String(), `"ok":"recorder"`) {
			t.Fatalf("ResponseRecorder body = %s", rec.Body.String())
		}
	})

	t.Run("panic_in_streamed_broker_and_serve_event_stream_never_leaks_panic", func(t *testing.T) {
		const panicCanary = "vault_panic_S3cr3t_Canary!+/=555"

		// 1. Direct serveEventStream defense-in-depth goroutine panic recovery returns generic -32603.
		rec := httptest.NewRecorder()
		serveEventStream(context.Background(), rec, json.RawMessage(`"sse-raw-panic"`), nil, 5*time.Millisecond, func(context.Context) rpcResponse {
			panic("raw stream callback panic " + panicCanary)
		})
		assertNoVaultSecretLeak(t, "vault_raw_sse_panic_recovery", rec.Body.String(), panicCanary)
		if !strings.Contains(rec.Body.String(), `"code":-32603`) || !strings.Contains(rec.Body.String(), `"message":"internal error"`) {
			t.Fatalf("unexpected direct serveEventStream panic body: %s", rec.Body.String())
		}

		// 2. RequestEntryBroker panic over SSE is caught by handleRequestEntry and mapped to safe generic tool error.
		var (
			mu          sync.Mutex
			shouldPanic = true
		)
		srv, err := Start(&fakeBackend{}, Options{
			InternalEnabled: true,
			RequestEntryBroker: func(_ context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
				mu.Lock()
				p := shouldPanic
				mu.Unlock()
				if p {
					panic("unexpected vault panic with " + panicCanary)
				}
				return VaultEntryRequestResult{
					Approved: true,
					Credential: &vault.CredentialSummary{
						ID:        "cred_recovered_1",
						Name:      req.Name,
						Kind:      req.Kind,
						Scope:     req.Scope,
						HasSecret: true,
					},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = srv.Close() }()
		srv.keepAlive = 5 * time.Millisecond

		endpoint, tok, err := srv.IssueThreadToken("t-panic")
		if err != nil {
			t.Fatal(err)
		}

		resp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      "vreq-panic-9",
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Panic Key",
					"reason": "Verify SSE panic recovery",
				},
			},
		})
		rawBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		wire := string(rawBytes)
		assertNoVaultSecretLeak(t, "vault_sse_panic_recovery", wire, panicCanary)

		var lastData string
		for _, line := range strings.Split(wire, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				lastData = data
			}
		}
		res, rpcErr := decodeCallResult(t, []byte(lastData))
		if rpcErr != nil || !res.IsError || len(res.Content) == 0 || res.Content[0].Text != "vault entry request failed" {
			t.Fatalf("unexpected panic SSE tool result: rpcErr=%+v res=%+v raw=%s", rpcErr, res, lastData)
		}

		// Server remains healthy after panic.
		mu.Lock()
		shouldPanic = false
		mu.Unlock()
		okResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Recovered Key",
					"reason": "Verify server stays healthy",
				},
			},
		})
		okBytes, err := io.ReadAll(okResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(okBytes), "cred_recovered_1") {
			t.Fatalf("server did not recover cleanly after panic: %s", string(okBytes))
		}
	})
}

type vaultDeadlineRecordingSSEWriter struct {
	mu                     sync.Mutex
	header                 http.Header
	status                 int
	buf                    strings.Builder
	activeDeadline         time.Time
	deadlines              []time.Time
	flushes                int
	wroteWithoutDeadline   bool
	flushedWithoutDeadline bool
	uncleanedBetweenFrames bool
	frameClearedCh         chan int
}

func newVaultDeadlineRecordingSSEWriter() *vaultDeadlineRecordingSSEWriter {
	return &vaultDeadlineRecordingSSEWriter{
		header:         make(http.Header),
		frameClearedCh: make(chan int, 32),
	}
}

func (w *vaultDeadlineRecordingSSEWriter) Header() http.Header { return w.header }

func (w *vaultDeadlineRecordingSSEWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	w.status = statusCode
	w.mu.Unlock()
}

func (w *vaultDeadlineRecordingSSEWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	if !deadline.IsZero() && !w.activeDeadline.IsZero() {
		w.uncleanedBetweenFrames = true
	}
	w.activeDeadline = deadline
	w.deadlines = append(w.deadlines, deadline)
	clearedCount := 0
	if deadline.IsZero() && w.flushes > 0 {
		clearedCount = w.flushes
	}
	w.mu.Unlock()

	if clearedCount > 0 {
		select {
		case w.frameClearedCh <- clearedCount:
		default:
		}
	}
	return nil
}

func (w *vaultDeadlineRecordingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeDeadline.IsZero() {
		w.wroteWithoutDeadline = true
	}
	return w.buf.Write(p)
}

func (w *vaultDeadlineRecordingSSEWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeDeadline.IsZero() {
		w.flushedWithoutDeadline = true
	}
	w.flushes++
}

func TestVaultServeEventStreamClearsWriteDeadlineAfterEachFrameFlush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token json.RawMessage
	}{
		{name: "keepalive_comments", token: nil},
		{name: "progress_notifications", token: json.RawMessage(`"vprog-dl-1"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVaultDeadlineRecordingSSEWriter()
			release := make(chan struct{})
			done := make(chan struct{})

			go func() {
				defer close(done)
				serveEventStream(context.Background(), w, json.RawMessage("88"), tc.token, 15*time.Millisecond, func(callCtx context.Context) rpcResponse {
					select {
					case <-release:
					case <-callCtx.Done():
					}
					return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("88"), Result: map[string]any{"ok": true}}
				})
			}()

			// Wait for initial comment (frame 1) + at least 2 keepalive/progress ticks (frames 2 and 3)
			// to flush and clear their write deadlines back to time.Time{}.
			for wantFrame := 1; wantFrame <= 3; wantFrame++ {
				for {
					select {
					case got := <-w.frameClearedCh:
						if got >= wantFrame {
							goto nextFrame
						}
					case <-time.After(2 * time.Second):
						t.Fatalf("timed out waiting for frame %d write deadline clear", wantFrame)
					}
				}
			nextFrame:
			}

			close(release)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("serveEventStream did not finish")
			}

			w.mu.Lock()
			defer w.mu.Unlock()

			if w.wroteWithoutDeadline {
				t.Fatal("Write occurred while write deadline was zero")
			}
			if w.flushedWithoutDeadline {
				t.Fatal("Flush occurred while write deadline was zero")
			}
			if w.uncleanedBetweenFrames {
				t.Fatalf("write deadline was not cleared to zero between frames: %v", w.deadlines)
			}
			if !w.activeDeadline.IsZero() {
				t.Fatalf("final active write deadline = %v, want zero time.Time{}", w.activeDeadline)
			}
			if w.flushes < 4 {
				t.Fatalf("flushes = %d, want >= 4 (initial comment + >=2 ticks + terminal event)", w.flushes)
			}
			if len(w.deadlines) != 2*w.flushes {
				t.Fatalf("recorded %d SetWriteDeadline calls for %d flushes, want 2 per frame: %v", len(w.deadlines), w.flushes, w.deadlines)
			}
			for i := 0; i < w.flushes; i++ {
				armed, cleared := w.deadlines[2*i], w.deadlines[2*i+1]
				if armed.IsZero() {
					t.Fatalf("frame %d armed deadline was zero", i)
				}
				if !cleared.IsZero() {
					t.Fatalf("frame %d post-flush deadline = %v, want zero time.Time{}", i, cleared)
				}
			}
		})
	}
}

type vaultLockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *vaultLockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *vaultLockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func startVaultServerWithErrorLog(t *testing.T, backend Backend, opts Options) (*Server, *vaultLockedLogBuffer) {
	t.Helper()
	opts.InternalEnabled = true
	srv, err := Start(backend, opts)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	logBuf := &vaultLockedLogBuffer{}
	srv.mu.RLock()
	if srv.internal != nil && srv.internal.srv != nil {
		srv.internal.srv.ErrorLog = log.New(logBuf, "", 0)
	}
	srv.mu.RUnlock()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, logBuf
}

func TestVaultRequestEntryTransportsPanicRecoveryAndLogIsolation(t *testing.T) {
	const canarySecret = "sk_vault_LogIso_Canary_S3cr3t!+/=314159"

	store, err := vault.NewStore("", vault.NewMemoryKeyProvider())
	if err != nil {
		t.Fatalf("vault.NewStore: %v", err)
	}

	t.Run("success_across_sse_json_and_batch_never_leaks_canary_to_wire_or_error_log", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
		)
		srv, logBuf := startVaultServerWithErrorLog(t, store, Options{
			WorkspaceResolver: func(string) string { return "ws-logiso" },
			RequestEntryBroker: func(ctx context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
				mu.Lock()
				rel := releaseCh
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return VaultEntryRequestResult{}, ctx.Err()
					}
				}
				summary, err := store.Upsert(vault.CredentialInput{
					Name:   req.Name,
					Kind:   req.Kind,
					Scope:  req.Scope,
					EnvVar: req.EnvVar,
					Value:  canarySecret,
				})
				if err != nil {
					return VaultEntryRequestResult{}, err
				}
				return VaultEntryRequestResult{
					Approved:   true,
					Credential: &summary,
				}, nil
			},
		})
		srv.keepAlive = 5 * time.Millisecond

		endpoint, tok, err := srv.IssueThreadToken("t-logiso-ok")
		if err != nil {
			t.Fatal(err)
		}

		// 1. SSE with progressToken.
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		mu.Unlock()

		sseResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json, text/event-stream", map[string]any{
			"jsonrpc": "2.0",
			"id":      501,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Vault SSE Token Key",
					"reason": "Verify SSE log isolation",
					"envVar": "VAULT_SSE_TOKEN_KEY",
				},
				"_meta": map[string]any{"progressToken": "viso-1"},
			},
		})
		var (
			sseWire  strings.Builder
			progress int
			released bool
		)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			sseWire.WriteString(line)
			sseWire.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				assertNoVaultSecretLeak(t, "vault_sse_comment", line, canarySecret)
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"method":"notifications/progress"`) {
				assertNoVaultSecretLeak(t, "vault_sse_progress", data, canarySecret)
				progress++
				if !released && progress >= 2 {
					released = true
					close(rel)
				}
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if !strings.Contains(sseWire.String(), `"approved":true`) {
			t.Fatalf("expected approved SSE response:\n%s", sseWire.String())
		}
		assertNoVaultSecretLeak(t, "vault_sse_wire", sseWire.String(), canarySecret)

		// 2. Single JSON transport.
		mu.Lock()
		releaseCh = nil
		mu.Unlock()

		jsonResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", map[string]any{
			"jsonrpc": "2.0",
			"id":      502,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Vault JSON Key",
					"reason": "Verify JSON log isolation",
					"envVar": "VAULT_JSON_KEY",
				},
			},
		})
		jsonBytes, err := io.ReadAll(jsonResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(jsonBytes), `"approved":true`) {
			t.Fatalf("expected approved JSON response: %s", string(jsonBytes))
		}
		assertNoVaultSecretLeak(t, "vault_json_wire", string(jsonBytes), canarySecret)

		// 3. Batch JSON-RPC transport.
		batchResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", []any{
			map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"},
			map[string]any{
				"jsonrpc": "2.0",
				"id":      503,
				"method":  "tools/call",
				"params": map[string]any{
					"name": ToolVaultRequestEntry,
					"arguments": map[string]any{
						"kind":   "secret",
						"name":   "Vault Batch Key",
						"reason": "Verify batch log isolation",
						"envVar": "VAULT_BATCH_KEY",
					},
				},
			},
		})
		batchBytes, err := io.ReadAll(batchResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var batchItems []rpcResponse
		if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 2 {
			t.Fatalf("expected 2 batch responses (%v): %s", err, string(batchBytes))
		}
		if !strings.Contains(string(batchBytes), `"approved":true`) {
			t.Fatalf("expected approved batch response: %s", string(batchBytes))
		}
		assertNoVaultSecretLeak(t, "vault_batch_wire", string(batchBytes), canarySecret)
		assertNoVaultSecretLeak(t, "vault_success_error_log", logBuf.String(), canarySecret)
	})

	t.Run("broker_error_with_canary_never_leaks_across_sse_json_batch_or_error_log", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
		)
		srv, logBuf := startVaultServerWithErrorLog(t, &fakeBackend{}, Options{
			RequestEntryBroker: func(ctx context.Context, _ VaultEntryRequest) (VaultEntryRequestResult, error) {
				mu.Lock()
				rel := releaseCh
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return VaultEntryRequestResult{}, ctx.Err()
					}
				}
				return VaultEntryRequestResult{}, fmt.Errorf("vault encryption failed while holding %s", canarySecret)
			},
		})
		srv.keepAlive = 5 * time.Millisecond

		endpoint, tok, err := srv.IssueThreadToken("t-logiso-err")
		if err != nil {
			t.Fatal(err)
		}

		singleBody := map[string]any{
			"jsonrpc": "2.0",
			"id":      510,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Err Key",
					"reason": "Verify error log isolation",
				},
				"_meta": map[string]any{"progressToken": "viso-err-1"},
			},
		}

		// 1. SSE with progressToken.
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		mu.Unlock()

		sseResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json, text/event-stream", singleBody)
		var (
			sseWire  strings.Builder
			progress int
			released bool
		)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			sseWire.WriteString(line)
			sseWire.WriteByte('\n')
			if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"method":"notifications/progress"`) {
				progress++
				if !released && progress >= 2 {
					released = true
					close(rel)
				}
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE error stream: %v", err)
		}
		if !strings.Contains(sseWire.String(), `"isError":true`) || !strings.Contains(sseWire.String(), "vault entry request failed") {
			t.Fatalf("expected sanitized SSE error, got:\n%s", sseWire.String())
		}
		assertNoVaultSecretLeak(t, "vault_err_sse_wire", sseWire.String(), canarySecret)

		// 2. Single JSON transport.
		mu.Lock()
		releaseCh = nil
		mu.Unlock()

		jsonResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", singleBody)
		jsonBytes, err := io.ReadAll(jsonResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if jsonResp.StatusCode != http.StatusOK || !strings.Contains(string(jsonBytes), `"isError":true`) || !strings.Contains(string(jsonBytes), "vault entry request failed") {
			t.Fatalf("expected HTTP 200 sanitized JSON error, status=%d body=%s", jsonResp.StatusCode, string(jsonBytes))
		}
		assertNoVaultSecretLeak(t, "vault_err_json_wire", string(jsonBytes), canarySecret)

		// 3. Batch JSON-RPC transport.
		batchResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", []any{
			map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"},
			singleBody,
			map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"},
		})
		batchBytes, err := io.ReadAll(batchResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var batchItems []rpcResponse
		if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 3 {
			t.Fatalf("expected 3 batch responses (%v): %s", err, string(batchBytes))
		}
		if !strings.Contains(string(batchBytes), `"isError":true`) || !strings.Contains(string(batchBytes), "vault entry request failed") {
			t.Fatalf("expected sanitized batch error, got: %s", string(batchBytes))
		}
		assertNoVaultSecretLeak(t, "vault_err_batch_wire", string(batchBytes), canarySecret)
		assertNoVaultSecretLeak(t, "vault_err_server_error_log", logBuf.String(), canarySecret)
		if gotLog := logBuf.String(); gotLog != "" {
			t.Fatalf("unexpected server ErrorLog output: %s", gotLog)
		}
	})

	t.Run("broker_panic_with_canary_caught_across_sse_json_and_batch_with_clean_error_log", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
			panicMode = "string" // "string" | "error" | "off"
		)
		srv, logBuf := startVaultServerWithErrorLog(t, &fakeBackend{}, Options{
			RequestEntryBroker: func(ctx context.Context, req VaultEntryRequest) (VaultEntryRequestResult, error) {
				mu.Lock()
				rel := releaseCh
				mode := panicMode
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return VaultEntryRequestResult{}, ctx.Err()
					}
				}
				switch mode {
				case "string":
					panic("vault broker crash holding " + canarySecret)
				case "error":
					panic(fmt.Errorf("vault broker error panic holding %s", canarySecret))
				default:
					return VaultEntryRequestResult{
						Approved: true,
						Credential: &vault.CredentialSummary{
							ID:        "cred_after_all_panics",
							Name:      req.Name,
							Kind:      req.Kind,
							Scope:     req.Scope,
							HasSecret: true,
						},
					}, nil
				}
			},
		})
		srv.keepAlive = 5 * time.Millisecond

		endpoint, tok, err := srv.IssueThreadToken("t-logiso-panic")
		if err != nil {
			t.Fatal(err)
		}

		singleBody := map[string]any{
			"jsonrpc": "2.0",
			"id":      520,
			"method":  "tools/call",
			"params": map[string]any{
				"name": ToolVaultRequestEntry,
				"arguments": map[string]any{
					"kind":   "secret",
					"name":   "Panic Key",
					"reason": "Verify panic recovery across transports",
				},
				"_meta": map[string]any{"progressToken": "viso-panic-1"},
			},
		}
		batchBody := []any{
			map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"},
			singleBody,
			map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"},
		}

		for _, mode := range []string{"string", "error"} {
			// 1. SSE transport.
			rel := make(chan struct{})
			mu.Lock()
			panicMode = mode
			releaseCh = rel
			mu.Unlock()

			sseResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json, text/event-stream", singleBody)
			if sseResp.StatusCode != http.StatusOK {
				t.Fatalf("mode=%s SSE status = %d, want 200", mode, sseResp.StatusCode)
			}
			var (
				sseWire  strings.Builder
				progress int
				released bool
			)
			sc := bufio.NewScanner(sseResp.Body)
			for sc.Scan() {
				line := sc.Text()
				sseWire.WriteString(line)
				sseWire.WriteByte('\n')
				if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"method":"notifications/progress"`) {
					progress++
					if !released && progress >= 2 {
						released = true
						close(rel)
					}
				}
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("mode=%s scan SSE panic stream: %v", mode, err)
			}
			if !strings.Contains(sseWire.String(), `"isError":true`) || !strings.Contains(sseWire.String(), "vault entry request failed") {
				t.Fatalf("mode=%s expected safe generic SSE error, got:\n%s", mode, sseWire.String())
			}
			assertNoVaultSecretLeak(t, "vault_panic_sse_"+mode, sseWire.String(), canarySecret)

			// 2. Non-SSE single JSON transport.
			mu.Lock()
			releaseCh = nil
			mu.Unlock()

			jsonResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", singleBody)
			if jsonResp.StatusCode != http.StatusOK {
				t.Fatalf("mode=%s JSON status = %d, want 200", mode, jsonResp.StatusCode)
			}
			jsonBytes, err := io.ReadAll(jsonResp.Body)
			if err != nil {
				t.Fatalf("mode=%s read JSON body: %v", mode, err)
			}
			jsonWire := string(jsonBytes)
			if !strings.Contains(jsonWire, `"isError":true`) || !strings.Contains(jsonWire, "vault entry request failed") {
				t.Fatalf("mode=%s expected safe generic JSON error, got: %s", mode, jsonWire)
			}
			assertNoVaultSecretLeak(t, "vault_panic_json_"+mode, jsonWire, canarySecret)

			// 3. Batch JSON-RPC transport (both application/json and text/event-stream Accept).
			for _, accept := range []string{"application/json", "application/json, text/event-stream"} {
				batchResp := postVaultStreamReq(t, context.Background(), endpoint, tok, accept, batchBody)
				if batchResp.StatusCode != http.StatusOK {
					t.Fatalf("mode=%s accept=%q batch status = %d, want 200", mode, accept, batchResp.StatusCode)
				}
				batchBytes, err := io.ReadAll(batchResp.Body)
				if err != nil {
					t.Fatalf("mode=%s accept=%q read batch body: %v", mode, accept, err)
				}
				batchWire := string(batchBytes)
				var batchItems []rpcResponse
				if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 3 {
					t.Fatalf("mode=%s accept=%q expected 3 batch responses (%v): %s", mode, accept, err, batchWire)
				}
				if batchItems[0].Error != nil || batchItems[2].Error != nil {
					t.Fatalf("mode=%s accept=%q sibling batch items failed: %+v", mode, accept, batchItems)
				}
				if !strings.Contains(batchWire, `"isError":true`) || !strings.Contains(batchWire, "vault entry request failed") {
					t.Fatalf("mode=%s accept=%q expected safe generic batch error, got: %s", mode, accept, batchWire)
				}
				assertNoVaultSecretLeak(t, "vault_panic_batch_"+mode, batchWire, canarySecret)
			}
		}

		assertNoVaultSecretLeak(t, "vault_panic_server_error_log", logBuf.String(), canarySecret)
		if gotLog := logBuf.String(); gotLog != "" {
			t.Fatalf("expected empty http.Server.ErrorLog (no escaped net/http panic), got:\n%s", gotLog)
		}

		// Server remains healthy after panics across all transports.
		mu.Lock()
		panicMode = "off"
		releaseCh = nil
		mu.Unlock()
		okResp := postVaultStreamReq(t, context.Background(), endpoint, tok, "application/json", singleBody)
		okBytes, err := io.ReadAll(okResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(okBytes), "cred_after_all_panics") {
			t.Fatalf("server did not recover cleanly after panics: %s", string(okBytes))
		}
	})
}
