package shell

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
)

func TestModelRepositoryPerAccountDiscoveryEffortFilteringAndEnableToggle(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "ApexCode")
	hm := NewHarnessManager(stateDir, nil)

	binPath := filepath.Join(t.TempDir(), "agy-acp")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hm.mu.Lock()
	hm.installs["agy"] = persistedHarnessInstall{Installed: true, BinPath: binPath}
	hm.mu.Unlock()

	acc1, err := hm.AddAccount("agy", "Personal")
	if err != nil {
		t.Fatalf("AddAccount Personal: %v", err)
	}
	acc2, err := hm.AddAccount("agy", "Work")
	if err != nil {
		t.Fatalf("AddAccount Work: %v", err)
	}

	// Initial list has NO curated/seeded models before discovery.
	snap0 := hm.ListModels()
	for _, p := range snap0.Providers {
		if len(p.Models) != 0 {
			t.Fatalf("expected 0 curated models for %s before discovery, got %+v", p.HarnessID, p.Models)
		}
	}

	// Reject standalone effort levels in AddCustomModel.
	for _, bad := range []string{"high", "Medium", "xhigh", "max", "default"} {
		if _, err := hm.AddCustomModel("agy", acc1.ID, bad, ""); !errors.Is(err, ErrEffortOnlyModelID) {
			t.Fatalf("expected ErrEffortOnlyModelID for %q, got %v", bad, err)
		}
	}

	// Probe acc1 (Personal): reports effort variants of gemini-4-neon + effort-only junk.
	hm.probeModels = func(_ context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{
			CurrentModelID: "gemini-4-neon-medium",
			AvailableModels: []acp.ModelInfo{
				{ModelID: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)"},
				{ModelID: "gemini-4-neon-xhigh", Name: "Gemini 4 Neon (XHigh)"},
				{ModelID: "gemini-4-neon-medium", Name: "Gemini 4 Neon (Medium)"},
				{ModelID: "gemini-4-neon-low", Name: "Gemini 4 Neon (Low)"},
				{ModelID: "high", Name: "High"},
			},
		}, nil
	}
	if _, err := hm.DiscoverModels(context.Background(), "agy", acc1.ID); err != nil {
		t.Fatalf("DiscoverModels acc1: %v", err)
	}

	// Probe acc2 (Work): reports a different model (gemini-4-carbon).
	hm.probeModels = func(_ context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{
			CurrentModelID: "gemini-4-carbon-high",
			AvailableModels: []acp.ModelInfo{
				{ModelID: "gemini-4-carbon-high", Name: "Gemini 4 Carbon (High)"},
			},
		}, nil
	}
	if _, err := hm.DiscoverModels(context.Background(), "agy", acc2.ID); err != nil {
		t.Fatalf("DiscoverModels acc2: %v", err)
	}

	// Disable gemini-4-neon on acc1 and verify state persists across a re-probe.
	if _, err := hm.SetModelEnabled("agy", acc1.ID, "gemini-4-neon", false); err != nil {
		t.Fatalf("SetModelEnabled: %v", err)
	}
	hm.probeModels = func(_ context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{
			CurrentModelID: "gemini-4-neon-medium",
			AvailableModels: []acp.ModelInfo{
				{ModelID: "gemini-4-neon-medium", Name: "Gemini 4 Neon (Medium)"},
				{ModelID: "gemini-4-neon-low", Name: "Gemini 4 Neon (Low)"},
				{ModelID: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)"},
				{ModelID: "gemini-4-neon-xhigh", Name: "Gemini 4 Neon (XHigh)"},
			},
		}, nil
	}
	snapAcc1, err := hm.DiscoverModels(context.Background(), "agy", acc1.ID)
	if err != nil {
		t.Fatalf("re-probe acc1: %v", err)
	}
	var activeAgy ProviderModelCatalog
	for _, p := range snapAcc1.Providers {
		if p.HarnessID == "agy" {
			activeAgy = p
		}
	}
	wantEfforts := []string{"low", "medium", "high", "xhigh"}
	if activeAgy.AccountID != acc1.ID || len(activeAgy.Models) != 1 || activeAgy.Models[0].Enabled || !slices.Equal(activeAgy.Models[0].Efforts, wantEfforts) {
		t.Fatalf("expected acc1 active catalog with disabled gemini-4-neon, got %+v", activeAgy)
	}

	// Switching active account to acc2 immediately switches active provider models to Work's catalog!
	if err := hm.SetActiveAccount("agy", acc2.ID); err != nil {
		t.Fatalf("SetActiveAccount acc2: %v", err)
	}
	snapAcc2 := hm.ListModels()
	for _, p := range snapAcc2.Providers {
		if p.HarnessID == "agy" {
			if p.AccountID != acc2.ID || len(p.Models) != 1 || p.Models[0].ID != "gemini-4-carbon" || !p.Models[0].Enabled {
				t.Fatalf("expected acc2 catalog with enabled gemini-4-carbon, got %+v", p)
			}
		}
	}
}

