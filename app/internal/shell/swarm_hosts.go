package shell

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"apex/internal/privatefs"
	"apex/internal/store"
	"apex/internal/swarm"
)

// localSwarmHostID names the implicit host backed by this machine's apex-swarmd.
const localSwarmHostID = "local"

const (
	localSwarmHostName = "Local"
	swarmHostsFile     = "swarm_hosts.json"
	swarmClientIDFile  = "swarm_client_id"
	swarmHostsVersion  = 1

	swarmHostProbeTimeout   = swarm.LiveHardwareProbeTimeout + 2*time.Second
	swarmHostConnectTimeout = 8 * time.Second
	swarmHostPowerTimeout   = 30 * time.Second
	swarmHostReleaseTimeout = 3 * time.Second
	swarmHostResyncDelay    = time.Second
	swarmHostHealthInterval = 15 * time.Second
	swarmStateLockTimeout   = 5 * time.Second
)

// SwarmHostProfile is a configured host as the frontend sees it. The bearer token is only ever on disk.
type SwarmHostProfile struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	URL             string `json:"url"`
	Mode            string `json:"mode"` // local | lan | tunnel
	DefaultRepoPath string `json:"defaultRepoPath,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	LastSeenAt      string `json:"lastSeenAt,omitempty"`
	HasToken        bool   `json:"hasToken,omitempty"`
}

// SwarmHostStatus is a host profile with its live connectivity.
type SwarmHostStatus struct {
	Profile    SwarmHostProfile `json:"profile"`
	Connected  bool             `json:"connected"`
	HostInfo   *swarm.HostInfo  `json:"hostInfo,omitempty"`
	SwarmCount int              `json:"swarmCount"`
	Error      string           `json:"error,omitempty"`
}

// AddSwarmHostRequest pairs a networked host by URL and bearer token.
type AddSwarmHostRequest struct {
	Name            string `json:"name"`
	URL             string `json:"url"`
	Token           string `json:"token"`
	Mode            string `json:"mode,omitempty"`
	DefaultRepoPath string `json:"defaultRepoPath,omitempty"`
}

// LocalPairingInfo is what another machine needs to attach to this one.
type LocalPairingInfo struct {
	Running      bool   `json:"running"`
	NetworkMode  string `json:"networkMode"`
	URL          string `json:"url"`
	AdvertiseURL string `json:"advertiseUrl,omitempty"`
	ListenAddr   string `json:"listenAddr,omitempty"`
	Token        string `json:"token"`
	HostName     string `json:"hostName,omitempty"`
	CommandHint  string `json:"commandHint,omitempty"`
}

type storedSwarmHost struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	URL             string `json:"url"`
	Token           string `json:"token"`
	Mode            string `json:"mode"`
	DefaultRepoPath string `json:"defaultRepoPath,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	LastSeenAt      string `json:"lastSeenAt,omitempty"`
}

type swarmHostsDocument struct {
	Fleet   FleetPreferences  `json:"fleet"`
	Version int               `json:"version"`
	Hosts   []storedSwarmHost `json:"hosts"`
}

// remoteSwarmHost is one configured host and its event loop. A changed profile gets a new value, so client, the stored
// token and cancel are immutable. Everything else is guarded by swarmHostSet.mu.
type remoteSwarmHost struct {
	id     string
	client *swarm.Client
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	stored    storedSwarmHost
	connected bool
	observed  bool
	lastErr   string
	info      *swarm.HostInfo
	releaseBy time.Time // set while the host is being removed
	retired   bool
}

func (h *remoteSwarmHost) profile() SwarmHostProfile {
	return SwarmHostProfile{
		ID: h.id, Name: h.stored.Name, URL: h.stored.URL, Mode: h.stored.Mode,
		DefaultRepoPath: h.stored.DefaultRepoPath, CreatedAt: h.stored.CreatedAt, LastSeenAt: h.stored.LastSeenAt,
		HasToken: h.stored.Token != "",
	}
}

func (h *remoteSwarmHost) status() SwarmHostStatus {
	st := SwarmHostStatus{Profile: h.profile(), Connected: h.connected, HostInfo: h.info, Error: h.lastErr}
	if h.info != nil {
		st.SwarmCount = h.info.SwarmCount
	}
	return st
}

type swarmHostSet struct {
	fleetSeen sync.Map   // host ID to last successful telemetry time
	admin     sync.Mutex // serializes add, remove and shutdown

	mu      sync.Mutex
	list    []*remoteSwarmHost
	loaded  bool
	loadErr error
	closed  bool
	local   struct {
		connected bool
		url       string
		lastErr   string
		info      *swarm.HostInfo
	}
	publishing bool
	dirty      bool
}

func (set *swarmHostSet) findLocked(hostID string) *remoteSwarmHost {
	for _, h := range set.list {
		if h.id == hostID {
			return h
		}
	}
	return nil
}

func randomSwarmID(prefix string, size int) string {
	buf := make([]byte, size)
	_, _ = rand.Read(buf)
	return prefix + hex.EncodeToString(buf)
}

// redactSwarmError drops the bearer token from an error, since a host or proxy can echo request headers in a response.
func redactSwarmError(err error, token string) error {
	if err == nil || token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return &redactedSwarmError{message: strings.ReplaceAll(err.Error(), token, "[redacted]"), cause: err}
}

// redactedSwarmError keeps the cause so callers can still classify the failure.
type redactedSwarmError struct {
	message string
	cause   error
}

func (e *redactedSwarmError) Error() string { return e.message }
func (e *redactedSwarmError) Unwrap() error { return e.cause }

func swarmRPCCode(err error) int {
	var rpcErr *swarm.RPCError
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return 0
}

const swarmLockedCode = -32001

type swarmConflictError struct {
	message string
	causes  []error
}

func (e *swarmConflictError) Error() string   { return e.message }
func (e *swarmConflictError) Unwrap() []error { return e.causes }

// swarmHostError converts the host's lock conflict RPC error (-32001) to one satisfying swarm.ErrSwarmLocked. Other
// errors are returned unchanged.
func swarmHostError(err error) error {
	var rpcErr *swarm.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != swarmLockedCode {
		return err
	}
	var current swarm.SwarmLock
	_ = json.Unmarshal(rpcErr.Data, &current)
	return &swarmConflictError{message: rpcErr.Message, causes: []error{&swarm.LockedError{Current: current}, rpcErr}}
}

func hostCallError(err error, client *swarm.Client) error {
	return redactSwarmError(swarmHostError(err), client.Info().Token)
}

func (s *SwarmService) emit(event string, data any) {
	if s.emitter != nil {
		s.emitter.Emit(event, data)
	}
}

func (s *SwarmService) sessionManager() *SessionManager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions
}

