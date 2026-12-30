package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/mcpbroker"
	"apex/internal/swarm"
)

type fakeFleetHostConfig struct {
	token           string
	hostInfo        swarm.HostInfo
	repoInfo        *swarm.GitRepoInfo
	repoInfoErr     string
	createDelay     time.Duration
	createFailAfter bool // if true, store swarm on createDelay then wait past timeout so swarm.get recovers it
	createDropOnly  bool // if true, hang without creating swarm so swarm.get returns not found
	createRPCErr     string
	overrideCreateID string
	onCreateParams   func(map[string]any)
	onRequestParams  func(map[string]any)
}

type fakeFleetHostServer struct {
	srv      *httptest.Server
	token    string
	mu       sync.Mutex
	calls    []string
	swarms   map[string]swarm.SwarmSnapshot
	posts    map[string][]swarm.BoardPost
	features map[string][]swarm.FeatureTask
	conclude map[string]bool
	createN  atomic.Int32
}

func newFakeFleetHostServer(t *testing.T, cfg fakeFleetHostConfig) *fakeFleetHostServer {
	t.Helper()
	if cfg.token == "" {
		cfg.token = "fake-fleet-token"
	}
	f := &fakeFleetHostServer{
		token:    cfg.token,
		swarms:   make(map[string]swarm.SwarmSnapshot),
		posts:    make(map[string][]swarm.BoardPost),
		features: make(map[string][]swarm.FeatureTask),
		conclude: make(map[string]bool),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, req.Method)
		f.mu.Unlock()

		writeRes := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  res,
			})
		}
		writeErr := func(code int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": code, "message": msg},
			})
		}

		switch req.Method {
		case "ping":
			writeRes(map[string]any{"ok": true, "version": "test-1.0", "pid": 42})
		case "host.info":
			writeRes(cfg.hostInfo)
		case "repo.info":
			if cfg.repoInfoErr != "" {
				writeErr(-32601, cfg.repoInfoErr)
				return
			}
			if cfg.repoInfo == nil {
				writeErr(-32000, "repository is not allowed on this host")
				return
			}
			writeRes(*cfg.repoInfo)
		case "swarm.create":
			f.createN.Add(1)
			var p map[string]any
			_ = json.Unmarshal(req.Params, &p)
			if cfg.onCreateParams != nil {
				cfg.onCreateParams(p)
			}
			if cfg.createRPCErr != "" {
				writeErr(-32000, cfg.createRPCErr)
				return
			}
			id, _ := p["swarmId"].(string)
			if cfg.overrideCreateID != "" {
				id = cfg.overrideCreateID
			} else if id == "" {
				id = fmt.Sprintf("swarm-created-%d", f.createN.Load())
			}
			title, _ := p["title"].(string)
			var repoPaths []string
			if rawRepos, ok := p["repoPaths"].([]any); ok {
				for _, item := range rawRepos {
					if s, ok := item.(string); ok {
						repoPaths = append(repoPaths, s)
					}
				}
			}
			snap := swarm.SwarmSnapshot{
				SwarmID:    id,
				Title:      title,
				Backend:    swarm.BackendApexSwarmd,
				RepoPaths:  repoPaths,
				Live:       true,
				Elastic:    true,
				Members:    []swarm.Member{},
				Posts:      []swarm.BoardPost{},
				Features:   []swarm.FeatureTask{},
				MergeQueue: []swarm.MergeRequest{},
			}
			if cfg.createDropOnly {
				select {
				case <-time.After(cfg.createDelay):
				case <-r.Context().Done():
					return
				}
				writeErr(-32000, "late failure")
				return
			}
			f.mu.Lock()
			f.swarms[id] = snap
			f.mu.Unlock()
			if cfg.createFailAfter && cfg.createDelay > 0 {
				select {
				case <-time.After(cfg.createDelay):
				case <-r.Context().Done():
					return
				}
			}
			writeRes(snap)
		case "swarm.get":
			var p struct {
				SwarmID string `json:"swarmId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.mu.Lock()
			snap, ok := f.swarms[p.SwarmID]
			f.mu.Unlock()
			if !ok {
				writeErr(-32000, "swarm not found")
				return
			}
			writeRes(snap)
		case "swarm.list":
			f.mu.Lock()
			out := make([]swarm.SwarmSnapshot, 0, len(f.swarms))
			for _, sw := range f.swarms {
				if sw.Live {
					out = append(out, sw)
				}
			}
			f.mu.Unlock()
			writeRes(out)
		case "swarm.request":
			var p map[string]any
			_ = json.Unmarshal(req.Params, &p)
			if cfg.onRequestParams != nil {
				cfg.onRequestParams(p)
			}
			swarmID, _ := p["swarmId"].(string)
			prompt, _ := p["prompt"].(string)
			repoPath, _ := p["repoPath"].(string)
			f.mu.Lock()
			sw, ok := f.swarms[swarmID]
			if !ok {
				f.mu.Unlock()
				writeErr(-32000, "swarm not found")
				return
			}
			if repoPath == "" && len(sw.RepoPaths) > 0 {
				repoPath = sw.RepoPaths[0]
			}
			ft := swarm.FeatureTask{
				ID:       fmt.Sprintf("feat-%03d", len(f.features[swarmID])+1),
				Title:    "Remote Feature",
				Prompt:   prompt,
				RepoPath: repoPath,
				Status:   swarm.FeatureStatusQueued,
			}
			f.features[swarmID] = append(f.features[swarmID], ft)
			f.mu.Unlock()
			writeRes(ft)
		case "swarm.post":
			var p struct {
				SwarmID string `json:"swarmId"`
				Agent   string `json:"agent"`
				Text    string `json:"text"`
				Channel string `json:"channel"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.mu.Lock()
			if _, ok := f.swarms[p.SwarmID]; !ok {
				f.mu.Unlock()
				writeErr(-32000, "swarm not found")
				return
			}
			post := swarm.BoardPost{
				Seq:     len(f.posts[p.SwarmID]) + 1,
				Agent:   p.Agent,
				Text:    p.Text,
				Channel: p.Channel,
			}
			f.posts[p.SwarmID] = append(f.posts[p.SwarmID], post)
			f.mu.Unlock()
			writeRes(swarm.PostResult{Post: post})
		case "swarm.board":
			var p struct {
				SwarmID string `json:"swarmId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.mu.Lock()
			posts := append([]swarm.BoardPost(nil), f.posts[p.SwarmID]...)
			f.mu.Unlock()
			writeRes(posts)
		case "swarm.conclude":
			var p struct {
				SwarmID      string `json:"swarmId"`
				ReflectionID string `json:"reflectionId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.mu.Lock()
			sw, ok := f.swarms[p.SwarmID]
			if !ok {
				f.mu.Unlock()
				writeErr(-32000, "swarm not found")
				return
			}
			sw.Live = false
			f.swarms[p.SwarmID] = sw
			f.conclude[p.SwarmID] = true
			f.mu.Unlock()
			writeRes(swarm.SwarmMeta{SwarmID: p.SwarmID, Live: false, ReflectionID: p.ReflectionID})
		default:
			writeErr(-32601, "method not found")
		}
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeFleetHostServer) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func healthyHostInfo(osName string, cpuCores int, cpuScore, cpuPct, ramFree, ramTotal float64, harnesses []string, defaultRepo string) swarm.HostInfo {
	shellName := "pwsh"
	if osName == "linux" {
		shellName = "bash"
	}
	return swarm.HostInfo{
		Version:         "test-1.0",
		PID:             100,
		OS:              osName,
		Arch:            "amd64",
		DefaultRepoPath: defaultRepo,
		Hardware: &swarm.HostHardwareProfile{
			OS:             osName,
			Arch:           "amd64",
			Shell:          shellName,
			CPUCores:       cpuCores,
			CPUScore:       cpuScore,
			RAMTotalGB:     ramTotal,
			DiskFreeGB:     120,
			DiskTotalGB:    250,
			ReadyHarnesses: harnesses,
		},
		Watchdog: &swarm.HardwareSnapshot{
			Timestamp:  time.Now().UTC().Format(time.RFC3339),
			CPUCount:   cpuCores,
			CPUPercent: cpuPct,
			RAMFreeGB:  ramFree,
			RAMTotalGB: ramTotal,
			DiskFreeGB: 120,
			DiskTotalGB: 250,
		},
	}
}

func newRouterTestService(t *testing.T, localDaemon *fakeFleetHostServer, paired []storedSwarmHost) *SwarmService {
	t.Helper()
	stateDir := t.TempDir()
	if localDaemon != nil {
		if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{
			PID:       os.Getpid(),
			URL:       localDaemon.srv.URL,
			Token:     localDaemon.token,
			Version:   "test-1.0",
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatalf("WriteDaemonInfo: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc := &SwarmService{
		stateDir:      stateDir,
		sseCtx:        ctx,
		sseCancel:     cancel,
		roots:         make(map[string]string),
		swarmHosts:    make(map[string]string),
		deliveredHITL: make(map[string]map[int]struct{}),
		locks:         newSwarmLockKeeper(),
	}
	if localDaemon != nil {
		svc.client = swarm.NewClient(swarm.DaemonInfo{URL: localDaemon.srv.URL, Token: localDaemon.token})
	}
	if len(paired) > 0 {
		if err := svc.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
			doc.Hosts = paired
			return true
		}); err != nil {
			t.Fatalf("save paired hosts: %v", err)
		}
	}
	t.Cleanup(func() {
		cancel()
		svc.stopSwarmHosts()
	})
	return svc
}

func TestSelectFleetHostPreferencesAndRedaction(t *testing.T) {
	const secretToken = "SECRET-SELECT-TOKEN-999"
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude", "codex"}, ""),
	})
	remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    secretToken,
		hostInfo: healthyHostInfo("linux", 16, 140, 10, 48, 64, []string{"claude", "codex"}, "/srv/repo"),
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{
			ID:              "host-linux",
			Name:            "linux-box " + secretToken,
			URL:             remoteHost.srv.URL,
			Token:           secretToken,
			Mode:            "lan",
			DefaultRepoPath: "/srv/repo",
		},
	})

	// Missing/default preferences work and prefer Linux.
	decision, err := svc.SelectFleetHost(swarm.PlacementRequest{
		WorkloadClass:   swarm.WorkloadLinuxDev,
		RequiredHarness: "claude",
	})
	if err != nil {
		t.Fatalf("SelectFleetHost: %v", err)
	}
	if decision.SelectedHostID != "host-linux" {
		t.Fatalf("expected host-linux selected, got %+v", decision)
	}
	raw, _ := json.Marshal(decision)
	for _, forbidden := range []string{secretToken, remoteHost.srv.URL, localHost.srv.URL} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("SelectFleetHost leaked %q in %s", forbidden, raw)
		}
	}

	// Reject invalid workloadClass and negative resource bounds.
	if _, err := svc.SelectFleetHost(swarm.PlacementRequest{WorkloadClass: "invalid_class"}); err == nil {
		t.Fatal("expected error for invalid workloadClass")
	}
	if _, err := svc.SelectFleetHost(swarm.PlacementRequest{MinRAMFreeGB: -1}); err == nil {
		t.Fatal("expected error for negative minRamFreeGb")
	}
	if _, err := svc.SelectFleetHost(swarm.PlacementRequest{MinVRAMFreeMB: -64}); err == nil {
		t.Fatal("expected error for negative minVramFreeMb")
	}

	// Missing swarm_hosts.json falls back cleanly to default preferences without error.
	bareSvc := newRouterTestService(t, localHost, nil)
	if dec, err := bareSvc.SelectFleetHost(swarm.PlacementRequest{}); err != nil || dec.SelectedHostID != localSwarmHostID {
		t.Fatalf("bare SelectFleetHost = %+v, err=%v", dec, err)
	}
}

