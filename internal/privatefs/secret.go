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
	if !filepath.IsAbs(dir) {
		return nil, errProtect
	}
	var secret *SecretFile
	err := withSecretDir(dir, func(root *secretDir) error {
		created, f, err := createSecretAt(root)
		if err != nil {
			return errProtect
		}
		secret = created
		if f != secret.lock {
			defer f.Close()
		}
		if _, err := f.Write(data); err != nil || f.Sync() != nil {
			return errProtect
		}
		return nil
	})
	return secret, safeError(err)
}

// SweepSecrets repairs legacy permissions immediately. Only legacy files
// have no owner lock. Apply the migration cutoff exclusively to those files.
func SweepSecrets(dir string, now time.Time, otherProcess func() bool) error {
	if !filepath.IsAbs(dir) {
		return errProtect
	}
	return safeError(withSecretDir(dir, func(root *secretDir) error {
		names, err := root.Readdirnames(-1)
		result := safeError(err)
		if sweepCompanions(root, names) != nil {
			result = errProtect
		}
		for _, name := range names {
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
	}))
}
