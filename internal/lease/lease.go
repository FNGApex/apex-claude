// Package lease implements a cross-process, self-healing hardware resource lease manager (GPU VRAM, CPU-heavy,
// exclusive builds, exclusive runtimes) with PID+start-time liveness checks, adaptive TTL-extending heartbeats,
// FIFO waiter tickets, hard max-runtime process-tree termination, dynamic watchdog overrides, and dual-drive scratch
// cache environment injection.
package lease

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"apex/internal/config"
	"apex/internal/exit"
)

const (
	defaultLockTimeout   = 30 * time.Second
	heartbeatLockTimeout = 5 * time.Second
	heartbeatStaleSec    = 75.0
	maxHistoryEntries    = 80
	staleTmpAge          = 5 * time.Minute
)

// DefaultPools are the generic hardware pools available on every machine (extensible via machine.json and .apex/config.json).
var DefaultPools = map[string]config.LeasePoolConfig{
	"gpu": {
		Max:           2,
		DefaultTTLSec: 600,
		MaxRuntimeSec: 1800,
		MinFreeRAMGB:  8.0,
		MinFreeVRAMMB: 3000,
	},
	"cpu_heavy": {
		Max:           4,
		DefaultTTLSec: 300,
		MaxRuntimeSec: 900,
		MinFreeRAMGB:  8.0,
		MinFreeVRAMMB: 0,
	},
	"build_exclusive": {
		Max:           1,
		DefaultTTLSec: 900,
		MaxRuntimeSec: 2700,
		MinFreeRAMGB:  8.0,
		MinFreeVRAMMB: 0,
	},
	"runtime_exclusive": {
		Max:           1,
		DefaultTTLSec: 1800,
		MaxRuntimeSec: 0,
		MinFreeRAMGB:  12.0,
		MinFreeVRAMMB: 2000,
	},
}

// GPUStats reports live GPU memory, utilization, and temperature from nvidia-smi.
type GPUStats struct {
	VRAMFreeMB  int `json:"vram_free_mb"`
	VRAMUsedMB  int `json:"vram_used_mb"`
	VRAMTotalMB int `json:"vram_total_mb"`
	UtilPct     int `json:"util_pct"`
	TempC       int `json:"temp_c"`
}

// Lease is one active granted hardware slot.
type Lease struct {
	ID           string  `json:"id"`
	Pool         string  `json:"pool"`
	Owner        string  `json:"owner"`
	PID          int     `json:"pid"`
	PIDStartTime int64   `json:"pid_start_time,omitempty"`
	Managed      bool    `json:"managed"`
	Cmd          string  `json:"cmd"`
	AcquiredAt   float64 `json:"acquired_at"`
	HeartbeatAt  float64 `json:"heartbeat_at"`
	ExpiresAt    float64 `json:"expires_at"`
}

// Waiter is one FIFO queue ticket for a contended pool.
type Waiter struct {
	ID           string  `json:"id"`
	Pool         string  `json:"pool"`
	PID          int     `json:"pid"`
	PIDStartTime int64   `json:"pid_start_time,omitempty"`
	Owner        string  `json:"owner"`
	CreatedAt    float64 `json:"created_at"`
}

// HistoryEvent records lease lifecycle events (acquired, released, reaped, overrun).
type HistoryEvent struct {
	ID    string  `json:"id"`
	Pool  string  `json:"pool"`
	Owner string  `json:"owner"`
	Event string  `json:"event"`
	At    float64 `json:"at"`
}

// State is persisted atomically to <leaseDir>/leases.json.
type State struct {
	Leases  []Lease        `json:"leases"`
	Waiters []Waiter       `json:"waiters"`
	History []HistoryEvent `json:"history"`
}

// PoolOverride stores explicit dynamic watchdog overrides for one pool (nil fields inherit static config).
type PoolOverride struct {
	Max           *int `json:"max,omitempty"`
	MinFreeVRAMMB *int `json:"min_free_vram_mb,omitempty"`
	MaxRuntimeSec *int `json:"max_runtime_sec,omitempty"`
}

// Overrides holds dynamic watchdog overrides in <leaseDir>/lease-overrides.json without mutating user config files.
type Overrides struct {
	Pools     map[string]PoolOverride `json:"pools,omitempty"`
	Paused    map[string]string       `json:"paused,omitempty"`
	Priority  string                  `json:"priority,omitempty"`
	UpdatedAt float64                 `json:"updated_at,omitempty"`
}

// StatusReport is the structured output of `apex lease status`.
type StatusReport struct {
	Time          float64                           `json:"time"`
	LeaseDir      string                            `json:"lease_dir"`
	Priority      string                            `json:"priority"`
	RAMFreeGB     float64                           `json:"ram_free_gb"`
	RAMTotalGB    float64                           `json:"ram_total_gb"`
	GPU           *GPUStats                         `json:"gpu"`
	Pools         map[string]config.LeasePoolConfig `json:"pools"`
	Paused        map[string]string                 `json:"paused"`
	Active        []Lease                           `json:"active"`
	Waiters       []Waiter                          `json:"waiters"`
	ReapedNow     int                               `json:"reaped_now"`
	RecentHistory []HistoryEvent                    `json:"recent_history"`
}

