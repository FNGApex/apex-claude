// Package scheduler runs persistent cron and one-shot prompt tasks.
package scheduler

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	fileName    = "schedules.json"
	fileVersion = 1
)

// ErrNotFound reports an unknown task ID.
var ErrNotFound = errors.New("scheduled task not found")

// Task is one scheduled prompt. Exactly one of CronExpression and RunAt is set.
type Task struct {
	ID             string    `json:"id"`
	ThreadID       string    `json:"threadId"`
	Title          string    `json:"title"`
	Prompt         string    `json:"prompt"`
	CronExpression string    `json:"cronExpression,omitempty"`
	RunAt          string    `json:"runAt,omitempty"`
	ExactTiming    bool      `json:"exactTiming"`
	MaxIterations  int       `json:"maxIterations,omitempty"`
	RunCount       int       `json:"runCount"`
	Paused         bool      `json:"paused"`
	CreatedAt      time.Time `json:"createdAt"`
	LastRunAt      time.Time `json:"lastRunAt,omitzero"`
	NextRunAt      time.Time `json:"nextRunAt,omitzero"`
	LastError      string    `json:"lastError,omitempty"`
}

// CreateRequest describes a new task.
type CreateRequest struct {
	ThreadID        string `json:"threadId"`
	Title           string `json:"title"`
	Prompt          string `json:"prompt"`
	CronExpression  string `json:"cronExpression,omitempty"`
	RunAt           string `json:"runAt,omitempty"`
	DurationSeconds int    `json:"durationSeconds,omitempty"`
	ExactTiming     bool   `json:"exactTiming"`
	MaxIterations   int    `json:"maxIterations,omitempty"`
}

type stateFile struct {
	Version int    `json:"version"`
	Tasks   []Task `json:"tasks"`
}

// Manager owns <stateDir>/schedules.json. Use one Manager per state directory.
type Manager struct {
	path      string
	onTrigger func(Task) error
	now       func() time.Time

	mu    sync.Mutex
	tasks map[string]Task

	runMu  sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewManager loads the persisted tasks. It fails on an unreadable file rather than overwrite it.
func NewManager(stateDir string, onTrigger func(Task) error) (*Manager, error) {
	if stateDir == "" || onTrigger == nil {
		return nil, errors.New("scheduler: state directory and trigger are required")
	}
	m := &Manager{
		path:      filepath.Join(stateDir, fileName),
		onTrigger: onTrigger,
		now:       time.Now,
		tasks:     map[string]Task{},
	}
	data, err := os.ReadFile(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scheduler: %w", err)
	}
	var state stateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("scheduler: parse %s: %w", m.path, err)
	}
	if state.Version != fileVersion {
		return nil, fmt.Errorf("scheduler: %s has unsupported version %d", m.path, state.Version)
	}
	for _, t := range state.Tasks {
		m.tasks[t.ID] = t
	}
	return m, nil
}

// Create validates, stores and returns a new task.
func (m *Manager) Create(req CreateRequest) (Task, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return Task{}, errors.New("scheduler: prompt is required")
	}
	if req.DurationSeconds < 0 {
		return Task{}, errors.New("scheduler: durationSeconds must not be negative")
	}
	modes := 0
	if req.CronExpression != "" {
		modes++
	}
	if req.RunAt != "" {
		modes++
	}
	if req.DurationSeconds > 0 {
		modes++
	}
	if modes != 1 {
		return Task{}, errors.New("scheduler: set exactly one of cronExpression, runAt, or durationSeconds")
	}
	if req.MaxIterations < 0 {
		return Task{}, errors.New("scheduler: maxIterations must not be negative")
	}
	var raw [8]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read never fails.
	now := m.now()
	runAt := req.RunAt
	if req.DurationSeconds > 0 {
		runAt = now.Add(time.Duration(req.DurationSeconds) * time.Second).UTC().Format(time.RFC3339)
	}
	t := Task{
		ID:             "sched-" + hex.EncodeToString(raw[:]),
		ThreadID:       req.ThreadID,
		Title:          req.Title,
		Prompt:         req.Prompt,
		CronExpression: req.CronExpression,
		RunAt:          runAt,
		ExactTiming:    req.ExactTiming,
		MaxIterations:  req.MaxIterations,
		CreatedAt:      now,
	}
	next, err := nextRun(t, now)
	if err != nil {
		return Task{}, fmt.Errorf("scheduler: %w", err)
	}
	t.NextRunAt = next

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.commit(func() { m.tasks[t.ID] = t }); err != nil {
		return Task{}, err
	}
	return t, nil
}

