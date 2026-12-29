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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apex/internal/layout"
	"apex/internal/quota"
	"apex/internal/reflection"
	"apex/internal/repo"
	"apex/internal/swarm"
)

const (
	defaultVersion          = "0.1.0-dev"
	defaultListenAddr       = "127.0.0.1:0"
	defaultWatchdogInterval = 10 * time.Second
	sseKeepaliveInterval    = 25 * time.Second
	maxRPCRequestBytes      = 8 << 20 // 8 MiB

	defaultSwarmOrchName = "swarm-orch"
	defaultWatchdogName  = "hw-watchdog"
)

var (
	reflectionIDRe = regexp.MustCompile(`^\d{8}-\d{6}-\d{4,}$`)
	repoSlugRe     = regexp.MustCompile(`[^a-z0-9]+`)
)

// Config configures a Daemon instance.
type Config struct {
	StateDir                string
	ListenAddr              string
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
	cfg      Config
	store    *swarm.Store
	quota    *quota.Store
	watchdog *swarm.Watchdog
	runner   *Runner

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

	d := &Daemon{
		cfg:        cfg,
		store:      st,
		quota:      qs,
		watchdog:   wd,
		tokenHash:  sha256.Sum256([]byte(cfg.Token)),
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
	qs.OnChange(func(snap quota.UsageSnapshot) {
		d.broadcast("quota.updated", snap)
	})

	return d, nil
}

// Start binds the HTTP listener, starts the background Hardware Watchdog ticker,
// and begins serving /rpc, /events, and /mcp.
func (d *Daemon) Start(_ context.Context) error {
	if !d.started.CompareAndSwap(false, true) {
		return errors.New("swarmd: already started")
	}
	// Migrate any legacy concluded swarms left in <stateDir>/swarms/ into <stateDir>/swarms-archive/.
	_, _ = d.store.ArchiveStaleConcluded()
	ln, err := net.Listen("tcp", d.cfg.ListenAddr)
	if err != nil {
		d.started.Store(false)
		return err
	}
	d.listener = ln
	d.url = "http://" + ln.Addr().String()
	d.startedAt = time.Now().UTC().Format(time.RFC3339)

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", d.handleRPC)
	mux.HandleFunc("/events", d.handleEvents)
	mux.HandleFunc("/mcp", d.handleMCP)

	d.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		_ = d.server.Serve(ln)
	}()

	d.wg.Add(1)
	go d.runWatchdogLoop()

	return nil
}

// Info returns the DaemonInfo suitable for writing to <stateDir>/swarmd.json.
func (d *Daemon) Info() swarm.DaemonInfo {
	return swarm.DaemonInfo{
		PID:       os.Getpid(),
		URL:       d.url,
		Token:     d.cfg.Token,
		Version:   d.cfg.Version,
		StartedAt: d.startedAt,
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
// server, and stops all active ACP child sessions.
func (d *Daemon) Close() error {
	var err error
	d.closeOnce.Do(func() {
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
		d.runner.StopAll()
		d.wg.Wait()
	})
	return err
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
				d.maybeAutoArchiveWave(sw.SwarmID)
			}
		}
	}
	d.broadcast("watchdog.updated", snap)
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
			// Drop slow client's oldest message so daemon never blocks on a disconnected TUI.
		}
	}
	d.sseMu.Unlock()
}

func (d *Daemon) emitSwarmUpdated(swarmID string) {
	snap, err := d.store.LoadSwarm(swarmID)
	if err != nil {
		return
	}
	d.broadcast("swarm.updated", snap)
}

func (d *Daemon) handleEvents(w http.ResponseWriter, r *http.Request) {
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

	ch := make(chan sseMessage, 64)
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

	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-d.stopCh:
			return
		case msg, open := <-ch:
			if !open {
				return
			}
			fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", msg.id, msg.typ, msg.data)
			flusher.Flush()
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
}

type daemonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *daemonRPCError `json:"error,omitempty"`
}

func (d *Daemon) handleRPC(w http.ResponseWriter, r *http.Request) {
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
	writeHTTPJSON(w, http.StatusOK, resp)
}