// goBG runs fn on a goroutine that ServiceShutdown waits for.
func (s *SwarmService) goBG(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

// --- Client identity ---

// writePrivateSwarmFile atomically replaces path with a 0600 file.
func writePrivateSwarmFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".swarm-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// Windows refuses to replace a file while another process has it open.
	for attempt := 0; ; attempt++ {
		if err = os.Rename(tmp.Name(), path); err == nil || attempt == 20 {
			return err
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func lockSwarmState(stateDir, name string) (*store.FileLock, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	return store.Lock(store.LockPath(stateDir, name), swarmStateLockTimeout)
}

func loadSwarmClientID(stateDir string) (string, error) {
	lock, err := lockSwarmState(stateDir, "swarm-client-id")
	if err != nil {
		return "", err
	}
	defer lock.Release()

	path := filepath.Join(stateDir, swarmClientIDFile)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if id := strings.TrimSpace(string(data)); strings.HasPrefix(id, "client-") && len(id) > len("client-") {
		return id, nil
	}
	id := randomSwarmID("client-", 16)
	if err := writePrivateSwarmFile(path, []byte(id+"\n")); err != nil {
		return "", err
	}
	return id, nil
}

// clientIdentity returns this frontend's stable lock owner id and label.
func (s *SwarmService) clientIdentity() (string, string, error) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if s.clientID == "" {
		id, err := loadSwarmClientID(s.stateDir)
		if err != nil {
			return "", "", fmt.Errorf("load swarm client id: %w", err)
		}
		s.clientID = id
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown host"
	}
	return s.clientID, "ApexCode on " + host, nil
}

// --- Registry ---

func readSwarmHosts(stateDir string) (swarmHostsDocument, error) {
	doc := swarmHostsDocument{Fleet: defaultFleetPreferences()}
	path := filepath.Join(stateDir, swarmHostsFile)
	data, err := privatefs.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		doc.Version = swarmHostsVersion
		return doc, nil
	}
	// A concurrent Windows replacement can briefly deny sharing. Only the
	// initial lookup can authorize creation of a new registry.
	for retry := 0; runtime.GOOS == "windows" && err != nil && retry < 7; retry++ {
		if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(15 * time.Millisecond)
		data, err = privatefs.ReadFile(path)
	}
	// Never return partial data or decoder errors: the file holds tokens.
	if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &doc) != nil || doc.Version != swarmHostsVersion {
		return swarmHostsDocument{}, errors.New("cannot read saved swarm hosts in swarm_hosts.json")
	}
	for _, h := range doc.Hosts {
		if endpoint, err := swarm.ResolveRemoteInfo(h.URL, h.Token); err != nil || endpoint.Token != h.Token ||
			strings.TrimSpace(h.ID) == "" || h.ID == localSwarmHostID {
			return swarmHostsDocument{}, errors.New("invalid host entry in swarm_hosts.json")
		}
	}
	return doc, nil
}

// updateSwarmHosts applies change to the registry on disk, keeping hosts other processes added. An unreadable registry
// is left untouched.
func (s *SwarmService) updateSwarmHosts(change func(*swarmHostsDocument) bool) error {
	// Only privatefs may create Windows parents. The lock lives outside state.
	if runtime.GOOS != "windows" {
		if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
			return errors.New("cannot prepare swarm host registry")
		}
	}
	lock, err := store.Lock(store.LockPath(s.stateDir, "swarm-hosts"), swarmStateLockTimeout)
	if err != nil {
		return errors.New("cannot lock swarm host registry")
	}
	defer lock.Release()
	doc, err := readSwarmHosts(s.stateDir)
	if err != nil {
		return err
	}
	if !change(&doc) {
		return nil
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return privatefs.WriteFileAtomicContext(s.sseCtx, filepath.Join(s.stateDir, swarmHostsFile), append(data, '\n'))
}

// loadSwarmHosts starts the saved hosts once. It is retried until the registry can be read.
func (s *SwarmService) loadSwarmHosts() error {
	set := &s.hosts
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.loaded || set.closed {
		return nil
	}
	doc, err := readSwarmHosts(s.stateDir)
	if set.loadErr = err; err != nil {
		return err
	}
	for _, stored := range doc.Hosts {
		info, err := swarm.ResolveRemoteInfo(stored.URL, stored.Token)
		if err != nil || set.findLocked(stored.ID) != nil {
			continue
		}
		set.list = append(set.list, s.startSwarmHost(stored, info, nil))
	}
	set.loaded = true
	return nil
}

func (s *SwarmService) startSwarmHost(stored storedSwarmHost, info swarm.DaemonInfo, hostInfo *swarm.HostInfo) *remoteSwarmHost {
	ctx, cancel := context.WithCancel(s.serviceCtx())
	h := &remoteSwarmHost{
		id: stored.ID, client: swarm.NewClient(info), ctx: ctx, cancel: cancel, done: make(chan struct{}), stored: stored,
		connected: hostInfo != nil, observed: hostInfo != nil, info: hostInfo,
	}
	go s.runSwarmHostLoop(ctx, h)
	return h
}

// remoteHost returns a configured host that is not being removed.
func (s *SwarmService) remoteHost(hostID string) (*remoteSwarmHost, error) {
	loadErr := s.loadSwarmHosts()
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	if h := s.hosts.findLocked(hostID); h != nil && h.releaseBy.IsZero() {
		return h, nil
	}
	if loadErr != nil {
		return nil, fmt.Errorf("unknown swarm host %q: %w", hostID, loadErr)
	}
	return nil, fmt.Errorf("unknown swarm host %q", hostID)
}

func (s *SwarmService) checkSwarmHost(hostID string) error {
	if hostID == localSwarmHostID {
		return nil
	}
	_, err := s.remoteHost(hostID)
	return err
}

func (s *SwarmService) swarmHostName(hostID string) string {
	if hostID == localSwarmHostID {
		return localSwarmHostName
	}
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	if h := s.hosts.findLocked(hostID); h != nil {
		return h.stored.Name
	}
	return ""
}

// hostClient returns the client and redacted profile of a host. For "local" it may launch apex-swarmd.
func (s *SwarmService) hostClient(hostID string) (*swarm.Client, SwarmHostProfile, error) {
	if hostID == localSwarmHostID {
		client, info, err := s.ensureClient()
		if err != nil {
			return nil, SwarmHostProfile{}, err
		}
		return client, SwarmHostProfile{ID: localSwarmHostID, Name: localSwarmHostName, Mode: "local", URL: info.URL}, nil
	}
	h, err := s.remoteHost(hostID)
	if err != nil {
		return nil, SwarmHostProfile{}, err
	}
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	return h.client, h.profile(), nil
}

// liveHostClient returns a host's current client without launching anything, or nil.
func (s *SwarmService) liveHostClient(hostID string) *swarm.Client {
	if hostID == localSwarmHostID {
		s.mu.RLock()
		client := s.client
		s.mu.RUnlock()
		return client
	}
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	if h := s.hosts.findLocked(hostID); h != nil {
		return h.client
	}
	return nil
}

// --- Host status ---

func (s *SwarmService) hostStatuses() []SwarmHostStatus {
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	return s.hostStatusesLocked()
}

func (s *SwarmService) hostStatusesLocked() []SwarmHostStatus {
	set := &s.hosts
	local := SwarmHostStatus{
		Profile:   SwarmHostProfile{ID: localSwarmHostID, Name: localSwarmHostName, Mode: "local", URL: set.local.url},
		Connected: set.local.connected, HostInfo: set.local.info, Error: set.local.lastErr,
	}
	if local.HostInfo != nil {
		local.SwarmCount = local.HostInfo.SwarmCount
	}
	if set.loadErr != nil {
		local.Error = strings.TrimPrefix(local.Error+"; saved hosts were not loaded: "+set.loadErr.Error(), "; ")
	}
	out := []SwarmHostStatus{local}
	for _, h := range set.list {
		out = append(out, h.status())
	}
	return out
}

// publishSwarmHosts emits the cached statuses. Concurrent calls coalesce so the last event is never stale.
func (s *SwarmService) publishSwarmHosts() {
	set := &s.hosts
	set.mu.Lock()
	defer set.mu.Unlock()
	set.dirty = true
	if set.publishing {
		return
	}
	set.publishing = true
	for set.dirty && !set.closed {
		set.dirty = false
		list := s.hostStatusesLocked()
		set.mu.Unlock()
		s.emit(EventSwarmHostsChanged, list)
		set.mu.Lock()
	}
	set.publishing = false
}

func (s *SwarmService) localHostConnected() bool {
	s.hosts.mu.Lock()
	defer s.hosts.mu.Unlock()
	return s.hosts.local.connected
}

func (s *SwarmService) pingHostInfo(ctx context.Context, client *swarm.Client) (swarm.HostInfo, error) {
	doc, _ := readSwarmHosts(s.stateDir)
	local, _ := swarm.ReadDaemonInfo(s.stateDir)
	return s.hostInfoRedactor(doc, client, local).pingInfo(ctx, client)
}