// nextRun returns the one-shot time, or the first cron match after after.
func nextRun(t Task, after time.Time) (time.Time, error) {
	if t.CronExpression == "" {
		at, err := time.Parse(time.RFC3339, t.RunAt)
		if err != nil {
			return time.Time{}, fmt.Errorf("runAt must be RFC3339: %w", err)
		}
		return at, nil
	}
	spec, err := ParseCron(t.CronExpression)
	if err != nil {
		return time.Time{}, err
	}
	return spec.Next(after)
}

// List returns the tasks of a thread, or all tasks when threadID is empty, oldest first.
func (m *Manager) List(threadID string) []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Task{}
	for _, t := range m.tasks {
		if threadID == "" || t.ThreadID == threadID {
			out = append(out, t)
		}
	}
	sortTasks(out)
	return out
}

func sortTasks(tasks []Task) {
	slices.SortFunc(tasks, func(a, b Task) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

// Get returns one task.
func (m *Manager) Get(id string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return Task{}, ErrNotFound
	}
	return t, nil
}

// Pause stops a task from firing.
func (m *Manager) Pause(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return ErrNotFound
	}
	t.Paused = true
	return m.commit(func() { m.tasks[id] = t })
}

// Resume re-arms a paused task. Cron runs missed while paused are skipped; an overdue one-shot fires on the next tick.
func (m *Manager) Resume(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return ErrNotFound
	}
	if !t.Paused {
		return nil
	}
	next, err := nextRun(t, m.now())
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	t.Paused, t.NextRunAt = false, next
	return m.commit(func() { m.tasks[id] = t })
}

// Delete removes a task.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[id]; !ok {
		return ErrNotFound
	}
	return m.commit(func() { delete(m.tasks, id) })
}

// Tick fires every due, unpaused task once. Trigger failures are recorded in LastError; the returned error
// reports persistence failures.
func (m *Manager) Tick(now time.Time) error {
	m.mu.Lock()
	var due []Task
	for _, t := range m.tasks {
		if isDue(t, now) {
			due = append(due, t)
		}
	}
	m.mu.Unlock()
	sortTasks(due)

	var errs []error
	for _, t := range due {
		errs = append(errs, m.fire(t.ID, now))
	}
	return errors.Join(errs...)
}

func isDue(t Task, now time.Time) bool {
	return !t.Paused && !t.NextRunAt.IsZero() && !t.NextRunAt.After(now)
}

// fire saves the advanced schedule before triggering, so a crash cannot run the same slot twice.
// A finishing task is parked as paused and removed only once its trigger succeeds, so a failed run is not lost.
func (m *Manager) fire(id string, now time.Time) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || !isDue(t, now) {
		m.mu.Unlock()
		return nil
	}
	t.RunCount++
	t.LastRunAt = now
	t.LastError = ""
	finished := t.CronExpression == "" || (t.MaxIterations > 0 && t.RunCount >= t.MaxIterations)
	t.NextRunAt = time.Time{}
	if !finished {
		next, err := nextRun(t, now)
		t.NextRunAt = next
		finished = err != nil
	}
	t.Paused = finished
	err := m.commit(func() { m.tasks[id] = t })
	m.mu.Unlock()
	if err != nil {
		return err
	}

	// Unlocked, so the trigger may call back into the Manager.
	triggerErr := m.onTrigger(t)

	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.tasks[id]
	switch {
	case !ok:
		return nil
	case triggerErr != nil:
		current.LastError = triggerErr.Error()
		return m.commit(func() { m.tasks[id] = current })
	case finished && current.Paused && current.NextRunAt.IsZero():
		return m.commit(func() { delete(m.tasks, id) })
	}
	return nil
}

// commit applies change and persists it, restoring the previous tasks if the write fails. m.mu must be held.
func (m *Manager) commit(change func()) error {
	previous := maps.Clone(m.tasks)
	change()
	if err := m.save(); err != nil {
		m.tasks = previous
		return fmt.Errorf("scheduler: save: %w", err)
	}
	return nil
}

func (m *Manager) save() error {
	tasks := slices.Collect(maps.Values(m.tasks))
	sortTasks(tasks)
	data, err := json.MarshalIndent(stateFile{Version: fileVersion, Tasks: tasks}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".schedules-*.tmp") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), m.path)
}

// Start ticks in the background until ctx ends or Stop is called.
func (m *Manager) Start(ctx context.Context, tickInterval time.Duration) error {
	if tickInterval <= 0 {
		return errors.New("scheduler: tick interval must be positive")
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if m.cancel != nil {
		return errors.New("scheduler: already started")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.cancel, m.done = cancel, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := m.Tick(m.now()); err != nil {
					log.Printf("scheduler: tick: %v", err)
				}
			}
		}
	}()
	return nil
}

// Stop ends the loop and waits for an in-flight tick. Do not call it from the trigger.
func (m *Manager) Stop() {
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if m.cancel == nil {
		return
	}
	m.cancel()
	<-m.done
	m.cancel, m.done = nil, nil
}
