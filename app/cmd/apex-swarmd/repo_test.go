package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

func repoGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func startRepoFlags(t *testing.T, args ...string) *swarm.Client {
	t.Helper()
	opts, err := parseOptions(args, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := swarmd.New(opts.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return swarm.NewClient(d.Info())
}

func TestRepoFlagsBundleLoopback(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	repoGit(t, src, "init", "-b", "master")
	repoGit(t, src, "commit", "--allow-empty", "-m", "base")
	base := repoGit(t, src, "rev-parse", "HEAD")
	repoGit(t, dst, "clone", "--no-local", src, ".")
	repoGit(t, src, "checkout", "-b", "topic")
	repoGit(t, src, "commit", "--allow-empty", "-m", "tip")
	tip := repoGit(t, src, "rev-parse", "HEAD")

	c := startRepoFlags(t, "--repo", src, "--repo="+dst)
	ctx := t.Context()
	var fetched struct {
		Commit, BundleBase64 string
	}
	if err := c.Call(ctx, "repo.bundle.fetch", map[string]string{"branch": "topic"}, &fetched); err != nil {
		t.Fatal(err)
	}
	if fetched.Commit != tip || fetched.BundleBase64 == "" {
		t.Fatal("fetch did not use first --repo by default")
	}
	var pushed swarm.GitBundleImport
	if err := c.Call(ctx, "repo.bundle.push", map[string]string{
		"repoPath": dst, "branch": "topic", "bundleBase64": fetched.BundleBase64,
		"hostId": "paired", "expectedCommit": tip,
	}, &pushed); err != nil {
		t.Fatal(err)
	}
	if pushed.QuarantineRef != "refs/apex-fleet/paired/topic" ||
		repoGit(t, dst, "rev-parse", pushed.QuarantineRef) != tip || repoGit(t, dst, "rev-parse", "HEAD") != base {
		t.Fatal("second --repo did not receive the isolated quarantine ref")
	}
	var info swarm.GitRepoInfo
	if err := c.Call(ctx, "repo.info", map[string]string{"repoPath": dst}, &info); err != nil || info.HeadCommit != base {
		t.Fatalf("second --repo info: %+v, %v", info, err)
	}
}

func TestRepoFlagsMissingOrInvalid(t *testing.T) {
	repo := t.TempDir()
	repoGit(t, repo, "init", "-b", "master")
	repoGit(t, repo, "commit", "--allow-empty", "-m", "available")
	missing := filepath.Join(t.TempDir(), "unmounted")
	none := startRepoFlags(t)
	var warnings strings.Builder
	previous := log.Writer()
	log.SetOutput(&warnings)
	defer log.SetOutput(previous)
	partial := startRepoFlags(t, "--repo", missing, "--repo", "relative", "--repo", repo)
	log.SetOutput(previous)
	if !strings.Contains(warnings.String(), "warning: ignoring invalid or unavailable --repo") ||
		!strings.Contains(warnings.String(), "until restart") {
		t.Fatalf("missing startup warning: %s", warnings.String())
	}
	// Appearing after startup must not upgrade a skipped path into an approval.
	repoGit(t, filepath.Dir(missing), "init", "-b", "master", missing)
	repoGit(t, missing, "commit", "--allow-empty", "-m", "mounted")
	for _, tc := range []struct {
		c    *swarm.Client
		path string
	}{{none, ""}, {none, repo}, {partial, ""}, {partial, missing}} {
		for _, method := range []string{"repo.bundle.push", "repo.bundle.fetch"} {
			params := map[string]string{"repoPath": tc.path, "branch": "master"}
			if method == "repo.bundle.push" {
				params["bundleBase64"] = "YWJjZA=="
			}
			err := tc.c.Call(t.Context(), method, params, nil)
			var rpc *swarm.RPCError
			if !errors.As(err, &rpc) || rpc.Code != -32000 || rpc.Message != "repository is not allowed on this host" {
				t.Fatalf("%s on %q: %v", method, tc.path, err)
			}
		}
	}
	if err := partial.Call(t.Context(), "repo.bundle.fetch", map[string]string{"repoPath": repo, "branch": "master"}, nil); err != nil {
		t.Fatalf("valid path after invalid flag: %v", err)
	}
}