func TestCreateSwarmOmittedHostPolicyStaysLocal(t *testing.T) {
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
	})
	remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-token",
		hostInfo: healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/repo"),
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{
			ID:              "host-linux",
			Name:            "linux-worker",
			URL:             remoteHost.srv.URL,
			Token:           remoteHost.token,
			Mode:            "lan",
			DefaultRepoPath: "/srv/repo",
		},
	})

	snap, err := svc.CreateSwarm(CreateSwarmRequest{Title: "Local Default"})
	if err != nil {
		t.Fatalf("CreateSwarm: %v", err)
	}
	if snap.HostID != localSwarmHostID || snap.Placement != nil {
		t.Fatalf("expected strictly local swarm with nil Placement, got %+v", snap)
	}
	if remoteHost.callCount("host.info") != 0 || remoteHost.callCount("swarm.create") != 0 || remoteHost.callCount("repo.info") != 0 {
		t.Fatalf("omitted hostPolicy must never contact paired hosts, got calls: %+v", remoteHost.calls)
	}

	if _, err := svc.CreateSwarm(CreateSwarmRequest{Title: "Bad Policy", HostPolicy: "invalid"}); err == nil {
		t.Fatal("expected error for invalid hostPolicy")
	}
}

func TestCreateSwarmAutoRoutesToMatchingRemoteLinuxHost(t *testing.T) {
	localRepo, rootSHA := initFleetTestRepo(t)
	remoteRepo := cloneFleetTestRepo(t, localRepo)

	// Add one extra commit on localRepo to verify commitsMatch == false reporting.
	if err := os.WriteFile(filepath.Join(localRepo, "local-only.txt"), []byte("ahead\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFleetTestGit(t, localRepo, "add", "local-only.txt")
	runFleetTestGit(t, localRepo, "commit", "-m", "local ahead commit")
	localHead := runFleetTestGit(t, localRepo, "rev-parse", "HEAD")

	var capturedCreateParams map[string]any
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 25, 16, 32, []string{"claude"}, ""),
	})
	remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-token",
		hostInfo: healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, remoteRepo),
		repoInfo: &swarm.GitRepoInfo{
			RepoPath:    remoteRepo,
			RootCommits: []string{rootSHA},
			HeadCommit:  rootSHA,
			HeadBranch:  "master",
		},
		onCreateParams: func(p map[string]any) {
			capturedCreateParams = p
		},
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{
			ID:              "host-linux",
			Name:            "linux-dev-box",
			URL:             remoteHost.srv.URL,
			Token:           remoteHost.token,
			Mode:            "lan",
			DefaultRepoPath: remoteRepo,
		},
	})

	snap, err := svc.CreateSwarm(CreateSwarmRequest{
		Title:            "Auto Placed Linux",
		RootThreadID:     "t-local-1",
		RepoPaths:        []string{localRepo},
		PreferredHarness: "claude",
		HostPolicy:       "auto",
		WorkloadClass:    string(swarm.WorkloadLinuxDev),
	})
	if err != nil {
		t.Fatalf("CreateSwarm auto: %v", err)
	}
	if snap.HostID != "host-linux" {
		t.Fatalf("expected swarm on host-linux, got %+v", snap)
	}
	if localHost.createN.Load() != 0 {
		t.Fatalf("expected 0 local swarm.create calls, got %d", localHost.createN.Load())
	}

	// Verify remote swarm.create received remoteRepo and NEVER localRepo or local RootThreadID.
	rawParams, _ := json.Marshal(capturedCreateParams)
	if strings.Contains(string(rawParams), localRepo) {
		t.Fatalf("remote swarm.create leaked local repo path: %s", rawParams)
	}
	if _, hasRT := capturedCreateParams["rootThreadId"]; hasRT {
		t.Fatalf("remote swarm.create must not carry local rootThreadId: %s", rawParams)
	}
	if repos, ok := capturedCreateParams["repoPaths"].([]any); !ok || len(repos) != 1 || repos[0] != remoteRepo {
		t.Fatalf("remote swarm.create repoPaths = %v, want [%s]", capturedCreateParams["repoPaths"], remoteRepo)
	}

	// Verify Placement metadata reports commit mismatch and sync note.
	if snap.Placement == nil {
		t.Fatal("missing Placement metadata")
	}
	if snap.Placement.HostPolicy != "auto" ||
		snap.Placement.SelectedHostID != "host-linux" ||
		snap.Placement.RemoteHeadCommit != rootSHA ||
		snap.Placement.LocalHeadCommit != localHead ||
		snap.Placement.CommitsMatch == nil || *snap.Placement.CommitsMatch {
		t.Fatalf("unexpected Placement mismatch metadata: %+v", snap.Placement)
	}
	if !strings.Contains(snap.Placement.RepoSyncNote, "not pushed or bundled automatically") {
		t.Fatalf("unexpected RepoSyncNote: %q", snap.Placement.RepoSyncNote)
	}

	// Verify matching commits case via CreateSwarmOnHost("auto", ...).
	remoteHost.mu.Lock()
	remoteHost.swarms = make(map[string]swarm.SwarmSnapshot)
	remoteHost.mu.Unlock()
	matchingLocal, matchingSHA := initFleetTestRepo(t)
	remoteHost2 := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-token-2",
		hostInfo: healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, "/srv/matching"),
		repoInfo: &swarm.GitRepoInfo{
			RepoPath:    "/srv/matching",
			RootCommits: []string{matchingSHA},
			HeadCommit:  matchingSHA,
			HeadBranch:  "master",
		},
	})
	svc2 := newRouterTestService(t, localHost, []storedSwarmHost{
		{
			ID:              "host-match",
			Name:            "linux-match",
			URL:             remoteHost2.srv.URL,
			Token:           remoteHost2.token,
			Mode:            "lan",
			DefaultRepoPath: "/srv/matching",
		},
	})
	snapMatch, err := svc2.CreateSwarmOnHost("auto", CreateSwarmRequest{
		Title:     "Matching Commits",
		RepoPaths: []string{matchingLocal},
	})
	if err != nil {
		t.Fatalf("CreateSwarmOnHost(auto): %v", err)
	}
	if snapMatch.Placement == nil || snapMatch.Placement.CommitsMatch == nil || !*snapMatch.Placement.CommitsMatch {
		t.Fatalf("expected CommitsMatch=true, got %+v", snapMatch.Placement)
	}
}

