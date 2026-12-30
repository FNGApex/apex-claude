package swarmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apex/internal/exit"
	"apex/internal/layout"
	"apex/internal/quota"
	"apex/internal/reflection"
	"apex/internal/repo"
	fslock "apex/internal/store"
	"apex/internal/swarm"
)

const (
	defaultVersion          = "0.1.0-dev"
	defaultListenAddr       = "127.0.0.1:0"
	defaultWatchdogInterval = 10 * time.Second
	sseKeepaliveInterval    = 25 * time.Second
	maxRPCRequestBytes      = 8 << 20  // 8 MiB
	maxRPCResponseBytes     = 16 << 20 // swarm.Client reads no more than this

	// sseClientBuffer covers several seconds of token streaming, at two events per token.
	sseClientBuffer = 4096

	// stateLockFile sits in the state directory itself, so every process that opens the directory contends for it,
	// whatever its temp directory is.
	stateLockFile    = "swarmd.lock"
	stateLockTimeout = 2 * time.Second // lets a restarted daemon follow one that is still closing

	defaultSwarmOrchName = "swarm-orch"
	defaultWatchdogName  = "hw-watchdog"
)

var (
	reflectionIDRe = regexp.MustCompile(`^\d{8}-\d{6}-\d{4,}$`)
	repoSlugRe     = regexp.MustCompile(`[^a-z0-9]+`)
)

// ErrStateDirInUse reports that another daemon owns the state directory.
var ErrStateDirInUse = errors.New("another apex-swarmd is running on this state directory")

// Config configures a Daemon instance.
type Config struct {
	StateDir                string
	ListenAddr              string
	AdvertiseURL            string
	NetworkMode             string
	AllowPublic             bool
	DefaultAutoSleep        time.Duration
	DefaultRepoPath         string
	ApprovedRepoPaths       []string // host-only bundle approvals, nil uses DefaultRepoPath
	HarnessesProvider       func() []map[string]any
	HarnessHost             HarnessHost // serves harness.*; nil if this daemon does not manage harnesses
	HostSessionFactory      HostSessionFactory
	Token                   string
	Version                 string
	WatchdogInterval        time.Duration
	WatchdogPolicy          swarm.WatchdogPolicy
	WatchdogOptions         []swarm.WatchdogOption
	SessionFactory          SessionFactory
	ReflectionStoreResolver func(repoPath string) *reflection.Store
}

type sseMessage struct {
	id   string
	typ  string
	data []byte
}

// Daemon is the standalone persistent cross-ACP Swarm host.
type Daemon struct {
	cfg          Config
	transfers    *repoTransfers
	store        *swarm.Store
	quota        *quota.Store
	watchdog     *swarm.Watchdog
	readyMu      sync.Mutex
	readyIDs     []string
	readyAfter   time.Time
	readyPending chan struct{}
	runner       *Runner
	hostSessions *HostSessionManager
	accounts     *accountUse
	stateLock    *fslock.FileLock // held from Start until the end of Close

	mutationsMu sync.Mutex
	mutations   map[string]*swarmMutations // only swarms with a mutation in progress

	tokenHash [32]byte
	startedAt string

	listener net.Listener
	server   *http.Server
	url      string

	prefMu    sync.RWMutex
	preferred map[string]string // swarmID -> preferredHarness

	wdMu     sync.Mutex
	swarmWDs map[string]*swarm.Watchdog

	sseMu       sync.Mutex
	sseClients  map[chan sseMessage]struct{}
	nextEventID atomic.Int64

	stopCh    chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	started   atomic.Bool
}

// New constructs a Daemon configured from cfg without starting the listener yet.
func New(cfg Config) (*Daemon, error) {
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("swarmd: StateDir is required")
	}
	cfg.StateDir = filepath.Clean(cfg.StateDir)
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = defaultListenAddr
	}
	if cfg.AdvertiseURL != "" {
		base, err := swarm.ValidateHostURL(cfg.AdvertiseURL)
		if err != nil {
			return nil, err
		}
		cfg.AdvertiseURL = base
	}
	if strings.TrimSpace(cfg.Token) == "" {
		cfg.Token = generateToken()
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = defaultVersion
	}
	if cfg.WatchdogInterval <= 0 {
		cfg.WatchdogInterval = defaultWatchdogInterval
	}
	if cfg.WatchdogPolicy == (swarm.WatchdogPolicy{}) {
		cfg.WatchdogPolicy = swarm.DefaultWatchdogPolicy()
	}

	st := swarm.NewStore(cfg.StateDir)
	qs := quota.NewStore(cfg.StateDir)

	wdOpts := make([]swarm.WatchdogOption, 0, len(cfg.WatchdogOptions)+1)
	wdOpts = append(wdOpts, swarm.WithStatePath(filepath.Join(cfg.StateDir, "watchdog.json")))
	wdOpts = append(wdOpts, cfg.WatchdogOptions...)
	wd := swarm.NewWatchdog(cfg.WatchdogPolicy, wdOpts...)

	accounts := newAccountUse(cfg.HarnessHost)
	switch f := cfg.SessionFactory.(type) {
	case ACPSessionFactory:
		f.accounts = accounts
		cfg.SessionFactory = f
	case *ACPSessionFactory:
		if f != nil {
			f.accounts = accounts
		}
	}

	transfers := newRepoTransfers(&cfg)
	d := &Daemon{
		cfg:        cfg,
		transfers:  transfers,
		accounts:   accounts,
		store:      st,
		quota:      qs,
		watchdog:   wd,
		tokenHash:  sha256.Sum256([]byte(cfg.Token)),
		mutations:  make(map[string]*swarmMutations),
		preferred:  make(map[string]string),
		swarmWDs:   make(map[string]*swarm.Watchdog),
		sseClients: make(map[chan sseMessage]struct{}),
		stopCh:     make(chan struct{}),
	}

	d.runner = NewRunner(
		st,
		qs,
		wd,
		cfg.SessionFactory,
		d.MCPURL,
		d.emitSwarmUpdated,
	)
	d.runner.onQuotaChanged = func() {
		d.broadcast("quota.updated", d.quota.Snapshot())
	}
	d.hostSessions = NewHostSessionManager(d, cfg.HostSessionFactory)
	qs.OnChange(func(snap quota.UsageSnapshot) {
		d.broadcast("quota.updated", snap)
	})

	return d, nil
}

// Start binds the HTTP listener, starts the background Hardware Watchdog ticker,
// and begins serving /rpc, /events, and /mcp. It returns ErrStateDirInUse while another daemon owns the state directory.
func (d *Daemon) Start(_ context.Context) error {
	if !d.started.CompareAndSwap(false, true) {
		return errors.New("swarmd: already started")
	}
	serving := false
	defer func() {
		if !serving {
			d.stateLock.Release()
			d.stateLock = nil
			d.started.Store(false)
		}
	}()
	var err error
	if d.stateLock, err = lockStateDir(d.cfg.StateDir); err != nil {
		return err
	}
	// Migrate any legacy concluded swarms left in <stateDir>/swarms/ into <stateDir>/swarms-archive/.
	_, _ = d.store.ArchiveStaleConcluded()
	// No member runs yet, so anything still marked working or waking is left over from the previous daemon.
	swarms, err := d.store.ListSwarms()
	if err != nil {
		return err
	}
	for _, sw := range swarms {
		if err := d.store.NormalizeAfterRestart(sw.SwarmID); err != nil {
			log.Printf("apex-swarmd: swarm %s: repair after restart: %v", sw.SwarmID, err)
		}
	}
	// Bind wildcards in their requested address family. In particular, a
	// tcp listener on 0.0.0.0 may otherwise report a dual-stack [::] address.
	network := "tcp"
	switch host, _, _ := net.SplitHostPort(d.cfg.ListenAddr); host {
	case "", "0.0.0.0":
		network = "tcp4"
	case "::":
		network = "tcp6"
	}
	ln, err := net.Listen(network, d.cfg.ListenAddr)
	if err != nil {
		return err
	}
	addr := ln.Addr().(*net.TCPAddr)
	port := strconv.Itoa(addr.Port)
	local := net.JoinHostPort("127.0.0.1", port)
	listeners := []net.Listener{ln}
	// An explicit interface (or IPv6-only wildcard) doesn't cover IPv4
	// loopback. Serve local ACP clients on the same port in that case.
	if addr.IP.Equal(net.IPv6loopback) {
		local = addr.String()
	} else if !addr.IP.Equal(net.IPv4zero) && !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		loop, err := net.Listen("tcp4", local)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("swarmd: bind local MCP listener: %w", err)
		}
		listeners = append(listeners, loop)
	}
	d.listener = ln
	d.url = "http://" + local
	if d.cfg.NetworkMode == "" {
		d.cfg.NetworkMode = "local"
		if !addr.IP.IsLoopback() {
			d.cfg.NetworkMode = "lan"
		}
	}
	if d.cfg.AdvertiseURL == "" && !addr.IP.IsLoopback() {
		if !addr.IP.IsUnspecified() {
			d.cfg.AdvertiseURL = "http://" + addr.String()
		} else if addr.IP.To4() != nil {
			if ip := swarm.DetectLANIPv4(); ip != "" {
				d.cfg.AdvertiseURL = "http://" + net.JoinHostPort(ip, port)
			}
		}
	}
	d.startedAt = time.Now().UTC().Format(time.RFC3339)

	if d.cfg.HarnessHost != nil {
		d.cfg.HarnessHost.Start(d.broadcast)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", d.handleRPC)
	mux.HandleFunc("/events", d.handleEvents)
	mux.HandleFunc("/mcp", d.handleMCP)

	d.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	for _, listener := range listeners {
		d.wg.Go(func() { _ = d.server.Serve(listener) })
	}

	d.wg.Add(1)
	go d.runWatchdogLoop()

	serving = true
	return nil
}

