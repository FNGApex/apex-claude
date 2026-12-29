package shell

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	usageBudgetsFileName = "usage-budgets.json"
	usageBudgetsVersion  = 1

	UsagePeriodDaily   = "daily"
	UsagePeriodWeekly  = "weekly"
	UsagePeriodMonthly = "monthly"

	defaultUsageWindowDays = 7
	maxUsageWindowDays     = 365

	// Default per-harness token budgets (weekly) so remaining quota bars render meaningfully out of the box.
	defaultAgyLimitTokens    int64 = 5_000_000
	defaultClaudeLimitTokens int64 = 5_000_000
	defaultCodexLimitTokens  int64 = 5_000_000
	defaultOtherLimitTokens  int64 = 5_000_000
)

var (
	ErrInvalidUsageHarness = errors.New("harnessId is required")
	ErrInvalidUsageLimit   = errors.New("limitTokens must be greater than zero")
	ErrInvalidUsagePeriod  = errors.New("period must be daily, weekly, or monthly")
)

// UsageBudgetConfig stores a configurable token/cost quota for one ACP harness.
type UsageBudgetConfig struct {
	HarnessID    string  `json:"harnessId"`
	LimitTokens  int64   `json:"limitTokens"`
	LimitCostUSD float64 `json:"limitCostUsd,omitempty"`
	Period       string  `json:"period"` // daily | weekly | monthly
	UpdatedAt    string  `json:"updatedAt,omitempty"`
}

type usageBudgetsFile struct {
	Version int                          `json:"version"`
	Budgets map[string]UsageBudgetConfig `json:"budgets"`
}

// ProviderUsageBucket aggregates token, turn, cost, and remaining quota metrics for one ACP harness.
type ProviderUsageBucket struct {
	HarnessID         string  `json:"harnessId"`
	DisplayName       string  `json:"displayName"`
	InputTokens       int64   `json:"inputTokens"`
	OutputTokens      int64   `json:"outputTokens"`
	CachedTokens      int64   `json:"cachedTokens"`
	TotalTokens       int64   `json:"totalTokens"`
	TurnCount         int     `json:"turnCount"`
	SessionCount      int     `json:"sessionCount"`
	EstimatedCostUSD  float64 `json:"estimatedCostUsd"`
	ReportedCostUSD   float64 `json:"reportedCostUsd,omitempty"`
	LimitTokens       int64   `json:"limitTokens"`
	LimitPeriod       string  `json:"limitPeriod"`
	UsedPercent       float64 `json:"usedPercent"`
	RemainingTokens   int64   `json:"remainingTokens"`
	RemainingPercent  float64 `json:"remainingPercent"`
	NativeContextSize int64   `json:"nativeContextSize,omitempty"`
	CustomLimit       bool    `json:"customLimit,omitempty"`
}

// ModelUsageBucket aggregates token, turn, and cost metrics for a specific model + harness pair.
type ModelUsageBucket struct {
	Model            string  `json:"model"`
	HarnessID        string  `json:"harnessId"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CachedTokens     int64   `json:"cachedTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	TurnCount        int     `json:"turnCount"`
	SessionCount     int     `json:"sessionCount"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd"`
}

// UsageTimePoint represents one hourly (24h) or daily (7d/30d) bucket in the usage time-series.
type UsageTimePoint struct {
	Timestamp        string           `json:"timestamp"`
	Label            string           `json:"label"`
	InputTokens      int64            `json:"inputTokens"`
	OutputTokens     int64            `json:"outputTokens"`
	CachedTokens     int64            `json:"cachedTokens"`
	TotalTokens      int64            `json:"totalTokens"`
	TurnCount        int              `json:"turnCount"`
	EstimatedCostUSD float64          `json:"estimatedCostUsd"`
	ByHarness        map[string]int64 `json:"byHarness,omitempty"`
}

