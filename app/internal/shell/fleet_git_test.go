package shell

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

func runFleetTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Committer",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initFleetTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runFleetTestGit(t, dir, "init", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("fleet seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFleetTestGit(t, dir, "add", "README.md")
	runFleetTestGit(t, dir, "commit", "-m", "initial fleet commit")
	return dir, runFleetTestGit(t, dir, "rev-parse", "HEAD")
}

func cloneFleetTestRepo(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "clone")
	cmd := exec.Command("git", "clone", "--no-local", src, dst)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}
	return dst
}

func newFleetGitTestService(t *testing.T, hostID, hostURL, hostToken string) *SwarmService {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	svc := &SwarmService{
		stateDir: dir,
		sseCtx:   ctx,
		locks:    newSwarmLockKeeper(),
	}
	if err := svc.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
		doc.Hosts = []storedSwarmHost{{
			ID:    hostID,
			Name:  "paired-host",
			URL:   hostURL,
			Token: hostToken,
			Mode:  "lan",
		}}
		return true
	}); err != nil {
		t.Fatalf("save paired host: %v", err)
	}
	t.Cleanup(func() { svc.stopSwarmHosts() })
	return svc
}

func TestFleetGitRepoInfoAndBranchBundleEndToEnd(t *testing.T) {
	ctx := context.Background()
	localRepo, rootSHA := initFleetTestRepo(t)
	remoteRepo := cloneFleetTestRepo(t, localRepo)

	// Start in-process swarmd serving remoteRepo.
	remoteDaemon, err := swarmd.New(swarmd.Config{
		StateDir:        t.TempDir(),
		DefaultRepoPath: remoteRepo,
		Token:           "fleet-git-secret-token",
	})
	if err != nil {
		t.Fatalf("swarmd.New: %v", err)
	}
	if err := remoteDaemon.Start(ctx); err != nil {
		t.Fatalf("swarmd.Start: %v", err)
	}
	t.Cleanup(func() { _ = remoteDaemon.Close() })

	svc := newFleetGitTestService(t, "host-remote", remoteDaemon.URL(), remoteDaemon.Info().Token)

	// 1. Local and remote GetLocalRepoInfo / GetHostRepoInfo share identical root commit lineage.
	localInfo, err := svc.GetLocalRepoInfo(ctx, localRepo)
	if err != nil {
		t.Fatalf("GetLocalRepoInfo: %v", err)
	}
	remoteInfo, err := svc.GetHostRepoInfo(ctx, "host-remote", "")
	if err != nil {
		t.Fatalf("GetHostRepoInfo: %v", err)
	}
	if !slices.Equal(localInfo.RootCommits, []string{rootSHA}) || !slices.Equal(remoteInfo.RootCommits, localInfo.RootCommits) {
		t.Fatalf("root mismatch: local=%+v remote=%+v", localInfo, remoteInfo)
	}

	// 2. PushBranchToHost: local branch -> remote quarantine ref (remote master/HEAD untouched).
	runFleetTestGit(t, localRepo, "checkout", "-b", "feat/push-branch")
	if err := os.WriteFile(filepath.Join(localRepo, "pushed.txt"), []byte("from local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFleetTestGit(t, localRepo, "add", "pushed.txt")
	runFleetTestGit(t, localRepo, "commit", "-m", "local branch commit")
	pushSHA := runFleetTestGit(t, localRepo, "rev-parse", "HEAD")

	remoteHeadBefore := runFleetTestGit(t, remoteRepo, "rev-parse", "HEAD")
	pushed, err := svc.PushBranchToHost(ctx, "host-remote", localRepo, "", "feat/push-branch", rootSHA)
	if err != nil {
		t.Fatalf("PushBranchToHost: %v", err)
	}
	if pushed.Branch != "feat/push-branch" || pushed.Commit != pushSHA || !strings.HasPrefix(pushed.QuarantineRef, swarm.QuarantineRefPrefix+"feat/push-branch/") {
		t.Fatalf("unexpected PushBranchToHost result: %+v", pushed)
	}
	if got := runFleetTestGit(t, remoteRepo, "rev-parse", pushed.QuarantineRef); got != pushSHA {
		t.Fatalf("remote quarantine ref = %s, want %s", got, pushSHA)
	}
	if got := runFleetTestGit(t, remoteRepo, "rev-parse", "HEAD"); got != remoteHeadBefore {
		t.Fatalf("remote HEAD moved: %s != %s", got, remoteHeadBefore)
	}

	// 3. FetchBranchFromHost: remote branch -> local quarantine ref (local HEAD/branch untouched).
	runFleetTestGit(t, remoteRepo, "checkout", "-b", "feat/fetch-branch")
	if err := os.WriteFile(filepath.Join(remoteRepo, "fetched.txt"), []byte("from remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runFleetTestGit(t, remoteRepo, "add", "fetched.txt")
	runFleetTestGit(t, remoteRepo, "commit", "-m", "remote branch commit")
	fetchSHA := runFleetTestGit(t, remoteRepo, "rev-parse", "HEAD")

	localHeadBefore := runFleetTestGit(t, localRepo, "rev-parse", "HEAD")
	fetched, err := svc.FetchBranchFromHost(ctx, "host-remote", "", localRepo, "feat/fetch-branch", rootSHA)
	if err != nil {
		t.Fatalf("FetchBranchFromHost: %v", err)
	}
	if fetched.Branch != "feat/fetch-branch" || fetched.Commit != fetchSHA || !strings.HasPrefix(fetched.QuarantineRef, swarm.QuarantineRefPrefix+"feat/fetch-branch/") {
		t.Fatalf("unexpected FetchBranchFromHost result: %+v", fetched)
	}
	if got := runFleetTestGit(t, localRepo, "rev-parse", fetched.QuarantineRef); got != fetchSHA {
		t.Fatalf("local quarantine ref = %s, want %s", got, fetchSHA)
	}
	if got := runFleetTestGit(t, localRepo, "rev-parse", "HEAD"); got != localHeadBefore {
		t.Fatalf("local HEAD moved: %s != %s", got, localHeadBefore)
	}

	// 4. Local ExportBranchBundle / ImportBranchBundle helper round-trip.
	exp, err := svc.ExportBranchBundle(ctx, localRepo, "feat/push-branch", rootSHA)
	if err != nil {
		t.Fatalf("ExportBranchBundle: %v", err)
	}
	imp, err := svc.ImportBranchBundle(ctx, remoteRepo, "feat/push-branch", exp.Bundle)
	if err != nil {
		t.Fatalf("ImportBranchBundle: %v", err)
	}
	if imp.Commit != pushSHA || imp.QuarantineRef == pushed.QuarantineRef {
		t.Fatalf("unexpected local import: %+v", imp)
	}
}

func TestFleetGitRedactionAndTamperedHostRejection(t *testing.T) {
	ctx := context.Background()
	localRepo, _ := initFleetTestRepo(t)
	token := "PRIVATE-FLEET-GIT-TOKEN"

	// Fake host that leaks token/URL in responses and errors, and returns tampered commit metadata on fetch.
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "host.info", "ping":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true,"version":"test","pid":1}}`)
		case "repo.info":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"repoPath":%q,"rootCommits":[%q],"headCommit":%q,"headBranch":%q}}`,
				"/repo/"+token, "root-"+srvURL, token, "branch-"+token)
		case "repo.bundle.push":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"echo %s and %s"}}`, token, srvURL)
		case "repo.bundle.fetch":
			// Return a real valid bundle for master, but lie about the commit SHA in JSON metadata.
			exp, err := swarm.ExportBranchBundle(ctx, localRepo, "master", swarm.GitBundleExportOptions{})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"branch":"master","commit":%q,"bundleBase64":%q,"bytes":%d}}`,
				strings.Repeat("f", 40), base64.StdEncoding.EncodeToString(exp.Bundle), exp.Bytes)
		default:
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	svc := newFleetGitTestService(t, "host-leak", srv.URL, token)

	// 1. GetHostRepoInfo must redact token and host URL from all fields.
	info, err := svc.GetHostRepoInfo(ctx, "host-leak", "")
	if err != nil {
		t.Fatalf("GetHostRepoInfo: %v", err)
	}
	raw, _ := json.Marshal(info)
	if strings.Contains(string(raw), token) || strings.Contains(string(raw), srv.URL) {
		t.Fatalf("GetHostRepoInfo leaked secret or URL: %s", raw)
	}

	// 2. PushBranchToHost must redact token and host URL from returned errors.
	_, err = svc.PushBranchToHost(ctx, "host-leak", localRepo, "", "master", "")
	if err == nil {
		t.Fatal("expected error from failing push")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("PushBranchToHost error leaked secret or URL: %q", err.Error())
	}

	// 3. FetchBranchFromHost must reject a tampered host whose metadata SHA doesn't match the bundle
	// AND must leave zero quarantine refs behind.
	if _, err := svc.FetchBranchFromHost(ctx, "host-leak", "", localRepo, "master", ""); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("tampered fetch = %v, want commit mismatch error", err)
	}
	if refs := runFleetTestGit(t, localRepo, "for-each-ref", swarm.QuarantineRefPrefix); refs != "" {
		t.Fatalf("tampered fetch left behind quarantine refs: %q", refs)
	}
}