// Manager coordinates hardware leases in one state directory.
type Manager struct {
	Dir               string
	RepoConfig        *config.Config
	MachineConfig     *config.MachineConfig
	RAMProbe          func() (availGB, totalGB float64)
	GPUProbe          func() *GPUStats
	AliveCheck        func(pid int, expectedStart int64) bool
	StartTimeProbe    func(pid int) int64
	Now               func() time.Time
}

// Open constructs a Manager using resolved host/repo lease directory and configs.
func Open(root string) (*Manager, error) {
	var repoCfg *config.Config
	if root != "" {
		var err error
		repoCfg, _, err = config.Load(root)
		if err != nil {
			return nil, err
		}
	}
	machineCfg, _, err := config.LoadMachine()
	if err != nil {
		return nil, err
	}
	dir, err := config.ResolvedLeaseDir(root, repoCfg, machineCfg)
	if err != nil {
		return nil, err
	}
	return New(dir, repoCfg, machineCfg), nil
}

// New constructs a Manager rooted at dir.
func New(dir string, repoCfg *config.Config, machineCfg *config.MachineConfig) *Manager {
	return &Manager{
		Dir:            dir,
		RepoConfig:     repoCfg,
		MachineConfig:  machineCfg,
		RAMProbe:       getRAMGB,
		GPUProbe:       probeNvidiaGPU,
		AliveCheck:     processAlive,
		StartTimeProbe: processStartTime,
		Now:            time.Now,
	}
}

func (m *Manager) statePath() string     { return filepath.Join(m.Dir, "leases.json") }
func (m *Manager) lockPath() string      { return filepath.Join(m.Dir, "leases.lock") }
func (m *Manager) overridesPath() string { return filepath.Join(m.Dir, "lease-overrides.json") }
func (m *Manager) nowSec() float64       { return float64(m.Now().UnixNano()) / 1e9 }

// EffectiveConfig merges defaults -> machine.json -> repo config -> dynamic lease-overrides.json.
func (m *Manager) EffectiveConfig() (pools map[string]config.LeasePoolConfig, paused map[string]string, priority string, enforceDefault bool, err error) {
	pools = make(map[string]config.LeasePoolConfig, len(DefaultPools))
	for k, v := range DefaultPools {
		pools[k] = v
	}
	mergePool := func(name string, src config.LeasePoolConfig) {
		cur, ok := pools[name]
		if !ok {
			pools[name] = src
			return
		}
		if src.Max > 0 {
			cur.Max = src.Max
		}
		if src.DefaultTTLSec > 0 {
			cur.DefaultTTLSec = src.DefaultTTLSec
		}
		if src.MaxRuntimeSec > 0 {
			cur.MaxRuntimeSec = src.MaxRuntimeSec
		}
		if src.MinFreeRAMGB > 0 {
			cur.MinFreeRAMGB = src.MinFreeRAMGB
		}
		if src.MinFreeVRAMMB >= 0 && (src.MinFreeVRAMMB > 0 || cur.MinFreeVRAMMB == 0) {
			cur.MinFreeVRAMMB = src.MinFreeVRAMMB
		}
		pools[name] = cur
	}
	if m.MachineConfig != nil {
		for k, v := range m.MachineConfig.Pools {
			mergePool(k, v)
		}
		if m.MachineConfig.EnforceMaxRuntime != nil {
			enforceDefault = *m.MachineConfig.EnforceMaxRuntime
		}
	}
	if m.RepoConfig != nil && m.RepoConfig.Leases != nil {
		for k, v := range m.RepoConfig.Leases.Pools {
			mergePool(k, v)
		}
		if m.RepoConfig.Leases.EnforceMaxRuntime != nil {
			enforceDefault = *m.RepoConfig.Leases.EnforceMaxRuntime
		}
	}
	ov, err := m.loadOverrides()
	if err != nil {
		return nil, nil, "", false, err
	}
	for k, v := range ov.Pools {
		cur := pools[k]
		if v.Max != nil && *v.Max > 0 {
			cur.Max = *v.Max
		}
		if v.MinFreeVRAMMB != nil && *v.MinFreeVRAMMB >= 0 {
			cur.MinFreeVRAMMB = *v.MinFreeVRAMMB
		}
		if v.MaxRuntimeSec != nil && *v.MaxRuntimeSec >= 0 {
			cur.MaxRuntimeSec = *v.MaxRuntimeSec
		}
		pools[k] = cur
	}
	paused = map[string]string{}
	for k, v := range ov.Paused {
		paused[k] = v
	}
	priority = ov.Priority
	if priority == "" {
		priority = "normal"
	}
	return pools, paused, priority, enforceDefault, nil
}

// AcquireOpts configures lease acquisition.
type AcquireOpts struct {
	Pool        string
	Owner       string
	TTLSec      int
	PID         int
	Cmd         string
	Managed     bool
	WaitTimeout time.Duration
}

