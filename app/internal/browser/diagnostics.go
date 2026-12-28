package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	diagnosticsSchemaVersion = 1
	maxErrorLogRing          = 500
	maxErrorLogBytes         = 2 << 20 // 2 MiB rotation threshold
	maxErrorLogLines         = 2000
	latencyWindowSize        = 256
	telemetryPersistDebounce = 250 * time.Millisecond
	diagnosticsEmitThrottle  = 200 * time.Millisecond
	redactedToken            = "[REDACTED]"
)

// ErrorCategory classifies structured browser diagnostics errors.
type ErrorCategory string

const (
	ErrCatLoad          ErrorCategory = "load"
	ErrCatCDP           ErrorCategory = "cdp"
	ErrCatConsole       ErrorCategory = "console"
	ErrCatCrash         ErrorCategory = "crash"
	ErrCatPolicyBlocked ErrorCategory = "policy_blocked"
	ErrCatToolError     ErrorCategory = "tool_error"
	ErrCatInputError    ErrorCategory = "input_error"
)

// TelemetryMode identifies whether an action/session slice is agentic or human.
type TelemetryMode string

const (
	TelemetryModeAgentic TelemetryMode = "agentic"
	TelemetryModeHuman   TelemetryMode = "human"
)

type actionModeCtxKey struct{}

// WithActionMode tags a context with TelemetryMode ("agentic" or "human").
func WithActionMode(ctx context.Context, mode TelemetryMode) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, actionModeCtxKey{}, normalizeTelemetryMode(mode))
}

// ActionModeFromContext retrieves the TelemetryMode attached via WithActionMode.
func ActionModeFromContext(ctx context.Context) (TelemetryMode, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(actionModeCtxKey{}).(TelemetryMode)
	if !ok || (v != TelemetryModeAgentic && v != TelemetryModeHuman) {
		return "", false
	}
	return v, true
}

func normalizeTelemetryMode(m TelemetryMode) TelemetryMode {
	if m == TelemetryModeHuman {
		return TelemetryModeHuman
	}
	return TelemetryModeAgentic
}

// ErrorLogEntry is a secret-scrubbed structured browser error record.
type ErrorLogEntry struct {
	ID        uint64        `json:"id"`
	Timestamp time.Time     `json:"timestamp"`
	Category  ErrorCategory `json:"category"`
	Severity  string        `json:"severity"`
	Source    string        `json:"source"`
	TabID     string        `json:"tabId,omitempty"`
	Mode      string        `json:"mode,omitempty"`
	Action    string        `json:"action,omitempty"`
	Code      string        `json:"code,omitempty"`
	URL       string        `json:"url,omitempty"`
	Message   string        `json:"message"`
}

// ActionCounts tracks action volume broken down by operation type.
type ActionCounts struct {
	Navigations int64 `json:"navigations"`
	Clicks      int64 `json:"clicks"`
	Types       int64 `json:"types"`
	Scrolls     int64 `json:"scrolls"`
	Screenshots int64 `json:"screenshots"`
	Snapshots   int64 `json:"snapshots"`
	Evals       int64 `json:"evals"`
	Autofills   int64 `json:"autofills"`
	Other       int64 `json:"other"`
	Total       int64 `json:"total"`
}

// ModeTelemetry tracks action counts, outcomes, turns, and elapsed time for one mode.
type ModeTelemetry struct {
	Actions      ActionCounts `json:"actions"`
	SuccessCount int64        `json:"successCount"`
	FailureCount int64        `json:"failureCount"`
	Turns        int64        `json:"turns"`
	DurationMs   int64        `json:"durationMs"`
}

// LatencyStats summarizes latency over all recorded samples and P50 over a bounded rolling window.
type LatencyStats struct {
	Count  int64   `json:"count"`
	LastMs int64   `json:"lastMs"`
	AvgMs  float64 `json:"avgMs"`
	P50Ms  int64   `json:"p50Ms"`
	MaxMs  int64   `json:"maxMs"`
}

// TelemetryStats holds aggregated or per-tab telemetry metrics.
type TelemetryStats struct {
	TotalActions       int64                    `json:"totalActions"`
	SuccessCount       int64                    `json:"successCount"`
	FailureCount       int64                    `json:"failureCount"`
	ByMode             map[string]ModeTelemetry `json:"byMode"`
	ModeSwitches       int64                    `json:"modeSwitches"`
	AwaitingHumanCount int64                    `json:"awaitingHumanCount"`
	ErrorsByCategory   map[string]int64         `json:"errorsByCategory"`
	Latency            LatencyStats             `json:"latency"`
	NavigationLatency  LatencyStats             `json:"navigationLatency"`
}