// refreshLocalHost records the local daemon's connectivity; a nil client means it is not running.
func (s *SwarmService) refreshLocalHost(client *swarm.Client) {
	var (
		info    swarm.HostInfo
		url     string
		lastErr = "apex-swarmd is not running"
	)
	if client != nil {
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostProbeTimeout)
		var err error
		info, err = s.pingHostInfo(ctx, client)
		cancel()
		url, lastErr = client.Info().URL, ""
		if err != nil {
			lastErr = err.Error()
		}
	}
	if s.sseCtx.Err() != nil {
		return
	}
	set := &s.hosts
	set.mu.Lock()
	// A client that answered ping is connected even if its metadata could not be read.
	connected := client != nil
	changed := connected != set.local.connected
	set.local.connected, set.local.lastErr, set.local.url, set.local.info = connected, lastErr, url, nil
	if lastErr == "" {
		set.local.info = &info
	}
	set.mu.Unlock()
	if changed {
		s.publishSwarmHosts()
	}
}

func (s *SwarmService) setRemoteHostState(h *remoteSwarmHost, info swarm.HostInfo, err error) {
	set := &s.hosts
	set.mu.Lock()
	if h.retired || s.sseCtx.Err() != nil {
		set.mu.Unlock()
		return
	}
	connected := err == nil
	changed := connected != h.connected || !h.observed
	h.connected, h.observed, h.lastErr, h.info = connected, true, "", nil
	seenAt := ""
	if connected {
		h.info = &info
		if changed {
			seenAt = time.Now().UTC().Format(time.RFC3339)
			h.stored.LastSeenAt = seenAt
		}
	} else {
		h.lastErr = err.Error()
	}
	set.mu.Unlock()
	if connected {
		s.recordHostOS(h.id, hostOSFromInfo(&info))
	}
	if seenAt != "" {
		// Best effort: the timestamp is informational.
		_ = s.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
			for i := range doc.Hosts {
				if doc.Hosts[i].ID == h.id {
					doc.Hosts[i].LastSeenAt = seenAt
					return true
				}
			}
			return false
		})
	}
	if changed {
		s.publishSwarmHosts()
	}
}

func (s *SwarmService) probeRemoteHost(ctx context.Context, h *remoteSwarmHost, timeout time.Duration) (swarm.HostInfo, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info, err := s.pingHostInfo(pctx, h.client)
	if ctx.Err() == nil {
		s.setRemoteHostState(h, info, err)
	}
	return info, err
}

// --- Event streams ---

func (s *SwarmService) runSwarmHostLoop(ctx context.Context, h *remoteSwarmHost) {
	defer close(h.done)
	backoff := swarmdSSEBaseBackoff
	lastID := ""
	for ctx.Err() == nil {
		if _, err := s.probeRemoteHost(ctx, h, swarmHostConnectTimeout); err == nil && ctx.Err() == nil {
			started := time.Now()
			s.streamSwarmEvents(ctx, h.id, h.client, &lastID, func(ev swarm.DaemonEvent) { s.handleHostEvent(h.id, ev) },
				swarmHostHealthInterval)
			if time.Since(started) > 2*time.Second {
				backoff = swarmdSSEBaseBackoff
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			backoff = nextBackoff(backoff, swarmdSSEMaxBackoff)
		}
	}
}

// streamSwarmEvents forwards one SSE connection until it ends. A positive health interval also drops a stream whose
// host stopped answering, which a half-open connection would otherwise hide.
func (s *SwarmService) streamSwarmEvents(ctx context.Context, hostID string, client *swarm.Client, lastID *string,
	handle func(swarm.DaemonEvent), health time.Duration) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.StreamEventsSince(sctx, *lastID, func(ev swarm.DaemonEvent) {
			if ev.ID != "" {
				*lastID = ev.ID
			}
			handle(ev)
		})
	}()

	// swarm.Client has no "subscribed" hook, and the daemon does not replay what it sent before it registered this
	// stream. Resync now, and again once the subscription must be in place.
	s.swarmHostReconnected(hostID)
	resync := time.NewTimer(swarmHostResyncDelay)
	defer resync.Stop()
	var tick <-chan time.Time
	if health > 0 {
		ticker := time.NewTicker(health)
		defer ticker.Stop()
		tick = ticker.C
	}
	misses := 0
	for {
		select {
		case <-done:
			return
		case <-resync.C:
			s.swarmHostReconnected(hostID)
		case <-tick:
			pctx, pcancel := context.WithTimeout(sctx, swarmHostProbeTimeout)
			err := client.Ping(pctx)
			pcancel()
			if err == nil {
				misses = 0
			} else if misses++; misses >= 2 {
				cancel()
			}
		}
	}
}

func (s *SwarmService) swarmHostReconnected(hostID string) {
	s.locks.pokeHost(hostID)
	if sessions := s.sessionManager(); sessions != nil {
		sessions.remoteHostConnected(hostID)
	}
	if hostID != localSwarmHostID {
		s.emit(EventSwarmHostHarness, SwarmHostHarnessEvent{HostID: hostID, Resync: true})
	}
}

// handleHostEvent applies the events common to local and remote hosts. It must not block on the network: the daemon
// drops messages for a slow subscriber.
func (s *SwarmService) handleHostEvent(hostID string, ev swarm.DaemonEvent) {
	switch ev.Type {
	case "swarm.updated":
		var snap swarm.SwarmSnapshot
		if json.Unmarshal(ev.Data, &snap) != nil {
			return
		}
		if snap.SwarmID != "" {
			if !snap.Live {
				s.forgetHostLock(hostID, snap.SwarmID)
				s.forgetSwarmHost(snap.SwarmID, hostID)
			} else {
				s.recordSwarmHost(snap.SwarmID, hostID)
				if hostID != localSwarmHostID && len(snap.RepoPaths) > 0 {
					s.recordSwarmRepos(snap.SwarmID, snap.RepoPaths)
				}
			}
		}
		s.tagSnapshot(&snap, hostID)
		s.emit(EventSwarmChanged, snap)
		s.notifyPower(hostID, snap.SwarmID, snap.PowerState)
	case "swarm.power":
		var meta swarm.SwarmMeta
		if json.Unmarshal(ev.Data, &meta) == nil {
			s.notifyPower(hostID, meta.SwarmID, meta.PowerState)
		}
	case "swarm.lock.changed":
		var change struct {
			SwarmID string           `json:"swarmId"`
			Lock    *swarm.SwarmLock `json:"lock"`
		}
		if json.Unmarshal(ev.Data, &change) == nil && change.SwarmID != "" {
			s.reconcileHostLock(hostID, change.SwarmID, change.Lock)
		}
	case "host_session.event":
		var msg struct {
			SwarmID string                 `json:"swarmId"`
			Event   swarm.HostSessionEvent `json:"event"`
		}
		if json.Unmarshal(ev.Data, &msg) != nil || msg.SwarmID == "" {
			return
		}
		if sessions := s.sessionManager(); sessions != nil {
			sessions.remoteSessionEvent(hostID, msg.SwarmID, msg.Event)
		}
	case "host_session.state":
		var snap swarm.HostSessionSnapshot
		if json.Unmarshal(ev.Data, &snap) != nil || snap.SwarmID == "" {
			return
		}
		if sessions := s.sessionManager(); sessions != nil {
			sessions.remoteSessionState(hostID, snap)
		}
	case swarm.EventHarnessLogin, swarm.EventHarnessChanged:
		s.handleHostHarnessEvent(hostID, ev)
	}
}

func (s *SwarmService) notifyPower(hostID, swarmID, powerState string) {
	if swarmID == "" || powerState == "" {
		return
	}
	if sessions := s.sessionManager(); sessions != nil {
		sessions.remotePowerChanged(hostID, swarmID, powerState)
	}
}

