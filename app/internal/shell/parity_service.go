package shell

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"apex/app/internal/htmlpreview"
	"apex/app/internal/prwatch"
	"apex/app/internal/scheduler"
)

// Event names emitted by ParityService.
const (
	EventPRLinksChanged       = "parity:pr-changed"
	EventSchedulesChanged     = "parity:schedules-changed"
	EventHTMLPreviewChanged   = "parity:preview-changed"
	EventSecretRequestChanged = "parity:secret-request"
)

// Secret request delivery modes and statuses.
const (
	SecretDeliveryEnv  = "env"
	SecretDeliveryFile = "file"

	SecretStatusPending  = "pending"
	SecretStatusApproved = "approved"
	SecretStatusDenied   = "denied"
	SecretStatusExpired  = "expired"
)

const (
	ephemeralSecretsDirName     = "ephemeral-secrets"
	defaultScheduleTickInterval = time.Second
	defaultSecretRequestTimeout = 5 * time.Minute
	maxPendingSecretRequests    = 64
	secretWipeChunkSize         = 4096
)

var (
	errParityClosed        = errors.New("parity service is closed")
	errSecretOutsideBounds = errors.New("secret file is not tracked by this service")
	errSecretNotFound      = errors.New("pending secret request not found or already resolved")
)

// SecretRequest describes an agent-initiated blind one-time secret prompt shown to the operator.
// It never contains plaintext secret values.
type SecretRequest struct {
	ID        string    `json:"id"`
	ThreadID  string    `json:"threadId"`
	Label     string    `json:"label"`
	Prompt    string    `json:"prompt"`
	Delivery  string    `json:"delivery"` // "env" | "file"
	EnvVar    string    `json:"envVar,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	Status    string    `json:"status"` // "pending" | "approved" | "denied" | "expired"
}

// SecretDeliveryResult is returned to the caller of RequestSecret after the operator resolves the prompt.
// For "file" delivery, Value is always empty and FilePath points to a 0600 ephemeral file.
// For "env" delivery, Value holds the secret in memory only and is never logged or persisted.
type SecretDeliveryResult struct {
	Approved bool   `json:"approved"`
	Delivery string `json:"delivery,omitempty"` // "env" | "file"
	EnvVar   string `json:"envVar,omitempty"`
	Value    string `json:"value,omitempty"`
	FilePath string `json:"filePath,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type pendingSecretReq struct {
	req       SecretRequest
	ch        chan SecretDeliveryResult
	cancelCh  chan struct{}
	resolving bool
	closed    bool
}

func (p *pendingSecretReq) cancelLocked() {
	if p != nil && !p.closed {
		p.closed = true
		close(p.cancelCh)
	}
}

type dynamicPRFetcher struct {
	svc *ParityService
}

func (d dynamicPRFetcher) current() prwatch.Fetcher {
	d.svc.mu.RLock()
	f := d.svc.fetcher
	d.svc.mu.RUnlock()
	if f == nil {
		return &prwatch.GHFetcher{}
	}
	return f
}

func (d dynamicPRFetcher) ViewPR(ctx context.Context, prURL string) (prwatch.PRState, error) {
	return d.current().ViewPR(ctx, prURL)
}

func (d dynamicPRFetcher) CILogs(ctx context.Context, ownerRepo, runID string, maxBytes int) (string, error) {
	return d.current().CILogs(ctx, ownerRepo, runID, maxBytes)
}

func (d dynamicPRFetcher) CIRerun(ctx context.Context, ownerRepo, runID string, failedOnly bool) error {
	return d.current().CIRerun(ctx, ownerRepo, runID, failedOnly)
}

// ParityService unites PR watching, scheduled prompt tasks, workspace-confined HTML previews,
// and the interactive blind request_secret queue into one RPC-ready Go service.
type ParityService struct {
	stateDir   string
	emitter    Emitter
	workspaces *WorkspaceRegistry

	prStore   *prwatch.Store
	prWatcher *prwatch.Watcher
	scheduler *scheduler.Manager
	previews  htmlpreview.Manager
	initErr   error

	mu                sync.RWMutex
	fetcher           prwatch.Fetcher
	onPRChange        func(prwatch.ChangeEvent)
	onScheduleTrigger func(scheduler.Task) error
	pollInterval      time.Duration
	tickInterval      time.Duration
	secretTimeout     time.Duration
	started           bool
	closed            bool
	runCancel         context.CancelFunc
	watcherDone       chan struct{}

	secretMu       sync.Mutex
	pendingSecrets map[string]*pendingSecretReq
	ephemeralFiles map[string]struct{}
}

