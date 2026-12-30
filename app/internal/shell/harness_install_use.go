package shell

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"apex/internal/swarm"
)

// The daemon accepts exactly the names written by SetAccountAPIKey.
func (spec harnessSpec) apiKeyEnv(value string) map[string]string {
	env := map[string]string{spec.authEnvKey: value}
	switch spec.id {
	case "agy":
		env["GEMINI_API_KEY"] = value
	case "vibe":
		env["VIBE_AUTH_MECHANISM"] = "api_key" // otherwise a Mistral sign-in wins over the key
	}
	return env
}

var safeAccountEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// Callers have checked the account directory. Check the file separately,
// including its own permissions, and pin its identity before reading it.
func accountEnv(spec harnessSpec, dir string, host bool) (map[string]string, error) {
	if !host || dir == "" {
		return readAccountEnvFile(dir), nil
	}
	path := filepath.Join(dir, "env.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || !installPathOwner(path, info) ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) || !os.SameFile(info, info) {
		return nil, swarm.HarnessInstallPermissions
	}
	f, err := os.OpenInRoot(dir, "env.json")
	if err != nil {
		return nil, swarm.HarnessInstallPermissions
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, swarm.HarnessInstallPermissions
	}
	data, err := io.ReadAll(f)
	var env map[string]string
	if err != nil || json.Unmarshal(data, &env) != nil || env == nil {
		return nil, swarm.HarnessInstallPermissions
	}
	allowed := spec.apiKeyEnv("")
	for name := range env {
		if _, ok := allowed[name]; ok {
			continue
		}
		delete(env, name)
		if !safeAccountEnvName.MatchString(name) {
			name = "[invalid name]"
		}
		log.Printf("apex-swarmd: ignoring %s in %s account env.json", name, spec.id)
	}
	return env, nil
}

// Keep the daemon's Vibe keyring decision on the checked snapshot. The
// desktop's vibeAccountEnv reads env.json directly.
func vibeAccountEnvWithKey(dir, key string) []string {
	env := []string{"VIBE_HOME=" + dir, "VIBE_TOKEN_STORE=file"}
	if strings.TrimSpace(key) == "" {
		env = append(env, "VIBE_TEST_DISABLE_KEYRING=1")
	}
	return env
}