// tagSnapshot stamps the host a snapshot came from and puts our own lease in this machine's clock.
func (s *SwarmService) tagSnapshot(snap *swarm.SwarmSnapshot, hostID string) {
	snap.HostID, snap.HostName = hostID, s.swarmHostName(hostID)
	if hostID != localSwarmHostID {
		// Thread ids are per machine, so a remote root would match an unrelated local thread.
		snap.RootThreadID = ""
	}
	if snap.Lock == nil {
		return
	}
	if s.locks == nil {
		return
	}
	if held, ok := s.ownedHostLock(hostID, snap.SwarmID); ok && sameLease(held, *snap.Lock) {
		lock := *snap.Lock
		lock.HeartbeatAt, lock.ExpiresAt = held.HeartbeatAt, held.ExpiresAt
		snap.Lock = &lock
	}
}

// refreshSwarm fetches, tags and publishes one snapshot.
func (s *SwarmService) refreshSwarm(ctx context.Context, hostID, swarmID string) (swarm.SwarmSnapshot, error) {
	client := s.liveHostClient(hostID)
	if client == nil {
		return swarm.SwarmSnapshot{}, fmt.Errorf("swarm host %q is not connected", hostID)
	}
	rctx, cancel := context.WithTimeout(ctx, swarmHostProbeTimeout)
	defer cancel()
	var snap swarm.SwarmSnapshot
	if err := client.Call(rctx, "swarm.get", map[string]any{"swarmId": swarmID}, &snap); err != nil {
		return swarm.SwarmSnapshot{}, hostCallError(err, client)
	}
	s.tagSnapshot(&snap, hostID)
	s.emit(EventSwarmChanged, snap)
	s.notifyPower(hostID, snap.SwarmID, snap.PowerState)
	return snap, nil
}

// --- Lock keeper ---

type swarmLockKey struct{ hostID, swarmID string }

// heldSwarmLock is one tracked lease. lock carries heartbeatAt and expiresAt in this machine's clock.
type heldSwarmLock struct {
	ctx    context.Context
	cancel context.CancelFunc
	poke   chan struct{}

	lock    swarm.SwarmLock
	expires time.Time
	client  *swarm.Client
}

type swarmLockNotice struct {
	lock    *swarm.SwarmLock
	owned   bool
	pending bool
	running bool
}

type toldSwarmLock struct {
	sequence uint64
	lease    string
	token    int64
}

func swarmLease(lock *swarm.SwarmLock) string {
	if lock == nil {
		return ""
	}
	return fmt.Sprintf("%s/%d", lock.ClientID, lock.FencingToken)
}

type swarmLockKeeper struct {
	mu     sync.Mutex
	ttl    time.Duration // requested lease
	renew  time.Duration // zero renews every third of the lease
	now    func() time.Time
	closed bool
	// observe sees every change delivered to SessionManager. Tests set it.
	observe func(swarmLockKey, *swarm.SwarmLock, bool)

	held      map[swarmLockKey]*heldSwarmLock
	acquiring map[swarmLockKey]int    // acquire calls in flight
	seen      map[swarmLockKey]int64  // highest fencing token announced while acquiring
	releases  map[swarmLockKey]uint64 // bumped by release, so an older acquire cannot undo it
	removals  map[string]uint64       // bumped when a host is removed
	notices   map[swarmLockKey]*swarmLockNotice
	told      map[swarmLockKey]toldSwarmLock // the last notice queued per swarm
	sequence  uint64
	inflight  sync.WaitGroup
}

func newSwarmLockKeeper() *swarmLockKeeper {
	return &swarmLockKeeper{
		ttl: swarm.DefaultLockTTLSeconds * time.Second, now: time.Now,
		held: map[swarmLockKey]*heldSwarmLock{}, acquiring: map[swarmLockKey]int{}, seen: map[swarmLockKey]int64{},
		releases: map[swarmLockKey]uint64{}, removals: map[string]uint64{}, notices: map[swarmLockKey]*swarmLockNotice{},
		told: map[swarmLockKey]toldSwarmLock{},
	}
}

// sameLease compares a lock the host reported with ours. Hosts withhold lockId everywhere but acquire and heartbeat.
func sameLease(a, b swarm.SwarmLock) bool {
	return a.ClientID == b.ClientID && a.FencingToken == b.FencingToken
}

// conflictHolder is the holder a lock refusal names, or nil when it names none.
func conflictHolder(err error) *swarm.SwarmLock {
	var conflict *swarm.LockedError
	if !errors.As(swarmHostError(err), &conflict) || conflict.Current.ClientID == "" {
		return nil
	}
	current := conflict.Current
	return &current
}

func pokeHeldLock(held *heldSwarmLock) {
	select {
	case held.poke <- struct{}{}:
	default:
	}
}

// pokeHost renews a host's leases now, which finds any lost while its events were not arriving.
func (k *swarmLockKeeper) pokeHost(hostID string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for key, held := range k.held {
		if key.hostID == hostID {
			pokeHeldLock(held)
		}
	}
}

func (k *swarmLockKeeper) dropLocked(key swarmLockKey, held *heldSwarmLock) {
	delete(k.held, key)
	held.cancel()
}

// noticeLocked queues the lock SessionManager should show. drainLockNotice delivers it.
func (k *swarmLockKeeper) noticeLocked(key swarmLockKey, lock *swarm.SwarmLock, owned bool) {
	n := k.notices[key]
	if n == nil {
		n = &swarmLockNotice{}
		k.notices[key] = n
	}
	n.lock, n.owned, n.pending = nil, owned, true
	k.sequence++
	told := toldSwarmLock{sequence: k.sequence, lease: swarmLease(lock)}
	if lock != nil {
		cp := *lock
		n.lock, told.token = &cp, lock.FencingToken
	}
	k.told[key] = told
}

// overtakenLocked reports that SessionManager already heard of a lease newer than both the one we gave up and current,
// so a late reply about giving it up must not replace that.
func (k *swarmLockKeeper) overtakenLocked(key swarmLockKey, gaveUp int64, current *swarm.SwarmLock) bool {
	if current != nil {
		gaveUp = max(gaveUp, current.FencingToken)
	}
	return k.told[key].token > gaveUp
}

// drainLockNotice delivers queued changes one at a time, so a slow caller cannot apply an older state last.
func (s *SwarmService) drainLockNotice(key swarmLockKey) {
	k := s.locks
	k.mu.Lock()
	defer k.mu.Unlock()
	n := k.notices[key]
	if n == nil || n.running {
		return
	}
	n.running = true
	for n.pending && !k.closed {
		n.pending = false
		lock, owned, observe := n.lock, n.owned, k.observe
		k.mu.Unlock()
		if observe != nil {
			observe(key, lock, owned)
		}
		if sessions := s.sessionManager(); sessions != nil {
			sessions.remoteLockChanged(key.hostID, key.swarmID, lock, owned)
		}
		k.mu.Lock()
	}
	delete(k.notices, key)
}

// lockReadMark is taken before reading a host, so observeReadLock can tell that the reply is already outdated.
func (s *SwarmService) lockReadMark() uint64 {
	if s.locks == nil {
		return 0
	}
	s.locks.mu.Lock()
	defer s.locks.mu.Unlock()
	return s.locks.sequence
}

// observeReadLock passes a lock just read from its host to SessionManager. A lease expires without any event, so a
// read is the only way a thread learns that another client's lock is gone.
func (s *SwarmService) observeReadLock(hostID, swarmID string, lock *swarm.SwarmLock, mark uint64) {
	if s.locks == nil {
		return
	}
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	k.mu.Lock()
	told, known := k.told[key]
	// Our own leases are the heartbeat's business.
	stale := k.closed || k.held[key] != nil || k.acquiring[key] > 0 ||
		known && (told.sequence > mark || told.lease == swarmLease(lock))
	if !stale {
		k.noticeLocked(key, lock, false)
	}
	released := lock == nil && hostID == localSwarmHostID && (!known || told.sequence <= mark)
	k.mu.Unlock()
	if !stale {
		s.drainLockNotice(key)
	}
	// A lease that expired sends no event, so this may be the first sign that a refused ack can go through.
	if released {
		s.retryHITLAck(swarmID)
	}
}

