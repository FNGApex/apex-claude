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
	file   *os.File
	info   os.FileInfo
	parent *os.Root // pinned across delivery on POSIX
}

func (s *SecretFile) Path() string { return s.file.Name() }

var (
	// ErrSecretReplaced is terminal. A retry must never target a replacement.
	ErrSecretReplaced = errors.New("privatefs: secret file identity changed")
	currentSecret     = regexp.MustCompile(`^secret-v2-[A-Z2-7]{26}\.tmp$`)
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
		f, parent, err := createSecretAt(root)
		if err != nil {
			return errProtect
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			if parent != nil {
				parent.Close()
			}
			return errProtect
		}
		secret = &SecretFile{file: f, info: info, parent: parent}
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
		for _, name := range names {
			legacy := legacySecret.MatchString(name)
			if !legacy && !currentSecret.MatchString(name) {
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
