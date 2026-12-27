package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestYAMLQuotingAndUnknownPropertiesPreserved ensures Obsidian/user frontmatter properties (such as tags lists) and
// legacy unquoted values survive ledger mutations untouched.
func TestYAMLQuotingAndUnknownPropertiesPreserved(t *testing.T) {
	l := newLedger(t, "dev")
	it := mustAdd(t, l, "fix: render #1")
	p := l.Path(it.ID)

	// Simulate an Obsidian user adding tags and custom metadata to frontmatter alongside legacy unquoted reason.
	raw := "---\nid: 001\ntitle: \"fix: render #1\"\nkind: task\nstatus: open\ncreated: 2026-09-30\ntags:\n  - engine\n  - vulkan\npriority: high\n---\n## Goal\nkeep me\n\n## Log\n"
	if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Log(1, "added first note"); err != nil {
		t.Fatalf("Log with unknown frontmatter: %v", err)
	}
	if err := l.Close(1, "done: shipped cleanly"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(after)
	for _, want := range []string{
		`title: "fix: render #1"`,
		`reason: "done: shipped cleanly"`,
		"tags:\n  - engine\n  - vulkan\n",
		"priority: high\n",
		"- added first note",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in rendered item:\n%s", want, s)
		}
	}
	parsed, err := l.Get(1)
	if err != nil {
		t.Fatalf("Get after close: %v", err)
	}
	if parsed.Reason != "done: shipped cleanly" || len(parsed.Extra) != 2 {
		t.Fatalf("parsed = %+v", parsed)
	}
}

func TestClaimReleaseAndExpiry(t *testing.T) {
	l := newLedger(t, "orch")
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	it := mustAdd(t, l, "work item")

	claimed, err := l.Claim(it.ID, "coord-ui", 15*time.Minute, true)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claimed.Status != StatusInProgress || claimed.ClaimedBy != "coord-ui" || !claimed.IsClaimActive(now) {
		t.Fatalf("claimed = %+v", claimed)
	}
	// Another coordinator cannot steal an active claim.
	if _, err := l.Claim(it.ID, "coord-api", 15*time.Minute, false); !errors.Is(err, ErrTransition) {
		t.Fatalf("competing claim err = %v, want ErrTransition", err)
	}
	// Same coordinator can renew TTL.
	if _, err := l.Claim(it.ID, "coord-ui", 30*time.Minute, false); err != nil {
		t.Fatalf("renew claim: %v", err)
	}
	// Another coordinator cannot release without force.
	if _, err := l.Release(it.ID, "coord-api", false); !errors.Is(err, ErrTransition) {
		t.Fatalf("foreign release err = %v, want ErrTransition", err)
	}
	// Once TTL expires, another coordinator can take over.
	now = now.Add(31 * time.Minute)
	taken, err := l.Claim(it.ID, "coord-api", 10*time.Minute, false)
	if err != nil || taken.ClaimedBy != "coord-api" {
		t.Fatalf("expired takeover = (%+v, %v)", taken, err)
	}
	// Release by owner succeeds.
	released, err := l.Release(it.ID, "coord-api", false)
	if err != nil || released.ClaimedBy != "" || released.ClaimedUntil != "" {
		t.Fatalf("Release = (%+v, %v)", released, err)
	}
	// Close clears active claims and refuses subsequent claims.
	if _, err := l.Claim(it.ID, "coord-ui", 10*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(it.ID, "done: complete"); err != nil {
		t.Fatal(err)
	}
	closed, err := l.Get(it.ID)
	if err != nil || closed.ClaimedBy != "" {
		t.Fatalf("closed item kept claim: %+v, %v", closed, err)
	}
	if _, err := l.Claim(it.ID, "coord-ui", 10*time.Minute, false); !errors.Is(err, ErrTransition) {
		t.Fatalf("claim closed err = %v, want ErrTransition", err)
	}
}

// Permanent stress test matching multi-coordinator concurrency: 20 parallel writers logging 5 rounds = 100/100 entries
// must survive with zero lost writes.
func TestConcurrentLogPreservesAllEntries(t *testing.T) {
	l := newLedger(t, "orch")
	it := mustAdd(t, l, "shared log item")

	const workers = 20
	const rounds = 5
	var wg sync.WaitGroup
	errCh := make(chan error, workers*rounds)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for r := range rounds {
				if err := l.Log(it.ID, fmt.Sprintf("w%02d-r%02d", worker, r)); err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Log error: %v", err)
	}
	got, err := l.Get(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	for w := range workers {
		for r := range rounds {
			needle := fmt.Sprintf("- w%02d-r%02d", w, r)
			if !strings.Contains(got.Body, needle) {
				t.Fatalf("missing log entry %q in body:\n%s", needle, got.Body)
			}
		}
	}
}

// Permanent stress test: 10 parallel coordinators racing to start the same item across 5 rounds -> exactly 1 winner per round.
func TestConcurrentStartAllowsExactlyOneWinner(t *testing.T) {
	l := newLedger(t, "orch")
	if err := os.WriteFile(filepath.Join(l.dir, ConcurrentMarker), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		it := mustAdd(t, l, fmt.Sprintf("race-%d", round))
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := l.Start(it.ID); err == nil {
					wins.Add(1)
				} else if !errors.Is(err, ErrTransition) {
					t.Errorf("unexpected Start error: %v", err)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("round %d: Start winners = %d, want 1", round, wins.Load())
		}
	}
}

// Permanent stress test: 10 parallel coordinators racing to claim the same item -> exactly 1 winner.
func TestConcurrentClaimAllowsExactlyOneWinner(t *testing.T) {
	l := newLedger(t, "orch")
	it := mustAdd(t, l, "claim race")
	var wins atomic.Int32
	var winner atomic.Value
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			owner := fmt.Sprintf("coord-%d", id)
			if _, err := l.Claim(it.ID, owner, 10*time.Minute, true); err == nil {
				wins.Add(1)
				winner.Store(owner)
			} else if !errors.Is(err, ErrTransition) {
				t.Errorf("unexpected Claim error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("Claim winners = %d, want 1", wins.Load())
	}
	got, err := l.Get(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ClaimedBy != winner.Load().(string) || got.Status != StatusInProgress {
		t.Fatalf("claimed state = %+v, want owner=%v in-progress", got, winner.Load())
	}
}
