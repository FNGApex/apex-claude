package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	_ "time/tzdata" // DST cases must not depend on the host's zone database.
)

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseCronInvalid(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 0 *",
		"* * * 13 *", "* * * * 8", "a * * * *", "*/0 * * * *", "5/2 * * * *", "5-1 * * * *", "1,, * * * *",
		"-1 * * * *", "+1 * * * *", "1- * * * *", "*/ * * * *",
	} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q): want error", expr)
		}
	}
}

func TestCronNext(t *testing.T) {
	cases := []struct{ expr, after, want string }{
		{"* * * * *", "2026-01-01 00:00:00", "2026-01-01 00:01:00"},
		{"* * * * *", "2026-01-01 00:00:59", "2026-01-01 00:01:00"},
		{"*/15 * * * *", "2026-01-01 00:46:00", "2026-01-01 01:00:00"},
		{"5 * * * *", "2026-01-01 00:05:00", "2026-01-01 01:05:00"},
		{"1,15,30 * * * *", "2026-01-01 00:15:00", "2026-01-01 00:30:00"},
		{"1-10/2 * * * *", "2026-01-01 00:03:00", "2026-01-01 00:05:00"},
		{"1-10/2 * * * *", "2026-01-01 00:09:00", "2026-01-01 01:01:00"},
		{"0 9 * * 1-5", "2026-01-02 09:00:00", "2026-01-05 09:00:00"}, // Friday to Monday
		{"0 0 * * 7", "2026-01-01 00:00:00", "2026-01-04 00:00:00"},
		{"0 0 * * 0", "2026-01-01 00:00:00", "2026-01-04 00:00:00"},
		{"0 0 * * 5-7", "2026-01-03 00:00:00", "2026-01-04 00:00:00"},
		{"0 0 13 * 5", "2026-01-01 00:00:00", "2026-01-02 00:00:00"}, // both day fields: either matches
		{"0 0 13 * *", "2026-01-01 00:00:00", "2026-01-13 00:00:00"},
		{"0 0 31 * *", "2026-01-31 00:00:00", "2026-03-31 00:00:00"},
		{"0 0 1 1 *", "2026-12-31 23:59:00", "2027-01-01 00:00:00"},
		{"0 0 28 2 *", "2027-02-28 00:00:00", "2028-02-28 00:00:00"},
		{"0 0 29 2 *", "2026-01-01 00:00:00", "2028-02-29 00:00:00"},
		{"0 0 29 2 *", "2028-02-29 00:00:00", "2032-02-29 00:00:00"},
	}
	for _, c := range cases {
		spec, err := ParseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		got, err := spec.Next(at(c.after))
		if err != nil || !got.Equal(at(c.want)) {
			t.Errorf("%s after %s = %v, %v; want %s", c.expr, c.after, got, err, c.want)
		}
	}
	for _, expr := range []string{"0 0 31 2 *", "0 0 30 2 *", "0 0 31 4 *"} {
		spec, err := ParseCron(expr)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := spec.Next(at("2026-01-01 00:00:00")); err == nil {
			t.Errorf("%s: want error, got %v", expr, got)
		}
	}
}

func TestCronNextDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ParseCron("30 1 * * *")
	if err != nil {
		t.Fatal(err)
	}
	// 01:30 happens twice on 2026-11-01; a fixed-hour job runs once.
	first, err := spec.Next(time.Date(2026, 11, 1, 0, 0, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	second, err := spec.Next(first)
	if err != nil || second.Day() != 2 {
		t.Fatalf("after %v: %v, %v; want the next day", first, second, err)
	}
	// Havana skips midnight on 2026-03-08; the search must still move forward.
	havana, err := time.LoadLocation("America/Havana")
	if err != nil {
		t.Fatal(err)
	}
	daily, err := ParseCron("0 12 8 3 *")
	if err != nil {
		t.Fatal(err)
	}
	got, err := daily.Next(time.Date(2026, 3, 7, 1, 0, 0, 0, havana))
	if err != nil || got.Day() != 8 || got.Hour() != 12 {
		t.Fatalf("Havana: %v, %v", got, err)
	}
}

type recorder struct {
	fired []Task
	err   error
}

func newTestManager(t *testing.T, dir string, now *time.Time) (*Manager, *recorder) {
	t.Helper()
	r := &recorder{}
	m, err := NewManager(dir, func(task Task) error {
		r.fired = append(r.fired, task)
		return r.err
	})
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return *now }
	return m, r
}