// NewParityService constructs a ParityService rooted at stateDir.
// It initializes prwatch (defaulting to GHFetcher), scheduler, and htmlpreview managers.
func NewParityService(stateDir string, emitter Emitter, workspaces *WorkspaceRegistry) *ParityService {
	dir := strings.TrimSpace(stateDir)
	s := &ParityService{
		stateDir:       dir,
		emitter:        emitter,
		workspaces:     workspaces,
		fetcher:        &prwatch.GHFetcher{},
		pollInterval:   prwatch.DefaultPollInterval,
		tickInterval:   defaultScheduleTickInterval,
		secretTimeout:  defaultSecretRequestTimeout,
		pendingSecrets: make(map[string]*pendingSecretReq),
		ephemeralFiles: make(map[string]struct{}),
	}

	var initErrs []error
	if dir == "" {
		initErrs = append(initErrs, errors.New("parity: stateDir is required"))
	} else {
		store, err := prwatch.NewStore(dir)
		if err != nil {
			initErrs = append(initErrs, err)
		} else {
			s.prStore = store
			watcher, err := prwatch.NewWatcher(prwatch.WatcherConfig{
				Store:    store,
				Fetcher:  dynamicPRFetcher{svc: s},
				OnChange: s.handlePRChange,
			})
			if err != nil {
				initErrs = append(initErrs, err)
			} else {
				s.prWatcher = watcher
			}
		}

		sched, err := scheduler.NewManager(dir, s.handleScheduleTrigger)
		if err != nil {
			initErrs = append(initErrs, err)
		} else {
			s.scheduler = sched
		}
	}
	s.initErr = errors.Join(initErrs...)
	return s
}

func (s *ParityService) emit(event string, payload any) {
	if s == nil || s.emitter == nil {
		return
	}
	s.emitter.Emit(event, payload)
}

func (s *ParityService) handlePRChange(ev prwatch.ChangeEvent) {
	s.emit(EventPRLinksChanged, s.ListPRs(""))
	s.mu.RLock()
	fn := s.onPRChange
	s.mu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

func (s *ParityService) handleScheduleTrigger(task scheduler.Task) error {
	s.mu.RLock()
	fn := s.onScheduleTrigger
	s.mu.RUnlock()
	var err error
	if fn != nil {
		err = fn(task)
	}
	s.emit(EventSchedulesChanged, s.ListSchedules(""))
	return err
}

// SetFetcher overrides the prwatch.Fetcher used by the watcher and CI methods.
// Passing nil restores the default &prwatch.GHFetcher{}.
func (s *ParityService) SetFetcher(f prwatch.Fetcher) {
	if s == nil {
		return
	}
	if f == nil {
		f = &prwatch.GHFetcher{}
	}
	s.mu.Lock()
	s.fetcher = f
	s.mu.Unlock()
}

// SetOnPRChange registers a callback invoked whenever a watched PR transitions state.
func (s *ParityService) SetOnPRChange(fn func(prwatch.ChangeEvent)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onPRChange = fn
	s.mu.Unlock()
}

// SetOnScheduleTrigger registers the callback invoked when a scheduled task fires.
func (s *ParityService) SetOnScheduleTrigger(fn func(scheduler.Task) error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onScheduleTrigger = fn
	s.mu.Unlock()
}

// Start launches background PR polling and schedule ticking until ctx is cancelled or Shutdown runs.
// Calling Start while already running or after Shutdown is a no-op.
func (s *ParityService) Start(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errParityClosed
	}
	if s.started {
		s.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	watcher := s.prWatcher
	sched := s.scheduler
	pollInterval := s.pollInterval
	tickInterval := s.tickInterval
	if pollInterval <= 0 {
		pollInterval = prwatch.DefaultPollInterval
	}
	if tickInterval <= 0 {
		tickInterval = defaultScheduleTickInterval
	}
	s.started = true
	s.runCancel = cancel
	var done chan struct{}
	if watcher != nil {
		done = make(chan struct{})
		s.watcherDone = done
	}
	s.mu.Unlock()

	if sched != nil {
		if err := sched.Start(runCtx, tickInterval); err != nil {
			cancel()
			s.mu.Lock()
			s.started = false
			s.runCancel = nil
			s.watcherDone = nil
			s.mu.Unlock()
			if done != nil {
				close(done)
			}
			return err
		}
	}

	if watcher != nil {
		watcher.Start(pollInterval)
		go func() {
			defer close(done)
			<-runCtx.Done()
			watcher.Stop()
		}()
	}
	return nil
}

// Shutdown stops background loops, cancels pending secret requests, and zero-wipes all tracked
// ephemeral secret files. It is safe to call multiple times.
func (s *ParityService) Shutdown() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.runCancel
	s.runCancel = nil
	watcherDone := s.watcherDone
	s.watcherDone = nil
	watcher := s.prWatcher
	sched := s.scheduler
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if watcher != nil {
		watcher.Stop()
	}
	if watcherDone != nil {
		<-watcherDone
	}
	if sched != nil {
		sched.Stop()
	}

	s.secretMu.Lock()
	hadPending := len(s.pendingSecrets) > 0
	for _, p := range s.pendingSecrets {
		p.cancelLocked()
	}
	clear(s.pendingSecrets)

	files := make([]string, 0, len(s.ephemeralFiles))
	for path := range s.ephemeralFiles {
		files = append(files, path)
	}
	clear(s.ephemeralFiles)
	s.secretMu.Unlock()

	if hadPending {
		s.emit(EventSecretRequestChanged, []SecretRequest{})
	}
	for _, path := range files {
		_ = zeroWipeAndRemove(path)
	}
}

