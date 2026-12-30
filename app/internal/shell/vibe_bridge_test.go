package shell

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/acp"
)

// vibeBridgeHandler records updates and answers every permission request with decide.
type vibeBridgeHandler struct {
	decide string // option id; "" cancels

	mu      sync.Mutex
	updates []acp.SessionUpdate
	asked   []acp.RequestPermissionRequest
	changed chan struct{}
}

func (h *vibeBridgeHandler) SessionUpdate(n acp.SessionNotification) {
	h.mu.Lock()
	h.updates = append(h.updates, n.Update)
	h.mu.Unlock()
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h *vibeBridgeHandler) RequestPermission(_ context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, req)
	if h.decide == "" {
		return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeCancelled}}, nil
	}
	return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeSelected, OptionID: h.decide}}, nil
}

func (h *vibeBridgeHandler) text(kind string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	for _, u := range h.updates {
		if u.Kind == kind && u.Chunk != nil {
			b.WriteString(u.Chunk.Text)
		}
	}
	return b.String()
}

func (h *vibeBridgeHandler) waitForText(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !strings.Contains(h.text(acp.UpdateAgentMessageChunk), want) {
		select {
		case <-h.changed:
		case <-deadline:
			t.Fatalf("no %q in the agent's text %q", want, h.text(acp.UpdateAgentMessageChunk))
		}
	}
}

type vibeBridge struct {
	*acp.Client
	h   *vibeBridgeHandler
	ctx context.Context
	cwd string
	log string
}

