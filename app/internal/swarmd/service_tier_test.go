package swarmd

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/internal/quota"
	"apex/internal/swarm"
)

func codexMember(t *testing.T, options string, spec MemberSpec, env ...string) (string, error) {
	t.Helper()
	f := ACPSessionFactory{ResolveLaunch: func(string, string) (acp.AgentConfig, error) {
		return acp.AgentConfig{ID: "codex", Command: acptest.Command(), Args: acptest.Args(),
			Env: acptest.Env(append(env, acptest.EnvCodexOptions+"="+options)...)}, nil
	}}
	var mu sync.Mutex
	var out strings.Builder
	spec.Name, spec.Harness, spec.Cwd = "w", "codex", t.TempDir()
	s, err := f.Start(t.Context(), spec, SessionCallbacks{OnLog: func(e MemberLogEntry) {
		mu.Lock()
		defer mu.Unlock()
		if e.Kind == "message" {
			out.WriteString(e.Detail)
		}
	}})
	if err != nil {
		return "", err
	}
	defer s.Close()
	if _, err := s.Prompt(context.Background(), acptest.PromptConfig); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return out.String(), nil
}

func TestCodexMemberRunsOnAstraHighStandard(t *testing.T) {
	const account = "gpt-6.2-astra,persistent,fast" // what the account's config.toml selects
	for _, tc := range []struct{ model, effort, want string }{
		{"", "", "gpt-6.3-astra,high,off"},
		{"default", "medium", "gpt-6.3-astra,high,off"}, // a member restored from an older swarm
		{"gpt-6.3-astra", "xhigh", "gpt-6.3-astra,xhigh,off"},
		{"gpt-6.3-astra", "persistent", "gpt-6.3-astra,xhigh,off"},
	} {
		got, err := codexMember(t, account, MemberSpec{Model: tc.model, Effort: tc.effort})
		if err != nil || got != tc.want {
			t.Errorf("model %q effort %q: runs on %q, %v; want %q", tc.model, tc.effort, got, err, tc.want)
		}
	}
	if _, err := codexMember(t, account, MemberSpec{Model: "gpt-5.6-luna"}); err == nil {
		t.Error("started gpt-5.6-luna")
	}
	// An agent that keeps a wrong setting must not run.
	for _, stuck := range []string{"model", "reasoning_effort", "fast-mode"} {
		if got, err := codexMember(t, account, MemberSpec{}, acptest.EnvStuckOption+"="+stuck); err == nil {
			t.Errorf("stuck %s: runs on %q", stuck, got)
		}
	}
	for _, reject := range []string{"model", "reasoning_effort"} {
		if got, err := codexMember(t, account, MemberSpec{}, acptest.EnvRejectOption+"="+reject); err == nil {
			t.Errorf("rejected %s: runs on %q", reject, got)
		}
	}
	for _, missing := range []string{",high,off", "gpt-6.3-astra,,off"} {
		if got, err := codexMember(t, missing, MemberSpec{}); err == nil {
			t.Errorf("options %q: runs on %q", missing, got)
		}
	}
}

// The operator starts a host session, so it runs anyway and says on what.
func TestHostSessionReportsCodexSettings(t *testing.T) {
	for reject, want := range map[string]string{
		"":                 "",
		"reasoning_effort": "Codex settings not applied: the session runs on model gpt-6.3-astra at effort medium, not on gpt-6.3-astra at high",
	} {
		f := hostACPFactory{resolve: func(string, string) (acp.AgentConfig, error) {
			return acp.AgentConfig{ID: "codex", Command: acptest.Command(), Args: acptest.Args(), Env: acptest.Env(
				acptest.EnvCodexOptions+"=gpt-6.2-astra,medium,off", acptest.EnvRejectOption+"="+reject)}, nil
		}}
		spec := HostSessionSpec{OnExit: func(error) {}}
		spec.Harness, spec.Cwd, spec.Model, spec.Effort = "codex", t.TempDir(), quota.CodexModel, "high"
		s, err := f.Start(t.Context(), spec, &acpEventHandler{})
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		if s.Notice != want {
			t.Errorf("reject %q: notice %q, want %q", reject, s.Notice, want)
		}
	}

	h := newHostFixture(t)
	h.f.notice = "runs on another model"
	h.rpc("start", map[string]any{"harness": "codex", "cwd": t.TempDir()}, nil)
	hostReceive(t, h.f.starts)
	waitFor(t, 5*time.Second, "the notice", func() bool {
		return slices.ContainsFunc(h.snapshot(0).Events, func(e swarm.HostSessionEvent) bool {
			return e.Kind == "system" && e.Text == h.f.notice
		})
	})
}

func TestResolveRoutingLocksTierAndEffort(t *testing.T) {
	r := &Runner{quota: quota.NewStore("")}
	for _, tier := range []string{"", "fast", "standard", "deep"} {
		for _, harness := range []string{"codex", "claude", "agy"} {
			for _, effort := range []string{"", "low", "persistent"} {
				c, err := r.resolveRouting(tier, "", harness, "", "", effort)
				if err != nil {
					t.Fatal(err)
				}
				if c.ServiceTier != quota.ServiceTierStandard || c.Effort == quota.EffortPersistent {
					t.Errorf("%s/%s/%s: %+v", tier, harness, effort, c)
				}
				if harness == "codex" && (c.Model != quota.CodexModel || c.Effort != "high" && c.Effort != "xhigh") {
					t.Errorf("%s/%s: codex candidate %+v", tier, effort, c)
				}
			}
		}
	}
	if _, err := r.resolveRouting("", "", "codex", "", "gpt-5.6-luna", "high"); err == nil {
		t.Error("routed to gpt-5.6-luna")
	}
}

func TestHostSessionCodexDefaults(t *testing.T) {
	h := newHostFixture(t)
	h.rpc("start", map[string]any{"harness": "codex", "cwd": t.TempDir()}, nil)
	if spec := hostReceive(t, h.f.starts).spec; spec.Model != quota.CodexModel || spec.Effort != quota.CodexDefaultEffort {
		t.Fatalf("host session starts with %q/%q", spec.Model, spec.Effort)
	}
}
