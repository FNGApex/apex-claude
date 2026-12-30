package swarmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"apex/internal/swarm"
)

func runRepoTestGit(t *testing.T, dir string, args ...string) string {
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

func initSwarmdTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runRepoTestGit(t, dir, "init", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRepoTestGit(t, dir, "add", "README.md")
	runRepoTestGit(t, dir, "commit", "-m", "initial")
	return dir, runRepoTestGit(t, dir, "rev-parse", "HEAD")
}

func cloneSwarmdTestRepo(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "clone")
	cmd := exec.Command("git", "clone", "--no-local", src, dst)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v\n%s", err, string(out))
	}
	return dst
}

func startRepoTestDaemon(t *testing.T, defaultRepo string) (*Daemon, *swarm.Client) {
	t.Helper()
	d, err := New(Config{
		StateDir:        t.TempDir(),
		DefaultRepoPath: defaultRepo,
		Token:           "secret-repo-rpc-token",
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start daemon: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, swarm.NewClient(d.Info())
}

func TestRepoBundleAuthAndHITLIsolation(t *testing.T) {
	repoA, _ := initSwarmdTestRepo(t)
	d, _ := startRepoTestDaemon(t, repoA)

	methods := []string{"repo.info", "repo.bundle.push", "repo.bundle.fetch"}

	// 1. Unauthenticated and wrong-token HTTP POST /rpc must be rejected with 401.
	for _, method := range methods {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  map[string]any{},
		})
		for _, authHeader := range []string{"", "Bearer wrong-token"} {
			req, err := http.NewRequest(http.MethodPost, d.URL()+"/rpc", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s (auth=%q): status=%d, want 401", method, authHeader, resp.StatusCode)
			}
		}
	}

	// 2. dispatchHITL must refuse all repo.* methods.
	for _, method := range methods {
		if _, rpcErr := d.dispatchHITL(context.Background(), method, json.RawMessage(`{}`)); rpcErr == nil || rpcErr.Code != -32601 {
			t.Fatalf("dispatchHITL(%s) = %+v, want -32601", method, rpcErr)
		}
		if _, rpcErr := d.dispatch(context.Background(), method, json.RawMessage(`{}`), true); rpcErr == nil || rpcErr.Code != -32601 {
			t.Fatalf("dispatch(trustedHITL=true, %s) = %+v, want -32601", method, rpcErr)
		}
	}

	// 3. MCP tool list must never expose repo.* tools.
	for _, role := range []string{
		swarm.RoleHITL,
		swarm.RoleSwarmOrchestrator,
		swarm.RoleFeatureOrchestrator,
		swarm.RoleSwarmWorker,
		swarm.RoleMergeResolver,
		swarm.RoleHardwareWatchdog,
	} {
		for _, tool := range roleAllowedTools(role) {
			if strings.HasPrefix(tool, "repo.") || strings.HasPrefix(tool, "repo_") ||
				strings.Contains(tool, "_repo_") || strings.HasSuffix(tool, "_repo") ||
				strings.Contains(tool, "bundle") {
				t.Fatalf("role %s unexpectedly exposes MCP tool %q", role, tool)
			}
		}
	}
}

