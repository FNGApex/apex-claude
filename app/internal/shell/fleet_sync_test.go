package shell

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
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
	req := FleetSyncBranchRequest{HostID: "paired", RepoPath: local, Direction: "push", ExpectedCommit: root}
	if _, err := svc.SyncFleetBranch(req); err == nil {
		t.Fatal("accepted stale placement commit")
	}
	req.ExpectedCommit = tip
	runFleetTestGit(t, local, "update-ref", "--no-deref", "HEAD", tip)
	if _, err := svc.SyncFleetBranch(req); err == nil {
		t.Fatal("accepted detached HEAD")
	}
	runFleetTestGit(t, local, "symbolic-ref", "HEAD", "refs/heads/master")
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
	req.ExpectedCommit = tip
	if next, err := svc.SyncFleetBranch(req); err != nil || !next.OK || next.CommitSHA != tip || next.QuarantineRef != result.QuarantineRef {
		t.Fatalf("advance push: %+v %v", next, err)
	}
	if runFleetTestGit(t, remote, "rev-parse", result.QuarantineRef) != tip ||
		runFleetTestGit(t, remote, "rev-parse", "HEAD") != root || runFleetTestGit(t, remote, "status", "--porcelain") != "" {
		t.Fatal("push failed to advance quarantine or changed checkout")
	}
	runFleetTestGit(t, remote, "branch", "feat/result")
	req.Direction, req.Branch, req.ExpectedCommit = "fetch", "feat/result", ""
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
			self := newFakeFleetHostServer(t, fakeFleetHostConfig{
				token: "self-secret", hostInfo: healthyHostInfo("windows", 8, 80, 20, 16, 32, []string{"claude"}, ""),
			})
			peer := newFakeFleetHostServer(t, fakeFleetHostConfig{
				hostInfo: healthyHostInfo("linux", 16, 150, 10, 48, 64, []string{"claude"}, remotePath),
				repoInfo: &swarm.GitRepoInfo{RepoPath: remotePath, HeadCommit: root, RootCommits: []string{root}, HeadBranch: "master"},
				onCreateParams: func(params map[string]any) {
					if pushes.Load() != 4 || fmt.Sprint(params["repoPaths"]) != "["+remotePath+"]" || params["rootThreadId"] != nil || params["syncBranch"] != nil {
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
				if rpc.Method == "swarm.create" && pushes.Load() == 3 {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"create failed"}}`, rpc.ID)
					return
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
					ack.QuarantineRef = ref + "/unexpected"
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
			req := CreateSwarmRequest{Title: "Sync", RootThreadID: "local-thread", RepoPaths: []string{local}, SyncBranch: true, WorkloadClass: "linux_dev"}
			for attempt := int32(1); attempt <= 2; attempt++ {
				_, err := svc.CreateSwarmOnHost(route, req)
				if err == nil || strings.Contains(err.Error(), local) || strings.Contains(err.Error(), peer.token) || strings.Contains(err.Error(), "/private") ||
					pushes.Load() != attempt || peer.createN.Load() != 0 || self.createN.Load() != 0 {
					t.Fatalf("failed push %d: %v, pushes=%d, creates=%d", attempt, err, pushes.Load(), peer.createN.Load())
				}
			}
			// Creation fails after a real import. Retrying must reuse that tip.
			if _, err := svc.CreateSwarmOnHost(route, req); err == nil || !strings.Contains(err.Error(), "create failed") ||
				runFleetTestGit(t, remote, "rev-parse", ref) != tip || runFleetTestGit(t, remote, "rev-parse", "HEAD") != root {
				t.Fatalf("expected failed creation after successful push: %v", err)
			}
			snap, err := svc.CreateSwarmOnHost(route, req)
			p := snap.Placement
			if err != nil || peer.createN.Load() != 1 || self.createN.Load() != 0 || p == nil || p.CommitsMatch == nil || *p.CommitsMatch ||
				p.LocalHeadCommit != tip || p.RemoteHeadCommit != root || !strings.Contains(p.RepoSyncNote, ref) || !strings.Contains(p.RepoSyncNote, "unchanged") {
				t.Fatalf("sync placement = %+v, err=%v", p, err)
			}
			for i := 4; i < len(svc.fleetSyncAttempts); i++ {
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

func TestFleetSyncBranchInvalidInputs(t *testing.T) {
	svc := &SwarmService{stateDir: t.TempDir()}
	for _, req := range []FleetSyncBranchRequest{
		{Direction: "fetch", HostID: "paired"},
		{Direction: "push", HostID: "paired"},
		{Direction: "fetch", HostID: "paired", Branch: "master", ExpectedCommit: strings.Repeat("f", 40)},
		{Direction: "push", HostID: "paired", ExpectedCommit: "short"},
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
