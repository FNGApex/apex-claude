package swarm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"apex/internal/exit"
	"apex/internal/store"
)

const (
	fileLockJSON = "lock.json"

	// swarmFileLockName guards swarm.json and lock.json against concurrent Store instances and processes. It is not
	// reentrant: code holding it must write swarm.json with writeSwarmMetaHeld, never writeJSONAtomic.
	swarmFileLockName    = "swarm-meta"
	swarmFileLockTimeout = 10 * time.Second

	lockFileAttempts   = 8
	lockFileRetryDelay = 15 * time.Millisecond
)

// ErrSwarmLocked reports that a swarm's exclusive attachment lock is not held by the caller.
var ErrSwarmLocked = errors.New("swarm is locked")

// LockedError is the ErrSwarmLocked detail. Current is the live lock that blocked the caller, or the zero value when
// the caller's own lock has expired or been released. A host redacts Current.LockID, so ClientID tells the two apart.
type LockedError struct {
	Current SwarmLock
}

func (e *LockedError) Error() string {
	if e.Current.ClientID == "" {
		return ErrSwarmLocked.Error() + ": the presented lock has expired or been released"
	}
	holder := e.Current.ClientID
	if e.Current.ClientLabel != "" {
		holder = fmt.Sprintf("%s (%s)", e.Current.ClientLabel, e.Current.ClientID)
	}
	return fmt.Sprintf("%v: %q is held by %s until %s", ErrSwarmLocked, e.Current.SwarmID, holder, e.Current.ExpiresAt)
}

// Unwrap exposes ErrSwarmLocked, and exit.Transition so the CLI reports a refused transition.
func (e *LockedError) Unwrap() []error {
	return []error{ErrSwarmLocked, exit.Transition}
}

func lockSwarmFiles(dir string) (*store.FileLock, error) {
	return store.Lock(store.LockPath(dir, swarmFileLockName), swarmFileLockTimeout)
}

// withSwarmFileLock runs fn while holding the swarm file lock of an active swarm.
func (s *Store) withSwarmFileLock(swarmID string, fn func(dir string) error) error {
	dir, err := s.requireSwarmDir(swarmID)
	if err != nil {
		return err
	}
	fl, err := lockSwarmFiles(dir)
	if err != nil {
		return err
	}
	defer fl.Release()
	// Another process may have archived the swarm while this one waited.
	if _, err := s.requireSwarmDir(swarmID); err != nil {
		return err
	}
	return fn(dir)
}

