package shell

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"apex/app/internal/acp"
	"apex/internal/quota"
)

// modelsRepoVersion is the models.json schema. Before 3 discovery copied the current model's efforts onto every model.
const modelsRepoVersion = 3

// EventModelsChanged broadcasts updated Model Repository snapshots across open windows.
const EventModelsChanged = "models:changed"

var (
	ErrEmptyModelID      = errors.New("model id cannot be empty")
	ErrEffortOnlyModelID = errors.New("effort level cannot be registered as a model")
)

// ModelSource identifies where a registered model entry originated.
// Models are never curated or seeded: only live ACP discovery ("acp") and explicit user entries ("custom") exist.
type ModelSource string

const (
	ModelSourceACP    ModelSource = "acp"    // live-reported by ACP session/new availableModels
	ModelSourceCustom ModelSource = "custom" // user-registered custom model
)

// RegisteredModel is one deduplicated base model entry under an account in the Model Repository.
// Effort-level variants reported by an ACP (e.g. "gemini-4-neon-high", "Gemini 4 Neon (Medium)") are folded into
// a single RegisteredModel with its discovered Efforts slice. Enabled controls whether ApexCode offers the model.
type RegisteredModel struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Source  ModelSource `json:"source"`
	Enabled bool        `json:"enabled"`
	Efforts []string    `json:"efforts,omitempty"`
	SeenAt  string      `json:"seenAt,omitempty"`
}

// ProviderModelCatalog holds one signed-in account's discovered and custom models plus probe/drift metadata.
type ProviderModelCatalog struct {
	HarnessID      string            `json:"harnessId"`
	AccountID      string            `json:"accountId,omitempty"`
	AccountLabel   string            `json:"accountLabel,omitempty"`
	Name           string            `json:"name"`
	Badge          string            `json:"badge"`
	CurrentModelID string            `json:"currentModelId,omitempty"`
	LastProbedAt   string            `json:"lastProbedAt,omitempty"`
	ProbeError     string            `json:"probeError,omitempty"`
	DriftDetected  bool              `json:"driftDetected,omitempty"`
	DriftSummary   string            `json:"driftSummary,omitempty"`
	Models         []RegisteredModel `json:"models"`
}

// ModelRepositorySnapshot is the persisted and wire-exposed Model Repository (<stateDir>/models.json).
// Providers holds each provider's active-account catalog (used by Launcher and Per-ACP Settings); Accounts holds
// every account-scoped catalog.
type ModelRepositorySnapshot struct {
	Version   int                    `json:"version"`
	Path      string                 `json:"path"`
	UpdatedAt string                 `json:"updatedAt,omitempty"`
	Providers []ProviderModelCatalog `json:"providers"`
	Accounts  []ProviderModelCatalog `json:"accounts,omitempty"`
}

type persistedModelRepo struct {
	Version   int                             `json:"version"`
	UpdatedAt string                          `json:"updatedAt,omitempty"`
	Accounts  map[string]ProviderModelCatalog `json:"accounts"`
}

func accountCatalogKey(harnessID, accountID string) string {
	return strings.TrimSpace(harnessID) + ":" + strings.TrimSpace(accountID)
}

var effortRank = map[string]int{
	"low":        1,
	"medium":     2,
	"high":       3,
	"xhigh":      4,
	"max":        5,
	"ultra":      6,
	"persistent": 7,
}

func sortEfforts(efforts []string) []string {
	if len(efforts) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(efforts))
	out := make([]string, 0, len(efforts))
	for _, raw := range efforts {
		e := NormalizeEffort(raw)
		if e == "" || seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b string) int {
		ra, rb := effortRank[a], effortRank[b]
		if ra != rb {
			return ra - rb
		}
		return strings.Compare(a, b)
	})
	return out
}

// isEffortOnly returns true if s is purely an effort/thinking modifier rather than a real model identifier.
func isEffortOnly(s string) bool {
	trimmed := strings.TrimSpace(strings.Trim(s, "()[]{}:-_ "))
	if trimmed == "" {
		return true
	}
	if NormalizeEffort(trimmed) != "" {
		return true
	}
	switch strings.ToLower(trimmed) {
	case "default", "auto", "thinking", "minimal", "none", "effort", "standard", "fast":
		return true
	default:
		return false
	}
}