func TestRepoInfoAllowlistAndSafeErrors(t *testing.T) {
	ctx := context.Background()
	defaultRepo, defaultRoot := initSwarmdTestRepo(t)
	swarmRepo, swarmRoot := initSwarmdTestRepo(t)
	unservedRepo, _ := initSwarmdTestRepo(t)

	_, client := startRepoTestDaemon(t, defaultRepo)

	// 1. Default repo (omitted repoPath) succeeds.
	var info swarm.GitRepoInfo
	if err := client.Call(ctx, "repo.info", map[string]any{}, &info); err != nil {
		t.Fatalf("repo.info default: %v", err)
	}
	if !slices.Equal(info.RootCommits, []string{defaultRoot}) || info.HeadBranch != "master" {
		t.Fatalf("unexpected default repo.info: %+v", info)
	}

	// 2. RPC-created live swarm paths are visible only to repo.info.
	if err := client.Call(ctx, "swarm.create", map[string]any{
		"title": "live swarm", "repoPaths": []string{swarmRepo}, "autoStart": false,
	}, nil); err != nil {
		t.Fatal(err)
	}
	var swarmInfo swarm.GitRepoInfo
	if err := client.Call(ctx, "repo.info", map[string]any{"repoPath": swarmRepo}, &swarmInfo); err != nil {
		t.Fatalf("repo.info live swarm repo: %v", err)
	}
	if !slices.Equal(swarmInfo.RootCommits, []string{swarmRoot}) {
		t.Fatalf("unexpected swarm repo.info: %+v", swarmInfo)
	}
	checkBundleDenial(t, client, swarmRepo, "repository is not allowed on this host")

	// 3. Unserved repo must be rejected with safe error text (no path, no git stderr, no token).
	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{"repo.info", map[string]any{"repoPath": unservedRepo}},
		{"repo.bundle.fetch", map[string]any{"repoPath": unservedRepo, "branch": "master"}},
		{"repo.bundle.push", map[string]any{"repoPath": unservedRepo, "branch": "master", "bundleBase64": "YWJjZA=="}},
	} {
		err := client.Call(ctx, tc.method, tc.params, nil)
		if err == nil {
			t.Fatalf("%s on unserved repo succeeded", tc.method)
		}
		msg := err.Error()
		if !strings.Contains(msg, "repository is not allowed on this host") {
			t.Fatalf("%s unexpected error: %q", tc.method, msg)
		}
		if strings.Contains(msg, unservedRepo) || strings.Contains(msg, "secret-repo-rpc-token") || strings.Contains(msg, "fatal:") {
			t.Fatalf("%s leaked sensitive detail in error: %q", tc.method, msg)
		}
	}

	// 4. Symlink pointing to unserved repo must also be rejected.
	linkPath := filepath.Join(t.TempDir(), "escape-link")
	linkErr := os.Symlink(unservedRepo, linkPath)
	if linkErr != nil && runtime.GOOS == "windows" {
		linkErr = exec.Command("cmd", "/c", "mklink", "/J", linkPath, unservedRepo).Run()
	}
	if linkErr == nil {
		if err := client.Call(ctx, "repo.info", map[string]any{"repoPath": linkPath}, nil); err == nil || !strings.Contains(err.Error(), "repository is not allowed on this host") {
			t.Fatalf("symlink escape error = %v, want safe not-allowed error", err)
		}
	}

	// 5. Daemon with empty allowlist must fail closed.
	_, emptyClient := startRepoTestDaemon(t, "")
	if err := emptyClient.Call(ctx, "repo.info", map[string]any{"repoPath": defaultRepo}, nil); err == nil || !strings.Contains(err.Error(), "repository is not allowed on this host") {
		t.Fatalf("empty allowlist repo.info = %v, want not-allowed", err)
	}

	// 6. Malicious branch names and unknown params must be rejected safely.
	if err := client.Call(ctx, "repo.bundle.fetch", map[string]any{"branch": "--upload-pack=evil"}, nil); err == nil || !strings.Contains(err.Error(), "invalid branch name") {
		t.Fatalf("malicious branch fetch = %v", err)
	}
	if err := client.Call(ctx, "repo.info", map[string]any{"unexpectedField": "boom"}, nil); err == nil || !strings.Contains(err.Error(), "invalid params") {
		t.Fatalf("unknown field = %v", err)
	}
}

func checkBundleDenial(t *testing.T, client *swarm.Client, path, want string) {
	t.Helper()
	for _, method := range []string{"repo.bundle.push", "repo.bundle.fetch"} {
		params := map[string]string{"repoPath": path, "branch": "master"}
		if method == "repo.bundle.push" {
			params["bundleBase64"] = "YWJjZA=="
		}
		err := client.Call(t.Context(), method, params, nil)
		var rpc *swarm.RPCError
		if !errors.As(err, &rpc) || rpc.Code != -32000 || rpc.Message != want || len(rpc.Data) != 0 {
			t.Fatalf("%s: got %v, want %q", method, err, want)
		}
	}
}

func TestRepoBundleMetadataContainment(t *testing.T) {
	repo, _ := initSwarmdTestRepo(t)
	_, before := startRepoTestDaemon(t, repo)
	// Change the approved worktree to one with external Git metadata.
	external := filepath.Join(t.TempDir(), "external")
	runRepoTestGit(t, repo, "init", "--separate-git-dir", external)
	runRepoTestGit(t, repo, "rev-parse", "--verify", "HEAD")
	checkBundleDenial(t, before, repo, "repository is not allowed on this host")
	_, after := startRepoTestDaemon(t, repo)
	checkBundleDenial(t, after, repo, "repository is not allowed on this host")
}

