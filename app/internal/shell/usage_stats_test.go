package shell

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsageSnapshotAggregationAndTimeSeries(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)

	// Persist two threads on disk: one Claude thread active today, one Codex thread active 2 days ago,
	// plus an old AGY thread outside the 7d window.
	tf := threadsFile{
		Version: stateFileVersion,
		NextID:  4,
		Threads: []persistedThread{
			{
				ThreadID:     "t1",
				Title:        "Claude refactor",
				Harness:      "claude",
				Model:        "claude-sonnet-4-6",
				CreatedAt:    now.Add(-2 * time.Hour).Format(time.RFC3339),
				LastActiveAt: now.Add(-1 * time.Hour).Format(time.RFC3339),
			},
			{
				ThreadID:     "t2",
				Title:        "Codex review",
				Harness:      "codex",
				Model:        "gpt-5-codex",
				CreatedAt:    now.AddDate(0, 0, -2).Format(time.RFC3339),
				LastActiveAt: now.AddDate(0, 0, -2).Format(time.RFC3339),
			},
			{
				ThreadID:     "t3",
				Title:        "Old AGY session",
				Harness:      "agy",
				Model:        "gemini-2.5-pro",
				CreatedAt:    now.AddDate(0, 0, -20).Format(time.RFC3339),
				LastActiveAt: now.AddDate(0, 0, -20).Format(time.RFC3339),
			},
		},
	}
	rawThreads, err := json.Marshal(tf)
	if err != nil {
		t.Fatalf("marshal threads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "threads.json"), rawThreads, 0o600); err != nil {
		t.Fatalf("write threads.json: %v", err)
	}

	transcriptsDir := filepath.Join(stateDir, "transcripts")
	if err := os.MkdirAll(transcriptsDir, 0o700); err != nil {
		t.Fatalf("mkdir transcripts: %v", err)
	}

	writeTranscript := func(id string, events []SessionEvent) {
		t.Helper()
		if err := writeJSONLFileAtomic(transcriptJSONLPath(transcriptsDir, id), events); err != nil {
			t.Fatalf("write transcript %s: %v", id, err)
		}
	}

	// t1: 400 chars user prompt (100 in tok) + 800 chars agent reply (200 out tok) + turn_complete
	writeTranscript("t1", []SessionEvent{
		{ThreadID: "t1", Seq: 1, Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339), Kind: EvUserMessage, Text: strings.Repeat("a", 400)},
		{ThreadID: "t1", Seq: 2, Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339), Kind: EvAgentChunk, Text: strings.Repeat("b", 800)},
		{ThreadID: "t1", Seq: 3, Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339), Kind: EvTurnComplete, StopReason: "end_turn"},
	})

	// t2: 200 chars user prompt (50 in tok) + 400 chars agent reply (100 out tok) + turn_complete, 2 days ago
	t2Time := now.AddDate(0, 0, -2).Format(time.RFC3339)
	writeTranscript("t2", []SessionEvent{
		{ThreadID: "t2", Seq: 1, Timestamp: t2Time, Kind: EvUserMessage, Text: strings.Repeat("c", 200)},
		{ThreadID: "t2", Seq: 2, Timestamp: t2Time, Kind: EvAgentChunk, Text: strings.Repeat("d", 400)},
		{ThreadID: "t2", Seq: 3, Timestamp: t2Time, Kind: EvTurnComplete, StopReason: "end_turn"},
	})

	// t3: 20 days ago (inside 30d window, outside 7d window)
	t3Time := now.AddDate(0, 0, -20).Format(time.RFC3339)
	writeTranscript("t3", []SessionEvent{
		{ThreadID: "t3", Seq: 1, Timestamp: t3Time, Kind: EvUserMessage, Text: strings.Repeat("e", 1200)},
		{ThreadID: "t3", Seq: 2, Timestamp: t3Time, Kind: EvTurnComplete, StopReason: "end_turn"},
	})

	svc := NewUsageStatsService(stateDir, nil, nil)
	svc.now = func() time.Time { return now }

	// 1. Check 24h window (hourly granularity, 24 buckets, only t1 included).
	snap24 := svc.GetUsageSnapshot(1)
	if snap24.WindowDays != 1 || snap24.Granularity != "hour" {
		t.Fatalf("24h metadata = (%d, %q), want (1, hour)", snap24.WindowDays, snap24.Granularity)
	}
	if len(snap24.Series) != 24 {
		t.Fatalf("24h series len = %d, want 24", len(snap24.Series))
	}
	if snap24.TotalInputTokens != 100 || snap24.TotalOutputTokens != 200 || snap24.TotalTokens != 300 {
		t.Fatalf("24h totals = (in=%d, out=%d, total=%d), want (100, 200, 300)", snap24.TotalInputTokens, snap24.TotalOutputTokens, snap24.TotalTokens)
	}
	if snap24.TotalTurns != 1 || snap24.TotalSessions != 1 {
		t.Fatalf("24h turns/sessions = (%d, %d), want (1, 1)", snap24.TotalTurns, snap24.TotalSessions)
	}
	// Bucket index 21 corresponds to 12:00 UTC (2 hours before 14:00 UTC).
	if snap24.Series[21].TotalTokens != 300 || snap24.Series[21].TurnCount != 1 {
		t.Fatalf("24h bucket[21] = %+v, want 300 tokens / 1 turn", snap24.Series[21])
	}

	// 2. Check 7d window (daily granularity, 7 buckets, t1 + t2 included, t3 excluded).
	snap7 := svc.GetUsageSnapshot(7)
	if snap7.WindowDays != 7 || snap7.Granularity != "day" {
		t.Fatalf("7d metadata = (%d, %q), want (7, day)", snap7.WindowDays, snap7.Granularity)
	}
	if len(snap7.Series) != 7 {
		t.Fatalf("7d series len = %d, want 7", len(snap7.Series))
	}
	if snap7.TotalTokens != 450 || snap7.TotalTurns != 2 || snap7.TotalSessions != 2 {
		t.Fatalf("7d totals = (tokens=%d, turns=%d, sessions=%d), want (450, 2, 2)", snap7.TotalTokens, snap7.TotalTurns, snap7.TotalSessions)
	}
	// Today is bucket 6 (t1 = 300), 2 days ago is bucket 4 (t2 = 150).
	if snap7.Series[6].TotalTokens != 300 || snap7.Series[4].TotalTokens != 150 {
		t.Fatalf("7d daily buckets: [6]=%d [4]=%d, want 300 and 150", snap7.Series[6].TotalTokens, snap7.Series[4].TotalTokens)
	}
	if len(snap7.Models) != 2 || snap7.Models[0].Model != "claude-sonnet-4-6" || snap7.Models[1].Model != "gpt-5-codex" {
		t.Fatalf("7d models sorted = %+v, want claude-sonnet-4-6 then gpt-5-codex", snap7.Models)
	}
	if len(snap7.Providers) != 3 {
		t.Fatalf("7d providers len = %d, want 3 (agy, claude, codex)", len(snap7.Providers))
	}

	// 3. Check 30d window includes t3 as well (+300 tokens).
	snap30 := svc.GetUsageSnapshot(30)
	if len(snap30.Series) != 30 {
		t.Fatalf("30d series len = %d, want 30", len(snap30.Series))
	}
	if snap30.TotalTokens != 750 || snap30.TotalTurns != 3 || snap30.TotalSessions != 3 {
		t.Fatalf("30d totals = (tokens=%d, turns=%d, sessions=%d), want (750, 3, 3)", snap30.TotalTokens, snap30.TotalTurns, snap30.TotalSessions)
	}
}