// stripEffortLabel removes trailing effort qualifiers from a display name or model ID and returns (base, effort).
func stripEffortLabel(raw string) (string, string) {
	base, effort := SplitModelAndEffort(raw, "")
	for _, suffix := range []string{"(thinking)", "(minimal)", "-thinking", "_thinking", ":thinking"} {
		lower := strings.ToLower(base)
		if strings.HasSuffix(lower, suffix) {
			trimmed := strings.TrimSpace(base[:len(base)-len(suffix)])
			if trimmed != "" {
				base = trimmed
			}
		}
	}
	if effort == "" {
		if idx := strings.LastIndex(base, "_"); idx > 0 {
			if e := NormalizeEffort(base[idx+1:]); e != "" {
				if prefix := strings.TrimSpace(base[:idx]); prefix != "" {
					base, effort = prefix, e
				}
			}
		}
	}
	return strings.TrimSpace(base), effort
}

// scanACPModels normalizes raw ACP SessionModelState entries, filtering out effort-only entries and folding
// effort-level variants (e.g. gemini-4-neon-high / gemini-4-neon-low) into a single base RegisteredModel with Efforts.
func scanACPModels(state *acp.SessionModelState, nowStr string) ([]RegisteredModel, string) {
	if state == nil {
		return nil, ""
	}
	currentBase := ""
	if cur := strings.TrimSpace(state.CurrentModelID); cur != "" {
		base, _ := stripEffortLabel(cur)
		if !isEffortOnly(base) {
			currentBase = base
		}
	}

	type grouped struct {
		model   RegisteredModel
		efforts map[string]bool
	}
	var order []string
	byKey := map[string]*grouped{}

	addEntry := func(rawID, rawName string) {
		rawID = strings.TrimSpace(rawID)
		rawName = strings.TrimSpace(rawName)
		if rawID == "" || isEffortOnly(rawID) {
			return
		}
		baseID, idEffort := stripEffortLabel(rawID)
		if baseID == "" || isEffortOnly(baseID) {
			return
		}
		baseName, nameEffort := stripEffortLabel(rawName)
		if baseName == "" || isEffortOnly(baseName) {
			baseName = baseID
		}
		effort := idEffort
		if effort == "" {
			effort = nameEffort
		}

		key := strings.ToLower(baseID)
		g, exists := byKey[key]
		if !exists {
			g = &grouped{
				model: RegisteredModel{
					ID:      baseID,
					Name:    baseName,
					Source:  ModelSourceACP,
					Enabled: true,
					SeenAt:  nowStr,
				},
				efforts: map[string]bool{},
			}
			byKey[key] = g
			order = append(order, key)
		} else if g.model.Name == g.model.ID && baseName != baseID {
			g.model.Name = baseName
		}
		if effort != "" {
			g.efforts[effort] = true
		}
	}

	for _, mi := range state.AvailableModels {
		addEntry(mi.ModelID, mi.Name)
	}
	if cur := strings.TrimSpace(state.CurrentModelID); cur != "" {
		addEntry(cur, "")
	}

	out := make([]RegisteredModel, 0, len(order))
	for _, key := range order {
		g := byKey[key]
		if len(g.efforts) > 0 {
			effList := make([]string, 0, len(g.efforts))
			for e := range g.efforts {
				effList = append(effList, e)
			}
			g.model.Efforts = sortEfforts(effList)
		}
		out = append(out, g.model)
	}
	return out, currentBase
}

func (m *HarnessManager) modelsRepoPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "models.json")
}

func (m *HarnessManager) loadModelRepoLocked() persistedModelRepo {
	repo := persistedModelRepo{
		Version:  modelsRepoVersion,
		Accounts: map[string]ProviderModelCatalog{},
	}
	path := m.modelsRepoPath()
	if path == "" {
		return repo
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return repo
	}
	var parsed persistedModelRepo
	if err := json.Unmarshal(data, &parsed); err != nil {
		return repo
	}
	if parsed.Accounts == nil {
		parsed.Accounts = map[string]ProviderModelCatalog{}
	}
	if parsed.Version < modelsRepoVersion {
		dropCopiedEfforts(parsed.Accounts)
		parsed.Version = modelsRepoVersion
	}
	return parsed
}