// Acquire blocks in FIFO ticket order until a slot in opts.Pool is available (and RAM/VRAM floors are met) or timeout expires.
func (m *Manager) Acquire(opts AcquireOpts) (Lease, error) {
	if strings.TrimSpace(opts.Pool) == "" {
		return Lease{}, fmt.Errorf("%w: --pool is required", exit.Usage)
	}
	if strings.TrimSpace(opts.Owner) == "" {
		return Lease{}, fmt.Errorf("%w: --owner is required", exit.Usage)
	}
	if opts.PID <= 0 {
		opts.PID = os.Getpid()
	}
	if opts.WaitTimeout <= 0 {
		opts.WaitTimeout = 2 * time.Hour
	}
	pidStart := m.StartTimeProbe(opts.PID)
	ticketID := fmt.Sprintf("w-%s-%d-%s", opts.Pool, opts.PID, randHex(4))
	deadline := m.Now().Add(opts.WaitTimeout)
	queued := false
	lastReason := ""

	defer func() {
		if queued {
			m.dropWaiterSafely(ticketID)
		}
	}()

	for {
		now := m.nowSec()
		availRAM, _ := m.RAMProbe()
		needGPUCheck := false
		fastPoll := false

		lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
		if err != nil {
			return Lease{}, err
		}
		pools, paused, _, _, cfgErr := m.EffectiveConfig()
		if cfgErr != nil {
			lk.Release()
			return Lease{}, cfgErr
		}
		pconf, ok := pools[opts.Pool]
		if !ok {
			lk.Release()
			return Lease{}, fmt.Errorf("%w: unknown pool %q (available: %s)", exit.Usage, opts.Pool, strings.Join(sortedPoolNames(pools), ", "))
		}
		st, stErr := m.loadState()
		if stErr != nil {
			lk.Release()
			return Lease{}, stErr
		}
		changed := len(m.reapLeases(&st, now)) > 0
		if m.reapWaiters(&st) {
			changed = true
		}

		if reason, isPaused := paused[opts.Pool]; isPaused {
			lastReason = fmt.Sprintf("pool paused (%s)", reason)
			if ensureWaiter(&st, ticketID, opts.Pool, opts.PID, pidStart, opts.Owner, now) {
				changed = true
			}
			queued = true
		} else {
			canGrant, reason := canGrantUnderLock(&st, pconf, opts.Pool, ticketID, availRAM, nil)
			if canGrant {
				if pconf.MinFreeVRAMMB > 0 {
					// Claim FIFO head spot before releasing lock to run nvidia-smi outside lock.
					if ensureWaiter(&st, ticketID, opts.Pool, opts.PID, pidStart, opts.Owner, now) {
						changed = true
					}
					queued = true
					needGPUCheck = true
				} else {
					granted, gErr := m.grantLease(&st, pconf, opts, pidStart, now, ticketID)
					lk.Release()
					if gErr != nil {
						return Lease{}, gErr
					}
					queued = false
					return granted, nil
				}
			} else {
				lastReason = reason
				if ensureWaiter(&st, ticketID, opts.Pool, opts.PID, pidStart, opts.Owner, now) {
					changed = true
				}
				queued = true
			}
		}

		rank := poolWaiterRank(&st, opts.Pool, ticketID)
		fastPoll = rank >= 0 && rank < max(1, pconf.Max)
		if changed {
			if wErr := m.saveState(&st); wErr != nil {
				lk.Release()
				return Lease{}, wErr
			}
		}
		lk.Release()

		if needGPUCheck {
			gpu := m.GPUProbe()
			now = m.nowSec()
			availRAM, _ = m.RAMProbe()

			lk2, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
			if err != nil {
				return Lease{}, err
			}
			pools, paused, _, _, cfgErr = m.EffectiveConfig()
			if cfgErr != nil {
				lk2.Release()
				return Lease{}, cfgErr
			}
			pconf = pools[opts.Pool]
			st, stErr = m.loadState()
			if stErr != nil {
				lk2.Release()
				return Lease{}, stErr
			}
			changed = len(m.reapLeases(&st, now)) > 0
			if m.reapWaiters(&st) {
				changed = true
			}
			if reason, isPaused := paused[opts.Pool]; isPaused {
				lastReason = fmt.Sprintf("pool paused (%s)", reason)
			} else {
				canGrant, reason := canGrantUnderLock(&st, pconf, opts.Pool, ticketID, availRAM, gpu)
				if canGrant {
					granted, gErr := m.grantLease(&st, pconf, opts, pidStart, now, ticketID)
					lk2.Release()
					if gErr != nil {
						return Lease{}, gErr
					}
					queued = false
					return granted, nil
				}
				lastReason = reason
			}
			rank = poolWaiterRank(&st, opts.Pool, ticketID)
			fastPoll = rank >= 0 && rank < max(1, pconf.Max)
			if changed {
				if wErr := m.saveState(&st); wErr != nil {
					lk2.Release()
					return Lease{}, wErr
				}
			}
			lk2.Release()
		}

		if !m.Now().Before(deadline) {
			return Lease{}, fmt.Errorf("timed out waiting for %s lease (%s)", opts.Pool, lastReason)
		}
		if fastPoll {
			time.Sleep(time.Duration(250+mrand.IntN(250)) * time.Millisecond)
		} else {
			time.Sleep(time.Duration(2000+mrand.IntN(2000)) * time.Millisecond)
		}
	}
}

