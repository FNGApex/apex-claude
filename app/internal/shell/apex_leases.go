package shell

import (
	"strings"

	"apex/internal/lease"
	"apex/internal/worker"
)

// AuditWorktreesRequest configures a read-only 6-gate worktree audit across a repository.
type AuditWorktreesRequest struct {
	RepoPath          string   `json:"repoPath"`
	WorktreesParents  []string `json:"worktreesParents,omitempty"`
	IntegrationRefs   []string `json:"integrationRefs,omitempty"`
	ProtectedBranches []string `json:"protectedBranches,omitempty"`
	IgnoredAllowlist  []string `json:"ignoredAllowlist,omitempty"`
	StaleHours        float64  `json:"staleHours,omitempty"`
	FullSizes         bool     `json:"fullSizes,omitempty"`
	ActiveBranches    []string `json:"activeBranches,omitempty"`
	ActivePaths       []string `json:"activePaths,omitempty"`
	ActiveThreadsFile string   `json:"activeThreadsFile,omitempty"`
	NoActiveThreadsOK bool     `json:"noActiveThreadsOk,omitempty"`
	Fetch             bool     `json:"fetch,omitempty"`
}

// ReapWorktreesRequest configures a 6-gate worktree reap. Apply defaults to false (dry-run).
type ReapWorktreesRequest struct {
	RepoPath           string   `json:"repoPath"`
	WorktreesParents   []string `json:"worktreesParents,omitempty"`
	IntegrationRefs    []string `json:"integrationRefs,omitempty"`
	ProtectedBranches  []string `json:"protectedBranches,omitempty"`
	IgnoredAllowlist   []string `json:"ignoredAllowlist,omitempty"`
	StaleHours         float64  `json:"staleHours,omitempty"`
	FullSizes          bool     `json:"fullSizes,omitempty"`
	ActiveBranches     []string `json:"activeBranches,omitempty"`
	ActivePaths        []string `json:"activePaths,omitempty"`
	ActiveThreadsFile  string   `json:"activeThreadsFile,omitempty"`
	NoActiveThreadsOK  bool     `json:"noActiveThreadsOk,omitempty"`
	Fetch              bool     `json:"fetch,omitempty"`
	Apply              bool     `json:"apply,omitempty"`
	RemoveEmptyOrphans bool     `json:"removeEmptyOrphans,omitempty"`
}

// LeaseReapResult reports the counts returned by (*lease.Manager).Reap.
type LeaseReapResult struct {
	Reaped     int `json:"reaped"`
	RemovedTmp int `json:"removedTmp"`
}

func (s *ApexService) gitRepo(repoPath string) (apexRepo, error) {
	r, err := s.resolve(repoPath)
	if err != nil {
		return r, err
	}
	if !r.isGit {
		return r, apexErr(CodeNotGit, "%s is not inside a git repository", r.dir)
	}
	return r, nil
}

func (s *ApexService) leaseManager(repoPath string) (*lease.Manager, error) {
	root := ""
	if strings.TrimSpace(repoPath) != "" {
		r, err := s.resolve(repoPath)
		if err != nil {
			return nil, err
		}
		root = r.root
	}
	m, err := lease.Open(root)
	if err != nil {
		return nil, coded(err)
	}
	return m, nil
}

// AuditWorktrees evaluates all 6 fail-closed safety gates across every registered worktree of the repository.
func (s *ApexService) AuditWorktrees(req AuditWorktreesRequest) (worker.AuditReport, error) {
	r, err := s.gitRepo(req.RepoPath)
	if err != nil {
		return worker.AuditReport{}, err
	}
	opts := worker.AuditOptions{
		CurrentDir:        r.dir,
		WorktreesParents:  req.WorktreesParents,
		IntegrationRefs:   req.IntegrationRefs,
		ProtectedBranches: req.ProtectedBranches,
		IgnoredAllowlist:  req.IgnoredAllowlist,
		StaleHours:        req.StaleHours,
		FullSizes:         req.FullSizes,
		ActiveBranches:    req.ActiveBranches,
		ActivePaths:       req.ActivePaths,
		ActiveThreadsFile: req.ActiveThreadsFile,
		NoActiveThreadsOK: req.NoActiveThreadsOK,
		Fetch:             req.Fetch,
	}
	rep, err := worker.AuditWorktrees(r.root, opts)
	if err != nil {
		return worker.AuditReport{}, coded(err)
	}
	if rep == nil {
		return worker.AuditReport{}, nil
	}
	return *rep, nil
}