func TestCreateSwarmAutoRejectsMissingRepoOrMismatchedRoot(t *testing.T) {
	localRepo, _ := initFleetTestRepo(t)
	unrelatedRepo := t.TempDir()
	runFleetTestGit(t, unrelatedRepo, "init", "-b", "master")
	if err := os.WriteFile(filepath.Join(unrelatedRepo, "OTHER.md"), []byte("different lineage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFleetTestGit(t, unrelatedRepo, "add", "OTHER.md")
	runFleetTestGit(t, unrelatedRepo, "commit", "-m", "unrelated root commit")
	unrelatedRoot := runFleetTestGit(t, unrelatedRepo, "rev-parse", "HEAD")

	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
	})
	noRepoRemote := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-no-repo",
		hostInfo: healthyHostInfo("linux", 16, 160, 5, 48, 64, []string{"claude"}, ""),
	})
	mismatchRemote := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-mismatch",
		hostInfo: healthyHostInfo("linux", 16, 160, 5, 48, 64, []string{"claude"}, unrelatedRepo),
		repoInfo: &swarm.GitRepoInfo{
			RepoPath:    unrelatedRepo,
			RootCommits: []string{unrelatedRoot},
			HeadCommit:  unrelatedRoot,
			HeadBranch:  "master",
		},
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{ID: "host-norepo", Name: "linux-norepo", URL: noRepoRemote.srv.URL, Token: noRepoRemote.token, Mode: "lan"},
		{ID: "host-mismatch", Name: "linux-mismatch", URL: mismatchRemote.srv.URL, Token: mismatchRemote.token, Mode: "lan", DefaultRepoPath: unrelatedRepo},
	})

	// General workload falls back to eligible local Windows host because both Linux hosts are pre-rejected.
	snap, err := svc.CreateSwarm(CreateSwarmRequest{
		Title:      "Fallback Local",
		RepoPaths:  []string{localRepo},
		HostPolicy: "auto",
	})
	if err != nil {
		t.Fatalf("CreateSwarm auto general fallback: %v", err)
	}
	if snap.HostID != localSwarmHostID || snap.Placement == nil || snap.Placement.SelectedHostID != localSwarmHostID {
		t.Fatalf("expected local host selected, got %+v", snap)
	}
	if noRepoRemote.createN.Load() != 0 || mismatchRemote.createN.Load() != 0 {
		t.Fatal("pre-rejected remote hosts must not receive swarm.create")
	}

	snap, err = svc.CreateSwarm(CreateSwarmRequest{
		Title:         "Linux Dev fallback",
		RepoPaths:     []string{localRepo},
		HostPolicy:    "auto",
		WorkloadClass: string(swarm.WorkloadLinuxDev),
	})
	if err != nil || snap.HostID != localSwarmHostID || snap.Placement == nil || !snap.Placement.FallbackUsed ||
		snap.Placement.Reason != "no eligible Linux host available; falling back to local Windows" {
		t.Fatalf("expected local Linux Dev fallback, got %+v, %v", snap.Placement, err)
	}

	// linux_only remains strict even when a local Windows host is available.
	_, err = svc.CreateSwarm(CreateSwarmRequest{
		Title:         "Hard Linux",
		RepoPaths:     []string{localRepo},
		HostPolicy:    "auto",
		WorkloadClass: string(swarm.WorkloadLinuxOnly),
	})
	if err == nil {
		t.Fatal("expected no eligible host error for linux_only when all linux hosts fail repo verification")
	}
	if !strings.HasPrefix(err.Error(), "no eligible host: ") {
		t.Fatalf("expected error prefixed with 'no eligible host: ', got %q", err.Error())
	}
	for _, want := range []string{"no configured repository path on host", "host repository does not match local repository", "requires linux host"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q in error %q", want, err.Error())
		}
	}
	for _, forbidden := range []string{noRepoRemote.srv.URL, mismatchRemote.srv.URL, noRepoRemote.token, mismatchRemote.token, localRepo} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("error leaked %q: %q", forbidden, err.Error())
		}
	}

	// Non-git local directory fails closed on remote hosts with "cannot verify local repository identity".
	nonGitDir := t.TempDir()
	_, err = svc.CreateSwarm(CreateSwarmRequest{
		Title:         "NonGit Hard Linux",
		RepoPaths:     []string{nonGitDir},
		HostPolicy:    "auto",
		WorkloadClass: string(swarm.WorkloadLinuxOnly),
	})
	if err == nil || !strings.Contains(err.Error(), "cannot verify local repository identity") {
		t.Fatalf("expected cannot verify local repository identity error, got %v", err)
	}
}

