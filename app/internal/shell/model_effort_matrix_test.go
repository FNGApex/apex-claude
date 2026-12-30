package shell

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/app/internal/mcpbroker"
)

// envMatrix runs the test binary as an agent that reads how to behave from the file it names, at every request:
// "mode modelReply effortReply". The log beside that file records each session and each value asked for.
//
// Mode "record" accepts everything and starts on values that no test asks for, so every request shows in the log.
// Modes "row" and "good" start on model m-0 at effort ultra and answer a change with the whole state, shaped by the two
// replies. A model change also resets the effort to low, the new model's own. Modes "fail" and "hang" refuse or never
// answer session/new. Mode "update-hang" reports effort high in a config_option_update before it hangs.
const envMatrix = "APEX_TEST_MATRIX"

func init() {
	path := os.Getenv(envMatrix)
	if path == "" {
		return
	}
	var model, effort string
	var mode, modelReply, effortReply string
	option := func(id, category, current string) map[string]any {
		return map[string]any{"id": id, "name": id, "category": category, "type": "select", "currentValue": current}
	}
	state := func(reply bool) []any {
		out := []any{option("mode", "mode", "ask")}
		m, e := modelReply, effortReply
		if !reply {
			m, e = "changed", "value"
		}
		switch m {
		case "empty":
			out = append(out, option("model", "model", ""))
		case "missing":
		default:
			out = append(out, option("model", "model", model))
		}
		switch e {
		case "empty":
			out = append(out, option("reasoning_effort", "thought_level", ""))
		case "missing":
		case "category=effort":
			out = append(out, option("reasoning_effort", "effort", effort))
		case "id=effort":
			out = append(out, option("effort", "thought_level", effort))
		default:
			out = append(out, option("reasoning_effort", "thought_level", effort))
		}
		return out
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			} `json:"params"`
		}
		if in.Decode(&req) != nil {
			os.Exit(0)
		}
		if req.ID == nil {
			continue
		}
		control, _ := os.ReadFile(path)
		if f := strings.Fields(string(control)); len(f) == 3 {
			mode, modelReply, effortReply = f[0], f[1], f[2]
		}
		record := func(line string) {
			f, err := os.OpenFile(path+".log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				fmt.Fprintln(f, line)
				f.Close()
			}
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result["protocolVersion"] = 1
		case "session/new":
			record("new")
			if mode == "update-hang" {
				_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "matrix-1",
					"update": map[string]any{"sessionUpdate": "config_option_update",
						"configOptions": []any{option("reasoning_effort", "thought_level", "high")}},
				}})
				continue
			}
			if mode == "hang" {
				continue
			}
			if mode == "fail" {
				resp["error"] = map[string]any{"code": -32000, "message": "Authentication required"}
				break
			}
			model, effort = "m-0", "ultra"
			if mode == "record" {
				model, effort = "m-z", "base"
			}
			result["sessionId"] = "matrix-1"
			result["configOptions"] = state(false)
		case "session/set_config_option":
			id := req.Params.ConfigID
			record(id + "=" + req.Params.Value)
			isModel := id == "model"
			if !isModel && mode == "row" && effortReply == "refused" {
				resp["error"] = map[string]any{"code": -32602, "message": "refused " + req.Params.Value}
				break
			}
			switch {
			case !isModel:
				effort = req.Params.Value
			case mode == "record": // the effort stays one that no test asks for
				model = req.Params.Value
			case mode != "row" || modelReply == "changed":
				model, effort = req.Params.Value, "low"
			default:
				effort = "low"
			}
			switch {
			case mode != "row":
				result["configOptions"] = state(false)
			case modelReply == "none":
				result["configOptions"] = []any{}
			default:
				result["configOptions"] = state(true)
			}
		}
		if resp["error"] == nil {
			resp["result"] = result
		}
		_ = out.Encode(resp)
	}
}

type matrixAgent struct{ path string }