func (s *SwarmService) observeReadLocks(hostID string, snaps []swarm.SwarmSnapshot, mark uint64) {
	for _, snap := range snaps {
		s.observeReadLock(hostID, snap.SwarmID, snap.Lock, mark)
	}
}

// ownedHostLock returns the tracked lock while its lease is unexpired.
func (s *SwarmService) ownedHostLock(hostID, swarmID string) (swarm.SwarmLock, bool) {
	k := s.locks
	k.mu.Lock()
	defer k.mu.Unlock()
	held := k.held[swarmLockKey{hostID, swarmID}]
	if held == nil || !k.now().Before(held.expires) {
		return swarm.SwarmLock{}, false
	}
	return held.lock, true
}

// localLease restates a lease from when the request left this machine, since host clocks differ.
func localLease(lock swarm.SwarmLock, sent time.Time) (swarm.SwarmLock, time.Time) {
	expires := sent.Add(time.Duration(lock.TTLSeconds) * time.Second)
	lock.HeartbeatAt = sent.UTC().Format(time.RFC3339Nano)
	lock.ExpiresAt = expires.UTC().Format(time.RFC3339Nano)
	return lock, expires
}

// hostLockStatus returns the holder of a swarm's lock, or fallback when the host cannot be asked. Client.GetLock is
// no use here: it rejects a lock whose id the host withheld.
func (s *SwarmService) hostLockStatus(client *swarm.Client, swarmID string, fallback *swarm.SwarmLock) *swarm.SwarmLock {
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostProbeTimeout)
	defer cancel()
	var lock *swarm.SwarmLock
	if err := client.Call(ctx, "swarm.lock.status", map[string]any{"swarmId": swarmID}, &lock); err != nil {
		return fallback
	}
	return lock
}

// publishLockLoss reports who holds a lock we no longer do. With lookup the host is asked, and current stands in if it
// cannot answer.
func (s *SwarmService) publishLockLoss(key swarmLockKey, client *swarm.Client, gaveUp int64, current *swarm.SwarmLock,
	lookup bool) {
	s.goBG(func() {
		if lookup {
			current = s.hostLockStatus(client, key.swarmID, current)
		}
		k := s.locks
		k.mu.Lock()
		if k.held[key] == nil && !k.overtakenLocked(key, gaveUp, current) {
			k.noticeLocked(key, current, false)
		}
		k.mu.Unlock()
		s.drainLockNotice(key)
		_, _ = s.refreshSwarm(s.sseCtx, key.hostID, key.swarmID)
	})
}

func (s *SwarmService) loseHostLock(key swarmLockKey, held *heldSwarmLock, current *swarm.SwarmLock, lookup bool) {
	k := s.locks
	k.mu.Lock()
	if k.held[key] != held {
		k.mu.Unlock()
		return
	}
	k.dropLocked(key, held)
	client, gaveUp := held.client, held.lock.FencingToken
	k.mu.Unlock()
	s.publishLockLoss(key, client, gaveUp, current, lookup)
}

// forgetHostLock drops the lease of a concluded swarm.
func (s *SwarmService) forgetHostLock(hostID, swarmID string) {
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	k.mu.Lock()
	if held := k.held[key]; held != nil {
		k.dropLocked(key, held)
		k.noticeLocked(key, nil, false)
	}
	k.mu.Unlock()
	s.drainLockNotice(key)
}

// hostLockRejected reports that the host refused lockID. If it is still the tracked lock, it is treated as lost.
func (s *SwarmService) hostLockRejected(hostID, swarmID, lockID string) {
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	k.mu.Lock()
	held := k.held[key]
	if held == nil || held.lock.LockID != lockID {
		k.mu.Unlock()
		return
	}
	k.dropLocked(key, held)
	client, lost := held.client, held.lock
	k.mu.Unlock()
	// Should the host not answer, the swarm still reads as locked rather than free.
	lost.LockID = ""
	s.publishLockLoss(key, client, lost.FencingToken, &lost, true)
}

// reconcileHostLock applies a swarm.lock.changed event, which can be late: only a higher fencing token proves a loss.
// Anything else that disagrees is settled by renewing now.
func (s *SwarmService) reconcileHostLock(hostID, swarmID string, lock *swarm.SwarmLock) {
	clientID, _, _ := s.clientIdentity()
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	lost := false
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return
	}
	acquiring := k.acquiring[key] > 0
	if acquiring && lock != nil {
		if lock.ClientID == clientID {
			k.mu.Unlock() // our own call reports it
			return
		}
		k.seen[key] = max(k.seen[key], lock.FencingToken)
	}
	switch held := k.held[key]; {
	case held == nil:
		if !acquiring || lock != nil {
			k.noticeLocked(key, lock, false)
		}
	case lock != nil && sameLease(*lock, held.lock):
		k.noticeLocked(key, &held.lock, true)
	case lock != nil && lock.FencingToken > held.lock.FencingToken:
		k.dropLocked(key, held)
		k.noticeLocked(key, lock, false)
		lost = true
	default:
		pokeHeldLock(held)
	}
	k.mu.Unlock()
	s.drainLockNotice(key)
	if hostID == localSwarmHostID && lock == nil {
		s.retryHITLAck(swarmID)
	}
	if lost {
		s.goBG(func() { _, _ = s.refreshSwarm(s.sseCtx, hostID, swarmID) })
	}
}

// acquireHostLock acquires or renews this frontend's lock, tracks it, and heartbeats it until it is released, lost or
// the service shuts down. A conflict satisfies errors.Is(err, swarm.ErrSwarmLocked).
func (s *SwarmService) acquireHostLock(ctx context.Context, hostID, swarmID string, force bool) (swarm.SwarmLock, error) {
	var none swarm.SwarmLock
	if strings.TrimSpace(swarmID) == "" {
		return none, errors.New("swarmId is required")
	}
	clientID, label, err := s.clientIdentity()
	if err != nil {
		return none, err
	}
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return none, errors.New("swarm service is shutting down")
	}
	released, removed := k.releases[key], k.removals[hostID]
	ttlSec := int((k.ttl + time.Second - 1) / time.Second)
	now := k.now
	k.acquiring[key]++
	k.inflight.Add(1)
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		if k.acquiring[key]--; k.acquiring[key] == 0 {
			delete(k.acquiring, key)
			delete(k.seen, key)
		}
		k.mu.Unlock()
		k.inflight.Done()
	}()
	// After the counters above, so a release or removal during the lookup is seen.
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return none, err
	}

	var lock swarm.SwarmLock
	var sent time.Time
	try := func(force bool) error {
		rctx, cancel := context.WithTimeout(ctx, swarmdRPCTimeout)
		defer cancel()
		sent = now()
		lock, err = client.AcquireLock(rctx, swarmID, clientID, label, "", ttlSec, force)
		return err
	}
	// A plain acquire renews a lease we already hold, keeping its id. Force only when the host refuses.
	if try(false) != nil && force && swarmRPCCode(err) != 0 {
		_ = try(true)
	}
	if err != nil {
		return none, s.acquireFailed(key, client, err)
	}

	k.mu.Lock()
	if k.closed || k.releases[key] != released || k.removals[hostID] != removed {
		k.mu.Unlock()
		rctx, cancel := context.WithTimeout(context.Background(), swarmHostReleaseTimeout)
		defer cancel()
		_ = client.ReleaseLock(rctx, swarmID, lock.LockID, clientID, false)
		return none, errors.New("swarm lock was released while it was being acquired")
	}
	held := k.held[key]
	if held != nil && held.lock.FencingToken > lock.FencingToken {
		newer := held.lock
		k.mu.Unlock()
		return newer, nil
	}
	if k.seen[key] > lock.FencingToken {
		k.mu.Unlock()
		return none, s.acquireSuperseded(key, client)
	}
	local, expires := localLease(lock, sent)
	var started *heldSwarmLock
	if held != nil && held.lock.LockID == lock.LockID {
		if expires.After(held.expires) {
			held.lock, held.expires = local, expires
		}
		held.client = client
		local = held.lock
	} else {
		if held != nil {
			k.dropLocked(key, held)
		}
		hctx, cancel := context.WithCancel(context.Background())
		started = &heldSwarmLock{ctx: hctx, cancel: cancel, poke: make(chan struct{}, 1),
			lock: local, expires: expires, client: client}
		k.held[key] = started
	}
	k.noticeLocked(key, &local, true)
	k.mu.Unlock()

	if started != nil {
		s.goBG(func() { s.heartbeatHostLock(key, started, clientID) })
	}
	s.drainLockNotice(key)
	if hostID == localSwarmHostID {
		s.retryHITLAck(swarmID)
	}
	s.goBG(func() { _, _ = s.refreshSwarm(s.sseCtx, hostID, swarmID) })
	return local, nil
}

