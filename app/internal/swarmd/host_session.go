package swarmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apex/app/internal/acp"
	"apex/internal/quota"
	"apex/internal/swarm"
)

// HostSessionFactory starts a host-owned session. The context lives until
// shutdown. Implementations must honor cancellation during startup.
type HostSessionFactory interface {
	Start(context.Context, HostSessionSpec, acp.Handler) (*HostSession, error)
}

type HostSessionSpec struct {
	swarm.HostSessionSnapshot
	MCPURL, MCPToken string
	OnExit           func(error)
}

type HostSession struct {
	MemberSession
	ACPSessionID string
	Loaded       bool
	Notice       string // shown in the transcript, if any
	Configure    func(ctx context.Context, id, value string) error
}

type hostACPFactory struct {
	resolve  launchResolver
	accounts *accountUse
}

func (f hostACPFactory) Start(ctx context.Context, spec HostSessionSpec, handler acp.Handler) (*HostSession, error) {
	cfg, release, err := f.accounts.launch(f.resolve, spec.Harness, spec.AccountID)
	if err != nil {
		return nil, err
	}
	client, err := acp.Start(cfg, spec.Cwd, handler)
	if err != nil {
		release()
		return nil, err
	}
	go func() {
		<-client.Done()
		release()
	}()
	started := false
	defer func() {
		if !started {
			client.Close()
		}
	}()
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	init, err := client.Initialize(initCtx, acp.Implementation{Name: "apex-swarmd", Title: "ApexCode Swarm Daemon", Version: defaultVersion})
	if err != nil {
		return nil, err
	}
	server := acp.McpServer{Type: "http", Name: "apex-swarmd", URL: spec.MCPURL, Headers: []acp.HTTPHeader{{Name: "Authorization", Value: "Bearer " + spec.MCPToken}}}
	var resp acp.NewSessionResponse
	loaded := false
	if spec.ACPSessionID != "" && init.SupportsLoadSession() {
		if prev, e := client.LoadSession(initCtx, spec.ACPSessionID, spec.Cwd, server); e == nil {
			resp = acp.NewSessionResponse(prev)
			loaded = true
		}
	}
	if !loaded {
		resp, err = client.NewSession(initCtx, spec.Cwd, server)
		if err != nil {
			return nil, err
		}
	}
	options := applySwarmSessionConfig(initCtx, client, &resp, spec.Model, spec.Effort)
	notice := ""
	if quota.NormalizeHarness(spec.Harness) == quota.HarnessCodex {
		model := cmp.Or(matchSwarmConfigOptionValue(findSwarmConfigOption(options, "model"), spec.Model), spec.Model)
		if err := acp.CheckModelAndEffort(options, model, spec.Effort); err != nil {
			notice = "Codex settings not applied: " + err.Error()
		}
	}
	sid := resp.SessionID
	configure := func(ctx context.Context, id, value string) error {
		names := []string{id}
		if id == "effort" {
			names = append(names, "thought_level")
		}
		if opt := findSwarmConfigOption(options, names...); opt != nil {
			id = opt.ID
			value = cmp.Or(matchSwarmConfigOptionValue(opt, value), value)
		} else {
			switch id {
			case "model":
				return client.SetModel(ctx, sid, matchSwarmLegacyModelID(resp.Models, value))
			case "mode":
				return client.SetMode(ctx, sid, value)
			}
		}
		next, err := client.SetConfigOption(ctx, sid, id, value)
		if err == nil && len(next) > 0 {
			options = next
		}
		return err
	}
	if spec.Mode != "" {
		if err := configure(initCtx, "mode", spec.Mode); err != nil {
			return nil, err
		}
	}
	started = true
	go func() {
		<-client.Done()
		spec.OnExit(client.ExitErr())
	}()
	return &HostSession{MemberSession: &acpSession{client: client, sessionID: sid}, ACPSessionID: sid, Loaded: loaded, Notice: notice, Configure: configure}, nil
}

type HostSessionManager struct {
	d        *Daemon
	factory  HostSessionFactory
	mu       sync.Mutex
	sessions map[string]*hostSessionState
	loading  map[string]chan struct{}
	closed   bool

	// Tests replace these before the first session is loaded.
	cancelGrace time.Duration // how long a cancelled turn may take to stop
	saveRetry   time.Duration
	openJournal func(path string) (hostJournal, error)
}

const (
	hostCancelGrace = 10 * time.Second
	// session/cancel is one small write, but an agent that stopped reading can block it.
	hostCancelSend = 500 * time.Millisecond
	// Longer than acp.Client.Close takes to end a process by force.
	hostCloseWait = 15 * time.Second
	hostSaveRetry = 2 * time.Second

	// Clients read at most 16 MiB per response.
	hostPageBytes  = 4 << 20
	hostPageEvents = 20_000
	// Snapshots shorten the long fields of an event above hostEventBytes, so that it cannot displace the transcript.
	hostEventBytes = 1 << 20
	hostFieldBytes = 64 << 10
)

// hostJournal is the part of os.File that the event log needs.
type hostJournal interface {
	io.WriterAt
	io.Seeker
	io.Closer
	Sync() error
	Truncate(size int64) error
}

func openHostJournal(path string) (hostJournal, error) {
	var f *os.File
	err := hostRetry(func() (err error) {
		f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		return err
	})
	return f, err
}