func (a matrixAgent) set(t *testing.T, mode, modelReply, effortReply string) {
	t.Helper()
	if err := os.WriteFile(a.path, []byte(mode+" "+modelReply+" "+effortReply), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.path + ".log"); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func (a matrixAgent) log() []string {
	raw, _ := os.ReadFile(a.path + ".log")
	return strings.Fields(string(raw))
}

// requested is the last model and effort asked for since the last set.
func (a matrixAgent) requested() (model, effort string) {
	for _, line := range a.log() {
		id, value, ok := strings.Cut(line, "=")
		switch {
		case !ok:
		case id == "model":
			model = value
		default:
			effort = value
		}
	}
	return model, effort
}

func (a matrixAgent) config(harness string) acp.AgentConfig {
	return acp.AgentConfig{ID: harness, Command: acptest.Command(), Args: acptest.Args(),
		Env: []string{envMatrix + "=" + a.path, "GORACE=atexit_sleep_ms=0"}}
}

// matrixWant is what is shown, saved and requested on resume. A model is shown and saved alike.
type matrixWant struct {
	model, effort       string // shown
	saved, savedRequest string // persisted Effort and RequestedEffort
	askModel, askEffort string // what the next resume requests
	codexEffort         string // askEffort on Codex, if it differs: it never leaves the effort open
	codex               *matrixWant
}

func (w matrixWant) on(harness string) matrixWant {
	if harness != "codex" {
		return w
	}
	if w.codex != nil {
		w = *w.codex
	}
	if w.codexEffort != "" {
		w.askEffort = w.codexEffort
	}
	return w
}

// ran is a session that runs on a confirmed effort, or on a known one.
func ran(model, effort, askModel string) matrixWant {
	return matrixWant{model: model, effort: effort, saved: effort, askModel: askModel, askEffort: effort}
}

// unknown is a session that reports no effort, with nothing left to ask for.
func unknown(model, askModel string) matrixWant {
	return matrixWant{model: model, askModel: askModel, codexEffort: "high"}
}

// open is a request that no session has confirmed or refused.
func open(model, request, askModel string) matrixWant {
	return matrixWant{model: model, savedRequest: request, askModel: askModel, askEffort: request}
}

func onCodex(w, codex matrixWant) matrixWant {
	w.codex = &codex
	return w
}

var (
	matrixModelReplies = []string{"same", "changed", "missing", "empty", "none"} // "none": a reply without options
	// "category=effort" and "id=effort" are a value under another category or id.
	matrixEffortReplies = []string{"value", "empty", "missing", "refused", "category=effort", "id=effort"}
	matrixMoments       = []string{"start", "live", "resume", "failed", "interrupted"}
)

// matrixExpect lists what each moment, model reply and effort reply lead to.
//
//	start:  a new thread asks for m-b at high.
//	live:   a thread on m-a at high picks m-b; for "refused" it then picks max.
//	resume: a thread on m-b at high is stopped and resumed.
//	failed, interrupted: a new thread asks for m-b at high; no reply ever arrives.
func matrixExpect(moment, modelReply, effortReply string) matrixWant {
	switch effortReply {
	case "category=effort", "id=effort":
		effortReply = "value"
	}
	// The model on show after a change to m-b, by model reply.
	reported := map[string]string{"same": "m-0", "changed": "m-b", "missing": "m-0", "empty": ""}[modelReply]
	switch moment {
	case "failed", "interrupted":
		return open("", "high", "m-b")

	case "start":
		if modelReply == "none" { // the session's own report stays
			return ran("m-0", "ultra", "m-b")
		}
		switch effortReply {
		case "value":
			return ran(reported, "high", "m-b")
		case "refused":
			return ran(reported, "low", "m-b")
		case "empty":
			return open(reported, "high", "m-b")
		default: // no effort option: other harnesses took it from the environment
			return onCodex(ran(reported, "high", "m-b"), open(reported, "high", "m-b"))
		}

	case "live":
		// The model stays unless the reply names another one.
		model, changed := "m-a", modelReply == "changed"
		if changed {
			model = "m-b"
		}
		if modelReply == "none" { // Codex confirms nothing; others accept the pick, and report no effort for it
			return onCodex(unknown("m-b", "m-b"), ran("m-a", "high", "m-a"))
		}
		switch effortReply {
		case "value", "refused":
			return ran(model, "low", model)
		default:
			if changed {
				return unknown(model, model)
			}
			return ran(model, "high", model)
		}

	default: // resume
		if modelReply == "none" {
			return ran("m-0", "ultra", "m-b")
		}
		// The last effort that worked stays for the requested model. On another one it is only asked for again.
		otherModel := reported != "m-b" && reported != ""
		kept := ran(reported, "high", "m-b")
		if otherModel {
			kept = open(reported, "high", "m-b")
		}
		switch effortReply {
		case "value":
			return ran(reported, "high", "m-b")
		case "refused":
			return ran(reported, "low", "m-b")
		case "empty":
			return kept
		default:
			return onCodex(ran(reported, "high", "m-b"), kept)
		}
	}
}

// matrixRun brings a new thread to the moment of one row.
func matrixRun(t *testing.T, th *thread, a matrixAgent, harness, moment, modelReply, effortReply string) {
	t.Helper()
	start := func(model, effort string) {
		th.setModelAndEffort(model, effort)
		if _, err := th.Start(StartSessionRequest{Harness: harness}); err != nil {
			t.Fatal(err)
		}
	}
	switch moment {
	case "start":
		a.set(t, "row", modelReply, effortReply)
		start("m-b", "high")
	case "live":
		a.set(t, "good", "changed", "value")
		start("m-a", "high")
		a.set(t, "row", modelReply, effortReply)
		if err := th.SetConfigOption(t.Context(), "model", "m-b"); err != nil {
			t.Fatal(err)
		}
		if effortReply != "refused" {
			return
		}
		// A reply without options leaves the session's effort option in place.
		if err := th.SetConfigOption(t.Context(), "reasoning_effort", "max"); err == nil {
			t.Fatal("the refused effort was accepted")
		}
	case "resume":
		a.set(t, "good", "changed", "value")
		start("m-b", "high")
		th.Stop()
		a.set(t, "row", modelReply, effortReply)
		if err := matrixResume(th); err != nil {
			t.Fatal(err)
		}
	case "failed":
		a.set(t, "fail", modelReply, effortReply)
		th.setModelAndEffort("m-b", "high")
		if _, err := th.Start(StartSessionRequest{Harness: harness}); err == nil {
			t.Fatal("the start did not fail")
		}
	case "interrupted":
		a.set(t, "hang", modelReply, effortReply)
		th.setModelAndEffort("m-b", "high")
		p, err := th.begin(StartSessionRequest{Harness: harness})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = th.finish(p)
		}()
		waitUntil(t, "session/new", func() bool { return slices.Contains(a.log(), "new") })
		th.Stop()
		<-done
	}
}

