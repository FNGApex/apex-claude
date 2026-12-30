package shell

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"apex/app/internal/mcpbroker"
	"apex/internal/config"
)

var (
	_ mcpbroker.OrchestrationParityBackend = (*SessionManager)(nil)

	// shortcut: task_cancel marks live in memory, so after an app restart a cancelled task reads as its last turn;
	// persist a thread field if that matters.
	cancelledTasks sync.Map // *thread -> struct{}
)

// Values of workState.
const (
	workWorking   = "working"
	workResult    = "result_available"
	workCancelled = "cancelled"
	workError     = "error"
)

const (
	defaultTaskWait  = 30 * time.Second
	maxTaskWait      = 45 * time.Second
	taskWaitPoll     = 50 * time.Millisecond
	maxHandoffOutput = 8000 // runes of the source's last message
)

// DelegateTask implements mcpbroker.OrchestrationParityBackend.
func (m *SessionManager) DelegateTask(ctx context.Context, callerThreadID string, args mcpbroker.DelegateTaskArgs) (mcpbroker.DelegateTaskResult, error) {
	var zero mcpbroker.DelegateTaskResult
	if strings.TrimSpace(args.Task) == "" {
		return zero, errors.New("delegate_task requires non-empty 'task'")
	}
	if args.Mode != "" && args.Mode != "async" && args.Mode != "wait" {
		return zero, fmt.Errorf("delegate_task mode must be \"async\" or \"wait\", got %q", args.Mode)
	}

	var childID string
	switch args.Isolation {
	case "", "shared":
		if args.SparseProfile != "" || args.Base != "" {
			return zero, errors.New("delegate_task sparseProfile and base require isolation \"worktree\"")
		}
		res, err := m.SpawnSubagent(ctx, callerThreadID, mcpbroker.SpawnSubagentArgs{
			Brief: args.Task, Title: args.Title, Role: args.Role, Harness: args.Harness,
			Model: args.Model, Effort: args.Effort, Skills: args.Skills,
		})
		if err != nil {
			return zero, err
		}
		childID = res.ThreadID
	case "worktree":
		slug := strings.TrimSpace(args.Slug)
		if slug == "" {
			if slug = deriveTaskSlug(args.Title); slug == "" {
				slug = deriveTaskSlug(args.Task)
			}
			if slug == "" {
				slug = "task"
			}
		}
		title := args.Title
		if role := strings.TrimSpace(args.Role); strings.TrimSpace(title) == "" && role != "" {
			title = fmt.Sprintf("%s (%s)", role, slug)
		}
		res, err := m.delegateWorker(ctx, callerThreadID, mcpbroker.DelegateWorkerArgs{
			Slug: slug, Brief: prependSkillsPrompt(args.Skills, args.Task), Harness: args.Harness, Title: title,
			Base: args.Base, Item: args.Item, Skills: args.Skills, SparseProfile: args.SparseProfile,
		}, args.Model, args.Effort)
		if err != nil {
			return zero, err
		}
		childID = res.ThreadID
	default:
		return zero, fmt.Errorf("delegate_task isolation must be \"shared\" or \"worktree\", got %q", args.Isolation)
	}

	child, err := m.get(childID)
	if err != nil {
		return zero, err
	}
	out := mcpbroker.DelegateTaskResult{TaskID: childID, ChildThreadID: childID}
	if args.Mode != "wait" {
		st := taskState(child)
		out.Status, out.WorkState = string(StateRunning), workWorking
		out.Branch, out.WorktreePath = st.Branch, st.WorktreePath
		return out, nil
	}

	// The result is returned inline, so hold back the completion auto-report while we wait.
	// shortcut: a child that finishes before this line also reports; pass the flag into the spawn if that shows up.
	child.mu.Lock()
	child.sentToParent = true
	child.mu.Unlock()

	wait := defaultTaskWait
	if args.TimeoutMs > 0 {
		wait = time.Duration(min(args.TimeoutMs, int(maxTaskWait/time.Millisecond))) * time.Millisecond
	}
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	tick := time.NewTicker(taskWaitPoll)
	defer tick.Stop()
	st := taskState(child)
wait:
	for st.WorkState == workWorking {
		select {
		case <-ctx.Done():
			break wait
		case <-timeout.C:
			break wait
		case <-tick.C:
			st = taskState(child)
		}
	}
	if st.WorkState == workWorking {
		// Give the report back. completePromptTurn reads the flag under mu, so a turn still running will report.
		child.mu.Lock()
		if child.state == StateRunning || child.state == StateWaitingPermission {
			child.sentToParent = false
		}
		child.mu.Unlock()
		st = taskState(child)
		out.WaitTimedOut = st.WorkState == workWorking
	}
	out.Status, out.WorkState, out.Summary = st.Status, st.WorkState, st.Summary
	out.Branch, out.WorktreePath = st.Branch, st.WorktreePath
	return out, nil
}

