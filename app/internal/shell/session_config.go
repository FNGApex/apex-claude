package shell

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"apex/app/internal/acp"
	"apex/internal/quota"
)

func (t *thread) applyUsageLocked(u *acp.UsageUpdate) {
	if u == nil {
		return
	}
	if u.Used >= 0 {
		t.contextUsed = u.Used
	}
	if u.Size > 0 {
		t.contextSize = u.Size
	}
	if u.Cost != nil {
		t.costAmount = u.Cost.Amount
		t.costCurrency = strings.TrimSpace(u.Cost.Currency)
	}
}

// isModelConfigOption and isEffortConfigOption are the only tests for which configOption reports what.
func isModelConfigOption(category, id string) bool { return optionNamed(category, id, "model") }

func isEffortConfigOption(category, id string) bool {
	return optionNamed(category, id, "thought_level", "effort", "reasoning_effort")
}

func optionNamed(category, id string, names ...string) bool {
	return slices.ContainsFunc(names, func(n string) bool {
		return strings.EqualFold(strings.TrimSpace(category), n) || strings.EqualFold(strings.TrimSpace(id), n)
	})
}

// readReportedModelAndEffort is what opts report as current. An option without a value reports nothing.
func readReportedModelAndEffort(opts []ConfigOption) (model, effort string, hasModel, hasEffort bool) {
	for _, o := range opts {
		val := strings.TrimSpace(o.CurrentValue)
		switch {
		case val == "":
		case isModelConfigOption(o.Category, o.ID):
			model, hasModel = val, true
		case isEffortConfigOption(o.Category, o.ID):
			effort, hasEffort = cmp.Or(NormalizeEffort(val), val), true
		}
	}
	return model, effort, hasModel, hasEffort
}

func (t *thread) syncFromConfigOptionsLocked() {
	model, effort, hasModel, hasEffort := readReportedModelAndEffort(t.configOptions)
	if hasModel {
		t.model = model
	}
	if hasEffort {
		t.effort = effort
	}
	for _, opt := range t.configOptions {
		val := strings.TrimSpace(opt.CurrentValue)
		if val != "" && optionNamed(opt.Category, opt.ID, "mode") {
			t.mode = val
		}
	}
}

// syncLiveConfigLocked is syncFromConfigOptionsLocked for a change within a running session: an effort belongs to the
// model it was reported for, so another model without a reported effort leaves the effort unknown. Either one
// supersedes a request that is still open.
func (t *thread) syncLiveConfigLocked() {
	model := t.model
	t.syncFromConfigOptionsLocked()
	_, _, _, reported := readReportedModelAndEffort(t.configOptions)
	changed := model != "" && !strings.EqualFold(model, t.model)
	if changed && !reported {
		t.effort = ""
	}
	if t.state != StateStarting && (changed || reported) {
		t.requestedEffort = ""
	}
}

// forgetEffortLocked drops the effort of a model that the session has left without reporting the new one's.
func (t *thread) forgetEffortLocked() {
	t.effort, t.requestedEffort = "", ""
	for i, o := range t.configOptions {
		if isEffortConfigOption(o.Category, o.ID) {
			t.configOptions[i].CurrentValue = ""
		}
	}
}

func convertSessionModes(ms *acp.SessionModeState) []SessionMode {
	if ms == nil || len(ms.AvailableModes) == 0 {
		return nil
	}
	out := make([]SessionMode, 0, len(ms.AvailableModes))
	for _, m := range ms.AvailableModes {
		out = append(out, SessionMode{ID: m.ID, Name: m.Name, Description: m.Description})
	}
	return out
}

func convertConfigOptions(opts []acp.ConfigOption) []ConfigOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]ConfigOption, 0, len(opts))
	for _, o := range opts {
		vals := make([]ConfigOptionValue, 0, len(o.Options))
		for _, v := range o.Options {
			vals = append(vals, ConfigOptionValue{
				Value:       v.Value,
				Name:        v.Name,
				Description: v.Description,
				Group:       v.Group,
			})
		}
		out = append(out, ConfigOption{
			ID:           o.ID,
			Name:         o.Name,
			Description:  o.Description,
			Category:     o.Category,
			Type:         o.Type,
			CurrentValue: o.CurrentValue,
			Options:      vals,
		})
	}
	return out
}

func convertAvailableCommands(cmds []acp.AvailableCommand) []AvailableCommand {
	if len(cmds) == 0 {
		return nil
	}
	out := make([]AvailableCommand, 0, len(cmds))
	for _, c := range cmds {
		hint := ""
		if c.Input != nil {
			hint = strings.TrimSpace(c.Input.Hint)
		}
		out = append(out, AvailableCommand{
			Name:        strings.TrimSpace(c.Name),
			Description: strings.TrimSpace(c.Description),
			Hint:        hint,
		})
	}
	return out
}