func TestUsageLiveSessionReconcilesACPUsageAndCost(t *testing.T) {
	now := time.Date(2026, 6, 15, 16, 0, 0, 0, time.UTC)
	sm := NewSessionManager(nil, nil)

	th := newThread(nil, t.TempDir())
	th.id = "t-live"
	th.harness = "agy"
	th.model = "gemini-2.5-pro"
	th.createdAt = now.Add(-10 * time.Minute).Format(time.RFC3339)
	th.lastActiveAt = now.Add(-2 * time.Minute)
	th.contextUsed = 12000
	th.contextSize = 200000
	th.costAmount = 0.042
	th.costCurrency = "USD"
	th.ring.add(SessionEvent{
		ThreadID:  "t-live",
		Seq:       1,
		Timestamp: now.Add(-5 * time.Minute).Format(time.RFC3339),
		Kind:      EvUserMessage,
		Text:      strings.Repeat("x", 400), // 100 estimated input tokens
	})
	th.ring.add(SessionEvent{
		ThreadID:  "t-live",
		Seq:       2,
		Timestamp: now.Add(-4 * time.Minute).Format(time.RFC3339),
		Kind:      EvAgentChunk,
		Text:      strings.Repeat("y", 800), // 200 estimated output tokens
	})
	th.ring.add(SessionEvent{
		ThreadID:   "t-live",
		Seq:        3,
		Timestamp:  now.Add(-3 * time.Minute).Format(time.RFC3339),
		Kind:       EvTurnComplete,
		StopReason: "end_turn",
	})

	sm.regMu.Lock()
	sm.threads[th.id] = th
	sm.order = append(sm.order, th)
	sm.regMu.Unlock()

	svc := NewUsageStatsService("", sm, nil)
	svc.now = func() time.Time { return now }

	snap := svc.GetUsageSnapshot(7)
	// Context delta = 12000 - 100 = 11900 (split 60% input + 40% cached), plus 100 input + 200 output = 12200 total tokens.
	if snap.TotalTokens != 12200 {
		t.Fatalf("TotalTokens = %d, want 12200", snap.TotalTokens)
	}
	if snap.TotalCachedTokens <= 0 {
		t.Fatalf("expected positive TotalCachedTokens from context carry-over, got %d", snap.TotalCachedTokens)
	}
	if snap.TotalEstimatedCostUSD != 0.042 {
		t.Fatalf("TotalEstimatedCostUSD = %v, want 0.042 (ACP reported cost)", snap.TotalEstimatedCostUSD)
	}
	var agyBucket *ProviderUsageBucket
	for i := range snap.Providers {
		if snap.Providers[i].HarnessID == "agy" {
			agyBucket = &snap.Providers[i]
			break
		}
	}
	if agyBucket == nil {
		t.Fatal("missing agy provider bucket")
	}
	if agyBucket.NativeContextSize != 200000 {
		t.Fatalf("NativeContextSize = %d, want 200000", agyBucket.NativeContextSize)
	}
	if agyBucket.ReportedCostUSD != 0.042 {
		t.Fatalf("ReportedCostUSD = %v, want 0.042", agyBucket.ReportedCostUSD)
	}
}

