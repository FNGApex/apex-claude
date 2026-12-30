package shell

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/mcpbroker"
	"apex/internal/swarm"
)

const (
	fleetPairMarker = "paired-credential-marker"
	fleetPairPath   = "/srv/project"
)

type fleetPairRPC struct {
	ID     int64
	Method string
	Params struct{ SwarmID, Branch, ExpectedCommit, BundleBase64 string }
}

// Only serve loopback RPCs. A nil reply simulates a truncated create response.
func fleetPairService(t *testing.T, root string, reply func(context.Context, fleetPairRPC) any) (*SwarmService, AddSwarmHostRequest) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc fleetPairRPC
		if r.URL.Path != "/rpc" || json.NewDecoder(r.Body).Decode(&rpc) != nil {
			http.NotFound(w, r)
			return
		}
		var result any
		switch rpc.Method {
		case "host.info":
			result = healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, fleetPairPath)
		case "repo.info":
			result = swarm.GitRepoInfo{RepoPath: fleetPairPath, HeadBranch: "master", HeadCommit: root, RootCommits: []string{root}}
		default:
			result = reply(r.Context(), rpc)
		}
		if result != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
		}
	}))
	t.Cleanup(srv.Close)
	host := AddSwarmHostRequest{Name: "linux " + fleetPairMarker, URL: srv.URL, Token: fleetPairMarker, DefaultRepoPath: fleetPairPath}
	svc := newRouterTestService(t, nil, []storedSwarmHost{{
		ID: "paired", Name: host.Name, URL: host.URL, Mode: "lan", Token: host.Token, DefaultRepoPath: host.DefaultRepoPath,
	}})
	return svc, host
}

func (rpc fleetPairRPC) pushResult() swarm.GitBundleImport {
	p := rpc.Params
	data, _ := base64.StdEncoding.DecodeString(p.BundleBase64)
	return swarm.GitBundleImport{
		Branch: p.Branch, Commit: p.ExpectedCommit, Bytes: int64(len(data)), QuarantineRef: "refs/apex-fleet/paired/" + p.Branch,
	}
}

type fleetPairEvents struct {
	snapshot atomic.Pointer[swarm.SwarmSnapshot]
}

func (e *fleetPairEvents) Emit(event string, data any) {
	if event == EventSwarmChanged {
		snap := data.(swarm.SwarmSnapshot)
		e.snapshot.Store(&snap)
	}
}

func TestFleetSyncLaunchProjection(t *testing.T) {
	local, root := initFleetTestRepo(t)
	for _, route := range []string{"paired", "auto", "auto-recovered", "mcp", "mcp-recovered"} {
		t.Run(route, func(t *testing.T) {
			recoverCreate := strings.HasSuffix(route, "-recovered")
			var recovered atomic.Bool
			svc, _ := fleetPairService(t, root, func(_ context.Context, rpc fleetPairRPC) any {
				switch rpc.Method {
				case "repo.bundle.push":
					return rpc.pushResult()
				case "swarm.create":
					if recoverCreate {
						return nil
					}
				case "swarm.get":
					recovered.Store(true)
				default:
					return nil
				}
				return swarm.SwarmSnapshot{
					SwarmID: rpc.Params.SwarmID, RepoPaths: []string{fleetPairPath},
					Title: fleetPairMarker, Backend: fleetPairMarker, CreatedAt: fleetPairMarker,
					HostID: fleetPairMarker, RootThreadID: fleetPairMarker, HostSessionID: fleetPairMarker,
					Lock:        &swarm.SwarmLock{LockID: fleetPairMarker},
					Screenshots: []swarm.Screenshot{{DataURL: fleetPairMarker}},
					Members:     []swarm.Member{{Name: "untrusted member"}},
					Placement:   &swarm.SwarmPlacementInfo{Reason: fleetPairMarker},
				}
			})
			events := &fleetPairEvents{}
			svc.emitter = events
			var got any
			var err error
			if strings.HasPrefix(route, "mcp") {
				m := &SessionManager{swarmSvc: svc, threads: map[string]*thread{"operator": {cwd: local}}}
				got, err = m.SwarmStart(t.Context(), "operator", mcpbroker.SwarmStartArgs{
					Title: "Safe", HostPolicy: "auto", WorkloadClass: "linux_only", RepoPaths: []string{local}, SyncBranch: true,
				})
			} else {
				hostID := strings.TrimSuffix(route, "-recovered")
				got, err = svc.CreateSwarmOnHost(hostID, CreateSwarmRequest{
					Title: "Safe", WorkloadClass: "linux_only", RepoPaths: []string{local}, SyncBranch: true,
				})
			}
			event := events.snapshot.Load()
			if err != nil || event == nil || recovered.Load() != recoverCreate {
				t.Fatalf("launch failed or missing event/recovery: %v", err)
			}
			for _, snap := range []swarm.SwarmSnapshot{got.(swarm.SwarmSnapshot), *event} {
				raw, err := json.Marshal(snap)
				if err != nil || strings.Contains(string(raw), fleetPairMarker) || snap.Title != "Safe" ||
					snap.Backend != swarm.BackendApexSwarmd || snap.HostID != "paired" || snap.SwarmID == "" ||
					snap.Lock != nil || len(snap.Screenshots)+len(snap.Members) != 0 || snap.Placement == nil ||
					!strings.Contains(snap.Placement.RepoSyncNote, "refs/apex-fleet/paired/master") {
					t.Fatalf("unsafe or incomplete launch: %s, %v", raw, err)
				}
			}
			if repos := svc.knownSwarmRepos(event.SwarmID); len(repos) != 1 || repos[0] != fleetPairPath {
				t.Fatalf("unexpected cache: %v", repos)
			}
		})
	}
}