func cloneSessionModes(in []SessionMode) []SessionMode {
	if len(in) == 0 {
		return nil
	}
	out := make([]SessionMode, len(in))
	copy(out, in)
	return out
}

func cloneConfigOptions(in []ConfigOption) []ConfigOption {
	if len(in) == 0 {
		return nil
	}
	out := make([]ConfigOption, len(in))
	for i, o := range in {
		if len(o.Options) > 0 {
			o.Options = append([]ConfigOptionValue(nil), o.Options...)
		}
		out[i] = o
	}
	return out
}

func cloneAvailableCommands(in []AvailableCommand) []AvailableCommand {
	if len(in) == 0 {
		return nil
	}
	out := make([]AvailableCommand, len(in))
	copy(out, in)
	return out
}

func findConfigOption(opts []acp.ConfigOption, categoriesOrIDs ...string) *acp.ConfigOption {
	for i := range opts {
		cat, id := opts[i].Category, opts[i].ID
		for _, want := range categoriesOrIDs {
			var match bool
			switch want {
			case "model":
				match = isModelConfigOption(cat, id)
			case "thought_level", "effort":
				match = isEffortConfigOption(cat, id)
			default:
				match = optionNamed(cat, id, want)
			}
			if match {
				return &opts[i]
			}
		}
	}
	return nil
}

func matchConfigOptionValue(opt *acp.ConfigOption, requested string) string {
	if opt == nil {
		return ""
	}
	req := strings.TrimSpace(requested)
	if req == "" {
		return ""
	}
	reqBase, _ := SplitModelAndEffort(req, "")
	for _, v := range opt.Options {
		if strings.EqualFold(v.Value, req) || strings.EqualFold(v.Name, req) {
			return v.Value
		}
	}
	if reqBase != "" {
		for _, v := range opt.Options {
			vBase, vEff := SplitModelAndEffort(v.Value, "")
			if vEff == quota.EffortPersistent {
				continue
			}
			if strings.EqualFold(vBase, reqBase) || strings.EqualFold(v.Value, reqBase) {
				return v.Value
			}
		}
	}
	return ""
}

func matchLegacyModelID(models *acp.SessionModelState, requestedModel, requestedEffort string) string {
	if models == nil || strings.TrimSpace(requestedModel) == "" {
		return ""
	}
	req := strings.TrimSpace(requestedModel)
	reqBase, reqEff := SplitModelAndEffort(req, requestedEffort)
	// Prefer exact match with effort suffix if available (e.g. gemini-4-neon-high).
	if reqEff != "" {
		for _, m := range models.AvailableModels {
			mBase, mEff := SplitModelAndEffort(m.ModelID, "")
			if strings.EqualFold(mBase, reqBase) && strings.EqualFold(mEff, reqEff) {
				return m.ModelID
			}
		}
	}
	for _, m := range models.AvailableModels {
		if strings.EqualFold(m.ModelID, req) || strings.EqualFold(m.Name, req) {
			return m.ModelID
		}
	}
	for _, m := range models.AvailableModels {
		mBase, mEff := SplitModelAndEffort(m.ModelID, "")
		if mEff == quota.EffortPersistent {
			continue
		}
		if strings.EqualFold(mBase, reqBase) {
			return m.ModelID
		}
	}
	return req
}

// effortRefusal marks the error of an agent that answered a request for an effort with a refusal.
type effortRefusal struct{ error }

func (e effortRefusal) Unwrap() error { return e.error }

// isRefusal reports whether the agent answered with an error, unlike a crash or a timeout.
func isRefusal(err error) bool {
	var rpcErr *acp.Error
	return errors.As(err, &rpcErr)
}

