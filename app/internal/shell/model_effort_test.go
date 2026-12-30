package shell

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
