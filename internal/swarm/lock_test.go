package swarm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/internal/exit"
)

// newLockStore returns a Store holding live swarm "sw", and a function that advances its clock.
func newLockStore(t *testing.T) (*Store, func(time.Duration)) {
	t.Helper()
	st := NewStore(t.TempDir())
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st.now = func() time.Time { return now }
	if _, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "sw", Title: "Lock"}); err != nil {
		t.Fatal(err)
	}
	return st, func(d time.Duration) { now = now.Add(d) }
}

func mustAcquire(t *testing.T, st *Store, client string, force bool) SwarmLock {
	t.Helper()
	l, err := st.AcquireLock("sw", client, client+"-label", client+"-session", 30, force)
	if err != nil {
		t.Fatalf("AcquireLock(%s, force=%v): %v", client, force, err)
	}
	return l
}

func wantLockedBy(t *testing.T, what string, err error, lockID string) {
	t.Helper()
	var locked *LockedError
	if !errors.Is(err, ErrSwarmLocked) || !errors.As(err, &locked) {
		t.Fatalf("%s: error = %v, want *LockedError wrapping ErrSwarmLocked", what, err)
	}
	if locked.Current.LockID != lockID {
		t.Fatalf("%s: blocked by lock %q, want %q", what, locked.Current.LockID, lockID)
	}
}