// startVibeBridge runs the real bridge script against the fake app server in testdata.
func startVibeBridge(t *testing.T, env ...string) *vibeBridge {
	t.Helper()
	node, err := acp.Resolve("node", acp.FallbackDirs())
	if err != nil {
		t.Skip("node not found")
	}
	fake, err := filepath.Abs(filepath.Join("testdata", "fake_vibe_app_server.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bridge := filepath.Join(dir, "vibe-app-server-acp.mjs")
	if err := os.WriteFile(bridge, vibeBridgeScript, 0o644); err != nil {
		t.Fatal(err)
	}
	b := &vibeBridge{cwd: t.TempDir(), log: filepath.Join(dir, "requests.log")}
	b.h = &vibeBridgeHandler{changed: make(chan struct{}, 1)}
	b.Client, err = acp.Start(acp.AgentConfig{
		ID:      "vibe",
		Command: node,
		Args:    []string{bridge, fake},
		Env:     append([]string{"FAKE_VIBE_LOG=" + b.log, "MISTRAL_API_KEY=k"}, env...),
	}, b.cwd, b.h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	b.ctx = ctx
	return b
}

func (b *vibeBridge) open(t *testing.T, servers ...acp.McpServer) *acp.NewSessionResponse {
	t.Helper()
	if _, err := b.Initialize(b.ctx, ClientInfo); err != nil {
		t.Fatal(err)
	}
	sess, err := b.NewSession(b.ctx, b.cwd, servers...)
	if err != nil {
		t.Fatal(err)
	}
	return &sess
}

func (b *vibeBridge) prompt(sid, text string) (acp.StopReason, error) {
	return b.Prompt(b.ctx, sid, []acp.ContentBlock{acp.TextBlock(text)})
}

// requests returns the parameters of every logged app server request with that method.
func (b *vibeBridge) requests(t *testing.T, method string) []map[string]any {
	t.Helper()
	f, err := os.Open(b.log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		if req.Method == method {
			out = append(out, req.Params)
		}
	}
	return out
}

func TestVibeBridgeSessionSettings(t *testing.T) {
	b := startVibeBridge(t)
	init, err := b.Initialize(b.ctx, ClientInfo)
	if err != nil {
		t.Fatal(err)
	}
	if init.AgentInfo == nil || init.AgentInfo.Version != "3.2.9" {
		t.Errorf("agent info = %+v, want the version of Vibe", init.AgentInfo)
	}
	if init.SteerMethod() != acp.MethodSessionSteering || !init.SupportsLoadSession() || !init.SupportsHTTPMCP() ||
		init.SupportsSSEMCP() || !init.SupportsSessionClose() || !init.SupportsImagePrompt() {
		t.Errorf("capabilities = %s", init.AgentCapabilities)
	}
	if err := os.WriteFile(filepath.Join(b.cwd, "AGENTS.md"), []byte("PROJECT-RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, err := b.NewSession(b.ctx, b.cwd, acp.McpServer{
		Type: "http", Name: "apexcode", URL: "http://127.0.0.1:1/mcp", Headers: []acp.HTTPHeader{{Name: "Authorization", Value: "Bearer x"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	merged := mergeConfigOptionModels(sess.Models, sess.ConfigOptions)
	var ids []string
	for _, m := range merged.AvailableModels {
		ids = append(ids, m.ModelID)
	}
	if !slices.Contains(ids, "mistral-large-4-0:low") || slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, "locked") }) {
		t.Errorf("models = %v, want efforts per model and no model that needs another plan", ids)
	}
	if got := selectBypassMode(sess.Modes); got != "auto-approve" {
		t.Errorf("bypass mode = %q, want auto-approve", got)
	}
	if err := b.SetMode(b.ctx, sess.SessionID, "auto-approve"); err != nil {
		t.Fatal(err)
	}
	next, err := b.SetConfigOption(b.ctx, sess.SessionID, "thought_level", "low")
	if err != nil {
		t.Fatal(err)
	}
	if opt := findConfigOption(next, "thought_level"); opt == nil || opt.CurrentValue != "low" {
		t.Errorf("effort option = %+v, want low", opt)
	}
	if opt := findConfigOption(next, "mode"); opt == nil || opt.CurrentValue != "auto-approve" {
		t.Errorf("mode option = %+v, want auto-approve", opt)
	}

	initReqs := b.requests(t, "initialize")
	if len(initReqs) != 1 {
		t.Fatalf("initialize = %v", initReqs)
	}
	clientInfo, _ := initReqs[0]["clientInfo"].(map[string]any)
	if clientInfo["entrypoint"] != "acp" {
		t.Errorf("initialize clientInfo = %v, want entrypoint=acp", clientInfo)
	}

	start := b.requests(t, "session/start")
	if len(start) != 1 || start[0]["sessionOnly"] != true {
		t.Fatalf("session/start = %v", start)
	}
	cfg := start[0]["agentConfig"].(map[string]any)
	if got := fmt.Sprint(cfg["disabledTools"]); got != "[ask_user_question cron]" {
		t.Errorf("disabled tools = %s", got)
	}
	if got := fmt.Sprint(cfg["mcpServers"]); !strings.Contains(got, "Authorization:Bearer x") || !strings.Contains(got, "transport:streamable-http") {
		t.Errorf("mcp servers = %s", got)
	}
	if _, set := cfg["trustWorkspace"]; set {
		t.Error("the bridge must leave workspace trust to the user")
	}
	if got := fmt.Sprint(b.requests(t, "session/context/inject")); !strings.Contains(got, "PROJECT-RULE") {
		t.Errorf("injected context = %s, want the project's AGENTS.md", got)
	}
	for _, w := range b.requests(t, "config/model/write") {
		if w["sessionOnly"] != true {
			t.Errorf("model write %v would change the user's defaults", w)
		}
	}
}

func TestVibeBridgeTrustedWorkspaceLoadsItsOwnInstructions(t *testing.T) {
	b := startVibeBridge(t, "FAKE_VIBE_TRUST=trusted")
	if err := os.WriteFile(filepath.Join(b.cwd, "AGENTS.md"), []byte("PROJECT-RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.open(t)
	if got := b.requests(t, "session/context/inject"); len(got) != 0 {
		t.Errorf("AGENTS.md was added twice: %v", got)
	}
	start := b.requests(t, "session/start")[0]["agentConfig"].(map[string]any)
	if got := fmt.Sprint(start["disabledTools"]); got != "[ask_user_question]" {
		t.Errorf("disabled tools without the apexcode MCP server = %s", got)
	}
}

func TestVibeBridgeStreamsTextAndUsage(t *testing.T) {
	b := startVibeBridge(t)
	sess := b.open(t)
	if stop, err := b.prompt(sess.SessionID, "hello"); err != nil || stop != acp.StopEndTurn {
		t.Fatalf("prompt = %v, %v", stop, err)
	}
	if got := b.h.text(acp.UpdateAgentMessageChunk); got != "Hello" {
		t.Errorf("text = %q, want Hello", got)
	}
	if got := b.h.text(acp.UpdateAgentThoughtChunk); got != "hm" {
		t.Errorf("thought = %q, want hm", got)
	}
	var usage *acp.UsageUpdate
	for _, u := range b.h.updates {
		if u.Usage != nil {
			usage = u.Usage
		}
	}
	if usage == nil || usage.Used != 1000 || usage.Size != 400000 || usage.Cost == nil || fmt.Sprintf("%.6f", usage.Cost.Amount) != "0.000700" {
		t.Errorf("usage = %+v", usage)
	}
}

func TestVibeBridgeApprovals(t *testing.T) {
	for _, tc := range []struct {
		decide, sent, status string
		stop                 acp.StopReason
	}{
		{"approve", "approve", "completed", acp.StopEndTurn},
		{"approve_for_session", "approve_for_session", "completed", acp.StopEndTurn},
		{"deny", "deny", "failed", acp.StopEndTurn},
		{"", "cancel_turn", "in_progress", acp.StopCancelled},
	} {
		t.Run(tc.sent, func(t *testing.T) {
			b := startVibeBridge(t)
			b.h.decide = tc.decide
			sess := b.open(t)
			if stop, err := b.prompt(sess.SessionID, "write"); err != nil || stop != tc.stop {
				t.Fatalf("prompt = %v, %v; want %v", stop, err, tc.stop)
			}
			if len(b.h.asked) != 1 {
				t.Fatalf("asked %d times", len(b.h.asked))
			}
			asked := b.h.asked[0]
			if asked.ToolCall.ToolCallID != "effect-1" || len(asked.Options) != 3 ||
				asked.ToolCall.Content == nil || (*asked.ToolCall.Content)[0].NewText != "hi" {
				t.Errorf("permission request = %+v", asked)
			}
			if got := fmt.Sprint(b.requests(t, "callback/result")); !strings.Contains(got, "decision:map[type:"+tc.sent+"]") {
				t.Errorf("answer = %s, want %s", got, tc.sent)
			}
			var status string
			for _, u := range b.h.updates {
				if u.ToolCall != nil && u.ToolCall.Status != nil {
					status = *u.ToolCall.Status
				}
			}
			if status != tc.status {
				t.Errorf("tool status = %q, want %q", status, tc.status)
			}
		})
	}
}

func TestVibeBridgeApprovalOptions(t *testing.T) {
	const every = `"choices":["approve_permanently","deny","approve_for_session","cancel_turn","approve"]`
	for name, tc := range map[string]struct {
		approval, options, auto string
		outside                 bool // the answer must confirm the outside path
	}{
		// Automatic approval must not make a grant that outlives the session.
		"permanent listed first": {`{` + every + `}`, "approve approve_for_session approve_permanently deny", "approve_for_session", false},
		"permanent only":         {`{"choices":["approve_permanently","approve","deny"]}`, "approve deny", "approve", false},
		// Vibe refuses any lasting grant for a path outside the workspace.
		"outside":              {`{` + every + `,"outsideDefaultScope":true,"resolvedPath":"/etc/x"}`, "approve deny", "approve", true},
		"outside without path": {`{` + every + `,"outsideDefaultScope":true}`, "deny", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := startVibeBridge(t, "FAKE_VIBE_APPROVAL="+tc.approval)
			b.h.decide = firstNonEmpty(tc.auto, "deny")
			sess := b.open(t)
			if _, err := b.prompt(sess.SessionID, "write"); err != nil {
				t.Fatal(err)
			}
			b.h.mu.Lock()
			opts := b.h.asked[0].Options
			b.h.mu.Unlock()
			var ids []string
			for _, o := range opts {
				ids = append(ids, o.OptionID)
				if wantPath := tc.outside && o.OptionID == "approve"; strings.Contains(o.Name, "/etc/x") != wantPath {
					t.Errorf("option %s is named %q", o.OptionID, o.Name)
				}
			}
			if got := strings.Join(ids, " "); got != tc.options {
				t.Errorf("options = %q, want %q", got, tc.options)
			}
			if auto, _ := pickAllowOption(opts); auto != tc.auto {
				t.Errorf("auto-approve picks %q, want %q", auto, tc.auto)
			}
			decision := b.requests(t, "callback/result")[0]["result"].(map[string]any)["output"].(map[string]any)["decision"].(map[string]any)
			if decision["type"] != b.h.decide || (decision["allowOutsideDefaultScope"] == true) != tc.outside {
				t.Errorf("decision = %v", decision)
			}
		})
	}
}

func TestVibeBridgeSteersTheRunningTurn(t *testing.T) {
	b := startVibeBridge(t)
	sess := b.open(t)
	steer := func() error {
		return b.Steer(b.ctx, sess.SessionID, acp.MethodSessionSteering, []acp.ContentBlock{acp.TextBlock("faster")})
	}
	if err := steer(); err == nil {
		t.Error("steering without a running turn must fail, so that ApexCode sends a prompt instead")
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.prompt(sess.SessionID, "slow")
		done <- err
	}()
	b.h.waitForText(t, "tick")
	if err := steer(); err != nil {
		t.Fatalf("steer: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := b.h.text(acp.UpdateAgentMessageChunk); got != "tick\n\nsteered: faster" {
		t.Errorf("text = %q", got)
	}
	if got := len(b.requests(t, "turn/start")); got != 1 {
		t.Errorf("%d turns, want the message in the running one", got)
	}
}

func TestVibeBridgeCancelAndErrors(t *testing.T) {
	b := startVibeBridge(t)
	sess := b.open(t)
	type result struct {
		stop acp.StopReason
		err  error
	}
	done := make(chan result, 1)
	go func() {
		stop, err := b.prompt(sess.SessionID, "slow")
		done <- result{stop, err}
	}()
	b.h.waitForText(t, "tick")
	if err := b.Cancel(sess.SessionID); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.stop != acp.StopCancelled {
		t.Fatalf("cancelled prompt = %+v", r)
	}
	if stop, err := b.prompt(sess.SessionID, "hello"); err != nil || stop != acp.StopEndTurn {
		t.Fatalf("prompt after a cancel = %v, %v", stop, err)
	}
	if _, err := b.prompt(sess.SessionID, "fail"); err == nil || !strings.Contains(err.Error(), "included usage is used up") {
		t.Errorf("failed turn = %v, want Vibe's message", err)
	}
	if _, err := b.prompt(sess.SessionID, "crash"); err == nil {
		t.Error("a prompt must fail when the app server dies")
	}
	select {
	case <-b.Done():
	case <-time.After(20 * time.Second):
		t.Error("the bridge must exit with its app server, so that ApexCode can recover the session")
	}
}

func TestVibeBridgeResume(t *testing.T) {
	b := startVibeBridge(t)
	if _, err := b.Initialize(b.ctx, ClientInfo); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LoadSession(b.ctx, "11111111-1111-4111-8111-111111111111", b.cwd); err == nil {
		t.Error("loading an unknown session must fail")
	}
	const sid = "0e12963d-844e-813a-29c1-b979978a8fe1"
	loaded, err := b.LoadSession(b.ctx, sid, b.cwd)
	if err != nil || loaded.SessionID != sid {
		t.Fatalf("load = %+v, %v", loaded, err)
	}
	// The earlier usage must be known before the first turn, or it would be counted again.
	if len(b.h.updates) != 1 || b.h.updates[0].Usage == nil || b.h.updates[0].Usage.Used != 5000 {
		t.Errorf("updates before the answer = %+v, want the earlier usage", b.h.updates)
	}
	if stop, err := b.prompt(sid, "hello"); err != nil || stop != acp.StopEndTurn {
		t.Errorf("prompt = %v, %v", stop, err)
	}
}

// The account/read answers follow the schema of Vibe 3.2.9; no real signed-in account was available to record one.
func TestVibeBridgeAccountLimits(t *testing.T) {
	const budget = `"budget":{"usagePercentage":40,"resetAt":"2099-01-01T00:00:00Z","paygEnabled":false,"windows":[{"name":"week","usagePercentage":75,"resetsAt":null}]}`
	limits := func(t *testing.T, env ...string) []acp.AccountLimit {
		b := startVibeBridge(t, env...)
		sess := b.open(t)
		if _, err := b.prompt(sess.SessionID, "hello"); err != nil {
			t.Fatal(err)
		}
		// The limits that followed the first turn, if any, arrive before the second one ends.
		if _, err := b.prompt(sess.SessionID, "hello"); err != nil {
			t.Fatal(err)
		}
		b.h.mu.Lock()
		defer b.h.mu.Unlock()
		for _, u := range b.h.updates {
			if u.Kind == acp.UpdateAccountLimits {
				return u.AccountLimits
			}
		}
		return nil
	}

	got := limits(t, `FAKE_VIBE_ACCOUNT={"status":"ready",`+budget+`}`)
	want := []acp.AccountLimit{{Name: "month", UsedPercent: 40, ResetsAt: "2099-01-01T00:00:00Z"}, {Name: "week", UsedPercent: 75}}
	if !slices.Equal(got, want) {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
	for name, env := range map[string][]string{
		"no allowance":      {`FAKE_VIBE_ACCOUNT={"status":"ready"}`},
		"unavailable":       {`FAKE_VIBE_ACCOUNT={"status":"unavailable"}`},
		"key of an account": {`FAKE_VIBE_ACCOUNT={"status":"ready","apiKey":{"preview":"x","scope":"vibe"},` + budget + `}`},
		"saved key":         {`FAKE_VIBE_ACCOUNT={"status":"ready",` + budget + `}`, "VIBE_AUTH_MECHANISM=api_key"},
	} {
		if got := limits(t, env...); got != nil {
			t.Errorf("%s: limits = %+v, want none", name, got)
		}
	}

	svc := NewUsageService(t.TempDir(), nil, nil)
	svc.RecordAccountLimits("vibe", "work", append(got, acp.AccountLimit{Name: "day", UsedPercent: 100}))
	accounts := svc.GetUsageSnapshot().Accounts
	if len(accounts) != 1 || len(accounts[0].Windows) != 2 || accounts[0].Headroom != 0.25 {
		t.Fatalf("accounts = %+v, want the month and week windows", accounts)
	}
	if w := accounts[0].Windows; w[0].Name != "month" || w[1].Name != "7d" || w[1].Utilization != 0.75 {
		t.Errorf("windows = %+v", w)
	}

	t.Run("percent scaling", func(t *testing.T) {
		for _, tc := range []struct {
			usedPct     float64
			wantUtil    float64
			wantLeftPct float64
		}{
			{0.000285, 0.00000285, 100},
			{1, 0.01, 99},
			{1.5, 0.015, 99},
			{100, 1.0, 0},
		} {
			t.Run(fmt.Sprintf("%v", tc.usedPct), func(t *testing.T) {
				raw := fmt.Sprintf(`FAKE_VIBE_ACCOUNT={"status":"ready","budget":{"usagePercentage":%g,"resetAt":"2099-01-01T00:00:00Z","paygEnabled":false,"windows":[]}}`, tc.usedPct)
				got := limits(t, raw)
				want := []acp.AccountLimit{{Name: "month", UsedPercent: tc.usedPct, ResetsAt: "2099-01-01T00:00:00Z"}}
				if !slices.Equal(got, want) {
					t.Fatalf("limits = %+v, want %+v", got, want)
				}
				svc := NewUsageService(t.TempDir(), nil, nil)
				svc.RecordAccountLimits("vibe", "work", got)
				accounts := svc.GetUsageSnapshot().Accounts
				if len(accounts) != 1 || len(accounts[0].Windows) != 1 {
					t.Fatalf("accounts = %+v, want one month window", accounts)
				}
				w := accounts[0].Windows[0]
				if w.Name != "month" {
					t.Errorf("window name = %q, want month", w.Name)
				}
				if math.Abs(w.Utilization-tc.wantUtil) > 1e-12 {
					t.Errorf("utilization = %.12g, want %.12g", w.Utilization, tc.wantUtil)
				}
				if wantHeadroom := 1 - w.Utilization; math.Abs(accounts[0].Headroom-wantHeadroom) > 1e-12 {
					t.Errorf("headroom = %.12g, want %.12g", accounts[0].Headroom, wantHeadroom)
				}
				if leftPct := math.Round(accounts[0].Headroom * 100); leftPct != tc.wantLeftPct {
					t.Errorf("remaining pct = %v, want %v", leftPct, tc.wantLeftPct)
				}
			})
		}
	})
}

func TestVibeBridgeStartErrors(t *testing.T) {
	b := startVibeBridge(t, "FAKE_VIBE_PROTOCOL=2")
	if _, err := b.Initialize(b.ctx, ClientInfo); err == nil ||
		!strings.Contains(err.Error(), "Vibe 3.2.9 uses app-server protocol 2") || !strings.Contains(err.Error(), "only protocol 1") {
		t.Errorf("initialize with an unknown protocol = %v", err)
	}
	b = startVibeBridge(t, "MISTRAL_API_KEY=")
	if _, err := b.Initialize(b.ctx, ClientInfo); err != nil {
		t.Fatal(err)
	}
	if _, err := b.NewSession(b.ctx, b.cwd); !isAuthRequiredError(err) {
		t.Errorf("session without a key = %v, want an authentication error", err)
	}
}
