package quota

import (
	"slices"
	"testing"
)

func TestAutoEffortNeverSelectsPersistent(t *testing.T) {
	for _, harness := range []string{HarnessClaude, HarnessAgy, HarnessCodex, "other", ""} {
		for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "persistent", " Persistent ", "junk"} {
			got := AutoEffort(harness, effort)
			if got == EffortPersistent {
				t.Errorf("AutoEffort(%q, %q) = persistent", harness, effort)
			}
			if harness == HarnessCodex && got != "high" && got != "xhigh" {
				t.Errorf("AutoEffort(codex, %q) = %q, want high or xhigh", effort, got)
			}
		}
	}
	if got := AutoEffort(HarnessClaude, "low"); got != "low" {
		t.Errorf("claude low = %q", got)
	}
}

func TestAutoModelAllowsOnlyAstraForCodex(t *testing.T) {
	for _, m := range []string{"", "default", "codex", "gpt-6.3-astra", "GPT-6.3-Astra[high]", "6.3 Astra (High)", "openai/gpt-6.3-astra"} {
		if got, err := AutoModel("codex", m); err != nil || got != CodexModel {
			t.Errorf("AutoModel(codex, %q) = %q, %v", m, got, err)
		}
	}
	for _, m := range []string{"gpt-5.6-luna", "gpt-6.2-astra", "gpt-6.2-sol", "o3"} {
		if got, err := AutoModel("codex", m); err == nil {
			t.Errorf("AutoModel(codex, %q) = %q, want an error", m, got)
		}
	}
	if got, err := AutoModel("claude", "opus"); err != nil || got != "opus" {
		t.Errorf("AutoModel(claude, opus) = %q, %v", got, err)
	}
}

func TestHarnessServiceTier(t *testing.T) {
	for harness, want := range map[string]string{"claude": "standard", "codex": "standard", "agy": "standard", "vibe": "standard", "grok-build": ""} {
		if got := HarnessServiceTier(harness); got != want {
			t.Errorf("HarnessServiceTier(%s) = %q, want %q", harness, got, want)
		}
	}
}

func TestTierRoutingLocksServiceTierAndEffort(t *testing.T) {
	s := NewStore("")
	for tier, def := range DefaultProviderTiers() {
		for _, m := range def.Members {
			for _, effort := range []string{"", "persistent", "low"} {
				// Without candidates, and with one that asks for everything it must not get.
				for _, cands := range [][]TierCandidate{nil, {{Harness: m.Harness, ModelFamily: m.ModelFamily,
					Effort: "persistent", ServiceTier: "priority", Available: true}}} {
					dec, err := s.SelectForTier(RouteRequest{Tier: tier, Harness: m.Harness, Effort: effort, Candidates: cands})
					if err != nil {
						t.Fatalf("%s/%s: %v", tier, m.Harness, err)
					}
					sel := dec.Selected
					if sel.ServiceTier != HarnessServiceTier(m.Harness) || sel.Effort == EffortPersistent {
						t.Errorf("%s/%s selected %+v", tier, m.Harness, sel)
					}
					if m.Harness == HarnessCodex && (sel.Model != CodexModel || !slices.Contains([]string{"high", "xhigh"}, sel.Effort)) {
						t.Errorf("%s selected codex as %+v", tier, sel)
					}
				}
			}
		}
	}
}

func TestTierRoutingSkipsOtherCodexModels(t *testing.T) {
	luna := TierCandidate{Harness: "codex", Model: "gpt-5.6-luna", ModelFamily: "codex", Available: true}
	astra := TierCandidate{Harness: "codex", Model: CodexModel, ModelFamily: "codex", Available: true}
	dec, err := NewStore("").SelectForTier(RouteRequest{Tier: "deep", Harness: "codex", Candidates: []TierCandidate{luna, astra}})
	if err != nil || dec.Selected.Model != CodexModel || len(dec.Alternates) != 0 {
		t.Fatalf("selected %+v, %v", dec, err)
	}
	if _, err := NewStore("").SelectForTier(RouteRequest{Tier: "deep", Harness: "codex", Candidates: []TierCandidate{luna}}); err == nil {
		t.Fatal("selected a Codex model other than Astra")
	}
}