// TabTelemetry stores telemetry state for a single browser tab.
type TabTelemetry struct {
	TabID       string         `json:"tabId"`
	CurrentMode TelemetryMode  `json:"currentMode"`
	CreatedAt   time.Time      `json:"createdAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
	Closed      bool           `json:"closed"`
	Stats       TelemetryStats `json:"stats"`
}

// TelemetrySnapshot is the serialized snapshot of aggregate and per-tab telemetry.
type TelemetrySnapshot struct {
	Version   int                     `json:"version"`
	UpdatedAt time.Time               `json:"updatedAt"`
	Aggregate TelemetryStats          `json:"aggregate"`
	Tabs      map[string]TabTelemetry `json:"tabs"`
}

// DiagnosticsExport bundles telemetry and scrubbed error logs for export.
type DiagnosticsExport struct {
	ExportedAt time.Time       `json:"exportedAt"`
	Telemetry  TelemetrySnapshot `json:"telemetry"`
	Errors     []ErrorLogEntry `json:"errors"`
}

type latencyAccumulator struct {
	count   int64
	sumMs   int64
	lastMs  int64
	maxMs   int64
	samples []int64
	pos     int
}

func (l *latencyAccumulator) add(ms int64) {
	if ms < 0 {
		ms = 0
	}
	l.count++
	l.sumMs += ms
	l.lastMs = ms
	if ms > l.maxMs {
		l.maxMs = ms
	}
	if len(l.samples) < latencyWindowSize {
		l.samples = append(l.samples, ms)
	} else {
		l.samples[l.pos] = ms
		l.pos = (l.pos + 1) % latencyWindowSize
	}
}

func (l *latencyAccumulator) seedFromStats(s LatencyStats) {
	if s.Count <= 0 {
		return
	}
	l.count = s.Count
	l.lastMs = s.LastMs
	l.maxMs = s.MaxMs
	l.sumMs = int64(s.AvgMs * float64(s.Count))
	if s.P50Ms > 0 {
		l.samples = []int64{s.P50Ms}
	}
}

func (l *latencyAccumulator) stats() LatencyStats {
	if l.count == 0 {
		return LatencyStats{}
	}
	out := LatencyStats{
		Count:  l.count,
		LastMs: l.lastMs,
		AvgMs:  float64(l.sumMs) / float64(l.count),
		MaxMs:  l.maxMs,
	}
	if len(l.samples) > 0 {
		cp := make([]int64, len(l.samples))
		copy(cp, l.samples)
		sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
		out.P50Ms = cp[(len(cp)-1)/2]
	}
	return out
}

type tabTracker struct {
	data          TabTelemetry
	modeEnteredAt time.Time
	latency       latencyAccumulator
	navLatency    latencyAccumulator
}

// DiagnosticsStore manages bounded secret-scrubbed browser error logs and persisted telemetry.
type DiagnosticsStore struct {
	mu            sync.Mutex
	dir           string // <stateDir>/browser
	errorsPath    string
	telemetryPath string
	onChange      func(TelemetrySnapshot)

	nextID     uint64
	errors     []ErrorLogEntry
	logFile    *os.File
	logBytes   int64
	logLines   int
	aggStats   TelemetryStats
	aggLat     latencyAccumulator
	aggNavLat  latencyAccumulator
	tabs       map[string]*tabTracker
	updatedAt  time.Time

	persistTimer *time.Timer
	dirty        bool
	emitTimer    *time.Timer
	emitPending  bool
	lastEmit     time.Time
	closed       bool
}

// NewDiagnosticsStore creates a DiagnosticsStore backed by <stateDir>/browser
// (or in-memory only when stateDir is empty).
func NewDiagnosticsStore(stateDir string, onChange func(TelemetrySnapshot)) *DiagnosticsStore {
	s := &DiagnosticsStore{
		onChange:  onChange,
		aggStats:  newTelemetryStats(),
		tabs:      make(map[string]*tabTracker),
		updatedAt: time.Now().UTC(),
		nextID:    1,
	}
	if strings.TrimSpace(stateDir) != "" {
		s.dir = filepath.Join(stateDir, "browser")
		s.errorsPath = filepath.Join(s.dir, "errors.jsonl")
		s.telemetryPath = filepath.Join(s.dir, "telemetry.json")
		if err := os.MkdirAll(s.dir, 0o700); err == nil {
			_ = os.Chmod(s.dir, 0o700)
			s.loadTelemetryLocked()
			s.loadErrorsTailLocked()
		}
	}
	return s
}

func newTelemetryStats() TelemetryStats {
	return TelemetryStats{
		ByMode: map[string]ModeTelemetry{
			string(TelemetryModeAgentic): {},
			string(TelemetryModeHuman):   {},
		},
		ErrorsByCategory: make(map[string]int64),
	}
}

func ensureStatsMaps(st *TelemetryStats) {
	if st.ByMode == nil {
		st.ByMode = make(map[string]ModeTelemetry)
	}
	if _, ok := st.ByMode[string(TelemetryModeAgentic)]; !ok {
		st.ByMode[string(TelemetryModeAgentic)] = ModeTelemetry{}
	}
	if _, ok := st.ByMode[string(TelemetryModeHuman)]; !ok {
		st.ByMode[string(TelemetryModeHuman)] = ModeTelemetry{}
	}
	if st.ErrorsByCategory == nil {
		st.ErrorsByCategory = make(map[string]int64)
	}
}

func cloneStats(st TelemetryStats) TelemetryStats {
	cp := st
	cp.ByMode = make(map[string]ModeTelemetry, len(st.ByMode))
	for k, v := range st.ByMode {
		cp.ByMode[k] = v
	}
	cp.ErrorsByCategory = make(map[string]int64, len(st.ErrorsByCategory))
	for k, v := range st.ErrorsByCategory {
		cp.ErrorsByCategory[k] = v
	}
	return cp
}

// --- Secret scrubbing ---

var sensitiveQueryParams = map[string]bool{
	"token":         true,
	"access_token":  true,
	"id_token":      true,
	"refresh_token": true,
	"api_key":       true,
	"apikey":        true,
	"key":           true,
	"secret":        true,
	"password":      true,
	"passwd":        true,
	"pwd":           true,
	"auth":          true,
	"authorization": true,
	"session":       true,
	"sig":           true,
	"signature":     true,
	"code":          true,
	"jwt":           true,
	"bearer":        true,
}

var (
	reURLUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s@?#]+)@`)
	reBearerToken = regexp.MustCompile(`(?i)\b(bearer\s+)[^\s"',;)}]+`)
	reKVSecret    = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|access_token|id_token|refresh_token|api_key|apikey|authorization|session|jwt)\s*([=:])\s*("[^"]*"|'[^']*'|[^\s&,;)}]+)`)
	reJSONSecret  = regexp.MustCompile(`(?i)("(?:password|passwd|pwd|secret|token|access_token|id_token|refresh_token|api_key|apikey|authorization|session|jwt)"\s*:\s*)"(?:\\.|[^"\\])*"`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&#](?:token|access_token|id_token|refresh_token|api_key|apikey|key|secret|password|passwd|pwd|auth|authorization|session|sig|signature|code|jwt|bearer)=)[^&#\s"'<>]+`)
)

