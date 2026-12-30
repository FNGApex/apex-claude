package shell

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"apex/app/internal/acp"
	"apex/internal/swarm"
)

// PATH presence is informational. Never execute these files to determine readiness, or adopt one as an install.
func hostCLIOnPath(id string) bool {
	if id == "claude" || !swarm.ValidInstallHarness(id) {
		return false
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	return findHostTool(dirs, id, nil) != "" || (id == "vibe" && findHostTool(dirs, "vibe-acp", nil) != "")
}

func findHostTool(dirs []string, name string, trusted func(string) bool) string {
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || (runtime.GOOS == "windows" && strings.HasPrefix(dir, `\\`)) {
			continue
		}
		tool, err := exec.LookPath(filepath.Join(dir, name))
		if err == nil {
			// A nested command (npm's env node, or curl from bash) would use the first match too.
			if trusted != nil && !trusted(tool) {
				return ""
			}
			return tool
		}
	}
	return ""
}

// The zero value retains desktop lookup. A daemon command and its children
// must use the same filtered search path, including on thin systemd hosts.
type harnessTools struct {
	dirs    []string
	trusted func(string) bool
}

func (m *HarnessManager) hostTools() harnessTools {
	trusted := m.trustToolPath
	if trusted == nil {
		trusted = trustedInstallPath
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if runtime.GOOS == "linux" {
		dirs = append(dirs, "/usr/local/bin", "/usr/bin", "/bin", "/snap/bin")
	}
	var safe []string
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || slices.Contains(safe, dir) || !trusted(dir) {
			continue
		}
		if !trustedChildTool(dir, "node", trusted) {
			continue
		}
		safe = append(safe, dir)
	}
	return harnessTools{dirs: safe, trusted: trusted}
}

// A child may search PATH again after preflight. On Unix even a dangling
// link or a non-executable target can become executable via a writable hop.
func trustedChildTool(dir, name string, trusted func(string) bool) bool {
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		tool, err := exec.LookPath(path)
		return err != nil || trusted(tool)
	}
	_, err := os.Lstat(path)
	return os.IsNotExist(err) || (err == nil && trusted(path))
}

func (t harnessTools) pathEnv() string {
	if len(t.dirs) == 0 && runtime.GOOS != "windows" {
		// Empty PATH components search the working directory on Unix.
		return "PATH=" + os.DevNull
	}
	return "PATH=" + strings.Join(t.dirs, string(os.PathListSeparator))
}

func (t harnessTools) lookup(id string, override bool) (acp.AgentConfig, error) {
	for _, cfg := range acp.Agents() {
		if cfg.ID != id {
			continue
		}
		// An explicit absolute dev/test override is the operator's command.
		// Bare names, including overrides, still require trusted resolution.
		if override && filepath.IsAbs(cfg.Command) {
			return acp.Lookup(id)
		}
		if filepath.Base(cfg.Command) == cfg.Command {
			if path := findHostTool(t.dirs, cfg.Command, t.trusted); path != "" {
				cfg.Command = path
				return cfg, nil
			}
		}
		break
	}
	return acp.AgentConfig{}, ErrHarnessNotInstalled
}

func (t harnessTools) node() (string, error) {
	if t.trusted == nil {
		return acp.Resolve("node", acp.FallbackDirs())
	}
	if node := findHostTool(t.dirs, "node", t.trusted); node != "" {
		return node, nil
	}
	return "", swarm.HarnessInstallNeedsNode
}

func (t harnessTools) environ(extraDirs ...string) []string {
	if t.trusted == nil {
		return acp.EnrichedEnviron(extraDirs...)
	}
	env := slices.DeleteFunc(acp.SanitizedEnviron(), func(pair string) bool {
		key, _, _ := strings.Cut(pair, "=")
		return strings.EqualFold(key, "PATH")
	})
	return append(env, t.pathEnv())
}

func (t harnessTools) hostInstallerCommand(name string, args ...string) (*exec.Cmd, error) {
	tool := func(name string) string { return findHostTool(t.dirs, name, t.trusted) }
	var path string
	switch name {
	case "npm":
		node := tool("node")
		path = tool("npm")
		if node == "" || path == "" {
			return nil, swarm.HarnessInstallNeedsNode
		}
		if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(path), ".exe") {
			// Avoid cmd.exe interpretation of --prefix, including metacharacters in the state directory.
			cli := filepath.Join(filepath.Dir(path), "node_modules", "npm", "bin", "npm-cli.js")
			if !t.trusted(cli) {
				return nil, swarm.HarnessInstallNeedsNode
			}
			path, args = node, append([]string{cli}, args...)
		}
	case "uv":
		path = tool("uv")
		if path == "" {
			return nil, swarm.HarnessInstallNeedsUV
		}
		if tool("node") == "" {
			return nil, swarm.HarnessInstallNeedsNode
		}
		// uv can execute candidates during discovery, before a venv exists
		// to validate. Never probe PATH Python or inherit uv configuration.
		args = append([]string{"--managed-python", "--no-config"}, args...)
	case "sh":
		// The install pipeline invokes both commands by name.
		t.dirs = slices.DeleteFunc(slices.Clone(t.dirs), func(dir string) bool {
			return !trustedChildTool(dir, "bash", t.trusted) || !trustedChildTool(dir, "curl", t.trusted)
		})
		path = tool("bash")
		if path == "" || tool("curl") == "" {
			return nil, swarm.HarnessInstallNeedsCurl
		}
		args = append([]string{"-o", "pipefail"}, args...)
	case "powershell.exe":
		path = tool("pwsh.exe")
		if path == "" {
			path = tool("powershell.exe")
		}
		if path == "" {
			return nil, swarm.HarnessInstallNeedsPowerShell
		}
	default:
		return nil, swarm.HarnessInstallFailed
	}
	cmd := exec.Command(path, args...)
	// No inherited provider tokens, shell startup scripts, Node options, or workspace configuration.
	for _, key := range []string{"HOME", "USER", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "SystemRoot", "TEMP", "TMP", "TMPDIR", "LANG", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.Env = append(cmd.Env, t.pathEnv(), "CI=1", "NO_COLOR=1")
	return cmd, nil
}

func runHostInstaller(ctx context.Context, dir ownDir, name string, args ...string) error {
	cmd, err := dir.m.hostTools().hostInstallerCommand(name, args...)
	if err != nil {
		return err
	}
	cmd.Dir = dir.path()
	return runInstallProcess(ctx, cmd)
}

// Reuse the same process group / kill-on-close job as sign-in. No output pipes for descendants to hold open.
func runInstallProcess(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := startBgProcess(cmd)
	if err != nil {
		return err
	}
	defer p.finish()
	stop := context.AfterFunc(ctx, func() { p.terminate(true) })
	defer stop()
	return errors.Join(cmd.Wait(), ctx.Err())
}