// dropCopiedEfforts removes the efforts a catalog older than version 3 cannot vouch for: those of every discovered model
// but the current one, and persistent on every discovered Codex model, including those an ID or name spells out. The
// next probe records them again.
func dropCopiedEfforts(accounts map[string]ProviderModelCatalog) {
	for key, cat := range accounts {
		harness, _, _ := strings.Cut(key, ":")
		codex := quota.NormalizeHarness(harness) == quota.HarnessCodex
		current := modelKey(cat.CurrentModelID)
		for i := range cat.Models {
			rm := &cat.Models[i]
			if rm.Source != ModelSourceACP {
				continue
			}
			if current == "" || modelKey(rm.ID) != current {
				rm.Efforts = nil
				rm.ID = withoutEffortLabel(rm.ID, "")
				rm.Name = withoutEffortLabel(rm.Name, "")
			} else if codex {
				rm.ID = withoutEffortLabel(rm.ID, quota.EffortPersistent)
				rm.Name = withoutEffortLabel(rm.Name, quota.EffortPersistent)
				rm.Efforts = slices.DeleteFunc(rm.Efforts, func(e string) bool {
					return NormalizeEffort(e) == quota.EffortPersistent
				})
			}
		}
	}
}

// withoutEffortLabel strips the effort embedded in a model ID or name, or only the given one.
func withoutEffortLabel(raw, only string) string {
	base, effort := stripEffortLabel(raw)
	if base == "" || effort == "" || (only != "" && NormalizeEffort(effort) != only) {
		return raw
	}
	return base
}

func (m *HarnessManager) saveModelRepoLocked(repo persistedModelRepo) error {
	path := m.modelsRepoPath()
	if path == "" {
		return nil
	}
	repo.Version = modelsRepoVersion
	repo.UpdatedAt = m.now().UTC().Format(time.RFC3339)
	return writeAtomicJSON(path, repo)
}

// resolveAccountForModelsLocked returns the id and label of an account, or of the default one. After an error they come
// from what was read last, which is good enough to look at the models but not to change them.
func (m *HarnessManager) resolveAccountForModelsLocked(harnessID, accountID string) (id, label string, err error) {
	err = m.reloadLocked()
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		accountID = strings.TrimSpace(m.activeAccounts[harnessID])
	}
	for _, acc := range m.accounts {
		if acc.Harness == harnessID && (accountID == "" || acc.ID == accountID) {
			return acc.ID, acc.Label, err
		}
	}
	return accountID, "", err
}

func buildAccountCatalog(spec harnessSpec, accountID, accountLabel string, saved ProviderModelCatalog, hasSaved bool) ProviderModelCatalog {
	cat := ProviderModelCatalog{
		HarnessID:    spec.id,
		AccountID:    accountID,
		AccountLabel: accountLabel,
		Name:         spec.name,
		Badge:        spec.badge,
		Models:       []RegisteredModel{},
	}
	if hasSaved {
		if cur := strings.TrimSpace(saved.CurrentModelID); cur != "" {
			if baseCur, _ := stripEffortLabel(cur); baseCur != "" && !isEffortOnly(baseCur) {
				cat.CurrentModelID = baseCur
			} else {
				cat.CurrentModelID = cur
			}
		}
		cat.LastProbedAt = saved.LastProbedAt
		cat.ProbeError = saved.ProbeError
		cat.DriftDetected = saved.DriftDetected
		cat.DriftSummary = saved.DriftSummary
		idxByKey := map[string]int{}
		for _, rm := range saved.Models {
			if rm.Source != ModelSourceACP && rm.Source != ModelSourceCustom {
				continue
			}
			if isEffortOnly(rm.ID) {
				continue
			}
			baseID, idEff := stripEffortLabel(rm.ID)
			if baseID == "" || isEffortOnly(baseID) {
				continue
			}
			baseName, nameEff := stripEffortLabel(rm.Name)
			if baseName == "" || isEffortOnly(baseName) {
				baseName = baseID
			}
			mergedEfforts := append([]string(nil), rm.Efforts...)
			if idEff != "" {
				mergedEfforts = append(mergedEfforts, idEff)
			}
			if nameEff != "" {
				mergedEfforts = append(mergedEfforts, nameEff)
			}
			key := strings.ToLower(baseID)
			if existingIdx, ok := idxByKey[key]; ok {
				ex := &cat.Models[existingIdx]
				ex.Efforts = sortEfforts(append(ex.Efforts, mergedEfforts...))
				ex.Enabled = ex.Enabled || rm.Enabled
				if ex.Name == ex.ID && baseName != baseID {
					ex.Name = baseName
				}
				continue
			}
			rm.ID = baseID
			rm.Name = baseName
			rm.Efforts = sortEfforts(mergedEfforts)
			idxByKey[key] = len(cat.Models)
			cat.Models = append(cat.Models, rm)
		}
	}
	return cat
}