// Heartbeat updates heartbeat_at and extends expires_at by extendTTLSec using a short 5s lock timeout.
func (m *Manager) Heartbeat(leaseID string, extendTTLSec float64) (bool, error) {
	lk, err := acquireFileLock(m.lockPath(), heartbeatLockTimeout)
	if err != nil {
		return false, err
	}
	defer lk.Release()

	st, err := m.loadState()
	if err != nil {
		return false, err
	}
	now := m.nowSec()
	for i := range st.Leases {
		if st.Leases[i].ID == leaseID {
			st.Leases[i].HeartbeatAt = now
			if extendTTLSec > 0 {
				nextExp := now + extendTTLSec
				if nextExp > st.Leases[i].ExpiresAt {
					st.Leases[i].ExpiresAt = nextExp
				}
			}
			if err := m.saveState(&st); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// Release removes leaseID and records its duration in history.
func (m *Manager) Release(leaseID string) (bool, error) {
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return false, err
	}
	defer lk.Release()

	st, err := m.loadState()
	if err != nil {
		return false, err
	}
	now := m.nowSec()
	reaped := m.reapLeases(&st, now)
	wChanged := m.reapWaiters(&st)
	kept := make([]Lease, 0, len(st.Leases))
	var removed *Lease
	for _, l := range st.Leases {
		if l.ID == leaseID {
			lCopy := l
			removed = &lCopy
		} else {
			kept = append(kept, l)
		}
	}
	st.Leases = kept
	if removed != nil {
		st.History = append(st.History, HistoryEvent{
			ID:    removed.ID,
			Pool:  removed.Pool,
			Owner: removed.Owner,
			Event: fmt.Sprintf("released(%.1fs)", math.Max(0, now-removed.AcquiredAt)),
			At:    now,
		})
	}
	if removed != nil || len(reaped) > 0 || wChanged {
		if err := m.saveState(&st); err != nil {
			return false, err
		}
	}
	return removed != nil, nil
}

// Reap cleans dead/expired leases, dead waiters, and stale orphaned *.tmp files (>5m).
func (m *Manager) Reap() (reapedLeases int, removedTmp int, err error) {
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return 0, 0, err
	}
	defer lk.Release()

	st, err := m.loadState()
	if err != nil {
		return 0, 0, err
	}
	now := m.nowSec()
	reaped := m.reapLeases(&st, now)
	wChanged := m.reapWaiters(&st)
	if len(reaped) > 0 || wChanged {
		if err := m.saveState(&st); err != nil {
			return 0, 0, err
		}
	}
	removedTmp = m.cleanStaleTmpFiles()
	return len(reaped), removedTmp, nil
}

// Status reaps stale entries and returns a complete snapshot of pools, RAM/VRAM, active leases, and waiters.
func (m *Manager) Status() (StatusReport, error) {
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return StatusReport{}, err
	}
	pools, paused, priority, _, cfgErr := m.EffectiveConfig()
	if cfgErr != nil {
		lk.Release()
		return StatusReport{}, cfgErr
	}
	st, stErr := m.loadState()
	if stErr != nil {
		lk.Release()
		return StatusReport{}, stErr
	}
	now := m.nowSec()
	reaped := m.reapLeases(&st, now)
	wChanged := m.reapWaiters(&st)
	if len(reaped) > 0 || wChanged {
		if wErr := m.saveState(&st); wErr != nil {
			lk.Release()
			return StatusReport{}, wErr
		}
	}
	lk.Release()

	availRAM, totalRAM := m.RAMProbe()
	gpu := m.GPUProbe()
	recent := st.History
	if len(recent) > 15 {
		recent = recent[len(recent)-15:]
	}
	return StatusReport{
		Time:          now,
		LeaseDir:      m.Dir,
		Priority:      priority,
		RAMFreeGB:     math.Round(availRAM*100) / 100,
		RAMTotalGB:    math.Round(totalRAM*100) / 100,
		GPU:           gpu,
		Pools:         pools,
		Paused:        paused,
		Active:        nonNilLeases(st.Leases),
		Waiters:       nonNilWaiters(st.Waiters),
		ReapedNow:     len(reaped),
		RecentHistory: nonNilHistory(recent),
	}, nil
}