func (d *Daemon) dispatchRPC(ctx context.Context, method string, rawParams json.RawMessage) (any, *daemonRPCError) {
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
	appErr := func(err error) *daemonRPCError {
		return &daemonRPCError{Code: -32000, Message: err.Error()}
	}

	switch method {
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
		return snap, nil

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
		snap, err := d.store.LoadSwarm(p.SwarmID)
		if err != nil {
			return nil, appErr(err)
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
		d.broadcast("swarm.board", postRes)
		d.emitSwarmUpdated(p.SwarmID)

		// Wake HA swarm-orchestrator with structured feature request metadata.
		soName := d.findRoleMember(p.SwarmID, swarm.RoleSwarmOrchestrator, "")
		if soName == "" {
			soName = defaultSwarmOrchName
		}
		wakePrompt := fmt.Sprintf("New HITL feature request %s (%s)\nBranch: %s\nRepo: %s\nTier: %s\nPreferred harness: %s\n\n%s",
			ft.ID, ft.Title, ft.Branch, ft.RepoPath, defaultIfEmpty(p.Tier, "standard"), pref, p.Prompt)
		go func() { _ = d.runner.WakeMember(p.SwarmID, soName, wakePrompt) }()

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

	case "swarm.merge.verdict":
		var p struct {
			SwarmID      string `json:"swarmId"`
			MRID         string `json:"mrId"`
			ResolverName string `json:"resolverName"`
			Status       string `json:"status"`
			Reason       string `json:"reason"`
			MergeCommit  string `json:"mergeCommit,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		mr, err := d.verdictMergeAndWake(p.SwarmID, p.MRID, p.ResolverName, p.Status, p.Reason, p.MergeCommit)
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
		logs := d.runner.SnapshotSwarmLogs(p.SwarmID)
		d.runner.StopSwarm(p.SwarmID)
		meta, err := d.store.ConcludeSwarmWithLogs(p.SwarmID, p.ReflectionID, logs)
		if err != nil {
			return nil, appErr(err)
		}
		d.emitSwarmUpdated(p.SwarmID)
		d.broadcast("swarm.archived", meta)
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
			ToolName    string `json:"toolName"`
			Purpose     string `json:"purpose"`
			Command     string `json:"command,omitempty"`
			Pool        string `json:"pool,omitempty"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		req, err := d.requestHardwareTool(p.SwarmID, p.RequestedBy, p.ToolName, p.Purpose, p.Command, p.Pool)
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

	case "quota.setLimit":
		var p struct {
			Harness     string  `json:"harness"`
			AccountID   string  `json:"accountId"`
			ModelFamily string  `json:"modelFamily"`
			MaxTokens   int64   `json:"maxTokens"`
			MaxCostUSD  float64 `json:"maxCostUsd"`
		}
		if err := unmarshalParams(&p); err != nil {
			return nil, err
		}
		if err := d.quota.SetSoftLimit(p.Harness, p.AccountID, p.ModelFamily, p.MaxTokens, p.MaxCostUSD); err != nil {
			return nil, appErr(err)
		}
		return d.quota.Snapshot(), nil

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
	d.broadcast("swarm.board", res)
	d.emitSwarmUpdated(swarmID)

	for _, target := range res.WakeTargets {
		t := target
		prompt := fmt.Sprintf("Board #%d from %s: %s", res.Post.Seq, res.Post.Agent, res.Post.Text)
		go func() { _ = d.runner.WakeMember(swarmID, t, prompt) }()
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

func (d *Daemon) submitMergeAndWake(swarmID string, opts swarm.SubmitMergeRequestOpts) (swarm.MergeRequest, error) {
	mr, err := d.store.SubmitMergeRequest(swarmID, opts)
	if err != nil {
		return swarm.MergeRequest{}, err
	}
	d.emitSwarmUpdated(swarmID)

	if mr.Status == swarm.MergeStatusReviewing && mr.ResolverName != "" {
		prompt := fmt.Sprintf("Merge request %s ready for review (%s -> %s, feature %s, submitted by %s)",
			mr.ID, mr.Branch, mr.BaseBranch, mr.FeatureID, mr.SubmittedBy)
		go func() { _ = d.runner.WakeMember(swarmID, mr.ResolverName, prompt) }()
	}
	return mr, nil
}

func (d *Daemon) verdictMergeAndWake(swarmID, mrID, resolverName, status, reason, mergeCommit string) (swarm.MergeRequest, error) {
	resolved, next, err := d.store.ResolveMergeRequest(swarmID, mrID, resolverName, status, reason, mergeCommit)
	if err != nil {
		return swarm.MergeRequest{}, err
	}
	if posts, rErr := d.store.ReadBoard(swarmID, 0, 1, nil); rErr == nil && len(posts) > 0 {
		d.broadcast("swarm.board", swarm.PostResult{Post: posts[0]})
	}
	d.emitSwarmUpdated(swarmID)

	if resolved.SubmittedBy != "" {
		prompt := fmt.Sprintf("Merge verdict for %s (%s): %s — %s", resolved.ID, resolved.Branch, resolved.Status, resolved.VerdictReason)
		if resolved.MergeCommit != "" {
			prompt += fmt.Sprintf(" (commit %s)", resolved.MergeCommit)
		}
		go func() { _ = d.runner.WakeMember(swarmID, resolved.SubmittedBy, prompt) }()
	}
	if next != nil && next.ResolverName != "" {
		prompt := fmt.Sprintf("Next merge request %s ready for review (%s -> %s, feature %s, submitted by %s)",
			next.ID, next.Branch, next.BaseBranch, next.FeatureID, next.SubmittedBy)
		go func() { _ = d.runner.WakeMember(swarmID, next.ResolverName, prompt) }()
	}
	return resolved, nil
}

func (d *Daemon) completeFeatureAndWake(swarmID, featureID, summary, reflectionID string) (swarm.FeatureTask, error) {
	ft, err := d.store.CompleteFeature(swarmID, featureID, summary, reflectionID)
	if err != nil {
		return swarm.FeatureTask{}, err
	}
	if posts, rErr := d.store.ReadBoard(swarmID, 0, 1, nil); rErr == nil && len(posts) > 0 {
		d.broadcast("swarm.board", swarm.PostResult{Post: posts[0]})
	}
	d.emitSwarmUpdated(swarmID)

	if soName := d.findRoleMember(swarmID, swarm.RoleSwarmOrchestrator, ""); soName != "" {
		prompt := fmt.Sprintf("Feature %s (%s) completed: %s", ft.ID, ft.Title, ft.Summary)
		go func() { _ = d.runner.WakeMember(swarmID, soName, prompt) }()
	}
	if snap, sErr := d.store.LoadSwarm(swarmID); sErr == nil && snap.Live && !hasActiveFeatures(snap.Features) {
		d.maybeAutoArchiveWave(swarmID)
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

func (d *Daemon) maybeAutoArchiveWave(swarmID string) {
	_, _, _ = d.archiveWaveCheckpoint(swarmID, swarm.ArchiveCheckpointOpts{Force: false})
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

func (d *Daemon) requestHardwareTool(swarmID, requestedBy, toolName, purpose, command, pool string) (swarm.HardwareToolRequest, error) {
	req, err := d.watchdogFor(swarmID).RequestTool(swarm.HardwareToolRequest{
		RequestedBy: requestedBy,
		SwarmID:     swarmID,
		ToolName:    toolName,
		Purpose:     purpose,
		Command:     command,
		Pool:        pool,
	})
	if err != nil {
		return swarm.HardwareToolRequest{}, err
	}
	d.broadcast("watchdog.updated", d.watchdog.Snapshot(""))
	if swarmID != "" {
		wdName := d.findRoleMember(swarmID, swarm.RoleHardwareWatchdog, "")
		if wdName != "" {
			prompt := fmt.Sprintf("Hardware tool request %s from %s: %s — %s", req.ID, req.RequestedBy, req.ToolName, req.Purpose)
			go func() { _ = d.runner.WakeMember(swarmID, wdName, prompt) }()
		}
	}
	return req, nil
}

func (d *Daemon) decideHardwareTool(swarmID, requestID, actorRole, status, note string) (swarm.HardwareToolRequest, error) {
	decided, err := d.watchdogFor(swarmID).DecideTool(requestID, actorRole, status, note)
	if err != nil {
		return swarm.HardwareToolRequest{}, err
	}
	d.broadcast("watchdog.updated", d.watchdog.Snapshot(""))
	if swarmID != "" {
		d.emitSwarmUpdated(swarmID)
	}
	return decided, nil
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