// ListModels returns the current Model Repository snapshot: each provider's active-account catalog plus every
// per-account catalog.
func (m *HarnessManager) ListModels() ModelRepositorySnapshot {
	m.mu.Lock()
	repo := m.loadModelRepoLocked()
	path := m.modelsRepoPath()
	activeByHarness := make(map[string]struct{ id, label string }, len(managedHarnessSpecs))
	for _, spec := range managedHarnessSpecs {
		id, label, _ := m.resolveAccountForModelsLocked(spec.id, "")
		activeByHarness[spec.id] = struct{ id, label string }{id: id, label: label}
	}
	allAccounts := slices.Clone(m.accounts)
	m.mu.Unlock()

	providers := make([]ProviderModelCatalog, 0, len(managedHarnessSpecs))
	for _, spec := range managedHarnessSpecs {
		act := activeByHarness[spec.id]
		key := accountCatalogKey(spec.id, act.id)
		saved, ok := repo.Accounts[key]
		providers = append(providers, buildAccountCatalog(spec, act.id, act.label, saved, ok))
	}

	accounts := make([]ProviderModelCatalog, 0, len(allAccounts))
	for _, acc := range allAccounts {
		spec, ok := findHarnessSpec(acc.Harness)
		if !ok {
			continue
		}
		key := accountCatalogKey(spec.id, acc.ID)
		saved, hasSaved := repo.Accounts[key]
		accounts = append(accounts, buildAccountCatalog(spec, acc.ID, acc.Label, saved, hasSaved))
	}

	return ModelRepositorySnapshot{
		Version:   modelsRepoVersion,
		Path:      path,
		UpdatedAt: repo.UpdatedAt,
		Providers: providers,
		Accounts:  accounts,
	}
}

func (m *HarnessManager) emitModels() {
	if m.emitter != nil {
		m.emitter.Emit(EventModelsChanged, m.ListModels())
	}
}

func findHarnessSpec(id string) (harnessSpec, bool) {
	for _, s := range managedHarnessSpecs {
		if s.id == id {
			return s, true
		}
	}
	return harnessSpec{}, false
}

type noopACPHandler struct{}

func (noopACPHandler) SessionUpdate(acp.SessionNotification) {}
func (noopACPHandler) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeCancelled}}, nil
}

// defaultProbeProviderModels launches the ACP harness briefly (initialize + session/new) to read its reported
// availableModels and configOptions (model / thought_level).
func defaultProbeProviderModels(ctx context.Context, cfg acp.AgentConfig) (*acp.SessionModelState, error) {
	tmpDir, err := os.MkdirTemp("", "apexcode-model-probe-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	if cfg.ID == "vibe" {
		// Otherwise Vibe starts the MCP servers of the user's config just to list the models.
		cfg.Env = append(slices.Clone(cfg.Env), "VIBE_ENABLE_MCP=false", "VIBE_ENABLE_CONNECTORS=false")
	}
	cfg.OwnProcessTree = true
	client, err := acp.Start(cfg, tmpDir, noopACPHandler{})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	initResp, err := client.Initialize(ctx, ClientInfo)
	if err != nil {
		return nil, err
	}
	sess, err := client.NewSession(ctx, tmpDir)
	if err != nil {
		return nil, err
	}
	if initResp.SupportsSessionClose() && sess.SessionID != "" {
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = client.CloseSession(closeCtx, sess.SessionID)
		}()
	}
	state := mergeConfigOptionModels(sess.Models, sess.ConfigOptions)
	if err := probeModelEfforts(ctx, client, sess.SessionID, sess.ConfigOptions, state); err != nil {
		if probeTimedOut(err) {
			return state, err
		}
		return nil, err
	}
	return state, nil
}

// probeTimedOut reports whether err only says that a probe ran out of time, so what it read until then still holds.
func probeTimedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, acp.ErrServiceTierLocked)
}

type configOptionSetter interface {
	SetConfigOption(ctx context.Context, sessionID, configID, value string) ([]acp.ConfigOption, error)
}

