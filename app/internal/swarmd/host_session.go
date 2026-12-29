package swarmd

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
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
	Configure    func(ctx context.Context, id, value string) error
}

type hostACPFactory struct {
	resolve func(string, string) (acp.AgentConfig, error)
}

func (f hostACPFactory) Start(ctx context.Context, spec HostSessionSpec, handler acp.Handler) (*HostSession, error) {
	var cfg acp.AgentConfig
	var err error
	account := spec.AccountID
	if strings.EqualFold(account, quota.DefaultAccountID) {
		account = ""
	}
	if f.resolve != nil {
		cfg, err = f.resolve(spec.Harness, account)
	} else {
		cfg, err = acp.Lookup(spec.Harness)
	}
	if err != nil {
		return nil, err
	}
	client, err := acp.Start(cfg, spec.Cwd, handler)
	if err != nil {
		return nil, err
	}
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
	applySwarmSessionConfig(initCtx, client, &resp, spec.Model, spec.Effort)
	sid := resp.SessionID
	options := resp.ConfigOptions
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
	return &HostSession{MemberSession: &acpSession{client: client, sessionID: sid}, ACPSessionID: sid, Loaded: loaded, Configure: configure}, nil
}

type HostSessionManager struct {
	d        *Daemon
	factory  HostSessionFactory
	mu       sync.Mutex
	sessions map[string]*hostSessionState
	loading  map[string]chan struct{}
	closed   bool
}