func TestRepoBundleExternalCommonDir(t *testing.T) {
	main, _ := initSwarmdTestRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	runRepoTestGit(t, main, "worktree", "add", "--detach", linked)
	// Move only the private gitdir under the linked root. Keep commondir
	// pointing at the main repo so checking the private gitdir alone fails.
	private := runRepoTestGit(t, linked, "rev-parse", "--absolute-git-dir")
	local := filepath.Join(linked, "metadata")
	if err := os.Rename(private, local); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: metadata\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "commondir"), []byte(filepath.ToSlash(filepath.Join(main, ".git"))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRepoTestGit(t, linked, "rev-parse", "--verify", "HEAD")
	_, client := startRepoTestDaemon(t, linked)
	checkBundleDenial(t, client, linked, "repository is not allowed on this host")
}

func TestRepoBundleAdmission(t *testing.T) {
	repo, _ := initSwarmdTestRepo(t)
	d, c := startRepoTestDaemon(t, repo)
	const limited = "repository transfer limit reached; try again later"
	now := time.Now()
	if !d.transfers.acquire(now) || !d.transfers.acquire(now) {
		t.Fatal("expected two available transfer slots")
	}
	checkBundleDenial(t, c, repo, limited)
	d.transfers.release()
	d.transfers.release()

	// Failed pushes consume the same rate budget as fetches and release
	// their execution slot on every early return.
	for i := 2; i < len(d.transfers.attempts); i++ {
		err := c.Call(t.Context(), "repo.bundle.push", map[string]string{"branch": "master"}, nil)
		if err == nil || !strings.Contains(err.Error(), "bundleBase64 is required") {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	checkBundleDenial(t, c, repo, limited)
	if d.transfers.acquire(now.Add(time.Minute-time.Nanosecond)) || !d.transfers.acquire(now.Add(time.Minute)) {
		t.Fatal("expected admission to resume at sliding window boundary")
	}
	d.transfers.release()
	_, other := startRepoTestDaemon(t, repo)
	if err := other.Call(t.Context(), "repo.bundle.fetch", map[string]string{"branch": "master"}, nil); err != nil {
		t.Fatalf("another daemon shared admission state: %v", err)
	}
}

func TestRepoBundlePushAndFetchRPC(t *testing.T) {
	ctx := context.Background()
	repoA, baseSHA := initSwarmdTestRepo(t)
	repoB := cloneSwarmdTestRepo(t, repoA)

	// Create branch feat/rpc-test in repoA.
	runRepoTestGit(t, repoA, "checkout", "-b", "feat/rpc-test")
	if err := os.WriteFile(filepath.Join(repoA, "rpc.txt"), []byte("rpc bundle test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRepoTestGit(t, repoA, "add", "rpc.txt")
	runRepoTestGit(t, repoA, "commit", "-m", "rpc test commit")
	featSHA := runRepoTestGit(t, repoA, "rev-parse", "HEAD")

	_, clientA := startRepoTestDaemon(t, repoA)
	_, clientB := startRepoTestDaemon(t, repoB)

	// 1. Fetch incremental bundle from daemon A via repo.bundle.fetch.
	var fetched repoBundleFetchResult
	if err := clientA.Call(ctx, "repo.bundle.fetch", map[string]any{
		"branch":     "feat/rpc-test",
		"baseCommit": baseSHA,
	}, &fetched); err != nil {
		t.Fatalf("repo.bundle.fetch: %v", err)
	}
	if fetched.Branch != "feat/rpc-test" || fetched.Commit != featSHA || fetched.BundleBase64 == "" || fetched.Bytes <= 0 {
		t.Fatalf("unexpected fetch result: %+v", fetched)
	}

	// 2. Push fetched bundle to daemon B via repo.bundle.push.
	repoBHeadBefore := runRepoTestGit(t, repoB, "rev-parse", "HEAD")
	var pushed swarm.GitBundleImport
	if err := clientB.Call(ctx, "repo.bundle.push", map[string]any{
		"branch":       "feat/rpc-test",
		"bundleBase64": fetched.BundleBase64,
	}, &pushed); err != nil {
		t.Fatalf("repo.bundle.push: %v", err)
	}
	if pushed.Branch != "feat/rpc-test" || pushed.Commit != featSHA || !strings.HasPrefix(pushed.QuarantineRef, swarm.QuarantineRefPrefix+"feat/rpc-test/") {
		t.Fatalf("unexpected push result: %+v", pushed)
	}
	if got := runRepoTestGit(t, repoB, "rev-parse", pushed.QuarantineRef); got != featSHA {
		t.Fatalf("repoB quarantine ref commit = %s, want %s", got, featSHA)
	}
	if got := runRepoTestGit(t, repoB, "rev-parse", "HEAD"); got != repoBHeadBefore {
		t.Fatalf("repoB HEAD moved: %s != %s", got, repoBHeadBefore)
	}

	// Scoped imports bind the known branch tip to an exact fast-forward-only host ref.
	scoped := map[string]any{"branch": fetched.Branch, "bundleBase64": fetched.BundleBase64, "hostId": "paired"}
	for _, tc := range []struct{ host, sha string }{
		{"paired", ""}, {"../escape", featSHA}, {"nested/id", featSHA}, {"paired", baseSHA}, {"", featSHA},
	} {
		scoped["hostId"], scoped["expectedCommit"] = tc.host, tc.sha
		if err := clientB.Call(ctx, "repo.bundle.push", scoped, nil); err == nil || strings.Contains(err.Error(), repoB) {
			t.Fatalf("invalid scoped import %+v: %v", tc, err)
		}
	}
	scoped["hostId"], scoped["expectedCommit"] = "paired", featSHA
	if err := clientB.Call(ctx, "repo.bundle.push", scoped, &pushed); err != nil || pushed.QuarantineRef != "refs/apex-fleet/paired/feat/rpc-test" || pushed.Commit != featSHA {
		t.Fatalf("scoped push: %+v, %v", pushed, err)
	}
	var retry swarm.GitBundleImport
	if err := clientB.Call(ctx, "repo.bundle.push", scoped, &retry); err != nil || retry != pushed {
		t.Fatalf("repeated scoped push: %+v %v", retry, err)
	}
	runRepoTestGit(t, repoA, "commit", "--allow-empty", "-m", "advance")
	var next repoBundleFetchResult
	if err := clientA.Call(ctx, "repo.bundle.fetch", map[string]any{
		"branch": fetched.Branch, "baseCommit": featSHA,
	}, &next); err != nil {
		t.Fatal(err)
	}
	advance := map[string]any{"branch": next.Branch, "bundleBase64": next.BundleBase64, "hostId": "paired", "expectedCommit": next.Commit}
	if err := clientB.Call(ctx, "repo.bundle.push", advance, &retry); err != nil || retry.Commit != next.Commit || retry.QuarantineRef != pushed.QuarantineRef {
		t.Fatalf("advance: %+v %v", retry, err)
	}
	if err := clientB.Call(ctx, "repo.bundle.push", scoped, nil); err == nil || !strings.Contains(err.Error(), "non-fast-forward") || strings.Contains(err.Error(), repoB) {
		t.Fatalf("rewind: %v", err)
	}
	if runRepoTestGit(t, repoB, "rev-parse", pushed.QuarantineRef) != next.Commit ||
		runRepoTestGit(t, repoB, "rev-parse", "HEAD") != repoBHeadBefore ||
		runRepoTestGit(t, repoB, "rev-parse", "refs/heads/master") != baseSHA ||
		runRepoTestGit(t, repoB, "status", "--porcelain") != "" {
		t.Fatal("rewind moved quarantine or sync changed checkout")
	}

	// 3. Oversized base64 push must be rejected BEFORE decoding with safe error.
	origLimit := repoBundleMaxBytes
	repoBundleMaxBytes = 128
	t.Cleanup(func() { repoBundleMaxBytes = origLimit })

	bigB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("A"), 256))
	if err := clientB.Call(ctx, "repo.bundle.push", map[string]any{
		"branch":       "feat/rpc-test",
		"bundleBase64": bigB64,
	}, nil); err == nil || !strings.Contains(err.Error(), "bundle exceeds size limit") {
		t.Fatalf("oversize push = %v, want bundle exceeds size limit", err)
	}
}

func TestRepoBundleStorageAfterApproval(t *testing.T) {
	repo, _ := initSwarmdTestRepo(t)
	other := cloneSwarmdTestRepo(t, repo)
	_, client := startRepoTestDaemon(t, repo)
	path := filepath.Join(repo, ".git", "objects", "info", "alternates")
	data := filepath.ToSlash(filepath.Join(other, ".git", "objects")) + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	checkBundleDenial(t, client, repo, "repository is not allowed on this host")
}