// probeModelEfforts selects each model that has no known efforts and adds to state the ones the agent then reports for
// it. A model the agent does not confirm, or reports no efforts for, stays without any. It selects none unless it knows
// the current one to put back. It returns an error if ctx ends first, since state is then incomplete, if the agent
// leaves the standard service tier, or if a model it may have changed cannot be put back.
func probeModelEfforts(ctx context.Context, client configOptionSetter, sessionID string, opts []acp.ConfigOption, state *acp.SessionModelState) (err error) {
	modelOpt := findConfigOption(opts, "model")
	if state == nil || modelOpt == nil || len(modelOpt.Options) < 2 {
		return ctx.Err()
	}
	known := modelsWithEfforts(state.AvailableModels)
	current := cmp.Or(strings.TrimSpace(modelOpt.CurrentValue), strings.TrimSpace(state.CurrentModelID))
	if current == "" {
		return ctx.Err()
	}
	configID := modelOpt.ID
	// attempted is set once a selection is sent, changed once one may have reached the agent.
	attempted, changed := false, false
	// Some agents remember the last selected model, so put it back even when ctx has ended.
	defer func() {
		if !attempted {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, restoreErr := client.SetConfigOption(restoreCtx, sessionID, configID, current)
		// An agent that refused every selection still has its model, so its refusing this one too says nothing.
		if restoreErr != nil && (changed || errors.Is(restoreErr, acp.ErrServiceTierLocked)) {
			err = errors.Join(err, fmt.Errorf("restore model %s: %w", current, restoreErr))
		}
	}()
	for _, v := range modelOpt.Options {
		if ctx.Err() != nil {
			break
		}
		val := strings.TrimSpace(v.Value)
		if val == "" || isEffortOnly(val) || known[modelKey(val)] || modelKey(val) == modelKey(current) {
			continue
		}
		attempted = true
		next, setErr := client.SetConfigOption(ctx, sessionID, configID, val)
		if errors.Is(setErr, acp.ErrServiceTierLocked) {
			changed = true
			return errors.Join(ctx.Err(), setErr)
		}
		if setErr != nil {
			var refused *acp.Error
			changed = changed || !errors.As(setErr, &refused)
			continue
		}
		changed = true
		got := findConfigOption(next, "model")
		if got == nil {
			continue
		}
		configID = cmp.Or(got.ID, configID)
		if !strings.EqualFold(strings.TrimSpace(got.CurrentValue), val) {
			continue
		}
		known[modelKey(val)] = true
		state.AvailableModels = append(state.AvailableModels,
			effortVariants(val, v.Name, findConfigOption(next, "thought_level", "effort"))...)
	}
	return ctx.Err()
}

// modelKey identifies the base model of an ID or display name.
func modelKey(raw string) string {
	base, _ := stripEffortLabel(strings.TrimSpace(raw))
	return strings.ToLower(base)
}

// modelsWithEfforts is the models that have an effort variant in list.
func modelsWithEfforts(list []acp.ModelInfo) map[string]bool {
	out := map[string]bool{}
	for _, m := range list {
		_, idEffort := stripEffortLabel(m.ModelID)
		_, nameEffort := stripEffortLabel(m.Name)
		if idEffort != "" || nameEffort != "" {
			out[modelKey(m.ModelID)] = true
		}
	}
	return out
}

// effortVariants is a "model:effort" entry for each effort that opt offers.
func effortVariants(model, name string, opt *acp.ConfigOption) []acp.ModelInfo {
	if opt == nil {
		return nil
	}
	if name = strings.TrimSpace(name); name == "" {
		name = model
	}
	var out []acp.ModelInfo
	for _, v := range opt.Options {
		if e := NormalizeEffort(v.Value); e != "" {
			out = append(out, acp.ModelInfo{ModelID: model + ":" + e, Name: name})
		}
	}
	return out
}

// expandModelEfforts adds a "model:effort" variant for each effort that an agent reports per model. scanACPModels folds
// them back into the efforts of that model.
func expandModelEfforts(models *acp.SessionModelState) *acp.SessionModelState {
	if models == nil {
		return nil
	}
	out := *models
	out.AvailableModels = nil
	for _, mi := range models.AvailableModels {
		out.AvailableModels = append(out.AvailableModels, mi)
		for _, raw := range mi.Efforts {
			if e := NormalizeEffort(raw); e != "" {
				out.AvailableModels = append(out.AvailableModels, acp.ModelInfo{ModelID: mi.ModelID + ":" + e, Name: mi.Name})
			}
		}
	}
	return &out
}

// mergeConfigOptionModels extracts model and effort choices from ACP configOptions when legacy sess.Models is absent
// or incomplete. The effort option describes the current model only, so no other model gets its efforts.
func mergeConfigOptionModels(models *acp.SessionModelState, opts []acp.ConfigOption) *acp.SessionModelState {
	models = expandModelEfforts(models)
	modelOpt := findConfigOption(opts, "model")
	if modelOpt == nil {
		return models
	}
	out := &acp.SessionModelState{}
	if models != nil {
		out.CurrentModelID = models.CurrentModelID
		out.AvailableModels = append([]acp.ModelInfo(nil), models.AvailableModels...)
	}
	// The configOption is what the agent runs on; the legacy current ID may lag behind it.
	current := strings.TrimSpace(modelOpt.CurrentValue)
	if current != "" {
		out.CurrentModelID = current
	} else {
		current = out.CurrentModelID
	}
	seen := make(map[string]bool, len(out.AvailableModels))
	for _, m := range out.AvailableModels {
		seen[strings.ToLower(strings.TrimSpace(m.ModelID))] = true
	}
	currentName := ""
	for _, v := range modelOpt.Options {
		val := strings.TrimSpace(v.Value)
		if val == current {
			currentName = v.Name
		}
		if val == "" || seen[strings.ToLower(val)] {
			continue
		}
		name := strings.TrimSpace(v.Name)
		if name == "" {
			name = val
		}
		out.AvailableModels = append(out.AvailableModels, acp.ModelInfo{ModelID: val, Name: name})
		seen[strings.ToLower(val)] = true
	}
	if _, embedded := stripEffortLabel(current); current != "" && embedded == "" && !modelsWithEfforts(out.AvailableModels)[modelKey(current)] {
		out.AvailableModels = append(out.AvailableModels,
			effortVariants(current, currentName, findConfigOption(opts, "thought_level", "effort"))...)
	}
	return out
}

// StartModelDiscovery starts a background goroutine that automatically probes signed-in accounts of installed ACP
// providers on startup and on a repeating timer. Passing interval <= 0 disables periodic discovery.
func (m *HarnessManager) StartModelDiscovery(interval time.Duration) {
	if interval <= 0 {
		return
	}
	m.mu.Lock()
	if m.discoveryCancel != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.discoveryCancel = cancel
	m.discoveryDone = done
	m.mu.Unlock()

	go func() {
		defer close(done)
		initTimer := time.NewTimer(1500 * time.Millisecond)
		select {
		case <-ctx.Done():
			initTimer.Stop()
			return
		case <-initTimer.C:
			_, _ = m.DiscoverModels(ctx, "", "")
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.DiscoverModels(ctx, "", "")
			}
		}
	}()
}