// ScrubURL removes URL userinfo and redacts sensitive query parameter values.
func ScrubURL(raw string, taint *TabTaintSet) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if taint != nil {
		s, _ = taint.Scrub(s)
	}
	if u, err := url.Parse(s); err == nil && u.Scheme != "" {
		if u.User != nil {
			u.User = url.User(redactedToken)
		}
		if u.RawQuery != "" {
			u.RawQuery = scrubRawQuery(u.RawQuery)
		}
		if u.Fragment != "" && strings.Contains(u.Fragment, "=") {
			u.Fragment = scrubRawQuery(u.Fragment)
		}
		out := u.String()
		// url.String percent-encodes brackets inside User and redactedToken; normalize cleanly.
		out = strings.ReplaceAll(out, "%5BREDACTED%5D", redactedToken)
		out = reURLUserinfo.ReplaceAllString(out, "${1}"+redactedToken+"@")
		return out
	}
	s = reURLUserinfo.ReplaceAllString(s, "${1}"+redactedToken+"@")
	s = reQuerySecret.ReplaceAllString(s, "${1}"+redactedToken)
	return s
}

func scrubRawQuery(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	changed := false
	for i, part := range parts {
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		key := part[:eq]
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			decodedKey = key
		}
		if sensitiveQueryParams[strings.ToLower(decodedKey)] {
			parts[i] = key + "=" + redactedToken
			changed = true
		}
	}
	if !changed {
		return rawQuery
	}
	return strings.Join(parts, "&")
}