// UsageStatsSnapshot is the complete usage dashboard payload returned by UsageStatsService.GetUsageSnapshot.
type UsageStatsSnapshot struct {
	WindowDays            int                          `json:"windowDays"`
	Granularity           string                       `json:"granularity"` // hour | day
	GeneratedAt           string                       `json:"generatedAt"`
	TotalInputTokens      int64                        `json:"totalInputTokens"`
	TotalOutputTokens     int64                        `json:"totalOutputTokens"`
	TotalCachedTokens     int64                        `json:"totalCachedTokens"`
	TotalTokens           int64                        `json:"totalTokens"`
	TotalTurns            int                          `json:"totalTurns"`
	TotalSessions         int                          `json:"totalSessions"`
	TotalEstimatedCostUSD float64                      `json:"totalEstimatedCostUsd"`
	Providers             []ProviderUsageBucket        `json:"providers"`
	Models                []ModelUsageBucket           `json:"models"`
	Series                []UsageTimePoint             `json:"series"`
	Budgets               map[string]UsageBudgetConfig `json:"budgets"`
}

// UsageStatsService aggregates token, turn, cost, and quota metrics across live and persisted ACP threads,
// and manages per-harness budget limits persisted in <stateDir>/usage-budgets.json.
type UsageStatsService struct {
	stateDir string
	sessions *SessionManager
	store    *StateStore
	now      func() time.Time

	mu             sync.Mutex
	budgets        map[string]UsageBudgetConfig
	loaded         bool
	lastWindowDays int
}

// NewUsageStatsService constructs a UsageStatsService backed by stateDir, live SessionManager, and optional StateStore.
func NewUsageStatsService(stateDir string, sessions *SessionManager, store *StateStore) *UsageStatsService {
	dir := strings.TrimSpace(stateDir)
	if dir == "" && store != nil {
		dir = strings.TrimSpace(store.Dir())
	}
	return &UsageStatsService{
		stateDir:       dir,
		sessions:       sessions,
		store:          store,
		now:            time.Now,
		lastWindowDays: defaultUsageWindowDays,
	}
}

// ServiceShutdown satisfies the shell service shutdown convention.
func (s *UsageStatsService) ServiceShutdown() error { return nil }

// GetUsageBudgets returns the effective per-harness budget map (defaults merged with persisted overrides).
func (s *UsageStatsService) GetUsageBudgets() map[string]UsageBudgetConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	return mergeWithDefaultBudgets(s.budgets)
}

// SetUsageBudget updates and persists a harness's token quota and returns a fresh UsageStatsSnapshot.
func (s *UsageStatsService) SetUsageBudget(harnessID string, limitTokens int64, period string) (UsageStatsSnapshot, error) {
	id := normalizeHarnessKey(harnessID)
	if id == "" {
		return UsageStatsSnapshot{}, ErrInvalidUsageHarness
	}
	if limitTokens <= 0 {
		return UsageStatsSnapshot{}, ErrInvalidUsageLimit
	}
	normPeriod, err := normalizeUsagePeriod(period)
	if err != nil {
		return UsageStatsSnapshot{}, err
	}

	s.mu.Lock()
	s.ensureLoadedLocked()
	if s.budgets == nil {
		s.budgets = make(map[string]UsageBudgetConfig)
	}
	s.budgets[id] = UsageBudgetConfig{
		HarnessID:   id,
		LimitTokens: limitTokens,
		Period:      normPeriod,
		UpdatedAt:   s.now().UTC().Format(time.RFC3339),
	}
	saveErr := s.saveBudgetsLocked()
	win := s.lastWindowDays
	s.mu.Unlock()

	if saveErr != nil {
		return UsageStatsSnapshot{}, saveErr
	}
	return s.GetUsageSnapshot(win), nil
}