// acquireSuperseded is the conflict for a grant that another client overtook before it reached us.
func (s *SwarmService) acquireSuperseded(key swarmLockKey, client *swarm.Client) error {
	current := s.hostLockStatus(client, key.swarmID, nil)
	conflict := &swarm.LockedError{}
	if current != nil {
		conflict.Current = *current
	}
	return conflict
}

func (s *SwarmService) acquireFailed(key swarmLockKey, client *swarm.Client, err error) error {
	failure := hostCallError(err, client)
	if swarmRPCCode(err) != swarmLockedCode {
		return failure
	}
	current := s.hostLockStatus(client, key.swarmID, conflictHolder(err))
	if current == nil {
		return failure
	}
	k := s.locks
	k.mu.Lock()
	held := k.held[key]
	if held == nil {
		k.noticeLocked(key, current, false)
	} else if !sameLease(held.lock, *current) {
		k.dropLocked(key, held)
		k.noticeLocked(key, current, false)
	}
	k.mu.Unlock()
	s.drainLockNotice(key)
	var conflict *swarm.LockedError
	if errors.As(failure, &conflict) {
		conflict.Current = *current
	}
	return failure
}

func (s *SwarmService) heartbeatHostLock(key swarmLockKey, held *heldSwarmLock, clientID string) {
	k := s.locks
	failed := false
	for {
		k.mu.Lock()
		if k.held[key] != held {
			k.mu.Unlock()
			return
		}
		wait := k.renew
		if wait <= 0 {
			wait = time.Duration(held.lock.TTLSeconds) * time.Second / 3
		}
		if failed {
			wait /= 4
		}
		wait = max(min(wait, held.expires.Sub(k.now())), time.Millisecond)
		k.mu.Unlock()

		select {
		case <-held.ctx.Done():
			return
		case <-held.poke:
		case <-time.After(wait):
		}

		k.mu.Lock()
		if k.held[key] != held {
			k.mu.Unlock()
			return
		}
		sent := k.now()
		remaining := held.expires.Sub(sent)
		lockID, ttlSec, client, lost := held.lock.LockID, held.lock.TTLSeconds, held.client, held.lock
		k.mu.Unlock()
		if remaining <= 0 {
			// Only the host can say the swarm is unlocked.
			lost.LockID = ""
			s.loseHostLock(key, held, &lost, false)
			return
		}
		if current := s.liveHostClient(key.hostID); current != nil {
			client = current
		}

		ctx, cancel := context.WithTimeout(held.ctx, min(remaining, swarmdRPCTimeout))
		renewed, err := client.HeartbeatLock(ctx, key.swarmID, lockID, clientID, ttlSec)
		cancel()
		if held.ctx.Err() != nil {
			return
		}
		if swarmRPCCode(err) == swarmLockedCode {
			s.loseHostLock(key, held, conflictHolder(err), true)
			return
		}
		if failed = err != nil; failed {
			continue
		}

		k.mu.Lock()
		// The reply may describe a lease that release, takeover or a new acquire has since replaced.
		if k.held[key] != held || renewed.LockID != held.lock.LockID || renewed.FencingToken < held.lock.FencingToken {
			k.mu.Unlock()
			continue
		}
		if local, expires := localLease(renewed, sent); expires.After(held.expires) {
			held.lock, held.expires = local, expires
		}
		held.client = client
		k.noticeLocked(key, &held.lock, true)
		k.mu.Unlock()
		s.drainLockNotice(key)
		_, _ = s.refreshSwarm(held.ctx, key.hostID, key.swarmID)
	}
}

// releaseHostLock stops the heartbeat, forgets the lock, then releases it on the host. Without a tracked lock it is a
// no-op.
func (s *SwarmService) releaseHostLock(ctx context.Context, hostID, swarmID string) error {
	key := swarmLockKey{hostID, swarmID}
	k := s.locks
	k.mu.Lock()
	k.releases[key]++
	held := k.held[key]
	if held == nil {
		k.mu.Unlock()
		return nil
	}
	k.dropLocked(key, held)
	client, last := held.client, held.lock
	k.mu.Unlock()
	lockID, gaveUp := last.LockID, last.FencingToken

	clientID, _, err := s.clientIdentity()
	if err != nil {
		return err
	}
	if current := s.liveHostClient(hostID); current != nil {
		client = current
	}
	rctx, cancel := context.WithTimeout(ctx, swarmHostReleaseTimeout)
	defer cancel()
	s.hosts.mu.Lock()
	if h := s.hosts.findLocked(hostID); h != nil && !h.releaseBy.IsZero() {
		var stop context.CancelFunc
		rctx, stop = context.WithDeadline(rctx, h.releaseBy)
		defer stop()
	}
	s.hosts.mu.Unlock()

	err = client.ReleaseLock(rctx, swarmID, lockID, clientID, false)
	var current *swarm.SwarmLock
	if swarmRPCCode(err) == swarmLockedCode {
		current, err = s.hostLockStatus(client, swarmID, conflictHolder(err)), nil
	} else if err != nil {
		// The release may not have reached the host, so the swarm still reads as locked.
		last.LockID = ""
		current = &last
	}
	k.mu.Lock()
	if k.held[key] == nil && !k.overtakenLocked(key, gaveUp, current) {
		k.noticeLocked(key, current, false)
	}
	k.mu.Unlock()
	s.drainLockNotice(key)
	return hostCallError(err, client)
}

// releaseHostLocks releases every tracked lock match accepts, all at once.
func (s *SwarmService) releaseHostLocks(ctx context.Context, match func(swarmLockKey) bool) {
	k := s.locks
	k.mu.Lock()
	var keys []swarmLockKey
	for key := range k.held {
		if match(key) {
			keys = append(keys, key)
		}
	}
	k.mu.Unlock()
	var wg sync.WaitGroup
	for _, key := range keys {
		wg.Go(func() { _ = s.releaseHostLock(ctx, key.hostID, key.swarmID) })
	}
	wg.Wait()
}

// closeHostLocks releases everything and waits, within ctx, for acquires in flight to undo themselves.
func (s *SwarmService) closeHostLocks(ctx context.Context) {
	k := s.locks
	k.mu.Lock()
	k.closed = true
	k.mu.Unlock()
	s.releaseHostLocks(ctx, func(swarmLockKey) bool { return true })
	done := make(chan struct{})
	go func() {
		k.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *SwarmService) stopSwarmHosts() {
	set := &s.hosts
	set.admin.Lock()
	defer set.admin.Unlock()
	set.mu.Lock()
	set.closed = true
	list := slices.Clone(set.list)
	for _, h := range list {
		h.retired = true
	}
	set.mu.Unlock()
	for _, h := range list {
		h.cancel()
		<-h.done
	}
}

// --- Frontend RPC ---

// ListHosts probes every host and returns its status. It never launches apex-swarmd.
func (s *SwarmService) ListHosts() []SwarmHostStatus {
	_ = s.loadSwarmHosts()
	s.hosts.mu.Lock()
	list := slices.Clone(s.hosts.list)
	s.hosts.mu.Unlock()

	var wg sync.WaitGroup
	wg.Go(func() { s.refreshLocalHost(s.tryConnect()) })
	for _, h := range list {
		wg.Go(func() { _, _ = s.probeRemoteHost(s.sseCtx, h, swarmHostProbeTimeout) })
	}
	wg.Wait()
	return s.hostStatuses()
}

func validateSwarmHost(req AddSwarmHostRequest) (storedSwarmHost, swarm.DaemonInfo, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return storedSwarmHost{}, swarm.DaemonInfo{}, errors.New("swarm host name is required")
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "lan"
	}
	if mode != "lan" && mode != "tunnel" {
		return storedSwarmHost{}, swarm.DaemonInfo{}, errors.New(`swarm host mode must be "lan" or "tunnel"`)
	}
	info, err := swarm.ResolveRemoteInfo(req.URL, req.Token)
	if err != nil {
		return storedSwarmHost{}, swarm.DaemonInfo{}, err
	}
	return storedSwarmHost{
		Name: name, URL: info.URL, Token: info.Token, Mode: mode,
		DefaultRepoPath: strings.TrimSpace(req.DefaultRepoPath),
	}, info, nil
}