func TestUsageBudgetPersistenceAndRemainingQuota(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	sm := NewSessionManager(nil, nil)
	th := newThread(nil, t.TempDir())
	th.id = "t-quota"
	th.harness = "claude"
	th.model = "claude-opus-4-6"
	th.lastActiveAt = now
	th.contextUsed = 80000
	sm.regMu.Lock()
	sm.threads[th.id] = th
	sm.order = append(sm.order, th)
	sm.regMu.Unlock()

	svc := NewUsageStatsService(stateDir, sm, nil)
	svc.now = func() time.Time { return now }

	// Validation errors.
	if _, err := svc.SetUsageBudget("", 100000, "daily"); err == nil {
		t.Fatal("expected error for empty harnessId")
	}
	if _, err := svc.SetUsageBudget("claude", 0, "daily"); err == nil {
		t.Fatal("expected error for non-positive limitTokens")
	}
	if _, err := svc.SetUsageBudget("claude", 100000, "yearly"); err == nil {
		t.Fatal("expected error for invalid period")
	}

	// Set Claude limit to 100,000 tokens daily -> 80,000 used = 80% used, 20,000 remaining (20%).
	snap, err := svc.SetUsageBudget("claude", 100000, "daily")
	if err != nil {
		t.Fatalf("SetUsageBudget failed: %v", err)
	}

	var claude *ProviderUsageBucket
	for i := range snap.Providers {
		if snap.Providers[i].HarnessID == "claude" {
			claude = &snap.Providers[i]
			break
		}
	}
	if claude == nil {
		t.Fatal("missing claude provider bucket")
	}
	if claude.LimitTokens != 100000 || claude.LimitPeriod != "daily" || !claude.CustomLimit {
		t.Fatalf("claude budget = (%d, %q, custom=%v), want (100000, daily, true)", claude.LimitTokens, claude.LimitPeriod, claude.CustomLimit)
	}
	if claude.UsedPercent != 80 || claude.RemainingTokens != 20000 || claude.RemainingPercent != 20 {
		t.Fatalf("claude quota = (used=%.1f%%, rem=%d, remPct=%.1f%%), want (80.0%%, 20000, 20.0%%)", claude.UsedPercent, claude.RemainingTokens, claude.RemainingPercent)
	}

	// Verify persistence on disk by constructing a brand-new UsageStatsService pointing at the same stateDir.
	svc2 := NewUsageStatsService(stateDir, sm, nil)
	svc2.now = func() time.Time { return now }
	snap2 := svc2.GetUsageSnapshot(7)
	b, ok := snap2.Budgets["claude"]
	if !ok || b.LimitTokens != 100000 || b.Period != "daily" {
		t.Fatalf("reloaded budget = %+v (ok=%v), want limit=100000 period=daily", b, ok)
	}

	// Over-limit clamping: set limit below used (50,000 < 80,000) -> remainingTokens = 0, remainingPercent = 0, usedPercent = 160.
	snapOver, err := svc2.SetUsageBudget("claude", 50000, "weekly")
	if err != nil {
		t.Fatalf("SetUsageBudget over-limit failed: %v", err)
	}
	for _, p := range snapOver.Providers {
		if p.HarnessID == "claude" {
			if p.RemainingTokens != 0 || p.RemainingPercent != 0 || p.UsedPercent != 160 {
				t.Fatalf("over-limit quota = (used=%.1f%%, rem=%d, remPct=%.1f%%), want (160.0%%, 0, 0.0%%)", p.UsedPercent, p.RemainingTokens, p.RemainingPercent)
			}
		}
	}
}
