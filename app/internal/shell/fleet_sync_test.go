package shell

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

func TestFleetSyncBranchLoopback(t *testing.T) {
	local, root := initFleetTestRepo(t)
	remote := cloneFleetTestRepo(t, local)
	d, err := swarmd.New(swarmd.Config{StateDir: t.TempDir(), DefaultRepoPath: remote, Token: "sync-test-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	svc := newFleetGitTestService(t, "paired", d.URL(), d.Info().Token)

	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "unpushed")
	tip := runFleetTestGit(t, local, "rev-parse", "HEAD")
	req := FleetSyncBranchRequest{HostID: "paired", RepoPath: local, Direction: "push", Branch: "master"}
	result, err := svc.SyncFleetBranch(req)
	if err != nil || !result.OK || result.CommitSHA != tip || result.QuarantineRef != "refs/apex-fleet/paired/master" || result.Branch != "master" || strings.Contains(result.Summary, local) {
		t.Fatalf("push: %+v %v", result, err)
	}
	if runFleetTestGit(t, remote, "rev-parse", result.QuarantineRef) != tip || runFleetTestGit(t, remote, "rev-parse", "HEAD") != root {
		t.Fatal("push changed HEAD or failed to create quarantine ref")
	}
	if retry, err := svc.SyncFleetBranch(req); err != nil || retry != result {
		t.Fatalf("push retry: %+v %v", retry, err)
	}
	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "advance")
	tip = runFleetTestGit(t, local, "rev-parse", "HEAD")
	if next, err := svc.SyncFleetBranch(req); err != nil || !next.OK || next.CommitSHA != tip || next.QuarantineRef != result.QuarantineRef {
		t.Fatalf("advance push: %+v %v", next, err)
	}
	if runFleetTestGit(t, remote, "rev-parse", result.QuarantineRef) != tip ||
		runFleetTestGit(t, remote, "rev-parse", "HEAD") != root || runFleetTestGit(t, remote, "status", "--porcelain") != "" {
		t.Fatal("push failed to advance quarantine or changed checkout")
	}
	runFleetTestGit(t, remote, "branch", "feat/result")
	req.Direction, req.Branch = "fetch", "feat/result"
	result, err = svc.SyncFleetBranch(req)
	if err != nil || !result.OK || result.CommitSHA != root || result.QuarantineRef != "refs/apex-fleet/paired/feat/result" {
		t.Fatalf("fetch: %+v %v", result, err)
	}
	if retry, err := svc.SyncFleetBranch(req); err != nil || retry != result {
		t.Fatalf("fetch retry: %+v %v", retry, err)
	}
	if runFleetTestGit(t, local, "rev-parse", result.QuarantineRef) != root || runFleetTestGit(t, local, "rev-parse", "HEAD") != tip {
		t.Fatal("fetch changed HEAD or failed to create quarantine ref")
	}
}

type fleetSyncEvents struct{ changes atomic.Int32 }

func (e *fleetSyncEvents) Emit(event string, _ any) {
	if event == EventSwarmChanged {
		e.changes.Add(1)
	}
}

