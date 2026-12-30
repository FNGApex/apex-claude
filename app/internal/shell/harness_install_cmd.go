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

	"apex/internal/swarm"
)

// PATH presence is informational. Never execute these files to determine readiness, or adopt one as an install.
func hostCLIOnPath(id string) bool {
	if id == "claude" || !swarm.ValidInstallHarness(id) {
		return false
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	return findHostTool(dirs, id, false) != "" || (id == "vibe" && findHostTool(dirs, "vibe-acp", false) != "")
}

func findHostTool(dirs []string, name string, trusted bool) string {
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || (runtime.GOOS == "windows" && strings.HasPrefix(dir, `\\`)) {
			continue
		}
		tool, err := exec.LookPath(filepath.Join(dir, name))
		if err == nil {
			// A nested command (npm's env node, or curl from bash) would use the first match too.
			if trusted && !trustedInstallPath(tool) {
				return ""
			}
			return tool
		}
	}
	return ""
}

func installSearchDirs() []string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if runtime.GOOS == "linux" {
		dirs = append(dirs, "/usr/local/bin", "/usr/bin", "/bin", "/snap/bin")
	}
	var safe []string
	for _, dir := range dirs {
		if filepath.IsAbs(dir) && !slices.Contains(safe, dir) && trustedInstallPath(dir) {
			safe = append(safe, dir)
		}
	}
	return safe
}

func hostInstallerCommand(dirs []string, name string, args ...string) (*exec.Cmd, error) {
	tool := func(name string) string { return findHostTool(dirs, name, true) }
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
			if !trustedInstallPath(cli) {
				return nil, swarm.HarnessInstallNeedsNode
			}
			path, args = node, append([]string{cli}, args...)
		}
	case "uv":
		path = tool("uv")
		if path == "" {
			return nil, swarm.HarnessInstallNeedsUV
		}
	case "sh":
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
	cmd.Env = append(cmd.Env, "PATH="+strings.Join(dirs, string(os.PathListSeparator)), "CI=1", "NO_COLOR=1")
	return cmd, nil
}

func runHostInstaller(ctx context.Context, dir, name string, args ...string) error {
	cmd, err := hostInstallerCommand(installSearchDirs(), name, args...)
	if err != nil {
		return err
	}
	cmd.Dir = dir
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