// deriveTaskSlug turns free text into a worker slug (^[a-z0-9][a-z0-9-]{0,39}$), or "" when nothing usable remains.
func deriveTaskSlug(s string) string {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	slug := strings.Join(words, "-")
	return strings.TrimRight(slug[:min(len(slug), 40)], "-")
}

// taskState reads a child's work state, latest summary and checkout.
func taskState(t *thread) mcpbroker.TaskStatusResult {
	snap := t.Snapshot()
	t.mu.Lock()
	busy := t.recovering || len(t.inbox) > 0 || (len(t.promptQueue) > 0 && !t.queuePaused)
	summary := t.lastOutput
	res := mcpbroker.TaskStatusResult{TaskID: t.id, Status: string(t.state), Branch: t.branchName}
	if t.workerID != "" {
		res.WorktreePath = t.cwd
	}
	state := t.state
	t.mu.Unlock()

	// The newest turn end or error decides how a settled thread finished.
	ended, errMsg := "", ""
	for i := len(snap.Events) - 1; i >= 0 && ended == ""; i-- {
		switch ev := snap.Events[i]; ev.Kind {
		case EvError:
			ended, errMsg = workError, ev.Message
		case EvTurnComplete:
			ended = workResult
			if ev.StopReason == "cancelled" {
				ended = workCancelled
			}
		}
	}
	_, cancelled := cancelledTasks.Load(t)
	switch {
	case state == StateRunning || state == StateWaitingPermission || state == StateStarting || busy:
		res.WorkState = workWorking
	case cancelled:
		res.WorkState = workCancelled
	case state == StateError:
		res.WorkState = workError
	case ended != "":
		res.WorkState = ended
	case state == StateStopped:
		res.WorkState = workCancelled
	default:
		res.WorkState = workResult
	}
	if res.WorkState == workError && errMsg != "" {
		summary = strings.TrimSpace(errMsg + "\n\n" + summary)
	}
	res.Summary = strings.TrimSpace(summary)
	return res
}