func TestLockExclusionRenewalAndRelease(t *testing.T) {
	st, advance := newLockStore(t)

	if l, err := st.GetLock("sw"); l != nil || err != nil {
		t.Fatalf("GetLock on unlocked swarm = %+v, %v", l, err)
	}
	if err := st.ValidateLock("sw", "anything"); err != nil {
		t.Fatalf("ValidateLock on unlocked swarm: %v", err)
	}
	if _, err := st.AcquireLock("sw", "  ", "", "", 0, false); !errors.Is(err, exit.Usage) {
		t.Fatalf("empty client id: %v, want Usage", err)
	}

	a := mustAcquire(t, st, "a", false)
	if a.LockID == "" || a.SwarmID != "sw" || a.FencingToken != 1 || a.TTLSeconds != 30 {
		t.Fatalf("first lock = %+v", a)
	}
	_, err := st.AcquireLock("sw", "b", "", "", 0, false)
	wantLockedBy(t, "competing acquire", err, a.LockID)
	if !strings.Contains(err.Error(), "a-label") || strings.Contains(err.Error(), a.LockID) {
		t.Fatalf("error must name the holder and not leak its lock id: %v", err)
	}
	wantLockedBy(t, "ValidateLock without id", st.ValidateLock("sw", ""), a.LockID)
	if err := st.ValidateLock("sw", a.LockID); err != nil {
		t.Fatalf("holder ValidateLock: %v", err)
	}
	if snap, err := st.LoadSwarm("sw"); err != nil || snap.Lock == nil || *snap.Lock != a {
		t.Fatalf("snapshot lock = %+v, %v; want %+v", snap.Lock, err, a)
	}

	advance(20 * time.Second)
	renewed, err := st.AcquireLock("sw", "a", "", "s2", 45, false)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.LockID != a.LockID || renewed.FencingToken != a.FencingToken || renewed.AcquiredAt != a.AcquiredAt ||
		renewed.ClientLabel != "a-label" || renewed.SessionID != "s2" || renewed.ExpiresAt <= a.ExpiresAt {
		t.Fatalf("renewed lock = %+v, original %+v", renewed, a)
	}

	advance(40 * time.Second)
	beat, err := st.HeartbeatLock("sw", a.LockID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if beat.TTLSeconds != 45 || beat.HeartbeatAt != st.stamp() || beat.FencingToken != a.FencingToken {
		t.Fatalf("heartbeat = %+v", beat)
	}
	_, err = st.HeartbeatLock("sw", "bogus", "a", 0)
	wantLockedBy(t, "heartbeat with wrong lock id", err, a.LockID)
	_, err = st.HeartbeatLock("sw", a.LockID, "b", 0)
	wantLockedBy(t, "heartbeat with wrong client", err, a.LockID)

	wantLockedBy(t, "release with wrong lock id", st.ReleaseLock("sw", "bogus", "", false), a.LockID)
	wantLockedBy(t, "release with wrong client", st.ReleaseLock("sw", a.LockID, "b", false), a.LockID)
	for range 2 { // idempotent
		if err := st.ReleaseLock("sw", a.LockID, "a", false); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(st.SwarmDir("sw"), fileLockJSON)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock.json after release: %v", err)
	}
}

func TestPowerTransitionsRejectStaleLock(t *testing.T) {
	st, advance := newLockStore(t)
	if _, err := st.AddMember("sw", Member{Name: "worker", Role: RoleSwarmWorker, State: MemberStateWorking}); err != nil {
		t.Fatal(err)
	}
	old := mustAcquire(t, st, "a", false)
	other := NewStore(st.StateDir())
	other.now = st.now
	current := mustAcquire(t, other, "b", true)

	for _, id := range []string{old.LockID, ""} {
		_, err := st.SleepSwarmWithLock("sw", "stale", id)
		wantLockedBy(t, "sleep", err, current.LockID)
	}
	if snap, err := st.LoadSwarm("sw"); err != nil || snap.PowerState != PowerStateAwake || snap.SleepReason != "" {
		t.Fatalf("after rejected sleep: %+v, %v", snap, err)
	}
	if got := memberStates(t, st, "sw")["worker"]; got != MemberStateWorking {
		t.Fatalf("after rejected sleep: member state = %q", got)
	}
	if meta, err := st.SleepSwarmWithLock("sw", "idle", current.LockID); err != nil || meta.PowerState != PowerStateSleeping {
		t.Fatalf("authorized sleep: %+v, %v", meta, err)
	}

	next := mustAcquire(t, other, "c", true)
	for _, id := range []string{current.LockID, ""} {
		_, err := st.WakeSwarmWithLock("sw", id)
		wantLockedBy(t, "wake", err, next.LockID)
	}
	if snap, err := st.LoadSwarm("sw"); err != nil || snap.PowerState != PowerStateSleeping || snap.SleepReason != "idle" {
		t.Fatalf("after rejected wake: %+v, %v", snap, err)
	}
	if got := memberStates(t, st, "sw")["worker"]; got != MemberStateStopped {
		t.Fatalf("after rejected wake: member state = %q", got)
	}
	if meta, err := st.WakeSwarmWithLock("sw", next.LockID); err != nil || meta.PowerState != PowerStateAwake {
		t.Fatalf("authorized wake: %+v, %v", meta, err)
	}

	advance(time.Minute)
	if _, err := st.SleepSwarmWithLock("sw", "idle", ""); err != nil {
		t.Fatalf("sleep after expiry: %v", err)
	}
	if _, err := st.WakeSwarmWithLock("sw", ""); err != nil {
		t.Fatalf("wake after expiry: %v", err)
	}
}

func TestLockTTLBounds(t *testing.T) {
	st, _ := newLockStore(t)
	for _, tc := range []struct{ in, want int }{
		{-5, DefaultLockTTLSeconds}, {0, DefaultLockTTLSeconds}, {1, MinLockTTLSeconds}, {120, 120}, {9999, MaxLockTTLSeconds},
	} {
		l, err := st.AcquireLock("sw", "a", "", "", tc.in, false)
		if err != nil {
			t.Fatal(err)
		}
		if want := st.now().Add(time.Duration(tc.want) * time.Second).Format(time.RFC3339Nano); l.TTLSeconds != tc.want || l.ExpiresAt != want {
			t.Errorf("ttl %d: got %ds expiring %s, want %ds expiring %s", tc.in, l.TTLSeconds, l.ExpiresAt, tc.want, want)
		}
	}
}

func TestLockFencingAcrossForceReleaseAndExpiry(t *testing.T) {
	st, advance := newLockStore(t)
	stale := []SwarmLock{mustAcquire(t, st, "a", false)}

	// checkStale asserts that no earlier lease can act on cur, and that cur survives their attempts.
	checkStale := func(how string, cur SwarmLock) {
		t.Helper()
		last := stale[len(stale)-1]
		if cur.FencingToken != last.FencingToken+1 {
			t.Fatalf("%s: fencing token %d after %d", how, cur.FencingToken, last.FencingToken)
		}
		for _, old := range stale {
			if old.LockID == cur.LockID {
				t.Fatalf("%s: lock id reused", how)
			}
			_, err := st.HeartbeatLock("sw", old.LockID, old.ClientID, 0)
			wantLockedBy(t, how+": stale heartbeat", err, cur.LockID)
			wantLockedBy(t, how+": stale release", st.ReleaseLock("sw", old.LockID, old.ClientID, false), cur.LockID)
			wantLockedBy(t, how+": stale validate", st.ValidateLock("sw", old.LockID), cur.LockID)
		}
		if got, err := st.GetLock("sw"); err != nil || got == nil || *got != cur {
			t.Fatalf("%s: lock = %+v, %v; want %+v", how, got, err, cur)
		}
		stale = append(stale, cur)
	}

	checkStale("force steal", mustAcquire(t, st, "b", true))
	checkStale("force by the holder", mustAcquire(t, st, "b", true))

	cur := stale[len(stale)-1]
	if err := st.ReleaseLock("sw", cur.LockID, cur.ClientID, false); err != nil {
		t.Fatal(err)
	}
	checkStale("release", mustAcquire(t, st, "b", false))

	if err := st.ReleaseLock("sw", "", "", true); err != nil {
		t.Fatal(err)
	}
	checkStale("force release", mustAcquire(t, st, "a", false))

	// The lease ends exactly at ExpiresAt, for the holder too.
	cur = stale[len(stale)-1]
	advance(30*time.Second - time.Nanosecond)
	if got, err := st.GetLock("sw"); err != nil || got == nil {
		t.Fatalf("lock just before expiry = %+v, %v", got, err)
	}
	advance(time.Nanosecond)
	if got, err := st.GetLock("sw"); err != nil || got != nil {
		t.Fatalf("lock at expiry = %+v, %v", got, err)
	}
	if snap, err := st.LoadSwarm("sw"); err != nil || snap.Lock != nil {
		t.Fatalf("snapshot lock at expiry = %+v, %v", snap.Lock, err)
	}
	_, err := st.HeartbeatLock("sw", cur.LockID, cur.ClientID, 0)
	wantLockedBy(t, "heartbeat after expiry", err, "")
	if err := st.ReleaseLock("sw", cur.LockID, cur.ClientID, false); err != nil {
		t.Fatalf("release after expiry: %v", err)
	}
	checkStale("expiry", mustAcquire(t, st, "a", false))

	// An older apex build rewriting swarm.json drops the counter; the lease on disk still carries it.
	meta, err := readSwarmMeta(st.SwarmDir("sw"))
	if err != nil {
		t.Fatal(err)
	}
	meta.LastFencingToken = 0
	if err := writeSwarmMetaHeld(st.SwarmDir("sw"), meta); err != nil {
		t.Fatal(err)
	}
	checkStale("dropped counter", mustAcquire(t, st, "c", true))
}

// A Store that read swarm.json before another Store changed it must not undo the change when it writes.
func TestStaleMetadataWriteKeepsFencingAndLifecycle(t *testing.T) {
	st, _ := newLockStore(t)
	other := NewStore(st.StateDir())
	dir := st.SwarmDir("sw")

	staleMeta, err := readSwarmMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := mustAcquire(t, st, "a", false)
	if _, err := other.SetHostSessionID("sw", "hs"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.SleepSwarm("sw", "idle"); err != nil {
		t.Fatal(err)
	}

	staleMeta.ArchiveCount = 3
	if err := writeJSONAtomic(dir, fileSwarmJSON, staleMeta); err != nil {
		t.Fatal(err)
	}
	got, err := readSwarmMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ArchiveCount != 3 {
		t.Fatalf("the write itself was lost: %+v", got)
	}
	if got.LastFencingToken != first.FencingToken || got.PowerState != PowerStateSleeping || got.SleepReason != "idle" || got.HostSessionID != "hs" {
		t.Fatalf("stale write rolled back metadata: %+v", got)
	}

	if err := st.ReleaseLock("sw", first.LockID, "", false); err != nil {
		t.Fatal(err)
	}
	if next := mustAcquire(t, other, "b", false); next.FencingToken != first.FencingToken+1 {
		t.Fatalf("fencing token = %d, want %d", next.FencingToken, first.FencingToken+1)
	}
}

func TestConcurrentStoresElectOneLockHolder(t *testing.T) {
	st, _ := newLockStore(t)
	const clients = 12
	for round := range 5 {
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			locks   [clients]SwarmLock
			errs    [clients]error
			winners []SwarmLock
		)
		for i := range clients {
			wg.Go(func() {
				contender := NewStore(st.StateDir())
				contender.now = st.now
				<-start
				locks[i], errs[i] = contender.AcquireLock("sw", fmt.Sprintf("client-%d", i), "", "", 60, false)
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err == nil {
				winners = append(winners, locks[i])
			}
		}
		if len(winners) != 1 {
			t.Fatalf("round %d: %d winners, want 1 (errors: %v)", round, len(winners), errs)
		}
		for i, err := range errs {
			if err != nil {
				wantLockedBy(t, fmt.Sprintf("round %d client %d", round, i), err, winners[0].LockID)
			}
		}
		if want := int64(round + 1); winners[0].FencingToken != want {
			t.Fatalf("round %d: fencing token = %d, want %d", round, winners[0].FencingToken, want)
		}
		if err := st.ReleaseLock("sw", winners[0].LockID, "", false); err != nil {
			t.Fatal(err)
		}
	}
}

// Forced acquisitions race with every kind of metadata writer and with readers. Each must get its own token, and no
// writer's change may be lost.
func TestConcurrentStoresKeepTokensUniqueAndMetadataIntact(t *testing.T) {
	st, _ := newLockStore(t)
	const workers, perWorker = 4, 5
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		tokens = map[int64]int{}
	)
	run := func(fn func(s *Store, w, i int) error) {
		for w := range workers {
			wg.Go(func() {
				s := NewStore(st.StateDir())
				s.now = st.now
				for i := range perWorker {
					if err := fn(s, w, i); err != nil {
						t.Errorf("worker %d op %d: %v", w, i, err)
					}
				}
			})
		}
	}
	run(func(s *Store, w, _ int) error {
		l, err := s.AcquireLock("sw", fmt.Sprintf("client-%d", w), "", "", 60, true)
		mu.Lock()
		tokens[l.FencingToken]++
		mu.Unlock()
		return err
	})
	run(func(s *Store, w, i int) error {
		s.trackRepoPath("sw", fmt.Sprintf("/repo/%d-%d", w, i))
		return s.TouchSwarmActivity("sw")
	})
	run(func(s *Store, _, _ int) error {
		_, err := s.LoadSwarm("sw")
		return err
	})
	wg.Wait()

	const total = workers * perWorker
	for token := int64(1); token <= total; token++ {
		if tokens[token] != 1 {
			t.Errorf("fencing token %d issued %d times", token, tokens[token])
		}
	}
	meta, err := readSwarmMeta(st.SwarmDir("sw"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.LastFencingToken != total || len(meta.RepoPaths) != total {
		t.Fatalf("lastFencingToken = %d, repo paths = %d; want %d each", meta.LastFencingToken, len(meta.RepoPaths), total)
	}
}

const lockHelperEnv = "APEX_TEST_LOCK_STATE_DIR"

// TestLockHelperProcess is not a test: TestLockExclusionAcrossProcesses runs it as a separate process.
func TestLockHelperProcess(t *testing.T) {
	stateDir := os.Getenv(lockHelperEnv)
	if stateDir == "" {
		t.Skip("helper for TestLockExclusionAcrossProcesses")
	}
	_, err := NewStore(stateDir).AcquireLock("sw", fmt.Sprintf("pid-%d", os.Getpid()), "", "", 600, false)
	switch {
	case err == nil:
		fmt.Println("RESULT won")
	case errors.Is(err, ErrSwarmLocked):
		fmt.Println("RESULT locked")
	default:
		t.Fatal(err)
	}
}

func TestLockExclusionAcrossProcesses(t *testing.T) {
	st := NewStore(t.TempDir())
	if _, err := st.CreateSwarm(CreateSwarmOpts{SwarmID: "sw"}); err != nil {
		t.Fatal(err)
	}
	const procs = 4
	var (
		wg   sync.WaitGroup
		outs [procs][]byte
		errs [procs]error
	)
	for i := range procs {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$", "-test.v")
			cmd.Env = append(os.Environ(), lockHelperEnv+"="+st.StateDir())
			outs[i], errs[i] = cmd.CombinedOutput()
		})
	}
	wg.Wait()
	won, locked := 0, 0
	for i, out := range outs {
		if errs[i] != nil {
			t.Fatalf("process %d: %v\n%s", i, errs[i], out)
		}
		won += bytes.Count(out, []byte("RESULT won"))
		locked += bytes.Count(out, []byte("RESULT locked"))
	}
	if won != 1 || locked != procs-1 {
		t.Fatalf("won = %d, locked = %d; want 1 and %d", won, locked, procs-1)
	}
}

func TestLockFileFormatAndCorruption(t *testing.T) {
	st, _ := newLockStore(t)
	want := mustAcquire(t, st, "a", false)
	path := filepath.Join(st.SwarmDir("sw"), fileLockJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got SwarmLock
	if err := json.Unmarshal(data, &got); err != nil || got != want {
		t.Fatalf("lock.json = %+v, %v; want %+v", got, err, want)
	}
	if bytes.Contains(data, []byte("\r")) || !bytes.HasSuffix(data, []byte("}\n")) {
		t.Fatalf("lock.json is not LF-terminated: %q", data)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("lock.json mode = %v, %v; want 0600", info.Mode(), err)
		}
	}

	// A damaged lock fails closed; only force recovers it.
	for _, bad := range []string{"{", "{}"} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := st.ValidateLock("sw", want.LockID); !errors.Is(err, exit.Corrupt) {
			t.Errorf("ValidateLock with lock.json %q: %v, want Corrupt", bad, err)
		}
		if _, err := st.AcquireLock("sw", "b", "", "", 0, false); !errors.Is(err, exit.Corrupt) {
			t.Errorf("AcquireLock with lock.json %q: %v, want Corrupt", bad, err)
		}
	}
	if next := mustAcquire(t, st, "b", true); next.FencingToken != want.FencingToken+1 {
		t.Fatalf("recovered fencing token = %d, want %d", next.FencingToken, want.FencingToken+1)
	}
}

func TestConcludedSwarmHasNoActiveLock(t *testing.T) {
	st, _ := newLockStore(t)
	l := mustAcquire(t, st, "a", false)
	if _, err := st.ConcludeSwarm("sw", ""); err != nil {
		t.Fatal(err)
	}
	snap, err := st.LoadSwarm("sw")
	if err != nil || snap.Lock != nil {
		t.Fatalf("archived snapshot lock = %+v, %v", snap.Lock, err)
	}
	if got, err := st.GetLock("sw"); got != nil || err != nil {
		t.Fatalf("GetLock on archived swarm = %+v, %v", got, err)
	}
	if _, err := st.HeartbeatLock("sw", l.LockID, "", 0); !errors.Is(err, exit.NotFound) {
		t.Fatalf("HeartbeatLock on archived swarm: %v, want NotFound", err)
	}
}