// retryFileOp retries op briefly: on Windows, opening or removing a file fails while another process replaces or reads
// it. A missing file is an answer, not a failure to retry.
func retryFileOp(op func() error) error {
	var err error
	for attempt := range lockFileAttempts {
		if attempt > 0 {
			time.Sleep(lockFileRetryDelay)
		}
		if err = op(); err == nil || errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return err
}

func readFileRetry(path string) ([]byte, error) {
	var data []byte
	err := retryFileOp(func() (err error) {
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

// readLockFile returns the persisted lock and its expiry, or nil when there is none. The lock may have expired.
func readLockFile(dir string) (*SwarmLock, time.Time, error) {
	data, err := readFileRetry(filepath.Join(dir, fileLockJSON))
	if errors.Is(err, os.ErrNotExist) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	var l SwarmLock
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: %s: %v", exit.Corrupt, fileLockJSON, err)
	}
	expires, err := time.Parse(time.RFC3339Nano, l.ExpiresAt)
	if err != nil || l.LockID == "" || l.ClientID == "" {
		return nil, time.Time{}, fmt.Errorf("%w: %s: incomplete lock", exit.Corrupt, fileLockJSON)
	}
	return &l, expires, nil
}

func writeLockFile(dir string, l SwarmLock) error {
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	// A lock ID authorizes mutations, so it must never be readable by others.
	return WriteFileAtomic(filepath.Join(dir, fileLockJSON), append(data, '\n'))
}

// WriteFileAtomic replaces path with data: it syncs a private (0600) temporary file and renames it into place, retrying
// the rename while another process briefly holds path open on Windows.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return retryFileOp(func() error { return os.Rename(tmp.Name(), path) })
}

// Redacted returns a copy without the lock ID, which authorizes mutations. Only the holder's own acquire and heartbeat
// responses may carry the ID. A nil lock stays nil.
func (l *SwarmLock) Redacted() *SwarmLock {
	if l == nil {
		return nil
	}
	out := *l
	out.LockID = ""
	return &out
}

// activeLock returns the unexpired lock in dir, or nil.
func (s *Store) activeLock(dir string) (*SwarmLock, error) {
	l, expires, err := readLockFile(dir)
	if err != nil || l == nil || !s.now().Before(expires) {
		return nil, err
	}
	return l, nil
}

func clampLockTTL(ttlSec int) int {
	if ttlSec <= 0 {
		return DefaultLockTTLSeconds
	}
	return min(max(ttlSec, MinLockTTLSeconds), MaxLockTTLSeconds)
}

func (l *SwarmLock) renew(now time.Time, ttlSec int) {
	now = now.UTC()
	l.TTLSeconds = clampLockTTL(ttlSec)
	l.HeartbeatAt = now.Format(time.RFC3339Nano)
	l.ExpiresAt = now.Add(time.Duration(l.TTLSeconds) * time.Second).Format(time.RFC3339Nano)
}

func (l *SwarmLock) matches(lockID, clientID string) bool {
	return l.LockID == lockID && (clientID == "" || l.ClientID == clientID)
}

// GetLock returns the swarm's active lock, or nil when it is unlocked, expired, or archived.
func (s *Store) GetLock(swarmID string) (*SwarmLock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir, archived, err := s.requireAnySwarmDir(swarmID)
	if err != nil || archived {
		return nil, err
	}
	return s.activeLock(dir)
}

// AcquireLock takes the exclusive attachment lock for clientID, or returns a *LockedError while any lease is live, even
// clientID's own: client ids are public, so one must not yield the lock id or extend the lease. With force a live lock
// is taken over. Every grant has a new lock id and a higher fencing token, so ids from earlier leases stop matching.
func (s *Store) AcquireLock(swarmID, clientID, clientLabel, sessionID string, ttlSec int, force bool) (SwarmLock, error) {
	return s.AcquireLockWithID(swarmID, "", clientID, clientLabel, sessionID, ttlSec, force)
}

// AcquireLockWithID is AcquireLock for a caller that may already hold the lease: when lockID and clientID both match the
// live lock and force is false, it renews that lease, keeping its lock id and fencing token.
func (s *Store) AcquireLockWithID(swarmID, lockID, clientID, clientLabel, sessionID string, ttlSec int, force bool) (SwarmLock, error) {
	lockID = strings.TrimSpace(lockID)
	clientID = strings.TrimSpace(clientID)
	clientLabel = strings.TrimSpace(clientLabel)
	sessionID = strings.TrimSpace(sessionID)
	if clientID == "" {
		return SwarmLock{}, fmt.Errorf("%w: lock client id is required", exit.Usage)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var out SwarmLock
	err := s.withSwarmFileLock(swarmID, func(dir string) error {
		meta, err := readSwarmMeta(dir)
		if err != nil {
			return err
		}
		if !meta.Live {
			return fmt.Errorf("%w: swarm %q is not live", exit.Transition, swarmID)
		}
		prev, expires, err := readLockFile(dir)
		if err != nil && !(force && errors.Is(err, exit.Corrupt)) {
			return err
		}
		now := s.now()

		if prev != nil && now.Before(expires) && !force {
			if prev.LockID != lockID || prev.ClientID != clientID {
				return &LockedError{Current: *prev}
			}
			if clientLabel != "" {
				prev.ClientLabel = clientLabel
			}
			if sessionID != "" {
				prev.SessionID = sessionID
			}
			prev.renew(now, ttlSec)
			out = *prev
			return writeLockFile(dir, out)
		}

		token := meta.LastFencingToken
		if prev != nil {
			// Covers a swarm.json rewritten by an older apex build that drops the fencing field.
			token = max(token, prev.FencingToken)
		}
		// Persist the token before the lock that carries it: a crash in between skips a token but never reuses one.
		meta.LastFencingToken = token + 1
		if err := writeSwarmMetaHeld(dir, meta); err != nil {
			return err
		}
		out = SwarmLock{
			LockID:       "lock-" + randHex(16),
			SwarmID:      meta.SwarmID,
			ClientID:     clientID,
			ClientLabel:  clientLabel,
			SessionID:    sessionID,
			AcquiredAt:   now.UTC().Format(time.RFC3339Nano),
			FencingToken: meta.LastFencingToken,
		}
		out.renew(now, ttlSec)
		return writeLockFile(dir, out)
	})
	if err != nil {
		return SwarmLock{}, err
	}
	return out, nil
}

// HeartbeatLock extends the active lock when lockID, and clientID if given, match it. A ttlSec of zero or less keeps
// the lease's current TTL. An expired lock cannot be revived; the caller must acquire again.
func (s *Store) HeartbeatLock(swarmID, lockID, clientID string, ttlSec int) (SwarmLock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out SwarmLock
	err := s.withSwarmFileLock(swarmID, func(dir string) error {
		cur, err := s.activeLock(dir)
		if err != nil {
			return err
		}
		if cur == nil {
			return &LockedError{}
		}
		if !cur.matches(strings.TrimSpace(lockID), strings.TrimSpace(clientID)) {
			return &LockedError{Current: *cur}
		}
		if ttlSec <= 0 {
			ttlSec = cur.TTLSeconds
		}
		cur.renew(s.now(), ttlSec)
		out = *cur
		return writeLockFile(dir, out)
	})
	if err != nil {
		return SwarmLock{}, err
	}
	return out, nil
}

// ReleaseLock removes the active lock when lockID, and clientID if given, match it, or unconditionally when force is
// set. Releasing an unlocked or expired swarm succeeds.
func (s *Store) ReleaseLock(swarmID, lockID, clientID string, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.withSwarmFileLock(swarmID, func(dir string) error {
		if !force {
			cur, err := s.activeLock(dir)
			if err != nil || cur == nil {
				return err
			}
			if !cur.matches(strings.TrimSpace(lockID), strings.TrimSpace(clientID)) {
				return &LockedError{Current: *cur}
			}
		}
		err := retryFileOp(func() error { return os.Remove(filepath.Join(dir, fileLockJSON)) })
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// ValidateLock reports whether a caller presenting lockID may mutate the swarm: nil when lockID is the active lock, or
// is empty and no lock is active. Otherwise it returns a *LockedError, so a superseded id never works again.
func (s *Store) ValidateLock(swarmID, lockID string) error {
	cur, err := s.GetLock(swarmID)
	if err != nil {
		return err
	}
	return cur.validate(lockID)
}

// validate is ValidateLock for the active lock l, which is nil when there is none.
func (l *SwarmLock) validate(lockID string) error {
	lockID = strings.TrimSpace(lockID)
	switch {
	case l == nil && lockID == "":
		return nil
	case l == nil:
		return &LockedError{}
	case l.LockID != lockID:
		return &LockedError{Current: *l}
	}
	return nil
}