func effortOption(current string, values ...string) acp.ConfigOption {
	o := acp.ConfigOption{ID: "reasoning_effort", Category: "thought_level", CurrentValue: current}
	for _, v := range values {
		o.Options = append(o.Options, acp.ConfigOptionValue{Value: v, Name: v})
	}
	return o
}

func modelOption(current string, values ...string) acp.ConfigOption {
	o := acp.ConfigOption{ID: "model", Category: "model", CurrentValue: current}
	for _, v := range values {
		o.Options = append(o.Options, acp.ConfigOptionValue{Value: v, Name: v})
	}
	return o
}

func scannedEfforts(state *acp.SessionModelState) map[string][]string {
	models, _ := scanACPModels(state, "")
	out := map[string][]string{}
	for _, m := range models {
		out[m.ID] = m.Efforts
	}
	return out
}

func wantEfforts(t *testing.T, got, want map[string][]string) {
	t.Helper()
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("efforts = %v, want %v", got, want)
	}
}

func TestMergeConfigOptionModelsKeepsEffortsOnCurrentModel(t *testing.T) {
	opts := []acp.ConfigOption{modelOption("a", "a", "b", "c"), effortOption("high", "high", "persistent")}
	wantEfforts(t, scannedEfforts(mergeConfigOptionModels(nil, opts)),
		map[string][]string{"a": {"high", "persistent"}, "b": nil, "c": nil})

	// The current model is already listed, and another one reports its own efforts.
	legacy := &acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{
		{ModelID: "a", Name: "a"}, {ModelID: "b", Name: "b", Efforts: []string{"low"}},
	}}
	wantEfforts(t, scannedEfforts(mergeConfigOptionModels(legacy, opts)),
		map[string][]string{"a": {"high", "persistent"}, "b": {"low"}, "c": nil})
}

// scriptedModels answers a model selection with the configOptions scripted for it, or an error without any.
type scriptedModels struct {
	replies  map[string][]acp.ConfigOption
	selected []string
}

func (s *scriptedModels) SetConfigOption(_ context.Context, _, _, value string) ([]acp.ConfigOption, error) {
	s.selected = append(s.selected, value)
	if r, ok := s.replies[value]; ok {
		return r, nil
	}
	return nil, errors.New("rejected")
}