// SetLimit updates a pool's dynamic max (and optional VRAM/maxRuntime) override in lease-overrides.json.
func (m *Manager) SetLimit(pool string, maxSlots int, minFreeVRAM *int, maxRuntime *int) (config.LeasePoolConfig, error) {
	if maxSlots < 1 {
		return config.LeasePoolConfig{}, fmt.Errorf("%w: --max must be >= 1", exit.Usage)
	}
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return config.LeasePoolConfig{}, err
	}
	defer lk.Release()

	pools, _, _, _, err := m.EffectiveConfig()
	if err != nil {
		return config.LeasePoolConfig{}, err
	}
	cur, ok := pools[pool]
	if !ok {
		return config.LeasePoolConfig{}, fmt.Errorf("%w: unknown pool %q", exit.Usage, pool)
	}
	ov, err := m.loadOverrides()
	if err != nil {
		return config.LeasePoolConfig{}, err
	}
	if ov.Pools == nil {
		ov.Pools = map[string]PoolOverride{}
	}
	po := ov.Pools[pool]
	maxCopy := maxSlots
	po.Max = &maxCopy
	cur.Max = maxSlots
	if minFreeVRAM != nil {
		v := max(0, *minFreeVRAM)
		po.MinFreeVRAMMB = &v
		cur.MinFreeVRAMMB = v
	}
	if maxRuntime != nil {
		v := max(0, *maxRuntime)
		po.MaxRuntimeSec = &v
		cur.MaxRuntimeSec = v
	}
	ov.Pools[pool] = po
	ov.UpdatedAt = m.nowSec()
	if err := m.saveOverrides(ov); err != nil {
		return config.LeasePoolConfig{}, err
	}
	return cur, nil
}

// SetPriority sets the default child process priority class in lease-overrides.json.
func (m *Manager) SetPriority(level string) error {
	level = strings.ToLower(strings.TrimSpace(level))
	switch level {
	case "idle", "low", "below_normal", "normal":
	default:
		return fmt.Errorf("%w: invalid priority %q (idle, low, below_normal, normal)", exit.Usage, level)
	}
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return err
	}
	defer lk.Release()
	ov, err := m.loadOverrides()
	if err != nil {
		return err
	}
	ov.Priority = level
	ov.UpdatedAt = m.nowSec()
	return m.saveOverrides(ov)
}

// Pause pauses new grants on pool without killing already-running holders.
func (m *Manager) Pause(pool, reason string) error {
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return err
	}
	defer lk.Release()
	pools, _, _, _, err := m.EffectiveConfig()
	if err != nil {
		return err
	}
	if _, ok := pools[pool]; !ok {
		return fmt.Errorf("%w: unknown pool %q", exit.Usage, pool)
	}
	ov, err := m.loadOverrides()
	if err != nil {
		return err
	}
	if ov.Paused == nil {
		ov.Paused = map[string]string{}
	}
	if strings.TrimSpace(reason) == "" {
		reason = "watchdog throttle"
	}
	ov.Paused[pool] = reason
	ov.UpdatedAt = m.nowSec()
	return m.saveOverrides(ov)
}

// Resume lifts a pause override on pool.
func (m *Manager) Resume(pool string) error {
	lk, err := acquireFileLock(m.lockPath(), defaultLockTimeout)
	if err != nil {
		return err
	}
	defer lk.Release()
	ov, err := m.loadOverrides()
	if err != nil {
		return err
	}
	delete(ov.Paused, pool)
	ov.UpdatedAt = m.nowSec()
	return m.saveOverrides(ov)
}

// RunOpts configures `apex lease run`.
type RunOpts struct {
	Pool              string
	Owner             string
	TTLSec            int
	WaitTimeout       time.Duration
	MaxRuntimeSec     int
	EnforceMaxRuntime bool
	Priority          string
	Dir               string
	Cmd               []string
	Stdout            io.Writer
	Stderr            io.Writer
	Stdin             io.Reader
}