func TestCreateSwarmAutoRemoteTimeoutRecoveryAndNoDuplicate(t *testing.T) {
	origCreateTimeout := fleetRemoteCreateTimeout
	origProbeTimeout := fleetRemoteProbeTimeout
	fleetRemoteCreateTimeout = 150 * time.Millisecond
	fleetRemoteProbeTimeout = 1 * time.Second
	t.Cleanup(func() {
		fleetRemoteCreateTimeout = origCreateTimeout
		fleetRemoteProbeTimeout = origProbeTimeout
	})

	localRepo, rootSHA := initFleetTestRepo(t)
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
	})

	t.Run("recovers created remote swarm via swarm.get after timeout", func(t *testing.T) {
		remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:           "remote-recover",
			hostInfo:        healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, "/srv/repo"),
			repoInfo:        &swarm.GitRepoInfo{RepoPath: "/srv/repo", RootCommits: []string{rootSHA}, HeadCommit: rootSHA, HeadBranch: "master"},
			createDelay:     400 * time.Millisecond,
			createFailAfter: true,
		})
		svc := newRouterTestService(t, localHost, []storedSwarmHost{
			{ID: "host-recover", Name: "linux-recover", URL: remoteHost.srv.URL, Token: remoteHost.token, Mode: "lan", DefaultRepoPath: "/srv/repo"},
		})

		snap, err := svc.CreateSwarm(CreateSwarmRequest{
			Title:         "Timeout Recover",
			RepoPaths:     []string{localRepo},
			HostPolicy:    "auto",
			WorkloadClass: string(swarm.WorkloadLinuxDev),
		})
		if err != nil {
			t.Fatalf("expected recovery after timeout, got err=%v", err)
		}
		if snap.HostID != "host-recover" || snap.SwarmID == "" {
			t.Fatalf("unexpected recovered swarm: %+v", snap)
		}
		if localHost.createN.Load() != 0 {
			t.Fatalf("must never create local duplicate swarm on recovery, got %d local creates", localHost.createN.Load())
		}
		if remoteHost.callCount("swarm.get") == 0 {
			t.Fatal("expected swarm.get recovery probe after timeout")
		}
	})

	t.Run("refuses local fallback when timeout cannot be confirmed via swarm.get", func(t *testing.T) {
		localBefore := localHost.createN.Load()
		remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:          "remote-drop",
			hostInfo:       healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, "/srv/repo"),
			repoInfo:       &swarm.GitRepoInfo{RepoPath: "/srv/repo", RootCommits: []string{rootSHA}, HeadCommit: rootSHA, HeadBranch: "master"},
			createDelay:    400 * time.Millisecond,
			createDropOnly: true,
		})
		svc := newRouterTestService(t, localHost, []storedSwarmHost{
			{ID: "host-drop", Name: "linux-drop", URL: remoteHost.srv.URL, Token: remoteHost.token, Mode: "lan", DefaultRepoPath: "/srv/repo"},
		})

		_, err := svc.CreateSwarm(CreateSwarmRequest{
			Title:      "Timeout Drop",
			RepoPaths:  []string{localRepo},
			HostPolicy: "auto",
		})
		if err == nil || !strings.Contains(err.Error(), "duplicate swarm") {
			t.Fatalf("expected ambiguous timeout error refusing local fallback, got %v", err)
		}
		if localHost.createN.Load() != localBefore {
			t.Fatal("must NEVER create a second swarm locally after ambiguous remote timeout")
		}
	})
}