// TestHost checks a host can be reached and authenticated without saving it.
func (s *SwarmService) TestHost(req AddSwarmHostRequest) (SwarmHostStatus, error) {
	stored, info, err := validateSwarmHost(req)
	if err != nil {
		return SwarmHostStatus{}, err
	}
	client := swarm.NewClient(info)
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostConnectTimeout)
	defer cancel()
	hostInfo, err := s.pingHostInfo(ctx, client)
	if err != nil {
		return SwarmHostStatus{}, err
	}
	var swarms []swarm.SwarmSnapshot
	if err := client.Call(ctx, "swarm.list", nil, &swarms); err != nil {
		return SwarmHostStatus{}, hostCallError(err, client)
	}
	return SwarmHostStatus{
		Profile: SwarmHostProfile{Name: stored.Name, URL: stored.URL, Mode: stored.Mode,
			DefaultRepoPath: stored.DefaultRepoPath, HasToken: true},
		Connected: true, HostInfo: &hostInfo, SwarmCount: len(swarms),
	}, nil
}

// AddHost pairs a reachable host. Adding a saved URL again updates that profile.
func (s *SwarmService) AddHost(req AddSwarmHostRequest) (SwarmHostStatus, error) {
	stored, info, err := validateSwarmHost(req)
	if err != nil {
		return SwarmHostStatus{}, err
	}
	client := swarm.NewClient(info)
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostConnectTimeout)
	hostInfo, err := s.pingHostInfo(ctx, client)
	cancel()
	if err != nil {
		return SwarmHostStatus{}, err
	}

	set := &s.hosts
	set.admin.Lock()
	defer set.admin.Unlock()
	if err := s.loadSwarmHosts(); err != nil {
		return SwarmHostStatus{}, err
	}
	if s.sseCtx.Err() != nil {
		return SwarmHostStatus{}, errors.New("swarm service is shutting down")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	err = s.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
		stored.LastSeenAt = now
		i := slices.IndexFunc(doc.Hosts, func(h storedSwarmHost) bool { return h.URL == stored.URL })
		if i < 0 {
			stored.ID, stored.CreatedAt = randomSwarmID("host-", 8), now
			doc.Hosts = append(doc.Hosts, stored)
			return true
		}
		stored.ID, stored.CreatedAt = doc.Hosts[i].ID, doc.Hosts[i].CreatedAt
		doc.Hosts[i] = stored
		return true
	})
	if err != nil {
		return SwarmHostStatus{}, err
	}

	set.mu.Lock()
	old := set.findLocked(stored.ID)
	if old != nil {
		old.retired = true
	}
	set.mu.Unlock()
	if old != nil {
		old.cancel()
		<-old.done
	}
	set.mu.Lock()
	h := s.startSwarmHost(stored, info, &hostInfo)
	if i := slices.Index(set.list, old); old != nil && i >= 0 {
		set.list[i] = h
	} else {
		set.list = append(set.list, h)
	}
	status := h.status()
	set.mu.Unlock()
	s.recordHostOS(h.id, hostOSFromInfo(&hostInfo))

	// Held leases move to the new client, which may carry a rotated token.
	k := s.locks
	k.mu.Lock()
	for key, held := range k.held {
		if key.hostID == h.id {
			held.client = h.client
			pokeHeldLock(held)
		}
	}
	k.mu.Unlock()
	s.publishSwarmHosts()
	return status, nil
}

// RemoveHost detaches its threads, releases its locks and forgets the host. Its swarms keep running.
func (s *SwarmService) RemoveHost(hostID string) error {
	if hostID == localSwarmHostID {
		return errors.New("the local swarm host cannot be removed")
	}
	set := &s.hosts
	set.admin.Lock()
	defer set.admin.Unlock()
	h, err := s.remoteHost(hostID)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(swarmHostReleaseTimeout)
	set.mu.Lock()
	h.releaseBy = deadline
	set.mu.Unlock()
	h.cancel()

	if sessions := s.sessionManager(); sessions != nil {
		sessions.detachRemoteHost(hostID)
	}
	k := s.locks
	k.mu.Lock()
	k.removals[hostID]++
	k.mu.Unlock()
	ctx, cancel := context.WithDeadline(s.sseCtx, deadline)
	s.releaseHostLocks(ctx, func(key swarmLockKey) bool { return key.hostID == hostID })
	cancel()

	set.mu.Lock()
	h.retired = true
	set.mu.Unlock()
	<-h.done
	err = s.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
		delete(doc.Fleet.Hosts, hostID)
		doc.Hosts = slices.DeleteFunc(doc.Hosts, func(stored storedSwarmHost) bool { return stored.ID == hostID })
		return true
	})
	set.mu.Lock()
	i := slices.Index(set.list, h)
	if err != nil {
		set.list[i] = s.startSwarmHost(h.stored, h.client.Info(), nil)
	} else {
		set.list = slices.Delete(set.list, i, i+1)
	}
	set.mu.Unlock()
	s.publishSwarmHosts()
	return err
}

// GetHostInfo returns a running host's metadata.
func (s *SwarmService) GetHostInfo(hostID string) (swarm.HostInfo, error) {
	if hostID == localSwarmHostID {
		client := s.tryConnect()
		if client == nil {
			return swarm.HostInfo{}, errors.New("apex-swarmd is not running")
		}
		ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostConnectTimeout)
		defer cancel()
		return s.pingHostInfo(ctx, client)
	}
	h, err := s.remoteHost(hostID)
	if err != nil {
		return swarm.HostInfo{}, err
	}
	return s.probeRemoteHost(s.sseCtx, h, swarmHostConnectTimeout)
}

// GetLocalPairingInfo returns what another machine needs to add this one, including the token.
func (s *SwarmService) GetLocalPairingInfo() (LocalPairingInfo, error) {
	const hint = "apex-swarmd --lan"
	info, err := swarm.ReadDaemonInfo(s.stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return LocalPairingInfo{NetworkMode: "local", CommandHint: hint}, nil
	}
	if err != nil {
		return LocalPairingInfo{}, err
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdPingTimeout)
	defer cancel()
	out := LocalPairingInfo{
		Running: swarm.NewClient(info).Ping(ctx) == nil, NetworkMode: info.NetworkMode, URL: info.URL,
		AdvertiseURL: info.AdvertiseURL, ListenAddr: info.ListenAddr, Token: info.Token, HostName: info.HostName,
	}
	if out.NetworkMode == "" {
		out.NetworkMode = "local"
	}
	if out.NetworkMode == "local" {
		out.CommandHint = hint
	}
	return out, nil
}

