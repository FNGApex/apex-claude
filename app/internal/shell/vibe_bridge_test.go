package shell

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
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
		ID:             "vibe",
		Command:        node,
		Args:           []string{bridge, fake},
		Env:            append([]string{"FAKE_VIBE_LOG=" + b.log, "MISTRAL_API_KEY=k"}, env...),
		OwnProcessTree: true,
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

type vibeEventRecorder struct {
	mu     sync.Mutex
	events []struct {
		name string
		data any
	}
}

func (r *vibeEventRecorder) Emit(event string, data any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, struct {
		name string
		data any
	}{name: event, data: data})
}

func (r *vibeEventRecorder) marshaled(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, ev := range r.events {
		if ev.name != name {
			continue
		}
		raw, _ := json.Marshal(ev.data)
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestVibeBridgeProbeErrorSanitization(t *testing.T) {
	node, err := acp.Resolve("node", acp.FallbackDirs())
	if err != nil {
		t.Skip("node not found")
	}
	fake, err := filepath.Abs(filepath.Join("testdata", "fake_vibe_app_server.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	const sentinel = "SENTINEL_SECRET_SK_98765_INTERNAL_URL"
	cases := []struct {
		name         string
		sentinel     string
		env          []string
		wantAuth     bool
		wantContains string
	}{
		{
			name: "initialize rpc error",
			env: []string{
				fmt.Sprintf(`FAKE_VIBE_INIT_ERROR={"code":"internal","message":"bad %s","data":{"message":"detail %s","reason":"reason %s"}}`, sentinel, sentinel, sentinel),
			},
			wantContains: "vibe-app-server request failed",
		},
		{
			name: "session start rpc error",
			env: []string{
				fmt.Sprintf(`FAKE_VIBE_START_ERROR={"code":"internal","message":"bad %s","data":{"message":"detail %s","reason":"reason %s"}}`, sentinel, sentinel, sentinel),
			},
			wantContains: "vibe-app-server request failed",
		},
		{
			name: "initialize stderr crash",
			env: []string{
				"FAKE_VIBE_FAIL_IN=initialize",
				"FAKE_VIBE_STDERR_AND_EXIT=traceback token=" + sentinel + " https://secret.example/" + sentinel,
			},
		},
		{
			name: "session start stderr crash",
			env: []string{
				"FAKE_VIBE_FAIL_IN=session/start",
				"FAKE_VIBE_STDERR_AND_EXIT=traceback token=" + sentinel + " https://secret.example/" + sentinel,
			},
		},
		{
			name: "auth error with sentinel",
			env: []string{
				fmt.Sprintf(`FAKE_VIBE_START_ERROR={"code":"unauthorized","message":"invalid key %s","data":{"reason":"%s"}}`, sentinel, sentinel),
			},
			wantAuth:     true,
			wantContains: "Mistral Vibe authentication required",
		},
		{
			name: "protocol mismatch sanitizes version and protocol",
			env: []string{
				"FAKE_VIBE_VERSION=3.2.9 " + sentinel,
				"FAKE_VIBE_PROTOCOL=" + sentinel,
			},
			wantContains: "Vibe unknown uses app-server protocol unknown",
		},
		{
			name:     "protocol mismatch sanitizes short token sentinel",
			sentinel: "secret-state",
			env: []string{
				"FAKE_VIBE_VERSION=secret-state",
				"FAKE_VIBE_PROTOCOL=secret-state",
			},
			wantContains: "Vibe unknown uses app-server protocol unknown",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tcSentinel := firstNonEmpty(tc.sentinel, sentinel)
			// Use a single token with no spaces so acp.withOverride's strings.Fields keeps it intact (e.g. Program Files).
			t.Setenv(acp.OverrideEnv("vibe"), filepath.Base(node))
			stateDir := t.TempDir()
			bridge := filepath.Join(stateDir, "vibe-app-server-acp.mjs")
			if err := os.WriteFile(bridge, vibeBridgeScript, 0o644); err != nil {
				t.Fatal(err)
			}
			emitter := &vibeEventRecorder{}
			mgr := NewHarnessManager(stateDir, emitter)
			mgr.accounts = []persistedAccount{{ID: "acc-1", Harness: "vibe", Label: "Work"}}
			if _, rErr := mgr.ResolveLaunch("vibe", "acc-1"); rErr != nil {
				t.Fatalf("ResolveLaunch failed: %v", rErr)
			}
			// DiscoverModels runs defaultProbeProviderModels against the real bridge + fake server.
			cfg := acp.AgentConfig{
				ID:      "vibe",
				Command: node,
				Args:    []string{bridge, fake},
				Env:     append([]string{"MISTRAL_API_KEY=k"}, tc.env...),
			}
			var probeErr error
			mgr.probeModels = func(ctx context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
				var st *acp.SessionModelState
				st, probeErr = defaultProbeProviderModels(ctx, cfg)
				return st, probeErr
			}

			snap, err := mgr.DiscoverModels(context.Background(), "vibe", "acc-1")
			if err != nil {
				t.Fatalf("DiscoverModels returned unexpected error: %v", err)
			}
			if probeErr == nil {
				t.Fatal("expected probe error, got nil")
			}
			if tc.wantAuth && !isAuthRequiredError(probeErr) {
				t.Errorf("probe error = %v, want auth required error", probeErr)
			}
			if tc.wantContains != "" && !strings.Contains(probeErr.Error(), tc.wantContains) {
				t.Errorf("probe error = %q, want substring %q", probeErr.Error(), tc.wantContains)
			}
			if strings.Contains(probeErr.Error(), tcSentinel) {
				t.Errorf("returned probe error leaked sentinel: %q", probeErr.Error())
			}

			diskBytes, err := os.ReadFile(filepath.Join(stateDir, "models.json"))
			if err != nil {
				t.Fatalf("read models.json: %v", err)
			}
			if strings.Contains(string(diskBytes), tcSentinel) {
				t.Errorf("persisted models.json leaked sentinel: %s", diskBytes)
			}
			var repo persistedModelRepo
			if err := json.Unmarshal(diskBytes, &repo); err != nil {
				t.Fatalf("parse models.json: %v", err)
			}
			cat := repo.Accounts[accountCatalogKey("vibe", "acc-1")]
			if cat.ProbeError == "" {
				t.Errorf("expected persisted ProbeError to be non-empty, got %+v", cat)
			}
			if strings.Contains(cat.ProbeError, tcSentinel) {
				t.Errorf("persisted ProbeError leaked sentinel: %q", cat.ProbeError)
			}

			evJSON := emitter.marshaled(EventModelsChanged)
			if evJSON == "" {
				t.Fatalf("expected %s event to be emitted", EventModelsChanged)
			}
			if strings.Contains(evJSON, tcSentinel) {
				t.Errorf("emitted %s event leaked sentinel: %s", EventModelsChanged, evJSON)
			}
			snapJSON, _ := json.Marshal(snap)
			if strings.Contains(string(snapJSON), tcSentinel) {
				t.Errorf("returned snapshot leaked sentinel: %s", snapJSON)
			}
		})
	}
}

func readPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

func TestVibeBridgeShutdownKillsStalledTree(t *testing.T) {
	for _, stage := range []string{"initialize", "session/start"} {
		t.Run("stalled in "+stage, func(t *testing.T) {
			dir := t.TempDir()
			serverPIDFile := filepath.Join(dir, "server.pid")
			childPIDFile := filepath.Join(dir, "child.pid")
			b := startVibeBridge(t,
				"FAKE_VIBE_STALL_IN="+stage,
				"FAKE_VIBE_IGNORE_EOF=1",
				"FAKE_VIBE_PID_FILE="+serverPIDFile,
				"FAKE_VIBE_CHILD_PID_FILE="+childPIDFile,
			)

			var serverPID, childPID int

			callCtx, cancelCall := context.WithCancel(context.Background())
			defer cancelCall()
			done := make(chan error, 1)
			go func() {
				if stage == "initialize" {
					_, err := b.Initialize(callCtx, ClientInfo)
					done <- err
					return
				}
				if _, err := b.Initialize(callCtx, ClientInfo); err != nil {
					done <- err
					return
				}
				_, err := b.NewSession(callCtx, b.cwd)
				done <- err
			}()

			serverPID = readPIDFile(t, serverPIDFile, 10*time.Second)
			childPID = readPIDFile(t, childPIDFile, 10*time.Second)
			if !isPIDAlive(serverPID) {
				t.Fatalf("expected server PID %d to be alive while stalled", serverPID)
			}
			if !isPIDAlive(childPID) {
				t.Fatalf("expected child PID %d to be alive while stalled", childPID)
			}

			cancelCall()
			b.Client.Close()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("stalled RPC goroutine did not return after Close")
			}

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if !isPIDAlive(serverPID) && !isPIDAlive(childPID) {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("orphaned process after Close: serverPID=%d alive=%v, childPID=%d alive=%v",
				serverPID, isPIDAlive(serverPID), childPID, isPIDAlive(childPID))
		})
	}
}

func TestVibeBridgeShutdownKillsOrphanedChild(t *testing.T) {
	for _, mode := range []string{"eof", "crash"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			serverPIDFile := filepath.Join(dir, "server.pid")
			childPIDFile := filepath.Join(dir, "child.pid")
			b := startVibeBridge(t,
				"FAKE_VIBE_ORPHAN_ON=session/start",
				"FAKE_VIBE_PID_FILE="+serverPIDFile,
				"FAKE_VIBE_CHILD_PID_FILE="+childPIDFile,
			)
			sess := b.open(t)

			serverPID := readPIDFile(t, serverPIDFile, 10*time.Second)
			childPID := readPIDFile(t, childPIDFile, 10*time.Second)
			if !isPIDAlive(serverPID) {
				t.Fatalf("expected server PID %d to be alive", serverPID)
			}
			if !isPIDAlive(childPID) {
				t.Fatalf("expected child PID %d to be alive", childPID)
			}

			if mode == "crash" {
				if _, err := b.prompt(sess.SessionID, "crash"); err == nil {
					t.Fatal("expected prompt to fail when app server crashes")
				}
				select {
				case <-b.Done():
				case <-time.After(10 * time.Second):
					t.Fatal("bridge did not exit after app server crash")
				}
			} else {
				b.Client.Close()
			}

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if !isPIDAlive(serverPID) && !isPIDAlive(childPID) {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("orphaned process after %s: serverPID=%d alive=%v, childPID=%d alive=%v",
				mode, serverPID, isPIDAlive(serverPID), childPID, isPIDAlive(childPID))
		})
	}
}

func TestVibeBridgeShutdownSendsSessionStop(t *testing.T) {
	b := startVibeBridge(t)
	sess := b.open(t)
	b.Client.Close()

	stops := b.requests(t, "session/stop")
	if len(stops) != 1 {
		t.Fatalf("session/stop count = %d, want 1 (%v)", len(stops), stops)
	}
	if stops[0]["sessionId"] != sess.SessionID {
		t.Errorf("session/stop sessionId = %v, want %q", stops[0]["sessionId"], sess.SessionID)
	}
}
