package shell

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/internal/lease"
)

func TestSparseWorkerSpawnAndMissingProfile(t *testing.T) {
	isolateGit(t)
	root := newApexRepo(t, t.TempDir(), true)
	writeT(t, filepath.Join(root, "art", "weapons", "rifle.png"), "fake-png")
	writeT(t, filepath.Join(root, "art", "weapons", "manifest.json"), "{}\n")
	writeT(t, filepath.Join(root, "src", "main.go"), "package main\n")
	gitT(t, root, "add", "art", "src")
	gitT(t, root, "commit", "-q", "-m", "add assets and src")

	s, _ := newApexSvc(t, root)

	// No config yet: requesting a sparse profile must fail with CodeNotFound.
	if _, err := s.SpawnWorker(SpawnWorkerRequest{
		RepoPath:      root,
		Slug:          "no-cfg",
		SparseProfile: "code-only",
	}); err == nil {
		t.Fatal("expected not-found error when no config exists")
	} else {
		wantCode(t, err, CodeNotFound)
	}

	writeT(t, filepath.Join(root, ".apex", "config.json"), `{
  "version": 1,
  "worktrees": {
    "sparseProfiles": {
      "code-only": ["/*", "!/art/**/*.png"]
    }
  }
}
`)

	// Missing profile name must fail with CodeNotFound.
	if _, err := s.SpawnWorker(SpawnWorkerRequest{
		RepoPath:      root,
		Slug:          "missing-prof",
		SparseProfile: "unknown",
	}); err == nil {
		t.Fatal("expected not-found error for unknown sparse profile")
	} else {
		wantCode(t, err, CodeNotFound)
	}

	wi, err := s.SpawnWorker(SpawnWorkerRequest{
		RepoPath:      root,
		Slug:          "sparse-lane",
		SparseProfile: "code-only",
	})
	if err != nil {
		t.Fatalf("SpawnWorker sparse: %v", err)
	}
	if wi.SparseProfile != "code-only" {
		t.Fatalf("SparseProfile = %q, want code-only", wi.SparseProfile)
	}

	// Excluded file must be absent in sparse worktree, included files present, main checkout untouched.
	if _, err := os.Stat(filepath.Join(wi.WorktreePath, "art", "weapons", "rifle.png")); !os.IsNotExist(err) {
		t.Fatalf("expected excluded rifle.png to be absent in sparse worktree, err=%v", err)
	}
	for _, present := range []string{
		filepath.Join(wi.WorktreePath, "art", "weapons", "manifest.json"),
		filepath.Join(wi.WorktreePath, "src", "main.go"),
		filepath.Join(root, "art", "weapons", "rifle.png"),
	} {
		if _, err := os.Stat(present); err != nil {
			t.Fatalf("expected %s to exist: %v", present, err)
		}
	}

	got, err := s.GetWorker(root, wi.ID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if got.SparseProfile != "code-only" {
		t.Fatalf("GetWorker SparseProfile = %q, want code-only", got.SparseProfile)
	}
}

func TestApexWorkerCheckoutSemaphore(t *testing.T) {
	t.Run("unit-limit-enforced", func(t *testing.T) {
		key := t.TempDir()
		const limit = 2
		const total = 6
		var cur, maxSeen atomic.Int32
		var wg sync.WaitGroup
		for range total {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release := acquireCheckoutSlot(key, limit)
				defer release()
				// Verify double-release is a safe no-op later by keeping normal defer above.
				n := cur.Add(1)
				for {
					prev := maxSeen.Load()
					if n <= prev || maxSeen.CompareAndSwap(prev, n) {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
				cur.Add(-1)
			}()
		}
		wg.Wait()
		if got := maxSeen.Load(); got > limit {
			t.Fatalf("max concurrent = %d, exceeds limit %d", got, limit)
		}
		if got := maxSeen.Load(); got != limit {
			t.Fatalf("max concurrent = %d, want %d", got, limit)
		}
	})

	t.Run("default-limit-is-3", func(t *testing.T) {
		key := t.TempDir()
		const total = 6
		var cur, maxSeen atomic.Int32
		var wg sync.WaitGroup
		for range total {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release := acquireCheckoutSlot(key, 0)
				defer release()
				n := cur.Add(1)
				for {
					prev := maxSeen.Load()
					if n <= prev || maxSeen.CompareAndSwap(prev, n) {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
				cur.Add(-1)
			}()
		}
		wg.Wait()
		if got := maxSeen.Load(); got > defaultMaxConcurrentCheckouts {
			t.Fatalf("max concurrent = %d, exceeds default %d", got, defaultMaxConcurrentCheckouts)
		}
		if got := maxSeen.Load(); got != defaultMaxConcurrentCheckouts {
			t.Fatalf("max concurrent = %d, want %d", got, defaultMaxConcurrentCheckouts)
		}
	})

	t.Run("concurrent-spawns-no-deadlock", func(t *testing.T) {
		isolateGit(t)
		root := newApexRepo(t, t.TempDir(), true)
		writeT(t, filepath.Join(root, ".apex", "config.json"), `{
  "version": 1,
  "worktrees": {
    "maxConcurrentCheckouts": 2
  }
}
`)
		s, _ := newApexSvc(t, root)

		const n = 4
		errs := make(chan error, n)
		ids := make(chan string, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				wi, err := s.SpawnWorker(SpawnWorkerRequest{
					RepoPath: root,
					Slug:     fmt.Sprintf("conc-%d", i),
				})
				if err != nil {
					errs <- err
					return
				}
				ids <- wi.ID
			}(i)
		}
		wg.Wait()
		close(errs)
		close(ids)
		for err := range errs {
			t.Fatalf("concurrent SpawnWorker failed: %v", err)
		}
		seen := map[string]bool{}
		for id := range ids {
			if seen[id] {
				t.Fatalf("duplicate worker id %s", id)
			}
			seen[id] = true
		}
		if len(seen) != n {
			t.Fatalf("spawned %d workers, want %d", len(seen), n)
		}
	})
}

func TestAuditAndReapWorktreesDryRun(t *testing.T) {
	isolateGit(t)
	tmp := t.TempDir()
	root := newApexRepo(t, tmp, true)
	nonGit := filepath.Join(tmp, "plain")
	mkdir(t, nonGit)
	s, rec := newApexSvc(t, root, nonGit)

	if _, err := s.AuditWorktrees(AuditWorktreesRequest{RepoPath: nonGit}); err == nil {
		t.Fatal("expected not-git error for non-git dir")
	} else {
		wantCode(t, err, CodeNotGit)
	}

	wi, err := s.SpawnWorker(SpawnWorkerRequest{RepoPath: root, Slug: "audit-target"})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	beforeEvents := len(rec.all())

	rep, err := s.AuditWorktrees(AuditWorktreesRequest{RepoPath: root})
	if err != nil {
		t.Fatalf("AuditWorktrees: %v", err)
	}
	if rep.Counts.TotalRegistered < 2 {
		t.Fatalf("TotalRegistered = %d, want >= 2", rep.Counts.TotalRegistered)
	}
	if rep.Gate1Provided {
		t.Fatal("expected Gate1Provided=false when no Gate 1 inputs given")
	}

	// Default ReapWorktrees is dry-run and must not remove the worker or emit ScopeWorkers.
	dry, err := s.ReapWorktrees(ReapWorktreesRequest{RepoPath: root})
	if err != nil {
		t.Fatalf("ReapWorktrees dry-run: %v", err)
	}
	if !dry.DryRun {
		t.Fatal("expected DryRun=true by default")
	}
	if len(dry.RemovedWorktrees) != 0 {
		t.Fatalf("unexpected RemovedWorktrees in dry-run: %v", dry.RemovedWorktrees)
	}
	if _, err := os.Stat(wi.WorktreePath); err != nil {
		t.Fatalf("expected worker worktree to remain after dry-run: %v", err)
	}
	if got := len(rec.all()); got != beforeEvents {
		t.Fatalf("dry-run emitted %d unexpected events", got-beforeEvents)
	}

	// Apply without Gate 1 confirmation must fail closed with CodeTransition.
	if _, err := s.ReapWorktrees(ReapWorktreesRequest{RepoPath: root, Apply: true}); err == nil {
		t.Fatal("expected transition error for reap apply without Gate 1")
	} else {
		wantCode(t, err, CodeTransition)
	}
}

func TestApexLeaseStatusPauseResumeReap(t *testing.T) {
	isolateGit(t)
	leaseDir := t.TempDir()
	t.Setenv("APEX_LEASE_DIR", leaseDir)
	root := newApexRepo(t, t.TempDir(), false)
	s, _ := newApexSvc(t, root)

	st, err := s.GetLeaseStatus(root)
	if err != nil {
		t.Fatalf("GetLeaseStatus: %v", err)
	}
	if filepath.Clean(st.LeaseDir) != filepath.Clean(leaseDir) {
		t.Fatalf("LeaseDir = %q, want %q", st.LeaseDir, leaseDir)
	}
	if _, ok := st.Pools["gpu"]; !ok {
		t.Fatalf("expected default gpu pool in %+v", st.Pools)
	}
	if st.Active == nil || st.Waiters == nil {
		t.Fatalf("expected non-nil Active/Waiters slices, got %+v / %+v", st.Active, st.Waiters)
	}

	// Empty repoPath resolves the machine-wide lease manager.
	machineSt, err := s.GetLeaseStatus("")
	if err != nil {
		t.Fatalf("GetLeaseStatus empty repoPath: %v", err)
	}
	if filepath.Clean(machineSt.LeaseDir) != filepath.Clean(leaseDir) {
		t.Fatalf("machine LeaseDir = %q, want %q", machineSt.LeaseDir, leaseDir)
	}

	if err := s.PauseLeasePool(root, "gpu", "thermal check"); err != nil {
		t.Fatalf("PauseLeasePool: %v", err)
	}
	st, err = s.GetLeaseStatus(root)
	if err != nil {
		t.Fatalf("GetLeaseStatus after pause: %v", err)
	}
	if st.Paused["gpu"] != "thermal check" {
		t.Fatalf("Paused[gpu] = %q, want thermal check", st.Paused["gpu"])
	}

	if err := s.PauseLeasePool(root, "no-such-pool", "reason"); err == nil {
		t.Fatal("expected usage error for unknown pool")
	} else {
		wantCode(t, err, CodeUsage)
	}
	if err := s.PauseLeasePool(root, "  ", "reason"); err == nil {
		t.Fatal("expected usage error for empty pool")
	} else {
		wantCode(t, err, CodeUsage)
	}

	if err := s.ResumeLeasePool(root, "gpu"); err != nil {
		t.Fatalf("ResumeLeasePool: %v", err)
	}
	st, err = s.GetLeaseStatus(root)
	if err != nil {
		t.Fatalf("GetLeaseStatus after resume: %v", err)
	}
	if _, paused := st.Paused["gpu"]; paused {
		t.Fatalf("expected gpu pool resumed, got Paused=%v", st.Paused)
	}

	// Seed one expired lease and one stale .tmp file, then verify ReapLeases cleans both.
	expired := lease.State{
		Leases: []lease.Lease{
			{
				ID:          "l-expired-1",
				Pool:        "cpu_heavy",
				Owner:       "test-owner",
				PID:         999999,
				Cmd:         "sleep 1",
				AcquiredAt:  float64(time.Now().Add(-2 * time.Hour).Unix()),
				HeartbeatAt: float64(time.Now().Add(-2 * time.Hour).Unix()),
				ExpiresAt:   float64(time.Now().Add(-1 * time.Hour).Unix()),
			},
		},
		Waiters: []lease.Waiter{},
		History: []lease.HistoryEvent{},
	}
	data, err := json.Marshal(expired)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "leases.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	staleTmp := filepath.Join(leaseDir, "leases.json.orphan.tmp")
	if err := os.WriteFile(staleTmp, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-15 * time.Minute)
	if err := os.Chtimes(staleTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	reapRes, err := s.ReapLeases(root)
	if err != nil {
		t.Fatalf("ReapLeases: %v", err)
	}
	if reapRes.Reaped != 1 || reapRes.RemovedTmp != 1 {
		t.Fatalf("ReapLeases = %+v, want Reaped=1 RemovedTmp=1", reapRes)
	}
}