// StopModelDiscovery stops the background automatic model discovery goroutine if running.
func (m *HarnessManager) StopModelDiscovery() {
	m.mu.Lock()
	cancel := m.discoveryCancel
	done := m.discoveryDone
	m.discoveryCancel = nil
	m.discoveryDone = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

type probeTarget struct {
	spec         harnessSpec
	accountID    string
	accountLabel string
}

// DiscoverModels probes one account (or all signed-in accounts of installed providers when harnessID == "") for live
// ACP-reported models, folds effort-level variants into base models, preserves user enable/disable checkboxes, records
// drift relative to prior probes, persists <stateDir>/models.json, and emits EventModelsChanged.
func (m *HarnessManager) DiscoverModels(ctx context.Context, harnessID, accountID string) (ModelRepositorySnapshot, error) {
	harnessID = strings.TrimSpace(harnessID)
	accountID = strings.TrimSpace(accountID)

	var targets []probeTarget
	if harnessID == "" {
		// Discover across every signed-in/API-key account of installed harnesses (or active account if none).
		statuses := m.ListHarnesses()
		for _, st := range statuses {
			if !st.Installed {
				continue
			}
			spec, ok := findHarnessSpec(st.ID)
			if !ok {
				continue
			}
			addedAny := false
			for _, acc := range st.Accounts {
				if acc.AuthStatus == "ready" || acc.HasAPIKey {
					targets = append(targets, probeTarget{spec: spec, accountID: acc.ID, accountLabel: acc.Label})
					addedAny = true
				}
			}
			if !addedAny && len(st.Accounts) == 0 {
				targets = append(targets, probeTarget{spec: spec})
			}
		}
	} else {
		spec, ok := findHarnessSpec(harnessID)
		if !ok {
			return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
		}
		m.mu.Lock()
		resolvedID, resolvedLabel, _ := m.resolveAccountForModelsLocked(spec.id, accountID)
		m.mu.Unlock()
		targets = []probeTarget{{spec: spec, accountID: resolvedID, accountLabel: resolvedLabel}}
	}

	probeFn := m.probeModels
	if probeFn == nil {
		probeFn = defaultProbeProviderModels
	}

	for _, tgt := range targets {
		if ctx.Err() != nil {
			break
		}
		cfg, err := m.ResolveLaunch(tgt.spec.id, tgt.accountID)
		if err != nil {
			if harnessID == "" {
				continue
			}
			m.recordProbeError(tgt, err)
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		modelsState, probeErr := probeFn(probeCtx, cfg)
		cancel()
		if probeErr != nil && (modelsState == nil || !probeTimedOut(probeErr)) {
			m.recordProbeError(tgt, probeErr)
			continue
		}
		m.recordProbe(tgt, modelsState, probeErr)
	}

	m.emitModels()
	return m.ListModels(), nil
}

func (m *HarnessManager) recordProbeError(tgt probeTarget, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	repo := m.loadModelRepoLocked()
	key := accountCatalogKey(tgt.spec.id, tgt.accountID)
	cat := buildAccountCatalog(tgt.spec, tgt.accountID, tgt.accountLabel, repo.Accounts[key], repo.Accounts[key].HarnessID != "")
	cat.LastProbedAt = m.now().UTC().Format(time.RFC3339)
	cat.ProbeError = err.Error()
	repo.Accounts[key] = cat
	_ = m.saveModelRepoLocked(repo)
}

// recordProbe replaces the catalog of tgt with the probed state. partialErr says why state is incomplete, if it is.
func (m *HarnessManager) recordProbe(tgt probeTarget, state *acp.SessionModelState, partialErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	repo := m.loadModelRepoLocked()
	key := accountCatalogKey(tgt.spec.id, tgt.accountID)
	prev, hasPrev := repo.Accounts[key]
	nowStr := m.now().UTC().Format(time.RFC3339)
	probeError := ""
	if partialErr != nil {
		probeError = partialErr.Error()
	}

	prevACP := map[string]bool{}
	prevEnabled := map[string]bool{}
	var customModels []RegisteredModel
	if hasPrev {
		for _, rm := range prev.Models {
			lk := strings.ToLower(rm.ID)
			prevEnabled[lk] = rm.Enabled
			switch rm.Source {
			case ModelSourceACP:
				prevACP[lk] = true
			case ModelSourceCustom:
				if !isEffortOnly(rm.ID) {
					customModels = append(customModels, rm)
				}
			}
		}
	}

	discovered, currentBaseID := scanACPModels(state, nowStr)
	newACP := make(map[string]bool, len(discovered))
	for i := range discovered {
		lk := strings.ToLower(discovered[i].ID)
		newACP[lk] = true
		// Preserve user's prior enable/disable checkbox state across subsequent probes.
		if priorEnabled, hadPrior := prevEnabled[lk]; hadPrior {
			discovered[i].Enabled = priorEnabled
		}
	}

	driftDetected := false
	driftSummary := ""
	if len(prevACP) > 0 && len(newACP) > 0 {
		added, removed := 0, 0
		for id := range newACP {
			if !prevACP[id] {
				added++
			}
		}
		for id := range prevACP {
			if !newACP[id] {
				removed++
			}
		}
		if added > 0 || removed > 0 {
			driftDetected = true
			driftSummary = fmt.Sprintf("+%d / -%d models since prior probe", added, removed)
		}
	}

	finalModels := make([]RegisteredModel, 0, len(discovered)+len(customModels))
	finalModels = append(finalModels, discovered...)
	for _, cm := range customModels {
		if !newACP[strings.ToLower(cm.ID)] {
			finalModels = append(finalModels, cm)
		}
	}

	repo.Accounts[key] = ProviderModelCatalog{
		HarnessID:      tgt.spec.id,
		AccountID:      tgt.accountID,
		AccountLabel:   tgt.accountLabel,
		Name:           tgt.spec.name,
		Badge:          tgt.spec.badge,
		CurrentModelID: currentBaseID,
		LastProbedAt:   nowStr,
		ProbeError:     probeError,
		DriftDetected:  driftDetected,
		DriftSummary:   driftSummary,
		Models:         finalModels,
	}
	_ = m.saveModelRepoLocked(repo)
}

// SetModelEnabled toggles whether ApexCode may use modelID for (harnessID, accountID).
func (m *HarnessManager) SetModelEnabled(harnessID, accountID, modelID string, enabled bool) (ModelRepositorySnapshot, error) {
	spec, ok := findHarnessSpec(strings.TrimSpace(harnessID))
	if !ok {
		return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ModelRepositorySnapshot{}, ErrEmptyModelID
	}

	m.mu.Lock()
	resolvedID, resolvedLabel, err := m.resolveAccountForModelsLocked(spec.id, accountID)
	if err != nil {
		m.mu.Unlock()
		return ModelRepositorySnapshot{}, err
	}
	repo := m.loadModelRepoLocked()
	key := accountCatalogKey(spec.id, resolvedID)
	cat := buildAccountCatalog(spec, resolvedID, resolvedLabel, repo.Accounts[key], repo.Accounts[key].HarnessID != "")
	for i := range cat.Models {
		if strings.EqualFold(cat.Models[i].ID, modelID) {
			cat.Models[i].Enabled = enabled
			break
		}
	}
	repo.Accounts[key] = cat
	err = m.saveModelRepoLocked(repo)
	m.mu.Unlock()
	if err != nil {
		return ModelRepositorySnapshot{}, err
	}
	m.emitModels()
	return m.ListModels(), nil
}

// AddCustomModel registers a user-supplied model ID under (harnessID, accountID) in <stateDir>/models.json.
func (m *HarnessManager) AddCustomModel(harnessID, accountID, modelID, name string) (ModelRepositorySnapshot, error) {
	spec, ok := findHarnessSpec(strings.TrimSpace(harnessID))
	if !ok {
		return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ModelRepositorySnapshot{}, ErrEmptyModelID
	}
	if isEffortOnly(modelID) {
		return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrEffortOnlyModelID, modelID)
	}
	baseID, effort := stripEffortLabel(modelID)
	if baseID == "" || isEffortOnly(baseID) {
		return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrEffortOnlyModelID, modelID)
	}
	baseName, _ := stripEffortLabel(strings.TrimSpace(name))
	if baseName == "" || isEffortOnly(baseName) {
		baseName = baseID
	}

	m.mu.Lock()
	resolvedID, resolvedLabel, err := m.resolveAccountForModelsLocked(spec.id, accountID)
	if err != nil {
		m.mu.Unlock()
		return ModelRepositorySnapshot{}, err
	}
	repo := m.loadModelRepoLocked()
	key := accountCatalogKey(spec.id, resolvedID)
	cat := buildAccountCatalog(spec, resolvedID, resolvedLabel, repo.Accounts[key], repo.Accounts[key].HarnessID != "")
	nowStr := m.now().UTC().Format(time.RFC3339)
	replaced := false
	for i := range cat.Models {
		if strings.EqualFold(cat.Models[i].ID, baseID) {
			cat.Models[i].Name = baseName
			cat.Models[i].Enabled = true
			if effort != "" {
				cat.Models[i].Efforts = sortEfforts(append(cat.Models[i].Efforts, effort))
			}
			cat.Models[i].SeenAt = nowStr
			replaced = true
			break
		}
	}
	if !replaced {
		var efforts []string
		if effort != "" {
			efforts = []string{effort}
		}
		cat.Models = append(cat.Models, RegisteredModel{
			ID:      baseID,
			Name:    baseName,
			Source:  ModelSourceCustom,
			Enabled: true,
			Efforts: efforts,
			SeenAt:  nowStr,
		})
	}
	repo.Accounts[key] = cat
	err = m.saveModelRepoLocked(repo)
	m.mu.Unlock()
	if err != nil {
		return ModelRepositorySnapshot{}, err
	}
	m.emitModels()
	return m.ListModels(), nil
}