func TestProbeModelEffortsRecordsEachModelsOwn(t *testing.T) {
	names := []string{"a", "b", "rejected", "stuck", "bare"}
	opts := []acp.ConfigOption{modelOption("a", names...), effortOption("high", "high", "persistent")}
	client := &scriptedModels{replies: map[string][]acp.ConfigOption{
		"b":     {modelOption("b", names...), effortOption("low", "low", "medium")},
		"stuck": {modelOption("a", names...), effortOption("high", "high", "persistent")},
		"bare":  {modelOption("bare", names...)},
	}}
	state := mergeConfigOptionModels(nil, opts)
	probeModelEfforts(context.Background(), client, "s", opts, state)
	wantEfforts(t, scannedEfforts(state), map[string][]string{
		"a": {"high", "persistent"}, "b": {"low", "medium"}, "rejected": nil, "stuck": nil, "bare": nil,
	})
	if want := []string{"b", "rejected", "stuck", "bare", "a"}; !slices.Equal(client.selected, want) {
		t.Errorf("selected %v, want %v", client.selected, want)
	}

	done, cancel := context.WithCancel(context.Background())
	cancel()
	client.selected = nil
	probeModelEfforts(done, client, "s", opts, mergeConfigOptionModels(nil, opts))
	if len(client.selected) != 0 {
		t.Errorf("selected %v after the context ended", client.selected)
	}
}

func TestProbeProviderModelsSelectsEachModel(t *testing.T) {
	all := []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}
	for _, tc := range []struct {
		env   string
		other []string
	}{
		{"", all},
		{acptest.EnvRejectOption + "=model", nil},
		{acptest.EnvStuckOption + "=model", nil},
	} {
		env := []string{acptest.EnvCodexOptions + "=gpt-6.3-astra,high,off"}
		if tc.env != "" {
			env = append(env, tc.env)
		}
		state, err := defaultProbeProviderModels(t.Context(),
			acp.AgentConfig{ID: "codex", Command: acptest.Command(), Args: acptest.Args(), Env: acptest.Env(env...)})
		if err != nil {
			t.Fatal(err)
		}
		got := scannedEfforts(state)
		if !slices.Equal(got["gpt-6.3-astra"], all) || !slices.Equal(got["gpt-6.2-astra"], tc.other) {
			t.Errorf("%q: efforts = %v", tc.env, got)
		}
	}
}