// Simulate completed Git/RPC work racing with replacement. Use an independent
// context here so cancellation alone cannot satisfy the identity checks.
func TestFleetSyncRechecksPairAtSendAndImport(t *testing.T) {
	local, root := initFleetTestRepo(t)
	exp, err := swarm.ExportBranchBundle(t.Context(), local, "master", swarm.GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var pushes atomic.Int32
	fetching := make(chan struct{})
	release := make(chan struct{})
	svc, host := fleetPairService(t, root, func(ctx context.Context, rpc fleetPairRPC) any {
		switch rpc.Method {
		case "repo.bundle.push":
			pushes.Add(1)
			return rpc.pushResult()
		case "repo.bundle.fetch":
			close(fetching)
			select {
			case <-ctx.Done():
				return nil
			case <-release:
			}
			return map[string]any{
				"branch": exp.Branch, "commit": exp.Commit, "bytes": exp.Bytes,
				"bundleBase64": base64.StdEncoding.EncodeToString(exp.Bundle),
			}
		}
		return nil
	})
	client, redact, err := svc.fleetGitHostClient("paired")
	if err != nil {
		t.Fatal(err)
	}
	fetched := make(chan error, 1)
	go func() {
		_, err := svc.fetchFleetBundle(t.Context(), "paired", client, redact, fleetPairPath, local, "master", root,
			swarm.GitBundleImportOptions{HostID: "paired", ExpectedCommit: root})
		fetched <- err
	}()
	select {
	case <-fetching:
	case <-time.After(5 * time.Second):
		t.Fatal("fetch did not start")
	}
	_, err = svc.AddHost(host)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-fetched; err == nil || !strings.Contains(err.Error(), "host changed") ||
		runFleetTestGit(t, local, "for-each-ref", "refs/apex-fleet/") != "" {
		t.Fatalf("stale fetch reached import: %v", err)
	}
	if _, err := svc.pushFleetBundle(t.Context(), "paired", client, redact, fleetPairPath, exp, true); err == nil || pushes.Load() != 0 {
		t.Fatalf("stale export reached peer: %v", err)
	}
}

func TestFleetSyncPairCancellation(t *testing.T) {
	local, root := initFleetTestRepo(t)
	for _, method := range []string{"repo.bundle.fetch", "repo.bundle.push", "swarm.create"} {
		t.Run(method, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			svc, host := fleetPairService(t, root, func(ctx context.Context, rpc fleetPairRPC) any {
				if rpc.Method == method {
					close(started)
					select {
					case <-ctx.Done():
					case <-release:
					}
				} else if rpc.Method == "repo.bundle.push" {
					return rpc.pushResult()
				} else if rpc.Method == "swarm.create" || rpc.Method == "swarm.get" {
					t.Error("stale pairing reached launch or recovery")
				}
				return nil
			})
			done := make(chan error, 1)
			go func() {
				if method == "repo.bundle.fetch" {
					_, err := svc.SyncFleetBranch(FleetSyncBranchRequest{HostID: "paired", Direction: "fetch", Branch: "master", RepoPath: local})
					done <- err
					return
				}
				_, err := svc.CreateSwarmOnHost("auto", CreateSwarmRequest{Title: "Cancel", RepoPaths: []string{local}, SyncBranch: true, WorkloadClass: "linux_only"})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("unexpected early return: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("RPC did not start")
			}
			if method == "repo.bundle.push" {
				if err := svc.RemoveHost("paired"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := svc.AddHost(host); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil || strings.Contains(err.Error(), fleetPairMarker) {
					t.Fatalf("expected safe cancellation: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("operation still waiting for retired peer")
			}
			if runFleetTestGit(t, local, "for-each-ref", "refs/apex-fleet/") != "" {
				t.Fatal("published after cancellation")
			}
		})
	}
}

func TestCreateSwarmAutoLinuxOnlyRejectsOverloadedLocal(t *testing.T) {
	local := newFakeFleetHostServer(t, fakeFleetHostConfig{
		hostInfo: healthyHostInfo("linux", 8, 80, 100, 0.1, 16, []string{"claude"}, ""),
	})
	svc := newRouterTestService(t, local, nil)
	req := swarm.PlacementRequest{WorkloadClass: swarm.WorkloadLinuxOnly}
	if decision, err := svc.SelectFleetHost(req); err != nil || decision.SelectedHostID != "" || decision.FallbackUsed {
		t.Fatalf("strict preview: %+v %v", decision, err)
	}
	m := &SessionManager{swarmSvc: svc, threads: map[string]*thread{"operator": {id: "operator"}}}
	preview, err := m.FleetSelectHost(t.Context(), "operator", mcpbroker.FleetSelectHostArgs{WorkloadClass: "linux_only"})
	if err != nil {
		t.Fatal(err)
	}
	if result := preview.(map[string]any); result["selectedHostId"] != "" || result["fallbackUsed"] != false {
		t.Fatalf("strict MCP preview: %+v", result)
	}
	_, err = svc.CreateSwarmOnHost("auto", CreateSwarmRequest{Title: "Strict", WorkloadClass: "linux_only"})
	if err == nil || !strings.HasPrefix(err.Error(), "no eligible host") || local.createN.Load() != 0 {
		t.Fatalf("strict creation bypassed load limits: %v", err)
	}
}