// RemoveCustomModel removes a user-registered custom model from (harnessID, accountID) in <stateDir>/models.json.
func (m *HarnessManager) RemoveCustomModel(harnessID, accountID, modelID string) (ModelRepositorySnapshot, error) {
	spec, ok := findHarnessSpec(strings.TrimSpace(harnessID))
	if !ok {
		return ModelRepositorySnapshot{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ModelRepositorySnapshot{}, ErrEmptyModelID
	}

	m.mu.Lock()
	resolvedID, resolvedLabel, err := m.resolveAccountForModelsLocked(spec.id, accountID)
	if err != nil {
		m.mu.Unlock()
		return ModelRepositorySnapshot{}, err
	}
	repo := m.loadModelRepoLocked()
	key := accountCatalogKey(spec.id, resolvedID)
	cat := buildAccountCatalog(spec, resolvedID, resolvedLabel, repo.Accounts[key], repo.Accounts[key].HarnessID != "")
	cat.Models = slices.DeleteFunc(cat.Models, func(rm RegisteredModel) bool {
		return strings.EqualFold(rm.ID, modelID) && rm.Source == ModelSourceCustom
	})
	repo.Accounts[key] = cat
	err = m.saveModelRepoLocked(repo)
	m.mu.Unlock()
	if err != nil {
		return ModelRepositorySnapshot{}, err
	}
	m.emitModels()
	return m.ListModels(), nil
}
