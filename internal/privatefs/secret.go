package privatefs

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// SecretFile keeps an OS lock for the full delivery lifetime. Losing the
// process releases the lock even if another service shares its state directory.
// Serialize Remove calls and retry failures with the same object.
type SecretFile struct {
	lock   *os.File // delivery lock (the data file itself on POSIX)
	path   string
	info   os.FileInfo
	parent *os.Root // pinned across delivery on POSIX
}

func (s *SecretFile) Path() string { return s.path }

var (
	// ErrSecretReplaced is terminal. A retry must never target a replacement.
	ErrSecretReplaced = errors.New("privatefs: secret file identity changed")
	v2Secret          = regexp.MustCompile(`^secret-v2-[A-Z2-7]{26}\.tmp$`)
	legacySecret      = regexp.MustCompile(`^secret-[0-9]+\.tmp$`)
)

// CreateSecret writes only after verifying the dedicated directory and file.
// On a write failure the returned file, if any, still needs Remove.
func CreateSecret(dir string, data []byte) (*SecretFile, error) {
	return shortBudget().CreateSecret(dir, data)
}

// CreateSecret shares the operation budget across directory and file creation.
// As for the package function, remove any returned file even on error.
func (b *RetryBudget) CreateSecret(dir string, data []byte) (*SecretFile, error) {
	if err := b.err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(dir) {
		return nil, errProtect
	}
	var secret *SecretFile
	err := b.withSecretDir(dir, func(root *secretDir) error {
		created, f, err := b.createSecretAt(root)
		if err != nil {
			return errProtect
		}
		secret = created
		if f != secret.lock {
			defer f.Close()
		}
		if err := b.err(); err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil || f.Sync() != nil {
			return errProtect
		}
		return nil
	})
	return secret, b.safeError(err)
}

// SweepSecrets repairs legacy permissions immediately. Only legacy files
// have no owner lock. Apply the migration cutoff exclusively to those files.
func SweepSecrets(dir string, now time.Time, otherProcess func() bool) error {
	return shortBudget().SweepSecrets(dir, now, otherProcess)
}

// SweepSecrets retries only directory access. Live delivery locks are never waited on.
func (b *RetryBudget) SweepSecrets(dir string, now time.Time, otherProcess func() bool) error {
	if err := b.err(); err != nil {
		return err
	}
	if !filepath.IsAbs(dir) {
		return errProtect
	}
	err := b.withSecretDir(dir, func(root *secretDir) error {
		names, err := root.Readdirnames(-1)
		result := safeError(err)
		if err := b.err(); err != nil {
			return err
		}
		if sweepCompanions(root, names) != nil {
			result = errProtect
		}
		for _, name := range names {
			if err := b.err(); err != nil {
				return err
			}
			legacy := legacySecret.MatchString(name)
			if !legacy && !v2Secret.MatchString(name) {
				continue
			}
			err := sweepSecretAt(root, name, func(info os.FileInfo) bool {
				age := now.Sub(info.ModTime())
				return !legacy || age > 24*time.Hour || (age < 0 && !otherProcess())
			})
			if err != nil && !os.IsNotExist(err) {
				result = errProtect
			}
		}
		return result
	})
	return b.safeError(err)
}
