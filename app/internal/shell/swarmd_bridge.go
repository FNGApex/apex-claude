package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"apex/internal/layout"
	"apex/internal/reflection"
	"apex/internal/repo"
	"apex/internal/swarm"
)

const (
	swarmdPingTimeout    = 750 * time.Millisecond
	swarmdRPCTimeout     = 15 * time.Second
	swarmdEnsureTimeout  = 15 * time.Second
	swarmdSSEBaseBackoff = 250 * time.Millisecond
	swarmdSSEMaxBackoff  = 5 * time.Second
)

// SwarmDaemonStatus describes the connectivity state of the persistent apex-swarmd daemon.
type SwarmDaemonStatus struct {
	Running  bool   `json:"running"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Version  string `json:"version"`
	StateDir string `json:"stateDir"`
	Error    string `json:"error,omitempty"`

	ClientID     string `json:"clientId,omitempty"`
	NetworkMode  string `json:"networkMode,omitempty"`
	HostName     string `json:"hostName,omitempty"`
	AdvertiseURL string `json:"advertiseUrl,omitempty"`
}

// CreateSwarmRequest creates a new persistent elastic cross-ACP swarm in apex-swarmd.
type CreateSwarmRequest struct {
	SwarmID          string   `json:"swarmId,omitempty"`
	Title            string   `json:"title"`
	RootThreadID     string   `json:"rootThreadId,omitempty"`
	RepoPaths        []string `json:"repoPaths,omitempty"`
	PreferredHarness string   `json:"preferredHarness,omitempty"`
	SyncBranch       bool     `json:"syncBranch,omitempty"`
	HostPolicy       string   `json:"hostPolicy,omitempty"`    // "" | "local" | "auto"
	WorkloadClass    string   `json:"workloadClass,omitempty"` // "" | linux_dev | cpu_heavy | ram_heavy | gpu_cuda | general | windows_only

	// Pinned by MCP authorization. Never populated from the wire.
	fleetGitDir    string
	fleetCommonDir string
}

// SwarmFeatureRequest submits a feature request to an existing persistent swarm.
type SwarmFeatureRequest struct {
	SwarmID          string `json:"swarmId"`
	Prompt           string `json:"prompt"`
	Title            string `json:"title,omitempty"`
	RepoPath         string `json:"repoPath,omitempty"`
	Tier             string `json:"tier,omitempty"`
	PreferredHarness string `json:"preferredHarness,omitempty"`
}

// SwarmService bridges ApexCode's RPC server and SessionManager to apex-swarmd, on this
// machine and on paired hosts, strictly over HTTP JSON-RPC 2.0 + SSE via swarm.Client.
//
// Invariant: ServiceShutdown releases this frontend's locks and stops its listeners, and
// NEVER kills or signals a daemon or a swarm, so swarms survive TUI closes and restarts.
type SwarmService struct {
	mu            sync.RWMutex
	stateDir      string
	emitter       Emitter
	sessions      *SessionManager
	client        *swarm.Client
	closed        bool
	roots         map[string]string           // swarmID -> rootThreadID cache
	swarmHosts    map[string]string           // swarmID -> hostID ("local" or paired hostID)
	swarmRepos    map[string][]string         // swarmID -> verified remote repoPaths
	hostOS        map[string]string           // paired hostID -> normalized OS
	deliveredHITL map[string]map[int]struct{} // swarmID -> delivered HITL seqs
	refusedAcks   map[string]int              // swarmID -> highest HITL seq whose ack a lock refused

	fleetSyncAttempts [8]time.Time    // guarded by mu, shared across UI, MCP and placement
	fleetMismatches   []fleetMismatch // guarded by mu, oldest first

	hosts swarmHostSet
	locks *swarmLockKeeper

	identityMu sync.Mutex
	clientID   string

	findBin  func() string
	ensureFn func(ctx context.Context, stateDir, binaryPath string) (*swarm.Client, swarm.DaemonInfo, error)
	openURL  func(string) error // opens a page in the operator's browser

	stopOnce  sync.Once
	sseCtx    context.Context
	sseCancel context.CancelFunc
	sseWake   chan struct{}
	sseDone   chan struct{}
	bgWG      sync.WaitGroup
}

// NewSwarmService initializes a SwarmService rooted at stateDir and starts a background
// SSE listener that reconnects to apex-swarmd with exponential backoff.
func NewSwarmService(stateDir string, emitter Emitter) *SwarmService {
	ctx, cancel := context.WithCancel(context.Background())
	svc := &SwarmService{
		stateDir:      filepath.Clean(stateDir),
		emitter:       emitter,
		roots:         make(map[string]string),
		swarmHosts:    make(map[string]string),
		deliveredHITL: make(map[string]map[int]struct{}),
		findBin:       findDaemonBinary,
		ensureFn:      swarm.EnsureDaemon,
		openURL:       openInBrowser,
		sseCtx:        ctx,
		sseCancel:     cancel,
		sseWake:       make(chan struct{}, 1),
		sseDone:       make(chan struct{}),
		locks:         newSwarmLockKeeper(),
	}
	go svc.runSSELoop()
	// A registry error is reported by ListHosts and AddHost.
	_ = svc.loadSwarmHosts()
	return svc
}

// SetSessionManager attaches SessionManager so HITL events can be surfaced to matching root threads.
func (s *SwarmService) SetSessionManager(m *SessionManager) {
	s.mu.Lock()
	s.sessions = m
	s.mu.Unlock()
	if m == nil {
		return
	}
	// Streams that connected before now had no one to tell.
	s.goBG(func() {
		for _, host := range s.hostStatuses() {
			if host.Connected {
				s.swarmHostReconnected(host.Profile.ID)
			}
		}
	})
}

// StateDir returns the configured state directory.
func (s *SwarmService) StateDir() string {
	return s.stateDir
}

func (s *SwarmService) wakeSSE() {
	select {
	case s.sseWake <- struct{}{}:
	default:
	}
}

// ServiceShutdown releases held locks and stops the event listeners.
// It NEVER kills, signals, or stops apex-swarmd so swarms keep running across TUI restarts.
func (s *SwarmService) ServiceShutdown() error {
	s.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), swarmHostReleaseTimeout)
		s.closeHostLocks(ctx)
		cancel()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if s.sseCancel != nil {
			s.sseCancel()
		}
		if s.sseDone != nil {
			<-s.sseDone
		}
		s.stopSwarmHosts()
		s.bgWG.Wait()
	})
	return nil
}

func (s *SwarmService) runSSELoop() {
	defer close(s.sseDone)
	backoff := swarmdSSEBaseBackoff
	lastID := ""

	for {
		if s.sseCtx.Err() != nil {
			return
		}
		client := s.tryConnect()
		if client == nil {
			s.refreshLocalHost(nil)
			select {
			case <-s.sseCtx.Done():
				return
			case <-s.sseWake:
				backoff = swarmdSSEBaseBackoff
			case <-time.After(backoff):
				backoff = nextBackoff(backoff, swarmdSSEMaxBackoff)
			}
			continue
		}

		if !s.localHostConnected() {
			s.refreshLocalHost(client)
		}
		started := time.Now()
		s.bgWG.Add(1)
		go func(c *swarm.Client) {
			defer s.bgWG.Done()
			s.flushUnackedHITL(c)
		}(client)
		s.streamSwarmEvents(s.sseCtx, localSwarmHostID, client, &lastID, s.handleDaemonEvent, 0)
		if s.sseCtx.Err() != nil {
			return
		}
		if time.Since(started) > 2*time.Second {
			backoff = swarmdSSEBaseBackoff
		}
		select {
		case <-s.sseCtx.Done():
			return
		case <-s.sseWake:
			backoff = swarmdSSEBaseBackoff
		case <-time.After(backoff):
			backoff = nextBackoff(backoff, swarmdSSEMaxBackoff)
		}
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func (s *SwarmService) handleDaemonEvent(ev swarm.DaemonEvent) {
	switch ev.Type {
	case "swarm.updated":
		var snap swarm.SwarmSnapshot
		if err := json.Unmarshal(ev.Data, &snap); err != nil {
			return
		}
		if snap.SwarmID != "" {
			s.mu.Lock()
			if !snap.Live {
				delete(s.roots, snap.SwarmID)
				delete(s.deliveredHITL, snap.SwarmID)
				delete(s.refusedAcks, snap.SwarmID)
			} else if snap.RootThreadID != "" {
				s.roots[snap.SwarmID] = snap.RootThreadID
			}
			s.mu.Unlock()
		}
		s.handleHostEvent(localSwarmHostID, ev)
	case "watchdog.updated":
		var wd swarm.HardwareSnapshot
		if err := json.Unmarshal(ev.Data, &wd); err != nil {
			return
		}
		if s.emitter != nil {
			s.emitter.Emit(EventSwarmWatchdog, wd)
		}
	case "swarm.hitl":
		var msg swarm.HITLMessage
		if err := json.Unmarshal(ev.Data, &msg); err != nil {
			return
		}
		s.deliverHITL(msg)
	default:
		s.handleHostEvent(localSwarmHostID, ev)
	}
}

func (s *SwarmService) claimHITL(swarmID string, seq int) bool {
	if swarmID == "" || seq <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deliveredHITL == nil {
		s.deliveredHITL = make(map[string]map[int]struct{})
	}
	seen := s.deliveredHITL[swarmID]
	if seen == nil {
		seen = make(map[int]struct{})
		s.deliveredHITL[swarmID] = seen
	}
	if _, exists := seen[seq]; exists {
		return false
	}
	seen[seq] = struct{}{}
	return true
}

func (s *SwarmService) unclaimHITL(swarmID string, seq int) {
	if swarmID == "" || seq <= 0 {
		return
	}
	s.mu.Lock()
	if seen := s.deliveredHITL[swarmID]; seen != nil {
		delete(seen, seq)
	}
	s.mu.Unlock()
}

func (s *SwarmService) deliverHITL(msg swarm.HITLMessage) {
	s.deliverHITLWithClient(nil, msg)
}

func (s *SwarmService) deliverHITLWithClient(client *swarm.Client, msg swarm.HITLMessage) {
	if !s.claimHITL(msg.SwarmID, msg.Seq) {
		return
	}
	s.mu.RLock()
	sessions := s.sessions
	rootThreadID := s.roots[msg.SwarmID]
	emitter := s.emitter
	if client == nil {
		client = s.client
	}
	s.mu.RUnlock()

	if sessions == nil {
		s.unclaimHITL(msg.SwarmID, msg.Seq)
		return
	}
	if rootThreadID == "" && msg.SwarmID != "" {
		if snap, err := swarm.NewStore(s.stateDir).LoadSwarm(msg.SwarmID); err == nil && snap.RootThreadID != "" {
			rootThreadID = snap.RootThreadID
			s.mu.Lock()
			s.roots[msg.SwarmID] = rootThreadID
			s.mu.Unlock()
		}
	}
	if rootThreadID == "" {
		s.unclaimHITL(msg.SwarmID, msg.Seq)
		return
	}
	if !sessions.postSwarmHITLNotice(rootThreadID, msg) {
		s.unclaimHITL(msg.SwarmID, msg.Seq)
		return
	}
	if emitter != nil {
		emitter.Emit(EventSwarmHITL, msg)
	}
	if msg.Seq > 0 && msg.SwarmID != "" {
		s.bgWG.Add(1)
		go func(c *swarm.Client, swarmID string, seq int) {
			defer s.bgWG.Done()
			s.ackHITLAsync(c, swarmID, seq)
		}(client, msg.SwarmID, msg.Seq)
	}
}

func (s *SwarmService) ackHITLAsync(client *swarm.Client, swarmID string, seq int) {
	if s.sseCtx.Err() != nil {
		return
	}
	var err error
	if client == nil {
		err = s.AckHITL(swarmID, seq)
	} else {
		err = s.callLocalFenced(client, swarmID, "swarm.hitl.ack", map[string]any{"swarmId": swarmID, "upToSeq": seq}, nil)
	}
	// The message stays claimed, so it is not delivered twice; the ack is retried when the lock frees up.
	if errors.Is(err, swarm.ErrSwarmLocked) {
		s.mu.Lock()
		if s.refusedAcks == nil {
			s.refusedAcks = make(map[string]int)
		}
		s.refusedAcks[swarmID] = max(s.refusedAcks[swarmID], seq)
		s.mu.Unlock()
	}
}

// retryHITLAck makes one more attempt at an ack a lock refused.
func (s *SwarmService) retryHITLAck(swarmID string) {
	s.mu.Lock()
	seq, ok := s.refusedAcks[swarmID]
	delete(s.refusedAcks, swarmID)
	s.mu.Unlock()
	if ok {
		s.goBG(func() { _ = s.AckHITL(swarmID, seq) })
	}
}

func (s *SwarmService) flushUnackedHITL(client *swarm.Client) {
	if client == nil || s.sseCtx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
	var swarms []swarm.SwarmSnapshot
	err := client.Call(ctx, "swarm.list", nil, &swarms)
	cancel()
	if err != nil {
		return
	}
	for _, snap := range swarms {
		if s.sseCtx.Err() != nil {
			return
		}
		if !snap.Live || snap.SwarmID == "" {
			continue
		}
		s.recordSwarmHost(snap.SwarmID, localSwarmHostID)
		if snap.RootThreadID == "" {
			continue
		}
		s.mu.Lock()
		s.roots[snap.SwarmID] = snap.RootThreadID
		s.mu.Unlock()

		hctx, hcancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		var msgs []swarm.HITLMessage
		hErr := client.Call(hctx, "swarm.hitl", map[string]any{"swarmId": snap.SwarmID, "all": false}, &msgs)
		hcancel()
		if hErr != nil || len(msgs) == 0 {
			continue
		}
		sort.Slice(msgs, func(i, j int) bool {
			return msgs[i].Seq < msgs[j].Seq
		})
		for _, msg := range msgs {
			if s.sseCtx.Err() != nil {
				return
			}
			if msg.SwarmID == "" {
				msg.SwarmID = snap.SwarmID
			}
			s.deliverHITLWithClient(client, msg)
		}
	}
}

func (s *SwarmService) tryConnect() *swarm.Client {
	info, err := swarm.ReadDaemonInfo(s.stateDir)
	if err != nil {
		s.mu.Lock()
		cached := s.client
		s.mu.Unlock()
		if cached == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdPingTimeout)
		pErr := cached.Ping(ctx)
		cancel()
		if pErr != nil {
			s.mu.Lock()
			if s.client == cached {
				s.client = nil
			}
			s.mu.Unlock()
			return nil
		}
		return cached
	}

	s.mu.RLock()
	cached := s.client
	s.mu.RUnlock()
	if cached != nil && cached.Info().URL == info.URL && cached.Info().Token == info.Token {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdPingTimeout)
		pErr := cached.Ping(ctx)
		cancel()
		if pErr == nil {
			return cached
		}
	}

	c := swarm.NewClient(info)
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdPingTimeout)
	pErr := c.Ping(ctx)
	cancel()
	if pErr != nil {
		return nil
	}
	s.mu.Lock()
	s.client = c
	s.mu.Unlock()
	return c
}

func (s *SwarmService) ensureClient() (*swarm.Client, swarm.DaemonInfo, error) {
	if c := s.tryConnect(); c != nil {
		return c, c.Info(), nil
	}
	s.mu.RLock()
	findBin := s.findBin
	ensureFn := s.ensureFn
	s.mu.RUnlock()

	bin := ""
	if findBin != nil {
		bin = findBin()
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdEnsureTimeout)
	defer cancel()
	c, info, err := ensureFn(ctx, s.stateDir, bin)
	if err != nil {
		return nil, swarm.DaemonInfo{}, err
	}
	s.mu.Lock()
	s.client = c
	s.mu.Unlock()
	s.wakeSSE()
	return c, info, nil
}

func (s *SwarmService) serviceCtx() context.Context {
	if s.sseCtx != nil {
		return s.sseCtx
	}
	return context.Background()
}

// callLocalFenced sends one lock-fenced mutation to the local daemon, presenting our lease if we hold it. Its error is
// final: the daemon may have applied the call, and writing to the store instead would bypass the lock.
func (s *SwarmService) callLocalFenced(client *swarm.Client, swarmID, method string, params map[string]any, out any) error {
	return s.callHostFenced(localSwarmHostID, client, swarmID, method, params, out)
}

// callHostFenced sends one lock-fenced mutation to hostID's daemon, presenting our lease if we hold it.
func (s *SwarmService) callHostFenced(hostID string, client *swarm.Client, swarmID, method string, params map[string]any, out any) error {
	var held swarm.SwarmLock
	if s.locks != nil {
		held, _ = s.ownedHostLock(hostID, swarmID)
		if held.LockID != "" {
			params["lockId"] = held.LockID
		}
	}
	ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
	defer cancel()
	err := client.Call(ctx, method, params, out)
	if s.locks != nil && swarmRPCCode(err) == swarmLockedCode && held.LockID != "" {
		s.hostLockRejected(hostID, swarmID, held.LockID)
	}
	return hostCallError(err, client)
}

// checkLocalLock fences a write made straight to the store. A live daemon that misses the ping looks absent, so another
// client may well hold the lock.
func (s *SwarmService) checkLocalLock(swarmID string) error {
	// tryConnect also returns nil when discovery cannot be read. In that
	// case we cannot assume the store is offline and safe to change.
	if _, err := swarm.ReadDaemonInfo(s.stateDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	held, _ := s.ownedHostLock(localSwarmHostID, swarmID)
	err := swarm.NewStore(s.stateDir).ValidateLock(swarmID, held.LockID)
	if held.LockID != "" && errors.Is(err, swarm.ErrSwarmLocked) {
		s.hostLockRejected(localSwarmHostID, swarmID, held.LockID)
	}
	return err
}

func (st *SwarmDaemonStatus) setNetwork(info swarm.DaemonInfo) {
	st.NetworkMode, st.HostName, st.AdvertiseURL = info.NetworkMode, info.HostName, info.AdvertiseURL
}

// DaemonStatus checks whether apex-swarmd is currently reachable without launching it.
func (s *SwarmService) DaemonStatus() SwarmDaemonStatus {
	st := SwarmDaemonStatus{StateDir: s.stateDir}
	st.ClientID, _, _ = s.clientIdentity()
	info, err := swarm.ReadDaemonInfo(s.stateDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			st.Error = err.Error()
		}
		return st
	}
	st.URL = info.URL
	st.PID = info.PID
	st.Version = info.Version
	st.setNetwork(info)

	c := s.tryConnect()
	if c == nil {
		st.Error = "daemon unreachable"
		return st
	}
	ci := c.Info()
	st.Running = true
	st.URL = ci.URL
	st.PID = ci.PID
	st.Version = ci.Version
	st.setNetwork(ci)
	return st
}

// EnsureDaemon reuses a live apex-swarmd or launches one detached so it survives TUI exit.
func (s *SwarmService) EnsureDaemon() (SwarmDaemonStatus, error) {
	clientID, _, _ := s.clientIdentity()
	_, info, err := s.ensureClient()
	if err != nil {
		return SwarmDaemonStatus{
			Running:  false,
			StateDir: s.stateDir,
			Error:    err.Error(),
			ClientID: clientID,
		}, err
	}
	st := SwarmDaemonStatus{
		Running:  true,
		URL:      info.URL,
		PID:      info.PID,
		Version:  info.Version,
		StateDir: s.stateDir,
		ClientID: clientID,
	}
	st.setNetwork(info)
	return st, nil
}

// ListSwarms returns all persistent swarms from apex-swarmd or falls back to the local store.
func (s *SwarmService) ListSwarms() ([]swarm.SwarmSnapshot, error) {
	mark := s.lockReadMark()
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		defer cancel()
		var out []swarm.SwarmSnapshot
		if err := c.Call(ctx, "swarm.list", nil, &out); err == nil {
			if out == nil {
				out = []swarm.SwarmSnapshot{}
			}
			s.cacheRoots(out)
			s.recordLocalSwarms(out)
			s.tagLocal(out)
			s.observeReadLocks(localSwarmHostID, out, mark)
			return out, nil
		}
	}
	out, err := swarm.NewStore(s.stateDir).ListSwarms()
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []swarm.SwarmSnapshot{}
	}
	s.cacheRoots(out)
	s.recordLocalSwarms(out)
	s.tagLocal(out)
	s.observeReadLocks(localSwarmHostID, out, mark)
	return out, nil
}

func (s *SwarmService) tagLocal(snaps []swarm.SwarmSnapshot) {
	for i := range snaps {
		s.tagSnapshot(&snaps[i], localSwarmHostID)
	}
}

func (s *SwarmService) cacheRoots(snaps []swarm.SwarmSnapshot) {
	s.mu.Lock()
	for _, snap := range snaps {
		if snap.SwarmID != "" && snap.RootThreadID != "" {
			s.roots[snap.SwarmID] = snap.RootThreadID
		}
	}
	s.mu.Unlock()
}

// GetSwarm returns one swarm snapshot from apex-swarmd (local or paired host) or falls back to the local store.
func (s *SwarmService) GetSwarm(swarmID string) (swarm.SwarmSnapshot, error) {
	mark := s.lockReadMark()
	if hostID, client, isRemote, err := s.cachedRemoteHost(swarmID); isRemote {
		if err != nil {
			return swarm.SwarmSnapshot{}, err
		}
		ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
		defer cancel()
		var snap swarm.SwarmSnapshot
		if err := client.Call(ctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap); err != nil {
			return swarm.SwarmSnapshot{}, redactFleetGitError(hostCallError(err, client), s.currentRedactor())
		}
		if len(snap.RepoPaths) > 0 {
			s.recordSwarmRepos(snap.SwarmID, snap.RepoPaths)
		}
		s.tagSnapshot(&snap, hostID)
		s.observeReadLock(hostID, snap.SwarmID, snap.Lock, mark)
		return snap, nil
	}
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
		defer cancel()
		var snap swarm.SwarmSnapshot
		if err := c.Call(ctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap); err == nil {
			if snap.SwarmID != "" {
				s.recordSwarmHost(snap.SwarmID, localSwarmHostID)
			}
			if snap.SwarmID != "" && snap.RootThreadID != "" {
				s.mu.Lock()
				if s.roots == nil {
					s.roots = make(map[string]string)
				}
				s.roots[snap.SwarmID] = snap.RootThreadID
				s.mu.Unlock()
			}
			s.tagSnapshot(&snap, localSwarmHostID)
			s.observeReadLock(localSwarmHostID, snap.SwarmID, snap.Lock, mark)
			return snap, nil
		}
	}
	snap, err := swarm.NewStore(s.stateDir).LoadSwarm(swarmID)
	if err == nil {
		if snap.SwarmID != "" {
			s.recordSwarmHost(snap.SwarmID, localSwarmHostID)
		}
		if snap.SwarmID != "" && snap.RootThreadID != "" {
			s.mu.Lock()
			if s.roots == nil {
				s.roots = make(map[string]string)
			}
			s.roots[snap.SwarmID] = snap.RootThreadID
			s.mu.Unlock()
		}
		s.tagSnapshot(&snap, localSwarmHostID)
		s.observeReadLock(localSwarmHostID, snap.SwarmID, snap.Lock, mark)
		return snap, nil
	}
	if s.SwarmHostID(swarmID) != localSwarmHostID {
		if hostID, _, remoteSnap, ok := s.discoverRemoteSwarmHost(s.serviceCtx(), swarmID); ok {
			s.tagSnapshot(&remoteSnap, hostID)
			s.observeReadLock(hostID, remoteSnap.SwarmID, remoteSnap.Lock, mark)
			return remoteSnap, nil
		}
	}
	return swarm.SwarmSnapshot{}, err
}

// CreateSwarm ensures apex-swarmd is running and creates a new elastic cross-ACP swarm.
func (s *SwarmService) CreateSwarm(req CreateSwarmRequest) (swarm.SwarmSnapshot, error) {
	switch strings.TrimSpace(req.HostPolicy) {
	case "", localSwarmHostID:
		return s.createLocalSwarm(req, nil)
	case "auto":
		return s.createSwarmAuto(s.serviceCtx(), req)
	default:
		return swarm.SwarmSnapshot{}, errors.New(`hostPolicy must be "local" or "auto"`)
	}
}

func (s *SwarmService) createLocalSwarm(req CreateSwarmRequest, placement *swarm.SwarmPlacementInfo) (swarm.SwarmSnapshot, error) {
	if strings.TrimSpace(req.Title) == "" {
		return swarm.SwarmSnapshot{}, errors.New("swarm title is required")
	}
	c, _, err := s.ensureClient()
	if err != nil {
		return swarm.SwarmSnapshot{}, err
	}
	ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
	defer cancel()

	var snap swarm.SwarmSnapshot
	if err := c.Call(ctx, "swarm.create", createSwarmParams(req), &snap); err != nil {
		return swarm.SwarmSnapshot{}, err
	}
	if snap.SwarmID != "" {
		s.recordSwarmHost(snap.SwarmID, localSwarmHostID)
	}
	if snap.SwarmID != "" && snap.RootThreadID != "" {
		s.mu.Lock()
		if s.roots == nil {
			s.roots = make(map[string]string)
		}
		s.roots[snap.SwarmID] = snap.RootThreadID
		s.mu.Unlock()
	}
	if placement != nil {
		snap.Placement = placement
	}
	s.tagSnapshot(&snap, localSwarmHostID)
	if s.emitter != nil && snap.SwarmID != "" {
		s.emitter.Emit(EventSwarmChanged, snap)
	}
	return snap, nil
}

func createSwarmParams(req CreateSwarmRequest) map[string]any {
	params := map[string]any{
		"title": strings.TrimSpace(req.Title),
	}
	if id := strings.TrimSpace(req.SwarmID); id != "" {
		params["swarmId"] = id
	}
	if rt := strings.TrimSpace(req.RootThreadID); rt != "" {
		params["rootThreadId"] = rt
	}
	if len(req.RepoPaths) > 0 {
		params["repoPaths"] = req.RepoPaths
	}
	if ph := strings.TrimSpace(req.PreferredHarness); ph != "" {
		params["preferredHarness"] = ph
	}
	return params
}

// SubmitRequest ensures apex-swarmd is running (for local swarms) and submits a feature request to a swarm.
func (s *SwarmService) SubmitRequest(req SwarmFeatureRequest) (swarm.FeatureTask, error) {
	swarmID := strings.TrimSpace(req.SwarmID)
	if swarmID == "" {
		return swarm.FeatureTask{}, errors.New("swarmId is required")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return swarm.FeatureTask{}, errors.New("prompt is required")
	}

	params := map[string]any{
		"swarmId": swarmID,
		"prompt":  strings.TrimSpace(req.Prompt),
	}
	if t := strings.TrimSpace(req.Title); t != "" {
		params["title"] = t
	}
	if tier := strings.TrimSpace(req.Tier); tier != "" {
		params["tier"] = tier
	}
	if ph := strings.TrimSpace(req.PreferredHarness); ph != "" {
		params["preferredHarness"] = ph
	}

	submitRemote := func(hostID string, client *swarm.Client) (swarm.FeatureTask, error) {
		if safeRP := s.sanitizeRemoteRequestRepoPath(hostID, swarmID, req.RepoPath); safeRP != "" {
			params["repoPath"] = safeRP
		}
		var ft swarm.FeatureTask
		if err := s.callHostFenced(hostID, client, swarmID, "swarm.request", params, &ft); err != nil {
			return swarm.FeatureTask{}, redactFleetGitError(err, s.currentRedactor())
		}
		return ft, nil
	}

	if hostID, client, isRemote, err := s.cachedRemoteHost(swarmID); isRemote {
		if err != nil {
			return swarm.FeatureTask{}, err
		}
		return submitRemote(hostID, client)
	}
	if hostID, client, ok, err := s.remoteHostForSwarm(s.serviceCtx(), swarmID); err != nil {
		return swarm.FeatureTask{}, err
	} else if ok {
		return submitRemote(hostID, client)
	}

	if rp := strings.TrimSpace(req.RepoPath); rp != "" {
		params["repoPath"] = rp
	}
	c, _, err := s.ensureClient()
	if err != nil {
		return swarm.FeatureTask{}, err
	}
	var ft swarm.FeatureTask
	if err := s.callLocalFenced(c, swarmID, "swarm.request", params, &ft); err != nil {
		return swarm.FeatureTask{}, err
	}
	return ft, nil
}

// PostBoard posts a message to a swarm's persistent board (remote host RPC, local RPC if live, else the local store).
func (s *SwarmService) PostBoard(swarmID, agent, text, channel string) (swarm.PostResult, error) {
	if strings.TrimSpace(agent) == "" {
		agent = swarm.RoleHITL
	}
	params := map[string]any{
		"swarmId": swarmID,
		"agent":   agent,
		"text":    text,
		"channel": channel,
	}
	if hostID, client, isRemote, err := s.cachedRemoteHost(swarmID); isRemote {
		if err != nil {
			return swarm.PostResult{}, err
		}
		var res swarm.PostResult
		if err := s.callHostFenced(hostID, client, swarmID, "swarm.post", params, &res); err != nil {
			return swarm.PostResult{}, redactFleetGitError(err, s.currentRedactor())
		}
		return res, nil
	}
	if hostID, client, ok, err := s.remoteHostForSwarm(s.serviceCtx(), swarmID); err != nil {
		return swarm.PostResult{}, err
	} else if ok {
		var res swarm.PostResult
		if err := s.callHostFenced(hostID, client, swarmID, "swarm.post", params, &res); err != nil {
			return swarm.PostResult{}, redactFleetGitError(err, s.currentRedactor())
		}
		return res, nil
	}
	if c := s.tryConnect(); c != nil {
		var res swarm.PostResult
		if err := s.callLocalFenced(c, swarmID, "swarm.post", params, &res); err != nil {
			return swarm.PostResult{}, err
		}
		return res, nil
	}
	if err := s.checkLocalLock(swarmID); err != nil {
		return swarm.PostResult{}, err
	}
	return swarm.NewStore(s.stateDir).PostMessage(swarmID, agent, text, channel)
}

// ReadBoard reads posts from a swarm's persistent board (remote host RPC, local RPC if live, else local store fallback).
func (s *SwarmService) ReadBoard(swarmID string, since, limit int, seqs []int) ([]swarm.BoardPost, error) {
	params := map[string]any{
		"swarmId": swarmID,
		"since":   since,
		"limit":   limit,
	}
	if len(seqs) > 0 {
		params["seqs"] = seqs
	}
	if _, client, isRemote, err := s.cachedRemoteHost(swarmID); isRemote {
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
		defer cancel()
		var posts []swarm.BoardPost
		if err := client.Call(ctx, "swarm.board", params, &posts); err != nil {
			return nil, redactFleetGitError(hostCallError(err, client), s.currentRedactor())
		}
		if posts == nil {
			posts = []swarm.BoardPost{}
		}
		return posts, nil
	}
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
		defer cancel()
		var posts []swarm.BoardPost
		if err := c.Call(ctx, "swarm.board", params, &posts); err == nil {
			s.recordSwarmHost(swarmID, localSwarmHostID)
			if posts == nil {
				posts = []swarm.BoardPost{}
			}
			return posts, nil
		}
	}
	posts, err := swarm.NewStore(s.stateDir).ReadBoard(swarmID, since, limit, seqs)
	if err == nil {
		s.recordSwarmHost(swarmID, localSwarmHostID)
		if posts == nil {
			posts = []swarm.BoardPost{}
		}
		return posts, nil
	}
	if s.SwarmHostID(swarmID) != localSwarmHostID {
		if _, client, _, ok := s.discoverRemoteSwarmHost(s.serviceCtx(), swarmID); ok {
			ctx, cancel := context.WithTimeout(s.serviceCtx(), swarmdRPCTimeout)
			defer cancel()
			var remotePosts []swarm.BoardPost
			if rErr := client.Call(ctx, "swarm.board", params, &remotePosts); rErr != nil {
				return nil, redactFleetGitError(hostCallError(rErr, client), s.currentRedactor())
			}
			if remotePosts == nil {
				remotePosts = []swarm.BoardPost{}
			}
			return remotePosts, nil
		}
	}
	return nil, err
}

// GetMemberLog returns recent activity entries for a swarm member from apex-swarmd.
// Flexibly normalizes both SwarmLogEntry and swarmd MemberLogEntry JSON shapes.
func (s *SwarmService) GetMemberLog(swarmID, memberName string) ([]SwarmLogEntry, error) {
	c := s.tryConnect()
	if c == nil {
		return []SwarmLogEntry{}, nil
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
	defer cancel()

	var rawEntries []json.RawMessage
	params := map[string]any{
		"swarmId": swarmID,
		"name":    memberName,
	}
	if err := c.Call(ctx, "swarm.member.log", params, &rawEntries); err != nil {
		return []SwarmLogEntry{}, err
	}
	out := make([]SwarmLogEntry, 0, len(rawEntries))
	for _, raw := range rawEntries {
		out = append(out, decodeMemberLogEntry(raw))
	}
	return out, nil
}

func decodeMemberLogEntry(raw json.RawMessage) SwarmLogEntry {
	var flex struct {
		StepIndex int      `json:"stepIndex"`
		Seq       int      `json:"seq"`
		Type      string   `json:"type"`
		Kind      string   `json:"kind"`
		Status    string   `json:"status"`
		CreatedAt string   `json:"createdAt"`
		Time      string   `json:"time"`
		Model     string   `json:"model"`
		Content   string   `json:"content"`
		Summary   string   `json:"summary"`
		Detail    string   `json:"detail"`
		ToolNames []string `json:"toolNames"`
		ToolName  string   `json:"toolName"`
	}
	if err := json.Unmarshal(raw, &flex); err != nil {
		return SwarmLogEntry{Type: "raw", Content: string(raw)}
	}
	entry := SwarmLogEntry{
		StepIndex: flex.StepIndex,
		Type:      flex.Type,
		Status:    flex.Status,
		CreatedAt: flex.CreatedAt,
		Model:     flex.Model,
		Content:   flex.Content,
		ToolNames: flex.ToolNames,
	}
	if entry.StepIndex == 0 && flex.Seq != 0 {
		entry.StepIndex = flex.Seq
	}
	if entry.Type == "" {
		entry.Type = flex.Kind
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = flex.Time
	}
	if entry.Content == "" {
		switch {
		case flex.Summary != "" && flex.Detail != "":
			entry.Content = flex.Summary + "\n" + flex.Detail
		case flex.Detail != "":
			entry.Content = flex.Detail
		default:
			entry.Content = flex.Summary
		}
	}
	if len(entry.ToolNames) == 0 && strings.TrimSpace(flex.ToolName) != "" {
		entry.ToolNames = []string{strings.TrimSpace(flex.ToolName)}
	}
	return entry
}

// ListHITL returns HITL inbox messages for a swarm (RPC if live, else local store fallback).
func (s *SwarmService) ListHITL(swarmID string, includeDelivered bool) ([]swarm.HITLMessage, error) {
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		defer cancel()
		var msgs []swarm.HITLMessage
		params := map[string]any{"swarmId": swarmID, "all": includeDelivered}
		if err := c.Call(ctx, "swarm.hitl", params, &msgs); err == nil {
			if msgs == nil {
				msgs = []swarm.HITLMessage{}
			}
			return msgs, nil
		}
	}
	msgs, err := swarm.NewStore(s.stateDir).ListHITL(swarmID, includeDelivered)
	if err != nil {
		return nil, err
	}
	if msgs == nil {
		msgs = []swarm.HITLMessage{}
	}
	return msgs, nil
}

// AckHITL marks HITL messages up to upToSeq as delivered.
func (s *SwarmService) AckHITL(swarmID string, upToSeq int) error {
	if c := s.tryConnect(); c != nil {
		return s.callLocalFenced(c, swarmID, "swarm.hitl.ack", map[string]any{"swarmId": swarmID, "upToSeq": upToSeq}, nil)
	}
	if err := s.checkLocalLock(swarmID); err != nil {
		return err
	}
	_, err := swarm.NewStore(s.stateDir).AckHITL(swarmID, upToSeq)
	return err
}

// GetWatchdogStatus returns live hardware watchdog telemetry (RPC if live, else direct probe fallback).
func (s *SwarmService) GetWatchdogStatus(repoPath string) (swarm.HardwareSnapshot, error) {
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		defer cancel()
		var snap swarm.HardwareSnapshot
		if err := c.Call(ctx, "watchdog.status", map[string]any{"repoPath": repoPath}, &snap); err == nil {
			return snap, nil
		}
	}
	return swarm.NewWatchdog(swarm.DefaultWatchdogPolicy()).Snapshot(repoPath), nil
}

// ListToolRequests returns persisted hardware tool requests for swarmID.
func (s *SwarmService) ListToolRequests(swarmID string) ([]swarm.HardwareToolRequest, error) {
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		defer cancel()
		var reqs []swarm.HardwareToolRequest
		if err := c.Call(ctx, "watchdog.tool.list", map[string]any{"swarmId": swarmID}, &reqs); err == nil {
			if reqs == nil {
				reqs = []swarm.HardwareToolRequest{}
			}
			return reqs, nil
		}
	}
	wdState, err := swarm.NewStore(s.stateDir).LoadWatchdogState(swarmID)
	if err != nil {
		return nil, err
	}
	if wdState.ToolRequests == nil {
		return []swarm.HardwareToolRequest{}, nil
	}
	return wdState.ToolRequests, nil
}

// ListArchivedSwarms returns concluded/archived swarms stored under <stateDir>/swarms-archive/.
func (s *SwarmService) ListArchivedSwarms() ([]swarm.SwarmSnapshot, error) {
	if c := s.tryConnect(); c != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
		defer cancel()
		var out []swarm.SwarmSnapshot
		if err := c.Call(ctx, "swarm.archived.list", nil, &out); err == nil {
			if out == nil {
				out = []swarm.SwarmSnapshot{}
			}
			s.tagLocal(out)
			return out, nil
		}
	}
	out, err := swarm.NewStore(s.stateDir).ListArchivedSwarms()
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []swarm.SwarmSnapshot{}
	}
	s.tagLocal(out)
	return out, nil
}

// ArchiveCheckpoint archives completed features, resolved merges, delivered HITL notices, and
// older board posts on a live swarm into <stateDir>/swarms-archive/<swarmId>/checkpoints/ to
// prevent context leak while keeping the swarm live.
func (s *SwarmService) ArchiveCheckpoint(swarmID string) (swarm.ArchiveCheckpoint, error) {
	if c := s.tryConnect(); c != nil {
		var resp struct {
			Archived   bool                    `json:"archived"`
			Checkpoint swarm.ArchiveCheckpoint `json:"checkpoint"`
		}
		params := map[string]any{"swarmId": swarmID, "force": true}
		if err := s.callLocalFenced(c, swarmID, "swarm.archive.checkpoint", params, &resp); err != nil {
			return swarm.ArchiveCheckpoint{}, err
		}
		return resp.Checkpoint, nil
	}
	if err := s.checkLocalLock(swarmID); err != nil {
		return swarm.ArchiveCheckpoint{}, err
	}
	st := swarm.NewStore(s.stateDir)
	cp, archived, err := st.ArchiveCompletedWork(swarmID, swarm.ArchiveCheckpointOpts{Force: true})
	if err != nil {
		return swarm.ArchiveCheckpoint{}, err
	}
	if archived && s.emitter != nil {
		if snap, sErr := st.LoadSwarm(swarmID); sErr == nil {
			s.tagSnapshot(&snap, localSwarmHostID)
			s.emitter.Emit(EventSwarmChanged, snap)
		}
	}
	return cp, nil
}

// ConcludeSwarm explicitly concludes a persistent swarm, archives its conversation out of active
// swarms into <stateDir>/swarms-archive/<swarmId>/, and notifies connected UIs to remove it.
func (s *SwarmService) ConcludeSwarm(swarmID, reflectionID string) (swarm.SwarmMeta, error) {
	params := map[string]any{"swarmId": swarmID, "reflectionId": strings.TrimSpace(reflectionID)}
	concludeRemote := func(hostID string, client *swarm.Client) (swarm.SwarmMeta, error) {
		var meta swarm.SwarmMeta
		if err := s.callHostFenced(hostID, client, swarmID, "swarm.conclude", params, &meta); err != nil {
			return swarm.SwarmMeta{}, redactFleetGitError(err, s.currentRedactor())
		}
		if s.locks != nil {
			s.forgetHostLock(hostID, swarmID)
		}
		s.forgetSwarmHost(swarmID, hostID)
		s.mu.Lock()
		delete(s.roots, swarmID)
		delete(s.deliveredHITL, swarmID)
		s.mu.Unlock()
		return meta, nil
	}
	if hostID, client, isRemote, err := s.cachedRemoteHost(swarmID); isRemote {
		if err != nil {
			return swarm.SwarmMeta{}, err
		}
		return concludeRemote(hostID, client)
	}
	if hostID, client, ok, err := s.remoteHostForSwarm(s.serviceCtx(), swarmID); err != nil {
		return swarm.SwarmMeta{}, err
	} else if ok {
		return concludeRemote(hostID, client)
	}
	if c := s.tryConnect(); c != nil {
		var meta swarm.SwarmMeta
		if err := s.callLocalFenced(c, swarmID, "swarm.conclude", params, &meta); err != nil {
			return swarm.SwarmMeta{}, err
		}
		if s.locks != nil {
			s.forgetHostLock(localSwarmHostID, swarmID)
		}
		s.forgetSwarmHost(swarmID, localSwarmHostID)
		s.mu.Lock()
		delete(s.roots, swarmID)
		delete(s.deliveredHITL, swarmID)
		s.mu.Unlock()
		return meta, nil
	}
	if err := s.checkLocalLock(swarmID); err != nil {
		return swarm.SwarmMeta{}, err
	}
	st := swarm.NewStore(s.stateDir)
	meta, err := st.ConcludeSwarm(swarmID, strings.TrimSpace(reflectionID))
	if err != nil {
		return swarm.SwarmMeta{}, err
	}
	s.forgetSwarmHost(swarmID, localSwarmHostID)
	s.mu.Lock()
	delete(s.roots, swarmID)
	delete(s.deliveredHITL, swarmID)
	s.mu.Unlock()
	if s.emitter != nil {
		if snap, sErr := st.LoadSwarm(swarmID); sErr == nil {
			s.tagSnapshot(&snap, localSwarmHostID)
			s.emitter.Emit(EventSwarmChanged, snap)
		}
	}
	return meta, nil
}

func (s *SwarmService) resolveReflectionsDir(repoPath string) string {
	trimmed := strings.TrimSpace(repoPath)
	if trimmed == "" {
		return filepath.Join(s.stateDir, "reflections")
	}
	root := trimmed
	if r, err := repo.Main(trimmed); err == nil && r != "" {
		root = r
	}
	return filepath.Join(layout.ForRepo(root).StateDir(root), "reflections")
}

// ListReflections lists stored reflections matching status and swarmID.
func (s *SwarmService) ListReflections(repoPath, status, swarmID string) ([]reflection.Reflection, error) {
	store := reflection.NewStore(s.resolveReflectionsDir(repoPath))
	items, err := store.List(reflection.Filter{
		Status:  strings.TrimSpace(status),
		SwarmID: strings.TrimSpace(swarmID),
	})
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []reflection.Reflection{}, nil
	}
	return items, nil
}

// GetReflectionStats returns pending/consumed reflection counts and breakdown for repoPath.
func (s *SwarmService) GetReflectionStats(repoPath string) (reflection.Stats, error) {
	return reflection.NewStore(s.resolveReflectionsDir(repoPath)).Stats()
}

// GetReflectionDigest builds a Markdown digest of reflections matching status and swarmID.
func (s *SwarmService) GetReflectionDigest(repoPath, status, swarmID string) (string, error) {
	return reflection.NewStore(s.resolveReflectionsDir(repoPath)).BuildDigest(reflection.Filter{
		Status:  strings.TrimSpace(status),
		SwarmID: strings.TrimSpace(swarmID),
	})
}

// ConsumeReflections marks the specified (or all pending) reflections as consumed.
func (s *SwarmService) ConsumeReflections(repoPath string, ids []string, all bool, cycleNote string) ([]reflection.Reflection, error) {
	store := reflection.NewStore(s.resolveReflectionsDir(repoPath))
	var (
		consumed []reflection.Reflection
		err      error
	)
	if all {
		consumed, err = store.ConsumeAll(cycleNote)
	} else {
		consumed, err = store.Consume(ids, cycleNote)
	}
	if err != nil {
		return nil, err
	}
	if consumed == nil {
		return []reflection.Reflection{}, nil
	}
	return consumed, nil
}

// findDaemonBinary searches standard locations for the apex-swarmd helper binary.
func findDaemonBinary() string {
	binName := "apex-swarmd"
	if runtime.GOOS == "windows" {
		binName = "apex-swarmd.exe"
	}
	isExecFile := func(p string) bool {
		if p == "" {
			return false
		}
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir()
	}

	if env := strings.TrimSpace(os.Getenv("APEX_SWARMD_BIN")); isExecFile(env) {
		return env
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		candidates := []string{
			filepath.Join(exeDir, "..", "Resources", "helpers", binName),
			filepath.Join(exeDir, "helpers", binName),
			filepath.Join(exeDir, binName),
		}
		for _, c := range candidates {
			if isExecFile(c) {
				return c
			}
		}
	}
	if rel := filepath.Join("bin", binName); isExecFile(rel) {
		if abs, err := filepath.Abs(rel); err == nil {
			return abs
		}
		return rel
	}
	if p, err := exec.LookPath(binName); err == nil && isExecFile(p) {
		return p
	}
	return ""
}