// ScrubErrorText removes Vault taint secrets, URL credentials, query tokens,
// Bearer tokens, and inline secret key=value / JSON pairs from text.
func ScrubErrorText(raw string, taint *TabTaintSet) string {
	if raw == "" {
		return ""
	}
	s := raw
	if taint != nil {
		s, _ = taint.Scrub(s)
	}
	s = reURLUserinfo.ReplaceAllString(s, "${1}"+redactedToken+"@")
	s = reQuerySecret.ReplaceAllString(s, "${1}"+redactedToken)
	s = reJSONSecret.ReplaceAllString(s, `${1}"`+redactedToken+`"`)
	s = reBearerToken.ReplaceAllString(s, "${1}"+redactedToken)
	s = reKVSecret.ReplaceAllString(s, "${1}${2}"+redactedToken)
	return s
}

// --- Persistence loading ---

func (s *DiagnosticsStore) loadTelemetryLocked() {
	if s.telemetryPath == "" {
		return
	}
	raw, err := os.ReadFile(s.telemetryPath)
	if err != nil || len(raw) == 0 {
		return
	}
	var snap TelemetrySnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return
	}
	if snap.Version != diagnosticsSchemaVersion {
		return
	}
	ensureStatsMaps(&snap.Aggregate)
	s.aggStats = snap.Aggregate
	s.aggLat.seedFromStats(snap.Aggregate.Latency)
	s.aggNavLat.seedFromStats(snap.Aggregate.NavigationLatency)
	s.updatedAt = snap.UpdatedAt
	if s.updatedAt.IsZero() {
		s.updatedAt = time.Now().UTC()
	}
	for id, tt := range snap.Tabs {
		if id == "" {
			continue
		}
		tt.TabID = id
		tt.CurrentMode = normalizeTelemetryMode(tt.CurrentMode)
		// Tabs loaded from a previous process session are closed; don't accrue stale wall time.
		tt.Closed = true
		ensureStatsMaps(&tt.Stats)
		tr := &tabTracker{data: tt}
		tr.latency.seedFromStats(tt.Stats.Latency)
		tr.navLatency.seedFromStats(tt.Stats.NavigationLatency)
		s.tabs[id] = tr
	}
}

func (s *DiagnosticsStore) loadErrorsTailLocked() {
	if s.errorsPath == "" {
		return
	}
	f, err := os.Open(s.errorsPath)
	if err != nil {
		return
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil {
		s.logBytes = info.Size()
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16<<10), 256<<10)
	var maxID uint64
	lines := 0
	for scanner.Scan() {
		lines++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry ErrorLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.ID > maxID {
			maxID = entry.ID
		}
		s.errors = append(s.errors, entry)
		if len(s.errors) > maxErrorLogRing {
			s.errors = s.errors[len(s.errors)-maxErrorLogRing:]
		}
	}
	s.logLines = lines
	if maxID >= s.nextID {
		s.nextID = maxID + 1
	}
}

// --- Tab & Mode tracking ---

func (s *DiagnosticsStore) ensureTabLocked(tabID string, now time.Time, initialMode TelemetryMode) *tabTracker {
	tr, ok := s.tabs[tabID]
	if ok {
		return tr
	}
	mode := normalizeTelemetryMode(initialMode)
	stats := newTelemetryStats()
	mt := stats.ByMode[string(mode)]
	mt.Turns = 1
	stats.ByMode[string(mode)] = mt

	tr = &tabTracker{
		data: TabTelemetry{
			TabID:       tabID,
			CurrentMode: mode,
			CreatedAt:   now,
			UpdatedAt:   now,
			Closed:      false,
			Stats:       stats,
		},
		modeEnteredAt: now,
	}
	s.tabs[tabID] = tr
	// Also increment aggregate turns for the newly registered mode session.
	aggMT := s.aggStats.ByMode[string(mode)]
	aggMT.Turns++
	s.aggStats.ByMode[string(mode)] = aggMT
	return tr
}