func matrixResume(th *thread) error {
	p, err := th.beginResume()
	if err != nil {
		return err
	}
	_, err = th.finish(p)
	return err
}

func TestModelEffortMatrix(t *testing.T) {
	for _, moment := range matrixMoments {
		for _, modelReply := range matrixModelReplies {
			for _, effortReply := range matrixEffortReplies {
				for _, harness := range []string{"codex", "claude"} {
					name := strings.Join([]string{moment, "model " + modelReply, "effort " + effortReply, harness}, "/")
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						a := matrixAgent{filepath.Join(t.TempDir(), "agent")}
						th := newThread(&eventLog{}, t.TempDir())
						th.lookup = func(string) (acp.AgentConfig, error) { return a.config(harness), nil }
						t.Cleanup(th.Stop)
						matrixRun(t, th, a, harness, moment, modelReply, effortReply)

						want := matrixExpect(moment, modelReply, effortReply).on(harness)
						snap, meta := th.Snapshot(), th.persistedMeta()
						savedModel := want.model
						if moment == "interrupted" { // a stopped thread
							savedModel = ""
						}
						if snap.Model != want.model || snap.Effort != want.effort {
							t.Errorf("shown %q/%q, want %q/%q", snap.Model, snap.Effort, want.model, want.effort)
						}
						if meta.Model != savedModel || meta.Effort != want.saved || meta.RequestedEffort != want.savedRequest {
							t.Errorf("saved %q/%q, requested effort %q; want %q/%q, %q", meta.Model, meta.Effort,
								meta.RequestedEffort, savedModel, want.saved, want.savedRequest)
						}

						// A request left open by a start or resume is never left unsaid. A stop is the operator's own.
						told := slices.ContainsFunc(snap.Events, func(e SessionEvent) bool {
							return e.Kind == EvSystem && (strings.Contains(e.Message, "not applied") ||
								strings.Contains(e.Message, "not confirmed"))
						})
						if want.savedRequest != "" && moment != "interrupted" && !told {
							t.Errorf("no notice that effort %q was not applied", want.savedRequest)
						}
						// Nor is running on another effort than the one asked for. A refusal has its own notice.
						if harness != "codex" && (moment == "start" || moment == "resume") && want.effort != "" && want.effort != "high" {
							mismatch := "Requested effort high was not applied; session runs at " + want.effort
							exact := slices.ContainsFunc(snap.Events, func(e SessionEvent) bool {
								return e.Kind == EvSystem && e.Message == mismatch
							})
							if !told || effortReply != "refused" && !exact {
								t.Errorf("no notice %q", mismatch)
							}
						}

						th.Stop()
						a.set(t, "record", "changed", "value")
						if err := matrixResume(th); err != nil {
							t.Fatal(err)
						}
						if m, e := a.requested(); m != want.askModel || e != want.askEffort {
							t.Errorf("resume requested %q/%q, want %q/%q", m, e, want.askModel, want.askEffort)
						}
					})
				}
			}
		}
	}
}