// applyInitialSessionConfig applies requestedModel and requestedEffort via ACP RPCs right after session/new or
// session/load so adapters that ignore spawn env vars (e.g. agy) still honor Launcher selections. If an adapter rejects
// a value, the session keeps its own and err says why; the caller decides whether it may run. A configOption counts as
// applied only when the agent reports it as current, so an empty or partial reply confirms nothing.
func applyInitialSessionConfig(
	ctx context.Context,
	client *acp.Client,
	sessionID string,
	sessModels *acp.SessionModelState,
	sessConfig []acp.ConfigOption,
	requestedModel string,
	requestedEffort string,
) (appliedModel, appliedEffort string, updatedConfig []acp.ConfigOption, err error) {
	updatedConfig = sessConfig
	reqModel := strings.TrimSpace(requestedModel)
	reqEffort := NormalizeEffort(requestedEffort)

	// 1. Model selection: prefer configOptions ("model"), fall back to legacy session/set_model.
	if reqModel != "" {
		if opt := findConfigOption(updatedConfig, "model"); opt != nil {
			target := matchConfigOptionValue(opt, reqModel)
			if target == "" {
				target = reqModel
			}
			if !strings.EqualFold(opt.CurrentValue, target) {
				if next, setErr := client.SetConfigOption(ctx, sessionID, opt.ID, target); setErr == nil {
					if len(next) > 0 {
						updatedConfig = keepModelOption(updatedConfig, next)
					}
					appliedModel = confirmedOptionValue(next, target, "model")
				} else {
					err = errors.Join(err, setErr)
				}
			} else {
				appliedModel = opt.CurrentValue
			}
		} else {
			target := matchLegacyModelID(sessModels, reqModel, reqEffort)
			if target != "" && (sessModels == nil || !strings.EqualFold(sessModels.CurrentModelID, target)) {
				if setErr := client.SetModel(ctx, sessionID, target); setErr == nil {
					appliedModel = target
				} else {
					err = errors.Join(err, setErr)
				}
			}
		}
	}

	// 2. Effort / thought_level selection via configOptions (re-read updatedConfig since model switch may change valid efforts).
	if reqEffort != "" {
		if opt := findConfigOption(updatedConfig, "thought_level", "effort"); opt != nil {
			target := matchConfigOptionValue(opt, reqEffort)
			if target == "" {
				target = reqEffort
			}
			if !strings.EqualFold(opt.CurrentValue, target) {
				if next, setErr := client.SetConfigOption(ctx, sessionID, opt.ID, target); setErr == nil {
					if len(next) > 0 {
						updatedConfig = keepModelOption(updatedConfig, next)
					}
					appliedEffort = confirmedOptionValue(next, target, "thought_level", "effort")
				} else {
					if isRefusal(setErr) {
						setErr = effortRefusal{setErr}
					}
					err = errors.Join(err, setErr)
				}
			} else {
				appliedEffort = opt.CurrentValue
			}
		}
	}
	return appliedModel, appliedEffort, updatedConfig, err
}

// keepModelOption returns next, with the model option of prev if next reports none: a reply that only lists other
// options does not take back the model the agent last reported.
func keepModelOption(prev, next []acp.ConfigOption) []acp.ConfigOption {
	old := findConfigOption(prev, "model")
	if old == nil || findConfigOption(next, "model") != nil {
		return next
	}
	return append([]acp.ConfigOption{*old}, next...)
}

// confirmedOptionValue is want if opts report it as the current value of the named option, and "" otherwise.
func confirmedOptionValue(opts []acp.ConfigOption, want string, categoriesOrIDs ...string) string {
	if opt := findConfigOption(opts, categoriesOrIDs...); opt != nil && strings.EqualFold(strings.TrimSpace(opt.CurrentValue), want) {
		return want
	}
	return ""
}

// unconfirmedEffort reports whether nothing shows that a session runs on the requested effort and it reports no other:
// applied is what applyInitialSessionConfig returned and opts the session's configOptions. Without an effort option an
// adapter may have taken the effort from its environment, except Codex, and never persistent.
func unconfirmedEffort(harness string, opts []acp.ConfigOption, requested, applied string) bool {
	if requested == "" || applied != "" {
		return false
	}
	if findConfigOption(opts, "thought_level") != nil {
		_, _, _, reported := readReportedModelAndEffort(convertConfigOptions(opts))
		return !reported
	}
	return quota.NormalizeHarness(harness) == quota.HarnessCodex || NormalizeEffort(requested) == quota.EffortPersistent
}

// checkCodexSession returns an error naming the model and effort in use unless a Codex session confirms the requested
// ones. setErr is what applying them returned.
func checkCodexSession(harness string, opts []acp.ConfigOption, model, effort string, setErr error) error {
	if quota.NormalizeHarness(harness) != quota.HarnessCodex {
		return nil
	}
	if v := matchConfigOptionValue(findConfigOption(opts, "model"), model); v != "" {
		model = v // the request may use the display name
	}
	err := acp.CheckModelAndEffort(opts, model, effort)
	if err != nil && setErr != nil {
		return fmt.Errorf("%w (%w)", err, setErr)
	}
	return err
}