// ServiceShutdown stops background parity loops when Wails exits; it is not bound to the frontend.
func (s *ParityService) ServiceShutdown() error {
	s.Shutdown()
	return nil
}

// --- PR Linking, Watching & CI ---

func (s *ParityService) prStoreOrErr() (*prwatch.Store, error) {
	if s == nil || s.prStore == nil {
		if s != nil && s.initErr != nil {
			return nil, s.initErr
		}
		return nil, errors.New("parity: prwatch store is unavailable")
	}
	return s.prStore, nil
}

func (s *ParityService) currentFetcher() prwatch.Fetcher {
	if s == nil {
		return &prwatch.GHFetcher{}
	}
	return dynamicPRFetcher{svc: s}
}

// LinkPR attaches url to threadID and broadcasts EventPRLinksChanged.
func (s *ParityService) LinkPR(threadID, url string) (prwatch.PRLink, error) {
	store, err := s.prStoreOrErr()
	if err != nil {
		return prwatch.PRLink{}, err
	}
	link, err := store.Link(threadID, url)
	if err != nil {
		return prwatch.PRLink{}, err
	}
	s.emit(EventPRLinksChanged, store.List(""))
	return link, nil
}

// LinkPRs validates and attaches multiple PR URLs to threadID atomically, broadcasting EventPRLinksChanged.
func (s *ParityService) LinkPRs(threadID string, urls []string) ([]prwatch.PRLink, error) {
	store, err := s.prStoreOrErr()
	if err != nil {
		return nil, err
	}
	links, err := store.LinkMany(threadID, urls)
	if err != nil {
		return nil, err
	}
	s.emit(EventPRLinksChanged, store.List(""))
	return links, nil
}

// UnlinkPR removes a PR link from threadID and broadcasts EventPRLinksChanged.
func (s *ParityService) UnlinkPR(threadID, url string) error {
	store, err := s.prStoreOrErr()
	if err != nil {
		return err
	}
	if err := store.Unlink(threadID, url); err != nil {
		return err
	}
	s.emit(EventPRLinksChanged, store.List(""))
	return nil
}

// WatchPR toggles background watch polling for a linked PR and broadcasts EventPRLinksChanged.
func (s *ParityService) WatchPR(threadID, url string, watch bool) (prwatch.PRLink, error) {
	store, err := s.prStoreOrErr()
	if err != nil {
		return prwatch.PRLink{}, err
	}
	link, err := store.SetWatched(threadID, url, watch)
	if err != nil {
		return prwatch.PRLink{}, err
	}
	s.emit(EventPRLinksChanged, store.List(""))
	return link, nil
}

