package prwatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParsePRURL(t *testing.T) {
	valid := []struct {
		in        string
		wantURL   string
		wantOwner string
		wantRepo  string
		wantNum   int
	}{
		{
			in:        "https://github.com/octocat/hello-world/pull/42",
			wantURL:   "https://github.com/octocat/hello-world/pull/42",
			wantOwner: "octocat",
			wantRepo:  "hello-world",
			wantNum:   42,
		},
		{
			in:        "https://github.com/octocat/hello-world/pull/42/",
			wantURL:   "https://github.com/octocat/hello-world/pull/42",
			wantOwner: "octocat",
			wantRepo:  "hello-world",
			wantNum:   42,
		},
		{
			in:        "https://github.com/octocat/hello.world_2/pull/101?diff=unified&w=1#discussion_r99",
			wantURL:   "https://github.com/octocat/hello.world_2/pull/101",
			wantOwner: "octocat",
			wantRepo:  "hello.world_2",
			wantNum:   101,
		},
		{
			in:        "HTTPS://GitHub.COM/Org-1/Repo_1/pull/7/",
			wantURL:   "https://github.com/Org-1/Repo_1/pull/7",
			wantOwner: "Org-1",
			wantRepo:  "Repo_1",
			wantNum:   7,
		},
	}

	for _, tc := range valid {
		got, err := ParsePRURL(tc.in)
		if err != nil {
			t.Fatalf("ParsePRURL(%q) unexpected error: %v", tc.in, err)
		}
		if got.URL != tc.wantURL || got.Owner != tc.wantOwner || got.Repo != tc.wantRepo || got.Number != tc.wantNum || got.OwnerRepo != tc.wantOwner+"/"+tc.wantRepo {
			t.Fatalf("ParsePRURL(%q) = %+v, want url=%s owner=%s repo=%s num=%d", tc.in, got, tc.wantURL, tc.wantOwner, tc.wantRepo, tc.wantNum)
		}
	}

	invalid := []string{
		"",
		"-X",
		"--repo=octocat/hello-world",
		"http://github.com/octocat/hello-world/pull/42",
		"git://github.com/octocat/hello-world/pull/42",
		"file:///etc/passwd",
		"https://evil.com/octocat/hello-world/pull/42",
		"https://github.com.evil.com/octocat/hello-world/pull/42",
		"https://api.github.com/octocat/hello-world/pull/42",
		"https://github.com:443/octocat/hello-world/pull/42",
		"https://user:pass@github.com/octocat/hello-world/pull/42",
		"https://github.com/octocat/hello-world/issues/42",
		"https://github.com/octocat/hello-world/pull/0",
		"https://github.com/octocat/hello-world/pull/-1",
		"https://github.com/octocat/hello-world/pull/abc",
		"https://github.com/octocat/hello-world/pull/42/files",
		"https://github.com/-bad/repo/pull/1",
		"https://github.com/owner/-bad/pull/1",
		"https://github.com/owner/../pull/1",
		"https://github.com/owner/repo./pull/1",
		"https://github.com/owner/repo%2f..%2fother/pull/1",
		"https://github.com/owner/repo/pull/42;whoami",
		"https://github.com/owner/repo/pull/42|cat",
		"https://github.com/owner/repo/pull/42$(id)",
		"https://github.com/owner/repo/pull/42`id`",
		"https://github.com/owner/repo/pull/42?a=$(id)",
		"https://github.com/owner/repo/pull/42#;rm",
		"https://github.com/owner/repo/pull/42\n",
		" https://github.com/owner/repo/pull/42",
		"https://github.com/owner/repo/pull/42\x00",
	}

	for _, raw := range invalid {
		if _, err := ParsePRURL(raw); err == nil {
			t.Errorf("ParsePRURL(%q) succeeded, want error", raw)
		} else if !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ParsePRURL(%q) error = %v, want ErrInvalidURL", raw, err)
		}
	}
}

func TestStorePersistenceAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Link normalizes URL and defaults Watched to false.
	l1, err := store.Link("thread-1", "https://github.com/octocat/hello/pull/10/?foo=bar#top")
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if l1.URL != "https://github.com/octocat/hello/pull/10" {
		t.Fatalf("unexpected canonical URL: %s", l1.URL)
	}
	if l1.Watched {
		t.Fatalf("expected Watched=false by default")
	}

	// LinkMany validates all-or-nothing.
	if _, err := store.LinkMany("thread-1", []string{
		"https://github.com/octocat/hello/pull/99",
		"https://evil.com/octocat/hello/pull/100",
	}); err == nil {
		t.Fatalf("LinkMany with invalid URL succeeded, want error")
	}
	if got := store.List("thread-1"); len(got) != 1 {
		t.Fatalf("expected partial LinkMany not to persist, got %d links", len(got))
	}

	// LinkMany deduplicates and preserves existing link.
	many, err := store.LinkMany("thread-1", []string{
		"https://github.com/octocat/hello/pull/10/",
		"https://github.com/octocat/hello/pull/11",
		"https://github.com/octocat/hello/pull/11#frag",
	})
	if err != nil {
		t.Fatalf("LinkMany: %v", err)
	}
	if len(many) != 2 {
		t.Fatalf("LinkMany len = %d, want 2", len(many))
	}

	// Second thread.
	if _, err := store.Link("thread-2", "https://github.com/octocat/hello/pull/12"); err != nil {
		t.Fatalf("Link thread-2: %v", err)
	}

	// Watch / unwatch.
	w1, err := store.SetWatched("thread-1", "https://github.com/octocat/hello/pull/10?x=1", true)
	if err != nil {
		t.Fatalf("SetWatched(true): %v", err)
	}
	if !w1.Watched {
		t.Fatalf("expected Watched=true")
	}
	if _, err := store.SetWatched("thread-2", "https://github.com/octocat/hello/pull/12", true); err != nil {
		t.Fatalf("SetWatched thread-2: %v", err)
	}
	if _, err := store.SetWatched("thread-1", "https://github.com/octocat/hello/pull/404", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetWatched missing = %v, want ErrNotFound", err)
	}

	// Re-linking a watched PR must preserve Watched=true.
	again, err := store.Link("thread-1", "https://github.com/octocat/hello/pull/10")
	if err != nil {
		t.Fatalf("re-Link: %v", err)
	}
	if !again.Watched {
		t.Fatalf("re-Link reset Watched to false")
	}

	// Verify disk persistence via reload.
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pr-links.json")); err != nil {
		t.Fatalf("expected pr-links.json on disk: %v", err)
	}
	if all := reloaded.List(""); len(all) != 3 {
		t.Fatalf("reloaded List(\"\") len = %d, want 3", len(all))
	}
	if t1 := reloaded.List("thread-1"); len(t1) != 2 {
		t.Fatalf("reloaded List(thread-1) len = %d, want 2", len(t1))
	}
	if watched := reloaded.Watched(); len(watched) != 2 {
		t.Fatalf("reloaded Watched() len = %d, want 2", len(watched))
	}

	// Unwatch and unlink.
	if _, err := reloaded.SetWatched("thread-1", "https://github.com/octocat/hello/pull/10", false); err != nil {
		t.Fatalf("SetWatched(false): %v", err)
	}
	if err := reloaded.Unlink("thread-1", "https://github.com/octocat/hello/pull/11/"); err != nil {
		t.Fatalf("Unlink: %v", err)
	}
	if err := reloaded.Unlink("thread-1", "https://github.com/octocat/hello/pull/11"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Unlink = %v, want ErrNotFound", err)
	}

	reloaded2, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore reload 2: %v", err)
	}
	if watched := reloaded2.Watched(); len(watched) != 1 || watched[0].Number != 12 {
		t.Fatalf("unexpected watched after reload: %+v", watched)
	}
	if t1 := reloaded2.List("thread-1"); len(t1) != 1 || t1[0].Number != 10 {
		t.Fatalf("unexpected thread-1 after reload: %+v", t1)
	}
}

type mockFetcher struct {
	mu     sync.Mutex
	states map[string]PRState
	calls  map[string]int
	err    error
}

func (m *mockFetcher) ViewPR(_ context.Context, prURL string) (PRState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls = make(map[string]int)
	}
	m.calls[prURL]++
	if m.err != nil {
		return PRState{}, m.err
	}
	return m.states[prURL], nil
}

