package shell

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/browser"
	"apex/app/internal/browsermcp"
)

const (
	defaultLiveCanaryBin = "/Applications/ApexCode Canary.app/Contents/MacOS/apexcode-canary"
	liveSecretSentinel   = "CanaryE2ESecret!Value#99"
)

type mcpCallResp struct {
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Data     string `json:"data,omitempty"`
		MimeType string `json:"mimeType,omitempty"`
	} `json:"content"`
	StructuredContent any  `json:"structuredContent,omitempty"`
	IsError           bool `json:"isError,omitempty"`
}

func (r mcpCallResp) structMap() map[string]any {
	if m, ok := r.StructuredContent.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

type mcpRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func listMatchingPIDs(substr string) []int {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var pids []int
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.Contains(line, substr) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids
}

func listChildPIDs(parentPID int) []int {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	children := make(map[int][]int)
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil && pid > 0 {
			children[ppid] = append(children[ppid], pid)
		}
	}
	var result []int
	queue := []int{parentPID}
	seen := map[int]bool{parentPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur] {
			if !seen[ch] {
				seen[ch] = true
				result = append(result, ch)
				queue = append(queue, ch)
			}
		}
	}
	slices.Sort(result)
	return result
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run()
	return err == nil
}

func newCanaryFixtureServer() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><meta charset="utf-8"><title>Fixture Index</title>
<style>
  body { font-family: sans-serif; margin: 20px; }
  input, button { display: block; margin: 10px 0; padding: 6px 10px; }
  #far-btn { margin-top: 1400px; }
</style>
</head>
<body>
  <h1>Fixture Index</h1>
  <form id="test-form">
    <label for="name-input">Name Input</label>
    <input id="name-input" name="name" aria-label="Name Input" type="text" placeholder="Enter name" />
    <label for="secret-input">Password Secret</label>
    <input id="secret-input" name="password" aria-label="Password Secret" type="password" value="hidden-pass-123" />
    <button id="submit-btn" type="submit" aria-label="Submit Form">Submit Form</button>
  </form>
  <div id="form-out"></div>

  <button id="counter-btn" type="button" aria-label="Increment Counter">Increment Counter</button>
  <div id="counter-val">0</div>

  <button id="err-btn" type="button" aria-label="Trigger Error">Trigger Error</button>
  <button id="popup-btn" type="button" aria-label="Open Popup">Open Popup</button>
  <a id="page2-link" href="/page2.html">Go To Page 2</a>

  <button id="far-btn" type="button" aria-label="Far Offscreen Button">Far Offscreen Button</button>
  <div id="far-out"></div>

  <script>
    let count = 0;
    let lastTrusted = false;
    document.getElementById('test-form').addEventListener('submit', (e) => {
      e.preventDefault();
      document.getElementById('form-out').textContent = 'submitted:' + document.getElementById('name-input').value;
    });
    document.getElementById('counter-btn').addEventListener('click', (e) => {
      count += 1;
      lastTrusted = !!e.isTrusted;
      document.getElementById('counter-val').textContent = String(count);
      document.getElementById('counter-val').dataset.trusted = String(lastTrusted);
    });
    document.getElementById('err-btn').addEventListener('click', () => {
      console.error('fixture-console-error');
      setTimeout(() => { throw new Error('fixture-uncaught-error'); }, 0);
    });
    document.getElementById('popup-btn').addEventListener('click', () => {
      window.open('/page2.html', '_blank');
    });
    document.getElementById('far-btn').addEventListener('click', () => {
      document.getElementById('far-out').textContent = 'far-clicked';
    });
  </script>
</body>
</html>`)
	})
	mux.HandleFunc("/page2.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><meta charset="utf-8"><title>Fixture Page 2</title></head>
<body>
  <h1>Fixture Page 2</h1>
  <button id="p2-btn" type="button" aria-label="Page 2 Action">Page 2 Action</button>
  <div id="p2-out"></div>
  <a href="/index.html">Back Home</a>
  <script>
    document.getElementById('p2-btn').addEventListener('click', () => {
      document.getElementById('p2-out').textContent = 'p2-clicked';
    });
  </script>
</body>
</html>`)
	})
	mux.HandleFunc("/error500", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>500 Fixture Error</title></head><body><h1>500 Fixture Error</h1></body></html>`)
	})
	mux.HandleFunc("/challenge", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Challenge</title></head><body><div class="cf-turnstile"></div><h1>Verify you are human</h1></body></html>`)
	})
	return httptest.NewServer(mux)
}