// matrixManager opens a session manager on the state in dir, with a as the agent of every harness.
func matrixManager(t *testing.T, a matrixAgent, dir, root string) *SessionManager {
	t.Helper()
	store := newStateStore(dir, t.Logf)
	reg := NewWorkspaceRegistry(&recorder{})
	reg.AttachStore(store)
	if len(reg.List()) == 0 {
		if _, err := reg.Add(AddWorkspaceRequest{Name: "ws", Roots: []string{root}}); err != nil {
			t.Fatal(err)
		}
	}
	m := NewSessionManager(&recorder{}, reg)
	m.lookup = func(harness string) (acp.AgentConfig, error) { return a.config(harness), nil }
	m.AttachStore(store)
	t.Cleanup(m.Shutdown)
	return m
}

// A request that is still pending wins over an effort the session reported while it was starting.
func TestHandoffAndResumePreferPendingEffort(t *testing.T) {
	a := matrixAgent{filepath.Join(t.TempDir(), "agent")}
	a.set(t, "update-hang", "changed", "value")
	m := matrixManager(t, a, filepath.Join(t.TempDir(), "state"), t.TempDir())
	id := createThread(t, m, CreateThreadRequest{Harness: "claude", Effort: "xhigh"}).ThreadID
	th, err := m.get(id)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the reported effort", func() bool { return th.Snapshot().Effort == "high" })
	th.Stop()
	if s, meta := th.Snapshot(), th.persistedMeta(); s.Effort == "xhigh" || meta.Effort != "high" || meta.RequestedEffort != "xhigh" {
		t.Fatalf("shown %q, saved %q, requested %q", s.Effort, meta.Effort, meta.RequestedEffort)
	}

	a.set(t, "record", "changed", "value")
	r, err := m.HandoffThread(t.Context(), id, mcpbroker.HandoffThreadArgs{})
	if err != nil {
		t.Fatal(err)
	}
	waitThreadState(t, m, r.TargetThreadID, StateIdle)
	if _, e := a.requested(); e != "xhigh" {
		t.Errorf("handoff requested %q, want xhigh", e)
	}

	a.set(t, "record", "changed", "value")
	if err := matrixResume(th); err != nil {
		t.Fatal(err)
	}
	if _, e := a.requested(); e != "xhigh" {
		t.Errorf("resume requested %q, want xhigh", e)
	}
}

// A request survives a failed start, a restart of the app and a handoff, and is never shown as confirmed.
func TestHandoffKeepsRequestedEffort(t *testing.T) {
	a := matrixAgent{filepath.Join(t.TempDir(), "agent")}
	dir, root := filepath.Join(t.TempDir(), "state"), t.TempDir()
	openState := func() *SessionManager { return matrixManager(t, a, dir, root) }

	a.set(t, "fail", "changed", "value")
	m := openState()
	id := createThread(t, m, CreateThreadRequest{Harness: "claude", Effort: "xhigh"}).ThreadID
	snap := waitThreadState(t, m, id, StateError)
	if !slices.ContainsFunc(snap.Events, func(e SessionEvent) bool {
		return e.Kind == EvSystem && strings.Contains(e.Message, "effort xhigh is kept")
	}) {
		t.Error("the failed start did not say that the effort was not applied")
	}
	m.Shutdown()

	m = openState()
	th, err := m.get(id)
	if err != nil {
		t.Fatal(err)
	}
	if s, meta := th.Snapshot(), th.persistedMeta(); s.Effort != "" || meta.RequestedEffort != "xhigh" {
		t.Fatalf("reloaded: shown %q, requested %q", s.Effort, meta.RequestedEffort)
	}

	a.set(t, "record", "changed", "value")
	r, err := m.HandoffThread(t.Context(), id, mcpbroker.HandoffThreadArgs{})
	if err != nil {
		t.Fatal(err)
	}
	waitThreadState(t, m, r.TargetThreadID, StateIdle)
	waitUntil(t, "the handed-off effort", func() bool {
		_, e := a.requested()
		return e == "xhigh"
	})
}

func TestStateWithoutRequestedEffortLoads(t *testing.T) {
	var old persistedThread
	raw := `{"threadId":"t1","title":"x","workspaceId":"w1","harness":"claude","cwd":"","effort":"high","lastSeq":0,
		"createdAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}`
	if err := json.Unmarshal([]byte(raw), &old); err != nil {
		t.Fatal(err)
	}
	if old.Effort != "high" || old.RequestedEffort != "" {
		t.Fatalf("loaded %q, requested %q", old.Effort, old.RequestedEffort)
	}
	out, err := json.Marshal(old)
	if err != nil || strings.Contains(string(out), "requestedEffort") {
		t.Fatalf("saved %s, %v", out, err)
	}
}