func lockStateDir(dir string) (*fslock.FileLock, error) {
	fl, err := fslock.Lock(filepath.Join(dir, stateLockFile), stateLockTimeout)
	var pathErr *os.PathError
	switch {
	case err == nil:
		return fl, nil
	case errors.As(err, &pathErr): // the file could not be opened, so nobody else needs to hold it
		return nil, fmt.Errorf("swarmd: lock state directory: %w", err)
	default:
		return nil, fmt.Errorf("%w: %s", ErrStateDirInUse, dir)
	}
}

// Info returns the DaemonInfo suitable for writing to <stateDir>/swarmd.json.
func (d *Daemon) Info() swarm.DaemonInfo {
	host, _ := os.Hostname()
	listen := d.cfg.ListenAddr
	if d.listener != nil {
		listen = d.listener.Addr().String()
	}
	return swarm.DaemonInfo{
		HostName:     host,
		ListenAddr:   listen,
		NetworkMode:  d.cfg.NetworkMode,
		AdvertiseURL: d.cfg.AdvertiseURL,
		Capabilities: []string{"host-acp", "locks", "sleep-wake", "lan"},
		PID:          os.Getpid(),
		URL:          d.url,
		Token:        d.cfg.Token,
		Version:      d.cfg.Version,
		StartedAt:    d.startedAt,
	}
}

// URL returns the daemon base HTTP URL.
func (d *Daemon) URL() string { return d.url }

// MCPURL returns the full Streamable HTTP MCP endpoint URL.
func (d *Daemon) MCPURL() string {
	if d.url == "" {
		return ""
	}
	return d.url + "/mcp"
}

// Store returns the underlying swarm.Store.
func (d *Daemon) Store() *swarm.Store { return d.store }

// Quota returns the underlying quota.Store.
func (d *Daemon) Quota() *quota.Store { return d.quota }

// Watchdog returns the global host Hardware Watchdog.
func (d *Daemon) Watchdog() *swarm.Watchdog { return d.watchdog }

// Runner returns the active member Runner (e.g. for tests inspecting member tokens).
func (d *Daemon) Runner() *Runner { return d.runner }

// Close gracefully stops the watchdog loop, closes SSE streams, shuts down the HTTP
// server, and stops all active ACP child sessions. Giving up the state directory comes last.
func (d *Daemon) Close() error {
	var err error
	d.closeOnce.Do(func() {
		if d.cfg.HarnessHost != nil {
			d.cfg.HarnessHost.Close() // while clients can still see how their sign-ins end
		}
		close(d.stopCh)

		d.sseMu.Lock()
		for ch := range d.sseClients {
			close(ch)
			delete(d.sseClients, ch)
		}
		d.sseMu.Unlock()

		if d.server != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = d.server.Shutdown(shutCtx)
			cancel()
		}
		d.wg.Wait()
		d.hostSessions.Close()
		d.runner.StopAll()
		d.stateLock.Release()
	})
	return err
}

// List may probe account logins. Serve immutable IDs from the last completed
// refresh and allow only one background check even during a burst of pings.
func (d *Daemon) refreshHarnesses() chan struct{} {
	host := d.cfg.HarnessHost
	d.readyMu.Lock()
	defer d.readyMu.Unlock()
	if d.readyPending == nil && time.Now().After(d.readyAfter) {
		d.readyPending = make(chan struct{})
		go func() {
			var ids []string
			for _, h := range host.List().Harnesses {
				if !h.Installed {
					continue
				}
				for _, a := range h.Accounts {
					if a.AuthStatus == "ready" || a.HasAPIKey {
						ids = append(ids, h.ID)
						break
					}
				}
			}
			d.readyMu.Lock()
			d.readyIDs = ids
			d.readyAfter = time.Now().Add(30 * time.Second)
			close(d.readyPending)
			d.readyPending = nil
			d.readyMu.Unlock()
		}()
	}
	if d.readyAfter.IsZero() {
		return d.readyPending
	}
	return nil
}

func (d *Daemon) readyHarnesses() []string {
	if d.cfg.HarnessHost == nil {
		return nil
	}
	if cold := d.refreshHarnesses(); cold != nil {
		select {
		case <-cold:
		case <-time.After(50 * time.Millisecond):
		}
	}
	d.readyMu.Lock()
	defer d.readyMu.Unlock()
	return append([]string(nil), d.readyIDs...)
}

func (d *Daemon) runWatchdogLoop() {
	defer d.wg.Done()
	// Emit an initial persisted snapshot promptly.
	d.tickWatchdog()

	ticker := time.NewTicker(d.cfg.WatchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.tickWatchdog()
		}
	}
}

func (d *Daemon) tickWatchdog() {
	snap, err := d.watchdog.PersistSnapshot("")
	if err != nil {
		snap = d.watchdog.Snapshot("")
	}
	if swarms, lErr := d.store.ListSwarms(); lErr == nil {
		for _, sw := range swarms {
			if !sw.Live {
				continue
			}
			repoPath := ""
			if len(sw.RepoPaths) > 0 {
				repoPath = sw.RepoPaths[0]
			}
			_, _ = d.watchdogFor(sw.SwarmID).PersistSnapshot(repoPath)
			if sw.WorkingCount == 0 && !hasActiveFeatures(sw.Features) {
				if d.idleForSleep(sw) {
					d.autoSleep(sw.SwarmID)
					continue
				}
				d.maybeAutoArchiveWave(sw)
			}
		}
	}
	d.broadcast("watchdog.updated", snap)
}

// Permission replies and cancellation can unblock a pending start. Lease changes
// exclude both kinds of mutation, always taking operation first so a queued
// takeover cannot block the permission reply needed to finish startup.
type swarmMutations struct {
	merge     sync.Mutex
	operation sync.Mutex
	control   sync.Mutex
	users     int // guarded by Daemon.mutationsMu
}

// mutationsFor returns the swarm's mutexes. They stay registered until every user has called release, so concurrent
// callers always share them and concluded swarms leave nothing behind.
func (d *Daemon) mutationsFor(id string) (mu *swarmMutations, release func()) {
	// Account for case-insensitive swarm directories on Windows.
	key := strings.ToLower(strings.TrimRight(id, "."))
	d.mutationsMu.Lock()
	defer d.mutationsMu.Unlock()
	mu = d.mutations[key]
	if mu == nil {
		mu = new(swarmMutations)
		d.mutations[key] = mu
	}
	mu.users++
	return mu, func() {
		d.mutationsMu.Lock()
		defer d.mutationsMu.Unlock()
		if mu.users--; mu.users == 0 {
			delete(d.mutations, key)
		}
	}
}

func (d *Daemon) idleForSleep(sw swarm.SwarmSnapshot) bool {
	// With an unreadable lock nobody knows whether a client is attached.
	if !sw.Live || sw.LockError != "" || sw.PowerState != swarm.PowerStateAwake || sw.WorkingCount != 0 || hasActiveFeatures(sw.Features) {
		return false
	}
	last, err := time.Parse(time.RFC3339Nano, sw.LastActivityAt)
	if err != nil {
		return false
	}
	idle := time.Since(last)
	if sw.AutoSleepAfterSec > 0 {
		return idle/time.Second >= time.Duration(sw.AutoSleepAfterSec)
	}
	timeout := d.inheritedAutoSleep(sw.SwarmID)
	return timeout > 0 && idle >= timeout
}

// swarm.json omits zero, so an explicit Off needs a durable distinction
// from an unset timeout. Positive values always take precedence.
func (d *Daemon) autoSleepOffPath(id string) string {
	return filepath.Join(d.store.SwarmDir(id), "autosleep.off")
}