// GetUsageSnapshot aggregates real token, turn, and cost usage over the requested time window (1, 7, or 30 days).
func (s *UsageStatsService) GetUsageSnapshot(windowDays int) UsageStatsSnapshot {
	win := normalizeWindowDays(windowDays)
	now := s.now().UTC()

	s.mu.Lock()
	s.ensureLoadedLocked()
	s.lastWindowDays = win
	customBudgets := cloneBudgetMap(s.budgets)
	s.mu.Unlock()

	effectiveBudgets := mergeWithDefaultBudgets(customBudgets)

	// Build time-series skeleton.
	granularity, series, windowStart, windowEnd := buildTimeSeriesSkeleton(now, win)

	// Collect all live + persisted thread records.
	records := s.collectThreadRecords()

	type providerAcc struct {
		harnessID         string
		inputTokens       int64
		outputTokens      int64
		cachedTokens      int64
		turnCount         int
		sessions          map[string]bool
		estimatedCostUSD  float64
		reportedCostUSD   float64
		nativeContextSize int64
	}
	type modelAcc struct {
		model            string
		harnessID        string
		inputTokens      int64
		outputTokens     int64
		cachedTokens     int64
		turnCount        int
		sessions         map[string]bool
		estimatedCostUSD float64
	}

	providers := make(map[string]*providerAcc)
	getProvider := func(h string) *providerAcc {
		if p, ok := providers[h]; ok {
			return p
		}
		p := &providerAcc{harnessID: h, sessions: make(map[string]bool)}
		providers[h] = p
		return p
	}
	// Ensure core harnesses always exist so their quota cards render cleanly.
	for _, core := range []string{"agy", "claude", "codex"} {
		getProvider(core)
	}

	models := make(map[string]*modelAcc)
	getModel := func(harnessID, model string) *modelAcc {
		m := strings.TrimSpace(model)
		if m == "" {
			m = "default"
		}
		key := harnessID + "\x00" + m
		if ma, ok := models[key]; ok {
			return ma
		}
		ma := &modelAcc{model: m, harnessID: harnessID, sessions: make(map[string]bool)}
		models[key] = ma
		return ma
	}

	activeSessions := make(map[string]bool)

	for _, rec := range records {
		harnessID := normalizeHarnessKey(rec.harness)
		if harnessID == "" {
			harnessID = "agy"
		}
		modelName := strings.TrimSpace(rec.model)
		if modelName == "" {
			modelName = "default"
		}

		var (
			threadInTok       int64
			threadOutTok      int64
			threadCachedTok   int64
			threadTurns       int
			userMsgTurns      int
			threadActiveInWin bool
			latestEventTime   time.Time
			maxStateCtxUsed   int64
			maxStateCtxSize   int64
			maxStateCost      float64
		)

		// Per-bucket event accumulation for this thread so we can compute per-bucket cost accurately.
		type bucketDelta struct {
			inTok     int64
			outTok    int64
			cachedTok int64
			turns     int
		}
		perBucket := make(map[int]*bucketDelta)
		addBucket := func(idx int, inTok, outTok, cachedTok int64, turns int) {
			if idx < 0 || idx >= len(series) {
				return
			}
			d := perBucket[idx]
			if d == nil {
				d = &bucketDelta{}
				perBucket[idx] = d
			}
			d.inTok += inTok
			d.outTok += outTok
			d.cachedTok += cachedTok
			d.turns += turns
		}

		for _, ev := range rec.events {
			ts, ok := parseUsageTimestamp(ev.Timestamp)
			if !ok {
				continue
			}
			if ts.Before(windowStart) || ts.After(windowEnd) {
				continue
			}
			idx := bucketIndexForTime(ts, windowStart, granularity, len(series))
			if idx < 0 {
				continue
			}
			if ts.After(latestEventTime) {
				latestEventTime = ts
			}

			switch ev.Kind {
			case EvUserMessage:
				tok := estimateTextTokens(ev.Text)
				if tok == 0 && len(ev.Text) > 0 {
					tok = 1
				}
				threadInTok += tok
				userMsgTurns++
				threadActiveInWin = true
				addBucket(idx, tok, 0, 0, 0)
			case EvAgentChunk, EvThoughtChunk:
				tok := estimateTextTokens(ev.Text)
				if tok == 0 && len(ev.Text) > 0 {
					tok = 1
				}
				threadOutTok += tok
				threadActiveInWin = true
				addBucket(idx, 0, tok, 0, 0)
			case EvToolCall, EvToolUpdate:
				outTok := estimateTextTokens(string(ev.RawInput))
				inTok := estimateTextTokens(string(ev.RawOutput))
				if ev.Content != nil {
					for _, c := range *ev.Content {
						inTok += estimateTextTokens(c.Text)
						inTok += estimateTextTokens(c.NewText)
					}
				}
				if outTok > 0 || inTok > 0 {
					threadInTok += inTok
					threadOutTok += outTok
					threadActiveInWin = true
					addBucket(idx, inTok, outTok, 0, 0)
				}
			case EvTurnComplete:
				threadTurns++
				threadActiveInWin = true
				addBucket(idx, 0, 0, 0, 1)
			case EvState:
				if ev.ContextUsed > maxStateCtxUsed {
					maxStateCtxUsed = ev.ContextUsed
				}
				if ev.ContextSize > maxStateCtxSize {
					maxStateCtxSize = ev.ContextSize
				}
				if ev.CostAmount > maxStateCost {
					maxStateCost = ev.CostAmount
				}
				if ev.Model != "" && modelName == "default" {
					modelName = strings.TrimSpace(ev.Model)
				}
			}
		}

		// Fallback turn count if user messages exist without explicit EvTurnComplete (e.g., mid-turn).
		if threadTurns == 0 && userMsgTurns > 0 {
			threadTurns = userMsgTurns
			if !latestEventTime.IsZero() {
				if idx := bucketIndexForTime(latestEventTime, windowStart, granularity, len(series)); idx >= 0 {
					addBucket(idx, 0, 0, 0, userMsgTurns)
				}
			}
		}

		// Reconcile live/ACP-reported contextUsed, contextSize, and costAmount when the thread was active in the window.
		ctxUsed := max(rec.contextUsed, maxStateCtxUsed)
		ctxSize := max(rec.contextSize, maxStateCtxSize)
		reportedCost := max(rec.costAmount, maxStateCost)

		threadRefTime := latestEventTime
		if threadRefTime.IsZero() {
			if !rec.lastActiveAt.IsZero() {
				threadRefTime = rec.lastActiveAt
			} else if !rec.createdAt.IsZero() {
				threadRefTime = rec.createdAt
			}
		}
		refInWindow := !threadRefTime.IsZero() && !threadRefTime.Before(windowStart) && !threadRefTime.After(windowEnd)

		if ctxSize > 0 {
			p := getProvider(harnessID)
			if ctxSize > p.nativeContextSize {
				p.nativeContextSize = ctxSize
			}
		}

		if (threadActiveInWin || refInWindow) && ctxUsed > threadInTok {
			delta := ctxUsed - threadInTok
			var addIn, addCached int64
			if threadInTok == 0 {
				// Pure ACP usage_update signal without transcript text: count as input tokens.
				addIn = delta
			} else {
				// Context carry-over (system prompt, repo files, prior turns): split 60% input / 40% cached.
				addCached = (delta * 40) / 100
				addIn = delta - addCached
			}
			threadInTok += addIn
			threadCachedTok += addCached
			threadActiveInWin = true
			if idx := bucketIndexForTime(threadRefTime, windowStart, granularity, len(series)); idx >= 0 {
				addBucket(idx, addIn, 0, addCached, 0)
			}
		}

		if !threadActiveInWin && !(refInWindow && reportedCost > 0) {
			continue
		}

		// Compute cost: prefer actual ACP-reported cost when present; otherwise estimate from token counts.
		estCost := estimateTokenCostUSD(harnessID, modelName, threadInTok, threadOutTok, threadCachedTok)
		effectiveCost := estCost
		if reportedCost > 0 {
			effectiveCost = reportedCost
		}

		// Commit per-bucket deltas into the time series.
		threadTotalTok := threadInTok + threadOutTok + threadCachedTok
		for idx, d := range perBucket {
			bTok := d.inTok + d.outTok + d.cachedTok
			bCost := estimateTokenCostUSD(harnessID, modelName, d.inTok, d.outTok, d.cachedTok)
			if reportedCost > 0 && threadTotalTok > 0 {
				bCost = reportedCost * (float64(bTok) / float64(threadTotalTok))
			}
			pt := &series[idx]
			pt.InputTokens += d.inTok
			pt.OutputTokens += d.outTok
			pt.CachedTokens += d.cachedTok
			pt.TotalTokens += bTok
			pt.TurnCount += d.turns
			pt.EstimatedCostUSD = round4(pt.EstimatedCostUSD + bCost)
			if bTok > 0 {
				if pt.ByHarness == nil {
					pt.ByHarness = make(map[string]int64)
				}
				pt.ByHarness[harnessID] += bTok
			}
		}
		if len(perBucket) == 0 && reportedCost > 0 && refInWindow {
			if idx := bucketIndexForTime(threadRefTime, windowStart, granularity, len(series)); idx >= 0 {
				series[idx].EstimatedCostUSD = round4(series[idx].EstimatedCostUSD + reportedCost)
			}
		}

		// Commit to provider & model accumulators.
		p := getProvider(harnessID)
		p.inputTokens += threadInTok
		p.outputTokens += threadOutTok
		p.cachedTokens += threadCachedTok
		p.turnCount += threadTurns
		p.sessions[rec.threadID] = true
		p.estimatedCostUSD = round4(p.estimatedCostUSD + effectiveCost)
		p.reportedCostUSD = round4(p.reportedCostUSD + reportedCost)

		m := getModel(harnessID, modelName)
		m.inputTokens += threadInTok
		m.outputTokens += threadOutTok
		m.cachedTokens += threadCachedTok
		m.turnCount += threadTurns
		m.sessions[rec.threadID] = true
		m.estimatedCostUSD = round4(m.estimatedCostUSD + effectiveCost)

		activeSessions[rec.threadID] = true
	}

	// Assemble ordered ProviderUsageBucket slice.
	providerKeys := make([]string, 0, len(providers))
	for k := range providers {
		providerKeys = append(providerKeys, k)
	}
	slices.SortFunc(providerKeys, compareHarnessOrder)

	snap := UsageStatsSnapshot{
		WindowDays:    win,
		Granularity:   granularity,
		GeneratedAt:   now.Format(time.RFC3339),
		TotalSessions: len(activeSessions),
		Providers:     make([]ProviderUsageBucket, 0, len(providerKeys)),
		Models:        make([]ModelUsageBucket, 0, len(models)),
		Series:        series,
		Budgets:       effectiveBudgets,
	}

	for _, k := range providerKeys {
		p := providers[k]
		totalTok := p.inputTokens + p.outputTokens + p.cachedTokens
		budget, hasBudget := effectiveBudgets[k]
		if !hasBudget || budget.LimitTokens <= 0 {
			budget = defaultBudgetForHarness(k)
		}
		_, isCustom := customBudgets[k]
		usedPct, remTok, remPct := computeQuotaMetrics(totalTok, budget.LimitTokens)

		snap.Providers = append(snap.Providers, ProviderUsageBucket{
			HarnessID:         k,
			DisplayName:       harnessDisplayName(k),
			InputTokens:       p.inputTokens,
			OutputTokens:      p.outputTokens,
			CachedTokens:      p.cachedTokens,
			TotalTokens:       totalTok,
			TurnCount:         p.turnCount,
			SessionCount:      len(p.sessions),
			EstimatedCostUSD:  round4(p.estimatedCostUSD),
			ReportedCostUSD:   round4(p.reportedCostUSD),
			LimitTokens:       budget.LimitTokens,
			LimitPeriod:       budget.Period,
			UsedPercent:       usedPct,
			RemainingTokens:   remTok,
			RemainingPercent:  remPct,
			NativeContextSize: p.nativeContextSize,
			CustomLimit:       isCustom,
		})

		snap.TotalInputTokens += p.inputTokens
		snap.TotalOutputTokens += p.outputTokens
		snap.TotalCachedTokens += p.cachedTokens
		snap.TotalTokens += totalTok
		snap.TotalTurns += p.turnCount
		snap.TotalEstimatedCostUSD = round4(snap.TotalEstimatedCostUSD + p.estimatedCostUSD)
	}

	// Assemble ModelUsageBucket slice sorted by TotalTokens descending, then Model ascending.
	for _, m := range models {
		totalTok := m.inputTokens + m.outputTokens + m.cachedTokens
		if totalTok == 0 && m.turnCount == 0 && m.estimatedCostUSD == 0 {
			continue
		}
		snap.Models = append(snap.Models, ModelUsageBucket{
			Model:            m.model,
			HarnessID:        m.harnessID,
			InputTokens:      m.inputTokens,
			OutputTokens:     m.outputTokens,
			CachedTokens:     m.cachedTokens,
			TotalTokens:      totalTok,
			TurnCount:        m.turnCount,
			SessionCount:     len(m.sessions),
			EstimatedCostUSD: round4(m.estimatedCostUSD),
		})
	}
	slices.SortFunc(snap.Models, func(a, b ModelUsageBucket) int {
		if a.TotalTokens != b.TotalTokens {
			if a.TotalTokens > b.TotalTokens {
				return -1
			}
			return 1
		}
		if a.TurnCount != b.TurnCount {
			if a.TurnCount > b.TurnCount {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})

	return snap
}

type usageThreadRecord struct {
	threadID     string
	harness      string
	model        string
	createdAt    time.Time
	lastActiveAt time.Time
	contextUsed  int64
	contextSize  int64
	costAmount   float64
	events       []SessionEvent
}

func (s *UsageStatsService) collectThreadRecords() []usageThreadRecord {
	seen := make(map[string]bool)
	var records []usageThreadRecord
	transcriptsDir := ""
	if s.stateDir != "" {
		transcriptsDir = filepath.Join(s.stateDir, "transcripts")
	}

	// 1. Live threads from SessionManager (includes active & restored threads).
	if s.sessions != nil {
		s.sessions.regMu.RLock()
		threads := make([]*thread, 0, len(s.sessions.threads))
		for _, t := range s.sessions.threads {
			threads = append(threads, t)
		}
		s.sessions.regMu.RUnlock()

		for _, t := range threads {
			t.mu.Lock()
			rec := usageThreadRecord{
				threadID:     t.id,
				harness:      t.harness,
				model:        firstNonEmpty(t.model, t.requestedModel),
				lastActiveAt: t.lastActiveAt.UTC(),
				contextUsed:  t.contextUsed,
				contextSize:  t.contextSize,
				costAmount:   t.costAmount,
			}
			if ct, ok := parseUsageTimestamp(t.createdAt); ok {
				rec.createdAt = ct
			}
			archiveEnabled := t.archiveEnabled
			var memEvents []SessionEvent
			if t.ring != nil {
				memEvents = t.ring.snapshot()
			}
			pending := slices.Clone(t.pendingArchive)
			t.mu.Unlock()

			var diskEvents []SessionEvent
			if archiveEnabled && transcriptsDir != "" {
				if evs, _, found, err := readTranscriptArchive(transcriptsDir, rec.threadID); err == nil && found {
					diskEvents = evs
				}
			}
			rec.events = mergeDeduplicatedEvents(diskEvents, memEvents, pending)
			seen[rec.threadID] = true
			records = append(records, rec)
		}
	}

	// 2. Persisted threads on disk not already collected from live SessionManager.
	if s.stateDir != "" {
		threadsPath := filepath.Join(s.stateDir, "threads.json")
		if tf, err := readVersionedJSON[threadsFile](threadsPath, maxThreadsFileBytes, func(v threadsFile) int { return v.Version }); err == nil {
			for _, pt := range tf.Threads {
				if pt.ThreadID == "" || seen[pt.ThreadID] {
					continue
				}
				rec := usageThreadRecord{
					threadID: pt.ThreadID,
					harness:  pt.Harness,
					model:    firstNonEmpty(pt.Model, pt.RequestedModel),
				}
				if ct, ok := parseUsageTimestamp(pt.CreatedAt); ok {
					rec.createdAt = ct
				}
				if la, ok := parseUsageTimestamp(pt.LastActiveAt); ok {
					rec.lastActiveAt = la
				}
				if transcriptsDir != "" {
					if evs, _, found, rerr := readTranscriptArchive(transcriptsDir, pt.ThreadID); rerr == nil && found {
						rec.events = evs
					}
				}
				seen[pt.ThreadID] = true
				records = append(records, rec)
			}
		}
	}

	return records
}

func mergeDeduplicatedEvents(groups ...[]SessionEvent) []SessionEvent {
	var total int
	for _, g := range groups {
		total += len(g)
	}
	if total == 0 {
		return nil
	}
	out := make([]SessionEvent, 0, total)
	seenSeq := make(map[int64]bool, total)
	for _, g := range groups {
		for _, ev := range g {
			if ev.Seq > 0 {
				if seenSeq[ev.Seq] {
					continue
				}
				seenSeq[ev.Seq] = true
			}
			out = append(out, ev)
		}
	}
	return out
}

func (s *UsageStatsService) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.budgets = make(map[string]UsageBudgetConfig)
	if s.stateDir == "" {
		return
	}
	p := filepath.Join(s.stateDir, usageBudgetsFileName)
	data, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var bf usageBudgetsFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return
	}
	for k, cfg := range bf.Budgets {
		id := normalizeHarnessKey(firstNonEmpty(cfg.HarnessID, k))
		if id == "" || cfg.LimitTokens <= 0 {
			continue
		}
		period, perr := normalizeUsagePeriod(cfg.Period)
		if perr != nil {
			period = UsagePeriodWeekly
		}
		cfg.HarnessID = id
		cfg.Period = period
		s.budgets[id] = cfg
	}
}