func TestFleetSyncBranchCreateOrdering(t *testing.T) {
	local, root := initFleetTestRepo(t)
	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "local change")
	tip := runFleetTestGit(t, local, "rev-parse", "HEAD")
	const remotePath = "/srv/project"
	const ref = "refs/apex-fleet/paired/master"
	for _, route := range []string{"auto", "paired"} {
		t.Run(route, func(t *testing.T) {
			remote := cloneFleetTestRepo(t, local)
			runFleetTestGit(t, remote, "update-ref", "refs/heads/master", root)
			var pushes atomic.Int32
			var audit bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&audit, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			self := newFakeFleetHostServer(t, fakeFleetHostConfig{
				token: "self-secret", hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
			})
			peer := newFakeFleetHostServer(t, fakeFleetHostConfig{
				hostInfo: healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, remotePath),
				repoInfo: &swarm.GitRepoInfo{RepoPath: remotePath, HeadCommit: root, RootCommits: []string{root}, HeadBranch: "master"},
				onCreateParams: func(params map[string]any) {
					if pushes.Load() != 7 || fmt.Sprint(params["repoPaths"]) != "["+remotePath+"]" || params["rootThreadId"] != nil || params["syncBranch"] != nil {
						t.Errorf("unexpected create after %d pushes: %v", pushes.Load(), params)
					}
				},
			})
			// Serve the standard fake peer with a controlled bundle acknowledgement.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/rpc" {
					peer.srv.Config.Handler.ServeHTTP(w, r)
					return
				}
				var rpc struct {
					ID     int64
					Method string
					Params json.RawMessage
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil || json.Unmarshal(raw, &rpc) != nil {
					t.Error("invalid request")
					return
				}
				encodedLocal, _ := json.Marshal(local)
				if strings.Contains(string(raw), string(encodedLocal)) {
					t.Error("local path leaked to remote")
				}
				if rpc.Method == "swarm.create" || rpc.Method == "swarm.get" {
					var params struct{ SwarmID string }
					if json.Unmarshal(rpc.Params, &params) != nil || !swarm.IsSafeSwarmID(params.SwarmID) {
						t.Error("missing generated swarm ID")
					}
					forged := swarm.SwarmSnapshot{SwarmID: params.SwarmID, RepoPaths: []string{remotePath}}
					switch pushes.Load() {
					case 3:
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"untrusted /private/path"}}`, rpc.ID)
						return
					case 4:
						forged.SwarmID = "forged"
					case 5:
						forged.RepoPaths = nil
					case 6:
						if route == "auto" && rpc.Method == "swarm.create" {
							// An incomplete response triggers swarm.get recovery.
							fmt.Fprint(w, "{")
							return
						}
						forged.RepoPaths = []string{remotePath, "/private/extra"}
					}
					if pushes.Load() < 7 {
						_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": forged})
						return
					}
				}
				if rpc.Method != "repo.bundle.push" {
					r.Body = io.NopCloser(bytes.NewReader(raw))
					peer.srv.Config.Handler.ServeHTTP(w, r)
					return
				}
				var p struct{ Branch, RepoPath, HostID, ExpectedCommit, BundleBase64 string }
				if json.Unmarshal(rpc.Params, &p) != nil || p.HostID != "paired" || p.Branch != "master" || p.RepoPath != remotePath || p.ExpectedCommit != tip {
					t.Error("unexpected push request")
				}
				data, err := base64.StdEncoding.DecodeString(p.BundleBase64)
				if err != nil || len(data) == 0 {
					t.Error("missing bundle")
				}
				ack := swarm.GitBundleImport{Branch: p.Branch, Commit: tip, Bytes: int64(len(data)), QuarantineRef: ref}
				switch pushes.Add(1) {
				case 1:
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":%q}}`, rpc.ID, peer.token+" "+local+" /private/file")
					return
				case 2:
					if route == "paired" {
						ack.QuarantineRef = ref + "/unexpected"
						break
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"repository is not allowed on this host"}}`, rpc.ID)
					return
				default:
					ack, err = swarm.ImportBranchBundle(r.Context(), remote, p.Branch, data, swarm.GitBundleImportOptions{
						HostID: p.HostID, ExpectedCommit: p.ExpectedCommit,
					})
					if err != nil {
						t.Errorf("import before create: %v", err)
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": ack})
			}))
			t.Cleanup(srv.Close)
			svc := newRouterTestService(t, self, []storedSwarmHost{{ID: "paired", Name: "linux", Mode: "lan", URL: srv.URL, Token: peer.token, DefaultRepoPath: remotePath}})
			events := &fleetSyncEvents{}
			svc.emitter = events
			req := CreateSwarmRequest{Title: "Sync", RootThreadID: "local-thread", RepoPaths: []string{local}, SyncBranch: true, WorkloadClass: "linux_dev"}
			for attempt := int32(1); attempt <= 2; attempt++ {
				_, err := svc.CreateSwarmOnHost(route, req)
				if route == "auto" && attempt == 2 && (err != errFleetRepoApproval || !strings.Contains(err.Error(), "--repo")) {
					t.Fatalf("missing --repo hint before %s launch: %v", route, err)
				}
				if err == nil || strings.Contains(err.Error(), local) || strings.Contains(err.Error(), peer.token) || strings.Contains(err.Error(), "/private") ||
					pushes.Load() != attempt || peer.createN.Load() != 0 || self.createN.Load() != 0 {
					t.Fatalf("failed push %d: %v, pushes=%d, creates=%d", attempt, err, pushes.Load(), peer.createN.Load())
				}
			}
			// Creation fails after a real import. Retrying must reuse that tip.
			if _, err := svc.CreateSwarmOnHost(route, req); err != errFleetSyncCreate ||
				runFleetTestGit(t, remote, "rev-parse", ref) != tip || runFleetTestGit(t, remote, "rev-parse", "HEAD") != root {
				t.Fatalf("expected failed creation after successful push: %v", err)
			}
			if got := audit.String(); strings.Count(got, `"msg":"fleet bundle transfer audit","destination":"remote","ok":false`) != 2 ||
				strings.Count(got, `"msg":"fleet bundle transfer audit","destination":"remote","ok":true`) != 1 ||
				strings.Contains(got, "master") || strings.Contains(got, "paired") || strings.Contains(got, "/private") || strings.Contains(got, peer.token) {
				t.Fatalf("unexpected transfer audit before retry: %s", got)
			}
			for attempt := int32(4); attempt <= 6; attempt++ {
				if snap, err := svc.CreateSwarmOnHost(route, req); err != errFleetSyncCreate || snap.SwarmID != "" || pushes.Load() != attempt {
					t.Fatalf("forged launch %d: %+v, err=%v", attempt, snap, err)
				}
			}
			svc.mu.RLock()
			cached := len(svc.swarmHosts) + len(svc.swarmRepos) + len(svc.roots)
			svc.mu.RUnlock()
			if cached != 0 || events.changes.Load() != 0 {
				t.Fatal("failed or forged launches must not be cached or emitted")
			}
			snap, err := svc.CreateSwarmOnHost(route, req)
			p := snap.Placement
			if err != nil || peer.createN.Load() != 1 || self.createN.Load() != 0 || p == nil || p.CommitsMatch == nil || *p.CommitsMatch ||
				p.LocalHeadCommit != tip || p.RemoteHeadCommit != root || !strings.Contains(p.RepoSyncNote, ref) || !strings.Contains(p.RepoSyncNote, "unchanged") {
				t.Fatalf("sync placement = %+v, err=%v", p, err)
			}
			for i := 7; i < len(svc.fleetSyncAttempts); i++ {
				if err := svc.reserveFleetSync(time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			for _, direction := range []string{"push", "fetch"} {
				_, err := svc.SyncFleetBranch(FleetSyncBranchRequest{HostID: "paired", RepoPath: local, Branch: "master", Direction: direction})
				if err == nil || !strings.Contains(err.Error(), "rate limit") {
					t.Fatalf("shared rate limit: %v", err)
				}
			}
			if err := svc.reserveFleetSync(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFleetSyncMismatchRequiresOriginalPlacement(t *testing.T) {
	local, root := initFleetTestRepo(t)
	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "unpushed")
	tip := runFleetTestGit(t, local, "rev-parse", "HEAD")
	const repo = "/srv/project"
	self := newFakeFleetHostServer(t, fakeFleetHostConfig{
		token: "self-secret", hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
	})
	peer := newFakeFleetHostServer(t, fakeFleetHostConfig{
		hostInfo: healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, repo),
	})
	original := swarm.GitRepoInfo{RepoPath: repo, HeadCommit: root, HeadBranch: "master", RootCommits: []string{root}}
	var paired atomic.Pointer[swarm.GitRepoInfo]
	paired.Store(&original)
	var pushes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			peer.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var rpc struct {
			ID     int64
			Method string
			Params struct{ Branch, RepoPath, ExpectedCommit, BundleBase64 string }
		}
		if json.Unmarshal(raw, &rpc) != nil {
			t.Error("invalid request")
			return
		}
		var result any
		switch rpc.Method {
		case "repo.info":
			result = paired.Load()
		case "repo.bundle.push":
			pushes.Add(1)
			p := rpc.Params
			data, err := base64.StdEncoding.DecodeString(p.BundleBase64)
			if err != nil || len(data) == 0 || p.Branch != "master" || p.ExpectedCommit != tip || p.RepoPath != repo {
				t.Error("unexpected placement push")
			}
			result = swarm.GitBundleImport{Branch: p.Branch, Commit: tip, Bytes: int64(len(data)), QuarantineRef: "refs/apex-fleet/paired/master"}
		default:
			r.Body = io.NopCloser(bytes.NewReader(raw))
			peer.srv.Config.Handler.ServeHTTP(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	svc := newRouterTestService(t, self, []storedSwarmHost{{ID: "paired", Name: "linux", Mode: "lan", URL: srv.URL, Token: peer.token, DefaultRepoPath: repo}})
	snap, err := svc.CreateSwarmOnHost("auto", CreateSwarmRequest{Title: "Mismatch", RepoPaths: []string{local}, WorkloadClass: "linux_dev"})
	if err != nil || snap.Placement == nil || snap.Placement.CommitsMatch == nil || *snap.Placement.CommitsMatch {
		t.Fatalf("missing mismatch: %+v %v", snap.Placement, err)
	}
	req := FleetSyncBranchRequest{Direction: "push", HostID: "paired", RepoPath: local, ExpectedCommit: tip, ExpectedSwarmID: snap.SwarmID}
	reject := func(reason string, request FleetSyncBranchRequest) {
		t.Helper()
		if _, err := svc.SyncFleetBranch(request); err == nil || pushes.Load() != 0 {
			t.Fatalf("accepted %s or sent bundle: %v", reason, err)
		}
	}
	bad := req
	bad.ExpectedSwarmID = "other"
	reject("unknown swarm", bad)
	bad = req
	bad.ExpectedCommit = root
	reject("wrong commit", bad)
	runFleetTestGit(t, local, "branch", "alias")
	runFleetTestGit(t, local, "symbolic-ref", "HEAD", "refs/heads/alias")
	reject("different branch at same SHA", req)
	runFleetTestGit(t, local, "update-ref", "--no-deref", "HEAD", tip)
	reject("detached HEAD", req)
	runFleetTestGit(t, local, "symbolic-ref", "HEAD", "refs/heads/master")
	changed := original
	changed.HeadCommit = tip
	paired.Store(&changed)
	reject("changed paired HEAD", req)
	other := original
	other.RootCommits = []string{root, strings.Repeat("a", 40)}
	paired.Store(&other)
	reject("changed roots with shared ancestry", req)
	otherPath := original
	otherPath.RepoPath = "/srv/other"
	svc.hosts.mu.Lock()
	svc.hosts.findLocked("paired").stored.DefaultRepoPath = otherPath.RepoPath
	svc.hosts.mu.Unlock()
	paired.Store(&otherPath)
	reject("reconfigured paired repository", req)
	svc.hosts.mu.Lock()
	svc.hosts.findLocked("paired").stored.DefaultRepoPath = repo
	svc.hosts.mu.Unlock()
	paired.Store(&original)
	if res, err := svc.SyncFleetBranch(req); err != nil || pushes.Load() != 1 || !res.OK || res.CommitSHA != tip || res.Branch != "master" {
		t.Fatalf("matched placement: %+v %v", res, err)
	}
}

func TestFleetSyncBranchInvalidInputs(t *testing.T) {
	svc := &SwarmService{stateDir: t.TempDir()}
	for _, req := range []FleetSyncBranchRequest{
		{Direction: "fetch", HostID: "paired"},
		{Direction: "push", HostID: "paired"},
		{Direction: "fetch", HostID: "paired", Branch: "master", ExpectedCommit: strings.Repeat("f", 40)},
		{Direction: "push", HostID: "paired", ExpectedCommit: "short"},
		{Direction: "push", HostID: "paired", ExpectedCommit: strings.Repeat("a", 40)},
		{Direction: "push", HostID: "paired", ExpectedSwarmID: "created"},
		{Direction: "push", HostID: "paired", ExpectedSwarmID: "created", ExpectedCommit: strings.Repeat("a", 40), Branch: "master"},
		{Direction: "push", HostID: "local", Branch: "master"},
		{Direction: "push", HostID: "paired", Branch: "refs/heads/master"},
		{Direction: "push", HostID: "../bad", Branch: "master"},
		{Direction: "pull", HostID: "paired", Branch: "master"},
	} {
		req.RepoPath = svc.stateDir
		if _, err := svc.SyncFleetBranch(req); err == nil {
			t.Fatalf("accepted invalid request: %+v", req)
		}
	}
	if !svc.fleetSyncAttempts[0].IsZero() {
		t.Fatal("invalid request reached host lookup")
	}
}

func TestFleetSyncBranchRejectsPeerMetadata(t *testing.T) {
	local, root := initFleetTestRepo(t)
	const pairedPath = "/srv/repo"
	for _, bad := range []swarm.GitRepoInfo{
		{RepoPath: "/srv/other", HeadCommit: root, RootCommits: []string{root}},
		{RepoPath: pairedPath, HeadCommit: root, RootCommits: []string{strings.Repeat("a", 40)}},
		{RepoPath: pairedPath, HeadCommit: root, RootCommits: []string{root, "malformed"}},
		{RepoPath: pairedPath, HeadCommit: "secret", RootCommits: []string{root}},
		{RepoPath: pairedPath, HeadCommit: root, RootCommits: []string{root}, HeadBranch: "../../secret"},
	} {
		peer := newFakeFleetHostServer(t, fakeFleetHostConfig{repoInfo: &bad})
		svc := newRouterTestService(t, nil, []storedSwarmHost{{ID: "paired", Name: "paired", URL: peer.srv.URL, Token: peer.token, Mode: "lan", DefaultRepoPath: pairedPath}})
		_, err := svc.SyncFleetBranch(FleetSyncBranchRequest{Direction: "fetch", HostID: "paired", RepoPath: local, Branch: "master"})
		if err == nil || strings.Contains(err.Error(), local) || strings.Contains(err.Error(), "secret") || peer.callCount("repo.bundle.fetch") != 0 {
			t.Fatalf("unsafe peer accepted or reflected: %v", err)
		}
	}
}

func TestFleetSyncFetchRejectsChangedHeadAndSize(t *testing.T) {
	local, root := initFleetTestRepo(t)
	runFleetTestGit(t, local, "commit", "--allow-empty", "-m", "next")
	exp, err := swarm.ExportBranchBundle(context.Background(), local, "master", swarm.GitBundleExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		head string
		size int64
	}{{root, exp.Bytes}, {exp.Commit, exp.Bytes + 1}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var rpc struct {
				ID     int64
				Method string
			}
			if json.NewDecoder(r.Body).Decode(&rpc) != nil {
				return
			}
			var result any
			switch rpc.Method {
			case "repo.info":
				result = swarm.GitRepoInfo{RepoPath: "/srv/repo", HeadBranch: "master", HeadCommit: tc.head, RootCommits: []string{root}}
			case "repo.bundle.fetch":
				result = map[string]any{"branch": "master", "bytes": tc.size, "commit": exp.Commit, "bundleBase64": base64.StdEncoding.EncodeToString(exp.Bundle)}
			default:
				result = map[string]any{"ok": true}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
		}))
		t.Cleanup(srv.Close)
		svc := newFleetGitTestService(t, "paired", srv.URL, "private-fetch-token")
		_, err := svc.SyncFleetBranch(FleetSyncBranchRequest{Direction: "fetch", HostID: "paired", RepoPath: local, Branch: "master"})
		if err == nil || runFleetTestGit(t, local, "for-each-ref", "refs/apex-fleet/") != "" {
			t.Fatalf("accepted inconsistent fetch: %v", err)
		}
	}
}