func TestModelRepositoryDropsCopiedEffortsOfOlderCatalogs(t *testing.T) {
	dir := t.TempDir()
	const stale = `{"version":2,"accounts":{
		"codex:":{"harnessId":"codex","currentModelId":"gpt-6.3-astra","models":[
			{"id":"gpt-6.3-astra","name":"a","source":"acp","enabled":true,"efforts":["high","persistent"]},
			{"id":"gpt-6.2-astra","name":"b","source":"acp","enabled":false,"efforts":["high","persistent"]},
			{"id":"mine","name":"mine","source":"custom","enabled":true,"efforts":["persistent"]}]},
		"claude:":{"harnessId":"claude","currentModelId":"opus","models":[
			{"id":"opus","name":"opus","source":"acp","enabled":true,"efforts":["high","max"]},
			{"id":"sonnet","name":"sonnet","source":"acp","enabled":true,"efforts":["high","max"]}]}}}`
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	hm := NewHarnessManager(dir, nil)
	check := func(snap ModelRepositorySnapshot) {
		t.Helper()
		if snap.Version != 3 {
			t.Errorf("snapshot version %d", snap.Version)
		}
		want := map[string]map[string][]string{
			"codex":  {"gpt-6.3-astra": {"high"}, "gpt-6.2-astra": nil, "mine": {"persistent"}},
			"claude": {"opus": {"high", "max"}, "sonnet": nil},
		}
		for _, p := range snap.Providers {
			if w, ok := want[p.HarnessID]; ok {
				got := map[string][]string{}
				for _, m := range p.Models {
					got[m.ID] = m.Efforts
				}
				wantEfforts(t, got, w)
			}
		}
	}
	hm.mu.Lock()
	hm.accounts, hm.activeAccounts = nil, map[string]string{}
	hm.mu.Unlock()
	check(hm.ListModels())

	snap, err := hm.SetModelEnabled("codex", "", "gpt-6.2-astra", true)
	if err != nil {
		t.Fatal(err)
	}
	check(snap)
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"version": 3`) {
		t.Fatalf("saved %s, %v", data, err)
	}
}

// cancellingModels cancels the probe while it selects model b, and records each request and whether its context was
// still live.
type cancellingModels struct {
	cancel   context.CancelFunc
	selected []string
}

func (s *cancellingModels) SetConfigOption(ctx context.Context, _, _, value string) ([]acp.ConfigOption, error) {
	if value == "b" {
		s.selected = append(s.selected, value)
		s.cancel()
		return nil, ctx.Err()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.selected = append(s.selected, value)
	return nil, nil
}

func TestProbeCancelledRestoresModelAndKeepsCatalog(t *testing.T) {
	hm := NewHarnessManager(filepath.Join(t.TempDir(), "ApexCode"), nil)
	binPath := filepath.Join(t.TempDir(), "agy-acp")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hm.mu.Lock()
	hm.installs["agy"] = persistedHarnessInstall{Installed: true, BinPath: binPath}
	hm.mu.Unlock()
	acc, err := hm.AddAccount("agy", "Personal")
	if err != nil {
		t.Fatal(err)
	}
	catalog := func() ProviderModelCatalog {
		snap, err := hm.DiscoverModels(context.Background(), "agy", acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(snap.Accounts, func(c ProviderModelCatalog) bool { return c.AccountID == acc.ID })
		return snap.Accounts[i]
	}
	hm.probeModels = func(context.Context, acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{
			{ModelID: "a"}, {ModelID: "b:high"}, {ModelID: "c:low"},
		}}, nil
	}
	good := catalog()

	client := &cancellingModels{}
	hm.probeModels = func(ctx context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		ctx, client.cancel = context.WithCancel(ctx)
		// The option reports no current value, so the legacy current model is the one to restore.
		opts := []acp.ConfigOption{modelOption("", "a", "b", "c")}
		state := &acp.SessionModelState{CurrentModelID: "a"}
		if err := probeModelEfforts(ctx, client, "s", opts, state); err != nil {
			return nil, err
		}
		return state, nil
	}
	got := catalog()
	if want := []string{"b", "a"}; !slices.Equal(client.selected, want) {
		t.Errorf("selected %v, want %v", client.selected, want)
	}
	if got.ProbeError != context.Canceled.Error() {
		t.Errorf("probe error = %q", got.ProbeError)
	}
	if !reflect.DeepEqual(got.Models, good.Models) {
		t.Errorf("models = %+v, want %+v", got.Models, good.Models)
	}
}

// renamingModels renames its model option once another model is selected.
type renamingModels struct{ requests []string }

func (s *renamingModels) SetConfigOption(_ context.Context, _, configID, value string) ([]acp.ConfigOption, error) {
	s.requests = append(s.requests, configID+"="+value)
	o := modelOption(value, "a", "b", "B")
	o.ID = "model2"
	return []acp.ConfigOption{o, effortOption("low", "low")}, nil
}

func TestProbeModelWithoutInitialEffortOption(t *testing.T) {
	opts := []acp.ConfigOption{modelOption("a", "a", "b", "B")}
	legacy := &acp.SessionModelState{CurrentModelID: "b"}
	state := mergeConfigOptionModels(legacy, opts)
	if state.CurrentModelID != "a" {
		t.Errorf("current = %q", state.CurrentModelID)
	}
	client := &renamingModels{}
	if err := probeModelEfforts(context.Background(), client, "s", opts, state); err != nil {
		t.Fatal(err)
	}
	efforts := scannedEfforts(state)
	if len(efforts["a"]) != 0 || !slices.Equal(efforts["b"], []string{"low"}) {
		t.Errorf("efforts = %v", efforts)
	}
	if want := []string{"model=b", "model2=a"}; !slices.Equal(client.requests, want) {
		t.Errorf("requests %v, want %v", client.requests, want)
	}
}

func TestDropCopiedEffortsStripsEmbeddedLabels(t *testing.T) {
	accounts := map[string]ProviderModelCatalog{"codex:x": {HarnessID: "codex", CurrentModelID: "a", Models: []RegisteredModel{
		{ID: "a:persistent", Name: "A (Persistent)", Source: ModelSourceACP, Efforts: []string{"high"}},
		{ID: "b:persistent", Name: "B", Source: ModelSourceACP},
		{ID: "c", Name: "C (Persistent)", Source: ModelSourceACP},
		{ID: "d:high", Name: "D (High)", Source: ModelSourceACP},
		{ID: "mine:persistent", Name: "Mine", Source: ModelSourceCustom},
	}}}
	dropCopiedEfforts(accounts)
	spec, _ := findHarnessSpec("codex")
	got := map[string][]string{}
	for _, m := range buildAccountCatalog(spec, "x", "", accounts["codex:x"], true).Models {
		got[m.ID] = m.Efforts
	}
	wantEfforts(t, got, map[string][]string{
		"a": {"high"}, "b": nil, "c": nil, "d": nil, "mine": {"persistent"},
	})
}

// envSlowProbe runs the test binary as an agent that reports the efforts of model b and never answers a selection of c.
const envSlowProbe = "APEX_TEST_SLOW_PROBE"

func init() {
	if os.Getenv(envSlowProbe) == "" {
		return
	}
	options := func(model string, efforts ...string) []acp.ConfigOption {
		return []acp.ConfigOption{modelOption(model, "a", "b", "c", "d"), effortOption(efforts[0], efforts...)}
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Value string `json:"value"`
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
			result["sessionId"] = "slow-1"
			result["configOptions"] = options("a", "medium", "high")
		case "session/set_config_option":
			switch m.Params.Value {
			case "c":
				continue
			case "b":
				result["configOptions"] = options("b", "low")
			default:
				result["configOptions"] = options(m.Params.Value, "medium", "high")
			}
		}
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}
}

// discoveryFixture is a manager with one agy account whose probe the test supplies.
func discoveryFixture(t *testing.T) (*HarnessManager, string, func() ProviderModelCatalog) {
	t.Helper()
	hm := NewHarnessManager(filepath.Join(t.TempDir(), "ApexCode"), nil)
	binPath := filepath.Join(t.TempDir(), "agy-acp")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hm.mu.Lock()
	hm.installs["agy"] = persistedHarnessInstall{Installed: true, BinPath: binPath}
	hm.mu.Unlock()
	acc, err := hm.AddAccount("agy", "Personal")
	if err != nil {
		t.Fatal(err)
	}
	return hm, acc.ID, func() ProviderModelCatalog {
		t.Helper()
		snap, err := hm.DiscoverModels(context.Background(), "agy", acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(snap.Accounts, func(c ProviderModelCatalog) bool { return c.AccountID == acc.ID })
		return snap.Accounts[i]
	}
}

func TestProbeTimeoutSavesWhatItRead(t *testing.T) {
	hm, accountID, catalog := discoveryFixture(t)
	hm.probeModels = func(context.Context, acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{
			{ModelID: "a"}, {ModelID: "b"}, {ModelID: "d:max"}, {ModelID: "gone"},
		}}, nil
	}
	catalog()
	if _, err := hm.SetModelEnabled("agy", accountID, "b", false); err != nil {
		t.Fatal(err)
	}
	if _, err := hm.AddCustomModel("agy", accountID, "mine", ""); err != nil {
		t.Fatal(err)
	}

	hm.probeModels = func(ctx context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return defaultProbeProviderModels(ctx, acp.AgentConfig{ID: "agy", Command: acptest.Command(),
			Args: acptest.Args(), Env: []string{envSlowProbe + "=1", "GORACE=atexit_sleep_ms=0"}})
	}
	got := catalog()
	if !strings.Contains(got.ProbeError, context.DeadlineExceeded.Error()) {
		t.Errorf("probe error = %q", got.ProbeError)
	}
	efforts, enabled := map[string][]string{}, map[string]bool{}
	for _, m := range got.Models {
		efforts[m.ID], enabled[m.ID] = m.Efforts, m.Enabled
	}
	wantEfforts(t, efforts, map[string][]string{"a": {"medium", "high"}, "b": {"low"}, "c": nil, "d": nil, "mine": nil})
	for _, id := range []string{"c", "d"} {
		if efforts[id] != nil {
			t.Errorf("%s: efforts = %#v, want nil", id, efforts[id])
		}
	}
	if enabled["b"] || !enabled["mine"] {
		t.Errorf("enabled = %v", enabled)
	}
}

// tierLockedModels changes the model and only then fails on the service tier, and can fail to put the model back.
type tierLockedModels struct {
	selected  []string
	err       error
	restoreOK bool
}

func (s *tierLockedModels) SetConfigOption(_ context.Context, _, _, value string) ([]acp.ConfigOption, error) {
	s.selected = append(s.selected, value)
	if value != "a" {
		return nil, s.err
	}
	if s.restoreOK {
		return nil, nil
	}
	return nil, errRestore
}

var errRestore = errors.New("restore failed")

func TestProbeRestoresAndReportsFailures(t *testing.T) {
	opts := []acp.ConfigOption{modelOption("a", "a", "b")}
	for _, tc := range []struct {
		name string
		err  error
		ok   bool
		want []error
	}{
		{"tier locked", acp.ErrServiceTierLocked, true, []error{acp.ErrServiceTierLocked}},
		{"tier locked, not restored", acp.ErrServiceTierLocked, false, []error{acp.ErrServiceTierLocked, errRestore}},
		{"reply lost, not restored", errors.New("lost"), false, []error{errRestore}},
		{"refused", &acp.Error{Code: -32602, Message: "no"}, false, nil},
	} {
		client := &tierLockedModels{err: tc.err, restoreOK: tc.ok}
		err := probeModelEfforts(context.Background(), client, "s", opts, mergeConfigOptionModels(nil, opts))
		if (err == nil) != (tc.want == nil) {
			t.Errorf("%s: error = %v", tc.name, err)
		}
		for _, want := range tc.want {
			if !errors.Is(err, want) {
				t.Errorf("%s: error = %v, want %v", tc.name, err, want)
			}
		}
		if want := []string{"b", "a"}; !slices.Equal(client.selected, want) {
			t.Errorf("%s: selected %v, want %v", tc.name, client.selected, want)
		}
	}

	// Without a current model none could be put back.
	client := &tierLockedModels{}
	unknown := []acp.ConfigOption{modelOption("", "a", "b")}
	if err := probeModelEfforts(context.Background(), client, "s", unknown, &acp.SessionModelState{}); err != nil || client.selected != nil {
		t.Errorf("selected %v, error %v", client.selected, err)
	}
}

func TestProbeTierLockedKeepsCatalog(t *testing.T) {
	hm, _, catalog := discoveryFixture(t)
	hm.probeModels = func(context.Context, acp.AgentConfig) (*acp.SessionModelState, error) {
		return &acp.SessionModelState{CurrentModelID: "a", AvailableModels: []acp.ModelInfo{{ModelID: "a"}, {ModelID: "b:high"}}}, nil
	}
	good := catalog()
	hm.probeModels = func(context.Context, acp.AgentConfig) (*acp.SessionModelState, error) {
		return nil, errors.Join(context.DeadlineExceeded, acp.ErrServiceTierLocked)
	}
	got := catalog()
	if !strings.Contains(got.ProbeError, acp.ErrServiceTierLocked.Error()) || !reflect.DeepEqual(got.Models, good.Models) {
		t.Errorf("probe error = %q, models = %+v", got.ProbeError, got.Models)
	}
}
