package swarm

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"apex/internal/exit"
	"apex/internal/lease"
)

// Watchdog is the deterministic, zero-token Hardware Watchdog core.
// It polls CPU load, RAM pressure, disk headroom, and internal/lease pressure,
// enforces admission control for worktree checkouts/spawns, and manages the
// persisted HardwareToolRequest queue.
type Watchdog struct {
	hardware        hardwareCache
	mu              sync.Mutex
	store           *Store
	swarmID         string
	statePath       string
	policy          WatchdogPolicy
	activeCheckouts int

	probeCPU   func() int
	probeLoad  func() (load1, load5, load15 float64)
	probeRAM   func() (freeGB, totalGB float64)
	probeDisk  func(path string) (freeGB, totalGB float64)
	probeLease leaseProbe
	now        func() time.Time
}

// WatchdogOption configures a Watchdog instance.
type WatchdogOption func(*Watchdog)

// WithStore persists watchdog state and tool requests under <stateDir>/swarms/<swarmID>/watchdog.json.
func WithStore(s *Store, swarmID string) WatchdogOption {
	return func(w *Watchdog) {
		w.store = s
		w.swarmID = swarmID
	}
}

// WithStatePath persists watchdog state to a standalone JSON file (e.g. <stateDir>/watchdog.json)
// when not bound to a specific swarm via WithStore.
func WithStatePath(path string) WatchdogOption {
	return func(w *Watchdog) {
		w.statePath = filepath.Clean(path)
	}
}

// WithProbes overrides baseline readings and suppresses real fleet probes.
// Supply WithHardwareProbes in either order for additional simulated data.
func WithProbes(
	loadFn func() (float64, float64, float64),
	ramFn func() (freeGB, totalGB float64),
	diskFn func(path string) (freeGB, totalGB float64),
	leaseFn func(repoPath string) (active, waiters int, paused map[string]string),
) WatchdogOption {
	return func(w *Watchdog) {
		w.hardware.injected = true
		if loadFn != nil {
			w.probeLoad = loadFn
		}
		if ramFn != nil {
			w.probeRAM = ramFn
		}
		if diskFn != nil {
			w.probeDisk = diskFn
		}
		if leaseFn != nil {
			w.probeLease = leaseFn
		}
	}
}

// WithCPUCount overrides runtime.NumCPU() for tests.
func WithCPUCount(n int) WatchdogOption {
	return func(w *Watchdog) {
		if n > 0 {
			w.probeCPU = func() int { return n }
		}
	}
}

// WithClock overrides the clock for tests.
func WithClock(fn func() time.Time) WatchdogOption {
	return func(w *Watchdog) {
		if fn != nil {
			w.now = fn
		}
	}
}