// ListPRs returns linked PRs for threadID, or all linked PRs when threadID is empty.
func (s *ParityService) ListPRs(threadID string) []prwatch.PRLink {
	if s == nil || s.prStore == nil {
		return []prwatch.PRLink{}
	}
	list := s.prStore.List(threadID)
	if list == nil {
		return []prwatch.PRLink{}
	}
	return list
}

// CILogs retrieves failed workflow run logs capped at maxBytes.
func (s *ParityService) CILogs(ctx context.Context, ownerRepo, runID string, maxBytes int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.currentFetcher().CILogs(ctx, ownerRepo, runID, maxBytes)
}

// CIRerun triggers a GitHub Actions workflow rerun.
func (s *ParityService) CIRerun(ctx context.Context, ownerRepo, runID string, failedOnly bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.currentFetcher().CIRerun(ctx, ownerRepo, runID, failedOnly)
}

// GetCILogs is the JSON-RPC wrapper around CILogs (30s timeout) exposed to the Svelte frontend.
func (s *ParityService) GetCILogs(ownerRepo, runID string, maxBytes int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.CILogs(ctx, ownerRepo, runID, maxBytes)
}

// TriggerCIRerun is the JSON-RPC wrapper around CIRerun (30s timeout) exposed to the Svelte frontend.
func (s *ParityService) TriggerCIRerun(ownerRepo, runID string, failedOnly bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.CIRerun(ctx, ownerRepo, runID, failedOnly)
}

// --- Scheduled Tasks ---

func (s *ParityService) schedulerOrErr() (*scheduler.Manager, error) {
	if s == nil || s.scheduler == nil {
		if s != nil && s.initErr != nil {
			return nil, s.initErr
		}
		return nil, errors.New("parity: scheduler is unavailable")
	}
	return s.scheduler, nil
}

// CreateSchedule creates and persists a new scheduled prompt task and emits EventSchedulesChanged.
func (s *ParityService) CreateSchedule(req scheduler.CreateRequest) (scheduler.Task, error) {
	mgr, err := s.schedulerOrErr()
	if err != nil {
		return scheduler.Task{}, err
	}
	task, err := mgr.Create(req)
	if err != nil {
		return scheduler.Task{}, err
	}
	s.emit(EventSchedulesChanged, mgr.List(""))
	return task, nil
}

// ListSchedules returns scheduled tasks for threadID, or all tasks when threadID is empty.
func (s *ParityService) ListSchedules(threadID string) []scheduler.Task {
	if s == nil || s.scheduler == nil {
		return []scheduler.Task{}
	}
	list := s.scheduler.List(threadID)
	if list == nil {
		return []scheduler.Task{}
	}
	return list
}

// PauseSchedule pauses a scheduled task and emits EventSchedulesChanged.
func (s *ParityService) PauseSchedule(id string) error {
	mgr, err := s.schedulerOrErr()
	if err != nil {
		return err
	}
	if err := mgr.Pause(id); err != nil {
		return err
	}
	s.emit(EventSchedulesChanged, mgr.List(""))
	return nil
}

// ResumeSchedule resumes a paused scheduled task and emits EventSchedulesChanged.
func (s *ParityService) ResumeSchedule(id string) error {
	mgr, err := s.schedulerOrErr()
	if err != nil {
		return err
	}
	if err := mgr.Resume(id); err != nil {
		return err
	}
	s.emit(EventSchedulesChanged, mgr.List(""))
	return nil
}

// DeleteSchedule deletes a scheduled task and emits EventSchedulesChanged.
func (s *ParityService) DeleteSchedule(id string) error {
	mgr, err := s.schedulerOrErr()
	if err != nil {
		return err
	}
	if err := mgr.Delete(id); err != nil {
		return err
	}
	s.emit(EventSchedulesChanged, mgr.List(""))
	return nil
}

// --- HTML Previews (workspace-confined) ---

// CreateHTMLPreview stores a sandboxed HTML preview and emits EventHTMLPreviewChanged.
// When req.FilePath is set, the canonical path must lie inside a registered workspace root.
func (s *ParityService) CreateHTMLPreview(req htmlpreview.CreateRequest) (htmlpreview.Preview, error) {
	if s == nil {
		return htmlpreview.Preview{}, errors.New("parity: service is unavailable")
	}
	if req.FilePath != "" {
		safePath, err := s.confinePreviewFilePath(req.FilePath)
		if err != nil {
			return htmlpreview.Preview{}, err
		}
		req.FilePath = safePath
	}
	preview, err := s.previews.Create(req)
	if err != nil {
		return htmlpreview.Preview{}, err
	}
	s.emit(EventHTMLPreviewChanged, s.previews.List(""))
	return preview, nil
}