func (s *DiagnosticsStore) flushTabElapsedLocked(tr *tabTracker, now time.Time) {
	if tr == nil || tr.data.Closed || tr.modeEnteredAt.IsZero() {
		return
	}
	elapsed := now.Sub(tr.modeEnteredAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	modeKey := string(normalizeTelemetryMode(tr.data.CurrentMode))
	tmt := tr.data.Stats.ByMode[modeKey]
	tmt.DurationMs += elapsed
	tr.data.Stats.ByMode[modeKey] = tmt

	amt := s.aggStats.ByMode[modeKey]
	amt.DurationMs += elapsed
	s.aggStats.ByMode[modeKey] = amt

	tr.modeEnteredAt = now
}

// RegisterTab starts tracking a newly opened tab in initialMode.
func (s *DiagnosticsStore) RegisterTab(tabID string, initialMode TelemetryMode) {
	if tabID == "" {
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	if _, exists := s.tabs[tabID]; !exists {
		s.ensureTabLocked(tabID, now, initialMode)
		s.updatedAt = now
		s.schedulePersistLocked()
		s.scheduleEmitLocked()
	}
	s.mu.Unlock()
}

// SetMode switches a tab between agentic and human mode, flushing elapsed duration
// and incrementing modeSwitches and the destination mode's turns counter.
func (s *DiagnosticsStore) SetMode(tabID string, mode TelemetryMode) {
	if tabID == "" {
		return
	}
	newMode := normalizeTelemetryMode(mode)
	now := time.Now().UTC()
	s.mu.Lock()
	tr := s.ensureTabLocked(tabID, now, newMode)
	if tr.data.CurrentMode != newMode {
		s.flushTabElapsedLocked(tr, now)
		tr.data.CurrentMode = newMode
		tr.data.UpdatedAt = now
		tr.data.Stats.ModeSwitches++
		s.aggStats.ModeSwitches++

		key := string(newMode)
		tmt := tr.data.Stats.ByMode[key]
		tmt.Turns++
		tr.data.Stats.ByMode[key] = tmt

		amt := s.aggStats.ByMode[key]
		amt.Turns++
		s.aggStats.ByMode[key] = amt

		if !tr.data.Closed {
			tr.modeEnteredAt = now
		}
		s.updatedAt = now
		s.schedulePersistLocked()
		s.scheduleEmitLocked()
	}
	s.mu.Unlock()
}

// CloseTab flushes elapsed mode duration and marks the tab closed.
func (s *DiagnosticsStore) CloseTab(tabID string) {
	if tabID == "" {
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	if tr, ok := s.tabs[tabID]; ok && !tr.data.Closed {
		s.flushTabElapsedLocked(tr, now)
		tr.data.Closed = true
		tr.data.UpdatedAt = now
		tr.modeEnteredAt = time.Time{}
		s.updatedAt = now
		s.schedulePersistLocked()
		s.scheduleEmitLocked()
	}
	s.mu.Unlock()
}

// RecordAwaitingHuman increments the awaitingHumanCount for a tab and aggregate.
func (s *DiagnosticsStore) RecordAwaitingHuman(tabID string) {
	now := time.Now().UTC()
	s.mu.Lock()
	s.aggStats.AwaitingHumanCount++
	if tabID != "" {
		tr := s.ensureTabLocked(tabID, now, TelemetryModeHuman)
		tr.data.Stats.AwaitingHumanCount++
		tr.data.UpdatedAt = now
	}
	s.updatedAt = now
	s.schedulePersistLocked()
	s.scheduleEmitLocked()
	s.mu.Unlock()
}

// --- Action & Error recording ---

func applyActionBucket(ac *ActionCounts, bucket string) {
	switch bucket {
	case "navigations":
		ac.Navigations++
	case "clicks":
		ac.Clicks++
	case "types":
		ac.Types++
	case "scrolls":
		ac.Scrolls++
	case "screenshots":
		ac.Screenshots++
	case "snapshots":
		ac.Snapshots++
	case "evals":
		ac.Evals++
	case "autofills":
		ac.Autofills++
	default:
		ac.Other++
	}
	ac.Total++
}

func classifyAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "navigate", "goto", "back", "forward", "reload", "navigation", "browser_navigate":
		return "navigations"
	case "click", "browser_click":
		return "clicks"
	case "type", "key", "clear", "browser_type":
		return "types"
	case "scroll", "wheel", "browser_scroll":
		return "scrolls"
	case "screenshot", "capture_screenshot", "browser_screenshot":
		return "screenshots"
	case "snapshot", "capture_snapshot", "browser_snapshot":
		return "snapshots"
	case "eval", "evaluate", "eval_js", "browser_eval":
		return "evals"
	case "fill_login", "fill_auth_code", "autofill", "fill_login_ui", "fill_auth_code_ui", "browser_fill_login", "browser_fill_auth_code":
		return "autofills"
	default:
		return "other"
	}
}

// RecordAction records telemetry for a single action and optionally records an error entry on failure.
func (s *DiagnosticsStore) RecordAction(
	tabID, action string,
	mode TelemetryMode,
	duration time.Duration,
	err error,
	errCat ErrorCategory,
	code, rawURL string,
	taint *TabTaintSet,
) {
	now := time.Now().UTC()
	m := normalizeTelemetryMode(mode)
	modeKey := string(m)
	bucket := classifyAction(action)
	durMs := duration.Milliseconds()
	if durMs < 0 {
		durMs = 0
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.aggStats.TotalActions++
	if err != nil {
		s.aggStats.FailureCount++
	} else {
		s.aggStats.SuccessCount++
	}
	amt := s.aggStats.ByMode[modeKey]
	applyActionBucket(&amt.Actions, bucket)
	if err != nil {
		amt.FailureCount++
	} else {
		amt.SuccessCount++
	}
	s.aggStats.ByMode[modeKey] = amt
	s.aggLat.add(durMs)
	s.aggStats.Latency = s.aggLat.stats()
	if bucket == "navigations" {
		s.aggNavLat.add(durMs)
		s.aggStats.NavigationLatency = s.aggNavLat.stats()
	}

	if tabID != "" {
		tr := s.ensureTabLocked(tabID, now, m)
		tr.data.UpdatedAt = now
		tr.data.Stats.TotalActions++
		if err != nil {
			tr.data.Stats.FailureCount++
		} else {
			tr.data.Stats.SuccessCount++
		}
		tmt := tr.data.Stats.ByMode[modeKey]
		applyActionBucket(&tmt.Actions, bucket)
		if err != nil {
			tmt.FailureCount++
		} else {
			tmt.SuccessCount++
		}
		tr.data.Stats.ByMode[modeKey] = tmt
		tr.latency.add(durMs)
		tr.data.Stats.Latency = tr.latency.stats()
		if bucket == "navigations" {
			tr.navLatency.add(durMs)
			tr.data.Stats.NavigationLatency = tr.navLatency.stats()
		}
	}

	if err != nil {
		if errCat == "" {
			errCat = ErrCatToolError
		}
		entry := ErrorLogEntry{
			Timestamp: now,
			Category:  errCat,
			Severity:  "error",
			Source:    "manager",
			TabID:     tabID,
			Mode:      modeKey,
			Action:    action,
			Code:      code,
			URL:       rawURL,
			Message:   err.Error(),
		}
		s.recordErrorLocked(entry, taint, now)
	}

	s.updatedAt = now
	s.schedulePersistLocked()
	s.scheduleEmitLocked()
	s.mu.Unlock()
}

// RecordError scrubs secrets from entry, appends it to the ring buffer and JSONL file,
// and updates error-category counters.
func (s *DiagnosticsStore) RecordError(entry ErrorLogEntry, taint *TabTaintSet) {
	now := entry.Timestamp
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.recordErrorLocked(entry, taint, now)
	s.updatedAt = now
	s.schedulePersistLocked()
	s.scheduleEmitLocked()
	s.mu.Unlock()
}

func (s *DiagnosticsStore) recordErrorLocked(entry ErrorLogEntry, taint *TabTaintSet, now time.Time) {
	entry.ID = s.nextID
	s.nextID++
	entry.Timestamp = now
	if entry.Category == "" {
		entry.Category = ErrCatToolError
	}
	if entry.Severity == "" {
		entry.Severity = "error"
	}
	if entry.Source == "" {
		entry.Source = "browser"
	}
	// Scrub ALL potentially sensitive fields BEFORE storing or emitting!
	entry.URL = ScrubURL(entry.URL, taint)
	entry.Message = ScrubErrorText(entry.Message, taint)
	entry.Code = ScrubErrorText(entry.Code, taint)
	entry.Action = ScrubErrorText(entry.Action, taint)

	s.errors = append(s.errors, entry)
	if len(s.errors) > maxErrorLogRing {
		s.errors = s.errors[len(s.errors)-maxErrorLogRing:]
	}

	catKey := string(entry.Category)
	s.aggStats.ErrorsByCategory[catKey]++
	if entry.TabID != "" {
		tr := s.ensureTabLocked(entry.TabID, now, TelemetryModeAgentic)
		tr.data.Stats.ErrorsByCategory[catKey]++
		tr.data.UpdatedAt = now
	}

	s.appendErrorJSONLLocked(entry)
}

func (s *DiagnosticsStore) appendErrorJSONLLocked(entry ErrorLogEntry) {
	if s.errorsPath == "" || s.closed {
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	line = append(line, '\n')

	if s.logBytes+int64(len(line)) > maxErrorLogBytes || s.logLines >= maxErrorLogLines {
		s.rotateErrorLogLocked()
	}
	if s.logFile == nil {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return
		}
		f, err := os.OpenFile(s.errorsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_ = os.Chmod(s.errorsPath, 0o600)
		if info, err := f.Stat(); err == nil {
			s.logBytes = info.Size()
		}
		s.logFile = f
	}
	if n, err := s.logFile.Write(line); err == nil {
		s.logBytes += int64(n)
		s.logLines++
	}
}

func (s *DiagnosticsStore) rotateErrorLogLocked() {
	if s.logFile != nil {
		_ = s.logFile.Close()
		s.logFile = nil
	}
	backup := s.errorsPath + ".1"
	_ = os.Remove(backup)
	_ = os.Rename(s.errorsPath, backup)
	if _, err := os.Stat(backup); err == nil {
		_ = os.Chmod(backup, 0o600)
	}
	s.logBytes = 0
	s.logLines = 0
}

// --- Queries, Reset, Clear, Export ---

// Snapshot returns a live copy of aggregate and per-tab telemetry including live elapsed mode durations.
func (s *DiagnosticsStore) Snapshot() TelemetrySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(time.Now().UTC())
}

func (s *DiagnosticsStore) snapshotLocked(now time.Time) TelemetrySnapshot {
	agg := cloneStats(s.aggStats)
	agg.Latency = s.aggLat.stats()
	agg.NavigationLatency = s.aggNavLat.stats()

	tabs := make(map[string]TabTelemetry, len(s.tabs))
	for id, tr := range s.tabs {
		cp := tr.data
		cp.Stats = cloneStats(tr.data.Stats)
		cp.Stats.Latency = tr.latency.stats()
		cp.Stats.NavigationLatency = tr.navLatency.stats()

		if !tr.data.Closed && !tr.modeEnteredAt.IsZero() {
			elapsed := now.Sub(tr.modeEnteredAt).Milliseconds()
			if elapsed > 0 {
				modeKey := string(normalizeTelemetryMode(tr.data.CurrentMode))
				tmt := cp.Stats.ByMode[modeKey]
				tmt.DurationMs += elapsed
				cp.Stats.ByMode[modeKey] = tmt

				amt := agg.ByMode[modeKey]
				amt.DurationMs += elapsed
				agg.ByMode[modeKey] = amt
			}
		}
		tabs[id] = cp
	}

	return TelemetrySnapshot{
		Version:   diagnosticsSchemaVersion,
		UpdatedAt: s.updatedAt,
		Aggregate: agg,
		Tabs:      tabs,
	}
}

// Errors returns recent scrubbed error log entries, optionally filtered by tabID, newest last.
func (s *DiagnosticsStore) Errors(tabID string, limit int) []ErrorLogEntry {
	if limit <= 0 || limit > maxErrorLogRing {
		limit = maxErrorLogRing
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if tabID == "" {
		n := len(s.errors)
		if n == 0 {
			return []ErrorLogEntry{}
		}
		start := 0
		if n > limit {
			start = n - limit
		}
		out := make([]ErrorLogEntry, n-start)
		copy(out, s.errors[start:])
		return out
	}

	filtered := make([]ErrorLogEntry, 0, minInt(len(s.errors), limit))
	for _, e := range s.errors {
		if e.TabID == tabID {
			filtered = append(filtered, e)
		}
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered
}

// ResetTelemetry resets all telemetry counters, preserving active open tabs with fresh mode timers.
func (s *DiagnosticsStore) ResetTelemetry(openTabs map[string]TelemetryMode) error {
	now := time.Now().UTC()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.aggStats = newTelemetryStats()
	s.aggLat = latencyAccumulator{}
	s.aggNavLat = latencyAccumulator{}
	s.tabs = make(map[string]*tabTracker, len(openTabs))
	for id, mode := range openTabs {
		s.ensureTabLocked(id, now, mode)
	}
	s.updatedAt = now
	s.dirty = true
	if s.persistTimer != nil {
		s.persistTimer.Stop()
		s.persistTimer = nil
	}
	err := s.writeTelemetryLocked(now)
	snap := s.snapshotLocked(now)
	cb := s.onChange
	s.mu.Unlock()

	if cb != nil {
		cb(snap)
	}
	return err
}

// ClearErrors empties the in-memory ring buffer and truncates errors.jsonl.
func (s *DiagnosticsStore) ClearErrors() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.errors = nil
	s.logBytes = 0
	s.logLines = 0
	if s.logFile != nil {
		_ = s.logFile.Close()
		s.logFile = nil
	}
	var err error
	if s.errorsPath != "" {
		_ = os.Remove(s.errorsPath + ".1")
		if mkErr := os.MkdirAll(s.dir, 0o700); mkErr != nil {
			err = mkErr
		} else {
			err = os.WriteFile(s.errorsPath, nil, 0o600)
			if err == nil {
				_ = os.Chmod(s.errorsPath, 0o600)
			}
		}
	}
	snap := s.snapshotLocked(time.Now().UTC())
	cb := s.onChange
	s.mu.Unlock()

	if cb != nil {
		cb(snap)
	}
	return err
}

// Export returns a full snapshot of telemetry and scrubbed error logs.
func (s *DiagnosticsStore) Export() DiagnosticsExport {
	now := time.Now().UTC()
	s.mu.Lock()
	snap := s.snapshotLocked(now)
	errs := make([]ErrorLogEntry, len(s.errors))
	copy(errs, s.errors)
	s.mu.Unlock()
	return DiagnosticsExport{
		ExportedAt: now,
		Telemetry:  snap,
		Errors:     errs,
	}
}

// --- Debounced persistence & throttled change notifications ---

func (s *DiagnosticsStore) schedulePersistLocked() {
	if s.telemetryPath == "" || s.closed {
		return
	}
	s.dirty = true
	if s.persistTimer != nil {
		return
	}
	s.persistTimer = time.AfterFunc(telemetryPersistDebounce, func() {
		s.mu.Lock()
		s.persistTimer = nil
		if s.dirty && !s.closed {
			_ = s.writeTelemetryLocked(time.Now().UTC())
		}
		s.mu.Unlock()
	})
}

func (s *DiagnosticsStore) scheduleEmitLocked() {
	if s.onChange == nil || s.closed {
		return
	}
	now := time.Now()
	if now.Sub(s.lastEmit) >= diagnosticsEmitThrottle && s.emitTimer == nil {
		s.lastEmit = now
		snap := s.snapshotLocked(now.UTC())
		cb := s.onChange
		go cb(snap)
		return
	}
	s.emitPending = true
	if s.emitTimer != nil {
		return
	}
	wait := diagnosticsEmitThrottle - now.Sub(s.lastEmit)
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}
	s.emitTimer = time.AfterFunc(wait, func() {
		s.mu.Lock()
		s.emitTimer = nil
		if !s.emitPending || s.closed || s.onChange == nil {
			s.emitPending = false
			s.mu.Unlock()
			return
		}
		s.emitPending = false
		s.lastEmit = time.Now()
		snap := s.snapshotLocked(s.lastEmit.UTC())
		cb := s.onChange
		s.mu.Unlock()
		cb(snap)
	})
}

func (s *DiagnosticsStore) writeTelemetryLocked(now time.Time) error {
	if s.telemetryPath == "" {
		s.dirty = false
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	snap := s.snapshotLocked(now)
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.telemetryPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, s.telemetryPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(s.telemetryPath, 0o600)
	s.dirty = false
	return nil
}

// Flush immediately persists pending telemetry to disk.
func (s *DiagnosticsStore) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.persistTimer != nil {
		s.persistTimer.Stop()
		s.persistTimer = nil
	}
	now := time.Now().UTC()
	for _, tr := range s.tabs {
		s.flushTabElapsedLocked(tr, now)
	}
	return s.writeTelemetryLocked(now)
}

// Close stops timers, flushes telemetry to disk, and closes errors.jsonl.
func (s *DiagnosticsStore) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.persistTimer != nil {
		s.persistTimer.Stop()
		s.persistTimer = nil
	}
	if s.emitTimer != nil {
		s.emitTimer.Stop()
		s.emitTimer = nil
	}
	now := time.Now().UTC()
	for _, tr := range s.tabs {
		if !tr.data.Closed {
			s.flushTabElapsedLocked(tr, now)
		}
	}
	writeErr := s.writeTelemetryLocked(now)
	if s.logFile != nil {
		_ = s.logFile.Close()
		s.logFile = nil
	}
	s.mu.Unlock()
	return writeErr
}

// ClassifyError maps a browser error to a structured ErrorCategory and code.
func ClassifyError(err error, defaultCat ErrorCategory) (ErrorCategory, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, ErrBlockedURL):
		return ErrCatPolicyBlocked, "blocked_url"
	case errors.Is(err, ErrOriginMismatch):
		return ErrCatPolicyBlocked, "origin_mismatch"
	case errors.Is(err, ErrInsecureOrigin):
		return ErrCatPolicyBlocked, "insecure_origin"
	case errors.Is(err, ErrExfilBlocked):
		return ErrCatPolicyBlocked, "exfil_blocked"
	case errors.Is(err, ErrHumanRequired):
		if strings.Contains(err.Error(), "human_mode_active") {
			return ErrCatPolicyBlocked, "human_mode_active"
		}
		return ErrCatPolicyBlocked, "human_required"
	case errors.Is(err, ErrEngineUnavailable):
		return ErrCatCrash, "engine_unavailable"
	}
	var cdpErr *cdpError
	if errors.As(err, &cdpErr) {
		return ErrCatCDP, fmt.Sprintf("cdp_%d", cdpErr.Code)
	}
	if defaultCat == "" {
		return ErrCatToolError, ""
	}
	return defaultCat, ""
}
