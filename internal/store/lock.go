package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
)

// LockPath returns an OS-temp lockfile path scoped to canonicalized dir and name so transient lock files never
// pollute tracked repositories or synced state directories.
func LockPath(dir, name string) string {
	canon := dir
	if abs, err := filepath.Abs(dir); err == nil {
		canon = abs
	}
	if resolved, err := filepath.EvalSymlinks(canon); err == nil {
		canon = resolved
	}
	sum := sha256.Sum256([]byte(filepath.Clean(canon)))
	key := hex.EncodeToString(sum[:16])
	return filepath.Join(os.TempDir(), "apex-locks", key, name+".lock")
}