// ReapWorktrees runs a 6-gate worktree reap, defaulting to dry-run (Apply: false). When Apply is true and at least one
// worktree (or empty orphan) is removed, ScopeWorkers is emitted and the watcher fingerprint is refreshed.
func (s *ApexService) ReapWorktrees(req ReapWorktreesRequest) (worker.ReapResult, error) {
	r, err := s.gitRepo(req.RepoPath)
	if err != nil {
		return worker.ReapResult{}, err
	}
	opts := worker.AuditOptions{
		CurrentDir:         r.dir,
		WorktreesParents:   req.WorktreesParents,
		IntegrationRefs:    req.IntegrationRefs,
		ProtectedBranches:  req.ProtectedBranches,
		IgnoredAllowlist:   req.IgnoredAllowlist,
		StaleHours:         req.StaleHours,
		FullSizes:          req.FullSizes,
		ActiveBranches:     req.ActiveBranches,
		ActivePaths:        req.ActivePaths,
		ActiveThreadsFile:  req.ActiveThreadsFile,
		NoActiveThreadsOK:  req.NoActiveThreadsOK,
		Fetch:              req.Fetch,
		Apply:              req.Apply,
		RemoveEmptyOrphans: req.RemoveEmptyOrphans,
	}
	if !opts.Apply {
		res, err := worker.ReapWorktrees(r.root, opts)
		if err != nil {
			return worker.ReapResult{}, coded(err)
		}
		if res == nil {
			return worker.ReapResult{}, nil
		}
		return *res, nil
	}

	mu := s.lock(r.root)
	mu.Lock()
	res, err := worker.ReapWorktrees(r.root, opts)
	mu.Unlock()
	if res != nil && (len(res.RemovedWorktrees) > 0 || len(res.RemovedEmptyOrphans) > 0) {
		s.watch.refresh(r.root)
		s.emit(r.root, ScopeWorkers)
	}
	if err != nil {
		return worker.ReapResult{}, coded(err)
	}
	if res == nil {
		return worker.ReapResult{}, nil
	}
	return *res, nil
}

// GetLeaseStatus returns the resolved hardware lease pools, active holders, waiters, paused pools, and RAM/VRAM stats.
// An empty repoPath resolves the machine-wide lease manager.
func (s *ApexService) GetLeaseStatus(repoPath string) (lease.StatusReport, error) {
	m, err := s.leaseManager(repoPath)
	if err != nil {
		return lease.StatusReport{}, err
	}
	rep, err := m.Status()
	if err != nil {
		return lease.StatusReport{}, coded(err)
	}
	return rep, nil
}

// ReapLeases cleans dead/expired hardware leases, dead waiters, and stale orphaned *.tmp files.
// An empty repoPath resolves the machine-wide lease manager.
func (s *ApexService) ReapLeases(repoPath string) (LeaseReapResult, error) {
	m, err := s.leaseManager(repoPath)
	if err != nil {
		return LeaseReapResult{}, err
	}
	reaped, removedTmp, err := m.Reap()
	if err != nil {
		return LeaseReapResult{}, coded(err)
	}
	return LeaseReapResult{Reaped: reaped, RemovedTmp: removedTmp}, nil
}

// PauseLeasePool pauses new grants on pool without terminating already-running holders.
func (s *ApexService) PauseLeasePool(repoPath, pool, reason string) error {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return apexErr(CodeUsage, "pool is required")
	}
	m, err := s.leaseManager(repoPath)
	if err != nil {
		return err
	}
	return coded(m.Pause(pool, reason))
}

// ResumeLeasePool lifts a pause override on pool.
func (s *ApexService) ResumeLeasePool(repoPath, pool string) error {
	pool = strings.TrimSpace(pool)
	if pool == "" {
		return apexErr(CodeUsage, "pool is required")
	}
	m, err := s.leaseManager(repoPath)
	if err != nil {
		return err
	}
	return coded(m.Resume(pool))
}