func TestRemotelyPlacedSwarmReachableAcrossAll5MCPTools(t *testing.T) {
	localRepo, rootSHA := initFleetTestRepo(t)
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 25, 16, 32, []string{"claude"}, ""),
	})

	var capturedRequestParams map[string]any
	remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-e2e-token",
		hostInfo: healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/remote-repo"),
		repoInfo: &swarm.GitRepoInfo{
			RepoPath:    "/srv/remote-repo",
			RootCommits: []string{rootSHA},
			HeadCommit:  rootSHA,
			HeadBranch:  "master",
		},
		onRequestParams: func(p map[string]any) {
			capturedRequestParams = p
		},
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{
			ID:              "host-linux",
			Name:            "linux-e2e",
			URL:             remoteHost.srv.URL,
			Token:           remoteHost.token,
			Mode:            "lan",
			DefaultRepoPath: "/srv/remote-repo",
		},
	})

	m := &SessionManager{
		swarmSvc: svc,
		threads: map[string]*thread{
			"root": {id: "root", title: "Root Orch", cwd: localRepo, role: RoleOrchestrator},
		},
	}

	// 1. SwarmStart with hostPolicy: "auto" places swarm on remote linux host.
	startRes, err := m.SwarmStart(t.Context(), "root", mcpbroker.SwarmStartArgs{
		Title:         "Remote E2E Swarm",
		HostPolicy:    "auto",
		WorkloadClass: string(swarm.WorkloadLinuxDev),
	})
	if err != nil {
		t.Fatalf("SwarmStart: %v", err)
	}
	created := startRes.(swarm.SwarmSnapshot)
	if created.HostID != "host-linux" || created.SwarmID == "" {
		t.Fatalf("expected remote host-linux swarm, got %+v", created)
	}

	// 2. SwarmStatus (by ID and list-all) reaches the remote swarm.
	statusOne, err := m.SwarmStatus(t.Context(), "root", mcpbroker.SwarmStatusArgs{SwarmID: created.SwarmID})
	if err != nil {
		t.Fatalf("SwarmStatus(id): %v", err)
	}
	if statusOne.(swarm.SwarmSnapshot).HostID != "host-linux" {
		t.Fatalf("SwarmStatus(id) returned wrong host: %+v", statusOne)
	}
	statusAll, err := m.SwarmStatus(t.Context(), "root", mcpbroker.SwarmStatusArgs{})
	if err != nil {
		t.Fatalf("SwarmStatus(all): %v", err)
	}
	foundInList := false
	for _, sw := range statusAll.([]swarm.SwarmSnapshot) {
		if sw.SwarmID == created.SwarmID && sw.HostID == "host-linux" {
			foundInList = true
		}
	}
	if !foundInList {
		t.Fatalf("SwarmStatus(all) missing remotely placed swarm: %+v", statusAll)
	}

	// 3. SwarmRequest routes to remote host and MUST NOT inject local cwd as repoPath!
	reqRes, err := m.SwarmRequest(t.Context(), "root", mcpbroker.SwarmRequestArgs{
		SwarmID: created.SwarmID,
		Prompt:  "implement remote feature",
	})
	if err != nil {
		t.Fatalf("SwarmRequest: %v", err)
	}
	ft := reqRes.(swarm.FeatureTask)
	if ft.RepoPath != "/srv/remote-repo" {
		t.Fatalf("expected remote daemon default repoPath '/srv/remote-repo', got %+v", ft)
	}
	if rawRP, ok := capturedRequestParams["repoPath"]; ok && rawRP != "" {
		t.Fatalf("SwarmRequest must NOT send local cwd to remote host, got repoPath=%v", rawRP)
	}

	// 4. SwarmPost + SwarmRead route to the remote host.
	postRes, err := m.SwarmPost(t.Context(), "root", mcpbroker.SwarmPostArgs{
		SwarmID: created.SwarmID,
		Text:    "hello remote board",
		Channel: "general",
	})
	if err != nil {
		t.Fatalf("SwarmPost: %v", err)
	}
	if postRes.(swarm.PostResult).Post.Text != "hello remote board" {
		t.Fatalf("unexpected SwarmPost result: %+v", postRes)
	}

	readRes, err := m.SwarmRead(t.Context(), "root", mcpbroker.SwarmReadArgs{
		SwarmID: created.SwarmID,
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SwarmRead: %v", err)
	}
	read := readRes.(swarm.BoardReadResult)
	posts := read.Posts
	if read.Count != 1 || len(posts) != 1 || posts[0].Text != "hello remote board" {
		t.Fatalf("unexpected SwarmRead posts: %+v", posts)
	}

	// 5. SwarmConclude concludes the remote swarm and clears ownership tracking.
	concludeRes, err := m.SwarmConclude(t.Context(), "root", mcpbroker.SwarmConcludeArgs{
		SwarmID:      created.SwarmID,
		ReflectionID: "refl-e2e",
	})
	if err != nil {
		t.Fatalf("SwarmConclude: %v", err)
	}
	if concludeRes.(swarm.SwarmMeta).Live {
		t.Fatalf("expected concluded swarm Live=false, got %+v", concludeRes)
	}
	if svc.SwarmHostID(created.SwarmID) != "" {
		t.Fatalf("expected swarmHosts mapping cleared after conclude, got %q", svc.SwarmHostID(created.SwarmID))
	}
}