func (s *ParityService) confinePreviewFilePath(rawPath string) (string, error) {
	if strings.ContainsRune(rawPath, '\x00') {
		return "", errors.New("htmlpreview: filePath contains null byte")
	}
	clean := filepath.Clean(rawPath)
	if !filepath.IsAbs(clean) || strings.HasPrefix(filepath.VolumeName(clean), `\\`) {
		return "", errors.New("htmlpreview: filePath must be an absolute local path")
	}
	if s.workspaces == nil {
		return "", errors.New("htmlpreview: filePath is outside registered workspaces")
	}
	groups := s.workspaces.allRoots()
	if len(groups) == 0 {
		return "", errors.New("htmlpreview: filePath is outside registered workspaces")
	}

	// Refuse symlink leaf directly before resolving parent directory symlinks.
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("htmlpreview: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("htmlpreview: filePath must be a regular file, not a symlink or directory")
	}

	realPath, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("htmlpreview: %w", err)
	}
	realPath = filepath.Clean(realPath)

	for _, roots := range groups {
		for _, root := range roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			realRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
			if err != nil {
				continue
			}
			realRoot = filepath.Clean(realRoot)
			if isPathStrictlyInside(realRoot, realPath) {
				return realPath, nil
			}
		}
	}
	return "", errors.New("htmlpreview: filePath is outside registered workspaces")
}

