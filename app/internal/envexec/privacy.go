package envexec

import (
	"crypto/rand"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"apex/internal/privatefs"
)

var errCredentialPrivacy = errors.New("envexec: cannot secure temporary credentials")

func createTempEnvDir(stateDir string) (string, error) {
	parent := filepath.Clean(os.TempDir())
	if stateDir != "" {
		parent = filepath.Join(stateDir, tmpEnvDirName)
		if !ensurePrivateDir(parent) {
			return "", errCredentialPrivacy
		}
	}
	dir := filepath.Join(parent, envDirPrefix()+rand.Text())
	if !ensurePrivateDir(dir) {
		return "", errCredentialPrivacy
	}
	return dir, nil
}

func envDirPrefix() string {
	return "apex-env-" + strconv.Itoa(os.Getpid()) + "-"
}

// Use only the verified, exclusively created handle, including for chmod.
func writeCredential(dir, pattern, data string, executable bool) (string, error) {
	f, err := privatefs.CreatePrivateTemp(dir, pattern)
	if err != nil {
		return "", errCredentialPrivacy
	}
	if runtime.GOOS != "windows" {
		mode := os.FileMode(0600)
		if executable {
			mode = 0700
		}
		err = f.Chmod(mode)
	}
	if err == nil {
		_, err = f.WriteString(data)
	}
	if f.Close() != nil || err != nil {
		return "", errCredentialPrivacy
	}
	return f.Name(), nil
}

// Repair even active and unrecognised entries. Only sweep flat credential
// directories, never arbitrary subtrees or loose files in the state folder.
func SweepStaleTempDir(stateDir string) {
	sweepStaleTempDir(stateDir, privatefs.ProtectTree)
}

func sweepStaleTempDir(stateDir string, protectTree func(string, func(string) privatefs.Mode) error) {
	if stateDir == "" {
		return
	}
	root := filepath.Join(stateDir, tmpEnvDirName)
	if err := protectTree(root, nil); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print("envexec: could not secure all temporary credential files")
	}
	withEnvDir(root, false, func(dir *os.File) {
		names, _ := dir.Readdirnames(-1)
		for _, name := range names {
			cleanEnvDir(filepath.Join(root, name), true)
		}
	})
}

func staleEnvDir(name string, modified time.Time) bool {
	tail, labeled := strings.CutPrefix(name, "apex-env-")
	if !labeled {
		// Older versions did not record an owning PID.
		return time.Since(modified) > 24*time.Hour
	}
	id, nonce, ok := strings.Cut(tail, "-")
	pid, err := strconv.ParseUint(id, 10, 31)
	return ok && nonce != "" && err == nil && pid > 0 && processGone(int(pid))
}

// ZeroAndRemoveAll is for the owner releasing its own ephemeral directory.
func ZeroAndRemoveAll(dir string) {
	parent := filepath.Dir(dir)
	if filepath.Base(parent) != tmpEnvDirName && parent != filepath.Clean(os.TempDir()) {
		return
	}
	if strings.HasPrefix(filepath.Base(dir), envDirPrefix()) {
		cleanEnvDir(dir, false)
	}
}

func cleanEnvDir(path string, sweep bool) {
	withEnvDir(path, true, func(dir *os.File) {
		info, err := dir.Stat()
		if err != nil || (sweep && !staleEnvDir(filepath.Base(path), info.ModTime())) {
			return
		}
		names, err := dir.Readdirnames(-1)
		if err != nil {
			return
		}
		for _, name := range names {
			wipeEnvFile(dir, name)
		}
		removeEnvEntry(dir)
	})
}

func zeroEnvFile(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	var zeros [zeroChunkSizeBytes]byte
	for left := info.Size(); left > 0; {
		n, err := f.Write(zeros[:min(left, int64(len(zeros)))])
		if err != nil || n == 0 {
			return false
		}
		left -= int64(n)
	}
	return f.Sync() == nil
}
