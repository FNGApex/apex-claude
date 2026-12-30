package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/app/internal/mcpbroker"
)

func TestSplitModelAndEffort(t *testing.T) {
	cases := []struct {
		rawModel   string
		rawEffort  string
		wantModel  string
		wantEffort string
	}{
		{"claude-sonnet-4-6", "high", "claude-sonnet-4-6", "high"},
		{"claude-sonnet-4-6:high", "", "claude-sonnet-4-6", "high"},
		{"Gemini 4 Neon (Medium)", "", "Gemini 4 Neon", "medium"},
		{"o3-xhigh", "", "o3", "xhigh"},
		{"claude-opus-4-6:low", "max", "claude-opus-4-6", "max"},
		{"claude-sonnet-4-6", "", "claude-sonnet-4-6", ""},
		{"", "medium", "", "medium"},
		{"mistral-medium", "", "mistral-medium", ""}, // a size, not an effort
		{"mistral-medium:high", "", "mistral-medium", "high"},
		{"grok-4.6:low", "", "grok-4.6", "low"},
	}
	for _, tc := range cases {
		m, e := SplitModelAndEffort(tc.rawModel, tc.rawEffort)
		if m != tc.wantModel || e != tc.wantEffort {
			t.Errorf("SplitModelAndEffort(%q, %q) = (%q, %q), want (%q, %q)",
				tc.rawModel, tc.rawEffort, m, e, tc.wantModel, tc.wantEffort)
		}
	}
}

func TestApplyModelAndEffort(t *testing.T) {
	cfg := acp.AgentConfig{ID: "claude", Command: "claude-agent-acp"}
	out, m, e := ApplyModelAndEffort(cfg, "claude-opus-4-6:high", "")
	if m != "claude-opus-4-6" || e != "high" {
		t.Fatalf("got (%q, %q), want (claude-opus-4-6, high)", m, e)
	}
	joined := strings.Join(out.Env, "\n")
	if !strings.Contains(joined, "ANTHROPIC_MODEL=claude-opus-4-6") || !strings.Contains(joined, "CLAUDE_CODE_EFFORT_LEVEL=high") {
		t.Fatalf("missing claude model/effort env:\n%s", joined)
	}
}

func TestPersistentEffortIsNeverAutoSelected(t *testing.T) {
	// A model name does not select it, on any harness.
	for _, harness := range []string{"codex", "claude", "agy"} {
		for _, model := range []string{"gpt-6.3-astra[persistent]", "m:persistent", "m-persistent", "m (Persistent)"} {
			out, _, effort := ApplyModelAndEffort(acp.AgentConfig{ID: harness}, model, "")
			if effort == "persistent" || strings.Contains(strings.Join(out.Env, "\n"), "persistent") {
				t.Errorf("%s %q: effort %q, env %v", harness, model, effort, out.Env)
			}
			th := newThread(&eventLog{}, t.TempDir())
			th.setModelAndEffort(model, "")
			if _, e := th.getModelAndEffort(); e == "persistent" {
				t.Errorf("thread took persistent from model %q", model)
			}
		}
	}
	// Nor does a stored default.
	prefs := normalizeACPPrefs(map[string]ACPUIPrefs{"codex": {DefaultModel: "m", DefaultEffort: "persistent"}})
	if got := prefs["codex"].DefaultEffort; got != "" {
		t.Errorf("default effort = %q", got)
	}
	// Nor another agent.
	for _, harness := range []string{"codex", "claude", "agy"} {
		if _, e, err := agentModelAndEffort(harness, "", "persistent"); err != nil || e != "xhigh" {
			t.Errorf("agentModelAndEffort(%s, persistent) = %q, %v", harness, e, err)
		}
	}
	// Nor a lookup that only names the model.
	models := &acp.SessionModelState{AvailableModels: []acp.ModelInfo{{ModelID: "m[persistent]"}, {ModelID: "m[high]"}}}
	if got := matchLegacyModelID(models, "m", ""); got != "m[high]" {
		t.Errorf("matchLegacyModelID = %q", got)
	}
	// The operator's explicit choice stays.
	if _, _, e := ApplyModelAndEffort(acp.AgentConfig{ID: "codex"}, "gpt-6.3-astra", "persistent"); e != "persistent" {
		t.Errorf("explicit persistent = %q", e)
	}
}