// NewWatchdog creates a deterministic Hardware Watchdog with policy defaults for unset fields.
func NewWatchdog(policy WatchdogPolicy, opts ...WatchdogOption) *Watchdog {
	def := DefaultWatchdogPolicy()
	if policy.MinFreeDiskGB <= 0 {
		policy.MinFreeDiskGB = def.MinFreeDiskGB
	}
	if policy.MaxRAMPercent <= 0 {
		policy.MaxRAMPercent = def.MaxRAMPercent
	}
	if policy.MaxLoadPerCPU <= 0 {
		policy.MaxLoadPerCPU = def.MaxLoadPerCPU
	}
	if policy.MaxConcurrentCheckouts <= 0 {
		policy.MaxConcurrentCheckouts = def.MaxConcurrentCheckouts
	}
	w := &Watchdog{
		policy:    policy,
		probeCPU:  runtime.NumCPU,
		probeLoad: safeLoad,
		probeRAM:  safeRAM,
		probeDisk: probeDisk,
		now:       time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

// Policy returns the active WatchdogPolicy.
func (w *Watchdog) Policy() WatchdogPolicy {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.policy
}

// AcquireCheckout increments the active concurrent checkout counter.
func (w *Watchdog) AcquireCheckout() {
	w.mu.Lock()
	w.activeCheckouts++
	w.mu.Unlock()
}

// ReleaseCheckout decrements the active concurrent checkout counter (clamped at 0).
func (w *Watchdog) ReleaseCheckout() {
	w.mu.Lock()
	if w.activeCheckouts > 0 {
		w.activeCheckouts--
	}
	w.mu.Unlock()
}

// Snapshot collects live host CPU, RAM, disk, and lease telemetry.
func (w *Watchdog) Snapshot(repoPath string) HardwareSnapshot {
	return w.snapshot(repoPath, defaultLeaseProbe)
}

type leaseProbe func(repoPath string) (active, waiters int, paused map[string]string)

func (w *Watchdog) snapshot(repoPath string, probeLease leaseProbe) HardwareSnapshot {
	w.mu.Lock()
	policy := w.policy
	checkouts := w.activeCheckouts
	probeCPU := w.probeCPU
	probeLoad := w.probeLoad
	probeRAM := w.probeRAM
	probeDisk := w.probeDisk
	if w.probeLease != nil {
		probeLease = w.probeLease
	}
	now := w.now
	if repoPath == "" && w.store != nil {
		repoPath = w.store.StateDir()
	}
	w.mu.Unlock()

	diskPath := existingProbePath(repoPath)
	cpus := probeCPU()
	if cpus < 1 {
		cpus = 1
	}
	load1, load5, load15 := probeLoad()
	unknown := load1 < 0
	if unknown {
		load1 = 0
	}
	freeRAM, totalRAM := probeRAM()
	freeDisk, totalDisk := probeDisk(diskPath)
	activeLeases, waiters, paused := probeLease(repoPath)

	loadPerCPU := load1 / float64(cpus)
	cpuPct := math.Min(100.0, math.Max(0.0, loadPerCPU*100.0))
	ramUsedPct := 0.0
	if totalRAM > 0 {
		ramUsedPct = math.Min(100.0, math.Max(0.0, ((totalRAM-freeRAM)/totalRAM)*100.0))
	}

	snap := HardwareSnapshot{
		CPUUnknown:      unknown,
		Timestamp:       now().UTC().Format(time.RFC3339Nano),
		CPUCount:        cpus,
		Load1:           round2(load1),
		Load5:           round2(load5),
		Load15:          round2(load15),
		LoadPerCPU:      round2(loadPerCPU),
		CPUPercent:      round2(cpuPct),
		RAMTotalGB:      round2(totalRAM),
		RAMFreeGB:       round2(freeRAM),
		RAMUsedPercent:  round2(ramUsedPct),
		DiskPath:        diskPath,
		DiskFreeGB:      round2(freeDisk),
		DiskTotalGB:     round2(totalDisk),
		ActiveLeases:    activeLeases,
		QueuedWaiters:   waiters,
		ActiveCheckouts: checkouts,
	}
	if len(paused) > 0 {
		cp := make(map[string]string, len(paused))
		for k, v := range paused {
			cp[k] = v
		}
		snap.PausedPools = cp
	}

	reasons := evaluateHostReasons(policy, snap)
	if len(reasons) > 0 {
		snap.Throttled = true
		snap.Reasons = reasons
	}
	return snap
}

// Admit performs deterministic admission control for worktree checkouts, worker spawns, or heavy commands.
func (w *Watchdog) Admit(kind string, repoPath string) (bool, string, HardwareSnapshot) {
	snap := w.Snapshot(repoPath)
	w.mu.Lock()
	policy := w.policy
	w.mu.Unlock()

	reasons := evaluateHostReasons(policy, snap)
	normKind := strings.ToLower(strings.TrimSpace(kind))
	if isCheckoutKind(normKind) && policy.MaxConcurrentCheckouts > 0 && snap.ActiveCheckouts >= policy.MaxConcurrentCheckouts {
		reasons = append(reasons, fmt.Sprintf("concurrent checkouts %d >= max %d", snap.ActiveCheckouts, policy.MaxConcurrentCheckouts))
	}
	if normKind != "" && snap.PausedPools != nil {
		if r, paused := snap.PausedPools[normKind]; paused {
			reasons = append(reasons, fmt.Sprintf("lease pool %s paused (%s)", normKind, r))
		}
	}
	if len(reasons) > 0 {
		snap.Throttled = true
		snap.Reasons = reasons
		return false, strings.Join(reasons, "; "), snap
	}
	return true, "", snap
}

func validateToolExpiry(expiresAt string, now time.Time) error {
	if expiresAt == "" {
		return nil
	}
	expiry, err := time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil {
		return fmt.Errorf("%w: expiresAt must be an RFC3339 timestamp", exit.Usage)
	}
	if !expiry.After(now) {
		return fmt.Errorf("%w: hardware tool request expired at %s", exit.Transition, expiresAt)
	}
	return nil
}

// RequestTool enqueues a hardware-intensive tool/wrapper request for the Hardware Watchdog role.
func (w *Watchdog) RequestTool(req HardwareToolRequest) (HardwareToolRequest, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if strings.TrimSpace(req.ToolName) == "" {
		return HardwareToolRequest{}, fmt.Errorf("%w: tool name is required", exit.Usage)
	}
	req.CommitSHA = strings.TrimSpace(req.CommitSHA)
	if req.CommitSHA != "" {
		if err := ValidateGitCommitSHA(req.CommitSHA); err != nil {
			return HardwareToolRequest{}, fmt.Errorf("%w: commitSha: %v", exit.Usage, err)
		}
	}
	now := w.now().UTC()
	req.ExpiresAt = strings.TrimSpace(req.ExpiresAt)
	if err := validateToolExpiry(req.ExpiresAt, now); err != nil {
		return HardwareToolRequest{}, err
	}
	st, err := w.loadStateLocked()
	if err != nil {
		return HardwareToolRequest{}, err
	}
	if req.ID == "" {
		req.ID = fmt.Sprintf("hw-%03d", nextToolRequestSeq(st.ToolRequests)+1)
	}
	if req.SwarmID == "" && w.swarmID != "" {
		req.SwarmID = w.swarmID
	}
	req.Status = ToolRequestPending
	req.CreatedAt = now.Format(time.RFC3339Nano)
	req.DecidedAt = ""
	req.DecisionNote = ""
	st.ToolRequests = append(st.ToolRequests, req)
	if err := w.saveStateLocked(st); err != nil {
		return HardwareToolRequest{}, err
	}
	return req, nil
}

// DecideTool approves or rejects a pending HardwareToolRequest.
// Strictly requires actorRole to have CanApproveHardwareTool (ONLY RoleHardwareWatchdog).
func (w *Watchdog) DecideTool(reqID, actorRole, status, note string) (HardwareToolRequest, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !RoleCapabilities(actorRole).CanApproveHardwareTool {
		return HardwareToolRequest{}, fmt.Errorf("%w: role %q is not permitted to approve or reject hardware tool requests", exit.Transition, actorRole)
	}
	status = strings.ToLower(strings.TrimSpace(status))
	if status != ToolRequestApproved && status != ToolRequestRejected {
		return HardwareToolRequest{}, fmt.Errorf("%w: invalid tool decision status %q (want approved or rejected)", exit.Usage, status)
	}
	st, err := w.loadStateLocked()
	if err != nil {
		return HardwareToolRequest{}, err
	}
	for i := range st.ToolRequests {
		if st.ToolRequests[i].ID == reqID {
			if st.ToolRequests[i].Status != ToolRequestPending {
				return HardwareToolRequest{}, fmt.Errorf("%w: tool request %q is already %s", exit.Transition, reqID, st.ToolRequests[i].Status)
			}
			now := w.now().UTC()
			if status == ToolRequestApproved {
				if err := validateToolExpiry(st.ToolRequests[i].ExpiresAt, now); err != nil {
					return HardwareToolRequest{}, err
				}
			}
			st.ToolRequests[i].Status = status
			st.ToolRequests[i].DecisionNote = strings.TrimSpace(note)
			st.ToolRequests[i].DecidedAt = now.Format(time.RFC3339Nano)
			decided := st.ToolRequests[i]
			if err := w.saveStateLocked(st); err != nil {
				return HardwareToolRequest{}, err
			}
			return decided, nil
		}
	}
	return HardwareToolRequest{}, fmt.Errorf("%w: tool request %q", exit.NotFound, reqID)
}

// ListToolRequests returns persisted tool requests, optionally filtered by status.
func (w *Watchdog) ListToolRequests(statusFilter string) ([]HardwareToolRequest, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	st, err := w.loadStateLocked()
	if err != nil {
		return nil, err
	}
	filter := strings.ToLower(strings.TrimSpace(statusFilter))
	out := make([]HardwareToolRequest, 0, len(st.ToolRequests))
	for _, r := range st.ToolRequests {
		if filter == "" || strings.ToLower(r.Status) == filter {
			out = append(out, r)
		}
	}
	return out, nil
}

// PersistSnapshot updates Latest in watchdog.json and returns the snapshot.
func (w *Watchdog) PersistSnapshot(repoPath string) (HardwareSnapshot, error) {
	snap := w.Snapshot(repoPath)
	w.mu.Lock()
	defer w.mu.Unlock()
	st, err := w.loadStateLocked()
	if err != nil {
		return snap, err
	}
	st.Policy = w.policy
	cp := snap
	st.Latest = &cp
	if err := w.saveStateLocked(st); err != nil {
		return snap, err
	}
	return snap, nil
}

func (w *Watchdog) loadStateLocked() (WatchdogState, error) {
	if w.store != nil && w.swarmID != "" {
		return w.store.LoadWatchdogState(w.swarmID)
	}
	if w.statePath != "" {
		if _, err := os.Stat(w.statePath); errors.Is(err, os.ErrNotExist) {
			return WatchdogState{Policy: w.policy, ToolRequests: []HardwareToolRequest{}}, nil
		}
		return readWatchdogFilePath(w.statePath)
	}
	return WatchdogState{Policy: w.policy, ToolRequests: []HardwareToolRequest{}}, nil
}

func (w *Watchdog) saveStateLocked(st WatchdogState) error {
	if w.store != nil && w.swarmID != "" {
		return w.store.SaveWatchdogState(w.swarmID, st)
	}
	if w.statePath != "" {
		dir := filepath.Dir(w.statePath)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		return writeJSONAtomic(dir, filepath.Base(w.statePath), st)
	}
	return nil
}

func evaluateHostReasons(policy WatchdogPolicy, snap HardwareSnapshot) []string {
	var reasons []string
	if policy.MinFreeDiskGB > 0 && snap.DiskTotalGB > 0 && snap.DiskFreeGB < policy.MinFreeDiskGB {
		reasons = append(reasons, fmt.Sprintf("disk free %.1fGB < min %.1fGB", snap.DiskFreeGB, policy.MinFreeDiskGB))
	}
	if policy.MaxRAMPercent > 0 && snap.RAMTotalGB > 0 && snap.RAMUsedPercent > policy.MaxRAMPercent {
		reasons = append(reasons, fmt.Sprintf("RAM used %.1f%% > max %.1f%%", snap.RAMUsedPercent, policy.MaxRAMPercent))
	}
	if policy.MaxLoadPerCPU > 0 && snap.Load1 > 0 && snap.LoadPerCPU > policy.MaxLoadPerCPU {
		reasons = append(reasons, fmt.Sprintf("load/CPU %.2f > max %.2f", snap.LoadPerCPU, policy.MaxLoadPerCPU))
	}
	return reasons
}

func isCheckoutKind(kind string) bool {
	switch kind {
	case "checkout", "worktree", "spawn", "git-worktree":
		return true
	default:
		return false
	}
}

func existingProbePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		if cwd, err := os.Getwd(); err == nil {
			return cwd
		}
		return "."
	}
	cur := filepath.Clean(p)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "."
		}
		cur = parent
	}
}

func defaultLeaseProbe(repoPath string) (active, waiters int, paused map[string]string) {
	m, err := lease.Open(repoPath)
	if err != nil {
		return 0, 0, nil
	}
	// Avoid spawning nvidia-smi or redundant RAM probes inside fast watchdog admission checks.
	m.GPUProbe = func() *lease.GPUStats { return nil }
	m.RAMProbe = func() (float64, float64) { return 64.0, 64.0 }
	st, err := m.Status()
	if err != nil {
		return 0, 0, nil
	}
	return len(st.Active), len(st.Waiters), st.Paused
}

func nextToolRequestSeq(items []HardwareToolRequest) int {
	maxN := 0
	for _, r := range items {
		idx := strings.LastIndexByte(r.ID, '-')
		if idx < 0 || idx == len(r.ID)-1 {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(r.ID[idx+1:], "%d", &n); err == nil && n > maxN {
			maxN = n
		}
	}
	return maxN
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
