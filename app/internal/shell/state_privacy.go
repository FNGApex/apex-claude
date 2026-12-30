package shell

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"apex/internal/privatefs"
)

const stateProtectionWarning = "apexcode: could not protect all private state files"

// ProtectStateFiles repairs existing Windows state files before desktop or
// daemon startup. The shared root also contains programs needed by harnesses.
// Leave owners, the root ACL and files in use alone on failure.
func ProtectStateFiles(stateDir string) {
	ProtectStateFilesWithRepairBudget(stateDir, privatefs.NewRepairBudget(context.Background()))
}

// ProtectStateFilesWithRepairBudget shares startup retry waits with later repairs.
func ProtectStateFilesWithRepairBudget(stateDir string, repairs *privatefs.RetryBudget) {
	if runtime.GOOS != "windows" || strings.TrimSpace(stateDir) == "" {
		return
	}
	failed := false
	for _, name := range []string{
		swarmHostsFile, "swarmd.json", "swarmd.token", "vault.enc", "vault.key.dpapi",
		vaultMCPConfigFileName, browserMCPConfigFileName, CanaryHooksManifestFile, "mcp_servers.json",
	} {
		if err := repairs.ProtectFile(filepath.Join(stateDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = true
		}
	}
	if err := repairs.ProtectMatchingFiles(stateDir, legacyStateTemp); err != nil && !errors.Is(err, os.ErrNotExist) {
		failed = true
	}
	if failed {
		log.Print(stateProtectionWarning)
	}
}

// Old os.CreateTemp writers substituted a decimal uint32 for "*". Some
// patterns were shared, so match only those exact shapes in the state root.
var legacyTempPattern = regexp.MustCompile(`^\.(?:(?:swarm|swarmd\.json|swarmd\.token|state)-([0-9]{1,10})\.tmp|(?:vault-tmp|apexcode-skill)-([0-9]{1,10}))$`)

func legacyStateTemp(name string) bool {
	m := legacyTempPattern.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	n := m[1] + m[2]
	_, err := strconv.ParseUint(n, 10, 32)
	return err == nil && (len(n) == 1 || n[0] != '0')
}

// Keep the version and size checks of readVersionedJSON while reading the
// private file through the handle validated by privatefs.
func readPrivateJSON[T any](path string, maxBytes int64, versionOf func(T) int) (T, error) {
	var out T
	data, err := privatefs.ReadFileLimit(path, maxBytes)
	if err != nil {
		return out, err
	}
	if json.Unmarshal(data, &out) != nil || versionOf(out) != stateFileVersion {
		var zero T
		return zero, errors.New("apexcode: invalid private configuration")
	}
	return out, nil
}

func writePrivateJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errors.New("apexcode: cannot encode private state")
	}
	if runtime.GOOS != "windows" && filepath.Base(path) != CanaryHooksManifestFile {
		// Preserve writeAtomicJSON's POSIX directory permissions.
		if err := privatefs.MkdirAll(filepath.Dir(path)); err != nil {
			return err
		}
		info, err := os.Lstat(filepath.Dir(path))
		if err != nil || !info.IsDir() {
			return errors.New("apexcode: cannot secure state directory")
		}
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return errors.New("apexcode: cannot open state directory")
		}
		defer dir.Close()
		pinned, err := dir.Stat()
		if err != nil || !os.SameFile(info, pinned) {
			return errors.New("apexcode: state directory changed")
		}
		_ = dir.Chmod(0700)
	}
	return privatefs.WriteFileAtomic(path, append(data, '\n'))
}