func (d *Daemon) inheritedAutoSleep(id string) time.Duration {
	if d.cfg.DefaultAutoSleep > 0 {
		if _, err := os.Stat(d.autoSleepOffPath(id)); errors.Is(err, os.ErrNotExist) {
			return d.cfg.DefaultAutoSleep
		}
	}
	return 0
}

// The wire format uses whole seconds. Round up for display while preserving
// the configured duration (including sub-second values) in the watchdog.
func (d *Daemon) autoSleepSeconds(id string, seconds int) int {
	if seconds > 0 {
		return seconds
	}
	if timeout := d.inheritedAutoSleep(id); timeout > 0 {
		return int(1 + (timeout-1)/time.Second)
	}
	return 0
}

func (d *Daemon) setAutoSleep(id string, seconds int) (swarm.SwarmMeta, error) {
	if seconds != 0 {
		return d.store.SetAutoSleep(id, seconds)
	}
	// The caller has validated the swarm and holds its mutation mutex.
	// Create the marker before clearing a positive timeout so readers
	// never see an inherited default between the two writes.
	path := d.autoSleepOffPath(id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return d.store.SetAutoSleep(id, 0)
	}
	if err != nil {
		return swarm.SwarmMeta{}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return swarm.SwarmMeta{}, err
	}
	meta, err := d.store.SetAutoSleep(id, 0)
	if err != nil {
		_ = os.Remove(path)
	}
	return meta, err
}

// clientSnapshot prepares a snapshot for any reader outside the daemon: clients, events and member agents.
func (d *Daemon) clientSnapshot(sw swarm.SwarmSnapshot) swarm.SwarmSnapshot {
	if sw.Live {
		sw.AutoSleepAfterSec = d.autoSleepSeconds(sw.SwarmID, sw.AutoSleepAfterSec)
	}
	sw.Lock = sw.Lock.Redacted()
	return sw
}

func (d *Daemon) autoSleep(id string) {
	// An intervening request may have made the watchdog snapshot stale.
	mu, release := d.mutationsFor(id)
	defer release()
	if !mu.operation.TryLock() {
		return
	}
	defer mu.operation.Unlock()
	sw, err := d.store.LoadSwarm(id)
	if err == nil && d.idleForSleep(sw) && !d.runner.SwarmBusy(id) && !d.hostSessions.Busy(id) {
		_, _ = d.sleepSwarmInternal(id, "idle auto-sleep")
	}
}

func (d *Daemon) watchdogFor(swarmID string) *swarm.Watchdog {
	swarmID = strings.TrimSpace(swarmID)
	if swarmID == "" {
		return d.watchdog
	}
	d.wdMu.Lock()
	defer d.wdMu.Unlock()
	if wd, ok := d.swarmWDs[swarmID]; ok {
		return wd
	}
	opts := make([]swarm.WatchdogOption, 0, len(d.cfg.WatchdogOptions)+1)
	opts = append(opts, swarm.WithStore(d.store, swarmID))
	opts = append(opts, d.cfg.WatchdogOptions...)
	wd := swarm.NewWatchdog(d.watchdog.Policy(), opts...)
	d.swarmWDs[swarmID] = wd
	return wd
}

func (d *Daemon) reflectionStore(repoPath string) *reflection.Store {
	if d.cfg.ReflectionStoreResolver != nil {
		return d.cfg.ReflectionStoreResolver(repoPath)
	}
	p := strings.TrimSpace(repoPath)
	if p != "" {
		root := p
		if mainRoot, err := repo.Main(p); err == nil && mainRoot != "" {
			root = mainRoot
		}
		if lay, _, _, err := layout.ForRepoChecked(root); err == nil {
			return reflection.NewStore(filepath.Join(lay.StateDir(root), "reflections"))
		}
	}
	return reflection.NewStore(filepath.Join(d.cfg.StateDir, "reflections"))
}

func (d *Daemon) getPreferredHarness(swarmID string) string {
	d.prefMu.RLock()
	defer d.prefMu.RUnlock()
	return d.preferred[swarmID]
}

func (d *Daemon) setPreferredHarness(swarmID, harness string) {
	harness = strings.TrimSpace(harness)
	if harness == "" {
		return
	}
	d.prefMu.Lock()
	d.preferred[swarmID] = harness
	d.prefMu.Unlock()
}

// evictSwarm drops the in-memory settings of a concluded swarm.
func (d *Daemon) evictSwarm(swarmID string) {
	d.prefMu.Lock()
	delete(d.preferred, swarmID)
	d.prefMu.Unlock()
	d.wdMu.Lock()
	delete(d.swarmWDs, swarmID)
	d.wdMu.Unlock()
}

func (d *Daemon) authorizeDaemon(r *http.Request) bool {
	raw, ok := parseBearerToken(r.Header.Get("Authorization"))
	if !ok || raw == "" {
		return false
	}
	got := sha256.Sum256([]byte(raw))
	return subtle.ConstantTimeCompare(got[:], d.tokenHash[:]) == 1
}

// --- SSE Hub ---

func (d *Daemon) broadcast(evType string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	msg := sseMessage{
		id:   strconv.FormatInt(d.nextEventID.Add(1), 10),
		typ:  evType,
		data: data,
	}
	d.sseMu.Lock()
	for ch := range d.sseClients {
		select {
		case ch <- msg:
		default:
			// Never block on a slow client, and never skip an event silently: handleEvents sends what is
			// buffered, then a resync event, and ends the stream.
			delete(d.sseClients, ch)
			close(ch)
		}
	}
	d.sseMu.Unlock()
}

func (d *Daemon) emitSwarmUpdated(swarmID string) {
	snap, err := d.store.LoadSwarm(swarmID)
	if err != nil {
		return
	}
	d.broadcast("swarm.updated", d.clientSnapshot(snap))
}

func (d *Daemon) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !d.cfg.AllowPublic && !swarm.IsPrivateRemoteAddr(r.RemoteAddr) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden peer"})
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !d.authorizeDaemon(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan sseMessage, sseClientBuffer)
	d.sseMu.Lock()
	select {
	case <-d.stopCh:
		d.sseMu.Unlock()
		return
	default:
		d.sseClients[ch] = struct{}{}
	}
	d.sseMu.Unlock()

	defer func() {
		d.sseMu.Lock()
		delete(d.sseClients, ch)
		d.sseMu.Unlock()
	}()

	// resync tells the client to fetch the current state because it missed events. It has no id: it is not part of the
	// event sequence.
	resync := func(reason string) {
		fmt.Fprintf(w, "event: resync\ndata: {\"reason\":%q}\n\n", reason)
		flusher.Flush()
	}
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()
	if r.Header.Get("Last-Event-ID") != "" {
		resync("reconnect") // there is no replay
	}

	send := func(msg sseMessage) {
		fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", msg.id, msg.typ, msg.data)
		flusher.Flush()
	}

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-d.stopCh:
			// What was sent before the stop, such as the end of a sign-in.
			for {
				select {
				case msg, open := <-ch:
					if !open {
						return
					}
					send(msg)
				default:
					return
				}
			}
		case msg, open := <-ch:
			if !open {
				select {
				case <-d.stopCh:
				default:
					resync("overflow")
				}
				return
			}
			send(msg)
		case <-keepalive.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// --- JSON-RPC 2.0 Handler ---

type daemonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type daemonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type daemonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *daemonRPCError `json:"error,omitempty"`
}