type lockedBuf struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func findDOMRef(snap browser.SnapshotResult, wants ...string) string {
	for _, r := range snap.Refs {
		hay := strings.ToLower(strings.Join([]string{r.Name, r.Label, r.Placeholder}, " "))
		for _, w := range wants {
			if strings.Contains(hay, strings.ToLower(w)) {
				return r.Ref
			}
		}
	}
	return ""
}

func TestLiveCanaryAgenticBrowserE2E(t *testing.T) {
	if os.Getenv("APEXCODE_LIVE_CANARY_E2E") != "1" {
		t.Skip("set APEXCODE_LIVE_CANARY_E2E=1 to run live Canary browser E2E test")
	}

	canaryBin := strings.TrimSpace(os.Getenv("APEXCODE_CANARY_BIN"))
	if canaryBin == "" {
		canaryBin = defaultLiveCanaryBin
	}
	if _, err := os.Stat(canaryBin); err != nil {
		t.Fatalf("canary binary not found at %s: %v", canaryBin, err)
	}

	// STRICT ISOLATION: record active non-Canary /Applications/ApexCode.app PIDs before start.
	prodPIDsBefore := listMatchingPIDs("/Applications/ApexCode.app/Contents/MacOS/")

	fixtureSrv := newCanaryFixtureServer()
	defer fixtureSrv.Close()
	indexURL := fixtureSrv.URL + "/index.html"
	page2URL := fixtureSrv.URL + "/page2.html"
	err500URL := fixtureSrv.URL + "/error500"
	challengeURL := fixtureSrv.URL + "/challenge"

	stateDir := t.TempDir()
	wsDir := t.TempDir()
	extPort := freeLocalPort(t)
	extToken, err := browsermcp.GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	cfgRaw, err := json.MarshalIndent(browserMCPFile{
		Version: browserMCPFileVersion,
		Config: BrowserMCPConfig{
			InternalEnabled: false,
			ExternalEnabled: true,
			ExternalPort:    extPort,
			Engine:          "cef",
		},
		ExternalToken: extToken,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal browser_mcp.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, browserMCPConfigFileName), cfgRaw, 0o600); err != nil {
		t.Fatalf("write browser_mcp.json: %v", err)
	}

	// Build isolated env inheriting no APEXCODE_WORKSPACE.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "APEXCODE_WORKSPACE=") ||
			strings.HasPrefix(kv, "APEXCODE_STATE_DIR=") ||
			strings.HasPrefix(kv, "APEXCODE_VAULT_EPHEMERAL=") ||
			strings.HasPrefix(kv, "APEXCODE_CANARY_HOOKS=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"APEXCODE_STATE_DIR="+stateDir,
		"APEXCODE_WORKSPACE="+wsDir,
		"APEXCODE_VAULT_EPHEMERAL=1",
		"APEXCODE_CANARY_HOOKS=1",
	)

	cmd := exec.Command(canaryBin)
	cmd.Env = env
	var outMu sync.Mutex
	var outBuf bytes.Buffer
	safeOut := &lockedBuf{mu: &outMu, buf: &outBuf}
	cmd.Stdout = safeOut
	cmd.Stderr = safeOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("start canary: %v", err)
	}
	canaryPID := cmd.Process.Pid
	t.Logf("launched canary PID=%d stateDir=%s extPort=%d", canaryPID, stateDir, extPort)

	doneCh := make(chan error, 1)
	go func() { doneCh <- cmd.Wait() }()

	var mf CanaryHooksManifest
	quitSent := false
	shutdownCanary := func() {
		if quitSent {
			return
		}
		quitSent = true
		children := listChildPIDs(canaryPID)
		if mf.URL != "" && mf.Token != "" {
			req, err := http.NewRequest(http.MethodPost, mf.URL+"/action", strings.NewReader(`{"action":"quit"}`))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+mf.Token)
				req.Header.Set("Content-Type", "application/json")
				client := &http.Client{Timeout: 3 * time.Second}
				if resp, doErr := client.Do(req); doErr == nil {
					resp.Body.Close()
				}
			}
		}
		select {
		case <-doneCh:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-doneCh
		}
		for _, cpid := range children {
			if pidAlive(cpid) {
				_ = exec.Command("kill", "-9", strconv.Itoa(cpid)).Run()
			}
		}
		time.Sleep(200 * time.Millisecond)
		if pidAlive(canaryPID) {
			t.Errorf("canary PID %d still alive after cleanup", canaryPID)
		}
		for _, cpid := range children {
			if pidAlive(cpid) {
				t.Errorf("canary child PID %d still alive after cleanup", cpid)
			}
		}
		prodPIDsAfter := listMatchingPIDs("/Applications/ApexCode.app/Contents/MacOS/")
		if !slices.Equal(prodPIDsBefore, prodPIDsAfter) {
			t.Errorf("production /Applications/ApexCode.app PIDs changed! before=%v after=%v", prodPIDsBefore, prodPIDsAfter)
		}
		if t.Failed() {
			t.Logf("canary stdout/stderr:\n%s", safeOut.String())
		}
	}
	t.Cleanup(shutdownCanary)

	// Wait for canary-hooks.json and /health ready.
	mfPath := filepath.Join(stateDir, CanaryHooksManifestFile)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(mfPath)
		if err == nil {
			if json.Unmarshal(raw, &mf) == nil && mf.URL != "" && mf.Token != "" {
				req, _ := http.NewRequest(http.MethodGet, mf.URL+"/health", nil)
				req.Header.Set("Authorization", "Bearer "+mf.Token)
				client := &http.Client{Timeout: 2 * time.Second}
				resp, doErr := client.Do(req)
				if doErr == nil {
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						break
					}
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if mf.URL == "" || mf.Token == "" {
		t.Fatalf("canary-hooks.json not ready in time; output:\n%s", safeOut.String())
	}

	httpClient := &http.Client{Timeout: 30 * time.Second}
	extMCPURL := fmt.Sprintf("http://127.0.0.1:%d/mcp", extPort)

	postHook := func(action string, params map[string]any) map[string]any {
		t.Helper()
		body := map[string]any{"action": action}
		if params != nil {
			body["params"] = params
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal hook %s: %v", action, err)
		}
		req, _ := http.NewRequest(http.MethodPost, mf.URL+"/action", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+mf.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("hook %s request: %v", action, err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("hook %s decode %s: %v", action, string(out), err)
		}
		if resp.StatusCode != http.StatusOK || decoded["ok"] != true {
			t.Fatalf("hook %s failed status=%d body=%s", action, resp.StatusCode, string(out))
		}
		return decoded
	}

	var rpcSeq int
	mcpRPC := func(method string, params any) mcpRPCResp {
		t.Helper()
		rpcSeq++
		raw, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcSeq,
			"method":  method,
			"params":  params,
		})
		if err != nil {
			t.Fatalf("marshal rpc %s: %v", method, err)
		}
		req, _ := http.NewRequest(http.MethodPost, extMCPURL, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+extToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("mcp %s request: %v", method, err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mcp %s http status=%d body=%s", method, resp.StatusCode, string(out))
		}
		var env mcpRPCResp
		if err := json.Unmarshal(out, &env); err != nil {
			t.Fatalf("mcp %s decode %s: %v", method, string(out), err)
		}
		return env
	}

	callTool := func(name string, args map[string]any) mcpCallResp {
		t.Helper()
		env := mcpRPC("tools/call", map[string]any{"name": name, "arguments": args})
		if env.Error != nil {
			t.Fatalf("tool %s returned JSON-RPC error: %+v", name, env.Error)
		}
		var res mcpCallResp
		if err := json.Unmarshal(env.Result, &res); err != nil {
			t.Fatalf("tool %s decode result: %v (%s)", name, err, string(env.Result))
		}
		return res
	}

	evalString := func(tabID, expr string) string {
		t.Helper()
		res := callTool(browsermcp.ToolBrowserEval, map[string]any{"tabId": tabID, "expression": expr, "isolatedWorld": true})
		if res.IsError {
			t.Fatalf("eval %q error: %+v", expr, res)
		}
		if v, ok := res.structMap()["value"]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}

	snapshotOf := func(tabID string) browser.SnapshotResult {
		t.Helper()
		res := callTool(browsermcp.ToolBrowserSnapshot, map[string]any{"tabId": tabID, "mode": "interactive"})
		if res.IsError {
			t.Fatalf("snapshot error: %+v", res)
		}
		var snap browser.SnapshotResult
		if err := json.Unmarshal([]byte(res.Content[0].Text), &snap); err != nil {
			t.Fatalf("unmarshal snapshot: %v", err)
		}
		return snap
	}

	// Wait briefly for the shell WebView (MainShell.svelte) to mount & subscribe to browser:* events.
	time.Sleep(1500 * time.Millisecond)

	// ============================================================
	// PHASE 1: Agentic Mode E2E via external browsermcp listener
	// ============================================================
	initResp := mcpRPC("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	listResp := mcpRPC("tools/list", nil)
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	var listData struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]any `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &listData); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	foundClose := false
	for _, tool := range listData.Tools {
		if tool.Name == browsermcp.ToolBrowserClose {
			foundClose = true
		}
		if tool.Name == browsermcp.ToolBrowserFillLogin || tool.Name == browsermcp.ToolBrowserFillAuthCode {
			if _, hasURL := tool.InputSchema.Properties["url"]; hasURL {
				t.Fatalf("%s MUST NOT expose url property", tool.Name)
			}
		}
	}
	if !foundClose {
		t.Fatalf("tools/list missing %s", browsermcp.ToolBrowserClose)
	}

	// Open /index.html in embedded CEF.
	openRes := callTool(browsermcp.ToolBrowserOpen, map[string]any{"url": indexURL, "profile": "ephemeral", "openPane": true})
	if openRes.IsError {
		t.Fatalf("browser_open error: %+v", openRes)
	}
	tabID, _ := openRes.structMap()["tabId"].(string)
	if tabID == "" {
		t.Fatalf("browser_open missing tabId: %+v", openRes.StructuredContent)
	}
	if openRes.structMap()["embedded"] != true || openRes.structMap()["engine"] != "chromium-cef" {
		t.Fatalf("expected embedded chromium-cef tab, got %+v", openRes.StructuredContent)
	}

	// Wait for BrowserPane.svelte to mount and sync the native embedded CEF overlay visible.
	visDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(visDeadline) {
		if evalString(tabID, `document.visibilityState`) == "visible" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	snap := snapshotOf(tabID)
	nameRef := findDOMRef(snap, "name input")
	counterRef := findDOMRef(snap, "increment counter")
	farRef := findDOMRef(snap, "far offscreen button")
	errRef := findDOMRef(snap, "trigger error")
	if nameRef == "" || counterRef == "" || farRef == "" || errRef == "" {
		t.Fatalf("failed to resolve expected refs from snapshot: %+v", snap.Refs)
	}

	// browser_type into #name-input and verify DOM.
	typeRes := callTool(browsermcp.ToolBrowserType, map[string]any{
		"tabId": tabID, "ref": nameRef, "snapshotEpoch": snap.SnapshotEpoch, "text": "ApexAgent",
	})
	if typeRes.IsError {
		t.Fatalf("browser_type error: %+v", typeRes)
	}
	if got := evalString(tabID, `document.getElementById('name-input').value`); got != "ApexAgent" {
		t.Fatalf("name-input value = %q, want ApexAgent", got)
	}

	// browser_click #counter-btn.
	visBeforeClick := evalString(tabID, `document.visibilityState`)
	clickRes := callTool(browsermcp.ToolBrowserClick, map[string]any{
		"tabId": tabID, "ref": counterRef, "snapshotEpoch": snap.SnapshotEpoch,
	})
	if clickRes.IsError {
		t.Fatalf("browser_click counter error: %+v", clickRes)
	}
	if got := evalString(tabID, `document.getElementById('counter-val').textContent`); got != "1" {
		t.Fatalf("counter-val = %q, want 1 (visibility=%s)", got, visBeforeClick)
	}
	t.Logf("phase1 click succeeded (visibility=%s, isTrusted=%s)", visBeforeClick, evalString(tabID, `document.getElementById('counter-val').dataset.trusted`))

	// browser_click off-screen #far-btn (verifies post-scroll coordinate fix!).
	farClick := callTool(browsermcp.ToolBrowserClick, map[string]any{
		"tabId": tabID, "ref": farRef, "snapshotEpoch": snap.SnapshotEpoch,
	})
	if farClick.IsError {
		t.Fatalf("browser_click far-btn error: %+v", farClick)
	}
	if got := evalString(tabID, `document.getElementById('far-out').textContent`); got != "far-clicked" {
		t.Fatalf("far-out = %q, want far-clicked", got)
	}

	// Reset scroll to top, then browser_scroll down.
	_ = evalString(tabID, `window.scrollTo(0, 0); 'ok'`)
	scrollRes := callTool(browsermcp.ToolBrowserScroll, map[string]any{"tabId": tabID, "direction": "down", "amountPx": 500})
	if scrollRes.IsError {
		t.Fatalf("browser_scroll error: %+v", scrollRes)
	}
	if sy, _ := scrollRes.structMap()["scrollY"].(float64); sy <= 0 {
		t.Fatalf("expected scrollY > 0 after browser_scroll, got %+v", scrollRes.StructuredContent)
	}

	// browser_screenshot verifies valid PNG and password field masking.
	_ = evalString(tabID, `window.scrollTo(0, 0); 'ok'`)
	shotRes := callTool(browsermcp.ToolBrowserScreenshot, map[string]any{"tabId": tabID, "maskSecrets": false})
	if shotRes.IsError || len(shotRes.Content) < 2 || shotRes.Content[0].Type != "image" {
		t.Fatalf("browser_screenshot failed: %+v", shotRes)
	}
	pngBytes, err := base64.StdEncoding.DecodeString(shotRes.Content[0].Data)
	if err != nil {
		t.Fatalf("decode screenshot PNG: %v", err)
	}
	if _, err := png.Decode(bytes.NewReader(pngBytes)); err != nil {
		t.Fatalf("invalid screenshot PNG: %v", err)
	}
	if mr, _ := shotRes.structMap()["maskedRects"].(float64); mr < 1 {
		t.Fatalf("expected maskedRects >= 1 for password input, got %+v", shotRes.StructuredContent)
	}

	// Click #err-btn -> console error & browser_errors console category.
	snap = snapshotOf(tabID)
	errRef = findDOMRef(snap, "trigger error")
	if errClick := callTool(browsermcp.ToolBrowserClick, map[string]any{
		"tabId": tabID, "ref": errRef, "snapshotEpoch": snap.SnapshotEpoch,
	}); errClick.IsError {
		t.Fatalf("browser_click err-btn failed: %+v", errClick)
	}
	time.Sleep(400 * time.Millisecond)
	consoleRes := callTool(browsermcp.ToolBrowserConsole, map[string]any{"tabId": tabID, "level": "error"})
	if consoleRes.IsError || !strings.Contains(consoleRes.Content[0].Text, "fixture-console-error") {
		t.Fatalf("expected fixture-console-error in browser_console, got %+v", consoleRes)
	}

	// Navigation history: /page2.html -> back -> forward -> reload.
	navP2 := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": page2URL})
	if navP2.IsError || navP2.structMap()["title"] != "Fixture Page 2" {
		t.Fatalf("navigate page2 failed: %+v", navP2)
	}
	navBack := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "back"})
	if navBack.IsError || !strings.Contains(fmt.Sprint(navBack.structMap()["committedUrl"]), "/index.html") {
		t.Fatalf("navigate back failed: %+v", navBack)
	}
	navFwd := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "forward"})
	if navFwd.IsError || !strings.Contains(fmt.Sprint(navFwd.structMap()["committedUrl"]), "/page2.html") {
		t.Fatalf("navigate forward failed: %+v", navFwd)
	}
	navReload := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "reload"})
	if navReload.IsError || navReload.structMap()["title"] != "Fixture Page 2" {
		t.Fatalf("navigate reload failed: %+v", navReload)
	}

	// HTTP 500 error & recovery.
	nav500 := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": err500URL})
	if nav500.IsError {
		t.Fatalf("navigate error500 unexpected tool error: %+v", nav500)
	}
	if status, _ := nav500.structMap()["httpStatus"].(float64); int(status) != 500 {
		t.Fatalf("expected httpStatus=500, got %+v", nav500.StructuredContent)
	}
	navRecover := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": indexURL})
	if navRecover.IsError || navRecover.structMap()["title"] != "Fixture Index" {
		t.Fatalf("recovery navigate failed: %+v", navRecover)
	}

	// SSRF block -> policy_blocked recorded.
	ssrfRes := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": "http://169.254.169.254/latest/meta-data/"})
	if !ssrfRes.IsError {
		t.Fatalf("expected SSRF metadata navigation to be blocked, got %+v", ssrfRes)
	}

	// MCP tool error (missing snapshotEpoch) with secret sentinel in args -> JSON-RPC error & tool_error recorded without secret.
	badCall := mcpRPC("tools/call", map[string]any{
		"name": browsermcp.ToolBrowserClick,
		"arguments": map[string]any{
			"tabId": tabID, "ref": "@e1", "text": liveSecretSentinel,
		},
	})
	if badCall.Error == nil {
		t.Fatalf("expected JSON-RPC error for missing snapshotEpoch, got %+v", badCall)
	}

	// Anti-CAPTCHA human handoff.
	chalRes := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": challengeURL})
	if !chalRes.IsError || !strings.Contains(chalRes.Content[0].Text, `"status":"human_required"`) {
		t.Fatalf("expected human_required on challenge page, got %+v", chalRes)
	}
	blockedClick := callTool(browsermcp.ToolBrowserClick, map[string]any{"tabId": tabID, "ref": "@e1", "snapshotEpoch": 1})
	if !blockedClick.IsError {
		t.Fatalf("expected browser_click blocked while awaiting_human, got %+v", blockedClick)
	}
	postHook("browser_resume", map[string]any{"tabId": tabID})
	postResume := callTool(browsermcp.ToolBrowserNavigate, map[string]any{"tabId": tabID, "action": "goto", "url": indexURL})
	if postResume.IsError {
		t.Fatalf("expected recovery after browser_resume, got %+v", postResume)
	}

	// Close Phase 1 tab.
	closeRes := callTool(browsermcp.ToolBrowserClose, map[string]any{"tabId": tabID})
	if closeRes.IsError {
		t.Fatalf("browser_close failed: %+v", closeRes)
	}

	// ============================================================
	// PHASE 2: Human Mode + Multi-Tab + Diagnostics E2E
	// ============================================================
	openA := postHook("browser_open", map[string]any{"url": indexURL, "profile": "ephemeral", "openPane": true})
	tabA := openA["result"].(map[string]any)["tabId"].(string)
	openB := postHook("browser_open", map[string]any{"url": page2URL, "profile": "ephemeral", "openPane": true})
	tabB := openB["result"].(map[string]any)["tabId"].(string)
	if tabA == "" || tabB == "" || tabA == tabB {
		t.Fatalf("expected two distinct embedded tabs, got tabA=%q tabB=%q", tabA, tabB)
	}

	// Measure coordinates on tabA before toggling to human mode.
	rectJSON := evalString(tabA, `JSON.stringify((() => {
		window.scrollTo(0, 0);
		const c = document.getElementById('counter-btn').getBoundingClientRect();
		const n = document.getElementById('name-input').getBoundingClientRect();
		return {cx: c.left + c.width/2, cy: c.top + c.height/2, nx: n.left + n.width/2, ny: n.top + n.height/2};
	})())`)
	var rects struct {
		CX float64 `json:"cx"`
		CY float64 `json:"cy"`
		NX float64 `json:"nx"`
		NY float64 `json:"ny"`
	}
	if err := json.Unmarshal([]byte(rectJSON), &rects); err != nil {
		t.Fatalf("parse tabA rects %q: %v", rectJSON, err)
	}

	// Toggle tabA to human mode.
	modeRes := postHook("browser_set_mode", map[string]any{"tabId": tabA, "mode": "human"})
	if modeRes["result"].(map[string]any)["inputMode"] != "human" {
		t.Fatalf("expected tabA inputMode=human, got %+v", modeRes)
	}

	// Human-mode URL nav (goto, back, forward, reload) on tabA.
	postHook("browser_navigate", map[string]any{"tabId": tabA, "action": "goto", "url": page2URL})
	postHook("browser_navigate", map[string]any{"tabId": tabA, "action": "back"})
	postHook("browser_navigate", map[string]any{"tabId": tabA, "action": "forward"})
	postHook("browser_navigate", map[string]any{"tabId": tabA, "action": "reload"})
	postHook("browser_navigate", map[string]any{"tabId": tabA, "action": "back"})

	// Focus & direct CEF human input forwarding on /index.html.
	postHook("browser_focus", map[string]any{"tabId": tabA, "visible": true})
	time.Sleep(250 * time.Millisecond)
	visHuman := evalString(tabA, `document.visibilityState`)
	postHook("browser_human_input", map[string]any{"tabId": tabA, "kind": "click", "x": rects.CX, "y": rects.CY, "button": "left", "clickCount": 1})
	t.Logf("phase2 human click (visibility=%s, isTrusted=%s, val=%s)",
		visHuman,
		evalString(tabA, `document.getElementById('counter-val').dataset.trusted`),
		evalString(tabA, `document.getElementById('counter-val').textContent`),
	)
	postHook("browser_human_input", map[string]any{"tabId": tabA, "kind": "click", "x": rects.NX, "y": rects.NY, "button": "left", "clickCount": 1})
	postHook("browser_human_input", map[string]any{"tabId": tabA, "kind": "type", "text": "HumanTyped"})
	postHook("browser_human_input", map[string]any{"tabId": tabA, "kind": "wheel", "x": 100, "y": 100, "deltaY": 350})

	// Verify tabB remains alive and responsive concurrently!
	if got := evalString(tabB, `document.title`); got != "Fixture Page 2" {
		t.Fatalf("tabB title = %q, want Fixture Page 2", got)
	}

	// Round-trip switch tabA: human -> agent -> human -> agent.
	postHook("browser_set_mode", map[string]any{"tabId": tabA, "mode": "agent"})
	postHook("browser_set_mode", map[string]any{"tabId": tabA, "mode": "human"})
	postHook("browser_set_mode", map[string]any{"tabId": tabA, "mode": "agent"})

	// Verify human-mode DOM updates inside CEF survived!
	if got := evalString(tabA, `document.getElementById('counter-val').textContent`); got != "1" {
		t.Fatalf("counter-val after human click = %q, want 1", got)
	}
	if got := evalString(tabA, `document.getElementById('name-input').value`); got != "HumanTyped" {
		t.Fatalf("name-input value after human type = %q, want HumanTyped", got)
	}
	if got := evalString(tabA, `String(Math.round(window.scrollY))`); got == "0" || got == "" {
		t.Fatalf("scrollY after human wheel = %q, want > 0", got)
	}

	// Confirm agentic snapshot + click works cleanly on tabA after switching back.
	snapA := snapshotOf(tabA)
	btnA := findDOMRef(snapA, "increment counter")
	if btnA == "" {
		t.Fatalf("tabA missing counter button after mode round-trip: %+v", snapA.Refs)
	}
	if res := callTool(browsermcp.ToolBrowserClick, map[string]any{
		"tabId": tabA, "ref": btnA, "snapshotEpoch": snapA.SnapshotEpoch,
	}); res.IsError {
		t.Fatalf("tabA click after round-trip failed: %+v", res)
	}
	if got := evalString(tabA, `document.getElementById('counter-val').textContent`); got != "2" {
		t.Fatalf("expected counter-val=2 after human+agent clicks, got %q", got)
	}

	// Diagnostics hooks return valid populated data.
	telHook := postHook("browser_telemetry", nil)
	if telHook["result"] == nil {
		t.Fatalf("browser_telemetry returned nil: %+v", telHook)
	}
	errHook := postHook("browser_errors", map[string]any{"limit": 100})
	if len(errHook["result"].([]any)) == 0 {
		t.Fatalf("browser_errors returned empty list: %+v", errHook)
	}
	expHook := postHook("browser_export_diagnostics", nil)
	if expHook["result"].(map[string]any)["telemetry"] == nil {
		t.Fatalf("browser_export_diagnostics missing telemetry: %+v", expHook)
	}

	// Toggle the BrowserPane Diagnostics drawer in the live Canary shell UI to verify zero UI/CEF crashes.
	postHook("eval_js", map[string]any{
		"windowId": MainID,
		"script": `(() => {
			const btn = document.querySelector('[data-slot="browser-diag-toggle"]');
			if (btn) btn.click();
		})()`,
	})
	time.Sleep(250 * time.Millisecond)

	// Close both tabs and shut down Canary to flush telemetry.json & errors.jsonl.
	postHook("browser_close", map[string]any{"tabId": tabA})
	postHook("browser_close", map[string]any{"tabId": tabB})
	shutdownCanary()

	// ============================================================
	// PHASE 3: On-disk telemetry & error log verification
	// ============================================================
	telPath := filepath.Join(stateDir, "browser", "telemetry.json")
	errPath := filepath.Join(stateDir, "browser", "errors.jsonl")

	for _, p := range []string{telPath, errPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %o, want 0600", p, info.Mode().Perm())
		}
	}

	telRaw, err := os.ReadFile(telPath)
	if err != nil {
		t.Fatalf("read telemetry.json: %v", err)
	}
	errRaw, err := os.ReadFile(errPath)
	if err != nil {
		t.Fatalf("read errors.jsonl: %v", err)
	}

	// Zero leaked bearer token or secret sentinel.
	for _, secret := range []string{extToken, mf.Token, liveSecretSentinel} {
		if strings.Contains(string(telRaw), secret) {
			t.Fatalf("telemetry.json leaked secret %q", secret)
		}
		if strings.Contains(string(errRaw), secret) {
			t.Fatalf("errors.jsonl leaked secret %q", secret)
		}
	}

	var tel browser.TelemetrySnapshot
	if err := json.Unmarshal(telRaw, &tel); err != nil {
		t.Fatalf("unmarshal telemetry.json: %v", err)
	}
	if tel.Aggregate.ByMode[string(browser.TelemetryModeAgentic)].Actions.Total == 0 {
		t.Fatalf("expected non-zero agentic actions: %+v", tel.Aggregate.ByMode)
	}
	if tel.Aggregate.ByMode[string(browser.TelemetryModeHuman)].Actions.Total == 0 {
		t.Fatalf("expected non-zero human actions: %+v", tel.Aggregate.ByMode)
	}
	if tel.Aggregate.Latency.Count == 0 {
		t.Fatalf("expected non-zero latency sample count: %+v", tel.Aggregate.Latency)
	}
	if tel.Aggregate.ModeSwitches < 3 {
		t.Fatalf("expected modeSwitches >= 3, got %d", tel.Aggregate.ModeSwitches)
	}
	if tel.Aggregate.AwaitingHumanCount < 1 {
		t.Fatalf("expected awaitingHumanCount >= 1, got %d", tel.Aggregate.AwaitingHumanCount)
	}

	seenCats := map[browser.ErrorCategory]int{}
	sc := bufio.NewScanner(bytes.NewReader(errRaw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e browser.ErrorLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
		seenCats[e.Category]++
	}
	for _, wantCat := range []browser.ErrorCategory{
		browser.ErrCatConsole,
		browser.ErrCatLoad,
		browser.ErrCatPolicyBlocked,
		browser.ErrCatToolError,
	} {
		if seenCats[wantCat] == 0 {
			t.Fatalf("expected error category %q in errors.jsonl; seen=%v", wantCat, seenCats)
		}
	}
	t.Logf("LIVE CANARY E2E PASSED: totalActions=%d agenticActions=%d humanActions=%d modeSwitches=%d awaitingHuman=%d latency(count=%d p50=%dms avg=%.1fms last=%dms) errorsByCat=%v prodPIDsUnchanged=%v",
		tel.Aggregate.TotalActions,
		tel.Aggregate.ByMode[string(browser.TelemetryModeAgentic)].Actions.Total,
		tel.Aggregate.ByMode[string(browser.TelemetryModeHuman)].Actions.Total,
		tel.Aggregate.ModeSwitches,
		tel.Aggregate.AwaitingHumanCount,
		tel.Aggregate.Latency.Count,
		tel.Aggregate.Latency.P50Ms,
		tel.Aggregate.Latency.AvgMs,
		tel.Aggregate.Latency.LastMs,
		seenCats,
		prodPIDsBefore,
	)
}
