package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp/acptest"
	"apex/app/internal/mcpbroker"
	"apex/internal/config"
)

func parityEnv(t *testing.T) (*SessionManager, *cp5Recorder, ThreadInfo) {
	t.Helper()
	m, _, _, rec := newCP5Env(t, initGitRepo(t, true))
	root := createThread(t, m, CreateThreadRequest{Harness: "fake", Title: "Root"})
	waitThreadState(t, m, root.ThreadID, StateIdle)
	return m, rec, root
}

// gatedPrompt keeps a fake agent busy until the returned gate is opened.
func gatedPrompt(t *testing.T, reply string) (prompt string, open func()) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate")
	return acptest.PrefixWaitFile + gate + ":" + reply, func() { writeT(t, gate, "") }
}

func incomingA2A(t *testing.T, m *SessionManager, id string) []SessionEvent {
	t.Helper()
	snap, err := m.Snapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []SessionEvent
	for _, ev := range snap.Events {
		if ev.Kind == EvA2AMessage && ev.A2ADirection == A2AIncoming {
			out = append(out, ev)
		}
	}
	return out
}

func TestDelegateTaskAsyncAndWait(t *testing.T) {
	m, _, root := parityEnv(t)
	ctx := context.Background()

	for _, bad := range []mcpbroker.DelegateTaskArgs{
		{Task: "  "},
		{Task: "x", Mode: "later"},
		{Task: "x", Isolation: "vm"},
		{Task: "x", SparseProfile: "p"},
	} {
		if _, err := m.DelegateTask(ctx, root.ThreadID, bad); err == nil {
			t.Fatalf("DelegateTask(%+v) succeeded", bad)
		}
	}

	prompt, open := gatedPrompt(t, "async done")
	res, err := m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt})
	if err != nil {
		t.Fatal(err)
	}
	if res.TaskID == "" || res.TaskID != res.ChildThreadID || res.Status != "running" || res.WorkState != workWorking {
		t.Fatalf("async result = %+v", res)
	}
	open()
	waitUntil(t, "async auto-report", func() bool { return len(incomingA2A(t, m, root.ThreadID)) == 1 })
	waitThreadState(t, m, root.ThreadID, StateIdle)

	// wait mode returns the result inline and does not also wake the parent.
	prompt, open = gatedPrompt(t, "inline done")
	time.AfterFunc(300*time.Millisecond, open) // after the wait has claimed the report
	res, err = m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt, Mode: "wait", TimeoutMs: 15000})
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkState != workResult || res.WaitTimedOut || !strings.Contains(res.Summary, "inline done") {
		t.Fatalf("wait result = %+v", res)
	}
	waitThreadState(t, m, res.TaskID, StateIdle)

	// A timed-out wait hands the report back to the completion hook.
	prompt, open = gatedPrompt(t, "late done")
	res, err = m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt, Mode: "wait", TimeoutMs: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !res.WaitTimedOut || res.WorkState != workWorking {
		t.Fatalf("timeout result = %+v", res)
	}
	open()
	waitUntil(t, "late auto-report", func() bool { return len(incomingA2A(t, m, root.ThreadID)) == 2 })
	if got := incomingA2A(t, m, root.ThreadID)[1].A2ABody; !strings.Contains(got, "late done") {
		t.Fatalf("second report = %q (the inline wait must not have reported)", got)
	}
}

func TestDelegateTaskWorktreeSparse(t *testing.T) {
	repoDir := initGitRepo(t, true)
	if _, err := config.Save(repoDir, &config.Config{
		Version:   config.CurrentVersion,
		Worktrees: &config.WorktreesConfig{SparseProfiles: map[string][]string{"docs": {"/README.md"}}},
	}, false); err != nil {
		t.Fatal(err)
	}
	m, _, _, _ := newCP5Env(t, repoDir)
	root := createThread(t, m, CreateThreadRequest{Harness: "fake", Title: "Root"})
	waitThreadState(t, m, root.ThreadID, StateIdle)
	ctx := context.Background()

	check := func(title, wantBranch string) {
		t.Helper()
		res, err := m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{
			Task: "noop", Title: title, Isolation: "worktree", SparseProfile: "docs",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Branch != wantBranch {
			t.Fatalf("branch = %q, want %q", res.Branch, wantBranch)
		}
		if _, err := os.Stat(filepath.Join(res.WorktreePath, "README.md")); err != nil {
			t.Fatalf("sparse include missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(res.WorktreePath, ".agents")); !os.IsNotExist(err) {
			t.Fatalf("sparse exclude present: %v", err)
		}
	}
	check("Fix the Docs!", "apex/001-fix-the-docs")
	m.SetApex(nil) // headless fallback goes straight to worker.SpawnSparse
	check("Again", "apex/002-again")

	_, err := m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: "x", Isolation: "worktree", SparseProfile: "nope"})
	if err == nil || !strings.Contains(err.Error(), "not defined") {
		t.Fatalf("unknown profile: %v", err)
	}
}