func (d *Daemon) handleRPC(w http.ResponseWriter, r *http.Request) {
	if !d.cfg.AllowPublic && !swarm.IsPrivateRemoteAddr(r.RemoteAddr) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden peer"})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeHTTPJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !d.authorizeDaemon(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRPCRequestBytes))
	if err != nil {
		writeHTTPJSON(w, http.StatusBadRequest, daemonRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &daemonRPCError{Code: -32700, Message: "read body: " + err.Error()},
		})
		return
	}
	var req daemonRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeHTTPJSON(w, http.StatusOK, daemonRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &daemonRPCError{Code: -32700, Message: "invalid JSON: " + err.Error()},
		})
		return
	}
	id := normalizeRPCID(req.ID)
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeHTTPJSON(w, http.StatusOK, daemonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &daemonRPCError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"},
		})
		return
	}

	res, rpcErr := d.dispatchRPC(r.Context(), req.Method, req.Params)
	resp := daemonRPCResponse{JSONRPC: "2.0", ID: id}
	if rpcErr != nil {
		resp.Error = rpcErr
	} else {
		resp.Result = res
	}
	body, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(body) > maxRPCResponseBytes {
		writeHTTPJSON(w, http.StatusOK, daemonRPCResponse{JSONRPC: "2.0", ID: id, Error: &daemonRPCError{
			Code: -32000, Message: fmt.Sprintf("%s: result of %d bytes exceeds the limit of %d", req.Method, len(body), maxRPCResponseBytes),
		}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (d *Daemon) dispatchRPC(ctx context.Context, method string, rawParams json.RawMessage) (any, *daemonRPCError) {
	return d.dispatch(ctx, method, rawParams, false)
}

// dispatchHITL is only for the loopback MCP handler after it authenticates a
// host HITL token and injects its swarm ID. An attachment is a client lease,
// so the host can continue operating while an attached client holds it.
func (d *Daemon) dispatchHITL(ctx context.Context, method string, raw json.RawMessage) (any, *daemonRPCError) {
	switch method {
	case "swarm.request", "swarm.post", "swarm.sleep", "swarm.wake", "swarm.conclude",
		"swarm.get", "swarm.board", "quota.status", "quota.select":
		return d.dispatch(ctx, method, raw, true)
	default:
		return nil, &daemonRPCError{Code: -32601, Message: "method not available to HITL"}
	}
}

func appErr(err error) *daemonRPCError {
	if err == nil {
		return nil
	}
	if errors.Is(err, swarm.ErrSwarmLocked) {
		out := &daemonRPCError{Code: -32001, Message: err.Error()}
		var conflict *swarm.LockedError
		if errors.As(err, &conflict) {
			l := conflict.Current
			out.Data = map[string]any{
				"swarmId": l.SwarmID, "clientId": l.ClientID,
				"clientLabel": l.ClientLabel, "expiresAt": l.ExpiresAt,
			}
		}
		return out
	}
	out := &daemonRPCError{Code: -32000, Message: err.Error()}
	if errors.Is(err, exit.NotFound) {
		out.Data = map[string]string{"class": exit.NotFound.Error()} // the CLI maps it to its exit code
	}
	return out
}

func (d *Daemon) dispatch(ctx context.Context, method string, rawParams json.RawMessage, trustedHITL bool) (any, *daemonRPCError) {
	if strings.HasPrefix(method, "harness.") {
		return d.harnessRPC(method, rawParams)
	}
	unmarshalParams := func(dst any) *daemonRPCError {
		trimmed := bytes.TrimSpace(rawParams)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			return nil
		}
		if err := json.Unmarshal(trimmed, dst); err != nil {
			return &daemonRPCError{Code: -32602, Message: "invalid params: " + err.Error()}
		}
		return nil
	}
	// Keep validation and all effects in the same critical section as
	// takeover, renewal and release, even across calls into the runner.
	var target struct {
		SwarmID string `json:"swarmId"`
		LockID  string `json:"lockId"`
	}
	var lockID *string // nil denotes an internal host operation
	var current swarm.SwarmSnapshot
	switch method {
	case "swarm.lock.acquire", "swarm.lock.heartbeat", "swarm.lock.release",
		"swarm.request", "swarm.post", "swarm.sleep", "swarm.wake", "swarm.autosleep.set",
		"swarm.conclude", "swarm.archive.checkpoint", "swarm.hitl.ack",
		"swarm.member.add", "swarm.member.retire", "swarm.feature.complete",
		"swarm.merge.submit", "swarm.merge.hold", "swarm.merge.verdict", "watchdog.tool.request", "watchdog.tool.decide",
		"host.session.start", "host.session.prompt", "host.session.cancel",
		"host.session.permission", "host.session.config", "host.session.stop":
		if err := unmarshalParams(&target); err != nil {
			return nil, err
		}
		if target.SwarmID == "" && strings.HasPrefix(method, "watchdog.tool.") {
			break // Global watchdog requests have no attachment.
		}
		if !swarm.IsSafeSwarmID(target.SwarmID) {
			return nil, &daemonRPCError{Code: -32602, Message: "invalid swarmId"}
		}
		mu, release := d.mutationsFor(target.SwarmID)
		defer release()
		leaseRPC := strings.HasPrefix(method, "swarm.lock.")
		// A heartbeat only extends its own lease, which the store does atomically. It must not wait for a slow
		// operation, or the holder would lose the lease while that runs.
		heartbeat := method == "swarm.lock.heartbeat"
		control := method == "host.session.permission" || method == "host.session.cancel"
		if !control && !heartbeat {
			mu.operation.Lock()
			defer mu.operation.Unlock()
		}
		if control || leaseRPC && !heartbeat {
			mu.control.Lock()
			defer mu.control.Unlock()
		}
		if err := ctx.Err(); err != nil {
			return nil, appErr(err)
		}
		// A filesystem alias can select the right files but the wrong
		// in-memory runtimes and tokens. Require their exact persisted key.
		// The lock RPCs read only swarm.json, so they can repair a swarm whose other files are damaged.
		meta, err := d.store.LoadSwarmMeta(target.SwarmID)
		if err != nil {
			return nil, appErr(err)
		}
		if meta.SwarmID != target.SwarmID {
			return nil, &daemonRPCError{Code: -32602, Message: "noncanonical swarmId"}
		}
		if !leaseRPC {
			if current, err = d.store.LoadSwarm(target.SwarmID); err != nil {
				return nil, appErr(err)
			}
		}
		if !trustedHITL && !leaseRPC {
			lockID = &target.LockID
			if err := d.store.ValidateLock(target.SwarmID, *lockID); err != nil {
				return nil, appErr(err)
			}
		}
	}

	switch method {
	case "repo.info", "repo.bundle.push", "repo.bundle.fetch":
		if trustedHITL {
			return nil, &daemonRPCError{Code: -32601, Message: "method not available to HITL"}
		}
		return d.repoRPC(ctx, method, rawParams)

	case "host.info":
		swarms, err := d.store.ListSwarms()
		if err != nil {
			return nil, appErr(err)
		}
		info := d.Info()
		hardware, wd := d.watchdog.HostTelemetry(d.cfg.DefaultRepoPath)
		hardware.ReadyHarnesses = d.readyHarnesses()
		return swarm.HostInfo{
			PID: info.PID, Version: info.Version, HostName: info.HostName,
			OS: runtime.GOOS, Arch: runtime.GOARCH, StartedAt: info.StartedAt,
			URL: info.URL, AdvertiseURL: info.AdvertiseURL, ListenAddr: info.ListenAddr,
			NetworkMode: info.NetworkMode, Capabilities: info.Capabilities,
			DefaultRepoPath: d.cfg.DefaultRepoPath, SwarmCount: len(swarms), Watchdog: &wd, Hardware: &hardware,
		}, nil

	case "host.harnesses":
		if d.cfg.HarnessesProvider != nil {
			if harnesses := d.cfg.HarnessesProvider(); harnesses != nil {
				return harnesses, nil
			}
		}
		return []map[string]any{}, nil

	case "host.session.start", "host.session.snapshot", "host.session.prompt", "host.session.cancel",
		"host.session.permission", "host.session.config", "host.session.stop":
		if method == "host.session.prompt" || method == "host.session.start" {
			if needsWake(current) {
				// The manager owns session resume and the wakeTriggered result.
				if _, err := d.wakeSwarm(current.SwarmID, lockID, false); err != nil {
					return nil, appErr(err)
				}
			}
		}
		result, err := d.hostSessions.RPC(ctx, method, rawParams)
		if snap, ok := result.(swarm.HostSessionSnapshot); ok {
			snap.Lock = snap.Lock.Redacted()
			result = snap
		}
		return result, appErr(err)

	case "swarm.lock.status":
		if err := unmarshalParams(&target); err != nil {
			return nil, err
		}
		l, err := d.store.GetLock(target.SwarmID)
		return l.Redacted(), appErr(err)

	case "swarm.lock.acquire", "swarm.lock.heartbeat", "swarm.lock.release":
		var p struct {
			ClientID    string `json:"clientId"`
			ClientLabel string `json:"clientLabel"`
			SessionID   string `json:"sessionId"`
			TTLSeconds  *int   `json:"ttlSeconds"`
			TTLSec      int    `json:"ttlSec"`
			Force       bool   `json:"force"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if p.TTLSeconds != nil {
			p.TTLSec = *p.TTLSeconds
		}
		id := target.SwarmID
		if method == "swarm.lock.heartbeat" {
			l, err := d.store.HeartbeatLock(id, target.LockID, p.ClientID, p.TTLSec)
			return l, appErr(err)
		}
		var lock *swarm.SwarmLock
		if method == "swarm.lock.acquire" {
			l, err := d.store.AcquireLockWithID(id, target.LockID, p.ClientID, p.ClientLabel, p.SessionID, p.TTLSec, p.Force)
			if err != nil {
				return nil, appErr(err)
			}
			lock = &l
		} else if err := d.store.ReleaseLock(id, target.LockID, p.ClientID, p.Force); err != nil {
			return nil, appErr(err)
		}
		d.broadcast("swarm.lock.changed", map[string]any{"swarmId": id, "lock": lock.Redacted()})
		d.emitSwarmUpdated(id)
		if lock != nil {
			return *lock, nil
		}
		return map[string]bool{"ok": true}, nil

	case "swarm.sleep", "swarm.wake", "swarm.autosleep.set":
		var p struct {
			Reason           string `json:"reason"`
			StartHostSession bool   `json:"startHostSession"`
			AfterSec         *int   `json:"afterSec"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		id := target.SwarmID
		switch method {
		case "swarm.sleep":
			meta, err := d.sleepSwarm(id, p.Reason, lockID)
			return meta, appErr(err)
		case "swarm.wake":
			meta, err := d.wakeSwarm(id, lockID, p.StartHostSession || d.hostSessions.ShouldResume(id))
			return meta, appErr(err)
		default:
			if p.AfterSec == nil {
				return nil, &daemonRPCError{Code: -32602, Message: "afterSec is required"}
			}
			meta, err := d.setAutoSleep(id, *p.AfterSec)
			if err == nil {
				d.emitSwarmUpdated(id)
			}
			return meta, appErr(err)
		}

	case "ping":
		return map[string]any{
			"ok":      true,
			"version": d.cfg.Version,
			"pid":     os.Getpid(),
		}, nil

	case "swarm.list":
		swarms, err := d.store.ListSwarms()
		if err != nil {
			return nil, appErr(err)
		}
		for i := range swarms {
			swarms[i] = d.clientSnapshot(swarms[i])
		}
		return swarms, nil

	case "swarm.archived.list":
		archived, err := d.store.ListArchivedSwarms()
		if err != nil {
			return nil, appErr(err)
		}
		return archived, nil

	case "swarm.archive.checkpoint":
		var p struct {
			SwarmID              string `json:"swarmId"`
			MaxPosts             int    `json:"maxPosts,omitempty"`
			RetainPosts          int    `json:"retainPosts,omitempty"`
			MaxCompletedFeatures int    `json:"maxCompletedFeatures,omitempty"`
			Force                *bool  `json:"force,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		force := true
		if p.Force != nil {
			force = *p.Force
		}
		cp, archived, err := d.archiveWaveCheckpoint(p.SwarmID, swarm.ArchiveCheckpointOpts{
			MaxPosts:             p.MaxPosts,
			RetainPosts:          p.RetainPosts,
			MaxCompletedFeatures: p.MaxCompletedFeatures,
			Force:                force,
		})
		if err != nil {
			return nil, appErr(err)
		}
		return map[string]any{
			"archived":   archived,
			"checkpoint": cp,
		}, nil

	case "swarm.get":
		var p struct {
			SwarmID string `json:"swarmId"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		snap, err := d.store.LoadSwarm(p.SwarmID)
		if err != nil {
			return nil, appErr(err)
		}
		return d.clientSnapshot(snap), nil

	case "swarm.create":
		var p struct {
			SwarmID          string   `json:"swarmId,omitempty"`
			Title            string   `json:"title"`
			RootThreadID     string   `json:"rootThreadId,omitempty"`
			RepoPaths        []string `json:"repoPaths,omitempty"`
			PreferredHarness string   `json:"preferredHarness,omitempty"`
			AutoStart        *bool    `json:"autoStart,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		meta, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{
			SwarmID:      p.SwarmID,
			Title:        p.Title,
			RootThreadID: p.RootThreadID,
			RepoPaths:    p.RepoPaths,
		})
		if err != nil {
			return nil, appErr(err)
		}
		if p.PreferredHarness != "" {
			d.setPreferredHarness(meta.SwarmID, p.PreferredHarness)
		}
		autoStart := true
		if p.AutoStart != nil {
			autoStart = *p.AutoStart
		}
		if autoStart {
			if err := d.ensureCoreMembers(meta.SwarmID, meta.RepoPaths, p.PreferredHarness); err != nil {
				return nil, appErr(err)
			}
		}
		snap, err := d.store.LoadSwarm(meta.SwarmID)
		if err != nil {
			return nil, appErr(err)
		}
		snap = d.clientSnapshot(snap)
		d.broadcast("swarm.updated", snap)
		return snap, nil

	case "swarm.request":
		var p struct {
			SwarmID          string `json:"swarmId"`
			Prompt           string `json:"prompt"`
			Title            string `json:"title,omitempty"`
			RepoPath         string `json:"repoPath,omitempty"`
			Tier             string `json:"tier,omitempty"`
			PreferredHarness string `json:"preferredHarness,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p.Prompt) == "" {
			return nil, &daemonRPCError{Code: -32602, Message: "prompt is required"}
		}
		snap := current
		if needsWake(snap) {
			if _, err := d.wakeSwarm(p.SwarmID, lockID, d.hostSessions.ShouldResume(p.SwarmID)); err != nil {
				return nil, appErr(err)
			}
		}
		repoPath := strings.TrimSpace(p.RepoPath)
		if repoPath == "" && len(snap.RepoPaths) > 0 {
			repoPath = snap.RepoPaths[0]
		}
		pref := strings.TrimSpace(p.PreferredHarness)
		if pref == "" {
			pref = d.getPreferredHarness(p.SwarmID)
		} else {
			d.setPreferredHarness(p.SwarmID, pref)
		}
		repos := snap.RepoPaths
		if repoPath != "" {
			repos = append([]string{repoPath}, repos...)
		}
		if err := d.ensureCoreMembers(p.SwarmID, repos, pref); err != nil {
			return nil, appErr(err)
		}
		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = deriveFeatureTitle(p.Prompt)
		}
		ft, err := d.store.CreateFeature(p.SwarmID, swarm.CreateFeatureOpts{
			Title:    title,
			Prompt:   p.Prompt,
			RepoPath: repoPath,
		})
		if err != nil {
			return nil, appErr(err)
		}
		postRes, err := d.store.PostMessage(p.SwarmID, swarm.RoleHITL, p.Prompt, "requests")
		if err != nil {
			return nil, appErr(err)
		}
		_ = d.store.TouchSwarmActivity(p.SwarmID)
		d.broadcast("swarm.board", postRes)
		d.emitSwarmUpdated(p.SwarmID)

		// Wake HA swarm-orchestrator with structured feature request metadata.
		soName := d.findRoleMember(p.SwarmID, swarm.RoleSwarmOrchestrator, "")
		if soName == "" {
			soName = defaultSwarmOrchName
		}
		wakePrompt := fmt.Sprintf("New HITL feature request %s (%s)\nBranch: %s\nRepo: %s\nTier: %s\nPreferred harness: %s\n\n%s",
			ft.ID, ft.Title, ft.Branch, ft.RepoPath, defaultIfEmpty(p.Tier, "standard"), pref, p.Prompt)
		d.runner.WakeAsync(p.SwarmID, soName, wakePrompt)

		return ft, nil

	case "swarm.post":
		var p struct {
			SwarmID string `json:"swarmId"`
			Agent   string `json:"agent,omitempty"`
			Text    string `json:"text"`
			Channel string `json:"channel,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		agent := strings.TrimSpace(p.Agent)
		if agent == "" {
			agent = swarm.RoleHITL
		}
		res, err := d.postAndWake(p.SwarmID, agent, p.Text, p.Channel)
		if err != nil {
			return nil, appErr(err)
		}
		return res, nil

	case "swarm.board":
		var p struct {
			SwarmID string `json:"swarmId"`
			Since   int    `json:"since,omitempty"`
			Limit   int    `json:"limit,omitempty"`
			Seqs    []int  `json:"seqs,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		posts, err := d.store.ReadBoard(p.SwarmID, p.Since, p.Limit, p.Seqs)
		if err != nil {
			return nil, appErr(err)
		}
		return posts, nil

	case "swarm.hitl":
		var p struct {
			SwarmID string `json:"swarmId"`
			All     bool   `json:"all,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		msgs, err := d.store.ListHITL(p.SwarmID, p.All)
		if err != nil {
			return nil, appErr(err)
		}
		return msgs, nil

	case "swarm.hitl.ack":
		var p struct {
			SwarmID string `json:"swarmId"`
			UpToSeq int    `json:"upToSeq"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if _, err := d.store.AckHITL(p.SwarmID, p.UpToSeq); err != nil {
			return nil, appErr(err)
		}
		d.emitSwarmUpdated(p.SwarmID)
		return map[string]any{"ok": true}, nil

	case "swarm.member.add":
		var p struct {
			SwarmID   string `json:"swarmId"`
			Name      string `json:"name"`
			Role      string `json:"role"`
			Brief     string `json:"brief"`
			Harness   string `json:"harness,omitempty"`
			AccountID string `json:"accountId,omitempty"`
			Model     string `json:"model,omitempty"`
			Effort    string `json:"effort,omitempty"`
			Tier      string `json:"tier,omitempty"`
			RepoPath  string `json:"repoPath,omitempty"`
			FeatureID string `json:"featureId,omitempty"`
			Branch    string `json:"branch,omitempty"`
			Worktree  *bool  `json:"worktree,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		m, err := d.runner.SpawnMember(ctx, SpawnMemberOpts{
			SwarmID:          p.SwarmID,
			Name:             p.Name,
			Role:             p.Role,
			Brief:            p.Brief,
			Harness:          p.Harness,
			AccountID:        p.AccountID,
			Model:            p.Model,
			Effort:           p.Effort,
			Tier:             p.Tier,
			PreferredHarness: d.getPreferredHarness(p.SwarmID),
			RepoPath:         p.RepoPath,
			FeatureID:        p.FeatureID,
			SpawnedBy:        swarm.RoleHITL,
			Branch:           p.Branch,
			Worktree:         p.Worktree,
			Lazy:             p.Role == swarm.RoleHardwareWatchdog && strings.TrimSpace(p.Brief) == "",
		})
		if err != nil {
			return nil, appErr(err)
		}
		return m, nil

	case "swarm.member.retire":
		var p struct {
			SwarmID    string          `json:"swarmId"`
			Name       string          `json:"name"`
			Reflection json.RawMessage `json:"reflection,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		m, err := d.retireMemberWithReflection(p.SwarmID, p.Name, p.Reflection)
		if err != nil {
			return nil, appErr(err)
		}
		return m, nil

	case "swarm.member.log":
		var p struct {
			SwarmID string `json:"swarmId"`
			Name    string `json:"name"`
			Limit   int    `json:"limit,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		return d.runner.GetMemberLog(p.SwarmID, p.Name, p.Limit), nil

	case "swarm.feature.complete":
		var p struct {
			SwarmID      string `json:"swarmId"`
			FeatureID    string `json:"featureId"`
			Summary      string `json:"summary"`
			ReflectionID string `json:"reflectionId,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		ft, err := d.completeFeatureAndWake(p.SwarmID, p.FeatureID, p.Summary, p.ReflectionID)
		if err != nil {
			return nil, appErr(err)
		}
		return ft, nil

	case "swarm.merge.submit":
		var p struct {
			SwarmID string `json:"swarmId"`
			swarm.SubmitMergeRequestOpts
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		mr, err := d.submitMergeAndWake(p.SwarmID, p.SubmitMergeRequestOpts)
		if err != nil {
			return nil, appErr(err)
		}
		return mr, nil

	case "swarm.merge.hold":
		var p struct {
			SwarmID          string `json:"swarmId"`
			OrchestratorName string `json:"orchestratorName"`
			mergeHoldArgs
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		mr, err := d.holdMergeAndWake(p.SwarmID, p.OrchestratorName, p.mergeHoldArgs)
		if err != nil {
			return nil, appErr(err)
		}
		return mr, nil

	case "swarm.merge.verdict":
		var p struct {
			SwarmID      string `json:"swarmId"`
			MRID         string `json:"mrId"`
			ResolverName string `json:"resolverName"`
			Status       string `json:"status"`
			Reason       string `json:"reason"`
			MergeCommit  string `json:"mergeCommit,omitempty"`
			swarm.MergeReview
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		mr, err := d.reviewMergeAndWake(p.SwarmID, p.MRID, p.ResolverName, p.Status, p.Reason, p.MergeCommit, p.MergeReview)
		if err != nil {
			return nil, appErr(err)
		}
		return mr, nil

	case "swarm.conclude":
		var p struct {
			SwarmID      string `json:"swarmId"`
			ReflectionID string `json:"reflectionId,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		stopParams, _ := json.Marshal(map[string]string{"swarmId": p.SwarmID})
		if _, err := d.hostSessions.RPC(ctx, "host.session.stop", stopParams); err != nil {
			// A broken host session must not keep the swarm alive. Its process and token are gone either way.
			log.Printf("apex-swarmd: swarm %s: concluding although its host session did not stop cleanly: %v", p.SwarmID, err)
		}
		logs := d.runner.SnapshotSwarmLogs(p.SwarmID)
		d.runner.StopSwarm(p.SwarmID)
		meta, err := d.store.ConcludeSwarmWithLogs(p.SwarmID, p.ReflectionID, logs)
		if err != nil {
			return nil, appErr(err)
		}
		d.hostSessions.Forget(p.SwarmID)
		d.runner.ForgetSwarm(p.SwarmID)
		d.emitSwarmUpdated(p.SwarmID)
		d.broadcast("swarm.archived", meta)
		d.evictSwarm(p.SwarmID)
		return meta, nil

	case "watchdog.status":
		var p struct {
			RepoPath string `json:"repoPath,omitempty"`
			SwarmID  string `json:"swarmId,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		snap := d.watchdog.Snapshot(p.RepoPath)
		return snap, nil

	case "watchdog.tool.request":
		var p struct {
			SwarmID     string `json:"swarmId,omitempty"`
			RequestedBy string `json:"requestedBy"`
			hardwareToolArgs
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		req, err := d.requestHardwareTool(p.SwarmID, p.RequestedBy, p.hardwareToolArgs)
		if err != nil {
			return nil, appErr(err)
		}
		return req, nil

	case "watchdog.tool.decide":
		var p struct {
			SwarmID   string `json:"swarmId,omitempty"`
			RequestID string `json:"requestId"`
			ActorRole string `json:"actorRole"`
			Status    string `json:"status"`
			Note      string `json:"note,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		decided, err := d.decideHardwareTool(p.SwarmID, p.RequestID, p.ActorRole, p.Status, p.Note)
		if err != nil {
			return nil, appErr(err)
		}
		return decided, nil

	case "watchdog.tool.list":
		var p struct {
			SwarmID string `json:"swarmId,omitempty"`
			Status  string `json:"status,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		items, err := d.watchdogFor(p.SwarmID).ListToolRequests(p.Status)
		if err != nil {
			return nil, appErr(err)
		}
		return items, nil

	case "quota.status":
		return d.quota.Snapshot(), nil

	case "quota.select":
		var req quota.RouteRequest
		if err := unmarshalParams(&req); err != nil {
			return nil, err
		}
		dec, err := d.quota.SelectForTier(req)
		if err != nil {
			return nil, appErr(err)
		}
		return dec, nil

	case "quota.clearCooldown":
		var p struct {
			Harness     string `json:"harness"`
			AccountID   string `json:"accountId"`
			ModelFamily string `json:"modelFamily"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if err := d.quota.ClearCooldown(p.Harness, p.AccountID, p.ModelFamily); err != nil {
			return nil, appErr(err)
		}
		return d.quota.Snapshot(), nil

	case "reflection.list":
		var p struct {
			RepoPath  string `json:"repoPath,omitempty"`
			Status    string `json:"status,omitempty"`
			SwarmID   string `json:"swarmId,omitempty"`
			Role      string `json:"role,omitempty"`
			FeatureID string `json:"featureId,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		items, err := d.reflectionStore(p.RepoPath).List(reflection.Filter{
			Status:    p.Status,
			SwarmID:   p.SwarmID,
			Role:      p.Role,
			FeatureID: p.FeatureID,
		})
		if err != nil {
			return nil, appErr(err)
		}
		if items == nil {
			items = []reflection.Reflection{}
		}
		return items, nil

	case "reflection.stats":
		var p struct {
			RepoPath string `json:"repoPath,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		st, err := d.reflectionStore(p.RepoPath).Stats()
		if err != nil {
			return nil, appErr(err)
		}
		return st, nil

	case "reflection.write":
		var p struct {
			RepoPath string                `json:"repoPath,omitempty"`
			Entry    reflection.Reflection `json:"entry"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if p.Entry.RepoPath == "" {
			p.Entry.RepoPath = p.RepoPath
		}
		entry, err := d.reflectionStore(p.RepoPath).Write(p.Entry)
		if err != nil {
			return nil, appErr(err)
		}
		return entry, nil

	case "reflection.consume":
		var p struct {
			RepoPath  string   `json:"repoPath,omitempty"`
			IDs       []string `json:"ids,omitempty"`
			All       bool     `json:"all,omitempty"`
			CycleNote string   `json:"cycleNote"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		rs := d.reflectionStore(p.RepoPath)
		var (
			consumed []reflection.Reflection
			err      error
		)
		if p.All {
			consumed, err = rs.ConsumeAll(p.CycleNote)
		} else {
			consumed, err = rs.Consume(p.IDs, p.CycleNote)
		}
		if err != nil {
			return nil, appErr(err)
		}
		if consumed == nil {
			consumed = []reflection.Reflection{}
		}
		return consumed, nil

	default:
		return nil, &daemonRPCError{Code: -32601, Message: "method not found: " + method}
	}
}

// --- Shared orchestration helpers ---

func (d *Daemon) sleepSwarmInternal(id, reason string) (swarm.SwarmMeta, error) {
	return d.sleepSwarm(id, reason, nil)
}

// Callers hold the swarm mutation mutex. Persist the fenced transition before
// tearing down runtimes so a rejected write can't stop a live session.
func (d *Daemon) sleepSwarm(id, reason string, lockID *string) (swarm.SwarmMeta, error) {
	var meta swarm.SwarmMeta
	var err error
	if lockID == nil {
		meta, err = d.store.SleepSwarm(id, reason)
	} else {
		meta, err = d.store.SleepSwarmWithLock(id, reason, *lockID)
	}
	if err != nil {
		return meta, err
	}
	d.runner.StopSwarm(id)
	if err := d.hostSessions.Sleep(id, reason); err != nil {
		// The swarm is asleep already. The host process and its token are gone even if this was not recorded.
		log.Printf("apex-swarmd: swarm %s: host session did not stop cleanly for sleep: %v", id, err)
	}
	meta.AutoSleepAfterSec = d.autoSleepSeconds(id, meta.AutoSleepAfterSec)
	d.broadcast("swarm.power", meta)
	d.emitSwarmUpdated(id)
	return meta, nil
}

func needsWake(sw swarm.SwarmSnapshot) bool {
	return sw.Live && (sw.PowerState == swarm.PowerStateSleeping || sw.PowerState == swarm.PowerStateWaking)
}

func (d *Daemon) wakeSwarm(id string, lockID *string, resumeHost bool) (swarm.SwarmMeta, error) {
	var meta swarm.SwarmMeta
	var err error
	if lockID == nil {
		meta, err = d.store.WakeSwarm(id)
	} else {
		meta, err = d.store.WakeSwarmWithLock(id, *lockID)
	}
	if err != nil {
		return meta, err
	}
	d.runner.ResumeInterrupted(id)
	if resumeHost {
		err = d.hostSessions.Wake(id)
	}
	meta.AutoSleepAfterSec = d.autoSleepSeconds(id, meta.AutoSleepAfterSec)
	d.broadcast("swarm.power", meta)
	d.emitSwarmUpdated(id)
	return meta, err
}

func (d *Daemon) ensureCoreMembers(swarmID string, repoPaths []string, preferredHarness string) error {
	if _, _, err := d.runner.RegisterLazyMember(swarmID, defaultSwarmOrchName, swarm.RoleSwarmOrchestrator, firstNonEmpty(repoPaths), preferredHarness); err != nil {
		return err
	}
	if _, _, err := d.runner.RegisterLazyMember(swarmID, defaultWatchdogName, swarm.RoleHardwareWatchdog, firstNonEmpty(repoPaths), preferredHarness); err != nil {
		return err
	}
	seenRepos := map[string]struct{}{}
	for _, rp := range repoPaths {
		rp = strings.TrimSpace(rp)
		if rp == "" {
			continue
		}
		clean := filepath.Clean(rp)
		if _, dup := seenRepos[clean]; dup {
			continue
		}
		seenRepos[clean] = struct{}{}
		resolverName := "merge-" + repoSlug(clean)
		if d.findRoleMember(swarmID, swarm.RoleMergeResolver, clean) != "" {
			continue
		}
		if _, _, err := d.runner.RegisterLazyMember(swarmID, resolverName, swarm.RoleMergeResolver, clean, preferredHarness); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) findRoleMember(swarmID, role, repoPath string) string {
	snap, err := d.store.LoadSwarm(swarmID)
	if err != nil {
		return ""
	}
	target := ""
	if repoPath != "" {
		target = filepath.Clean(repoPath)
	}
	for _, m := range snap.Members {
		if m.Killed || m.Role != role {
			continue
		}
		if target == "" {
			return m.Name
		}
		if m.RepoPath != "" && filepath.Clean(m.RepoPath) == target {
			return m.Name
		}
	}
	return ""
}

func (d *Daemon) postAndWake(swarmID, agent, text, channel string) (swarm.PostResult, error) {
	res, err := d.store.PostMessage(swarmID, agent, text, channel)
	if err != nil {
		return swarm.PostResult{}, err
	}
	_ = d.store.TouchSwarmActivity(swarmID)
	d.broadcast("swarm.board", res)
	d.emitSwarmUpdated(swarmID)

	for _, target := range res.WakeTargets {
		prompt := fmt.Sprintf("Board #%d from %s: %s", res.Post.Seq, res.Post.Agent, res.Post.Text)
		d.runner.WakeAsync(swarmID, target, prompt)
	}
	return res, nil
}

func (d *Daemon) retireMemberWithReflection(swarmID, name string, rawRefl json.RawMessage) (swarm.Member, error) {
	existing := d.lookupMember(swarmID, name)
	reflID := ""
	trimmed := bytes.TrimSpace(rawRefl)
	if len(trimmed) > 0 && string(trimmed) != "null" {
		if trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return swarm.Member{}, err
			}
			s = strings.TrimSpace(s)
			if s != "" {
				if reflectionIDRe.MatchString(s) {
					reflID = s
				} else if existing != nil {
					entry, err := d.reflectionStore(existing.RepoPath).Write(reflection.Reflection{
						SwarmID:   swarmID,
						FeatureID: existing.FeatureID,
						RepoPath:  existing.RepoPath,
						Role:      existing.Role,
						AgentName: existing.Name,
						Harness:   existing.Harness,
						Model:     existing.Model,
						Summary:   s,
					})
					if err != nil {
						return swarm.Member{}, err
					}
					reflID = entry.ID
				}
			}
		} else if trimmed[0] == '{' {
			var entry reflection.Reflection
			if err := json.Unmarshal(trimmed, &entry); err != nil {
				return swarm.Member{}, err
			}
			if existing != nil {
				if entry.SwarmID == "" {
					entry.SwarmID = swarmID
				}
				if entry.FeatureID == "" {
					entry.FeatureID = existing.FeatureID
				}
				if entry.RepoPath == "" {
					entry.RepoPath = existing.RepoPath
				}
				if entry.Role == "" {
					entry.Role = existing.Role
				}
				if entry.AgentName == "" {
					entry.AgentName = existing.Name
				}
				if entry.Harness == "" {
					entry.Harness = existing.Harness
				}
				if entry.Model == "" {
					entry.Model = existing.Model
				}
			}
			written, err := d.reflectionStore(entry.RepoPath).Write(entry)
			if err != nil {
				return swarm.Member{}, err
			}
			reflID = written.ID
		}
	}

	d.runner.StopMember(swarmID, name)
	// NEVER auto-conclude the swarm when retiring a member!
	m, err := d.store.RetireMember(swarmID, name, reflID)
	if err != nil {
		return swarm.Member{}, err
	}
	d.emitSwarmUpdated(swarmID)
	return m, nil
}

// Serialize queue changes through wake dispatch across both RPC and MCP callers.
func (d *Daemon) lockMergeQueue(swarmID string) func() {
	mu, release := d.mutationsFor(swarmID)
	mu.merge.Lock()
	return func() {
		mu.merge.Unlock()
		release()
	}
}

func (d *Daemon) wakeMergeResolver(swarmID string, mr *swarm.MergeRequest) {
	if mr == nil || mr.Hold || mr.Status != swarm.MergeStatusReviewing || mr.ResolverName == "" {
		return
	}
	prompt := fmt.Sprintf("Merge request %s ready for review (%s -> %s, feature %s, submitted by %s). Recheck swarm_status(compact:false, includePosts:false) for holds and reviewed SHAs immediately before git merge.",
		mr.ID, mr.Branch, mr.BaseBranch, mr.FeatureID, mr.SubmittedBy)
	d.runner.WakeAsync(swarmID, mr.ResolverName, prompt)
}

type mergeHoldArgs struct {
	MRID       string `json:"mrId"`
	Hold       *bool  `json:"hold"`
	HoldReason string `json:"holdReason,omitempty"`
}

func (d *Daemon) holdMergeAndWake(swarmID, actor string, args mergeHoldArgs) (swarm.MergeRequest, error) {
	if args.Hold == nil {
		return swarm.MergeRequest{}, errors.New("hold must be true or false")
	}
	defer d.lockMergeQueue(swarmID)()
	mr, next, err := d.store.SetMergeHold(swarmID, args.MRID, actor, *args.Hold, args.HoldReason)
	if err != nil {
		return swarm.MergeRequest{}, err
	}
	_ = d.store.TouchSwarmActivity(swarmID)
	d.emitSwarmUpdated(swarmID)
	d.wakeMergeResolver(swarmID, next)
	return mr, nil
}

func (d *Daemon) submitMergeAndWake(swarmID string, opts swarm.SubmitMergeRequestOpts) (swarm.MergeRequest, error) {
	defer d.lockMergeQueue(swarmID)()
	mr, err := d.store.SubmitMergeRequest(swarmID, opts)
	if err != nil {
		return swarm.MergeRequest{}, err
	}
	_ = d.store.TouchSwarmActivity(swarmID)
	d.emitSwarmUpdated(swarmID)

	d.wakeMergeResolver(swarmID, &mr)
	return mr, nil
}

func (d *Daemon) verdictMergeAndWake(swarmID, mrID, resolverName, status, reason, mergeCommit string) (swarm.MergeRequest, error) {
	return d.reviewMergeAndWake(swarmID, mrID, resolverName, status, reason, mergeCommit, swarm.MergeReview{})
}

func (d *Daemon) reviewMergeAndWake(swarmID, mrID, resolverName, status, reason, mergeCommit string, review swarm.MergeReview) (swarm.MergeRequest, error) {
	defer d.lockMergeQueue(swarmID)()
	resolved, next, err := d.store.ResolveMergeRequestWithReview(swarmID, mrID, resolverName, status, reason, mergeCommit, review)
	if err != nil {
		return swarm.MergeRequest{}, err
	}
	_ = d.store.TouchSwarmActivity(swarmID)
	if posts, rErr := d.store.ReadBoard(swarmID, 0, 1, nil); rErr == nil && len(posts) > 0 {
		d.broadcast("swarm.board", swarm.PostResult{Post: posts[0]})
	}
	d.emitSwarmUpdated(swarmID)

	if resolved.SubmittedBy != "" {
		prompt := fmt.Sprintf("Merge verdict for %s (%s): %s — %s", resolved.ID, resolved.Branch, resolved.Status, resolved.VerdictReason)
		if resolved.MergeCommit != "" {
			prompt += fmt.Sprintf(" (commit %s)", resolved.MergeCommit)
		}
		d.runner.WakeAsync(swarmID, resolved.SubmittedBy, prompt)
	}
	d.wakeMergeResolver(swarmID, next)
	return resolved, nil
}

func (d *Daemon) completeFeatureAndWake(swarmID, featureID, summary, reflectionID string) (swarm.FeatureTask, error) {
	ft, err := d.store.CompleteFeature(swarmID, featureID, summary, reflectionID)
	if err != nil {
		return swarm.FeatureTask{}, err
	}
	_ = d.store.TouchSwarmActivity(swarmID)
	if posts, rErr := d.store.ReadBoard(swarmID, 0, 1, nil); rErr == nil && len(posts) > 0 {
		d.broadcast("swarm.board", swarm.PostResult{Post: posts[0]})
	}
	d.emitSwarmUpdated(swarmID)

	if soName := d.findRoleMember(swarmID, swarm.RoleSwarmOrchestrator, ""); soName != "" {
		prompt := fmt.Sprintf("Feature %s (%s) completed: %s", ft.ID, ft.Title, ft.Summary)
		d.runner.WakeAsync(swarmID, soName, prompt)
	}
	if snap, sErr := d.store.LoadSwarm(swarmID); sErr == nil && snap.Live && !hasActiveFeatures(snap.Features) {
		d.maybeAutoArchiveWave(snap)
	}
	return ft, nil
}

func hasActiveFeatures(features []swarm.FeatureTask) bool {
	for _, f := range features {
		if f.Status != swarm.FeatureStatusCompleted && f.Status != swarm.FeatureStatusFailed {
			return true
		}
	}
	return false
}

func (d *Daemon) maybeAutoArchiveWave(sw swarm.SwarmSnapshot) {
	if sw.LockError != "" {
		return // whoever holds the swarm cannot be asked
	}
	_, _, _ = d.archiveWaveCheckpoint(sw.SwarmID, swarm.ArchiveCheckpointOpts{Force: false})
}

func (d *Daemon) archiveWaveCheckpoint(swarmID string, opts swarm.ArchiveCheckpointOpts) (swarm.ArchiveCheckpoint, bool, error) {
	cp, archived, err := d.store.ArchiveCompletedWork(swarmID, opts)
	if err != nil || !archived {
		return cp, archived, err
	}
	// Reset idle core sessions at quiet wave boundaries so long-running orchestrators/resolvers
	// start the next wave with a fresh context window instead of leaking old wave history.
	if snap, sErr := d.store.LoadSwarm(swarmID); sErr == nil && snap.Live && !hasActiveFeatures(snap.Features) {
		d.runner.ResetIdleCoreSessions(swarmID)
	}
	d.emitSwarmUpdated(swarmID)
	return cp, true, nil
}

type hardwareToolArgs struct {
	ToolName  string `json:"toolName"`
	Purpose   string `json:"purpose"`
	Command   string `json:"command,omitempty"`
	Pool      string `json:"pool,omitempty"`
	CommitSHA string `json:"commitSha,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

func hardwareToolScope(req swarm.HardwareToolRequest) string {
	var scope string
	if req.CommitSHA != "" {
		scope += " for commit " + req.CommitSHA
	}
	if req.ExpiresAt != "" {
		scope += " until " + req.ExpiresAt
	}
	return scope
}

func (d *Daemon) requestHardwareTool(swarmID, requestedBy string, args hardwareToolArgs) (swarm.HardwareToolRequest, error) {
	req, err := d.watchdogFor(swarmID).RequestTool(swarm.HardwareToolRequest{
		RequestedBy: requestedBy,
		SwarmID:     swarmID,
		ToolName:    args.ToolName,
		Purpose:     args.Purpose,
		Command:     args.Command,
		Pool:        args.Pool,
		CommitSHA:   args.CommitSHA,
		ExpiresAt:   args.ExpiresAt,
	})
	if err != nil {
		return swarm.HardwareToolRequest{}, err
	}
	d.broadcast("watchdog.updated", d.watchdog.Snapshot(""))
	if swarmID != "" {
		wdName := d.findRoleMember(swarmID, swarm.RoleHardwareWatchdog, "")
		if wdName != "" {
			prompt := fmt.Sprintf("Hardware tool request %s from %s%s: %s — %s", req.ID, req.RequestedBy, hardwareToolScope(req), req.ToolName, req.Purpose)
			d.runner.WakeAsync(swarmID, wdName, prompt)
		}
	}
	return req, nil
}

func (d *Daemon) decideHardwareTool(swarmID, requestID, actorRole, status, note string) (swarm.HardwareToolRequest, error) {
	decided, err := d.watchdogFor(swarmID).DecideTool(requestID, actorRole, status, note)
	if err != nil {
		return swarm.HardwareToolRequest{}, err
	}
	if swarmID != "" {
		author := d.findRoleMember(swarmID, swarm.RoleHardwareWatchdog, "")
		if author == "" {
			author = defaultWatchdogName
		}
		message := fmt.Sprintf("Hardware request %s (%s) %s", decided.ID, truncateLog(decided.ToolName, 80), decided.Status)
		if decided.Status == swarm.ToolRequestApproved {
			message += hardwareToolScope(decided)
		}
		if decided.DecisionNote != "" {
			message += " — " + truncateLog(decided.DecisionNote, 200)
		}
		// Free-form tool names and notes must not trigger extra board mentions.
		message = strings.ReplaceAll(message, "@", "＠")
		if requester := strings.TrimSpace(decided.RequestedBy); requester != "" {
			message = "@" + requester + " " + message
		}
		if _, err = d.postAndWake(swarmID, author, message, "hardware"); err != nil {
			d.emitSwarmUpdated(swarmID)
			err = fmt.Errorf("hardware request %s saved as %s but board notification failed: %w", decided.ID, decided.Status, err)
		}
	}
	d.broadcast("watchdog.updated", d.watchdog.Snapshot(""))
	return decided, err
}

func repoSlug(repoPath string) string {
	base := strings.ToLower(strings.TrimSpace(filepath.Base(repoPath)))
	base = repoSlugRe.ReplaceAllString(base, "-")
	base = strings.Trim(base, "-")
	if base == "" {
		return "repo"
	}
	if len(base) > 20 {
		base = strings.Trim(base[:20], "-")
	}
	return base
}

func deriveFeatureTitle(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	return truncateLog(line, 80)
}

func firstNonEmpty(items []string) string {
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

func defaultIfEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