// hostRetry rides out the moments in which another process, such as a virus scanner, holds a file open on Windows.
func hostRetry(op func() error) error {
	var err error
	for attempt := range 8 {
		if attempt > 0 {
			time.Sleep(15 * time.Millisecond)
		}
		if err = op(); err == nil || errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return err
}

func readHostFile(path string) ([]byte, error) {
	var data []byte
	err := hostRetry(func() (err error) {
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

func NewHostSessionManager(d *Daemon, factory HostSessionFactory) *HostSessionManager {
	if factory == nil {
		f := hostACPFactory{accounts: d.accounts}
		switch a := d.cfg.SessionFactory.(type) {
		case ACPSessionFactory:
			f.resolve = a.ResolveLaunch
		case *ACPSessionFactory:
			if a != nil {
				f.resolve = a.ResolveLaunch
			}
		}
		factory = f
	}
	return &HostSessionManager{d: d, factory: factory, sessions: make(map[string]*hostSessionState), loading: make(map[string]chan struct{}),
		cancelGrace: hostCancelGrace, saveRetry: hostSaveRetry, openJournal: openHostJournal}
}

// Each swarm has its own FIFO. Only the drainer touches mutable state.
// SessionUpdate runs on ACP's read loop and must never wait for disk or RPC.
// Factory, prompt, Configure, Cancel and Close run outside the drainer.
type hostSessionState struct {
	m       *HostSessionManager
	dir     string
	mu      sync.Mutex
	queue   []func()
	snap    swarm.HostSessionSnapshot
	history []hostRecord
	pending map[string]chan acp.RequestPermissionResponse
	reports []string
	run     *hostRun
	closed  bool

	// Closed once every detached process has exited. Nil if there was none.
	exited <-chan struct{}
	// The session sleeps only because the daemon stopped; the swarm itself was not put to sleep.
	interrupted bool

	repair   func() error // must succeed before the next append
	notices  []string     // damage reports waiting for the transcript
	saveErr  error        // why the checkpoint on disk is out of date
	retrying bool
}

// hostRecord is a journaled event and the size of its JSON.
type hostRecord struct {
	swarm.HostSessionEvent
	size int
}

func (s *hostSessionState) post(fn func()) {
	s.mu.Lock()
	s.queue = append(s.queue, fn)
	start := len(s.queue) == 1
	s.mu.Unlock()
	if start {
		go s.drain()
	}
}

func (s *hostSessionState) drain() {
	for {
		s.mu.Lock()
		fn := s.queue[0]
		s.mu.Unlock()
		fn()
		s.mu.Lock()
		s.queue[0] = nil
		s.queue = s.queue[1:]
		empty := len(s.queue) == 0
		if empty {
			s.queue = nil
		}
		s.mu.Unlock()
		if empty {
			return
		}
	}
}

func (s *hostSessionState) call(fn func() error) error {
	done := make(chan error, 1)
	s.post(func() { done <- fn() })
	return <-done
}

// lockSettled locks m.mu while no restore of id is in progress.
func (m *HostSessionManager) lockSettled(id string) {
	m.mu.Lock()
	for m.loading[id] != nil {
		ready := m.loading[id]
		m.mu.Unlock()
		<-ready
		m.mu.Lock()
	}
}

func (m *HostSessionManager) session(id string) (*hostSessionState, error) {
	if !swarm.IsSafeSwarmID(id) {
		return nil, errors.New("invalid host swarm id")
	}
	// A second restore must never repair a journal while its owner appends.
	m.lockSettled(id)
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("host manager closed")
	}
	if s := m.sessions[id]; s != nil {
		m.mu.Unlock()
		return s, nil
	}
	m.loading[id] = make(chan struct{})
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		close(m.loading[id])
		delete(m.loading, id)
		m.mu.Unlock()
	}()
	meta, err := m.d.store.LoadSwarmMeta(id)
	if err != nil {
		return nil, err
	}
	if !meta.Live || meta.SwarmID != id {
		return nil, errors.New("host session requires a live swarm")
	}
	s := &hostSessionState{m: m, dir: m.d.store.SwarmDir(id), pending: make(map[string]chan acp.RequestPermissionResponse)}
	s.snap = swarm.HostSessionSnapshot{SwarmID: id, State: swarm.HostSessionStopped}
	if len(meta.RepoPaths) > 0 {
		s.snap.Cwd = meta.RepoPaths[0]
	}
	if s.snap.Cwd == "" {
		s.snap.Cwd = m.d.cfg.DefaultRepoPath
	}
	if s.snap.Cwd == "" {
		s.snap.Cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	if err = s.restore(meta); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("host manager closed")
	}
	m.sessions[id] = s
	return s, nil
}

const (
	hostMetaFile   = "host_session.json"
	hostEventsFile = "host_session_events.jsonl"
)

// Keep undelivered reports across restarts without exposing them a second
// time in the client snapshot. The event log contains the original text.
type hostCheckpoint struct {
	swarm.HostSessionSnapshot
	Reports []string `json:"pendingReports,omitempty"`
}

// errHostUnreadable reports a file that could be neither read nor moved aside, probably because another process holds
// it. The session is not loaded, so none of its processes run.
var errHostUnreadable = errors.New("host session file is unreadable")

func (s *hostSessionState) restore(meta swarm.SwarmMeta) error {
	metaPath, eventsPath := filepath.Join(s.dir, hostMetaFile), filepath.Join(s.dir, hostEventsFile)
	stamp := ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000")

	raw, err := readHostFile(metaPath)
	unreadable := err != nil
	if err == nil {
		var checkpoint hostCheckpoint
		if err = json.Unmarshal(raw, &checkpoint); err == nil && checkpoint.SwarmID != s.snap.SwarmID {
			err = errors.New("swarm id mismatch")
		}
		if err == nil {
			s.snap, s.reports = checkpoint.HostSessionSnapshot, checkpoint.Reports
			if s.snap.State != swarm.HostSessionStopped && s.snap.State != swarm.HostSessionError {
				s.snap.State = swarm.HostSessionSleeping
				s.interrupted = meta.PowerState != swarm.PowerStateSleeping
			}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		kept := "the damaged file was kept as " + hostMetaFile + stamp
		if hostRetry(func() error { return os.Rename(metaPath, metaPath+stamp) }) != nil {
			if unreadable {
				return fmt.Errorf("%w: %s: %v", errHostUnreadable, hostMetaFile, err)
			}
			kept = "the damaged file could not be kept"
		}
		s.snap.SessionID = cmp.Or(meta.HostSessionID, "host-"+shortRandHex(12))
		s.snap.State = swarm.HostSessionError
		s.snap.Error = "the host session's saved settings were damaged; start it again to choose its harness"
		s.notices = append(s.notices, fmt.Sprintf("Warning: %s was damaged (%v). The saved harness, account and settings are lost; %s.",
			hostMetaFile, err, kept))
	}
	// A dead process cannot answer old permission requests or retain a lock.
	s.snap.PendingPermissions = []swarm.HostPendingPermission{}
	s.snap.Lock = nil
	s.snap.Events = []swarm.HostSessionEvent{}

	data, err := readHostFile(eventsPath)
	switch {
	case err == nil:
		s.loadJournal(data, eventsPath+stamp)
	case !errors.Is(err, os.ErrNotExist):
		if hostRetry(func() error { return os.Rename(eventsPath, eventsPath+stamp) }) != nil {
			return fmt.Errorf("%w: %s: %v", errHostUnreadable, hostEventsFile, err)
		}
		s.notices = append(s.notices, fmt.Sprintf("Warning: the transcript could not be read (%v). It was kept as %s.", err, hostEventsFile+stamp))
	}
	if s.repair != nil || len(s.notices) > 0 {
		// Damage must not make the session unusable: if it can't be repaired yet, the next append tries again.
		_ = s.heal()
		_ = s.save()
	}
	return nil
}

// loadJournal reads the event log, and schedules its repair if it is damaged. Unreadable bytes are copied to
// quarantine before the log is changed.
func (s *hostSessionState) loadJournal(data []byte, quarantine string) {
	var good [][]byte
	var last int64
	end, damaged, hole := 0, 0, false // end of the last readable line
	for off := 0; off < len(data); {
		line := data[off:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		var ev swarm.HostSessionEvent
		if json.Unmarshal(line, &ev) == nil && ev.Seq > last {
			hole = hole || end < off
			last, end = ev.Seq, off+len(line)
			good = append(good, line)
			s.history = append(s.history, hostRecord{ev, len(line)})
			if ev.Kind == "usage" {
				s.usage(ev)
			}
		} else {
			damaged += len(line)
		}
		off += len(line)
	}
	// Events may be missing at the end of the log, but their numbers have been used.
	s.snap.LastSeq = max(s.snap.LastSeq, last)

	path := filepath.Join(s.dir, hostEventsFile)
	if end > 0 && data[end-1] != '\n' {
		// The JSON value made it to disk but its trailing newline did not.
		good[len(good)-1] = append(slices.Clip(good[len(good)-1]), '\n')
		if !hole {
			s.repair = func() error { return swarm.WriteFileAtomic(path, bytes.Join(good, nil)) }
		}
	}
	if damaged == 0 {
		return
	}
	// Copy first: a crash in between only repeats this.
	s.repair = func() error {
		bad := data
		if !hole {
			bad = data[end:]
		}
		if err := swarm.WriteFileAtomic(quarantine, bad); err != nil {
			return err
		}
		var err error
		if hole {
			err = swarm.WriteFileAtomic(path, bytes.Join(good, nil))
		} else {
			err = s.truncateJournal(int64(end))
		}
		if err != nil {
			return err
		}
		what := "An unreadable end of the transcript was"
		if hole {
			what = "Part of the transcript was unreadable and is missing here. The original file was"
		}
		s.notices = append(s.notices, fmt.Sprintf("Warning: the host session journal was damaged (%d bytes). %s kept as %s.",
			damaged, what, filepath.Base(quarantine)))
		return nil
	}
}

func (s *hostSessionState) truncateJournal(size int64) error {
	f, err := s.m.openJournal(filepath.Join(s.dir, hostEventsFile))
	if err != nil {
		return err
	}
	if err = f.Truncate(size); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// heal repairs a damaged journal and reports the damage in the transcript.
func (s *hostSessionState) heal() error {
	if s.repair != nil {
		if err := s.repair(); err != nil {
			return fmt.Errorf("repair host session journal: %w", err)
		}
		s.repair = nil
	}
	for len(s.notices) > 0 {
		if err := s.append(swarm.HostSessionEvent{Kind: "system", Text: s.notices[0]}, true); err != nil {
			return err
		}
		s.notices = s.notices[1:]
	}
	return nil
}

// save writes the checkpoint, and tries again later if that fails.
func (s *hostSessionState) save() error {
	data, err := json.Marshal(hostCheckpoint{s.snap, s.reports})
	if err == nil {
		err = swarm.WriteFileAtomic(filepath.Join(s.dir, hostMetaFile), append(data, '\n'))
	}
	s.saveErr = err
	if err != nil && !s.retrying && !s.closed {
		s.retrying = true
		time.AfterFunc(s.m.saveRetry, func() {
			s.post(func() {
				s.retrying = false
				if s.saveErr != nil && !s.closed && s.save() == nil {
					s.broadcastState()
				}
			})
		})
	}
	return err
}

// append writes one event to the journal. A failed append leaves no trace, or leaves a repair to do first.
func (s *hostSessionState) append(ev swarm.HostSessionEvent, durable bool) error {
	ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	ev.Seq = s.snap.LastSeq + 1
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := s.m.openJournal(filepath.Join(s.dir, hostEventsFile))
	if err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.WriteAt(line, size); err == nil && durable {
		err = f.Sync()
	}
	undone := err != nil && f.Truncate(size) == nil
	if closeErr := f.Close(); closeErr != nil {
		err, undone = errors.Join(err, closeErr), false
	}
	if err != nil {
		if !undone {
			s.repair = func() error { return s.truncateJournal(size) }
		}
		return err
	}
	s.snap.LastSeq = ev.Seq
	s.history = append(s.history, hostRecord{ev, len(line)})
	s.m.d.broadcast("host_session.event", map[string]any{"swarmId": s.snap.SwarmID, "event": ev})
	return nil
}

// record adds an event to the transcript. An error means that the transcript does not have it. A checkpoint that
// can't be written is no such error: it is retried, and until then the snapshot says so.
func (s *hostSessionState) record(ev swarm.HostSessionEvent) error {
	// Sync and checkpoint at state boundaries, not per token. A restore replays the rest from the journal.
	boundary := true
	switch ev.Kind {
	case "agent_chunk", "thought_chunk", "tool_call", "usage":
		boundary = false
	}
	err := s.heal()
	if err == nil {
		err = s.append(ev, boundary)
	}
	if err != nil {
		s.snap.Error = err.Error()
	}
	if boundary {
		_ = s.save()
	}
	s.broadcastState()
	return err
}

// broadcastState runs per token, so it does not read the lock from disk. lockOmitted tells clients that the missing
// lock does not mean an unlocked swarm: swarm.lock.changed and snapshots are authoritative.
func (s *hostSessionState) broadcastState() {
	s.m.d.broadcast("host_session.state", struct {
		swarm.HostSessionSnapshot
		LockOmitted bool `json:"lockOmitted"`
	}{s.view(), true})
}

// view is the session as clients see it, without lock and events.
func (s *hostSessionState) view() swarm.HostSessionSnapshot {
	out := s.snap
	out.PendingPermissions = slices.Clone(out.PendingPermissions)
	for i, p := range out.PendingPermissions {
		out.PendingPermissions[i].RawInput = clipHostJSON(p.RawInput, hostEventBytes)
	}
	if out.Error == "" && s.saveErr != nil {
		out.Error = "host session checkpoint not saved: " + s.saveErr.Error()
	}
	return out
}

// snapshot includes the newest events with p.SinceSeq < seq < p.BeforeSeq that fit in one page.
func (s *hostSessionState) snapshot(p hostParams) (swarm.HostSessionSnapshot, error) {
	var out swarm.HostSessionSnapshot
	_ = s.call(func() error {
		out = s.view()
		out.Events, out.Truncated = s.page(p)
		return nil
	})
	lock, err := s.m.d.store.GetLock(out.SwarmID)
	out.Lock = lock.Redacted()
	return out, err
}

func (s *hostSessionState) page(p hostParams) (events []swarm.HostSessionEvent, truncated bool) {
	first, end := sort.Search(len(s.history), func(i int) bool { return s.history[i].Seq > p.SinceSeq }), len(s.history)
	if p.BeforeSeq > 0 {
		end = max(first, sort.Search(len(s.history), func(i int) bool { return s.history[i].Seq >= p.BeforeSeq }))
	}
	limit := hostPageEvents
	if p.Limit > 0 {
		limit = min(limit, p.Limit)
	}
	events = []swarm.HostSessionEvent{}
	i := end
	for total := 0; i > first && len(events) < limit; i-- {
		ev, size := s.history[i-1].clip()
		if total += size; total > hostPageBytes && len(events) > 0 {
			break
		}
		events = append(events, ev)
	}
	slices.Reverse(events)
	return events, i > first
}

// clip shortens the long fields of an oversized event.
func (r hostRecord) clip() (swarm.HostSessionEvent, int) {
	ev := r.HostSessionEvent
	if r.size <= hostEventBytes {
		return ev, r.size
	}
	ev.Text, ev.Error, ev.ToolTitle = clipHostText(ev.Text), clipHostText(ev.Error), clipHostText(ev.ToolTitle)
	ev.RawInput, ev.RawOutput = clipHostJSON(ev.RawInput, hostFieldBytes), clipHostJSON(ev.RawOutput, hostFieldBytes)
	if ev.Permission != nil {
		p := *ev.Permission
		p.Title, p.RawInput = clipHostText(p.Title), clipHostJSON(p.RawInput, hostFieldBytes)
		ev.Permission = &p
	}
	raw, _ := json.Marshal(ev)
	return ev, len(raw)
}

func clipHostText(t string) string {
	if len(t) <= hostFieldBytes {
		return t
	}
	return fmt.Sprintf("%s… [%d of %d bytes shown]", strings.ToValidUTF8(t[:hostFieldBytes], ""), hostFieldBytes, len(t))
}

// clipHostJSON replaces a value longer than limit with a string that holds its beginning.
func clipHostJSON(raw json.RawMessage, limit int) json.RawMessage {
	if len(raw) <= limit {
		return raw
	}
	out, _ := json.Marshal(clipHostText(string(raw)))
	return out
}

type hostParams struct {
	fromPrompt                                   bool
	SwarmID, LockID                              string
	Harness, AccountID, Model, Mode, Effort, Cwd string
	ConfigID, Value                              string
	AutoApprove                                  *bool
	Text, RequestID, OptionID                    string
	Cancelled                                    bool
	SinceSeq, BeforeSeq                          int64
	Limit                                        int
}

// A run also identifies the source of callbacks. Events from detached
// processes can never affect a later generation of the same session.
type hostRun struct {
	awaitingPrompt bool
	s              *hostSessionState
	ctx            context.Context
	cancel         context.CancelFunc
	revoke         func()
	previous       <-chan struct{} // closed once earlier processes have exited
	ready          chan struct{}
	startErr       error
	session        *HostSession
	turn           *hostTurn
	turns          atomic.Int64 // turns started; dates a permission request
	configuring    bool
	prefix         string
}

// A hostTurn lasts until Prompt returns. A cancelled turn does too, because the agent keeps working until then: the
// session stays busy, so that late output and permission requests cannot reach the next turn.
type hostTurn struct {
	cancelling bool
	grace      *time.Timer // set while cancelling
}

func (r *hostRun) cancelling() bool { return r.turn != nil && r.turn.cancelling }

func hostAccount(id string) string {
	id = strings.TrimSpace(id)
	if strings.EqualFold(id, quota.DefaultAccountID) {
		return ""
	}
	return id
}

func sameHostDir(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// adjust applies start parameters to a session that already runs.
func (s *hostSessionState) adjust(p hostParams) error {
	snap := &s.snap
	switch {
	case p.Harness != "" && p.Harness != snap.Harness:
		return fmt.Errorf("host session already runs with harness %q; stop it before starting %q", snap.Harness, p.Harness)
	case p.AccountID != "" && hostAccount(p.AccountID) != hostAccount(snap.AccountID):
		return fmt.Errorf("host session already runs with account %q; stop it before starting with %q",
			cmp.Or(snap.AccountID, quota.DefaultAccountID), p.AccountID)
	case p.Cwd != "" && !sameHostDir(p.Cwd, snap.Cwd):
		return fmt.Errorf("host session already runs in %q; stop it before starting in %q", snap.Cwd, p.Cwd)
	}
	if p.AutoApprove == nil || *p.AutoApprove == snap.AutoApprovePermissions {
		return nil
	}
	snap.AutoApprovePermissions = *p.AutoApprove
	return s.record(swarm.HostSessionEvent{Kind: "state", Text: snap.State})
}

func (s *hostSessionState) begin(p hostParams) (*hostRun, error) {
	if s.closed {
		return nil, errors.New("host manager closed")
	}
	if s.run != nil {
		return s.run, s.adjust(p)
	}
	snap := &s.snap
	d := s.m.d
	if snap.SessionID == "" {
		snap.SessionID = "host-" + shortRandHex(12)
	}
	harness := cmp.Or(p.Harness, snap.Harness, d.getPreferredHarness(snap.SwarmID), "codex")
	account := cmp.Or(p.AccountID, snap.AccountID)
	cwd := cmp.Or(p.Cwd, snap.Cwd)
	if harness != snap.Harness || hostAccount(account) != hostAccount(snap.AccountID) || !sameHostDir(cwd, snap.Cwd) {
		snap.ACPSessionID = ""
	}
	snap.Harness, snap.AccountID, snap.Cwd = harness, account, cwd
	snap.Model = cmp.Or(p.Model, snap.Model)
	snap.Mode = cmp.Or(p.Mode, snap.Mode)
	snap.Effort = cmp.Or(p.Effort, snap.Effort)
	if quota.NormalizeHarness(harness) == quota.HarnessCodex {
		// Codex would otherwise use the model and effort of the account's config.toml.
		snap.Model = cmp.Or(snap.Model, quota.CodexModel)
		snap.Effort = cmp.Or(snap.Effort, quota.CodexDefaultEffort)
	}
	if p.AutoApprove != nil {
		snap.AutoApprovePermissions = *p.AutoApprove
	}
	if _, err := d.store.SetHostSessionID(snap.SwarmID, snap.SessionID); err != nil {
		return nil, err
	}
	snap.State, snap.Error = swarm.HostSessionStarting, ""
	if err := s.record(swarm.HostSessionEvent{Kind: "state", Text: snap.State}); err != nil {
		snap.State = swarm.HostSessionError
		s.broadcastState()
		return nil, err
	}
	s.interrupted = false
	token, revoke := d.runner.IssueHITLToken(snap.SwarmID)
	r := &hostRun{s: s, awaitingPrompt: p.fromPrompt, ready: make(chan struct{}), revoke: revoke, previous: s.exited}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	s.run = r
	spec := HostSessionSpec{HostSessionSnapshot: *snap, MCPURL: d.MCPURL(), MCPToken: token, OnExit: r.exited}
	go r.launch(spec)
	return r, nil
}

func (r *hostRun) launch(spec HostSessionSpec) {
	s := r.s
	var session *HostSession
	// Two processes must never work on the same ACP session.
	err := waitHostExit(r.ctx, r.previous)
	if err == nil {
		session, err = s.m.factory.Start(r.ctx, spec, r)
	}
	if err == nil && (session == nil || session.MemberSession == nil || session.ACPSessionID == "") {
		err = errors.New("invalid host ACP session")
	}
	accepted := false
	r.startErr = s.call(func() error {
		if s.run != r {
			return context.Canceled
		}
		if err == nil {
			r.session = session
			s.snap.ACPSessionID = session.ACPSessionID
			if !session.Loaded {
				r.prefix = formatRolePreamble(MemberSpec{SwarmID: s.snap.SwarmID, Role: swarm.RoleHITL, Name: "hitl", RepoPath: s.snap.Cwd}) + "\n\n" + s.resumeSummary()
			}
			s.snap.State = swarm.HostSessionIdle
			err = s.m.d.store.TouchSwarmActivity(s.snap.SwarmID)
			if err == nil {
				err = s.record(swarm.HostSessionEvent{Kind: "state", Text: s.snap.State})
			}
			if err == nil && session.Notice != "" {
				err = s.record(swarm.HostSessionEvent{Kind: "system", Text: session.Notice})
			}
		}
		if err != nil {
			s.fail(err)
			return err
		}
		accepted = true
		s.deliverReports()
		return nil
	})
	if !accepted && session != nil && session.MemberSession != nil {
		session.Close()
	}
	close(r.ready)
}

func (s *hostSessionState) resumeSummary() string {
	var parts []string
	remaining := 4096
	for i := len(s.history) - 1; i >= 0 && remaining > 0; i-- {
		e := s.history[i]
		if e.Kind != "user_message" && e.Kind != "agent_chunk" {
			continue
		}
		t := e.Text
		if e.Kind == "user_message" {
			t = "\nUser: " + t + "\nAssistant: "
		}
		if len(t) > remaining {
			t = strings.ToValidUTF8(t[len(t)-remaining:], "")
		}
		remaining -= len(t)
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return ""
	}
	slices.Reverse(parts)
	return "Recent transcript for context only:\n" + strings.Join(parts, "") + "\n\n"
}

func (s *hostSessionState) ensure(ctx context.Context, p hostParams) (*hostRun, bool, error) {
	var r *hostRun
	var wake bool
	err := s.call(func() error {
		wake = s.run == nil
		var e error
		r, e = s.begin(p)
		return e
	})
	if err != nil {
		return nil, false, err
	}
	select {
	case <-ctx.Done():
		if p.fromPrompt && wake {
			s.post(func() {
				if s.run == r {
					r.awaitingPrompt = false
					s.deliverReports()
				}
			})
		}
		return nil, wake, ctx.Err()
	case <-r.ready:
		return r, wake, r.startErr
	}
}

func (r *hostRun) exited(err error) {
	r.s.post(func() {
		if r.s.run != r {
			return
		}
		if r.cancelling() {
			r.s.abandonTurn("")
			return
		}
		if err == nil {
			err = errors.New("host ACP exited")
		}
		r.s.fail(err)
	})
}

// detach ends the current run. Its process is closed in the background; s.exited tells when.
func (s *hostSessionState) detach() {
	r := s.run
	s.run = nil
	r.cancel()
	r.revoke()
	if r.turn != nil && r.turn.grace != nil {
		r.turn.grace.Stop()
	}
	exited := make(chan struct{})
	s.exited = exited
	go func() {
		<-r.ready
		if r.session != nil {
			r.session.Close()
		}
		if r.previous != nil {
			<-r.previous
		}
		close(exited)
	}()
	s.cancelPermissions()
}

func waitHostExit(ctx context.Context, exited <-chan struct{}) error {
	if exited == nil {
		return nil
	}
	timeout := time.NewTimer(hostCloseWait)
	defer timeout.Stop()
	select {
	case <-exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout.C:
		return errors.New("the previous host ACP process has not exited")
	}
}

func (s *hostSessionState) fail(err error) {
	s.detach()
	s.snap.State, s.snap.Error = swarm.HostSessionError, err.Error()
	_ = s.record(swarm.HostSessionEvent{Kind: "error", Error: err.Error()})
}

// abandonTurn ends a cancelled turn whose process has exited, or has to because it did not stop. The next prompt or
// report starts a new process, which loads the ACP session again.
func (s *hostSessionState) abandonTurn(notice string) {
	s.detach()
	s.snap.State = swarm.HostSessionIdle
	_ = s.record(swarm.HostSessionEvent{Kind: "turn_done", Text: "cancelled"})
	if notice != "" {
		_ = s.record(swarm.HostSessionEvent{Kind: "system", Text: notice})
	}
	s.deliverReports()
}

func (s *hostSessionState) stop(state, reason string, closing bool) error {
	var exited <-chan struct{}
	err := s.call(func() error {
		if closing {
			s.closed = true
			exited = s.exited
		}
		s.interrupted = false
		if s.snap.SessionID == "" || s.snap.State == swarm.HostSessionStopped || s.snap.State == state {
			if s.saveErr != nil {
				return s.save()
			}
			return nil
		}
		if s.run != nil {
			s.detach()
		}
		// Only the first call waits: a process that never exits must not block a conclude forever.
		exited = s.exited
		s.snap.State = state
		if state == swarm.HostSessionStopped {
			s.reports = nil
		}
		err := s.record(swarm.HostSessionEvent{Kind: "state", Text: cmp.Or(reason, state)})
		if s.saveErr == nil {
			return nil // the checkpoint alone makes the new state durable
		}
		return errors.Join(err, s.saveErr)
	})
	return errors.Join(err, waitHostExit(context.Background(), exited))
}

// Forget drops the entry of a concluded swarm. It writes nothing: the swarm's directory has been archived.
func (m *HostSessionManager) Forget(id string) {
	m.lockSettled(id)
	s := m.sessions[id]
	delete(m.sessions, id)
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.post(func() {
		s.closed = true
		if s.run != nil {
			s.detach()
		}
	})
}

func (m *HostSessionManager) Close() {
	m.mu.Lock()
	m.closed = true
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	for _, s := range sessions {
		_ = s.stop(swarm.HostSessionSleeping, "daemon shutdown", true)
	}
}

func (m *HostSessionManager) Sleep(id, reason string) error {
	s, err := m.session(id)
	if errors.Is(err, errHostUnreadable) {
		return nil // nothing runs, and the swarm's own power state keeps it asleep
	}
	if err != nil {
		return err
	}
	return s.stop(swarm.HostSessionSleeping, reason, false)
}

func (m *HostSessionManager) Wake(id string) error {
	s, err := m.session(id)
	if err != nil {
		return err
	}
	_, _, err = s.ensure(context.Background(), hostParams{})
	return err
}

func (m *HostSessionManager) ShouldResume(id string) bool {
	s, err := m.session(id)
	if err != nil {
		return false
	}
	var resume bool
	_ = s.call(func() error {
		resume = s.snap.State == swarm.HostSessionSleeping || s.run != nil
		return nil
	})
	return resume
}

// account returns what the host session of a swarm runs on. The harness is empty if it has none.
func (m *HostSessionManager) account(id string) (harness, accountID string) {
	s, err := m.session(id)
	if err != nil {
		return "", ""
	}
	_ = s.call(func() error {
		harness, accountID = s.snap.Harness, s.snap.AccountID
		return nil
	})
	return harness, accountID
}

func (m *HostSessionManager) Busy(id string) bool {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return false
	}
	var busy bool
	_ = s.call(func() error {
		r := s.run
		busy = len(s.pending) > 0 || r != nil && (r.session == nil || r.turn != nil || r.configuring)
		return nil
	})
	return busy
}

func (m *HostSessionManager) Notify(id, text string) {
	s, err := m.session(id)
	if err != nil || strings.TrimSpace(text) == "" {
		return
	}
	s.post(func() {
		if s.closed || s.snap.SessionID == "" {
			return
		}
		meta, err := m.d.store.LoadSwarmMeta(id)
		if err != nil || !meta.Live || meta.SwarmID != id {
			return
		}
		stopped := s.snap.State == swarm.HostSessionStopped
		if !stopped {
			s.reports = append(s.reports, text)
		}
		if s.record(swarm.HostSessionEvent{Kind: "system", Text: text}) != nil {
			return
		}
		s.deliverReports()
	})
}

// deliverReports sends the waiting reports as a prompt once the agent is free, starting its process if need be.
func (s *hostSessionState) deliverReports() {
	r := s.run
	if len(s.reports) == 0 || r != nil && (r.awaitingPrompt || r.session == nil || r.turn != nil || r.configuring || len(s.pending) > 0) {
		return
	}
	meta, err := s.m.d.store.LoadSwarmMeta(s.snap.SwarmID)
	if err != nil || !meta.Live || meta.PowerState != swarm.PowerStateAwake {
		return
	}
	if r == nil {
		// A late report cannot override an explicit sleep or stop. Nor may it start a session whose settings were
		// lost with a damaged checkpoint: that could pick another harness.
		if s.snap.State != swarm.HostSessionStopped && (s.snap.State != swarm.HostSessionSleeping || s.interrupted) && s.snap.Harness != "" {
			_, _ = s.begin(hostParams{})
		}
		return
	}
	reports := s.reports
	s.reports = nil
	if s.prompt(r, "Swarm report:\n"+strings.Join(reports, "\n"), false) != nil {
		s.reports = reports
	}
}

func (s *hostSessionState) prompt(r *hostRun, text string, user bool) error {
	if s.run != r {
		return context.Canceled
	}
	if r.turn != nil || r.configuring || len(s.pending) > 0 {
		return errors.New("host session busy")
	}
	if err := s.m.d.store.TouchSwarmActivity(s.snap.SwarmID); err != nil {
		return err
	}
	ev := swarm.HostSessionEvent{Kind: "state", Text: swarm.HostSessionBusy}
	if user {
		ev = swarm.HostSessionEvent{Kind: "user_message", Text: text}
	}
	s.snap.State, s.snap.Error = swarm.HostSessionBusy, ""
	if err := s.record(ev); err != nil {
		s.snap.State = swarm.HostSessionIdle
		s.broadcastState()
		return err
	}
	turn := &hostTurn{}
	r.turn = turn
	r.turns.Add(1)
	text = r.prefix + text
	r.prefix = ""
	go func() {
		reason, err := r.session.Prompt(r.ctx, text)
		s.post(func() {
			if s.run == r && r.turn == turn {
				s.endTurn(reason, err)
			}
		})
	}()
	return nil
}

// endTurn runs once Prompt has returned.
func (s *hostSessionState) endTurn(reason string, err error) {
	r := s.run
	cancelled := r.cancelling()
	if errors.Is(err, acp.ErrClosed) { // the process is gone, and OnExit is about to say so
		if cancelled {
			s.abandonTurn("")
		} else {
			s.fail(err)
		}
		return
	}
	if cancelled {
		r.turn.grace.Stop()
	}
	s.cancelPermissions()
	r.turn = nil
	s.snap.State = swarm.HostSessionIdle
	ev := swarm.HostSessionEvent{Kind: "turn_done", Text: reason}
	if cancelled && (err != nil || reason == "") {
		ev.Text = "cancelled" // some agents fail the prompt instead
	} else if err != nil {
		ev.Kind, ev.Error = "error", err.Error()
		s.snap.Error = ev.Error
	}
	_ = s.m.d.store.TouchSwarmActivity(s.snap.SwarmID)
	_ = s.record(ev)
	s.deliverReports()
}

// cancelPrompt asks the agent to stop its turn. It does not wait for the turn to end.
func (s *hostSessionState) cancelPrompt() error {
	var r *hostRun
	var turn *hostTurn
	err := s.call(func() error {
		if s.run == nil || s.run.cancelling() {
			return nil
		}
		if s.run.session == nil {
			s.detach()
			s.snap.State = swarm.HostSessionStopped
			return s.record(swarm.HostSessionEvent{Kind: "state", Text: s.snap.State})
		}
		if s.run.turn == nil {
			return nil
		}
		r, turn = s.run, s.run.turn
		turn.cancelling = true
		turn.grace = time.AfterFunc(s.m.cancelGrace, func() {
			s.post(func() {
				if s.run == r && r.turn == turn {
					s.abandonTurn("The agent did not stop in time, so its process was closed. The next prompt restarts it.")
				}
			})
		})
		return nil
	})
	if turn == nil {
		return err
	}
	// Send this before answering permission requests: the agent would take a bare rejection as a reason to go on. If
	// it fails or blocks, the grace period still ends the turn.
	sent := make(chan struct{})
	go func() {
		_ = r.session.Cancel()
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(min(s.m.cancelGrace, hostCancelSend)):
	}
	return s.call(func() error {
		if s.run == r && r.turn == turn {
			s.cancelPermissions()
		}
		return nil
	})
}

func (s *hostSessionState) usage(e swarm.HostSessionEvent) {
	s.snap.ContextUsed, s.snap.ContextSize = e.ContextUsed, e.ContextSize
	s.snap.CostAmount, s.snap.CostCurrency = e.CostAmount, e.CostCurrency
}

func hostString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (r *hostRun) SessionUpdate(n acp.SessionNotification) {
	s := r.s
	s.post(func() {
		// session/load replays historical notifications before returning.
		if s.run != r || r.session == nil || n.SessionID != "" && n.SessionID != r.session.ACPSessionID {
			return
		}
		u := n.Update
		var ev swarm.HostSessionEvent
		switch u.Kind {
		case acp.UpdateAgentMessageChunk, acp.UpdateAgentThoughtChunk:
			if u.Chunk == nil {
				return
			}
			ev.Kind, ev.Text = "agent_chunk", u.Chunk.Display()
			if u.Kind == acp.UpdateAgentThoughtChunk {
				ev.Kind = "thought_chunk"
			}
		case acp.UpdateToolCall, acp.UpdateToolCallUpdate:
			t := u.ToolCall
			if t == nil {
				return
			}
			ev = swarm.HostSessionEvent{Kind: "tool_call", ToolCallID: t.ToolCallID, ToolTitle: hostString(t.Title),
				ToolKind: hostString(t.Kind), ToolStatus: hostString(t.Status), RawInput: t.RawInput, RawOutput: t.RawOutput}
		case acp.UpdateUsage:
			if u.Usage == nil {
				return
			}
			ev = swarm.HostSessionEvent{Kind: "usage", ContextUsed: u.Usage.Used, ContextSize: u.Usage.Size,
				CostAmount: s.snap.CostAmount, CostCurrency: s.snap.CostCurrency}
			if c := u.Usage.Cost; c != nil {
				ev.CostAmount, ev.CostCurrency = c.Amount, c.Currency
			}
			s.usage(ev)
		default:
			return
		}
		_ = s.record(ev)
	})
}

func (r *hostRun) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	s := r.s
	ch := make(chan acp.RequestPermissionResponse, 1)
	id := shortRandHex(16)
	turns := r.turns.Load()
	err := s.call(func() error {
		// A request that waited here while its turn ended must not be granted by the next one.
		if s.run != r || ctx.Err() != nil || r.cancelling() || turns != r.turns.Load() ||
			r.session != nil && (r.turn == nil || req.SessionID != "" && req.SessionID != r.session.ACPSessionID) {
			ch <- acp.Cancelled()
			return nil
		}
		if s.snap.AutoApprovePermissions {
			for _, kind := range []string{acp.OptionAllowOnce, acp.OptionAllowAlways} {
				for _, opt := range req.Options {
					if opt.Kind == kind && opt.OptionID != "" {
						ch <- acp.Selected(opt.OptionID)
						return nil
					}
				}
			}
			ch <- acp.Cancelled()
			return nil
		}
		t := req.ToolCall
		p := swarm.HostPendingPermission{RequestID: id, ToolCallID: t.ToolCallID, Title: hostString(t.Title), Kind: hostString(t.Kind), RawInput: t.RawInput}
		for _, opt := range req.Options {
			p.Options = append(p.Options, swarm.HostPermissionOption(opt))
		}
		s.pending[id] = ch
		s.snap.PendingPermissions = append(s.snap.PendingPermissions, p)
		if err := s.record(swarm.HostSessionEvent{Kind: "permission", Permission: &p}); err != nil {
			_ = s.respond(id, "", true)
			return err
		}
		return nil
	})
	if err != nil {
		return acp.Cancelled(), err
	}
	select {
	case result := <-ch:
		return result, nil
	case <-r.ctx.Done():
		return acp.Cancelled(), nil
	case <-ctx.Done():
		s.post(func() { _ = s.respond(id, "", true) })
		return acp.Cancelled(), nil
	}
}

func (s *hostSessionState) respond(id, option string, cancelled bool) error {
	ch := s.pending[id]
	if ch == nil {
		return errors.New("unknown host permission request")
	}
	i := slices.IndexFunc(s.snap.PendingPermissions, func(p swarm.HostPendingPermission) bool { return p.RequestID == id })
	p := s.snap.PendingPermissions[i]
	answer := acp.Cancelled()
	if s.run != nil && s.run.cancelling() {
		cancelled = true
	}
	if !cancelled {
		if option == "" || !slices.ContainsFunc(p.Options, func(o swarm.HostPermissionOption) bool { return o.OptionID == option }) {
			return errors.New("invalid host permission option")
		}
		answer = acp.Selected(option)
	} else {
		option = "cancelled"
	}
	delete(s.pending, id)
	s.snap.PendingPermissions = slices.Delete(s.snap.PendingPermissions, i, i+1)
	err := s.record(swarm.HostSessionEvent{Kind: "permission_resolved", Permission: &p, Text: option})
	if err != nil {
		answer = acp.Cancelled()
	}
	ch <- answer
	return err
}

func (s *hostSessionState) cancelPermissions() {
	for id := range s.pending {
		_ = s.respond(id, "", true)
	}
}

func (s *hostSessionState) configure(ctx context.Context, r *hostRun, p hostParams) error {
	type change struct{ id, value string }
	var changes []change
	for _, v := range []change{{"model", p.Model}, {"mode", p.Mode}, {"effort", p.Effort}, {p.ConfigID, p.Value}} {
		if v.id != "" && v.value != "" {
			changes = append(changes, v)
		}
	}
	if p.ConfigID != "" && p.Value == "" {
		return errors.New("missing host configuration value")
	}
	err := s.call(func() error {
		if s.run != r || r == nil || r.session == nil {
			return errors.New("host session inactive")
		}
		if r.configuring || r.turn != nil && len(changes) > 0 {
			return errors.New("host session busy")
		}
		if len(changes) > 0 && r.session.Configure == nil {
			return errors.New("host configuration unsupported")
		}
		r.configuring = true
		return nil
	})
	if err != nil {
		return err
	}
	var applied []change
	for _, c := range changes {
		if err = r.session.Configure(ctx, c.id, c.value); err != nil {
			break
		}
		applied = append(applied, c)
	}
	return s.call(func() error {
		r.configuring = false
		if s.run != r {
			return context.Canceled
		}
		for _, c := range applied {
			switch c.id {
			case "model":
				s.snap.Model = c.value
			case "mode":
				s.snap.Mode = c.value
			case "effort", "thought_level":
				s.snap.Effort = c.value
			}
		}
		if err == nil && p.AutoApprove != nil {
			s.snap.AutoApprovePermissions = *p.AutoApprove
		}
		saveErr := s.record(swarm.HostSessionEvent{Kind: "state", Text: s.snap.State})
		s.deliverReports()
		return errors.Join(err, saveErr)
	})
}

// RPC receives the original parameters after daemon lock validation and
// swarm auto-wake. Prompt completion is independent of the HTTP request.
func (m *HostSessionManager) RPC(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p hostParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	s, err := m.session(p.SwarmID)
	if err != nil {
		return nil, err
	}
	switch method {
	case "host.session.snapshot":
		return s.snapshot(p)
	case "host.session.start":
		if _, _, err = s.ensure(ctx, p); err != nil {
			return nil, err
		}
		return s.snapshot(hostParams{})
	case "host.session.prompt":
		if strings.TrimSpace(p.Text) == "" {
			return nil, errors.New("missing host prompt text")
		}
		r, wake, e := s.ensure(ctx, hostParams{fromPrompt: true})
		if e != nil {
			return nil, e
		}
		// Give a user-triggered wake its first turn before draining reports.
		defer s.post(func() {
			if s.run == r {
				r.awaitingPrompt = false
				s.deliverReports()
			}
		})
		if p.Mode != "" {
			if err = s.configure(ctx, r, hostParams{Mode: p.Mode}); err != nil {
				return nil, err
			}
		}
		var seq int64
		err = s.call(func() error {
			if e := s.prompt(r, p.Text, true); e != nil {
				return e
			}
			seq = s.snap.LastSeq
			return nil
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"accepted": true, "wakeTriggered": wake, "seq": seq}, nil
	case "host.session.cancel":
		err = s.cancelPrompt()
	case "host.session.permission":
		err = s.call(func() error { return s.respond(p.RequestID, p.OptionID, p.Cancelled) })
	case "host.session.config":
		var r *hostRun
		var restart bool
		_ = s.call(func() error {
			r, restart = s.run, s.run == nil && s.snap.State == swarm.HostSessionIdle
			return nil
		})
		if restart { // an idle session whose process was closed by a cancellation
			if r, _, err = s.ensure(ctx, hostParams{}); err != nil {
				return nil, err
			}
		}
		if err = s.configure(ctx, r, p); err != nil {
			return nil, err
		}
		return s.snapshot(hostParams{})
	case "host.session.stop":
		err = s.stop(swarm.HostSessionStopped, "", false)
	default:
		return nil, fmt.Errorf("unknown host session method %q", method)
	}
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}