func (s *UsageStatsService) saveBudgetsLocked() error {
	if s.stateDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return fmt.Errorf("create usage state dir: %w", err)
	}
	bf := usageBudgetsFile{
		Version: usageBudgetsVersion,
		Budgets: s.budgets,
	}
	raw, err := json.MarshalIndent(bf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal usage budgets: %w", err)
	}
	raw = append(raw, '\n')
	p := filepath.Join(s.stateDir, usageBudgetsFileName)
	if err := writeFileAtomic(p, raw, 0o600); err != nil {
		return fmt.Errorf("write usage budgets: %w", err)
	}
	return nil
}

func normalizeWindowDays(days int) int {
	if days <= 0 {
		return defaultUsageWindowDays
	}
	if days > maxUsageWindowDays {
		return maxUsageWindowDays
	}
	return days
}

func normalizeHarnessKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeUsagePeriod(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", UsagePeriodWeekly:
		return UsagePeriodWeekly, nil
	case UsagePeriodDaily:
		return UsagePeriodDaily, nil
	case UsagePeriodMonthly:
		return UsagePeriodMonthly, nil
	default:
		return "", ErrInvalidUsagePeriod
	}
}

func defaultBudgetForHarness(harnessID string) UsageBudgetConfig {
	limit := defaultOtherLimitTokens
	switch harnessID {
	case "agy":
		limit = defaultAgyLimitTokens
	case "claude":
		limit = defaultClaudeLimitTokens
	case "codex":
		limit = defaultCodexLimitTokens
	}
	return UsageBudgetConfig{
		HarnessID:   harnessID,
		LimitTokens: limit,
		Period:      UsagePeriodWeekly,
	}
}

