package shell

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"apex/internal/swarm"
)

// AttachHostSessionRequest attaches a thin frontend thread to a swarm's host-owned ACP session.
type AttachHostSessionRequest struct {
	HostID        string `json:"hostId"`
	SwarmID       string `json:"swarmId"`
	ForceTakeover bool   `json:"forceTakeover,omitempty"`
	Harness       string `json:"harness,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
	Title         string `json:"title,omitempty"`
	AutoApprove   *bool  `json:"autoApprove,omitempty"`
}

var errRemoteUnsupported = errors.New("not supported on hosted swarm threads")

// remoteHostService is the part of SwarmService that hosted threads use. No thread or manager lock may be held across
// a call to it.
type remoteHostService interface {
	hostClient(hostID string) (*swarm.Client, SwarmHostProfile, error)
	acquireHostLock(ctx context.Context, hostID, swarmID string, force bool) (swarm.SwarmLock, error)
	releaseHostLock(ctx context.Context, hostID, swarmID string) error
	ownedHostLock(hostID, swarmID string) (swarm.SwarmLock, bool)
	hostLockRejected(hostID, swarmID, lockID string)
}

type remoteKey struct{ hostID, swarmID string }

// remoteSem is a mutex whose lock can be abandoned.
type remoteSem chan struct{}

func newRemoteSem() remoteSem { return make(remoteSem, 1) }

func (s remoteSem) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s remoteSem) unlock() { <-s }

// remoteKeyLocks outlive the threads of a (host, swarm) pair, so a new attachment cannot interleave with the release
// of the previous one. open serializes attach and resume; lease serializes lock acquisition and release.
type remoteKeyLocks struct{ open, lease remoteSem }

type remoteTiming struct {
	busyPoll, idlePoll time.Duration // the event stream is lossy, so the host is also polled
	rpc                time.Duration
	release            time.Duration // bounds detach, stop and shutdown on an unreachable host
	busyRetry          time.Duration
}

// remoteThreads is SessionManager's state for hosted threads.
type remoteThreads struct {
	svc    remoteHostService             // replaces the attached SwarmService in tests
	timing remoteTiming                  // immutable once threads exist
	locks  map[remoteKey]*remoteKeyLocks // guarded by regMu
}

func newRemoteThreads() remoteThreads {
	return remoteThreads{
		locks: map[remoteKey]*remoteKeyLocks{},
		timing: remoteTiming{
			busyPoll: 2 * time.Second, idlePoll: 20 * time.Second, rpc: 15 * time.Second,
			release: 3 * time.Second, busyRetry: 250 * time.Millisecond,
		},
	}
}

// remoteThread makes a thread a mirror of a host-owned ACP session: the thread never has a local client, and its
// transcript comes only from host events. The host numbers those events itself; that sequence is unrelated to the
// thread's own seq.
//
// The fields below the blank line are guarded by the thread's mu. Neither that nor emitMu is held across an RPC or a
// remoteHostService call.
type remoteThread struct {
	remoteKey
	hostName    string
	networkMode string
	svc         remoteHostService
	timing      remoteTiming
	*remoteKeyLocks
	syncing remoteSem // one snapshot request at a time

	run         *remoteRun // nil while stopped or closed; host events are ignored then
	hostSeq     int64      // last host event applied
	stateSeq    int64      // LastSeq of the last host state applied
	hostState   string
	hostErr     string
	startErr    string // why host.session.start failed, when the host does not say
	tools       map[string]bool
	power       string
	powerGen    uint64
	lock        *swarm.SwarmLock
	owned       bool
	lockGen     uint64
	expiry      *time.Timer // ends ownership when an owned lease is not renewed
	sending     *remoteSend // the prompt being delivered
	unconfirmed *remoteSend // a queued prompt that may have reached the host anyway
	acceptedSeq int64       // the user_message of the last accepted prompt; older host states predate that turn
	userCancel  bool        // the user cancelled the running turn, so its end pauses the queue
	backoff     bool        // the host was busy with its own work; a timer clears this
}

// remoteRun is one period of mirroring, from attach or resume to stop or close.
type remoteRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	full   atomic.Bool // the next sync also refreshes the power state
}

func (run *remoteRun) kick() {
	select {
	case run.wake <- struct{}{}:
	default:
	}
}

// remoteSend is a prompt taken off the queue for delivery.
type remoteSend struct {
	items    []queuedUserPrompt
	text     string
	afterSeq int64 // its user_message has a higher seq
	seq      int64 // its user_message, once seen
	cancel   bool  // cancel the turn as soon as it is accepted
}

// unsentError marks a failure that happened before a request left this machine.
type unsentError struct{ error }

func (e unsentError) Unwrap() error { return e.error }

// mayHaveArrived reports whether a request that failed with err could still have been carried out.
func mayHaveArrived(err error) bool {
	var unsent unsentError
	var rpcErr *swarm.RPCError
	var op *net.OpError
	switch {
	case err == nil, errors.As(err, &unsent), errors.As(err, &rpcErr), errors.Is(err, swarm.ErrSwarmLocked):
		return false
	case errors.As(err, &op) && op.Op == "dial", strings.HasPrefix(err.Error(), "swarmd HTTP 4"):
		return false
	}
	return true
}

func isHostBusy(err error) bool {
	var rpcErr *swarm.RPCError
	return errors.As(err, &rpcErr) && strings.Contains(rpcErr.Message, "host session busy")
}

// --- Views ---

type remoteView struct {
	hostID, hostName, swarmID, networkMode string
	power, holder                          string
	lock                                   *swarm.SwarmLock
	owned                                  bool
}

// remoteViewLocked is the zero value for a local thread.
func (t *thread) remoteViewLocked() remoteView {
	r := t.remote
	if r == nil {
		return remoteView{}
	}
	v := remoteView{
		hostID: r.hostID, hostName: r.hostName, swarmID: r.swarmID, networkMode: r.networkMode,
		power: r.power, lock: r.lock,
	}
	if r.sending != nil && v.power == swarm.PowerStateSleeping {
		v.power = swarm.PowerStateWaking
	}
	if r.lock != nil {
		if r.owned { // only our own lease is expressed in this machine's clock
			expires, err := time.Parse(time.RFC3339Nano, r.lock.ExpiresAt)
			v.owned = err == nil && t.now().Before(expires)
		} else {
			v.holder = cmp.Or(r.lock.ClientLabel, r.lock.ClientID)
		}
	}
	return v
}

func (t *thread) remoteStateLocked() RunState {
	r := t.remote
	switch {
	case t.closed || r.run == nil:
		return StateStopped
	case r.sending != nil || r.stateSeq < r.acceptedSeq || r.hostState == swarm.HostSessionBusy:
		if r.sending == nil && len(t.pending) > 0 {
			return StateWaitingPermission
		}
		return StateRunning
	case r.hostState == swarm.HostSessionStarting:
		return StateStarting
	case r.hostState == swarm.HostSessionIdle:
		return StateIdle
	case r.hostState == swarm.HostSessionError || r.startErr != "":
		return StateError
	}
	return StateStopped
}

// remoteStatus is what a state event and the roster show, for change detection.
type remoteStatus struct {
	state                                                           RunState
	err, session, harness, account, model, effort, mode, cwd, queue string
	contextUsed, contextSize                                        int64
	cost                                                            float64
	currency                                                        string
	paused                                                          bool
}

func (t *thread) remoteStatusLocked() remoteStatus {
	var queue strings.Builder
	for _, q := range t.promptQueue {
		queue.WriteString(q.id + string(q.mode) + " ")
	}
	return remoteStatus{
		state: t.state, err: t.errMsg, session: t.sessionID, harness: t.harness, account: t.accountID, model: t.model,
		effort: t.effort, mode: t.mode, cwd: t.cwd, queue: queue.String(), contextUsed: t.contextUsed,
		contextSize: t.contextSize, cost: t.costAmount, currency: t.costCurrency, paused: t.queuePaused,
	}
}

// remoteUpdate is update for hosted threads: it derives the run state after fn and adds a state event if anything
// visible changed. It publishes the roster when that or the lock or power state changed, or when publish is set.
func (t *thread) remoteUpdate(publish bool, fn func() []SessionEvent) {
	r := t.remote
	flat := func() (remoteView, swarm.SwarmLock) {
		v := t.remoteViewLocked()
		lock := v.lock
		if v.lock = nil; lock == nil {
			return v, swarm.SwarmLock{}
		}
		return v, *lock
	}
	t.update(func() []SessionEvent {
		status := t.remoteStatusLocked()
		view, lock := flat()
		evs := fn()
		t.state, t.errMsg = t.remoteStateLocked(), ""
		if t.state == StateError {
			t.errMsg = cmp.Or(r.startErr, r.hostErr, "host session error")
		}
		if t.remoteStatusLocked() != status {
			publish = false // the state event does it
			return append(evs, t.stateEventLocked())
		}
		if v, l := flat(); v != view || l != lock {
			publish = true
		}
		return evs
	})
	if publish && t.onState != nil {
		t.onState()
	}
}

// mirror applies host data to a mirroring thread, then sends the next queued prompt if the host is free. A nil run
// means the current one. It reports whether fn ran.
func (t *thread) mirror(run *remoteRun, fn func(run *remoteRun) []SessionEvent) bool {
	r := t.remote
	var send *remoteSend
	ran := false
	t.remoteUpdate(false, func() []SessionEvent {
		if t.closed || r.run == nil || run != nil && r.run != run {
			return nil
		}
		ran, run = true, r.run
		evs := fn(run)
		send = t.takeQueuedLocked(false)
		return evs
	})
	if send != nil {
		go func() { _, _ = t.deliverRemote(run, send, false, false) }()
	}
	return ran
}

// --- Host events ---

// applyHostEventLocked records one host event. The caller has checked its seq.
func (t *thread) applyHostEventLocked(ev swarm.HostSessionEvent) []SessionEvent {
	r := t.remote
	r.hostSeq = ev.Seq
	var out []SessionEvent
	chunk := func(kind EventKind) {
		for _, part := range splitUTF8Chunks(ev.Text, maxCoalescedChunkBytes) {
			out = append(out, SessionEvent{Kind: kind, Text: part})
		}
	}
	switch ev.Kind {
	case "user_message":
		t.turnOutput = ""
		t.confirmPromptLocked(ev)
		out = []SessionEvent{{Kind: EvUserMessage, Text: ev.Text}}
	case "agent_chunk":
		t.turnOutput = appendTail(t.turnOutput, ev.Text, maxOutputBytes)
		t.lastOutput = t.turnOutput
		chunk(EvAgentChunk)
	case "thought_chunk":
		chunk(EvThoughtChunk)
	case "tool_call":
		kind := EvToolCall
		if r.tools[ev.ToolCallID] {
			kind = EvToolUpdate
		}
		if r.tools == nil {
			r.tools = map[string]bool{}
		}
		r.tools[ev.ToolCallID] = true
		out = []SessionEvent{{Kind: kind, ToolCallID: ev.ToolCallID, Title: ev.ToolTitle, ToolKind: ev.ToolKind,
			Status: ev.ToolStatus, RawInput: ev.RawInput, RawOutput: ev.RawOutput}}
	case "permission":
		if ev.Permission != nil {
			out = t.addPermissionLocked(*ev.Permission)
		}
	case "permission_resolved":
		if ev.Permission == nil {
			break
		}
		id := ev.Permission.RequestID
		t.pending = slices.DeleteFunc(slices.Clone(t.pending), func(p *pendingPermission) bool { return p.req.RequestID == id })
		done := SessionEvent{Kind: EvPermissionResolved, RequestID: id, Outcome: "selected", OptionID: ev.Text}
		if ev.Text == "cancelled" {
			done.Outcome, done.OptionID = "cancelled", ""
		}
		out = []SessionEvent{done}
	case "turn_done":
		t.remoteTurnEndedLocked()
		out = []SessionEvent{{Kind: EvTurnComplete, StopReason: ev.Text}}
	case "error":
		t.remoteTurnEndedLocked()
		out = []SessionEvent{{Kind: EvError, Message: cmp.Or(ev.Error, ev.Text)}}
	case "system":
		out = []SessionEvent{{Kind: EvSystem, Message: ev.Text}}
	case "usage":
		t.contextUsed, t.contextSize = ev.ContextUsed, ev.ContextSize
		t.costAmount, t.costCurrency = ev.CostAmount, ev.CostCurrency
	}
	// A "state" event's text may be a reason instead of a state. The host_session.state that follows it, or the next
	// snapshot, is what counts.
	for i := range out {
		out[i].Timestamp = ev.Time
	}
	return out
}

func (t *thread) addPermissionLocked(p swarm.HostPendingPermission) []SessionEvent {
	if t.pendingIndexLocked(p.RequestID) >= 0 {
		return nil
	}
	opts := make([]PermissionOption, 0, len(p.Options))
	for _, o := range p.Options {
		opts = append(opts, PermissionOption(o))
	}
	t.pending = append(slices.Clone(t.pending), &pendingPermission{req: PermissionRequest{
		RequestID: p.RequestID, ToolCallID: p.ToolCallID, Title: p.Title, ToolKind: p.Kind, RawInput: p.RawInput, Options: opts,
	}})
	return []SessionEvent{{Kind: EvPermissionRequest, RequestID: p.RequestID, ToolCallID: p.ToolCallID, Title: p.Title,
		ToolKind: p.Kind, RawInput: p.RawInput, Options: opts}}
}

func (t *thread) remoteTurnEndedLocked() {
	if t.remote.userCancel {
		t.remote.userCancel = false
		t.pauseQueueLocked()
	}
}

func (t *thread) pauseQueueLocked() {
	if len(t.promptQueue) > 0 {
		t.queuePaused = true
	}
}

// confirmPromptLocked matches a host user_message with a prompt whose delivery is in doubt.
func (t *thread) confirmPromptLocked(ev swarm.HostSessionEvent) {
	r := t.remote
	if s := r.sending; s != nil && s.seq == 0 && ev.Seq > s.afterSeq && ev.Text == s.text {
		s.seq = ev.Seq
	}
	u := r.unconfirmed
	if u == nil || ev.Seq <= u.afterSeq || ev.Text != u.text {
		return
	}
	r.unconfirmed = nil
	arrived := func(q queuedUserPrompt) bool {
		return slices.ContainsFunc(u.items, func(x queuedUserPrompt) bool { return x.id == q.id })
	}
	t.promptQueue = slices.DeleteFunc(slices.Clone(t.promptQueue), arrived)
	if len(t.promptQueue) == 0 {
		t.queuePaused = false
	}
	if s := r.sending; s != nil {
		s.items = slices.DeleteFunc(slices.Clone(s.items), arrived)
	}
}

// applyHostStateLocked applies the session's metadata as of s.LastSeq unless a later event has been applied already.
func (t *thread) applyHostStateLocked(s swarm.HostSessionSnapshot) []SessionEvent {
	r := t.remote
	if s.LastSeq < r.hostSeq {
		return nil
	}
	r.stateSeq, r.hostState, r.hostErr = s.LastSeq, s.State, s.Error
	t.sessionID, t.harness, t.accountID, t.cwd = s.SessionID, cmp.Or(s.Harness, t.harness), s.AccountID, cmp.Or(s.Cwd, t.cwd)
	t.model, t.requestedModel, t.effort, t.mode = s.Model, s.Model, s.Effort, s.Mode
	t.contextUsed, t.contextSize, t.costAmount, t.costCurrency = s.ContextUsed, s.ContextSize, s.CostAmount, s.CostCurrency
	if r.hostRunning() {
		r.startErr = ""
	}

	// A host that died could not record the end of its permission requests.
	var evs []SessionEvent
	var pending []*pendingPermission
	for _, p := range t.pending {
		if slices.ContainsFunc(s.PendingPermissions, func(x swarm.HostPendingPermission) bool { return x.RequestID == p.req.RequestID }) {
			pending = append(pending, p)
		} else {
			evs = append(evs, SessionEvent{Kind: EvPermissionResolved, RequestID: p.req.RequestID, Outcome: "cancelled"})
		}
	}
	t.pending = pending
	for _, p := range s.PendingPermissions {
		evs = append(evs, t.addPermissionLocked(p)...)
	}

	if r.free() {
		t.remoteTurnEndedLocked()
		if r.hostState != swarm.HostSessionIdle {
			t.pauseQueueLocked() // the queue must not wake a swarm that was put to sleep
		}
	}
	return evs
}

func (r *remoteThread) hostRunning() bool {
	return r.hostState == swarm.HostSessionStarting || r.hostState == swarm.HostSessionIdle || r.hostState == swarm.HostSessionBusy
}

// free reports whether the host could take a prompt, starting the session if need be.
func (r *remoteThread) free() bool {
	return r.run != nil && r.sending == nil && r.stateSeq >= r.acceptedSeq &&
		r.hostState != swarm.HostSessionBusy && r.hostState != swarm.HostSessionStarting
}

func (m *SessionManager) remoteSessionEvent(hostID, swarmID string, ev swarm.HostSessionEvent) {
	t := m.remoteThread(remoteKey{hostID, swarmID})
	if t == nil {
		return
	}
	t.mirror(nil, func(run *remoteRun) []SessionEvent {
		if ev.Seq == t.remote.hostSeq+1 {
			return t.applyHostEventLocked(ev)
		}
		if ev.Seq > t.remote.hostSeq {
			run.kick()
		}
		return nil
	})
}

// remoteSessionState applies one host_session.state. Its Events are empty and its Lock is not authoritative.
func (m *SessionManager) remoteSessionState(hostID string, snap swarm.HostSessionSnapshot) {
	t := m.remoteThread(remoteKey{hostID, snap.SwarmID})
	if t == nil {
		return
	}
	t.mirror(nil, func(run *remoteRun) []SessionEvent {
		if snap.LastSeq > t.remote.hostSeq {
			run.kick() // the event it belongs to was dropped
			return nil
		}
		return t.applyHostStateLocked(snap)
	})
}

// remoteLockChanged applies the lock now known to be active, nil for none. It also runs for every heartbeat renewal, so
// each call must publish the roster.
func (m *SessionManager) remoteLockChanged(hostID, swarmID string, lock *swarm.SwarmLock, owned bool) {
	if t := m.remoteThread(remoteKey{hostID, swarmID}); t != nil {
		t.setRemoteLock(nil, lock, owned)
	}
}

// remotePowerChanged applies a swarm's power state.
func (m *SessionManager) remotePowerChanged(hostID, swarmID, powerState string) {
	t := m.remoteThread(remoteKey{hostID, swarmID})
	if t == nil {
		return
	}
	t.remoteUpdate(false, func() []SessionEvent {
		r := t.remote
		r.powerGen++
		if r.power != powerState && r.run != nil {
			r.run.kick()
		}
		r.power = powerState
		return nil
	})
}

// remoteHostConnected runs after a host's event stream (re)connects: anything sent meanwhile was missed.
func (m *SessionManager) remoteHostConnected(hostID string) {
	for _, t := range m.remoteThreadsOn(hostID) {
		t.mu.Lock()
		if run := t.remote.run; run != nil {
			run.full.Store(true)
			run.kick()
		}
		t.mu.Unlock()
	}
}

// detachRemoteHost detaches every thread on a host that is being removed.
func (m *SessionManager) detachRemoteHost(hostID string) {
	for _, t := range m.remoteThreadsOn(hostID) {
		m.removeRemote(t)
		go m.releaseRemote(t)
	}
}

func (t *thread) setRemoteLockLocked(lock *swarm.SwarmLock, owned bool) {
	r := t.remote
	r.lock = nil
	if lock != nil {
		l := *lock
		r.lock = &l
	}
	lost := r.owned
	r.owned = owned && lock != nil
	r.lockGen++
	if r.expiry != nil {
		r.expiry.Stop()
		r.expiry = nil
	}
	if r.owned {
		// The frontend trusts lockOwned, so an expiry must be published even while the host cannot be reached.
		gen := r.lockGen
		expires, _ := time.Parse(time.RFC3339Nano, r.lock.ExpiresAt)
		r.expiry = time.AfterFunc(expires.Sub(t.now()), func() { t.loseRemoteLock(func() bool { return r.lockGen == gen }) })
	}
	if lost && !r.owned {
		t.pauseQueueLocked()
	}
}

// setRemoteLock applies a lock, unless run is given and has ended. It reports whether it did.
func (t *thread) setRemoteLock(run *remoteRun, lock *swarm.SwarmLock, owned bool) bool {
	r := t.remote
	current := false
	t.remoteUpdate(true, func() []SessionEvent {
		if current = run == nil || r.run == run; current {
			t.setRemoteLockLocked(lock, owned)
		}
		return nil
	})
	if !current || !owned || lock == nil {
		return current
	}
	// A renewal can be reported after the loss that followed it.
	if cur, ok := r.svc.ownedHostLock(r.hostID, r.swarmID); !ok || cur.LockID != lock.LockID {
		t.dropRemoteLock(lock.LockID)
	}
	return true
}

// dropRemoteLock goes view-only if lockID is still taken for ours.
func (t *thread) dropRemoteLock(lockID string) {
	t.loseRemoteLock(func() bool { return t.remote.lock.LockID == lockID })
}

// loseRemoteLock goes view-only if the thread owns a lock and still, called with t.mu held, confirms it. The lock stays
// visible as not ours: only the host can say that a swarm is unlocked, and the next sync finds the actual holder.
func (t *thread) loseRemoteLock(still func() bool) {
	t.remoteUpdate(false, func() []SessionEvent {
		r := t.remote
		if r.owned && still() {
			t.setRemoteLockLocked(r.lock, false)
			if r.run != nil {
				r.run.kick()
			}
		}
		return nil
	})
}

// --- Synchronization ---

func remoteClient(ctx context.Context, svc remoteHostService, hostID string) (*swarm.Client, SwarmHostProfile, error) {
	type result struct {
		client  *swarm.Client
		profile SwarmHostProfile
		err     error
	}
	ch := make(chan result, 1)
	go func() { // may launch a daemon
		var res result
		res.client, res.profile, res.err = svc.hostClient(hostID)
		ch <- res
	}()
	select {
	case res := <-ch:
		if res.err == nil && res.client == nil {
			res.err = errors.New("swarm host unavailable")
		}
		return res.client, res.profile, res.err
	case <-ctx.Done():
		return nil, SwarmHostProfile{}, ctx.Err()
	}
}

type remoteSwarm struct {
	Title      string `json:"title"`
	PowerState string `json:"powerState"`
	Live       bool   `json:"live"`
}

// syncRemote fetches what the thread has missed. full also refreshes the power state.
func (t *thread) syncRemote(run *remoteRun, full bool) error {
	r := t.remote
	if err := r.syncing.lock(run.ctx); err != nil {
		return err
	}
	defer r.syncing.unlock()
	ctx, cancel := context.WithTimeout(run.ctx, r.timing.rpc)
	defer cancel()
	client, _, err := remoteClient(ctx, r.svc, r.hostID)
	if err != nil {
		return err
	}
	t.mu.Lock()
	since, lockGen, powerGen := r.hostSeq, r.lockGen, r.powerGen
	t.mu.Unlock()

	fetch := func() (snap swarm.HostSessionSnapshot, err error) {
		err = client.Call(ctx, "host.session.snapshot", map[string]any{"swarmId": r.swarmID, "sinceSeq": since}, &snap)
		return snap, hostCallError(err, client)
	}
	snap, err := fetch()
	if err == nil && snap.LastSeq < since {
		// The host lost or replaced its journal, so this transcript no longer describes it.
		t.mirror(run, func(*remoteRun) []SessionEvent {
			t.ring.reset()
			t.pending = nil
			r.hostSeq, r.stateSeq, r.acceptedSeq, r.tools = 0, 0, 0, nil
			return []SessionEvent{{Kind: EvClear}}
		})
		since = 0
		snap, err = fetch()
	}
	if err != nil {
		return err
	}
	var sw remoteSwarm
	if full {
		if err := client.Call(ctx, "swarm.get", map[string]string{"swarmId": r.swarmID}, &sw); err != nil {
			return hostCallError(err, client)
		}
	}
	ok := t.mirror(run, func(*remoteRun) []SessionEvent {
		if r.lockGen == lockGen && !r.owned { // our own lock is SwarmService's to judge
			t.setRemoteLockLocked(snap.Lock, false)
		}
		if full && r.powerGen == powerGen {
			r.power = sw.PowerState
		}
		return t.applySnapshotLocked(snap)
	})
	if !ok {
		return ErrThreadClosed
	}
	return nil
}

func (t *thread) applySnapshotLocked(snap swarm.HostSessionSnapshot) []SessionEvent {
	r := t.remote
	t.sessionID = cmp.Or(snap.SessionID, t.sessionID)
	var evs []SessionEvent
	for _, ev := range snap.Events {
		if ev.Seq <= r.hostSeq {
			continue
		}
		for _, x := range t.applyHostEventLocked(ev) {
			// Hydration can bring tens of thousands of chunks.
			if n := len(evs); n > 0 && x.Kind == evs[n-1].Kind && (x.Kind == EvAgentChunk || x.Kind == EvThoughtChunk) &&
				len(evs[n-1].Text)+len(x.Text) <= maxCoalescedChunkBytes {
				evs[n-1].Text += x.Text
				evs[n-1].Timestamp = x.Timestamp
				continue
			}
			evs = append(evs, x)
		}
	}
	r.hostSeq = max(r.hostSeq, snap.LastSeq)
	return append(evs, t.applyHostStateLocked(snap)...)
}

// remoteLoop repairs the mirror: on demand after a gap or a reconnect, and periodically because the last event of a
// turn may be the one that was dropped.
func (t *thread) remoteLoop(run *remoteRun) {
	r := t.remote
	tick := time.NewTicker(r.timing.busyPoll)
	defer tick.Stop()
	last, lastFull := time.Now(), time.Now()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-run.wake:
		case <-tick.C:
			t.mu.Lock()
			settled := r.free() && r.stateSeq >= r.hostSeq && r.unconfirmed == nil
			t.mu.Unlock()
			if settled && time.Since(last) < r.timing.idlePoll {
				continue
			}
		}
		full := run.full.Swap(false) || time.Since(lastFull) >= r.timing.idlePoll
		if err := t.syncRemote(run, full); err == nil && full {
			lastFull = time.Now()
		} else if full {
			run.full.Store(true)
		}
		last = time.Now()
	}
}

// --- Mutations ---

func (t *thread) remoteLock() (swarm.SwarmLock, error) {
	r := t.remote
	lock, ok := r.svc.ownedHostLock(r.hostID, r.swarmID)
	if ok {
		return lock, nil
	}
	t.disownRemote()
	return lock, unsentError{fmt.Errorf("%w: this thread is view-only until you take the lock", swarm.ErrSwarmLocked)}
}

// remoteCall runs a host mutation under the thread's lock. If the host refuses the lock the thread goes view-only.
func (t *thread) remoteCall(ctx context.Context, method string, params map[string]any, out any) error {
	r := t.remote
	lock, err := t.remoteLock()
	if err != nil {
		return err
	}
	client, _, err := remoteClient(ctx, r.svc, r.hostID)
	if err != nil {
		return unsentError{err}
	}
	if params == nil {
		params = map[string]any{}
	}
	params["swarmId"], params["lockId"] = r.swarmID, lock.LockID
	err = hostCallError(client.Call(ctx, method, params, out), client)
	if errors.Is(err, swarm.ErrSwarmLocked) {
		r.svc.hostLockRejected(r.hostID, r.swarmID, lock.LockID)
		t.dropRemoteLock(lock.LockID)
	}
	return err
}

func (t *thread) disownRemote() {
	t.loseRemoteLock(func() bool { return true })
}

func (t *thread) currentRun() (*remoteRun, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.closed:
		return nil, ErrThreadClosed
	case t.remote.run == nil:
		return nil, ErrNoSession
	}
	return t.remote.run, nil
}

// remoteAction is a short mutation, followed by a sync in case its events are dropped.
func (t *thread) remoteAction(method string, params map[string]any, out any) error {
	if _, err := t.remoteLock(); err != nil {
		return err
	}
	run, err := t.currentRun()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(run.ctx, t.remote.timing.rpc)
	defer cancel()
	err = t.remoteCall(ctx, method, params, out)
	run.kick()
	return err
}

// takeQueuedLocked takes the next queued prompt, or all leading steers, for delivery if the host is free. force also
// sends to a host session that is not running, which wakes it.
func (t *thread) takeQueuedLocked(force bool) *remoteSend {
	r := t.remote
	if len(t.promptQueue) == 0 || t.queuePaused || r.userCancel || r.backoff || !r.owned || !r.free() ||
		r.hostState != swarm.HostSessionIdle && !force {
		return nil
	}
	n := 1
	for t.promptQueue[0].mode == PromptDeliveryHard && n < len(t.promptQueue) && t.promptQueue[n].mode == PromptDeliveryHard {
		n++
	}
	items := slices.Clone(t.promptQueue[:n])
	t.promptQueue = slices.Clone(t.promptQueue[n:])
	return t.startSendLocked(items)
}

func (t *thread) startSendLocked(items []queuedUserPrompt) *remoteSend {
	r := t.remote
	r.startErr = ""
	r.sending = &remoteSend{items: items, text: joinPrompts(items), afterSeq: r.hostSeq}
	return r.sending
}

func joinPrompts(items []queuedUserPrompt) string {
	texts := make([]string, len(items))
	for i, q := range items {
		texts[i] = q.text
	}
	return strings.Join(texts, "\n\n")
}

// deliverRemote sends a prompt exactly once. A prompt that failed goes back to the head of the queue, unless direct is
// set and the host certainly does not have it: then the caller still has the text, and gets the error. strict makes a
// busy host such a failure too.
func (t *thread) deliverRemote(run *remoteRun, send *remoteSend, direct, strict bool) (SubmitPromptResult, error) {
	r := t.remote
	var reply struct {
		Seq int64 `json:"seq"`
	}
	err := t.settleUnconfirmed(run)
	t.mu.Lock()
	send.text, send.afterSeq, send.seq = joinPrompts(send.items), r.hostSeq, 0
	arrived := len(send.items) == 0
	t.mu.Unlock()
	if err == nil && !arrived {
		err = t.remoteCall(run.ctx, "host.session.prompt", map[string]any{"text": send.text}, &reply)
	}
	uncertain := mayHaveArrived(err)
	if uncertain {
		_ = t.syncRemote(run, false)
	}

	res := SubmitPromptResult{Delivery: "sent"}
	cancelTurn := false
	t.remoteUpdate(false, func() []SessionEvent {
		if uncertain && send.seq > 0 {
			err, reply.Seq = nil, send.seq
		}
		r.sending = nil
		if t.closed && err != nil {
			err = ErrThreadClosed
			return nil
		}
		if err == nil {
			if reply.Seq > 0 {
				r.acceptedSeq = max(r.acceptedSeq, reply.Seq)
				r.power = swarm.PowerStateAwake
				r.powerGen++
			}
			cancelTurn = send.cancel
			res.Depth = len(t.promptQueue)
			return nil
		}
		busy := isHostBusy(err)
		if busy && strict {
			err = ErrSessionBusy
		}
		keep := !direct || uncertain || busy && !strict
		if keep {
			t.promptQueue = append(slices.Clone(send.items), t.promptQueue...)
		}
		if uncertain {
			r.unconfirmed = send
		}
		if busy && !r.userCancel {
			r.backoff = true
			time.AfterFunc(r.timing.busyRetry, func() {
				t.mirror(nil, func(run *remoteRun) []SessionEvent {
					r.backoff = false
					run.kick()
					return nil
				})
			})
		} else {
			t.pauseQueueLocked()
		}
		r.userCancel = false
		if !keep {
			return nil
		}
		res = SubmitPromptResult{Delivery: "queued", QueueID: send.items[0].id, Depth: len(t.promptQueue)}
		switch {
		case busy:
			err = nil
			return nil
		case uncertain:
			msg := fmt.Sprintf("could not confirm that the host received the prompt; it is kept in the paused queue: %v", err)
			err = nil
			return []SessionEvent{{Kind: EvError, Message: msg}}
		}
		return []SessionEvent{{Kind: EvError, Message: fmt.Sprintf("prompt not sent; the queue is paused: %v", err)}}
	})
	if err == nil && cancelTurn {
		_ = t.remoteAction("host.session.cancel", nil, nil)
	}
	run.kick()
	return res, err
}

// settleUnconfirmed finds out whether an earlier prompt arrived. If so, applying its user_message has dequeued it.
func (t *thread) settleUnconfirmed(run *remoteRun) error {
	r := t.remote
	t.mu.Lock()
	u := r.unconfirmed
	t.mu.Unlock()
	if u == nil {
		return nil
	}
	if err := t.syncRemote(run, false); err != nil {
		return unsentError{err}
	}
	t.mu.Lock()
	if r.unconfirmed == u {
		r.unconfirmed = nil
	}
	t.mu.Unlock()
	return nil
}

// submitRemote is SubmitPrompt for a hosted thread. strict is SendPrompt: it never queues behind a turn.
func (m *SessionManager) submitRemote(t *thread, text string, files []string, mode PromptDeliveryMode, strict bool) (SubmitPromptResult, error) {
	var none SubmitPromptResult
	text = strings.ToValidUTF8(text, "\uFFFD") // as JSON would, so that the host's copy compares equal
	if strings.TrimSpace(text) == "" {
		return none, ErrEmptyPrompt
	}
	mode, err := normalizeDeliveryMode(mode)
	if err != nil {
		return none, err
	}
	if len(files) > 0 {
		return none, fmt.Errorf("file attachments are %w", errRemoteUnsupported)
	}
	if _, err := t.currentRun(); errors.Is(err, ErrNoSession) {
		if _, err := m.resumeRemote(t, false); err != nil {
			return none, err
		}
	}
	if _, err := t.remoteLock(); err != nil {
		return none, err
	}

	r := t.remote
	var run *remoteRun
	var send *remoteSend
	var res SubmitPromptResult
	cancelTurn := false
	t.remoteUpdate(false, func() []SessionEvent {
		if run = r.run; run == nil {
			err = ErrNoSession
			if t.closed {
				err = ErrThreadClosed
			}
			return nil
		}
		free := r.free() && !r.backoff
		if !free && strict {
			err = ErrSessionBusy
			return nil
		}
		if !free && mode != PromptDeliveryInterrupt && len(t.promptQueue) >= maxPromptQueue {
			err = fmt.Errorf("%w (limit %d)", ErrPromptQueueFull, maxPromptQueue)
			return nil
		}
		t.promptQueueSeq++
		q := queuedUserPrompt{
			id: fmt.Sprintf("q%d", t.promptQueueSeq), text: text, mode: mode, queuedAt: t.now().UTC().Format(time.RFC3339),
		}
		if free {
			send = t.startSendLocked([]queuedUserPrompt{q})
			return nil
		}
		t.queuePaused = false
		t.insertQueuedPromptLocked(q)
		res = SubmitPromptResult{Delivery: "queued", QueueID: q.id, Depth: len(t.promptQueue)}
		switch mode {
		case PromptDeliveryHard:
			res.Delivery = "steering"
		case PromptDeliveryInterrupt:
			res.Delivery = "interrupting"
		}
		cancelTurn = mode != PromptDeliverySoft && t.cancelForQueueLocked()
		return nil
	})
	if err != nil {
		return none, err
	}
	if send != nil {
		return t.deliverRemote(run, send, true, strict)
	}
	if cancelTurn {
		t.interruptRemote()
	}
	return res, nil
}

// cancelForQueueLocked makes way for a queued steer or interrupt. It reports whether the host has a turn to cancel.
func (t *thread) cancelForQueueLocked() bool {
	r := t.remote
	r.userCancel = false
	if r.sending != nil {
		r.sending.cancel = true
		return false
	}
	return !r.free() && r.hostState != swarm.HostSessionStarting
}

func (t *thread) interruptRemote() {
	if err := t.remoteAction("host.session.cancel", nil, nil); err != nil {
		t.remoteUpdate(false, func() []SessionEvent {
			return []SessionEvent{{Kind: EvError, Message: fmt.Sprintf("could not interrupt the turn; the prompt stays queued: %v", err)}}
		})
	}
}

func (t *thread) updateQueuedRemote(queueID string, mode PromptDeliveryMode) error {
	mode, err := normalizeDeliveryMode(mode)
	if err != nil {
		return err
	}
	if _, err := t.remoteLock(); err != nil {
		return err
	}
	r := t.remote
	var run *remoteRun
	var send *remoteSend
	cancelTurn := false
	t.remoteUpdate(false, func() []SessionEvent {
		i := slices.IndexFunc(t.promptQueue, func(q queuedUserPrompt) bool { return q.id == queueID })
		if i < 0 {
			err = fmt.Errorf("%w: %q", ErrUnknownQueueItem, queueID)
			return nil
		}
		run = r.run
		q := t.promptQueue[i]
		q.mode = mode
		t.promptQueue = slices.Delete(slices.Clone(t.promptQueue), i, i+1)
		t.queuePaused = false
		if r.free() && !r.backoff {
			send = t.startSendLocked([]queuedUserPrompt{q})
			return nil
		}
		t.insertQueuedPromptLocked(q)
		cancelTurn = run != nil && mode != PromptDeliverySoft && t.cancelForQueueLocked()
		return nil
	})
	if send != nil {
		go func() { _, _ = t.deliverRemote(run, send, false, false) }()
	}
	if cancelTurn {
		t.interruptRemote()
	}
	return err
}

func (t *thread) resumeQueueRemote() error {
	if _, err := t.remoteLock(); err != nil {
		return err
	}
	var run *remoteRun
	var send *remoteSend
	t.remoteUpdate(false, func() []SessionEvent {
		t.queuePaused = false
		run = t.remote.run
		send = t.takeQueuedLocked(true)
		return nil
	})
	if send != nil {
		go func() { _, _ = t.deliverRemote(run, send, false, false) }()
	}
	return nil
}

func (t *thread) cancelRemote() error {
	if _, err := t.remoteLock(); err != nil {
		return err
	}
	r := t.remote
	call := false
	t.remoteUpdate(false, func() []SessionEvent {
		if t.state != StateRunning && t.state != StateWaitingPermission {
			return nil
		}
		r.userCancel = true
		if r.sending != nil {
			r.sending.cancel = true
		} else {
			call = true
		}
		return nil
	})
	if !call {
		return nil
	}
	err := t.remoteAction("host.session.cancel", nil, nil)
	if err != nil {
		t.remoteUpdate(false, func() []SessionEvent {
			r.userCancel = false
			t.pauseQueueLocked()
			return nil
		})
	}
	return err
}

func (t *thread) respondRemote(resp PermissionResponse) error {
	if _, err := t.remoteLock(); err != nil {
		return err
	}
	t.mu.Lock()
	i := t.pendingIndexLocked(resp.RequestID)
	known := i >= 0 && hasOption(t.pending[i].req.Options, resp.OptionID)
	t.mu.Unlock()
	switch {
	case i < 0:
		return fmt.Errorf("%w: %q", ErrUnknownPermission, resp.RequestID)
	case resp.Outcome == "cancelled":
		return ErrCancelReserved
	case resp.Outcome != "" && resp.Outcome != "selected":
		return fmt.Errorf("unknown permission outcome %q", resp.Outcome)
	case !known:
		return fmt.Errorf("%w: %q", ErrUnknownOption, resp.OptionID)
	}
	return t.remoteAction("host.session.permission", map[string]any{"requestId": resp.RequestID, "optionId": resp.OptionID}, nil)
}

func (t *thread) configureRemote(params map[string]any) error {
	for k, v := range params {
		s := strings.TrimSpace(v.(string))
		if s == "" {
			return fmt.Errorf("%s is required", k)
		}
		params[k] = s
	}
	return t.remoteAction("host.session.config", params, nil)
}

// --- Lifecycle ---

func (m *SessionManager) hostService() (remoteHostService, error) {
	if m.remotes.svc != nil {
		return m.remotes.svc, nil
	}
	if s := m.swarmService(); s != nil {
		return s, nil
	}
	return nil, errors.New("swarm service unavailable")
}

func (m *SessionManager) remoteThread(key remoteKey) *thread {
	m.regMu.RLock()
	defer m.regMu.RUnlock()
	for _, t := range m.order {
		if t.remote != nil && t.remote.remoteKey == key {
			return t
		}
	}
	return nil
}

func (m *SessionManager) remoteThreadsOn(hostID string) []*thread {
	m.regMu.RLock()
	defer m.regMu.RUnlock()
	var out []*thread
	for _, t := range m.order {
		if t.remote != nil && t.remote.hostID == hostID {
			out = append(out, t)
		}
	}
	return out
}

// AttachHostSession attaches, or focuses, the thread bound to (HostID, SwarmID). If another client holds the swarm's
// lock and ForceTakeover is not set, the thread is attached view-only.
func (m *SessionManager) AttachHostSession(req AttachHostSessionRequest) (SessionSnapshot, error) {
	key := remoteKey{cmp.Or(strings.TrimSpace(req.HostID), localSwarmHostID), strings.TrimSpace(req.SwarmID)}
	if key.swarmID == "" {
		return SessionSnapshot{}, errors.New("swarmId is required")
	}
	svc, err := m.hostService()
	if err != nil {
		return SessionSnapshot{}, err
	}
	m.regMu.Lock()
	locks := m.remotes.locks[key]
	if locks == nil {
		locks = &remoteKeyLocks{open: newRemoteSem(), lease: newRemoteSem()}
		m.remotes.locks[key] = locks
	}
	m.regMu.Unlock()
	if err := locks.open.lock(context.Background()); err != nil {
		return SessionSnapshot{}, err
	}
	defer locks.open.unlock()

	t := m.remoteThread(key)
	created := t == nil
	if created {
		if t, err = m.registerRemote(key, svc, locks, req); err != nil {
			return SessionSnapshot{}, err
		}
	} else if err := m.beginRemoteStart(); err != nil {
		return SessionSnapshot{}, err
	}
	defer m.starts.Done()

	params := map[string]any{}
	for k, v := range map[string]string{"harness": req.Harness, "model": req.Model, "effort": req.Effort, "cwd": req.Cwd} {
		if v = strings.TrimSpace(v); v != "" {
			params[k] = v
		}
	}
	if req.AutoApprove != nil {
		params["autoApprove"] = *req.AutoApprove
	}
	if err := m.openRemote(t, req.ForceTakeover, false, params); err != nil {
		if created {
			m.removeRemote(t) // openRemote has released the lock
		}
		return SessionSnapshot{}, err
	}
	m.emitRoster()
	return t.Snapshot(), nil
}

// beginRemoteStart makes Shutdown wait for the caller, who must call starts.Done.
func (m *SessionManager) beginRemoteStart() error {
	m.regMu.RLock()
	defer m.regMu.RUnlock()
	if m.closed {
		return ErrShuttingDown
	}
	m.starts.Add(1)
	return nil
}

// registerRemote adds a thread for a live swarm to the roster. On success the caller must call starts.Done.
func (m *SessionManager) registerRemote(key remoteKey, svc remoteHostService, locks *remoteKeyLocks, req AttachHostSessionRequest) (*thread, error) {
	ctx, cancel := context.WithTimeout(context.Background(), m.remotes.timing.rpc)
	defer cancel()
	client, profile, err := remoteClient(ctx, svc, key.hostID)
	if err != nil {
		return nil, err
	}
	var sw remoteSwarm
	if err := client.Call(ctx, "swarm.get", map[string]string{"swarmId": key.swarmID}, &sw); err != nil {
		return nil, hostCallError(err, client)
	}
	if !sw.Live {
		return nil, fmt.Errorf("swarm %q is not live", key.swarmID)
	}
	title, source := strings.TrimSpace(req.Title), TitleSourceUser
	if title == "" {
		title, source = cmp.Or(strings.TrimSpace(sw.Title), key.swarmID), TitleSourceDefault
	}

	m.regMu.Lock()
	switch {
	case m.closed:
		err = ErrShuttingDown
	case m.activeThreadCountLocked() >= maxThreads:
		err = fmt.Errorf("%w: the limit is %d; archive or close one first", ErrTooManyThreads, maxThreads)
	}
	if err != nil {
		m.regMu.Unlock()
		return nil, err
	}
	m.nextID++
	t := m.newThread(fmt.Sprintf("t%d", m.nextID), "", title)
	t.titleSource, t.userRenamed = source, source == TitleSourceUser
	t.harness, t.model, t.effort, t.cwd = strings.TrimSpace(req.Harness), strings.TrimSpace(req.Model), strings.TrimSpace(req.Effort), strings.TrimSpace(req.Cwd)
	t.archiveEnabled, t.onPersist = false, nil
	// No local turn can be steered. This also makes deliverSteer fall through to deliverIncoming, which refuses.
	t.cancelling = true
	t.remote = &remoteThread{
		remoteKey: key, hostName: cmp.Or(profile.Name, key.hostID), networkMode: profile.Mode, svc: svc,
		timing: m.remotes.timing, remoteKeyLocks: locks, syncing: newRemoteSem(), power: sw.PowerState,
	}
	m.threads[t.id] = t
	m.order = append(m.order, t)
	m.starts.Add(1)
	st := m.store
	m.regMu.Unlock()
	if st != nil {
		// The thread is not persisted, but its id must not be reused.
		st.MarkThreadsDirty()
		st.FlushSoon()
	}
	return t, nil
}

// openRemote starts mirroring and brings the thread up to date: lock, transcript, then the host session, which is
// started if it is not running. A sleeping swarm is only woken if wake is set. The caller holds the open lock.
func (m *SessionManager) openRemote(t *thread, force, wake bool, params map[string]any) (err error) {
	r := t.remote
	var run *remoteRun
	fresh := false
	t.remoteUpdate(false, func() []SessionEvent {
		if t.closed {
			err = ErrThreadClosed
			return nil
		}
		if run = r.run; run != nil {
			return nil
		}
		fresh = true
		run = &remoteRun{wake: make(chan struct{}, 1)}
		run.ctx, run.cancel = context.WithCancel(context.Background())
		r.run, r.hostState = run, swarm.HostSessionStarting
		return nil
	})
	if err != nil {
		return err
	}
	if fresh {
		go t.remoteLoop(run)
	}
	defer func() {
		if err == nil {
			return
		}
		if fresh {
			t.haltRemote("")
			m.releaseRemote(t)
		}
		if _, runErr := t.currentRun(); errors.Is(runErr, ErrThreadClosed) {
			err = runErr
		}
	}()

	_, owned := r.svc.ownedHostLock(r.hostID, r.swarmID)
	t.mu.Lock()
	owned = owned && r.owned
	t.mu.Unlock()
	if force || !owned {
		if err := t.acquireRemote(run, force); err != nil {
			return err
		}
	}
	if err := t.syncRemote(run, true); err != nil {
		return err
	}

	t.mu.Lock()
	asleep := r.power == swarm.PowerStateSleeping || r.power == swarm.PowerStateWaking
	start := r.owned && (asleep && wake || !asleep && !r.hostRunning())
	t.mu.Unlock()
	if !start {
		return nil
	}
	var snap swarm.HostSessionSnapshot
	startErr := t.remoteCall(run.ctx, "host.session.start", params, &snap)
	if run.ctx.Err() != nil {
		return run.ctx.Err()
	}
	if startErr == nil {
		t.mirror(run, func(*remoteRun) []SessionEvent {
			r.power = swarm.PowerStateAwake
			r.powerGen++
			return t.applySnapshotLocked(snap)
		})
		return nil
	}
	_ = t.syncRemote(run, true)
	if !errors.Is(startErr, swarm.ErrSwarmLocked) {
		t.mirror(run, func(*remoteRun) []SessionEvent {
			if !r.hostRunning() && r.hostState != swarm.HostSessionError {
				r.startErr = "host session did not start: " + startErr.Error()
			}
			return nil
		})
	}
	return nil
}

// acquireRemote takes the swarm's lock. A conflict without force leaves the thread view-only and is not an error.
func (t *thread) acquireRemote(run *remoteRun, force bool) error {
	r := t.remote
	if err := r.lease.lock(run.ctx); err != nil {
		return err
	}
	defer r.lease.unlock()
	for attempt := 0; ; attempt++ {
		lock, err := r.svc.acquireHostLock(run.ctx, r.hostID, r.swarmID, force)
		if err == nil {
			if t.setRemoteLock(run, &lock, true) {
				return nil
			}
			// Closed or stopped meanwhile. Whoever did that may have given up waiting to release.
			ctx, cancel := context.WithTimeout(context.Background(), r.timing.release)
			defer cancel()
			_ = r.svc.releaseHostLock(ctx, r.hostID, r.swarmID)
			t.disownRemote()
			return ErrThreadClosed
		}
		if force || !errors.Is(err, swarm.ErrSwarmLocked) {
			return err
		}
		ctx, cancel := context.WithTimeout(run.ctx, r.timing.rpc)
		client, _, err := remoteClient(ctx, r.svc, r.hostID)
		var holder *swarm.SwarmLock
		if err == nil {
			// Not client.GetLock, which rejects a lock whose lockId the host has redacted.
			err = hostCallError(client.Call(ctx, "swarm.lock.status", map[string]any{"swarmId": r.swarmID}, &holder), client)
		}
		cancel()
		if err != nil {
			return err
		}
		if holder != nil || attempt > 0 {
			t.setRemoteLock(run, holder, false)
			return nil
		}
		// The holder left in between.
	}
}

// haltRemote stops mirroring without touching the host. Queued prompts are kept, paused.
func (t *thread) haltRemote(notice string) {
	t.remoteUpdate(true, func() []SessionEvent {
		if !t.haltRemoteLocked() || notice == "" {
			return nil
		}
		return []SessionEvent{{Kind: EvSystem, Message: notice}}
	})
}

func (t *thread) haltRemoteLocked() bool {
	r := t.remote
	if r.run == nil {
		return false
	}
	r.run.cancel()
	r.run = nil
	r.userCancel, r.startErr, t.pending = false, "", nil
	t.setRemoteLockLocked(nil, false)
	t.pauseQueueLocked()
	return true
}

// closeRemote ends a thread for good, without touching the host.
func (t *thread) closeRemote() {
	t.remoteUpdate(false, func() []SessionEvent {
		t.haltRemoteLocked()
		t.closed = true
		t.promptQueue, t.queuePaused = nil, false
		return nil
	})
}

// releaseRemote gives up the lock of a thread that no longer mirrors, waiting a bounded time for the host.
func (m *SessionManager) releaseRemote(t *thread) {
	r := t.remote
	ctx, cancel := context.WithTimeout(context.Background(), r.timing.release)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		if r.lease.lock(ctx) != nil {
			return // an acquisition is in flight; it releases if its run has ended
		}
		defer r.lease.unlock()
		if cur := m.remoteThread(r.remoteKey); cur != nil {
			cur.mu.Lock()
			inUse := cur.remote.run != nil
			cur.mu.Unlock()
			if inUse {
				return // reattached or resumed: the lock is that run's now
			}
		}
		_ = r.svc.releaseHostLock(ctx, r.hostID, r.swarmID)
		t.disownRemote()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// removeRemote closes a thread and takes it off the roster.
func (m *SessionManager) removeRemote(t *thread) {
	m.regMu.Lock()
	present := m.threads[t.id] == t
	m.removeLocked(t)
	obs := m.observer
	m.regMu.Unlock()
	t.closeRemote()
	if !present {
		return
	}
	if obs != nil {
		obs.ThreadClosed(t.id)
	}
	m.notifyThreadClosed(t.id)
	m.emitRoster()
}

func (m *SessionManager) detachRemote(t *thread) {
	m.removeRemote(t)
	m.releaseRemote(t)
}

// DetachHostSession releases the lock and closes the proxy thread. The host swarm and its ACP session keep running.
func (m *SessionManager) DetachHostSession(threadID string) error {
	t, err := m.get(threadID)
	if err != nil {
		return err
	}
	if t.remote == nil {
		return fmt.Errorf("thread %s is not attached to a swarm host", threadID)
	}
	m.detachRemote(t)
	return nil
}

func (m *SessionManager) stopRemote(t *thread) {
	t.haltRemote("detached from the host session; it keeps running on the host")
	m.releaseRemote(t)
}

// resumeRemote starts mirroring again, or refreshes a thread that still does.
func (m *SessionManager) resumeRemote(t *thread, wake bool) (ThreadInfo, error) {
	if err := m.beginRemoteStart(); err != nil {
		return ThreadInfo{}, err
	}
	defer m.starts.Done()
	if err := t.remote.open.lock(context.Background()); err != nil {
		return ThreadInfo{}, err
	}
	defer t.remote.open.unlock()
	if err := m.openRemote(t, false, wake, nil); err != nil {
		return ThreadInfo{}, err
	}
	return t.info(), nil
}