// Run acquires a lease, spawns the command with adaptive TTL-extending heartbeats, scratch env injection, JobObject
// attachment, optional hard max-runtime termination, and guaranteed release on exit. Returns the child exit code.
func (m *Manager) Run(opts RunOpts) (int, error) {
	if len(opts.Cmd) == 0 {
		return 64, fmt.Errorf("%w: lease run requires a command after --", exit.Usage)
	}
	lease, err := m.Acquire(AcquireOpts{
		Pool:        opts.Pool,
		Owner:       opts.Owner,
		TTLSec:      opts.TTLSec,
		PID:         os.Getpid(),
		Cmd:         strings.Join(opts.Cmd, " "),
		Managed:     true,
		WaitTimeout: opts.WaitTimeout,
	})
	if err != nil {
		return 2, err
	}
	defer func() {
		_, _ = m.Release(lease.ID)
	}()

	ttlSec := math.Max(1.0, lease.ExpiresAt-lease.AcquiredAt)
	beatInterval := time.Duration(math.Min(10.0, math.Max(0.5, ttlSec/3.0)) * float64(time.Second))
	stopBeat := make(chan struct{})
	beatDone := make(chan struct{})
	var errOut io.Writer = os.Stderr
	childStderr := opts.Stderr
	if opts.Stderr != nil {
		if _, isFile := opts.Stderr.(*os.File); isFile {
			errOut = opts.Stderr
		} else {
			sw := &syncWriter{w: opts.Stderr}
			errOut = sw
			childStderr = sw
		}
	}
	go func() {
		defer close(beatDone)
		ticker := time.NewTicker(beatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopBeat:
				return
			case <-ticker.C:
				ok, hErr := m.Heartbeat(lease.ID, ttlSec)
				if hErr != nil {
					fmt.Fprintf(errOut, "apex lease: heartbeat failed, retrying: %v\n", hErr)
					continue
				}
				if !ok {
					fmt.Fprintf(errOut, "apex lease: lost lease %s\n", lease.ID)
					return
				}
			}
		}
	}()
	defer func() {
		close(stopBeat)
		<-beatDone
	}()

	pools, _, cfgPriority, enforceDefault, err := m.EffectiveConfig()
	if err != nil {
		return 2, err
	}
	priority := strings.TrimSpace(opts.Priority)
	if priority == "" {
		priority = cfgPriority
	}
	poolMaxRuntime := pools[opts.Pool].MaxRuntimeSec
	enforce := opts.MaxRuntimeSec > 0 || opts.EnforceMaxRuntime || enforceDefault
	maxRuntime := opts.MaxRuntimeSec
	if maxRuntime <= 0 {
		maxRuntime = poolMaxRuntime
	}

	cmd := exec.Command(opts.Cmd[0], opts.Cmd[1:]...)
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	cmd.Env = m.buildChildEnv(os.Environ())
	cmd.Stdin = opts.Stdin
	cmd.Stdout = opts.Stdout
	cmd.Stderr = childStderr
	configureChildCommand(cmd, priority)

	if err := cmd.Start(); err != nil {
		return 1, err
	}
	detachJob := attachProcessTree(cmd.Process.Pid)
	defer detachJob()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	if maxRuntime > 0 {
		timer := time.NewTimer(time.Duration(maxRuntime) * time.Second)
		defer timer.Stop()
		select {
		case waitErr = <-waitCh:
		case <-timer.C:
			if enforce {
				fmt.Fprintf(errOut, "apex lease: %s exceeded max-runtime (%ds); terminating pid=%d\n", lease.ID, maxRuntime, cmd.Process.Pid)
				killProcessTree(cmd.Process.Pid)
				select {
				case <-waitCh:
				case <-time.After(10 * time.Second):
				}
				m.recordHistory(lease.ID, opts.Pool, opts.Owner, fmt.Sprintf("overrun_killed(%ds)", maxRuntime))
				return 124, nil
			}
			fmt.Fprintf(errOut, "apex lease: WARNING %s exceeded pool max_runtime (%ds) [log-only mode]\n", lease.ID, maxRuntime)
			m.recordHistory(lease.ID, opts.Pool, opts.Owner, fmt.Sprintf("overrun_logged(%ds)", maxRuntime))
			waitErr = <-waitCh
		}
	} else {
		waitErr = <-waitCh
	}

	if waitErr == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		return ee.ExitCode(), nil
	}
	return 1, waitErr
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (m *Manager) buildChildEnv(base []string) []string {
	scratchRoot := strings.TrimSpace(os.Getenv("APEX_SCRATCH_DIR"))
	if scratchRoot == "" && m.MachineConfig != nil {
		scratchRoot = strings.TrimSpace(m.MachineConfig.ScratchDir)
	}
	if scratchRoot == "" {
		return base
	}
	info, err := os.Stat(scratchRoot)
	if err != nil || !info.IsDir() {
		return base
	}
	overrides := map[string]string{
		"TMP":  filepath.Join(scratchRoot, "tmp"),
		"TEMP": filepath.Join(scratchRoot, "tmp"),
	}
	if m.MachineConfig != nil {
		for k, rel := range m.MachineConfig.ScratchEnv {
			if filepath.IsAbs(rel) {
				overrides[k] = filepath.Clean(rel)
			} else {
				overrides[k] = filepath.Join(scratchRoot, filepath.FromSlash(rel))
			}
		}
		// UV_CACHE_DIR is strictly opt-in because uv hardlinks .venv files only when cache and worktree share a volume.
		if m.MachineConfig.EnableUVCacheScratch {
			if _, already := overrides["UV_CACHE_DIR"]; !already {
				overrides["UV_CACHE_DIR"] = filepath.Join(scratchRoot, "uv-cache")
			}
		}
	}
	for _, dir := range overrides {
		_ = os.MkdirAll(dir, 0o755)
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		skip := false
		for ok := range overrides {
			if strings.EqualFold(k, ok) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func (m *Manager) recordHistory(id, pool, owner, event string) {
	lk, err := acquireFileLock(m.lockPath(), heartbeatLockTimeout)
	if err != nil {
		return
	}
	defer lk.Release()
	st, err := m.loadState()
	if err != nil {
		return
	}
	st.History = append(st.History, HistoryEvent{ID: id, Pool: pool, Owner: owner, Event: event, At: m.nowSec()})
	_ = m.saveState(&st)
}

func (m *Manager) dropWaiterSafely(ticketID string) {
	lk, err := acquireFileLock(m.lockPath(), heartbeatLockTimeout)
	if err != nil {
		return
	}
	defer lk.Release()
	st, err := m.loadState()
	if err != nil {
		return
	}
	if removeWaiter(&st, ticketID) {
		_ = m.saveState(&st)
	}
}

func (m *Manager) grantLease(st *State, pconf config.LeasePoolConfig, opts AcquireOpts, pidStart int64, now float64, ticketID string) (Lease, error) {
	removeWaiter(st, ticketID)
	ttl := opts.TTLSec
	if ttl <= 0 {
		ttl = pconf.DefaultTTLSec
	}
	if ttl <= 0 {
		ttl = 300
	}
	cmdStr := opts.Cmd
	if len(cmdStr) > 240 {
		cmdStr = cmdStr[:240]
	}
	l := Lease{
		ID:           fmt.Sprintf("%s-%s-%s", opts.Pool, opts.Owner, randHex(4)),
		Pool:         opts.Pool,
		Owner:        opts.Owner,
		PID:          opts.PID,
		PIDStartTime: pidStart,
		Managed:      opts.Managed,
		Cmd:          cmdStr,
		AcquiredAt:   now,
		HeartbeatAt:  now,
		ExpiresAt:    now + float64(ttl),
	}
	st.Leases = append(st.Leases, l)
	st.History = append(st.History, HistoryEvent{ID: l.ID, Pool: l.Pool, Owner: l.Owner, Event: "acquired", At: now})
	if err := m.saveState(st); err != nil {
		return Lease{}, err
	}
	return l, nil
}

func (m *Manager) reapLeases(st *State, now float64) []Lease {
	kept := make([]Lease, 0, len(st.Leases))
	var reaped []Lease
	for _, l := range st.Leases {
		reason := ""
		switch {
		case l.ExpiresAt <= now:
			reason = "ttl_expired"
		case l.Managed && (now-l.HeartbeatAt) > heartbeatStaleSec:
			reason = "heartbeat_stale"
		case l.PID > 0 && !m.AliveCheck(l.PID, l.PIDStartTime):
			reason = "pid_dead"
		}
		if reason != "" {
			reaped = append(reaped, l)
			st.History = append(st.History, HistoryEvent{
				ID: l.ID, Pool: l.Pool, Owner: l.Owner, Event: "reaped:" + reason, At: now,
			})
		} else {
			kept = append(kept, l)
		}
	}
	st.Leases = kept
	return reaped
}

func (m *Manager) reapWaiters(st *State) bool {
	kept := make([]Waiter, 0, len(st.Waiters))
	for _, w := range st.Waiters {
		if w.PID > 0 && m.AliveCheck(w.PID, w.PIDStartTime) {
			kept = append(kept, w)
		}
	}
	changed := len(kept) != len(st.Waiters)
	if changed {
		st.Waiters = kept
	}
	return changed
}

func canGrantUnderLock(st *State, pconf config.LeasePoolConfig, pool, ticketID string, availRAM float64, gpu *GPUStats) (bool, string) {
	var active []Lease
	for _, l := range st.Leases {
		if l.Pool == pool {
			active = append(active, l)
		}
	}
	freeSlots := pconf.Max - len(active)
	if freeSlots <= 0 {
		var holders []string
		for _, l := range active {
			holders = append(holders, fmt.Sprintf("%s(pid=%d)", l.Owner, l.PID))
		}
		return false, fmt.Sprintf("pool %s full (%d/%d: %s)", pool, len(active), pconf.Max, strings.Join(holders, ", "))
	}
	var poolWaiters []Waiter
	for _, w := range st.Waiters {
		if w.Pool == pool {
			poolWaiters = append(poolWaiters, w)
		}
	}
	if len(poolWaiters) > 0 {
		sortWaiters(poolWaiters)
		limit := min(freeSlots, len(poolWaiters))
		inHead := false
		for i := 0; i < limit; i++ {
			if poolWaiters[i].ID == ticketID {
				inHead = true
				break
			}
		}
		if !inHead {
			return false, fmt.Sprintf("waiting in FIFO queue for %s", pool)
		}
	}
	if pconf.MinFreeRAMGB > 0 && availRAM < pconf.MinFreeRAMGB {
		return false, fmt.Sprintf("low free RAM (%.1f GB < %.1f GB)", availRAM, pconf.MinFreeRAMGB)
	}
	if gpu != nil && pconf.MinFreeVRAMMB > 0 && gpu.VRAMFreeMB < pconf.MinFreeVRAMMB {
		return false, fmt.Sprintf("low free VRAM (%d MiB < %d MiB)", gpu.VRAMFreeMB, pconf.MinFreeVRAMMB)
	}
	return true, ""
}

func sortWaiters(ws []Waiter) {
	sort.Slice(ws, func(i, j int) bool {
		if ws[i].CreatedAt != ws[j].CreatedAt {
			return ws[i].CreatedAt < ws[j].CreatedAt
		}
		return ws[i].ID < ws[j].ID
	})
}

func poolWaiterRank(st *State, pool, ticketID string) int {
	var pw []Waiter
	for _, w := range st.Waiters {
		if w.Pool == pool {
			pw = append(pw, w)
		}
	}
	sortWaiters(pw)
	for i, w := range pw {
		if w.ID == ticketID {
			return i
		}
	}
	return -1
}

func ensureWaiter(st *State, ticketID, pool string, pid int, pidStart int64, owner string, now float64) bool {
	for _, w := range st.Waiters {
		if w.ID == ticketID {
			return false
		}
	}
	st.Waiters = append(st.Waiters, Waiter{
		ID: ticketID, Pool: pool, PID: pid, PIDStartTime: pidStart, Owner: owner, CreatedAt: now,
	})
	return true
}

func removeWaiter(st *State, ticketID string) bool {
	kept := make([]Waiter, 0, len(st.Waiters))
	for _, w := range st.Waiters {
		if w.ID != ticketID {
			kept = append(kept, w)
		}
	}
	if len(kept) != len(st.Waiters) {
		st.Waiters = kept
		return true
	}
	return false
}

// loadState retries transient read/parse errors 5x50ms and fails closed — never treating an unreadable file as empty.
func (m *Manager) loadState() (State, error) {
	p := m.statePath()
	var lastErr error
	for attempt := range 5 {
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			return State{Leases: []Lease{}, Waiters: []Waiter{}, History: []HistoryEvent{}}, nil
		}
		if err == nil {
			var st State
			if uErr := json.Unmarshal(data, &st); uErr == nil {
				st.Leases = nonNilLeases(st.Leases)
				st.Waiters = nonNilWaiters(st.Waiters)
				st.History = nonNilHistory(st.History)
				return st, nil
			} else {
				lastErr = uErr
			}
		} else {
			lastErr = err
		}
		if attempt < 4 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return State{}, fmt.Errorf("%w: failed to read lease state %s after retries: %v", exit.Corrupt, p, lastErr)
}

func (m *Manager) saveState(st *State) error {
	if len(st.History) > maxHistoryEntries {
		st.History = st.History[len(st.History)-maxHistoryEntries:]
	}
	st.Leases = nonNilLeases(st.Leases)
	st.Waiters = nonNilWaiters(st.Waiters)
	st.History = nonNilHistory(st.History)
	return atomicWriteJSON(m.statePath(), st)
}

func (m *Manager) loadOverrides() (Overrides, error) {
	p := m.overridesPath()
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Overrides{}, nil
	}
	if err != nil {
		return Overrides{}, err
	}
	var ov Overrides
	if err := json.Unmarshal(data, &ov); err != nil {
		return Overrides{}, fmt.Errorf("%w: invalid lease overrides %s: %v", exit.Corrupt, p, err)
	}
	return ov, nil
}

func (m *Manager) saveOverrides(ov Overrides) error {
	return atomicWriteJSON(m.overridesPath(), ov)
}

func (m *Manager) cleanStaleTmpFiles() int {
	ents, err := os.ReadDir(m.Dir)
	if err != nil {
		return 0
	}
	cutoff := m.Now().Add(-staleTmpAge)
	removed := 0
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		if !strings.HasPrefix(e.Name(), "leases.json.") && !strings.HasPrefix(e.Name(), "lease-overrides.json.") {
			continue
		}
		p := filepath.Join(m.Dir, e.Name())
		info, err := os.Lstat(p)
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if os.Remove(p) == nil {
			removed++
		}
	}
	return removed
}

// atomicWriteJSON writes to a unique temp file and retries os.Rename on Windows Defender sharing violations.
func atomicWriteJSON(target string, v any) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.%d.%s.tmp", target, os.Getpid(), randHex(4))
	removed := false
	defer func() {
		if !removed {
			_ = os.Remove(tmp)
		}
	}()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	var lastErr error
	for attempt := range 8 {
		err := os.Rename(tmp, target)
		if err == nil {
			removed = true
			return nil
		}
		lastErr = err
		if !isTransientRenameErr(err) || attempt == 7 {
			break
		}
		time.Sleep(time.Duration(25+mrand.IntN(25)) * time.Millisecond)
	}
	return lastErr
}

func probeNvidiaGPU() *GPUStats {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=memory.free,memory.used,memory.total,utilization.gpu,temperature.gpu",
		"--format=csv,noheader,nounits")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return nil
	}
	parts := strings.Split(lines[0], ",")
	if len(parts) < 5 {
		return nil
	}
	nums := make([]int, 5)
	for i := range 5 {
		f, err := strconv.ParseFloat(strings.TrimSpace(parts[i]), 64)
		if err != nil {
			return nil
		}
		nums[i] = int(math.Round(f))
	}
	return &GPUStats{
		VRAMFreeMB:  nums[0],
		VRAMUsedMB:  nums[1],
		VRAMTotalMB: nums[2],
		UtilPct:     nums[3],
		TempC:       nums[4],
	}
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sortedPoolNames(m map[string]config.LeasePoolConfig) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonNilLeases(in []Lease) []Lease {
	if in == nil {
		return []Lease{}
	}
	return in
}

func nonNilWaiters(in []Waiter) []Waiter {
	if in == nil {
		return []Waiter{}
	}
	return in
}

func nonNilHistory(in []HistoryEvent) []HistoryEvent {
	if in == nil {
		return []HistoryEvent{}
	}
	return in
}