// SetConfigOption updates one ACP config option on an active session and broadcasts the resulting state.
func (t *thread) SetConfigOption(ctx context.Context, configID, value string) error {
	configID = strings.TrimSpace(configID)
	value = strings.TrimSpace(value)
	if configID == "" || value == "" {
		return errors.New("configId and value are required")
	}
	t.mu.Lock()
	client, sid, gen := t.client, t.sessionID, t.gen
	state := t.state
	t.mu.Unlock()
	if client == nil || sid == "" || state == StateStopped || state == StateError {
		return ErrNoSession
	}
	next, err := client.SetConfigOption(ctx, sid, configID, value)
	if err != nil {
		if isRefusal(err) {
			t.update(func() []SessionEvent {
				effort := slices.ContainsFunc(t.configOptions, func(o ConfigOption) bool {
					return o.ID == configID && isEffortConfigOption(o.Category, o.ID)
				})
				if t.gen != gen || !effort || t.requestedEffort == "" || t.requestedEffort != NormalizeEffort(value) {
					return nil
				}
				t.requestedEffort = ""
				return []SessionEvent{t.stateEventLocked()}
			})
		}
		return err
	}
	t.update(func() []SessionEvent {
		if t.gen != gen {
			return nil
		}
		if len(next) > 0 {
			converted := convertConfigOptions(next)
			if findConfigOption(next, "model") == nil {
				// keepModelOption, for the converted options that the thread holds.
				for _, o := range t.configOptions {
					if isModelConfigOption(o.Category, o.ID) {
						converted = append([]ConfigOption{o}, converted...)
						break
					}
				}
			}
			t.configOptions = converted
		} else if quota.NormalizeHarness(t.harness) == quota.HarnessCodex || NormalizeEffort(value) == quota.EffortPersistent {
			// An empty reply confirms nothing, so the last confirmed values stay.
			return []SessionEvent{t.stateEventLocked()}
		} else {
			for i, o := range t.configOptions {
				if o.ID != configID {
					continue
				}
				if isModelConfigOption(o.Category, o.ID) && !strings.EqualFold(o.CurrentValue, value) {
					t.forgetEffortLocked()
				}
				t.configOptions[i].CurrentValue = value
			}
		}
		t.syncLiveConfigLocked()
		cat := strings.ToLower(configID)
		for _, o := range t.configOptions {
			if o.ID == configID && o.Category != "" {
				cat = strings.ToLower(o.Category)
				break
			}
		}
		if cat == "model" && t.model != "" {
			t.requestedModel = t.model
		}
		return []SessionEvent{t.stateEventLocked()}
	})
	return nil
}

// SetMode switches the active session's mode via session/set_mode (falling back to a "mode" configOption if needed).
func (t *thread) SetMode(ctx context.Context, modeID string) error {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return errors.New("modeId is required")
	}
	t.mu.Lock()
	client, sid, gen := t.client, t.sessionID, t.gen
	state := t.state
	var modeConfigID string
	for _, o := range t.configOptions {
		if strings.EqualFold(o.Category, "mode") || strings.EqualFold(o.ID, "mode") {
			modeConfigID = o.ID
			break
		}
	}
	t.mu.Unlock()
	if client == nil || sid == "" || state == StateStopped || state == StateError {
		return ErrNoSession
	}
	if err := client.SetMode(ctx, sid, modeID); err != nil {
		if modeConfigID != "" {
			return t.SetConfigOption(ctx, modeConfigID, modeID)
		}
		return err
	}
	t.update(func() []SessionEvent {
		if t.gen != gen {
			return nil
		}
		t.mode = modeID
		for i := range t.configOptions {
			if strings.EqualFold(t.configOptions[i].Category, "mode") || strings.EqualFold(t.configOptions[i].ID, "mode") {
				t.configOptions[i].CurrentValue = modeID
			}
		}
		return []SessionEvent{t.stateEventLocked()}
	})
	return nil
}

// SetModel switches the active session's model, preferring the ACP "model" configOption with session/set_model fallback.
func (t *thread) SetModel(ctx context.Context, modelID string) error {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return errors.New("modelId is required")
	}
	t.mu.Lock()
	client, sid, gen := t.client, t.sessionID, t.gen
	state := t.state
	var modelConfigID string
	for _, o := range t.configOptions {
		if isModelConfigOption(o.Category, o.ID) {
			modelConfigID = o.ID
			break
		}
	}
	t.mu.Unlock()
	if client == nil || sid == "" || state == StateStopped || state == StateError {
		return ErrNoSession
	}
	if modelConfigID != "" {
		return t.SetConfigOption(ctx, modelConfigID, modelID)
	}
	if err := client.SetModel(ctx, sid, modelID); err != nil {
		return err
	}
	t.update(func() []SessionEvent {
		if t.gen != gen {
			return nil
		}
		if !strings.EqualFold(t.model, modelID) {
			// session/set_model reports no effort for the new model.
			t.forgetEffortLocked()
		}
		t.model = modelID
		t.requestedModel = modelID
		return []SessionEvent{t.stateEventLocked()}
	})
	return nil
}