func (m *mockFetcher) CILogs(_ context.Context, _, _ string, _ int) (string, error) {
	return "", nil
}

func (m *mockFetcher) CIRerun(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func TestWatcherTransitionsAndAutoUnwatch(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const prURL = "https://github.com/octocat/hello/pull/55"
	if _, err := store.Link("thread-a", prURL); err != nil {
		t.Fatalf("Link: %v", err)
	}
	if _, err := store.SetWatched("thread-a", prURL, true); err != nil {
		t.Fatalf("SetWatched: %v", err)
	}

	fetcher := &mockFetcher{states: map[string]PRState{}}
	var callbackEvents []ChangeEvent
	watcher, err := NewWatcher(WatcherConfig{
		Store:   store,
		Fetcher: fetcher,
		OnChange: func(ev ChangeEvent) {
			callbackEvents = append(callbackEvents, ev)
		},
		Now: func() time.Time { return time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	ctx := context.Background()

	// 1. Initial snapshot: failing checks -> recorded silently, no event.
	state1 := PRState{
		Number:         55,
		URL:            prURL,
		State:          "OPEN",
		HeadSHA:        "aaa111",
		Mergeable:      "MERGEABLE",
		ReviewDecision: "REVIEW_REQUIRED",
		Checks:         ChecksSummary{Status: ChecksFailing, Total: 2, Passing: 1, Failing: 1},
	}
	fetcher.states[prURL] = state1
	evs, err := watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	if len(evs) != 0 || len(callbackEvents) != 0 {
		t.Fatalf("poll 1 (initial snapshot) fired %d events, want 0", len(evs))
	}

	// Verify snapshot persisted to disk.
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if l := reloaded.List("thread-a")[0]; l.LastState == nil || l.LastState.Checks.Status != ChecksFailing {
		t.Fatalf("expected initial snapshot persisted, got %+v", l.LastState)
	}

	// 2. Unchanged poll: no duplicate event.
	evs, err = watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if len(evs) != 0 || len(callbackEvents) != 0 {
		t.Fatalf("poll 2 (unchanged) fired %d events, want 0", len(evs))
	}

	// 3. Failing -> passing checks.
	state2 := state1
	state2.Checks = ChecksSummary{Status: ChecksPassing, Total: 2, Passing: 2}
	fetcher.states[prURL] = state2
	evs, err = watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 3: %v", err)
	}
	if len(evs) != 1 || !reflect.DeepEqual(evs[0].Reasons, []ChangeReason{ReasonChecksState}) {
		t.Fatalf("poll 3 events = %+v, want [checks_state]", evs)
	}
	if evs[0].Previous == nil || evs[0].Previous.Checks.Status != ChecksFailing || evs[0].Current.Checks.Status != ChecksPassing {
		t.Fatalf("poll 3 transition mismatch: prev=%+v cur=%+v", evs[0].Previous, evs[0].Current)
	}

	// 4. Review approved.
	state3 := state2
	state3.ReviewDecision = "APPROVED"
	fetcher.states[prURL] = state3
	evs, err = watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 4: %v", err)
	}
	if len(evs) != 1 || !reflect.DeepEqual(evs[0].Reasons, []ChangeReason{ReasonReviewDecision}) {
		t.Fatalf("poll 4 events = %+v, want [review_decision]", evs)
	}

	// 5. Merged -> emits final transition event AND auto-unwatches.
	state4 := state3
	state4.State = "MERGED"
	fetcher.states[prURL] = state4
	evs, err = watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 5: %v", err)
	}
	if len(evs) != 1 || !reflect.DeepEqual(evs[0].Reasons, []ChangeReason{ReasonState}) {
		t.Fatalf("poll 5 events = %+v, want [state]", evs)
	}
	if evs[0].Link.Watched {
		t.Fatalf("expected final event Link.Watched=false after merge")
	}
	if watched := store.Watched(); len(watched) != 0 {
		t.Fatalf("expected auto-unwatch on merge, still watching %+v", watched)
	}
	if len(callbackEvents) != 3 {
		t.Fatalf("callbackEvents len = %d, want 3", len(callbackEvents))
	}

	// 6. Subsequent poll does not call ViewPR again.
	callsBefore := fetcher.calls[prURL]
	evs, err = watcher.PollOnce(ctx)
	if err != nil {
		t.Fatalf("poll 6: %v", err)
	}
	if len(evs) != 0 || fetcher.calls[prURL] != callsBefore {
		t.Fatalf("poll 6 unexpectedly polled after auto-unwatch: evs=%d calls=%d->%d", len(evs), callsBefore, fetcher.calls[prURL])
	}
}

func TestWatcherBackgroundStartStop(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const prURL = "https://github.com/octocat/hello/pull/77"
	if _, err := store.Link("thread-bg", prURL); err != nil {
		t.Fatalf("Link: %v", err)
	}
	if _, err := store.SetWatched("thread-bg", prURL, true); err != nil {
		t.Fatalf("SetWatched: %v", err)
	}

	var polls atomic.Int32
	fetcher := &mockFetcher{states: map[string]PRState{
		prURL: {Number: 77, URL: prURL, State: "OPEN", HeadSHA: "abc"},
	}}
	watcher, err := NewWatcher(WatcherConfig{
		Store: store,
		Fetcher: &funcFetcher{
			view: func(ctx context.Context, u string) (PRState, error) {
				polls.Add(1)
				return fetcher.ViewPR(ctx, u)
			},
		},
	})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	watcher.Start(15 * time.Millisecond)
	watcher.Start(15 * time.Millisecond) // idempotent
	deadline := time.Now().Add(500 * time.Millisecond)
	for polls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	watcher.Stop()
	watcher.Stop() // idempotent

	if polls.Load() == 0 {
		t.Fatalf("expected background watcher to poll at least once")
	}
}

type funcFetcher struct {
	view func(ctx context.Context, prURL string) (PRState, error)
}

func (f *funcFetcher) ViewPR(ctx context.Context, prURL string) (PRState, error) {
	return f.view(ctx, prURL)
}
func (f *funcFetcher) CILogs(_ context.Context, _, _ string, _ int) (string, error) { return "", nil }
func (f *funcFetcher) CIRerun(_ context.Context, _, _ string, _ bool) error         { return nil }

func TestGHFetcherViewPRSummary(t *testing.T) {
	var gotArgs []string
	g := NewGHFetcher("gh")
	g.runner = func(_ context.Context, _ string, args []string, _ int) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return []byte(`{
			"number": 42,
			"title": "Add prwatch",
			"url": "https://github.com/octocat/hello/pull/42",
			"state": "OPEN",
			"isDraft": false,
			"headRefName": "feat/prwatch",
			"baseRefName": "main",
			"headRefOid": "deadbeef",
			"mergeable": "MERGEABLE",
			"reviewDecision": "REVIEW_REQUIRED",
			"statusCheckRollup": [
				{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/octocat/hello/actions/runs/111/job/1"},
				{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/octocat/hello/actions/runs/222/job/9"},
				{"__typename":"CheckRun","name":"lint","status":"IN_PROGRESS","conclusion":""},
				{"__typename":"CheckRun","name":"docs","status":"COMPLETED","conclusion":"SKIPPED"},
				{"__typename":"StatusContext","context":"external/ci","state":"ERROR","targetUrl":"https://evil.example/actions/runs/999"}
			]
		}`), nil
	}

	st, err := g.ViewPR(context.Background(), "https://github.com/octocat/hello/pull/42/?q=1#frag")
	if err != nil {
		t.Fatalf("ViewPR: %v", err)
	}
	wantArgs := []string{"pr", "view", "https://github.com/octocat/hello/pull/42", "--json", prJSONFields}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
	}
	if st.Checks.Status != ChecksFailing || st.Checks.Total != 5 || st.Checks.Passing != 1 || st.Checks.Failing != 2 || st.Checks.Pending != 1 || st.Checks.Skipped != 1 {
		t.Fatalf("unexpected checks summary: %+v", st.Checks)
	}
	if len(st.Checks.Failed) != 2 {
		t.Fatalf("failed checks len = %d, want 2", len(st.Checks.Failed))
	}
	if st.Checks.Failed[0].Name != "test" || st.Checks.Failed[0].RunID != "222" {
		t.Fatalf("failed[0] = %+v, want name=test runId=222", st.Checks.Failed[0])
	}
	// Non-github.com URL must not yield a run ID.
	if st.Checks.Failed[1].Name != "external/ci" || st.Checks.Failed[1].RunID != "" {
		t.Fatalf("failed[1] = %+v, want name=external/ci runId=\"\"", st.Checks.Failed[1])
	}
}

