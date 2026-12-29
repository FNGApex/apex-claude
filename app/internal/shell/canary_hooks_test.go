package shell

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"apex/app/internal/browser"
)

type fakeJSExec struct {
	mu      sync.Mutex
	scripts []string
}

func (f *fakeJSExec) ExecJS(windowID, script string) error {
	f.mu.Lock()
	f.scripts = append(f.scripts, windowID+":"+script)
	f.mu.Unlock()
	return nil
}

func TestCanaryHooksAuthRESTAndExternalMCP(t *testing.T) {
	stateDir := t.TempDir()
	wsDir := t.TempDir()

	rec := &recorder{}
	stateStore := NewStateStore(stateDir)
	t.Cleanup(stateStore.Close)
	mcpStore := NewMCPStore(stateDir)
	reg := NewWorkspaceRegistry(rec)
	if err := reg.Seed(wsDir); err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{}
	winMgr := NewWindowManager(host, "ApexCode Canary")
	t.Cleanup(winMgr.Shutdown)
	appSvc := NewAppService(winMgr, wsDir)
	appSvc.SetStateStore(stateStore, reg, rec)
	appSvc.SetMCPStore(mcpStore)
	jsExec := &fakeJSExec{}

	hooks, err := StartCanaryHooks(CanaryHooksConfig{
		StateDir:   stateDir,
		AppService: appSvc,
		Workspaces: reg,
		JSExec:     jsExec,
	})
	if err != nil {
		t.Fatalf("StartCanaryHooks: %v", err)
	}
	t.Cleanup(hooks.Close)

	// 1. Manifest written with 0600 permissions and valid URL/token.
	manifestPath := filepath.Join(stateDir, CanaryHooksManifestFile)
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var mf CanaryHooksManifest
	if err := json.Unmarshal(rawManifest, &mf); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if mf.URL != hooks.URL() || mf.MCPURL != hooks.MCPURL() || mf.Token != hooks.Token() {
		t.Fatalf("manifest mismatch: %+v", mf)
	}

	// 2. Unauthorized request is rejected with 401.
	resp, err := http.Get(hooks.URL() + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /health status = %d, want 401", resp.StatusCode)
	}

	// 3. Authenticated /health and /state succeed.
	doAuth := func(method, urlStr, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, urlStr, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+hooks.Token())
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	rHealth := doAuth(http.MethodGet, hooks.URL()+"/health", "")
	defer rHealth.Body.Close()
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("/health status = %d", rHealth.StatusCode)
	}

	// 4. POST /action eval_js executes via JSExecutor.
	rEval := doAuth(http.MethodPost, hooks.URL()+"/action", `{"action":"eval_js","params":{"script":"document.title"}}`)
	defer rEval.Body.Close()
	if rEval.StatusCode != http.StatusOK {
		t.Fatalf("/action eval_js status = %d", rEval.StatusCode)
	}
	jsExec.mu.Lock()
	gotJS := append([]string(nil), jsExec.scripts...)
	jsExec.mu.Unlock()
	if len(gotJS) != 1 || gotJS[0] != "main:document.title" {
		t.Fatalf("ExecJS calls = %v", gotJS)
	}

	// 5. External MCP endpoint (/mcp) supports initialize, tools/list, and tools/call (canary_configure_settings).
	rList := doAuth(http.MethodPost, hooks.MCPURL(), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	defer rList.Body.Close()
	var listBuf bytes.Buffer
	_, _ = listBuf.ReadFrom(rList.Body)
	for _, tool := range []string{"canary_health", "canary_get_state", "canary_configure_settings", "canary_manage_window", "canary_eval_js"} {
		if !strings.Contains(listBuf.String(), `"`+tool+`"`) {
			t.Fatalf("canary /mcp tools/list missing %s: %s", tool, listBuf.String())
		}
	}

	rCall := doAuth(http.MethodPost, hooks.MCPURL(), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"canary_configure_settings","arguments":{"theme":"light-tui","fontSize":16}}}`)
	defer rCall.Body.Close()
	if rCall.StatusCode != http.StatusOK {
		t.Fatalf("canary /mcp tools/call status = %d", rCall.StatusCode)
	}
	if got := appSvc.GetUIState().Prefs; got.Theme != ThemeLightTUI || got.FontSize != 16 {
		t.Fatalf("settings not updated via canary MCP: %+v", got)
	}

	// 6. Close removes canary-hooks.json.
	hooks.Close()
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("manifest still exists after Close: %v", err)
	}
}

func TestCanaryHooksBrowserActions(t *testing.T) {
	stateDir := t.TempDir()
	em := &fakeEmitter{}
	driver := browser.NewMockEngineDriver()
	driver.RegisterPage(browser.MockPage{
		URL:   "https://canary-test.example.com/",
		Title: "Canary Test",
		Nodes: []browser.RawDOMNode{
			{BackendNodeID: 1, Tag: "button", Label: "Click Me", Visible: true, Interactive: true, Rect: browser.Rect{X: 20, Y: 20, Width: 100, Height: 30}},
		},
	})
	driver.RegisterPage(browser.MockPage{
		URL:          "https://canary-test.example.com/challenge",
		Title:        "Verify Human",
		HasTurnstile: true,
	})
	bm := newTestBrowserManager(t, stateDir, nil, driver, em)

	hooks, err := StartCanaryHooks(CanaryHooksConfig{
		StateDir: stateDir,
		Browser:  bm,
	})
	if err != nil {
		t.Fatalf("StartCanaryHooks: %v", err)
	}
	t.Cleanup(hooks.Close)

	postAction := func(action string, params map[string]any) map[string]any {
		t.Helper()
		payload := map[string]any{"action": action}
		if params != nil {
			payload["params"] = params
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, hooks.URL()+"/action", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+hooks.Token())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s response: %v", action, err)
		}
		if resp.StatusCode != http.StatusOK || out["ok"] != true {
			t.Fatalf("action %s failed (status=%d): %+v", action, resp.StatusCode, out)
		}
		return out
	}

	// /state includes browserTelemetry.
	req, _ := http.NewRequest(http.MethodGet, hooks.URL()+"/state", nil)
	req.Header.Set("Authorization", "Bearer "+hooks.Token())
	stateResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	_ = json.NewDecoder(stateResp.Body).Decode(&state)
	stateResp.Body.Close()
	if _, ok := state["browserTelemetry"]; !ok {
		t.Fatalf("/state missing browserTelemetry: %+v", state)
	}

	// browser_open (openPane=true emits EventBrowserOpen).
	openRes := postAction("browser_open", map[string]any{
		"url": "https://canary-test.example.com/", "profile": "ephemeral", "openPane": true,
	})
	tabID := openRes["result"].(map[string]any)["tabId"].(string)
	if tabID == "" {
		t.Fatalf("expected non-empty tabId: %+v", openRes)
	}
	if _, ok := em.last(EventBrowserOpen); !ok {
		t.Fatalf("expected %s event from browser_open hook", EventBrowserOpen)
	}

	// browser_set_mode -> human.
	modeRes := postAction("browser_set_mode", map[string]any{"tabId": tabID, "mode": "human"})
	if modeRes["result"].(map[string]any)["inputMode"] != "human" {
		t.Fatalf("unexpected browser_set_mode result: %+v", modeRes)
	}

	// browser_focus.
	postAction("browser_focus", map[string]any{"tabId": tabID, "visible": true})

	// browser_human_input.
	postAction("browser_human_input", map[string]any{
		"tabId": tabID, "kind": "click", "x": 50, "y": 35, "button": "left", "clickCount": 1,
	})

	// browser_navigate to challenge -> human_required, then browser_resume.
	navRes := postAction("browser_navigate", map[string]any{
		"tabId": tabID, "action": "goto", "url": "https://canary-test.example.com/challenge",
	})
	if navRes["result"].(map[string]any)["status"] != "human_required" {
		t.Fatalf("expected human_required on challenge, got %+v", navRes)
	}
	resumeRes := postAction("browser_resume", map[string]any{"tabId": tabID})
	if resumeRes["result"].(map[string]any)["state"] != "active" {
		t.Fatalf("expected active after browser_resume, got %+v", resumeRes)
	}

	// Trigger error log entry and query diagnostics hooks.
	driver.EmitEvent(browser.EngineEvent{
		Kind:  "console",
		TabID: tabID,
		Level: "error",
		Text:  "canary-hook-console-err",
	})
	bm.browser.RecordError(browser.ErrorLogEntry{
		Category: browser.ErrCatToolError,
		Severity: "error",
		Source:   "test",
		TabID:    tabID,
		Message:  "canary-hook-tool-err",
	})

	telRes := postAction("browser_telemetry", nil)
	agg := telRes["result"].(map[string]any)["aggregate"].(map[string]any)
	if agg["totalActions"].(float64) < 2 {
		t.Fatalf("expected totalActions >= 2, got %+v", agg)
	}
	errRes := postAction("browser_errors", map[string]any{"tabId": tabID, "limit": 20})
	if len(errRes["result"].([]any)) < 1 {
		t.Fatalf("expected >= 1 error log entry, got %+v", errRes)
	}
	expRes := postAction("browser_export_diagnostics", nil)
	if expRes["result"].(map[string]any)["telemetry"] == nil {
		t.Fatalf("expected telemetry in export: %+v", expRes)
	}

	postAction("browser_reset_telemetry", nil)
	telAfter := postAction("browser_telemetry", nil)
	if telAfter["result"].(map[string]any)["aggregate"].(map[string]any)["totalActions"].(float64) != 0 {
		t.Fatalf("expected totalActions=0 after reset: %+v", telAfter)
	}
	postAction("browser_clear_errors", nil)
	errAfter := postAction("browser_errors", map[string]any{"tabId": tabID, "limit": 20})
	if len(errAfter["result"].([]any)) != 0 {
		t.Fatalf("expected empty errors after clear: %+v", errAfter)
	}

	// browser_close.
	postAction("browser_close", map[string]any{"tabId": tabID})
	if got := bm.ListTabs(); len(got) != 0 {
		t.Fatalf("expected 0 open tabs after browser_close, got %+v", got)
	}
}

type fakeNativeInspectJSExec struct {
	fakeJSExec
	mu             sync.Mutex
	inspectedTabs  []string
	inputCalls     []string
	windowBoundsOp string
}

func (f *fakeNativeInspectJSExec) InspectOverlay(tabID string) (map[string]any, error) {
	f.mu.Lock()
	f.inspectedTabs = append(f.inspectedTabs, tabID)
	f.mu.Unlock()
	return map[string]any{
		"tabId":       tabID,
		"hostingMode": "native-subview",
		"overlay": map[string]any{
			"valid":   true,
			"visible": true,
			"bounds":  map[string]any{"x": 240, "y": 122, "width": 1040, "height": 652},
		},
	}, nil
}

func (f *fakeNativeInspectJSExec) TestNativeInput(windowID, tabID, kind string, x, y int, text string) (map[string]any, error) {
	f.mu.Lock()
	f.inputCalls = append(f.inputCalls, windowID+":"+tabID+":"+kind+":"+text)
	f.mu.Unlock()
	return map[string]any{
		"kind":            kind,
		"targetIsOverlay": false,
		"hitViewClass":    "RenderWidgetHostViewCocoa",
	}, nil
}

func (f *fakeNativeInspectJSExec) SetWindowBounds(windowID string, x, y, width, height int, hasPos bool) error {
	f.mu.Lock()
	f.windowBoundsOp = windowID
	f.mu.Unlock()
	return nil
}

func TestCanaryHooksOverlayInspectAndNativeInput(t *testing.T) {
	stateDir := t.TempDir()
	em := &fakeEmitter{}
	driver := browser.NewMockEngineDriver()
	bm := newTestBrowserManager(t, stateDir, nil, driver, em)
	nativeExec := &fakeNativeInspectJSExec{}

	hooks, err := StartCanaryHooks(CanaryHooksConfig{
		StateDir: stateDir,
		Browser:  bm,
		JSExec:   nativeExec,
	})
	if err != nil {
		t.Fatalf("StartCanaryHooks: %v", err)
	}
	t.Cleanup(hooks.Close)

	postAction := func(action string, params map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"action": action, "params": params})
		req, _ := http.NewRequest(http.MethodPost, hooks.URL()+"/action", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+hooks.Token())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || out["ok"] != true {
			t.Fatalf("action %s failed (status=%d): %+v", action, resp.StatusCode, out)
		}
		return out
	}

	inspectRes := postAction("browser_overlay_inspect", map[string]any{"tabId": "tab-42"})
	resMap := inspectRes["result"].(map[string]any)
	if resMap["tabId"] != "tab-42" || resMap["hostingMode"] != "native-subview" {
		t.Fatalf("unexpected browser_overlay_inspect result: %+v", resMap)
	}

	inputRes := postAction("browser_native_input", map[string]any{
		"windowId": "main", "tabId": "tab-42", "kind": "click", "x": 120, "y": 40,
	})
	if inputRes["result"].(map[string]any)["hitViewClass"] != "RenderWidgetHostViewCocoa" {
		t.Fatalf("unexpected browser_native_input result: %+v", inputRes)
	}

	postAction("window_set_bounds", map[string]any{
		"windowId": "main", "width": 1120, "height": 720, "hasPos": false,
	})

	nativeExec.mu.Lock()
	defer nativeExec.mu.Unlock()
	if len(nativeExec.inspectedTabs) != 1 || nativeExec.inspectedTabs[0] != "tab-42" {
		t.Fatalf("inspectedTabs = %v", nativeExec.inspectedTabs)
	}
	if len(nativeExec.inputCalls) != 1 || nativeExec.inputCalls[0] != "main:tab-42:click:" {
		t.Fatalf("inputCalls = %v", nativeExec.inputCalls)
	}
	if nativeExec.windowBoundsOp != "main" {
		t.Fatalf("windowBoundsOp = %q", nativeExec.windowBoundsOp)
	}
}