func isPathStrictlyInside(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// GetHTMLPreview returns metadata for one preview.
func (s *ParityService) GetHTMLPreview(id string) (htmlpreview.Preview, error) {
	if s == nil {
		return htmlpreview.Preview{}, htmlpreview.ErrNotFound
	}
	return s.previews.Get(id)
}

// RenderHTMLPreview returns the sandboxed HTML document for one preview.
func (s *ParityService) RenderHTMLPreview(id string) (string, error) {
	if s == nil {
		return "", htmlpreview.ErrNotFound
	}
	return s.previews.RenderHTML(id)
}

// ListHTMLPreviews returns preview metadata for threadID, or all previews when threadID is empty.
func (s *ParityService) ListHTMLPreviews(threadID string) []htmlpreview.Preview {
	if s == nil {
		return []htmlpreview.Preview{}
	}
	list := s.previews.List(threadID)
	if list == nil {
		return []htmlpreview.Preview{}
	}
	return list
}

// DeleteHTMLPreview removes a preview and emits EventHTMLPreviewChanged.
func (s *ParityService) DeleteHTMLPreview(id string) error {
	if s == nil {
		return htmlpreview.ErrNotFound
	}
	if err := s.previews.Delete(id); err != nil {
		return err
	}
	s.emit(EventHTMLPreviewChanged, s.previews.List(""))
	return nil
}

// --- Interactive request_secret Blind Prompt Queue ---

func (s *ParityService) listPendingSecretsLocked() []SecretRequest {
	out := make([]SecretRequest, 0, len(s.pendingSecrets))
	for _, p := range s.pendingSecrets {
		out = append(out, p.req)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ListPendingSecrets returns all pending blind secret requests (oldest first, zero secret values).
func (s *ParityService) ListPendingSecrets() []SecretRequest {
	if s == nil {
		return []SecretRequest{}
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	return s.listPendingSecretsLocked()
}

// RequestSecret queues a pending one-time secret prompt, emits EventSecretRequestChanged, and blocks
// until the operator submits or denies it, ctx cancels, timeout expires, or Shutdown runs.
func (s *ParityService) RequestSecret(ctx context.Context, req SecretRequest) (SecretDeliveryResult, error) {
	if s == nil {
		return SecretDeliveryResult{}, errParityClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	delivery := strings.ToLower(strings.TrimSpace(req.Delivery))
	if delivery != SecretDeliveryEnv && delivery != SecretDeliveryFile {
		return SecretDeliveryResult{}, fmt.Errorf("parity: invalid secret delivery mode %q (must be %q or %q)", req.Delivery, SecretDeliveryEnv, SecretDeliveryFile)
	}
	if delivery == SecretDeliveryFile && strings.TrimSpace(s.stateDir) == "" {
		return SecretDeliveryResult{}, errors.New("parity: stateDir is required for file secret delivery")
	}

	req.Delivery = delivery
	req.ThreadID = strings.TrimSpace(req.ThreadID)
	req.Label = strings.TrimSpace(req.Label)
	req.Prompt = strings.TrimSpace(req.Prompt)
	req.EnvVar = strings.TrimSpace(req.EnvVar)
	if strings.TrimSpace(req.ID) == "" {
		var raw [8]byte
		_, _ = rand.Read(raw[:])
		req.ID = "sreq-" + hex.EncodeToString(raw[:])
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = time.Now().UTC()
	}
	req.Status = SecretStatusPending

	pending := &pendingSecretReq{
		req:      req,
		ch:       make(chan SecretDeliveryResult, 1),
		cancelCh: make(chan struct{}),
	}

	s.mu.RLock()
	closed := s.closed
	timeout := s.secretTimeout
	s.mu.RUnlock()
	if closed {
		return SecretDeliveryResult{}, errParityClosed
	}
	if timeout <= 0 {
		timeout = defaultSecretRequestTimeout
	}

	s.secretMu.Lock()
	s.mu.RLock()
	closed = s.closed
	s.mu.RUnlock()
	if closed {
		s.secretMu.Unlock()
		return SecretDeliveryResult{}, errParityClosed
	}
	if len(s.pendingSecrets) >= maxPendingSecretRequests {
		s.secretMu.Unlock()
		return SecretDeliveryResult{}, errors.New("parity: too many pending secret requests")
	}
	if _, exists := s.pendingSecrets[req.ID]; exists {
		s.secretMu.Unlock()
		return SecretDeliveryResult{}, fmt.Errorf("parity: duplicate secret request id %q", req.ID)
	}
	s.pendingSecrets[req.ID] = pending
	snapshot := s.listPendingSecretsLocked()
	s.secretMu.Unlock()

	s.emit(EventSecretRequestChanged, snapshot)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	removeIfPending := func() {
		s.secretMu.Lock()
		cur, exists := s.pendingSecrets[req.ID]
		var next []SecretRequest
		if exists && cur == pending {
			delete(s.pendingSecrets, req.ID)
			next = s.listPendingSecretsLocked()
		}
		s.secretMu.Unlock()
		if next != nil {
			s.emit(EventSecretRequestChanged, next)
		}
	}

	select {
	case res := <-pending.ch:
		return res, nil
	case <-pending.cancelCh:
		return SecretDeliveryResult{Approved: false, Reason: "service shutting down"}, errParityClosed
	case <-ctx.Done():
		removeIfPending()
		return SecretDeliveryResult{}, ctx.Err()
	case <-timer.C:
		removeIfPending()
		return SecretDeliveryResult{}, context.DeadlineExceeded
	}
}

// SubmitSecret fulfills a pending secret request without logging or persisting the plaintext value.
// For "file" delivery, the secret is written to a 0600 ephemeral file under <stateDir>/ephemeral-secrets/
// and only the file path is delivered to the waiting caller.
func (s *ParityService) SubmitSecret(id, value string) error {
	if s == nil {
		return errParityClosed
	}
	reqID := strings.TrimSpace(id)
	if reqID == "" {
		return errors.New("parity: secret request id is required")
	}
	if value == "" {
		return errors.New("parity: secret value must not be empty")
	}

	s.secretMu.Lock()
	pending, ok := s.pendingSecrets[reqID]
	if !ok {
		s.secretMu.Unlock()
		return errSecretNotFound
	}
	if pending.resolving {
		s.secretMu.Unlock()
		return errors.New("parity: secret request is already being resolved")
	}
	pending.resolving = true
	origReq := pending.req
	s.secretMu.Unlock()

	resetResolving := func() {
		s.secretMu.Lock()
		if cur, exists := s.pendingSecrets[reqID]; exists && cur == pending {
			pending.resolving = false
		}
		s.secretMu.Unlock()
	}

	var result SecretDeliveryResult
	var filePath string

	switch origReq.Delivery {
	case SecretDeliveryFile:
		path, err := s.writeEphemeralSecret(value)
		if err != nil {
			resetResolving()
			return err
		}
		filePath = path
		result = SecretDeliveryResult{
			Approved: true,
			Delivery: SecretDeliveryFile,
			FilePath: path,
		}
	case SecretDeliveryEnv:
		result = SecretDeliveryResult{
			Approved: true,
			Delivery: SecretDeliveryEnv,
			EnvVar:   origReq.EnvVar,
			Value:    value,
		}
	default:
		resetResolving()
		return fmt.Errorf("parity: invalid secret delivery mode %q", origReq.Delivery)
	}

	s.secretMu.Lock()
	cur, exists := s.pendingSecrets[reqID]
	var snapshot []SecretRequest
	if !exists || cur != pending {
		s.secretMu.Unlock()
		if filePath != "" {
			_ = s.CleanupSecretFile(filePath)
		}
		return errSecretNotFound
	}
	delete(s.pendingSecrets, reqID)
	snapshot = s.listPendingSecretsLocked()
	s.secretMu.Unlock()

	select {
	case pending.ch <- result:
	default:
	}

	s.emit(EventSecretRequestChanged, snapshot)
	return nil
}

// DenySecret rejects a pending secret request and wakes the waiting caller.
func (s *ParityService) DenySecret(id, reason string) error {
	if s == nil {
		return errParityClosed
	}
	reqID := strings.TrimSpace(id)
	if reqID == "" {
		return errors.New("parity: secret request id is required")
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "user denied secret request"
	}

	s.secretMu.Lock()
	pending, ok := s.pendingSecrets[reqID]
	if !ok {
		s.secretMu.Unlock()
		return errSecretNotFound
	}
	if pending.resolving {
		s.secretMu.Unlock()
		return errors.New("parity: secret request is already being resolved")
	}
	delete(s.pendingSecrets, reqID)
	snapshot := s.listPendingSecretsLocked()
	s.secretMu.Unlock()

	select {
	case pending.ch <- SecretDeliveryResult{Approved: false, Reason: cleanReason}:
	default:
	}
	s.emit(EventSecretRequestChanged, snapshot)
	return nil
}

func (s *ParityService) writeEphemeralSecret(value string) (string, error) {
	dir := filepath.Join(s.stateDir, ephemeralSecretsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("parity: create ephemeral secrets dir: %w", err)
	}
	f, err := os.CreateTemp(dir, "secret-*.tmp")
	if err != nil {
		return "", fmt.Errorf("parity: create ephemeral secret file: %w", err)
	}
	path := filepath.Clean(f.Name())
	cleanup := true
	defer func() {
		if cleanup {
			_ = zeroWipeAndRemove(path)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("parity: chmod ephemeral secret file: %w", err)
	}

	buf := []byte(value)
	defer clear(buf)
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("parity: write ephemeral secret file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("parity: sync ephemeral secret file: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("parity: close ephemeral secret file: %w", err)
	}

	s.secretMu.Lock()
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		s.secretMu.Unlock()
		return "", errParityClosed
	}
	s.ephemeralFiles[path] = struct{}{}
	s.secretMu.Unlock()

	cleanup = false
	return path, nil
}

// CleanupSecretFile zero-wipes and deletes a tracked ephemeral secret file created by RequestSecret.
// It refuses to touch any path not tracked by this ParityService instance.
func (s *ParityService) CleanupSecretFile(path string) error {
	if s == nil {
		return errParityClosed
	}
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" {
		return errSecretOutsideBounds
	}
	s.secretMu.Lock()
	_, tracked := s.ephemeralFiles[clean]
	if tracked {
		delete(s.ephemeralFiles, clean)
	}
	s.secretMu.Unlock()
	if !tracked {
		return errSecretOutsideBounds
	}
	return zeroWipeAndRemove(clean)
}

func zeroWipeAndRemove(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var wipeErr error
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		zeros := make([]byte, secretWipeChunkSize)
		remaining := info.Size()
		for remaining > 0 {
			n := int64(len(zeros))
			if remaining < n {
				n = remaining
			}
			written, werr := f.Write(zeros[:n])
			remaining -= int64(written)
			if werr != nil {
				wipeErr = werr
				break
			}
		}
		if wipeErr == nil {
			wipeErr = f.Sync()
		}
	}
	closeErr := f.Close()
	removeErr := os.Remove(path)
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(wipeErr, closeErr, removeErr)
}