// ListHostSwarms lists one host's swarms. Only the local host falls back to the local store.
func (s *SwarmService) ListHostSwarms(hostID string) ([]swarm.SwarmSnapshot, error) {
	if hostID == localSwarmHostID {
		return s.ListSwarms()
	}
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmdRPCTimeout)
	defer cancel()
	var out []swarm.SwarmSnapshot
	mark := s.lockReadMark()
	if err := client.Call(ctx, "swarm.list", nil, &out); err != nil {
		return nil, hostCallError(err, client)
	}
	if out == nil {
		out = []swarm.SwarmSnapshot{}
	}
	for i := range out {
		s.tagSnapshot(&out[i], hostID)
		if out[i].Live && out[i].SwarmID != "" {
			s.recordSwarmHost(out[i].SwarmID, hostID)
			if len(out[i].RepoPaths) > 0 {
				s.recordSwarmRepos(out[i].SwarmID, out[i].RepoPaths)
			}
		}
	}
	s.observeReadLocks(hostID, out, mark)
	return out, nil
}

// CreateSwarmOnHost creates a swarm on the chosen host.
func (s *SwarmService) CreateSwarmOnHost(hostID string, req CreateSwarmRequest) (swarm.SwarmSnapshot, error) {
	if strings.TrimSpace(hostID) == "auto" || strings.TrimSpace(req.HostPolicy) == "auto" {
		return s.createSwarmAuto(s.serviceCtx(), req)
	}
	if hostID == localSwarmHostID {
		return s.CreateSwarm(req)
	}
	if p := strings.TrimSpace(req.HostPolicy); p != "" && p != localSwarmHostID {
		return swarm.SwarmSnapshot{}, errors.New(`hostPolicy must be "local" or "auto"`)
	}
	if strings.TrimSpace(req.Title) == "" {
		return swarm.SwarmSnapshot{}, errors.New("swarm title is required")
	}
	if req.SyncBranch {
		if err := swarm.ValidateFleetHostID(hostID); err != nil {
			return swarm.SwarmSnapshot{}, err
		}
		req.SwarmID = strings.TrimSpace(req.SwarmID)
		if req.SwarmID == "" {
			req.SwarmID = newAutoSwarmID()
		}
		if !swarm.IsSafeSwarmID(req.SwarmID) {
			return swarm.SwarmSnapshot{}, errors.New("invalid swarmId")
		}
	}
	client, host, err := s.hostClient(hostID)
	if err != nil {
		if req.SyncBranch {
			return swarm.SwarmSnapshot{}, errors.New("paired fleet host unavailable")
		}
		return swarm.SwarmSnapshot{}, err
	}
	var placement *swarm.SwarmPlacementInfo
	ctx := s.serviceCtx()
	if req.SyncBranch {
		var remotePath string
		placement, remotePath, err = s.pushBeforeCreate(client, host, req, swarm.GitRepoInfo{}, swarm.GitRepoInfo{})
		if err != nil {
			return swarm.SwarmSnapshot{}, err
		}
		req.RepoPaths = []string{remotePath}
		ctx, err = s.fleetPairContext(hostID, client)
		if err != nil {
			return swarm.SwarmSnapshot{}, err
		}
	}
	req.RootThreadID = "" // a thread of this machine
	ctx, cancel := context.WithTimeout(ctx, swarmHostPowerTimeout)
	defer cancel()
	var snap swarm.SwarmSnapshot
	if err := client.Call(ctx, "swarm.create", createSwarmParams(req), &snap); err != nil {
		if req.SyncBranch {
			return swarm.SwarmSnapshot{}, errFleetSyncCreate
		}
		return swarm.SwarmSnapshot{}, hostCallError(err, client)
	}
	if req.SyncBranch {
		snap, err = s.projectFleetSyncLaunch(snap, req, host, client)
		if err != nil {
			return swarm.SwarmSnapshot{}, err
		}
	} else if reqID := strings.TrimSpace(req.SwarmID); reqID != "" && snap.SwarmID != reqID {
		return swarm.SwarmSnapshot{}, errors.New("remote swarm host returned mismatched swarmId")
	}
	if snap.SwarmID != "" {
		s.recordSwarmHost(snap.SwarmID, hostID)
		if len(snap.RepoPaths) > 0 {
			s.recordSwarmRepos(snap.SwarmID, snap.RepoPaths)
		}
	}
	if placement != nil {
		snap.Placement = placement
	} else {
		s.tagSnapshot(&snap, hostID)
	}
	if snap.SwarmID != "" {
		s.emit(EventSwarmChanged, snap)
	}
	return snap, nil
}

// changeSwarmPower runs a lock-fenced host mutation, presenting our lock when we own it.
func (s *SwarmService) changeSwarmPower(hostID, swarmID string,
	change func(ctx context.Context, client *swarm.Client, lockID string) error) (swarm.SwarmSnapshot, error) {
	var none swarm.SwarmSnapshot
	if strings.TrimSpace(swarmID) == "" {
		return none, errors.New("swarmId is required")
	}
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return none, err
	}
	held, _ := s.ownedHostLock(hostID, swarmID)
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostPowerTimeout)
	defer cancel()
	err = change(ctx, client, held.LockID)
	if swarmRPCCode(err) == swarmLockedCode && held.LockID != "" {
		s.hostLockRejected(hostID, swarmID, held.LockID)
	}
	// Refresh even after an error: a wake can succeed and then fail to restart the session.
	snap, refreshErr := s.refreshSwarm(s.sseCtx, hostID, swarmID)
	if err != nil {
		return none, hostCallError(err, client)
	}
	return snap, refreshErr
}

// SleepSwarm suspends a swarm, keeping its state.
func (s *SwarmService) SleepSwarm(hostID, swarmID string) (swarm.SwarmSnapshot, error) {
	return s.changeSwarmPower(hostID, swarmID, func(ctx context.Context, c *swarm.Client, lockID string) error {
		_, err := c.SleepSwarm(ctx, swarmID, "manual", lockID)
		return err
	})
}

// WakeSwarm resumes a sleeping swarm and its host session.
func (s *SwarmService) WakeSwarm(hostID, swarmID string) (swarm.SwarmSnapshot, error) {
	return s.changeSwarmPower(hostID, swarmID, func(ctx context.Context, c *swarm.Client, lockID string) error {
		return c.Call(ctx, "swarm.wake",
			map[string]any{"swarmId": swarmID, "lockId": lockID, "startHostSession": true}, nil)
	})
}

// SetAutoSleep sets the idle timeout in seconds; zero turns it off.
func (s *SwarmService) SetAutoSleep(hostID, swarmID string, seconds int) (swarm.SwarmSnapshot, error) {
	if seconds < 0 {
		return swarm.SwarmSnapshot{}, errors.New("auto-sleep seconds must not be negative")
	}
	return s.changeSwarmPower(hostID, swarmID, func(ctx context.Context, c *swarm.Client, lockID string) error {
		return c.Call(ctx, "swarm.autosleep.set",
			map[string]any{"swarmId": swarmID, "lockId": lockID, "afterSec": seconds}, nil)
	})
}

// AcquireSwarmLock takes, renews or, with forceTakeover, seizes a swarm's attachment lock.
func (s *SwarmService) AcquireSwarmLock(hostID, swarmID string, forceTakeover bool) (swarm.SwarmLock, error) {
	return s.acquireHostLock(s.sseCtx, hostID, swarmID, forceTakeover)
}

// ReleaseSwarmLock gives up this frontend's lock.
func (s *SwarmService) ReleaseSwarmLock(hostID, swarmID string) error {
	if err := s.checkSwarmHost(hostID); err != nil {
		return err
	}
	return s.releaseHostLock(s.sseCtx, hostID, swarmID)
}

var errNoSessionManager = errors.New("no session manager is attached")

// AttachHostSession opens a thread on a host-owned swarm session.
func (s *SwarmService) AttachHostSession(req AttachHostSessionRequest) (SessionSnapshot, error) {
	sessions := s.sessionManager()
	if sessions == nil {
		return SessionSnapshot{}, errNoSessionManager
	}
	return sessions.AttachHostSession(req)
}

// DetachHostSession closes an attached thread, leaving the host session running.
func (s *SwarmService) DetachHostSession(threadID string) error {
	sessions := s.sessionManager()
	if sessions == nil {
		return errNoSessionManager
	}
	return sessions.DetachHostSession(threadID)
}