func mustCreate(t *testing.T, m *Manager, req CreateRequest) Task {
	t.Helper()
	task, err := m.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func mustTick(t *testing.T, m *Manager, now time.Time) {
	t.Helper()
	if err := m.Tick(now); err != nil {
		t.Fatal(err)
	}
}

func TestCreateValidation(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, _ := newTestManager(t, t.TempDir(), &now)
	for name, req := range map[string]CreateRequest{
		"no prompt":       {CronExpression: "* * * * *"},
		"neither":         {Prompt: "p"},
		"both":            {Prompt: "p", CronExpression: "* * * * *", RunAt: "2026-01-02T00:00:00Z"},
		"bad runAt":       {Prompt: "p", RunAt: "tomorrow"},
		"bad cron":        {Prompt: "p", CronExpression: "nope"},
		"impossible date": {Prompt: "p", CronExpression: "0 0 31 2 *"},
		"negative max":    {Prompt: "p", CronExpression: "* * * * *", MaxIterations: -1},
	} {
		if _, err := m.Create(req); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if got := m.List(""); len(got) != 0 {
		t.Fatalf("rejected tasks were stored: %v", got)
	}
}

func TestOneShot(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, r := newTestManager(t, t.TempDir(), &now)
	task := mustCreate(t, m, CreateRequest{ThreadID: "a", Prompt: "p", RunAt: "2026-01-01T00:10:00Z"})

	mustTick(t, m, at("2026-01-01 00:09:59"))
	if len(r.fired) != 0 {
		t.Fatal("fired early")
	}
	mustTick(t, m, at("2026-01-01 00:10:00"))
	mustTick(t, m, at("2026-01-01 00:11:00"))
	if len(r.fired) != 1 || r.fired[0].RunCount != 1 {
		t.Fatalf("fired = %+v", r.fired)
	}
	if _, err := m.Get(task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("one-shot not removed: %v", err)
	}
}

func TestFailedOneShotIsKept(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, r := newTestManager(t, t.TempDir(), &now)
	task := mustCreate(t, m, CreateRequest{Prompt: "p", RunAt: "2026-01-01T00:01:00Z"})
	r.err = errors.New("thread gone")
	now = at("2026-01-01 00:02:00")
	mustTick(t, m, now)
	mustTick(t, m, now)

	got, err := m.Get(task.ID)
	if err != nil || !got.Paused || got.LastError != "thread gone" || len(r.fired) != 1 {
		t.Fatalf("got %+v, %v, fired %d", got, err, len(r.fired))
	}
	r.err = nil
	if err := m.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	mustTick(t, m, now)
	if len(r.fired) != 2 || len(m.List("")) != 0 {
		t.Fatalf("retry: fired %d, left %v", len(r.fired), m.List(""))
	}
}

func TestRecurringAndMaxIterations(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, r := newTestManager(t, t.TempDir(), &now)
	task := mustCreate(t, m, CreateRequest{Prompt: "p", CronExpression: "*/5 * * * *", MaxIterations: 3})

	// A long gap fires once, not once per missed slot.
	mustTick(t, m, at("2026-01-01 01:02:00"))
	got, err := m.Get(task.ID)
	if err != nil || got.RunCount != 1 || !got.NextRunAt.Equal(at("2026-01-01 01:05:00")) {
		t.Fatalf("got %+v, %v", got, err)
	}
	r.err = errors.New("boom")
	mustTick(t, m, at("2026-01-01 01:05:00"))
	if got, _ := m.Get(task.ID); got.LastError != "boom" || got.Paused || got.RunCount != 2 {
		t.Fatalf("a failed run must stay scheduled: %+v", got)
	}
	r.err = nil
	mustTick(t, m, at("2026-01-01 01:10:00"))
	mustTick(t, m, at("2026-01-01 01:15:00"))
	if len(r.fired) != 3 || len(m.List("")) != 0 {
		t.Fatalf("fired %d, left %v", len(r.fired), m.List(""))
	}
}

func TestPauseResumeDelete(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, r := newTestManager(t, t.TempDir(), &now)
	a := mustCreate(t, m, CreateRequest{ThreadID: "a", Prompt: "p", CronExpression: "* * * * *"})
	mustCreate(t, m, CreateRequest{ThreadID: "b", Prompt: "p", CronExpression: "0 0 1 1 *"})
	if len(m.List("a")) != 1 || len(m.List("")) != 2 {
		t.Fatalf("list: %v", m.List(""))
	}

	if err := m.Pause(a.ID); err != nil {
		t.Fatal(err)
	}
	now = at("2026-01-01 01:00:00")
	mustTick(t, m, now)
	if len(r.fired) != 0 {
		t.Fatal("paused task fired")
	}
	if err := m.Resume(a.ID); err != nil {
		t.Fatal(err)
	}
	mustTick(t, m, now)
	if len(r.fired) != 0 {
		t.Fatal("resume replayed a missed run")
	}
	// Resuming an active task must not push back a due run.
	now = at("2026-01-01 01:01:00")
	if err := m.Resume(a.ID); err != nil {
		t.Fatal(err)
	}
	mustTick(t, m, now)
	if len(r.fired) != 1 {
		t.Fatalf("fired %d", len(r.fired))
	}

	if err := m.Delete(a.ID); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{m.Delete(a.ID), m.Pause(a.ID), m.Resume(a.ID)} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
}

func TestTriggerMayCallManager(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	var m *Manager
	var other Task
	fired := 0
	m, err := NewManager(t.TempDir(), func(task Task) error {
		fired++
		return m.Delete(other.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return now }
	mustCreate(t, m, CreateRequest{Prompt: "p", RunAt: "2026-01-01T00:00:00Z"})
	now = at("2026-01-01 00:00:01")
	other = mustCreate(t, m, CreateRequest{Prompt: "p", RunAt: "2026-01-01T00:00:00Z"})
	mustTick(t, m, now)
	if fired != 1 || len(m.List("")) != 0 {
		t.Fatalf("a task deleted mid-tick fired: %d, %v", fired, m.List(""))
	}
}

func TestPersistenceReload(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	dir := filepath.Join(t.TempDir(), "state")
	m, _ := newTestManager(t, dir, &now)
	want := mustCreate(t, m, CreateRequest{
		ThreadID: "a", Title: "t", Prompt: "p", CronExpression: "0 * * * *", ExactTiming: true, MaxIterations: 5,
	})
	mustTick(t, m, at("2026-01-01 01:00:00"))

	reloaded, r := newTestManager(t, dir, &now)
	got, err := reloaded.Get(want.ID)
	if err != nil || got.RunCount != 1 || !got.ExactTiming || got.MaxIterations != 5 ||
		!got.NextRunAt.Equal(at("2026-01-01 02:00:00")) || !got.LastRunAt.Equal(at("2026-01-01 01:00:00")) {
		t.Fatalf("got %+v, %v", got, err)
	}
	mustTick(t, reloaded, at("2026-01-01 01:00:00"))
	if len(r.fired) != 0 {
		t.Fatal("same slot fired again after reload")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != fileName {
		t.Fatalf("leftover files: %v, %v", entries, err)
	}

	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewManager(dir, func(Task) error { return nil }); err == nil {
		t.Fatal("corrupt file: want error")
	}
}

func TestSaveFailureRollsBack(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	blocker := filepath.Join(t.TempDir(), "file")
	m, r := newTestManager(t, t.TempDir(), &now)
	task := mustCreate(t, m, CreateRequest{Prompt: "p", RunAt: "2026-01-01T00:00:00Z"})
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.path = filepath.Join(blocker, fileName)
	if err := m.Tick(now); err == nil {
		t.Fatal("want save error")
	}
	got, err := m.Get(task.ID)
	if err != nil || got.RunCount != 0 || got.Paused || len(r.fired) != 0 {
		t.Fatalf("not rolled back: %+v, %v", got, err)
	}
}

func TestStartStop(t *testing.T) {
	fired := make(chan Task, 1)
	m, err := NewManager(t.TempDir(), func(task Task) error { fired <- task; return nil })
	if err != nil {
		t.Fatal(err)
	}
	m.Stop()
	mustCreate(t, m, CreateRequest{Prompt: "p", RunAt: "2000-01-01T00:00:00Z"})
	if err := m.Start(context.Background(), 0); err == nil {
		t.Fatal("zero interval: want error")
	}
	if err := m.Start(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background(), time.Millisecond); err == nil {
		t.Fatal("double start: want error")
	}
	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("never fired")
	}
	m.Stop()
	if err := m.Start(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("restart: %v", err)
	}
	m.Stop()
}

func TestDurationSeconds(t *testing.T) {
	now := at("2026-01-01 00:00:00")
	m, r := newTestManager(t, t.TempDir(), &now)

	// Reject negative or ambiguous durationSeconds.
	if _, err := m.Create(CreateRequest{Prompt: "p", DurationSeconds: -5}); err == nil {
		t.Fatal("negative durationSeconds: want error")
	}
	if _, err := m.Create(CreateRequest{Prompt: "p", DurationSeconds: 60, RunAt: "2026-01-01T00:05:00Z"}); err == nil {
		t.Fatal("both durationSeconds and runAt: want error")
	}

	task := mustCreate(t, m, CreateRequest{ThreadID: "t8", Title: "Check server", Prompt: "check status", DurationSeconds: 180})
	wantNext := at("2026-01-01 00:03:00")
	if !task.NextRunAt.Equal(wantNext) {
		t.Fatalf("NextRunAt = %v, want %v", task.NextRunAt, wantNext)
	}

	now = at("2026-01-01 00:02:59")
	mustTick(t, m, now)
	if len(r.fired) != 0 {
		t.Fatal("fired early")
	}

	now = wantNext
	mustTick(t, m, now)
	if len(r.fired) != 1 || r.fired[0].ID != task.ID {
		t.Fatalf("fired = %+v, want task %s", r.fired, task.ID)
	}
	if len(m.List("t8")) != 0 {
		t.Fatalf("one-shot task should be removed after firing, got %+v", m.List("t8"))
	}
}