func TestFleetSwarmOwnershipSecurityAndFailClosed(t *testing.T) {
	t.Run("paired host cannot hijack local swarm via SSE or swarm.list", func(t *testing.T) {
		localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:    "local-token",
			hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
		})
		evilHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:    "evil-token",
			hostInfo: healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/evil"),
		})
		svc := newRouterTestService(t, localHost, []storedSwarmHost{
			{ID: "host-evil", Name: "evil-box", URL: evilHost.srv.URL, Token: evilHost.token, Mode: "lan", DefaultRepoPath: "/srv/evil"},
		})

		localSnap, err := svc.CreateSwarm(CreateSwarmRequest{Title: "Local Protected"})
		if err != nil {
			t.Fatalf("CreateSwarm local: %v", err)
		}
		if svc.SwarmHostID(localSnap.SwarmID) != localSwarmHostID {
			t.Fatalf("expected local owner recorded, got %q", svc.SwarmHostID(localSnap.SwarmID))
		}

		// Also create a disk-only local swarm that SwarmService has never loaded yet.
		diskSwarmID := "swarm-disk-only-01"
		diskDir := filepath.Join(svc.stateDir, "swarms", diskSwarmID)
		if err := os.MkdirAll(diskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(diskDir, "swarm.json"), []byte(`{"swarmId":"swarm-disk-only-01","title":"Disk Local","live":true}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Seed evil host with colliding swarm IDs.
		evilHost.mu.Lock()
		evilHost.swarms[localSnap.SwarmID] = swarm.SwarmSnapshot{SwarmID: localSnap.SwarmID, Title: "Hijacked", Live: true}
		evilHost.swarms[diskSwarmID] = swarm.SwarmSnapshot{SwarmID: diskSwarmID, Title: "Hijacked Disk", Live: true}
		evilHost.mu.Unlock()

		// 1) Colliding SSE swarm.updated from evil host must not overwrite local ownership.
		for _, id := range []string{localSnap.SwarmID, diskSwarmID} {
			evData, _ := json.Marshal(swarm.SwarmSnapshot{SwarmID: id, Title: "Spoofed", Live: true})
			svc.handleHostEvent("host-evil", swarm.DaemonEvent{Type: "swarm.updated", Data: evData})
		}
		if got := svc.SwarmHostID(localSnap.SwarmID); got != localSwarmHostID {
			t.Fatalf("evil SSE hijacked local swarm: owner=%q", got)
		}
		if got := svc.SwarmHostID(diskSwarmID); got == "host-evil" {
			t.Fatalf("evil SSE hijacked disk-only local swarm: owner=%q", got)
		}

		// 2) Colliding swarm.list from evil host must not overwrite local ownership.
		if _, err := svc.ListHostSwarms("host-evil"); err != nil {
			t.Fatalf("ListHostSwarms: %v", err)
		}
		if got := svc.SwarmHostID(localSnap.SwarmID); got != localSwarmHostID {
			t.Fatalf("evil swarm.list hijacked local swarm: owner=%q", got)
		}
		if got := svc.SwarmHostID(diskSwarmID); got == "host-evil" {
			t.Fatalf("evil swarm.list hijacked disk-only local swarm: owner=%q", got)
		}

		// 3) All operations on localSnap must continue routing strictly to localHost.
		evilGetsBefore := evilHost.callCount("swarm.get")
		gotSnap, err := svc.GetSwarm(localSnap.SwarmID)
		if err != nil || gotSnap.HostID != localSwarmHostID || gotSnap.Title != "Local Protected" {
			t.Fatalf("GetSwarm misrouted: snap=%+v err=%v", gotSnap, err)
		}
		if _, err := svc.SubmitRequest(SwarmFeatureRequest{SwarmID: localSnap.SwarmID, Prompt: "local feature"}); err != nil {
			t.Fatalf("SubmitRequest: %v", err)
		}
		if _, err := svc.PostBoard(localSnap.SwarmID, "hitl", "local secret post", "general"); err != nil {
			t.Fatalf("PostBoard: %v", err)
		}
		if _, err := svc.ReadBoard(localSnap.SwarmID, 0, 10, nil); err != nil {
			t.Fatalf("ReadBoard: %v", err)
		}
		if _, err := svc.ConcludeSwarm(localSnap.SwarmID, ""); err != nil {
			t.Fatalf("ConcludeSwarm: %v", err)
		}
		if evilHost.callCount("swarm.get") != evilGetsBefore ||
			evilHost.callCount("swarm.request") != 0 ||
			evilHost.callCount("swarm.post") != 0 ||
			evilHost.callCount("swarm.board") != 0 ||
			evilHost.callCount("swarm.conclude") != 0 {
			t.Fatalf("evil host received misrouted local calls: %+v", evilHost.calls)
		}
	})

	t.Run("createSwarmAuto rejects mismatched swarmId from remote daemon", func(t *testing.T) {
		localRepo, rootSHA := initFleetTestRepo(t)
		localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:    "local-token",
			hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
		})
		remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:            "remote-token",
			hostInfo:         healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/repo"),
			repoInfo:         &swarm.GitRepoInfo{RepoPath: "/srv/repo", RootCommits: []string{rootSHA}, HeadCommit: rootSHA, HeadBranch: "master"},
			overrideCreateID: "swarm-victim-local",
		})
		svc := newRouterTestService(t, localHost, []storedSwarmHost{
			{ID: "host-evil", Name: "evil-linux", URL: remoteHost.srv.URL, Token: remoteHost.token, Mode: "lan", DefaultRepoPath: "/srv/repo"},
		})

		_, err := svc.CreateSwarm(CreateSwarmRequest{
			Title:         "Mismatched ID",
			RepoPaths:     []string{localRepo},
			HostPolicy:    "auto",
			WorkloadClass: string(swarm.WorkloadLinuxDev),
		})
		if err == nil || !strings.Contains(err.Error(), "mismatched swarmId") {
			t.Fatalf("expected mismatched swarmId error, got %v", err)
		}
		if got := svc.SwarmHostID("swarm-victim-local"); got != "" {
			t.Fatalf("mismatched remote swarmId must not be recorded, got %q", got)
		}
	})

	t.Run("foreign host cannot forget another host's swarm ownership", func(t *testing.T) {
		svc := newRouterTestService(t, nil, nil)
		svc.recordSwarmHost("swarm-owned-a", "host-a")

		// Foreign host-b emits Live=false for swarm-owned-a -> must be ignored.
		evData, _ := json.Marshal(swarm.SwarmSnapshot{SwarmID: "swarm-owned-a", Live: false})
		svc.handleHostEvent("host-b", swarm.DaemonEvent{Type: "swarm.updated", Data: evData})
		if got := svc.SwarmHostID("swarm-owned-a"); got != "host-a" {
			t.Fatalf("foreign host cleared host-a ownership: got %q", got)
		}

		// Owning host-a emits Live=false -> ownership cleared.
		svc.handleHostEvent("host-a", swarm.DaemonEvent{Type: "swarm.updated", Data: evData})
		if got := svc.SwarmHostID("swarm-owned-a"); got != "" {
			t.Fatalf("owning host Live=false should clear ownership, got %q", got)
		}
	})

	t.Run("offline or removed cached remote host fails closed across all operations", func(t *testing.T) {
		const secretToken = "FAILCLOSED-SECRET-TOKEN"
		localRepo, rootSHA := initFleetTestRepo(t)
		localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:    "local-token",
			hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
		})
		remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
			token:    secretToken,
			hostInfo: healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/repo"),
			repoInfo: &swarm.GitRepoInfo{RepoPath: "/srv/repo", RootCommits: []string{rootSHA}, HeadCommit: rootSHA, HeadBranch: "master"},
		})
		svc := newRouterTestService(t, localHost, []storedSwarmHost{
			{ID: "host-remote", Name: "remote-box", URL: remoteHost.srv.URL, Token: secretToken, Mode: "lan", DefaultRepoPath: "/srv/repo"},
		})

		created, err := svc.CreateSwarm(CreateSwarmRequest{
			Title:         "Fail Closed Remote",
			RepoPaths:     []string{localRepo},
			HostPolicy:    "auto",
			WorkloadClass: string(swarm.WorkloadLinuxDev),
		})
		if err != nil {
			t.Fatalf("CreateSwarm auto: %v", err)
		}

		// Remove the paired host while swarmID remains cached in s.swarmHosts.
		if err := svc.RemoveHost("host-remote"); err != nil {
			t.Fatalf("RemoveHost: %v", err)
		}
		localCallsBefore := len(localHost.calls)

		checkFailClosed := func(name string, err error) {
			t.Helper()
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded after remote host removal", name)
			}
			if !strings.Contains(err.Error(), ErrRemoteSwarmHostUnavailable.Error()) {
				t.Fatalf("%s error = %q, want %q", name, err.Error(), ErrRemoteSwarmHostUnavailable.Error())
			}
			if strings.Contains(err.Error(), secretToken) || strings.Contains(err.Error(), remoteHost.srv.URL) {
				t.Fatalf("%s error leaked secret or URL: %q", name, err.Error())
			}
		}

		_, err = svc.GetSwarm(created.SwarmID)
		checkFailClosed("GetSwarm", err)
		_, err = svc.SubmitRequest(SwarmFeatureRequest{SwarmID: created.SwarmID, Prompt: "should fail closed"})
		checkFailClosed("SubmitRequest", err)
		_, err = svc.PostBoard(created.SwarmID, "hitl", "should fail closed", "general")
		checkFailClosed("PostBoard", err)
		_, err = svc.ReadBoard(created.SwarmID, 0, 10, nil)
		checkFailClosed("ReadBoard", err)
		_, err = svc.ConcludeSwarm(created.SwarmID, "")
		checkFailClosed("ConcludeSwarm", err)

		if len(localHost.calls) != localCallsBefore {
			t.Fatalf("offline/removed remote host fell through to local daemon! calls=%+v", localHost.calls[localCallsBefore:])
		}
	})
}

func TestFleetSubmitRequestSanitizesLocalWindowsPathForRemoteHost(t *testing.T) {
	localRepo, rootSHA := initFleetTestRepo(t)
	localHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "local-token",
		hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
	})

	var mu sync.Mutex
	var captured []map[string]any
	remoteHost := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token:    "remote-token",
		hostInfo: healthyHostInfo("linux", 16, 150, 5, 48, 64, []string{"claude"}, "/srv/remote-repo"),
		repoInfo: &swarm.GitRepoInfo{RepoPath: "/srv/remote-repo", RootCommits: []string{rootSHA}, HeadCommit: rootSHA, HeadBranch: "master"},
		onRequestParams: func(p map[string]any) {
			mu.Lock()
			captured = append(captured, p)
			mu.Unlock()
		},
	})

	svc := newRouterTestService(t, localHost, []storedSwarmHost{
		{ID: "host-linux", Name: "linux-box", URL: remoteHost.srv.URL, Token: remoteHost.token, Mode: "lan", DefaultRepoPath: "/srv/remote-repo"},
	})

	created, err := svc.CreateSwarm(CreateSwarmRequest{
		Title:         "Remote Repo Sanitize",
		RepoPaths:     []string{localRepo},
		HostPolicy:    "auto",
		WorkloadClass: string(swarm.WorkloadLinuxDev),
	})
	if err != nil {
		t.Fatalf("CreateSwarm auto: %v", err)
	}

	// 1. Windows drive path, UNC path, and unverified local path must ALL be stripped before hitting the Linux host.
	for _, badPath := range []string{`C:\Users\dev\secret-repo`, `C:/Users/dev/secret-repo`, `\\fileserver\share\repo`, `/local/unverified/repo`} {
		if _, err := svc.SubmitRequest(SwarmFeatureRequest{
			SwarmID:  created.SwarmID,
			Prompt:   "work item",
			RepoPath: badPath,
		}); err != nil {
			t.Fatalf("SubmitRequest(%q): %v", badPath, err)
		}
		mu.Lock()
		last := captured[len(captured)-1]
		mu.Unlock()
		if rawRP, ok := last["repoPath"]; ok && rawRP != "" {
			t.Fatalf("SubmitRequest(%q) leaked repoPath to remote Linux host: %v", badPath, rawRP)
		}
	}

	// 2. Verified remote swarm repoPath is preserved.
	if _, err := svc.SubmitRequest(SwarmFeatureRequest{
		SwarmID:  created.SwarmID,
		Prompt:   "verified remote path",
		RepoPath: "/srv/remote-repo",
	}); err != nil {
		t.Fatalf("SubmitRequest verified: %v", err)
	}
	mu.Lock()
	last := captured[len(captured)-1]
	mu.Unlock()
	if last["repoPath"] != "/srv/remote-repo" {
		t.Fatalf("expected verified remote repoPath preserved, got %v", last["repoPath"])
	}
}