func TestT3ParityTaskStatusAndCancel(t *testing.T) {
	m, _, root := parityEnv(t)
	ctx := context.Background()
	other := createThread(t, m, CreateThreadRequest{Harness: "fake", Title: "Other"})
	waitThreadState(t, m, other.ThreadID, StateIdle)

	prompt, _ := gatedPrompt(t, "never")
	res, err := m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt})
	if err != nil {
		t.Fatal(err)
	}
	st, err := m.TaskStatus(ctx, root.ThreadID, mcpbroker.TaskStatusArgs{TaskID: res.TaskID})
	if err != nil || st.WorkState != workWorking {
		t.Fatalf("status = %+v, %v", st, err)
	}
	if _, err := m.TaskStatus(ctx, other.ThreadID, mcpbroker.TaskStatusArgs{TaskID: res.TaskID}); err == nil {
		t.Fatal("foreign task_status succeeded")
	}
	if _, err := m.TaskCancel(ctx, other.ThreadID, mcpbroker.TaskCancelArgs{TaskID: res.TaskID}); err == nil {
		t.Fatal("foreign task_cancel succeeded")
	}
	waitThreadState(t, m, res.TaskID, StateRunning)

	c, err := m.TaskCancel(ctx, root.ThreadID, mcpbroker.TaskCancelArgs{TaskID: res.TaskID, Reason: "superseded"})
	if err != nil || c.WorkState != workCancelled || c.Status != string(StateStopped) || c.Reason != "superseded" {
		t.Fatalf("cancel = %+v, %v", c, err)
	}
	st, err = m.TaskStatus(ctx, root.ThreadID, mcpbroker.TaskStatusArgs{TaskID: res.TaskID})
	if err != nil || st.WorkState != workCancelled {
		t.Fatalf("status after cancel = %+v, %v", st, err)
	}

	// Cancelling a finished task keeps its result.
	prompt, open := gatedPrompt(t, "finished")
	open()
	res, err = m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt, Mode: "wait", TimeoutMs: 15000})
	if err != nil {
		t.Fatal(err)
	}
	c, err = m.TaskCancel(ctx, root.ThreadID, mcpbroker.TaskCancelArgs{TaskID: res.TaskID})
	if err != nil || c.WorkState != workResult {
		t.Fatalf("cancel finished = %+v, %v", c, err)
	}
}

