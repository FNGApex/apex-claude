package shell

import (
	"context"
	"errors"
	"strings"
	"testing"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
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