func NewHostSessionManager(d *Daemon, factory HostSessionFactory) *HostSessionManager {
	if factory == nil {
		var f hostACPFactory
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
	return &HostSessionManager{d: d, factory: factory, sessions: make(map[string]*hostSessionState), loading: make(map[string]chan struct{})}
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
	history []swarm.HostSessionEvent
	pending map[string]chan acp.RequestPermissionResponse
	reports []string
	run     *hostRun
	closed  bool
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

func (m *HostSessionManager) session(id string) (*hostSessionState, error) {
	if !swarm.IsSafeID(id) || !filepath.IsLocal(id) || strings.Contains(id, ":") || strings.HasSuffix(id, ".") {
		return nil, errors.New("invalid host swarm id")
	}
	m.mu.Lock()
	// A second restore must never repair a journal while its owner appends.
	for m.loading[id] != nil {
		ready := m.loading[id]
		m.mu.Unlock()
		<-ready
		m.mu.Lock()
	}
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
	meta, err := m.d.store.LoadSwarm(id)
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
	if err = s.restore(); err != nil {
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

func (s *hostSessionState) restore() error {
	raw, err := os.ReadFile(filepath.Join(s.dir, hostMetaFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		id := s.snap.SwarmID
		var checkpoint hostCheckpoint
		if err = json.Unmarshal(raw, &checkpoint); err != nil {
			return err
		}
		s.snap, s.reports = checkpoint.HostSessionSnapshot, checkpoint.Reports
		if s.snap.SwarmID != id {
			return errors.New("host session swarm id mismatch")
		}
		if s.snap.State != swarm.HostSessionStopped && s.snap.State != swarm.HostSessionError {
			s.snap.State = swarm.HostSessionSleeping
		}
	}
	// A dead process cannot answer old permission requests or retain a lock.
	s.snap.PendingPermissions = []swarm.HostPendingPermission{}
	s.snap.Lock = nil
	s.snap.Events = []swarm.HostSessionEvent{}
	file, err := os.OpenFile(filepath.Join(s.dir, hostEventsFile), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var offset, last int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(line) == 0 {
			return nil
		}
		var ev swarm.HostSessionEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// Only an interrupted last write may be discarded. Complete lines,
			// malformed JSON and type errors must remain visible to the operator.
			if readErr == io.EOF && json.NewDecoder(bytes.NewReader(line)).Decode(&ev) == io.ErrUnexpectedEOF {
				return file.Truncate(offset)
			}
			return fmt.Errorf("host event at byte %d: %w", offset, err)
		}
		if ev.Seq <= last {
			return fmt.Errorf("host event sequence %d after %d", ev.Seq, last)
		}
		offset += int64(len(line))
		last = ev.Seq
		s.history = append(s.history, ev)
		s.snap.LastSeq = max(s.snap.LastSeq, last)
		if ev.Kind == "usage" {
			s.usage(ev)
		}
		if readErr == io.EOF {
			// The JSON value made it to disk but its trailing newline did not.
			_, err := file.WriteAt([]byte{'\n'}, offset)
			return err
		}
	}
}

func (s *hostSessionState) save() error {
	f, err := os.CreateTemp(s.dir, ".host-session-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(hostCheckpoint{s.snap, s.reports})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.dir, hostMetaFile))
}

func (s *hostSessionState) record(ev swarm.HostSessionEvent) error {
	ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	ev.Seq = s.snap.LastSeq + 1
	f, err := os.OpenFile(filepath.Join(s.dir, hostEventsFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err == nil {
		err = json.NewEncoder(f).Encode(ev)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err == nil {
		s.snap.LastSeq = ev.Seq
		s.history = append(s.history, ev)
		s.m.d.broadcast("host_session.event", map[string]any{"swarmId": s.snap.SwarmID, "event": ev})
		// Stream entries are already durable in the log. Checkpoint metadata
		// at state boundaries, avoiding a rename per token.
		switch ev.Kind {
		case "agent_chunk", "thought_chunk", "tool_call":
		default:
			err = s.save()
		}
	}
	if err != nil {
		s.snap.Error = err.Error()
	}
	s.m.d.broadcast("host_session.state", s.snap)
	return err
}

func (s *hostSessionState) snapshot(since int64) (swarm.HostSessionSnapshot, error) {
	var out swarm.HostSessionSnapshot
	err := s.call(func() error {
		out = s.snap
		out.PendingPermissions = slices.Clone(out.PendingPermissions)
		i := sort.Search(len(s.history), func(i int) bool { return s.history[i].Seq > since })
		out.Events = append([]swarm.HostSessionEvent{}, s.history[i:]...)
		return nil
	})
	if err == nil {
		out.Lock, err = s.m.d.store.GetLock(out.SwarmID)
	}
	return out, err
}

type hostParams struct {
	fromPrompt                                   bool
	SwarmID, LockID                              string
	Harness, AccountID, Model, Mode, Effort, Cwd string
	ConfigID, Value                              string
	AutoApprove                                  *bool
	Text, RequestID, OptionID                    string
	Cancelled                                    bool
	SinceSeq                                     int64
}

// A run also identifies the source of callbacks. Events from detached
// processes can never affect a later generation of the same session.
type hostRun struct {
	awaitingPrompt          bool
	s                       *hostSessionState
	ctx                     context.Context
	cancel                  context.CancelFunc
	revoke                  func()
	ready                   chan struct{}
	startErr                error
	session                 *HostSession
	turn                    context.Context
	cancelTurn              context.CancelFunc
	configuring, cancelling bool
	prefix                  string
}

func (s *hostSessionState) begin(p hostParams) (*hostRun, error) {
	if s.closed {
		return nil, errors.New("host manager closed")
	}
	if s.run != nil {
		return s.run, nil
	}
	snap := &s.snap
	d := s.m.d
	if snap.SessionID == "" {
		snap.SessionID = "host-" + shortRandHex(12)
	}
	harness := cmp.Or(p.Harness, snap.Harness, d.getPreferredHarness(snap.SwarmID), "codex")
	account := cmp.Or(p.AccountID, snap.AccountID)
	cwd := cmp.Or(p.Cwd, snap.Cwd)
	if harness != snap.Harness || account != snap.AccountID || cwd != snap.Cwd {
		snap.ACPSessionID = ""
	}
	snap.Harness, snap.AccountID, snap.Cwd = harness, account, cwd
	snap.Model = cmp.Or(p.Model, snap.Model)
	snap.Mode = cmp.Or(p.Mode, snap.Mode)
	snap.Effort = cmp.Or(p.Effort, snap.Effort)
	if p.AutoApprove != nil {
		snap.AutoApprovePermissions = *p.AutoApprove
	}
	if _, err := d.store.SetHostSessionID(snap.SwarmID, snap.SessionID); err != nil {
		return nil, err
	}
	snap.State, snap.Error = swarm.HostSessionStarting, ""
	if err := s.record(swarm.HostSessionEvent{Kind: "state", Text: snap.State}); err != nil {
		snap.State = swarm.HostSessionError
		return nil, err
	}
	token, revoke := d.runner.IssueHITLToken(snap.SwarmID)
	r := &hostRun{s: s, awaitingPrompt: p.fromPrompt, ready: make(chan struct{}), revoke: revoke}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	s.run = r
	spec := HostSessionSpec{HostSessionSnapshot: *snap, MCPURL: d.MCPURL(), MCPToken: token, OnExit: r.exited}
	go r.launch(spec)
	return r, nil
}

func (r *hostRun) launch(spec HostSessionSpec) {
	s := r.s
	session, err := s.m.factory.Start(r.ctx, spec, r)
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
		if err == nil {
			err = errors.New("host ACP exited")
		}
		r.s.fail(err)
	})
}

func (s *hostSessionState) detach() {
	r := s.run
	s.run = nil
	r.cancel()
	r.revoke()
	s.cancelPermissions()
}

func (s *hostSessionState) fail(err error) {
	s.detach()
	s.snap.State, s.snap.Error = swarm.HostSessionError, err.Error()
	_ = s.record(swarm.HostSessionEvent{Kind: "error", Error: err.Error()})
}

func (s *hostSessionState) stop(state, reason string, closing bool) error {
	var r *hostRun
	err := s.call(func() error {
		if closing {
			s.closed = true
		}
		if s.snap.SessionID == "" || s.snap.State == swarm.HostSessionStopped || s.snap.State == state {
			return nil
		}
		r = s.run
		if r != nil {
			s.detach()
		}
		s.snap.State = state
		if state == swarm.HostSessionStopped {
			s.reports = nil
		}
		return s.record(swarm.HostSessionEvent{Kind: "state", Text: cmp.Or(reason, state)})
	})
	if r != nil {
		<-r.ready
		if r.session != nil {
			r.session.Close()
		}
	}
	return err
}

func (m *HostSessionManager) Close() {
	m.mu.Lock()
	m.closed = true
	sessions := m.sessions
	m.mu.Unlock()
	for _, s := range sessions {
		_ = s.stop(swarm.HostSessionSleeping, "daemon shutdown", true)
	}
}

func (m *HostSessionManager) Sleep(id, reason string) error {
	s, err := m.session(id)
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
		busy = len(s.pending) > 0 || r != nil && (r.session == nil || r.turn != nil || r.configuring || r.cancelling)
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
		meta, err := m.d.store.LoadSwarm(id)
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
		// A late report cannot override an explicit power or stop decision.
		if stopped || meta.PowerState != swarm.PowerStateAwake || s.snap.State == swarm.HostSessionSleeping {
			return
		}
		if s.run == nil {
			_, _ = s.begin(hostParams{})
		} else {
			s.deliverReports()
		}
	})
}

func (s *hostSessionState) deliverReports() {
	if len(s.reports) == 0 || s.run == nil || s.run.awaitingPrompt || s.run.session == nil || s.run.turn != nil || s.run.cancelling || s.run.configuring || len(s.pending) > 0 {
		return
	}
	meta, err := s.m.d.store.LoadSwarm(s.snap.SwarmID)
	if err != nil || !meta.Live || meta.PowerState != swarm.PowerStateAwake {
		return
	}
	reports := s.reports
	s.reports = nil
	if s.prompt(s.run, "Swarm report:\n"+strings.Join(reports, "\n"), false) != nil {
		s.reports = reports
	}
}

func (s *hostSessionState) prompt(r *hostRun, text string, user bool) error {
	if s.run != r {
		return context.Canceled
	}
	if r.turn != nil || r.cancelling || r.configuring || len(s.pending) > 0 {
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
		return err
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.turn, r.cancelTurn = ctx, cancel
	text = r.prefix + text
	r.prefix = ""
	go func() {
		reason, err := r.session.Prompt(ctx, text)
		s.post(func() {
			defer cancel()
			if s.run != r || r.turn != ctx {
				return
			}
			s.cancelPermissions()
			r.turn, r.cancelTurn = nil, nil
			s.snap.State = swarm.HostSessionIdle
			ev := swarm.HostSessionEvent{Kind: "turn_done", Text: reason}
			if ctx.Err() != nil {
				ev.Text = "cancelled"
			} else if err != nil {
				ev.Kind, ev.Error = "error", err.Error()
				s.snap.Error = ev.Error
			}
			_ = s.m.d.store.TouchSwarmActivity(s.snap.SwarmID)
			_ = s.record(ev)
			s.deliverReports()
		})
	}()
	return nil
}

func (s *hostSessionState) cancelPrompt() error {
	var r *hostRun
	var starting bool
	err := s.call(func() error {
		if s.run == nil || s.run.cancelling {
			return nil
		}
		if s.run.session == nil {
			starting = true
			r = s.run
			s.detach()
			s.snap.State = swarm.HostSessionStopped
			return s.record(swarm.HostSessionEvent{Kind: "state", Text: s.snap.State})
		}
		s.cancelPermissions()
		if s.run.turn != nil {
			r = s.run
			r.cancelling = true
			r.cancelTurn()
		}
		return nil
	})
	if err != nil || r == nil || starting {
		return err
	}
	err = r.session.Cancel()
	_ = s.call(func() error {
		r.cancelling = false
		if s.run == r {
			s.deliverReports()
		}
		return nil
	})
	return err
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
	err := s.call(func() error {
		if s.run != r || ctx.Err() != nil || r.cancelling || r.turn != nil && r.turn.Err() != nil ||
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
		if r.configuring || r.cancelling || r.turn != nil && len(changes) > 0 {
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
		return s.snapshot(p.SinceSeq)
	case "host.session.start":
		if _, _, err = s.ensure(ctx, p); err != nil {
			return nil, err
		}
		return s.snapshot(0)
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
		_ = s.call(func() error { r = s.run; return nil })
		if err = s.configure(ctx, r, p); err != nil {
			return nil, err
		}
		return s.snapshot(0)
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