func TestCodexLaunchDefaults(t *testing.T) {
	for _, tc := range []struct{ harness, model, effort, wantModel, wantEffort string }{
		{"codex", "", "", "gpt-6.3-astra", "high"},
		{"codex", "default", "xhigh", "gpt-6.3-astra", "xhigh"},
		{"codex", "gpt-6.2-astra", "low", "gpt-6.2-astra", "low"}, // picked by the operator
		{"claude", "", "", "", ""},
	} {
		if m, e := launchModelAndEffort(tc.harness, tc.model, tc.effort); m != tc.wantModel || e != tc.wantEffort {
			t.Errorf("launchModelAndEffort(%q, %q, %q) = %q, %q", tc.harness, tc.model, tc.effort, m, e)
		}
	}
	if _, _, err := agentModelAndEffort("codex", "gpt-5.6-luna", "high"); err == nil {
		t.Error("an agent may start gpt-5.6-luna")
	}
	if m, e, err := agentModelAndEffort("codex", "gpt-6.3-astra", "low"); err != nil || m != "gpt-6.3-astra" || e != "high" {
		t.Errorf("agentModelAndEffort = %q, %q, %v", m, e, err)
	}
}

// A Codex thread with no model or effort requested would run on the account's config.toml, here an older model at
// medium effort on the fast tier.
func TestCodexThreadStartsOnAstraHighStandard(t *testing.T) {
	th := newThread(&eventLog{}, t.TempDir())
	th.lookup = func(string) (acp.AgentConfig, error) {
		return acp.AgentConfig{ID: "codex", Command: acptest.Command(), Args: acptest.Args(),
			Env: acptest.Env(acptest.EnvCodexOptions + "=gpt-6.2-astra,medium,fast")}, nil
	}
	t.Cleanup(th.Stop)
	if _, err := th.Start(StartSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := th.SendPrompt(acptest.PromptConfig); err != nil {
		t.Fatal(err)
	}
	snap := waitState(t, th, StateIdle)
	if got := collectAgentText(snap.Events); !strings.Contains(got, "gpt-6.3-astra,high,off") {
		t.Fatalf("agent runs on %q", got)
	}
	for _, o := range snap.ConfigOptions {
		if o.ID == "fast-mode" {
			t.Fatalf("service tier option reached the UI: %+v", o)
		}
	}
	if err := th.SetConfigOption(context.Background(), "fast-mode", "fast"); !errors.Is(err, acp.ErrServiceTierLocked) {
		t.Fatalf("SetConfigOption(fast) = %v", err)
	}
}

// codexLookup runs codex as the fake agent, with the environment that env holds at each launch.
func codexLookup(env *atomic.Pointer[[]string]) func(string) (acp.AgentConfig, error) {
	return func(id string) (acp.AgentConfig, error) {
		if id != "codex" {
			return cp5Lookup(id)
		}
		return acp.AgentConfig{ID: "codex", Name: "Codex", Command: acptest.Command(), Args: acptest.Args(),
			Env: acptest.Env(append([]string{acptest.EnvLoadSession + "=1"}, *env.Load()...)...)}, nil
	}
}

const (
	codexAccount = acptest.EnvCodexOptions + "=gpt-6.2-astra,medium,off" // what the account's config.toml selects
	codexNotice  = "Codex settings not applied: "
)

// Ways in which a Codex session does not end up on the model and effort asked for, and what is reported.
var codexFailures = []struct {
	name string
	env  []string
	want string
}{
	{"model rejected", []string{codexAccount, acptest.EnvRejectOption + "=model"}, "model gpt-6.2-astra at effort high"},
	{"effort rejected", []string{codexAccount, acptest.EnvRejectOption + "=reasoning_effort"}, "model gpt-6.3-astra at effort medium"},
	{"model unchanged", []string{codexAccount, acptest.EnvStuckOption + "=model"}, "model gpt-6.2-astra at effort high"},
	{"effort unchanged", []string{codexAccount, acptest.EnvStuckOption + "=reasoning_effort"}, "model gpt-6.3-astra at effort medium"},
	{"no model option", []string{acptest.EnvCodexOptions + "=,high,off"}, "model unknown at effort high"},
	{"no effort option", []string{acptest.EnvCodexOptions + "=gpt-6.3-astra,,off"}, "model gpt-6.3-astra at effort unknown"},
	{"no options", nil, "model unknown at effort unknown"},
}

func TestAgentStartedCodexFailsUnlessSettingsApply(t *testing.T) {
	m, _, _, _ := newCP5Env(t, initGitRepo(t, true))
	var env atomic.Pointer[[]string]
	m.lookup = codexLookup(&env)
	parent := createThread(t, m, CreateThreadRequest{Harness: "fake"})
	waitThreadState(t, m, parent.ThreadID, StateIdle)

	launches := map[string]func() (string, error){
		"launch_thread": func() (string, error) {
			r, err := m.LaunchThread(t.Context(), parent.ThreadID, mcpbroker.LaunchThreadArgs{Harness: "codex", Prompt: acptest.PromptConfig})
			return r.ThreadID, err
		},
		"spawn_subagent": func() (string, error) {
			r, err := m.SpawnSubagent(t.Context(), parent.ThreadID, mcpbroker.SpawnSubagentArgs{Harness: "codex", Brief: acptest.PromptConfig})
			return r.ThreadID, err
		},
		"delegate_worker": func() (string, error) {
			r, err := m.DelegateWorker(t.Context(), parent.ThreadID, mcpbroker.DelegateWorkerArgs{Slug: "w", Harness: "codex", Brief: acptest.PromptConfig})
			return r.ThreadID, err
		},
	}
	for name, launch := range launches {
		for _, tc := range codexFailures {
			env.Store(&tc.env)
			if id, err := launch(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s, %s: thread %q, error %v; want %q", name, tc.name, id, err, tc.want)
			}
		}
		if n := len(m.ActiveThreadsForWorkspace("w1")); n != 1 {
			t.Fatalf("%s: %d threads left, want only the parent", name, n)
		}

		// A thread that started well is held to the same rule when it starts again.
		good := []string{codexAccount}
		env.Store(&good)
		id, err := launch()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		waitUntil(t, name+" turn", func() bool {
			s, _ := m.Snapshot(id)
			return s.State == StateIdle && strings.Contains(collectAgentText(s.Events), "gpt-6.3-astra,high,off")
		})
		for _, again := range []string{"resume", "restart", "prompt"} {
			if err := m.StopThread(id); err != nil {
				t.Fatal(err)
			}
			before, _ := m.Snapshot(id)
			env.Store(&codexFailures[0].env)
			switch again {
			case "resume":
				_, err = m.ResumeThread(id)
			case "restart":
				_, err = m.RestartThread(id)
			case "prompt":
				_, err = m.SubmitPrompt(id, "hello", nil, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			snap := waitThreadState(t, m, id, StateError)
			if !strings.Contains(snap.Error, codexFailures[0].want) {
				t.Errorf("%s, %s: error %q", name, again, snap.Error)
			}
			if again != "restart" && collectAgentText(snap.Events) != collectAgentText(before.Events) {
				t.Errorf("%s, %s: the agent got a prompt", name, again)
			}
		}
		if err := m.CloseThread(id); err != nil {
			t.Fatal(err)
		}
	}
}

// What an agent reports or the operator picks during a session does not outlive it: a restart returns to the rule.
func TestAgentStartedCodexReturnsToRule(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	env := atomic.Pointer[[]string]{}
	env.Store(&[]string{codexAccount})
	open := func() *SessionManager {
		store := newStateStore(dir, t.Logf)
		reg := NewWorkspaceRegistry(&recorder{})
		reg.AttachStore(store)
		if len(reg.List()) == 0 {
			if _, err := reg.Add(AddWorkspaceRequest{Name: "ws", Roots: []string{t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewSessionManager(&recorder{}, reg)
		m.lookup = codexLookup(&env)
		m.AttachStore(store)
		t.Cleanup(m.Shutdown)
		return m
	}
	m := open()
	parent := createThread(t, m, CreateThreadRequest{Harness: "fake"})
	waitThreadState(t, m, parent.ThreadID, StateIdle)
	r, err := m.LaunchThread(t.Context(), parent.ThreadID, mcpbroker.LaunchThreadArgs{Harness: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	th, _ := m.get(r.ThreadID)
	for id, v := range map[string]string{"model": "gpt-6.2-astra", "reasoning_effort": "persistent"} {
		if err := th.SetConfigOption(t.Context(), id, v); err != nil {
			t.Fatal(err)
		}
	}
	m.Shutdown()

	m = open()
	if _, err := m.ResumeThread(r.ThreadID); err != nil {
		t.Fatal(err)
	}
	if s := waitThreadState(t, m, r.ThreadID, StateIdle); s.Model != "gpt-6.3-astra" || s.Effort != "xhigh" {
		t.Fatalf("resumed on %s/%s", s.Model, s.Effort)
	}
}

func TestOperatorStartedCodexReportsSettingsInUse(t *testing.T) {
	m, _, _, _ := newCP5Env(t, initGitRepo(t, false))
	var env atomic.Pointer[[]string]
	m.lookup = codexLookup(&env)
	notices := func(s SessionSnapshot) (out []string) {
		for _, e := range s.Events {
			if e.Kind == EvSystem && strings.HasPrefix(e.Message, codexNotice) {
				out = append(out, e.Message)
			}
		}
		return out
	}
	for _, tc := range codexFailures {
		env.Store(&tc.env)
		id := createThread(t, m, CreateThreadRequest{Harness: "codex"}).ThreadID
		if got := notices(waitThreadState(t, m, id, StateIdle)); len(got) != 1 || !strings.Contains(got[0], tc.want) {
			t.Errorf("%s: notices %q, want %q", tc.name, got, tc.want)
		}
		if err := m.SendPrompt(id, acptest.PromptConfig); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if err := m.CloseThread(id); err != nil {
			t.Fatal(err)
		}
	}
	// The operator's own choice is not a failure.
	env.Store(&[]string{codexAccount})
	id := createThread(t, m, CreateThreadRequest{Harness: "codex", Model: "gpt-6.2-astra", Effort: "low"}).ThreadID
	if s := waitThreadState(t, m, id, StateIdle); len(notices(s)) != 0 || s.Model != "gpt-6.2-astra" || s.Effort != "low" {
		t.Errorf("runs on %s/%s with notices %q", s.Model, s.Effort, notices(s))
	}
}

// openCodexStore returns a function that opens the same persisted state again, as a restarted app does.
func openCodexStore(t *testing.T, env *atomic.Pointer[[]string]) func() *SessionManager {
	dir, root := filepath.Join(t.TempDir(), "state"), t.TempDir()
	return func() *SessionManager {
		store := newStateStore(dir, t.Logf)
		reg := NewWorkspaceRegistry(&recorder{})
		reg.AttachStore(store)
		if len(reg.List()) == 0 {
			if _, err := reg.Add(AddWorkspaceRequest{Name: "ws", Roots: []string{root}}); err != nil {
				t.Fatal(err)
			}
		}
		m := NewSessionManager(&recorder{}, reg)
		m.lookup = codexLookup(env)
		m.AttachStore(store)
		t.Cleanup(m.Shutdown)
		return m
	}
}

// resumeAndRequested resumes a thread and returns it with the effort its agent was launched to request.
func resumeAndRequested(t *testing.T, m *SessionManager, id string) (SessionSnapshot, string) {
	t.Helper()
	if _, err := m.ResumeThread(id); err != nil {
		t.Fatal(err)
	}
	snap := waitThreadState(t, m, id, StateIdle)
	before := len(collectAgentText(snap.Events))
	if err := m.SendPrompt(id, acptest.PrefixEnv+"CODEX_REASONING_EFFORT"); err != nil {
		t.Fatal(err)
	}
	var requested string
	waitUntil(t, "the requested effort", func() bool {
		s, _ := m.Snapshot(id)
		requested = collectAgentText(s.Events)[before:]
		return s.State == StateIdle && requested != ""
	})
	return snap, requested
}

func TestEffortChangeIsPersistedOnlyWhenItApplies(t *testing.T) {
	const account = acptest.EnvCodexOptions + "=gpt-6.3-astra,high,off"
	for _, tc := range []struct {
		name, pick, want string
		env              []string
	}{
		{"rejected", "persistent", "high", []string{account, acptest.EnvRejectOption + "=reasoning_effort"}},
		{"applied", "xhigh", "xhigh", []string{account}},
	} {
		var env atomic.Pointer[[]string]
		env.Store(&tc.env)
		open := openCodexStore(t, &env)
		m := open()
		id := createThread(t, m, CreateThreadRequest{Harness: "codex", Effort: "high"}).ThreadID
		waitThreadState(t, m, id, StateIdle)
		th, _ := m.get(id)
		if err := th.SetConfigOption(t.Context(), "reasoning_effort", tc.pick); (err == nil) != (tc.pick == tc.want) {
			t.Fatalf("%s: SetConfigOption = %v", tc.name, err)
		}
		if got := th.persistedMeta().Effort; got != tc.want {
			t.Errorf("%s: persisted %q", tc.name, got)
		}
		for _, o := range th.Snapshot().ConfigOptions {
			if o.ID == "reasoning_effort" && o.CurrentValue != tc.want {
				t.Errorf("%s: option shows %q", tc.name, o.CurrentValue)
			}
		}
		m.Shutdown()

		env.Store(&[]string{acptest.EnvCodexOptions + "=gpt-6.3-astra,medium,off"})
		snap, requested := resumeAndRequested(t, open(), id)
		if snap.Effort != tc.want || requested != tc.want {
			t.Errorf("%s: resumed on %q, requesting %q", tc.name, snap.Effort, requested)
		}
	}
}

func TestEffortRejectedAtStartIsNotPersisted(t *testing.T) {
	for _, tc := range []struct {
		name, want, again string
		env               []string
	}{
		{"fallback reported", "medium", "medium", []string{codexAccount, acptest.EnvRejectOption + "=reasoning_effort"}},
		{"no effort option", "", "high", []string{acptest.EnvCodexOptions + "=gpt-6.3-astra,,off"}},
		{"no options", "", "high", nil},
	} {
		var env atomic.Pointer[[]string]
		env.Store(&tc.env)
		open := openCodexStore(t, &env)
		m := open()
		id := createThread(t, m, CreateThreadRequest{Harness: "codex", Effort: "persistent"}).ThreadID
		if s := waitThreadState(t, m, id, StateIdle); s.Effort != tc.want {
			t.Errorf("%s: runs at %q", tc.name, s.Effort)
		}
		th, _ := m.get(id)
		if got := th.persistedMeta().Effort; got != tc.want {
			t.Errorf("%s: persisted %q", tc.name, got)
		}
		m.Shutdown()
		if _, requested := resumeAndRequested(t, open(), id); requested != tc.again {
			t.Errorf("%s: resume requested %q, want %q", tc.name, requested, tc.again)
		}
	}
}

// A resume that cannot confirm the effort leaves the one that last worked.
func TestEffortSurvivesResumeWithoutEffortOption(t *testing.T) {
	var env atomic.Pointer[[]string]
	env.Store(&[]string{acptest.EnvCodexOptions + "=gpt-6.3-astra,xhigh,off"})
	open := openCodexStore(t, &env)
	m := open()
	id := createThread(t, m, CreateThreadRequest{Harness: "codex", Effort: "xhigh"}).ThreadID
	waitThreadState(t, m, id, StateIdle)
	m.Shutdown()

	env.Store(&[]string{})
	m = open()
	if snap, _ := resumeAndRequested(t, m, id); snap.Effort != "xhigh" {
		t.Fatalf("resumed thread records %q", snap.Effort)
	}
}

func TestEffortUnconfirmed(t *testing.T) {
	option := []acp.ConfigOption{effortOption("medium", "medium")}
	for _, tc := range []struct {
		harness, requested, applied string
		opts                        []acp.ConfigOption
		want                        bool
	}{
		{"claude", "high", "", nil, false}, // taken from the environment
		{"agy", "persistent", "", nil, true},
		{"codex", "high", "", nil, true},
		{"codex", "high", "high", option, false},
		{"codex", "high", "", option, false}, // the reported effort replaces it
		{"claude", "high", "", []acp.ConfigOption{effortOption("")}, true},
		{"codex", "", "", nil, false},
	} {
		if got := unconfirmedEffort(tc.harness, tc.opts, tc.requested, tc.applied); got != tc.want {
			t.Errorf("unconfirmedEffort(%q, %v, %q, %q) = %v", tc.harness, tc.opts, tc.requested, tc.applied, got)
		}
	}
}

// envSparse runs the test binary as an agent whose session/set_config_option succeeds with a reply that confirms less
// than asked: "empty" lists no option, "model" only the model option, "effort" only the effort option.
// "none" offers no option at all. "switch" starts on the persistent effort and then replies like "model". Every
// mode but "none" also offers a permission mode option, which no reply confirms.
const envSparse = "APEX_TEST_SPARSE_REPLY"

func init() {
	mode := os.Getenv(envSparse)
	if mode == "" {
		return
	}
	model := "gpt-6.2-astra"
	option := func(id, category, current string, values ...string) map[string]any {
		var opts []map[string]any
		for _, v := range values {
			opts = append(opts, map[string]any{"value": v, "name": v})
		}
		return map[string]any{"id": id, "name": id, "category": category, "type": "select",
			"currentValue": current, "options": opts}
	}
	modelOpt := func() map[string]any { return option("model", "model", model, "gpt-6.2-astra", "gpt-6.3-astra") }
	effortOpt := func() map[string]any {
		current := "medium"
		if mode == "switch" {
			current = "persistent"
		}
		return option("reasoning_effort", "thought_level", current, "medium", "high", "persistent")
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			} `json:"params"`
		}
		if in.Decode(&m) != nil {
			os.Exit(0)
		}
		if m.ID == nil {
			continue
		}
		result := map[string]any{}
		switch m.Method {
		case "initialize":
			result["protocolVersion"] = 1
		case "session/new":
			result["sessionId"] = "sparse-1"
			if mode != "none" {
				result["configOptions"] = []any{modelOpt(), effortOpt(), option("mode", "mode", "ask", "ask", "bypass")}
			}
		case "session/set_config_option":
			options := []any{}
			if mode == "effort" {
				options = append(options, effortOpt())
			}
			if mode == "model" || mode == "switch" {
				if m.Params.ConfigID == "model" {
					model = m.Params.Value
				}
				options = append(options, modelOpt())
			}
			result["configOptions"] = options
		}
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}
}

func sparseThread(t *testing.T, harness, mode, model, effort string) *thread {
	t.Helper()
	th := newThread(&eventLog{}, t.TempDir())
	th.lookup = func(string) (acp.AgentConfig, error) {
		return acp.AgentConfig{ID: harness, Command: acptest.Command(), Args: acptest.Args(),
			Env: []string{envSparse + "=" + mode, "GORACE=atexit_sleep_ms=0"}}, nil
	}
	t.Cleanup(th.Stop)
	th.setModelAndEffort(model, effort)
	if _, err := th.Start(StartSessionRequest{Harness: harness}); err != nil {
		t.Fatal(err)
	}
	return th
}

func currentValue(s SessionSnapshot, id string) string {
	for _, o := range s.ConfigOptions {
		if o.ID == id {
			return o.CurrentValue
		}
	}
	return ""
}

func TestCodexSparseReplyAtStartConfirmsNothing(t *testing.T) {
	for _, tc := range []struct{ harness, mode, effort, model string }{
		{"codex", "empty", "medium", "gpt-6.2-astra"},
		{"codex", "model", "", "gpt-6.3-astra"},
		{"custom", "empty", "medium", "gpt-6.2-astra"},
		{"custom", "model", "", "gpt-6.3-astra"},
	} {
		th := sparseThread(t, tc.harness, tc.mode, "gpt-6.3-astra", "persistent")
		snap := th.Snapshot()
		if snap.Effort != tc.effort || th.persistedMeta().Effort != tc.effort {
			t.Errorf("%s %s: effort %q, persisted %q", tc.harness, tc.mode, snap.Effort, th.persistedMeta().Effort)
		}
		if got := currentValue(snap, "model"); got != tc.model {
			t.Errorf("%s %s: model option shows %q", tc.harness, tc.mode, got)
		}
		if got := currentValue(snap, "reasoning_effort"); got != tc.effort {
			t.Errorf("%s %s: effort option shows %q", tc.harness, tc.mode, got)
		}
		noticed := slices.ContainsFunc(snap.Events, func(e SessionEvent) bool {
			return e.Kind == EvSystem && strings.HasPrefix(e.Message, codexNotice)
		})
		if noticed != (tc.harness == "codex") {
			t.Errorf("%s %s: notice = %v", tc.harness, tc.mode, noticed)
		}
	}
}

// A reply that lists only the effort neither confirms the model asked for nor loses the one last reported.
func TestEffortOnlyReplyAtStartKeepsReportedModel(t *testing.T) {
	for _, harness := range []string{"codex", "custom"} {
		th := sparseThread(t, harness, "effort", "gpt-6.3-astra", "")
		snap, meta := th.Snapshot(), th.persistedMeta()
		if snap.Model != "gpt-6.2-astra" || meta.Model != "gpt-6.2-astra" {
			t.Errorf("%s: model %q, persisted %q", harness, snap.Model, meta.Model)
		}
		if meta.RequestedModel != "gpt-6.3-astra" {
			t.Errorf("%s: requested %q", harness, meta.RequestedModel)
		}
		if got := currentValue(snap, "model"); got != "gpt-6.2-astra" {
			t.Errorf("%s: model option shows %q", harness, got)
		}
		if err := th.SetConfigOption(t.Context(), "reasoning_effort", "high"); err != nil {
			t.Fatal(err)
		}
		if got := currentValue(th.Snapshot(), "model"); got != "gpt-6.2-astra" {
			t.Errorf("%s: model option shows %q after an effort change", harness, got)
		}
	}
}

// An agent that reports no model leaves it unknown. Loading the state again keeps the model asked for.
func TestUnreportedModelStaysUnknown(t *testing.T) {
	var env atomic.Pointer[[]string]
	env.Store(&[]string{})
	open := openCodexStore(t, &env)
	sparse := func() *SessionManager {
		m := open()
		m.lookup = func(string) (acp.AgentConfig, error) {
			return acp.AgentConfig{ID: "custom", Command: acptest.Command(), Args: acptest.Args(),
				Env: []string{envSparse + "=none", "GORACE=atexit_sleep_ms=0"}}, nil
		}
		return m
	}
	m := sparse()
	id := createThread(t, m, CreateThreadRequest{Harness: "custom", Model: "gpt-6.3-astra"}).ThreadID
	waitThreadState(t, m, id, StateIdle)
	for _, stage := range []string{"started", "reloaded"} {
		th, err := m.get(id)
		if err != nil {
			t.Fatal(err)
		}
		snap, meta := th.Snapshot(), th.persistedMeta()
		if meta.RequestedModel != "gpt-6.3-astra" {
			t.Errorf("%s: requested %q", stage, meta.RequestedModel)
		}
		// A stopped thread is stored without a model and shows the one asked for, so only a live one is checked.
		if stage == "started" && (snap.Model != "" || meta.Model != "") {
			t.Errorf("model %q, persisted %q", snap.Model, meta.Model)
		}
		if stage == "started" {
			m.Shutdown()
			m = sparse()
		}
	}
}

func TestEffortDoesNotFollowToAnotherModel(t *testing.T) {
	for _, harness := range []string{"codex", "custom"} {
		th := sparseThread(t, harness, "switch", "gpt-6.2-astra", "persistent")
		if got := th.persistedMeta().Effort; got != "persistent" {
			t.Fatalf("%s: started at %q", harness, got)
		}
		if err := th.SetConfigOption(t.Context(), "model", "gpt-6.3-astra"); err != nil {
			t.Fatal(err)
		}
		if meta := th.persistedMeta(); meta.Model != "gpt-6.3-astra" || meta.Effort != "" {
			t.Errorf("%s: persisted %q/%q", harness, meta.Model, meta.Effort)
		}
		if _, e := th.getModelAndEffort(); e != "" {
			t.Errorf("%s: a resume would request %q", harness, e)
		}
	}
	// The same through session/set_model, for an agent without a model option.
	th := sparseThread(t, "custom", "none", "gpt-6.2-astra", "high")
	if got := th.persistedMeta().Effort; got != "high" {
		t.Fatalf("started at %q", got)
	}
	if err := th.SetModel(t.Context(), "gpt-6.3-astra"); err != nil {
		t.Fatal(err)
	}
	if _, e := th.getModelAndEffort(); e != "" || th.persistedMeta().Effort != "" {
		t.Errorf("after set_model: effort %q", e)
	}
}

func TestBypassModeUnconfirmedOnCodex(t *testing.T) {
	for _, tc := range []struct{ harness, want string }{{"codex", "ask"}, {"custom", "bypass"}} {
		th := newThread(&eventLog{}, t.TempDir())
		th.lookup = func(string) (acp.AgentConfig, error) {
			return acp.AgentConfig{ID: tc.harness, Command: acptest.Command(), Args: acptest.Args(),
				Env: []string{envSparse + "=empty", "GORACE=atexit_sleep_ms=0"}}, nil
		}
		t.Cleanup(th.Stop)
		th.autoApprovePermissions = true
		if _, err := th.Start(StartSessionRequest{Harness: tc.harness}); err != nil {
			t.Fatal(err)
		}
		snap := th.Snapshot()
		if snap.PermissionMode != tc.want || currentValue(snap, "mode") != tc.want {
			t.Errorf("%s: mode %q, option %q", tc.harness, snap.PermissionMode, currentValue(snap, "mode"))
		}
	}
}

func TestSetConfigOptionSparseReplyKeepsConfirmedValues(t *testing.T) {
	for _, harness := range []string{"codex", "custom"} {
		for _, mode := range []string{"empty", "model"} {
			th := sparseThread(t, harness, mode, "gpt-6.2-astra", "medium")
			if err := th.SetConfigOption(t.Context(), "reasoning_effort", "persistent"); err != nil {
				t.Fatal(err)
			}
			snap := th.Snapshot()
			if snap.Effort != "medium" || th.persistedMeta().Effort != "medium" {
				t.Errorf("%s %s: effort %q, persisted %q", harness, mode, snap.Effort, th.persistedMeta().Effort)
			}
			if got := currentValue(snap, "reasoning_effort"); mode == "empty" && got != "medium" {
				t.Errorf("%s: effort option shows %q", harness, got)
			}
		}
	}
	th := sparseThread(t, "codex", "empty", "gpt-6.2-astra", "medium")
	if err := th.SetConfigOption(t.Context(), "model", "gpt-6.3-astra"); err != nil {
		t.Fatal(err)
	}
	if meta := th.persistedMeta(); meta.Model != "gpt-6.2-astra" || meta.RequestedModel != "gpt-6.2-astra" {
		t.Errorf("unconfirmed model change persisted %q, requested %q", meta.Model, meta.RequestedModel)
	}
}

func TestCodexAutoResumeWithoutOptionsDropsPersistent(t *testing.T) {
	var env atomic.Pointer[[]string]
	env.Store(&[]string{codexAccount})
	th := newThread(&eventLog{}, t.TempDir())
	th.lookup = codexLookup(&env)
	th.backoff = func(int) time.Duration { return 0 }
	t.Cleanup(th.Stop)
	th.setModelAndEffort("", "persistent")
	if _, err := th.Start(StartSessionRequest{Harness: "codex"}); err != nil {
		t.Fatal(err)
	}
	if got := th.Snapshot().Effort; got != "persistent" {
		t.Fatalf("started at %q", got)
	}
	env.Store(&[]string{})
	if err := th.SendPrompt(acptest.PromptCrash); err != nil {
		t.Fatal(err)
	}
	var snap SessionSnapshot
	waitUntil(t, "auto-resume", func() bool {
		snap = th.Snapshot()
		return snap.State == StateIdle && slices.ContainsFunc(snap.Events, func(e SessionEvent) bool {
			return e.Kind == EvSystem && strings.HasPrefix(e.Message, "session recovered")
		})
	})
	if snap.Effort != "" || th.persistedMeta().Effort != "" || len(snap.ConfigOptions) != 0 {
		t.Errorf("recovered at %q, persisted %q, options %+v", snap.Effort, th.persistedMeta().Effort, snap.ConfigOptions)
	}
}

// The effort asked for survives a start that fails or is interrupted, apart from the confirmed one.
func TestEffortIsOnlyRequestedBeforeTheHandshake(t *testing.T) {
	for _, tc := range []struct {
		name, env, effort string
		state             RunState
	}{
		{"failed start", acptest.EnvAuthFail + "=1", "persistent", StateError},
		{"interrupted start", acptest.EnvHangInit + "=1", "persistent", StateStarting},
		{"failed start", acptest.EnvAuthFail + "=1", "xhigh", StateError},
		{"interrupted start", acptest.EnvHangInit + "=1", "xhigh", StateStarting},
	} {
		var env atomic.Pointer[[]string]
		env.Store(&[]string{codexAccount, tc.env})
		open := openCodexStore(t, &env)
		m := open()
		id := createThread(t, m, CreateThreadRequest{Harness: "codex", Effort: tc.effort}).ThreadID
		waitThreadState(t, m, id, tc.state)
		th, _ := m.get(id)
		if got := th.persistedMeta(); got.Effort != "" || got.RequestedEffort != tc.effort || th.Snapshot().Effort != "" {
			t.Errorf("%s %s: persisted %q, requested %q", tc.name, tc.effort, got.Effort, got.RequestedEffort)
		}
		m.Shutdown()

		env.Store(&[]string{codexAccount})
		m = open()
		th, _ = m.get(id)
		if got := th.persistedMeta(); got.Effort != "" || got.RequestedEffort != tc.effort {
			t.Errorf("%s %s: reloaded %q, requested %q", tc.name, tc.effort, got.Effort, got.RequestedEffort)
		}
		if _, requested := resumeAndRequested(t, m, id); requested != tc.effort {
			t.Errorf("%s %s: resume requested %q", tc.name, tc.effort, requested)
		}
	}
}