func mergeWithDefaultBudgets(custom map[string]UsageBudgetConfig) map[string]UsageBudgetConfig {
	out := map[string]UsageBudgetConfig{
		"agy":    defaultBudgetForHarness("agy"),
		"claude": defaultBudgetForHarness("claude"),
		"codex":  defaultBudgetForHarness("codex"),
	}
	for k, v := range custom {
		out[k] = v
	}
	return out
}

func cloneBudgetMap(src map[string]UsageBudgetConfig) map[string]UsageBudgetConfig {
	out := make(map[string]UsageBudgetConfig, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func computeQuotaMetrics(usedTokens, limitTokens int64) (usedPercent float64, remainingTokens int64, remainingPercent float64) {
	if limitTokens <= 0 {
		return 0, 0, 100
	}
	if usedTokens < 0 {
		usedTokens = 0
	}
	rawUsed := (float64(usedTokens) / float64(limitTokens)) * 100.0
	usedPercent = math.Round(rawUsed*10) / 10
	remainingTokens = limitTokens - usedTokens
	if remainingTokens < 0 {
		remainingTokens = 0
	}
	rawRem := 100.0 - rawUsed
	if rawRem < 0 {
		rawRem = 0
	} else if rawRem > 100 {
		rawRem = 100
	}
	remainingPercent = math.Round(rawRem*10) / 10
	return usedPercent, remainingTokens, remainingPercent
}

func buildTimeSeriesSkeleton(now time.Time, windowDays int) (granularity string, series []UsageTimePoint, windowStart, windowEnd time.Time) {
	nowUTC := now.UTC()
	if windowDays <= 1 {
		granularity = "hour"
		endHour := nowUTC.Truncate(time.Hour)
		windowStart = endHour.Add(-23 * time.Hour)
		windowEnd = endHour.Add(time.Hour)
		series = make([]UsageTimePoint, 24)
		for i := range 24 {
			t := windowStart.Add(time.Duration(i) * time.Hour)
			series[i] = UsageTimePoint{
				Timestamp: t.Format(time.RFC3339),
				Label:     t.Format("15:00"),
			}
		}
		return granularity, series, windowStart, windowEnd
	}

	granularity = "day"
	endDay := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	windowStart = endDay.AddDate(0, 0, -(windowDays - 1))
	windowEnd = endDay.AddDate(0, 0, 1)
	series = make([]UsageTimePoint, windowDays)
	for i := range windowDays {
		t := windowStart.AddDate(0, 0, i)
		series[i] = UsageTimePoint{
			Timestamp: t.Format(time.RFC3339),
			Label:     t.Format("Jan 2"),
		}
	}
	return granularity, series, windowStart, windowEnd
}

func bucketIndexForTime(ts, windowStart time.Time, granularity string, count int) int {
	if count <= 0 || ts.IsZero() {
		return -1
	}
	utc := ts.UTC()
	var idx int
	if granularity == "hour" {
		idx = int(utc.Truncate(time.Hour).Sub(windowStart) / time.Hour)
	} else {
		day := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
		idx = int(day.Sub(windowStart) / (24 * time.Hour))
	}
	if idx < 0 || idx >= count {
		return -1
	}
	return idx
}

func parseUsageTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// estimateTextTokens approximates BPE token count (~4 UTF-8 bytes per token).
func estimateTextTokens(text string) int64 {
	n := len(strings.TrimSpace(text))
	if n == 0 {
		return 0
	}
	return int64((n + 3) / 4)
}

// estimateTokenCostUSD computes an estimated USD cost using standard per-1M-token rates.
func estimateTokenCostUSD(harness, model string, inputTokens, outputTokens, cachedTokens int64) float64 {
	if inputTokens <= 0 && outputTokens <= 0 && cachedTokens <= 0 {
		return 0
	}
	inRate, outRate, cacheRate := pricingPerMillion(harness, model)
	cost := (float64(inputTokens)*inRate + float64(outputTokens)*outRate + float64(cachedTokens)*cacheRate) / 1_000_000.0
	return round4(cost)
}

func pricingPerMillion(harness, model string) (inRate, outRate, cacheRate float64) {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "opus"):
		return 15.0, 75.0, 1.50
	case strings.Contains(m, "sonnet"):
		return 3.0, 15.0, 0.30
	case strings.Contains(m, "haiku"):
		return 0.80, 4.0, 0.08
	case strings.Contains(m, "flash") || strings.Contains(m, "lite") || strings.Contains(m, "mini"):
		return 0.15, 0.60, 0.04
	case strings.Contains(m, "gemini") || strings.Contains(m, "pro") || strings.Contains(m, "neon") || strings.Contains(m, "carbon"):
		return 1.25, 10.0, 0.31
	case strings.Contains(m, "codex") || strings.Contains(m, "gpt-5") || strings.Contains(m, "o3") || strings.Contains(m, "o1"):
		return 2.0, 8.0, 0.50
	}
	switch normalizeHarnessKey(harness) {
	case "claude":
		return 3.0, 15.0, 0.30
	case "codex":
		return 2.0, 8.0, 0.50
	case "agy":
		return 1.25, 10.0, 0.31
	default:
		return 2.0, 8.0, 0.25
	}
}

func harnessDisplayName(harnessID string) string {
	switch harnessID {
	case "agy":
		return "AGY"
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		if harnessID == "" {
			return "Unknown"
		}
		return strings.ToUpper(harnessID[:1]) + harnessID[1:]
	}
}

func compareHarnessOrder(a, b string) int {
	rank := func(h string) int {
		switch h {
		case "agy":
			return 0
		case "claude":
			return 1
		case "codex":
			return 2
		default:
			return 3
		}
	}
	ra, rb := rank(a), rank(b)
	if ra != rb {
		return ra - rb
	}
	return strings.Compare(a, b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