// ownedTask returns taskID's thread only when callerThreadID is its parent.
func (m *SessionManager) ownedTask(callerThreadID, taskID string) (*thread, error) {
	if _, err := m.get(callerThreadID); err != nil {
		return nil, err
	}
	t, err := m.get(strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	parent := t.parentThreadID
	t.mu.Unlock()
	if parent != callerThreadID {
		return nil, fmt.Errorf("task %q is not a child of this thread", taskID)
	}
	return t, nil
}

// TaskStatus implements mcpbroker.OrchestrationParityBackend.
func (m *SessionManager) TaskStatus(_ context.Context, callerThreadID string, args mcpbroker.TaskStatusArgs) (mcpbroker.TaskStatusResult, error) {
	t, err := m.ownedTask(callerThreadID, args.TaskID)
	if err != nil {
		return mcpbroker.TaskStatusResult{}, err
	}
	return taskState(t), nil
}

// TaskCancel implements mcpbroker.OrchestrationParityBackend. A task that already finished keeps its result.
func (m *SessionManager) TaskCancel(_ context.Context, callerThreadID string, args mcpbroker.TaskCancelArgs) (mcpbroker.TaskCancelResult, error) {
	t, err := m.ownedTask(callerThreadID, args.TaskID)
	if err != nil {
		return mcpbroker.TaskCancelResult{}, err
	}
	if taskState(t).WorkState == workWorking {
		cancelledTasks.Store(t, struct{}{})
	}
	if err := m.StopThread(t.id); err != nil {
		return mcpbroker.TaskCancelResult{}, err
	}
	st := taskState(t)
	return mcpbroker.TaskCancelResult{TaskID: t.id, Status: st.Status, WorkState: st.WorkState, Reason: args.Reason}, nil
}

// rootCaller returns the caller, refusing child threads: settle and handoff would let them act outside their task.
func (m *SessionManager) rootCaller(callerThreadID string) (*thread, error) {
	caller, err := m.get(callerThreadID)
	if err != nil {
		return nil, err
	}
	caller.mu.Lock()
	child := caller.parentThreadID != "" || caller.role == RoleWorker || caller.role == RoleSubagent
	caller.mu.Unlock()
	if child {
		return nil, ErrWorkerCannotDelegate
	}
	return caller, nil
}

// SettleThread implements mcpbroker.OrchestrationParityBackend.
func (m *SessionManager) SettleThread(_ context.Context, callerThreadID string, args mcpbroker.SettleThreadArgs) (mcpbroker.SettleThreadResult, error) {
	var zero mcpbroker.SettleThreadResult
	caller, err := m.rootCaller(callerThreadID)
	if err != nil {
		return zero, err
	}
	target, err := m.get(strings.TrimSpace(args.ThreadID))
	if err != nil {
		return zero, err
	}
	if target == caller {
		return zero, errors.New("settle_thread cannot settle your own thread while its turn is active")
	}
	if err := m.checkPeerTarget(caller, target); err != nil {
		return zero, fmt.Errorf("settle_thread %w", err)
	}
	archive := args.Archive == nil || *args.Archive
	summary := taskState(target).Summary
	if archive {
		err = m.ArchiveThread(target.id)
	} else {
		err = m.StopThread(target.id)
	}
	if err != nil {
		return zero, err
	}
	info := target.info()
	return mcpbroker.SettleThreadResult{
		ThreadID: target.id,
		Title:    info.Title,
		Status:   string(info.State),
		Archived: target.isArchived(),
		Summary:  summary,
	}, nil
}

// HandoffThread implements mcpbroker.OrchestrationParityBackend: a new top-level thread seeded with the source's
// context. The source is left as it is.
func (m *SessionManager) HandoffThread(ctx context.Context, callerThreadID string, args mcpbroker.HandoffThreadArgs) (mcpbroker.HandoffThreadResult, error) {
	var zero mcpbroker.HandoffThreadResult
	caller, err := m.rootCaller(callerThreadID)
	if err != nil {
		return zero, err
	}
	source := caller
	if id := strings.TrimSpace(args.ThreadID); id != "" {
		if source, err = m.get(id); err != nil {
			return zero, err
		}
	}
	if source != caller {
		if err := m.checkPeerTarget(caller, source); err != nil {
			return zero, fmt.Errorf("handoff_thread %w", err)
		}
	}

	title := source.displayLabel()
	source.mu.Lock()
	sourceWS, cwd, branch, harness := source.workspaceID, source.cwd, source.branchName, source.harness
	account, model, effort, last := source.accountID, source.requestedModel, cmp.Or(source.requestedEffort, source.effort), source.lastOutput
	source.mu.Unlock()

	workspaceID, targetEnv, err := m.resolveHandoffTarget(sourceWS, args.TargetEnv)
	if err != nil {
		return zero, err
	}

	// Account, model and effort only carry over within the same harness.
	if h := strings.TrimSpace(args.Harness); h != "" && h != harness {
		harness, account, model, effort = h, "", "", ""
	}
	if args.Model != "" {
		model = args.Model
	}
	if args.Effort != "" {
		effort = args.Effort
	}

	var b strings.Builder
	fmt.Fprintf(&b, "You are continuing work handed off from thread %q (threadId: %s).\n", title, source.id)
	if branch != "" {
		fmt.Fprintf(&b, "Source branch: %s\n", branch)
	}
	if cwd != "" {
		fmt.Fprintf(&b, "Source working directory: %s\n", cwd)
	}
	if s := strings.TrimSpace(args.Summary); s != "" {
		fmt.Fprintf(&b, "\nHandoff summary:\n%s\n", s)
	}
	if s := strings.TrimSpace(last); s != "" {
		fmt.Fprintf(&b, "\nLast assistant message of the source thread:\n%s\n", truncateRunes(s, maxHandoffOutput))
	}

	req := mcpbroker.LaunchThreadArgs{
		Title:       truncateRunes("handoff: "+title, 72),
		Prompt:      b.String(),
		Harness:     harness,
		AccountID:   account,
		Model:       model,
		Effort:      effort,
		WorkspaceID: workspaceID,
	}
	if workspaceID == sourceWS && cwd != "" {
		if dir, err := m.resolveSessionCwd(workspaceID, "", cwd); err == nil {
			req.Cwd = dir
		}
	}
	res, err := m.LaunchThread(ctx, callerThreadID, req)
	if err != nil {
		return zero, err
	}
	return mcpbroker.HandoffThreadResult{
		SourceThreadID: source.id,
		TargetThreadID: res.ThreadID,
		TargetEnv:      targetEnv,
		Branch:         branch,
	}, nil
}

// resolveHandoffTarget maps targetEnv (empty, a workspace id or name, or an environment target such as "local" or
// "wsl") to a workspace, preferring the source's.
func (m *SessionManager) resolveHandoffTarget(sourceWS, targetEnv string) (workspaceID, env string, err error) {
	q := strings.TrimSpace(targetEnv)
	envOf := func(w WorkspaceEntry) string {
		if w.EnvTarget == "" {
			return config.EnvLocal
		}
		return w.EnvTarget
	}
	list := m.workspaces.List()
	source := slices.IndexFunc(list, func(w WorkspaceEntry) bool { return w.ID == sourceWS })
	if source >= 0 {
		s := list[source]
		if q == "" || strings.EqualFold(q, envOf(s)) || strings.EqualFold(q, s.EnvSummary) {
			return sourceWS, envOf(s), nil
		}
	} else if q == "" || strings.EqualFold(q, config.EnvLocal) {
		return sourceWS, config.EnvLocal, nil
	}
	for _, w := range list {
		if w.ID == q {
			return w.ID, envOf(w), nil
		}
	}
	var matches []WorkspaceEntry
	for _, w := range list {
		if strings.EqualFold(w.Name, q) || strings.EqualFold(envOf(w), q) || strings.EqualFold(w.EnvSummary, q) {
			matches = append(matches, w)
		}
	}
	switch len(matches) {
	case 0:
		return "", "", fmt.Errorf("handoff_thread: no workspace matches targetEnv %q", q)
	case 1:
		return matches[0].ID, envOf(matches[0]), nil
	}
	ids := make([]string, len(matches))
	for i, w := range matches {
		ids[i] = fmt.Sprintf("%s (%s)", w.ID, w.Name)
	}
	return "", "", fmt.Errorf("handoff_thread: targetEnv %q matches several workspaces: %s; pass a workspace id", q, strings.Join(ids, ", "))
}

// deliverSteer is the default soft non-interrupting steer delivery for send_message when targeting a busy thread:
// the message is prioritized at the front of the prompt queue without cancelling the active turn or blocking the
// sender, so it reaches the agent on its next apexcode tool result (via drainSteerNudge) or runs immediately when the
// active turn yields, and emits EvA2AMessage immediately. In any non-busy state (idle, starting, etc.) it falls back
// to deliverIncoming.
func (t *thread) deliverSteer(ev SessionEvent, qt queuedTurn) (string, int, error) {
	var depth int
	t.update(func() []SessionEvent {
		if t.closed || t.archived || t.cancelling || len(t.promptQueue) >= maxPromptQueue ||
			(t.state != StateRunning && t.state != StateWaitingPermission) {
			return nil
		}
		t.promptQueueSeq++
		t.insertQueuedPromptLocked(queuedUserPrompt{
			id:          fmt.Sprintf("q%d", t.promptQueueSeq),
			text:        qt.prompt,
			mode:        PromptDeliveryHard,
			queuedAt:    t.now().UTC().Format(time.RFC3339),
			userEmitted: true, // the A2A event below is its transcript entry
		})
		depth = len(t.promptQueue)
		ev.Kind = EvA2AMessage
		ev.A2ADirection = A2AIncoming
		return []SessionEvent{ev, t.stateEventLocked()}
	})
	if depth == 0 {
		return t.deliverIncoming(ev, qt)
	}
	return "steering", depth, nil
}