func TestSettleThread(t *testing.T) {
	m, _, root := parityEnv(t)
	ctx := context.Background()
	peer := createThread(t, m, CreateThreadRequest{Harness: "fake", Title: "Peer"})
	waitThreadState(t, m, peer.ThreadID, StateIdle)

	if _, err := m.SettleThread(ctx, root.ThreadID, mcpbroker.SettleThreadArgs{ThreadID: root.ThreadID}); err == nil {
		t.Fatal("settled self")
	}
	prompt, _ := gatedPrompt(t, "never")
	task, err := m.DelegateTask(ctx, root.ThreadID, mcpbroker.DelegateTaskArgs{Task: prompt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SettleThread(ctx, task.TaskID, mcpbroker.SettleThreadArgs{ThreadID: peer.ThreadID}); err == nil {
		t.Fatal("child thread settled a peer")
	}

	keep := false
	res, err := m.SettleThread(ctx, root.ThreadID, mcpbroker.SettleThreadArgs{ThreadID: task.TaskID, Archive: &keep})
	if err != nil || res.Archived || res.Status != string(StateStopped) {
		t.Fatalf("settle without archive = %+v, %v", res, err)
	}
	res, err = m.SettleThread(ctx, root.ThreadID, mcpbroker.SettleThreadArgs{ThreadID: peer.ThreadID})
	if err != nil || !res.Archived || res.Status != string(StateStopped) {
		t.Fatalf("settle = %+v, %v", res, err)
	}
}

func TestHandoffThread(t *testing.T) {
	m, rec, root := parityEnv(t)
	ctx := context.Background()
	otherWS, err := m.workspaces.Add(AddWorkspaceRequest{Name: "elsewhere", Roots: []string{realTemp(t)}})
	if err != nil {
		t.Fatal(err)
	}
	prompt, open := gatedPrompt(t, "parser half done")
	open()
	if err := m.SendPrompt(root.ThreadID, prompt); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, &rec.recorder, root.ThreadID, 1)

	if _, err := m.HandoffThread(ctx, root.ThreadID, mcpbroker.HandoffThreadArgs{TargetEnv: "mars"}); err == nil {
		t.Fatal("unknown targetEnv accepted")
	}
	for _, tc := range []struct{ targetEnv, wantWS string }{{"", "w1"}, {"local", "w1"}, {"elsewhere", otherWS.ID}} {
		res, err := m.HandoffThread(ctx, root.ThreadID, mcpbroker.HandoffThreadArgs{TargetEnv: tc.targetEnv, Summary: "finish the tests"})
		if err != nil {
			t.Fatal(err)
		}
		target, err := m.get(res.TargetThreadID)
		if err != nil {
			t.Fatal(err)
		}
		info := target.info()
		if res.SourceThreadID != root.ThreadID || res.TargetEnv != "local" || res.Branch != "feat/apexcode" ||
			info.WorkspaceID != tc.wantWS || info.ParentThreadID != "" {
			t.Fatalf("handoff(%q) = %+v, info %+v", tc.targetEnv, res, info)
		}
		seed := incomingA2A(t, m, res.TargetThreadID)
		if len(seed) != 1 || !strings.Contains(seed[0].A2ABody, "finish the tests") ||
			!strings.Contains(seed[0].A2ABody, "parser half done") {
			t.Fatalf("handoff seed = %+v", seed)
		}
		waitThreadState(t, m, res.TargetThreadID, StateIdle)
	}
}

func TestSendMessageSteerVersusQueue(t *testing.T) {
	m, rec, root := parityEnv(t)
	ctx := context.Background()
	peer := createThread(t, m, CreateThreadRequest{Harness: "fake", Title: "Peer"})
	waitThreadState(t, m, peer.ThreadID, StateIdle)
	prompt, open := gatedPrompt(t, "done")
	if err := m.SendPrompt(peer.ThreadID, prompt); err != nil {
		t.Fatal(err)
	}
	waitThreadState(t, m, peer.ThreadID, StateRunning)

	send := func(body, delivery string) (mcpbroker.SendMessageResult, error) {
		return m.SendMessage(ctx, root.ThreadID, mcpbroker.SendMessageArgs{To: peer.ThreadID, Body: body, Delivery: delivery})
	}
	if _, err := send("x", "shout"); err == nil {
		t.Fatal("invalid delivery accepted")
	}
	if res, err := send("later please", "queue"); err != nil || res.Delivery != "queued" {
		t.Fatalf("queue = %+v, %v", res, err)
	}
	if res, err := send("change course", "steer"); err != nil || res.Delivery != "steering" {
		t.Fatalf("steer = %+v, %v", res, err)
	}
	nudges := m.DrainSteerNudge(peer.ThreadID)
	if len(nudges) != 1 || !strings.Contains(nudges[0], "change course") || !strings.HasPrefix(nudges[0], "[A2A message from ") {
		t.Fatalf("nudges = %q", nudges)
	}
	snap, err := m.Snapshot(peer.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StateRunning {
		t.Fatalf("steer cancelled the turn: %s", snap.State)
	}
	open()
	waitThreadTurns(t, m, &rec.recorder, peer.ThreadID, 2) // the active turn, then the queued message

	// An undrained steer runs right after the active turn.
	prompt, open = gatedPrompt(t, "done")
	if err := m.SendPrompt(peer.ThreadID, prompt); err != nil {
		t.Fatal(err)
	}
	if _, err := send("after this", "steer"); err != nil {
		t.Fatal(err)
	}
	open()
	waitThreadTurns(t, m, &rec.recorder, peer.ThreadID, 4)
}