func TestGHFetcherCILogsValidationAndTruncation(t *testing.T) {
	var gotArgs []string
	var gotLimit int
	payload := strings.Repeat("log-line-0123456789\n", 10)

	g := NewGHFetcher("gh")
	g.runner = func(_ context.Context, _ string, args []string, stdoutLimit int) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		gotLimit = stdoutLimit
		return []byte(payload), nil
	}

	// Truncation with explicit maxBytes.
	out, err := g.CILogs(context.Background(), "octocat/hello", "123456", 64)
	if err != nil {
		t.Fatalf("CILogs: %v", err)
	}
	wantArgs := []string{"run", "view", "123456", "--repo", "octocat/hello", "--log-failed"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
	}
	if gotLimit != 64 {
		t.Fatalf("stdoutLimit = %d, want 64", gotLimit)
	}
	if len(out) > 64 {
		t.Fatalf("len(out) = %d, want <= 64", len(out))
	}
	if !strings.HasSuffix(out, truncationMarker) {
		t.Fatalf("expected truncation marker suffix, got %q", out)
	}

	// Default maxBytes when <= 0.
	if _, err := g.CILogs(context.Background(), "octocat/hello", "123456", 0); err != nil {
		t.Fatalf("CILogs default maxBytes: %v", err)
	}
	if gotLimit != DefaultMaxLogBytes {
		t.Fatalf("default stdoutLimit = %d, want %d", gotLimit, DefaultMaxLogBytes)
	}

	// Validation errors.
	badRunIDs := []string{"", "0", "-1", "--log", "123abc", "123;whoami", " 123"}
	for _, id := range badRunIDs {
		if _, err := g.CILogs(context.Background(), "octocat/hello", id, 64); !errors.Is(err, ErrInvalidRunID) {
			t.Errorf("CILogs runID=%q err = %v, want ErrInvalidRunID", id, err)
		}
	}
	badRepos := []string{"", "-repo/x", "octocat", "octocat/a/b", "octocat/..", "octocat/repo;id", "octocat/repo."}
	for _, repo := range badRepos {
		if _, err := g.CILogs(context.Background(), repo, "123", 64); !errors.Is(err, ErrInvalidOwnerRepo) {
			t.Errorf("CILogs ownerRepo=%q err = %v, want ErrInvalidOwnerRepo", repo, err)
		}
	}
}

func TestGHFetcherCIRerunArgsAndValidation(t *testing.T) {
	var gotArgs []string
	g := NewGHFetcher("gh")
	g.runner = func(_ context.Context, _ string, args []string, _ int) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}

	if err := g.CIRerun(context.Background(), "octocat/hello", "98765", true); err != nil {
		t.Fatalf("CIRerun failedOnly=true: %v", err)
	}
	want := []string{"run", "rerun", "98765", "--repo", "octocat/hello", "--failed"}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("args = %v, want %v", gotArgs, want)
	}

	if err := g.CIRerun(context.Background(), "octocat/hello", "98765", false); err != nil {
		t.Fatalf("CIRerun failedOnly=false: %v", err)
	}
	want = []string{"run", "rerun", "98765", "--repo", "octocat/hello"}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("args = %v, want %v", gotArgs, want)
	}

	if err := g.CIRerun(context.Background(), "octocat/hello", "--failed", true); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("CIRerun bad runID = %v, want ErrInvalidRunID", err)
	}
	if err := g.CIRerun(context.Background(), "--all", "123", false); !errors.Is(err, ErrInvalidOwnerRepo) {
		t.Fatalf("CIRerun bad ownerRepo = %v, want ErrInvalidOwnerRepo", err)
	}
}
