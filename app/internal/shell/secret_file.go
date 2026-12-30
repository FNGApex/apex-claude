package shell

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"apex/internal/privatefs"
)

var errSecretProtection = errors.New("parity: cannot securely create secret file")
var errSecretRemoval = errors.New("parity: could not remove expired secret file")

type secretDelivery struct {
	thread  string
	file    *privatefs.SecretFile
	timer   *time.Timer
	expired bool
	retry   time.Duration
}

func (s *ParityService) secretDir() string {
	return filepath.Join(s.stateDir, ephemeralSecretsDirName)
}

func (s *ParityService) sweepSecrets() {
	if err := privatefs.SweepSecrets(s.secretDir(), time.Now(), sync.OnceValue(otherApexProcess)); err != nil {
		log.Print("parity: some secret files could not be secured or removed, or are still in use")
	}
}

// Legacy files have no process marker. Conservatively count all matching
// processes, including canary builds and instances using a different root.
// A renamed legacy executable may be unrecognizable. Only future-dated
// legacy files use this heuristic. Current files always require an OS lock.
func apexProcess(name string, pid int) bool {
	if pid == os.Getpid() {
		return false
	}
	name = strings.ToLower(filepath.Base(name))
	return strings.HasPrefix(name, "apexcode") || strings.HasPrefix(name, "apex-swarmd") || strings.EqualFold(name, filepath.Base(os.Args[0]))
}

func (s *ParityService) deliverSecretLocked(thread, value string) (SecretDeliveryResult, error) {
	data := []byte(value)
	defer clear(data)
	file, err := privatefs.CreateSecret(s.secretDir(), data)
	if file != nil {
		entry := &secretDelivery{thread: thread, file: file}
		s.ephemeralFiles[file.Path()] = entry
		if err != nil {
			s.removeSecretLocked(file.Path())
		} else {
			s.scheduleRemovalLocked(entry, s.secretTTL)
		}
	}
	if err != nil {
		return SecretDeliveryResult{}, errSecretProtection
	}
	return SecretDeliveryResult{Approved: true, Delivery: SecretDeliveryFile, FilePath: file.Path()}, nil
}

func (s *ParityService) scheduleRemovalLocked(entry *secretDelivery, delay time.Duration) {
	entry.timer = time.AfterFunc(delay, func() {
		s.secretMu.Lock()
		defer s.secretMu.Unlock()
		path := entry.file.Path()
		if s.ephemeralFiles[path] == entry {
			s.removeSecretLocked(path)
		}
	})
}

// CleanupSecretFile refuses any path not issued by this service.
func (s *ParityService) CleanupSecretFile(path string) error {
	if s == nil {
		return errParityClosed
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	return s.removeSecretLocked(path)
}

func (s *ParityService) removeSecretLocked(path string) error {
	entry := s.ephemeralFiles[path]
	if entry == nil {
		return errSecretOutsideBounds
	}
	entry.expired = true
	if entry.timer != nil {
		entry.timer.Stop()
	}
	if err := entry.file.Remove(); err != nil {
		if err == privatefs.ErrSecretReplaced {
			delete(s.ephemeralFiles, path)
			log.Print(errSecretRemoval)
			return errSecretRemoval
		}
		// A Windows reader may temporarily deny delete sharing. Keep the
		// original file identity for every retry, even after session shutdown.
		if entry.retry == 0 {
			log.Print(errSecretRemoval)
			entry.retry = 100 * time.Millisecond
		} else {
			entry.retry = min(2*entry.retry, time.Minute)
		}
		s.scheduleRemovalLocked(entry, entry.retry)
		return errSecretRemoval
	}
	delete(s.ephemeralFiles, path)
	return nil
}

func (s *ParityService) stopSecrets() {
	s.endSecrets("", true, nil)
}

// endSecrets orders token invalidation/replacement, prompt cancellation and
// file removal with queue admission. Broker methods do not call the backend
// with the broker mutex held. Emit outside both locks.
func (s *ParityService) endSecrets(thread string, all bool, changeToken func() error) error {
	s.secretMu.Lock()
	if changeToken != nil {
		if err := changeToken(); err != nil {
			s.secretMu.Unlock()
			return err
		}
	}
	if all {
		s.secretsStopped = true
	}
	changed := false
	for id, p := range s.pendingSecrets {
		if all || p.req.ThreadID == thread {
			delete(s.pendingSecrets, id)
			p.err = errParityClosed
			close(p.done)
			changed = true
		}
	}
	for path, entry := range s.ephemeralFiles {
		if all || entry.thread == thread {
			s.removeSecretLocked(path)
		}
	}
	var snapshot []SecretRequest
	if changed {
		snapshot = s.listPendingSecretsLocked()
	}
	s.secretMu.Unlock()
	if changed {
		s.emit(EventSecretRequestChanged, snapshot)
	}
	return nil
}
