package scripts_test

// Runs scripts/install.* and uninstall.* against a fixture repo in t.TempDir(): stub skills for
// every name in workflows.conf, a fake apex binary (--bin), and an isolated HOME. Windows runs the
// PowerShell scripts (pwsh, and powershell 5.1 if present); elsewhere the sh scripts. APEX_TEST_SH=1
// also runs sh on Windows, best effort.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

func init() {
	if os.Getenv("APEX_TEST_SLEEPER") == "1" {
		fmt.Println("ready")
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
}

type runner struct {
	name string
	exe  string
	ps   bool
}

func runners(t *testing.T) []runner {
	t.Helper()
	var rs []runner
	if runtime.GOOS == "windows" {
		for _, n := range []string{"pwsh", "powershell"} {
			if p, err := exec.LookPath(n); err == nil {
				rs = append(rs, runner{n, p, true})
			}
		}
	}
	if p, err := exec.LookPath("sh"); err == nil && (runtime.GOOS != "windows" || os.Getenv("APEX_TEST_SH") != "") {
		rs = append(rs, runner{"sh", p, false})
	}
	if len(rs) == 0 {
		t.Skip("no pwsh, powershell or sh on PATH")
	}
	return rs
}

func scriptsDir(t *testing.T) string {
	t.Helper()
	d, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// readConf parses workflows.conf: "<integration>: skill skill ...".
func readConf(t *testing.T, path string) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("workflows.conf line %q is not '<integration>: skills'", line)
		}
		m[name] = strings.Fields(rest)
	}
	return m
}

func union(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, s := range l {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

func sorted(s []string) []string {
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}

func slash(s string) string { return strings.ReplaceAll(s, "\\", "/") }

type fx struct {
	t        *testing.T
	r        runner
	repo     string
	home     string
	claude   string
	fakeBin  string
	extraEnv []string
	conf     map[string][]string
}

func newFx(t *testing.T, r runner) *fx {
	t.Helper()
	root := t.TempDir()
	f := &fx{t: t, r: r, repo: filepath.Join(root, "repo"), home: filepath.Join(root, "home")}
	f.claude = filepath.Join(f.home, ".claude")
	src := scriptsDir(t)
	f.conf = readConf(t, filepath.Join(src, "workflows.conf"))

	must(t, os.MkdirAll(filepath.Join(f.repo, "scripts"), 0o755))
	for _, pat := range []string{"*.sh", "*.ps1", "workflows.conf"} {
		files, _ := filepath.Glob(filepath.Join(src, pat))
		for _, p := range files {
			b, err := os.ReadFile(p)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(f.repo, "scripts", filepath.Base(p)), b, 0o755))
		}
	}
	for _, s := range union(f.conf["t3"], f.conf["apexcode"]) {
		write(t, filepath.Join(f.repo, "skills", s, "SKILL.md"), "stub "+s+"\n")
	}
	must(t, os.MkdirAll(f.home, 0o755))

	f.fakeBin = filepath.Join(root, "fake-apex")
	write(t, f.fakeBin, "#!/bin/sh\necho apex\n")
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(content), 0o644))
}

func (f *fx) appDir() string { return filepath.Join(f.home, "Applications") }

func (f *fx) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CONFIG_DIR", "XDG_CONFIG_HOME", "APEX_DEFAULT_APP_DIR":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+f.home, "USERPROFILE="+f.home, "APEX_DEFAULT_APP_DIR="+f.appDir())
	return append(env, f.extraEnv...)
}

func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

// psCommand builds the -Command text that runs a script with sh-style flags turned into
// PowerShell ones (--with-app=no -> -WithApp:$false). -File would hand 5.1 the string "$false",
// which a switch rejects, so the flags go through -Command.
func psCommand(script string, args []string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	words := []string{"&", quote(script)}
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			words = append(words, quote(a))
			continue
		}
		name, val, hasVal := strings.Cut(a[2:], "=")
		parts := strings.Split(name, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		flag := "-" + strings.Join(parts, "")
		if hasVal && val == "no" {
			flag += ":$false"
		}
		words = append(words, flag)
	}
	return strings.Join(words, " ") + "; if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }; exit 0"
}

func (f *fx) script(name string, stdin string, args ...string) (int, string) {
	f.t.Helper()
	var cmd *exec.Cmd
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if f.r.ps {
		a := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", psCommand(filepath.Join(f.repo, "scripts", name+".ps1"), args)}
		cmd = exec.CommandContext(ctx, f.r.exe, a...)
	} else {
		cmd = exec.CommandContext(ctx, f.r.exe, append([]string{filepath.Join(f.repo, "scripts", name+".sh")}, args...)...)
	}
	cmd.Dir = f.repo
	cmd.Env = f.env()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		f.t.Fatalf("running %s: %v", name, err)
	}
	return code, string(out)
}

func (f *fx) install(args ...string) (int, string) {
	a := append([]string(nil), args...)
	if !f.r.ps && !hasFlag(a, "--app-dir") {
		a = append(a, "--app-dir", f.appDir())
	}
	return f.script("install", "", append(a, "--bin", f.fakeBin)...)
}
func (f *fx) uninstall(args ...string) (int, string) {
	a := append([]string(nil), args...)
	if !f.r.ps && !hasFlag(a, "--app-dir") {
		a = append(a, "--app-dir", f.appDir())
	}
	return f.script("uninstall", "", a...)
}

func (f *fx) expect(code int, out string, want int) {
	f.t.Helper()
	if code != want {
		f.t.Fatalf("exit %d, want %d; output:\n%s", code, want, out)
	}
}

func (f *fx) acpDirs() []string {
	return []string{
		filepath.Join(f.home, ".agents", "skills"),
		filepath.Join(f.claude, "skills"),
		filepath.Join(f.home, ".codex", "skills"),
		filepath.Join(f.home, ".gemini", "config", "skills"),
	}
}
func (f *fx) manifest() string { return filepath.Join(f.home, ".config", "apex", "manifest") }
func (f *fx) binPath(dir string) string {
	n := "apex"
	if runtime.GOOS == "windows" {
		n = "apex.exe"
	}
	return filepath.Join(dir, n)
}
func (f *fx) defaultBin() string { return f.binPath(filepath.Join(f.home, ".local", "bin")) }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func marked(dir string) []string {
	var out []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if exists(filepath.Join(dir, e.Name(), ".apex-installed")) {
			out = append(out, e.Name())
		}
	}
	return sorted(out)
}

func (f *fx) wantMarked(dir string, want []string) {
	f.t.Helper()
	got, w := marked(dir), sorted(want)
	if strings.Join(got, " ") != strings.Join(w, " ") {
		f.t.Fatalf("marked skills in %s:\n got  %v\n want %v", dir, got, w)
	}
}

func (f *fx) manifestLines() []string {
	f.t.Helper()
	b, err := os.ReadFile(f.manifest())
	if err != nil {
		f.t.Fatalf("manifest: %v", err)
	}
	s := string(b)
	if strings.Contains(s, "\r") {
		f.t.Fatalf("manifest has CR: %q", s)
	}
	if strings.HasPrefix(s, "\xef\xbb\xbf") || !strings.HasSuffix(s, "\n") {
		f.t.Fatalf("manifest has a BOM or no final newline: %q", s)
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func (f *fx) wantManifest(lines ...string) {
	f.t.Helper()
	got := f.manifestLines()
	for _, w := range lines {
		found := false
		for _, g := range got {
			if slash(g) == slash(w) {
				found = true
			}
		}
		if !found {
			f.t.Fatalf("manifest lacks %q:\n%s", w, strings.Join(got, "\n"))
		}
	}
}

func each(t *testing.T, name string, fn func(t *testing.T, f *fx)) {
	for _, r := range runners(t) {
		r := r
		t.Run(name+"/"+r.name, func(t *testing.T) {
			t.Parallel()
			fn(t, newFx(t, r))
		})
	}
}

func TestDefaultT3InstallAndUninstall(t *testing.T) {
	each(t, "default-t3", func(t *testing.T, f *fx) {
		code, out := f.install("--yes")
		f.expect(code, out, 0)
		if !exists(f.defaultBin()) {
			t.Fatalf("apex binary missing at %s", f.defaultBin())
		}
		f.wantManifest(
			"version\t2",
			"integration\tt3",
			"bin\t"+f.defaultBin(),
			"config\t"+f.claude,
		)
		for _, d := range f.acpDirs() {
			f.wantMarked(d, f.conf["t3"])
			f.wantManifest("skills\tt3\t" + d)
		}

		// User-owned unmarked skill survives reinstall and uninstall.
		userSkill := filepath.Join(f.acpDirs()[0], "my-custom-skill", "SKILL.md")
		write(t, userSkill, "mine\n")

		// Flagless re-run inherits previous integration (t3).
		code, out = f.install("--yes")
		f.expect(code, out, 0)
		if !strings.Contains(out, "keeping integration t3 from previous install") {
			t.Fatalf("t3 not inherited:\n%s", out)
		}
		if !exists(userSkill) {
			t.Fatalf("reinstall removed unmarked user skill")
		}

		// Uninstall twice (idempotent); unmarked skill stays.
		for i := 0; i < 2; i++ {
			code, out = f.uninstall()
			f.expect(code, out, 0)
		}
		for _, d := range f.acpDirs() {
			f.wantMarked(d, nil)
		}
		if exists(f.defaultBin()) || exists(f.manifest()) {
			t.Fatalf("uninstall left binary or manifest behind")
		}
		if !exists(userSkill) {
			t.Fatalf("uninstall removed unmarked user skill")
		}
	})
}

func TestApexCodeAndBothIntegrations(t *testing.T) {
	each(t, "apexcode-and-both", func(t *testing.T, f *fx) {
		// Install via --harness alias.
		code, out := f.install("--harness", "apexcode", "--yes")
		f.expect(code, out, 0)
		f.wantManifest("version\t2", "integration\tapexcode")
		for _, d := range f.acpDirs() {
			f.wantMarked(d, f.conf["apexcode"])
			f.wantManifest("skills\tapexcode\t" + d)
		}

		// Flagless re-run keeps apexcode.
		code, out = f.install("--yes")
		f.expect(code, out, 0)
		if !strings.Contains(out, "keeping integration apexcode from previous install") {
			t.Fatalf("apexcode not inherited:\n%s", out)
		}

		// Comma list normalizes to both.
		code, out = f.install("--integration", "t3,apexcode", "--yes")
		f.expect(code, out, 0)
		f.wantManifest("version\t2", "integration\tboth")
		for _, d := range f.acpDirs() {
			f.wantMarked(d, union(f.conf["t3"], f.conf["apexcode"]))
			f.wantManifest("skills\tboth\t" + d)
		}
	})
}

func TestCustomRootsPrefixMoveAndV1Upgrade(t *testing.T) {
	each(t, "custom-roots-and-upgrade", func(t *testing.T, f *fx) {
		cfgDir := filepath.Join(f.home, "alt-claude")
		codexDir := filepath.Join(f.home, "alt-codex")
		geminiDir := filepath.Join(f.home, "alt-gemini")
		xdgDir := filepath.Join(f.home, "alt-xdg")
		f.extraEnv = []string{
			"CODEX_HOME=" + codexDir,
			"GEMINI_CONFIG_DIR=" + geminiDir,
			"XDG_CONFIG_HOME=" + xdgDir,
		}

		// Seed a v1 manifest pointing at an old marked skill dir that must be swept on upgrade.
		oldDir := filepath.Join(f.home, "legacy-skills")
		write(t, filepath.Join(oldDir, "orchestrator-protocol", "SKILL.md"), "old\n")
		write(t, filepath.Join(oldDir, "orchestrator-protocol", ".apex-installed"), "")
		write(t, filepath.Join(oldDir, "unmarked-keep", "SKILL.md"), "keep\n")
		v1Manifest := filepath.Join(xdgDir, "apex", "manifest")
		write(t, v1Manifest, "version\t1\nworkflow\torchestration\nbin\t"+f.binPath(filepath.Join(f.home, "oldbin"))+"\nconfig\t"+cfgDir+"\nskills\tt3\t"+oldDir+"\n")
		write(t, f.binPath(filepath.Join(f.home, "oldbin")), "oldbin")

		newPrefix := filepath.Join(f.home, "newbin")
		code, out := f.install("--config-dir", cfgDir, "--prefix", newPrefix, "--yes")
		f.expect(code, out, 0)
		if !strings.Contains(out, "keeping integration t3 from previous install") {
			t.Fatalf("v1 manifest did not inherit t3:\n%s", out)
		}
		if exists(filepath.Join(oldDir, "orchestrator-protocol")) {
			t.Fatalf("upgrade left old marked skill behind in %s", oldDir)
		}
		if !exists(filepath.Join(oldDir, "unmarked-keep", "SKILL.md")) {
			t.Fatalf("upgrade removed unmarked skill in %s", oldDir)
		}
		if exists(f.binPath(filepath.Join(f.home, "oldbin"))) {
			t.Fatalf("prefix move left old binary behind")
		}
		if !exists(f.binPath(newPrefix)) {
			t.Fatalf("new prefix binary missing")
		}
		for _, d := range []string{
			filepath.Join(f.home, ".agents", "skills"),
			filepath.Join(cfgDir, "skills"),
			filepath.Join(codexDir, "skills"),
			filepath.Join(geminiDir, "skills"),
		} {
			f.wantMarked(d, f.conf["t3"])
		}
	})
}

func TestOwnershipGuardCheckAndLegacyV03(t *testing.T) {
	each(t, "preflight-guards", func(t *testing.T, f *fx) {
		// --check writes nothing.
		code, out := f.install("--integration", "t3", "--check", "--yes")
		f.expect(code, out, 0)
		if exists(f.defaultBin()) || exists(f.manifest()) {
			t.Fatalf("--check wrote files")
		}

		// Unmarked skill directory blocks install with exit 1 and writes nothing.
		conflict := filepath.Join(f.acpDirs()[1], "apex-init", "SKILL.md")
		write(t, conflict, "custom\n")
		code, out = f.install("--integration", "t3", "--yes")
		f.expect(code, out, 1)
		if !strings.Contains(out, "not installed by apex") {
			t.Fatalf("unexpected conflict output:\n%s", out)
		}
		if exists(f.defaultBin()) || exists(f.manifest()) {
			t.Fatalf("failed preflight wrote files")
		}
		must(t, os.RemoveAll(filepath.Dir(conflict)))

		// Legacy v0.3 binary under configDir/bin blocks install with exit 1.
		legacy := filepath.Join(f.claude, "bin", "apex")
		write(t, legacy, "old")
		code, out = f.install("--integration", "t3", "--yes")
		f.expect(code, out, 1)
		if !strings.Contains(out, "legacy Apex v0.3") {
			t.Fatalf("unexpected v0.3 output:\n%s", out)
		}
		must(t, os.Remove(legacy))

		// Missing --bin path exits 64.
		code, out = f.script("install", "", "--integration", "t3", "--yes", "--bin", filepath.Join(f.home, "missing-bin"))
		f.expect(code, out, 64)
	})
}

func TestInteractivePromptAndAbort(t *testing.T) {
	each(t, "interactive", func(t *testing.T, f *fx) {
		// Choose 2 (apexcode) and abort with n.
		code, out := f.script("install", "2\nn\n", "--custom", "--bin", f.fakeBin)
		f.expect(code, out, 1)
		if exists(f.defaultBin()) || exists(f.manifest()) {
			t.Fatalf("aborted install wrote files")
		}

		// Choose 2 (apexcode) and confirm.
		code, out = f.script("install", "2\ny\n", "--custom", "--bin", f.fakeBin)
		f.expect(code, out, 0)
		f.wantManifest("version\t2", "integration\tapexcode")
	})
}

func TestRejectedRemovedIntegrationsAndFlags(t *testing.T) {
	each(t, "reject-removed", func(t *testing.T, f *fx) {
		for _, bad := range []string{"agents", "claude", "codex", "gemini", "custom", "bogus", "t3,"} {
			code, out := f.install("--integration", bad, "--yes")
			f.expect(code, out, 64)
		}
		for _, args := range [][]string{
			{"--workflow", "orchestration"},
			{"--with-claude-mods"},
			{"--with-output-style"},
			{"--check-ponytail"},
		} {
			code, out := f.install(append(args, "--yes")...)
			if code == 0 {
				t.Fatalf("removed flag %v unexpectedly succeeded:\n%s", args, out)
			}
		}
		if exists(f.manifest()) || exists(f.defaultBin()) {
			t.Fatalf("rejected flags wrote files")
		}
	})
}

func TestScriptsShellSyntax(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not on PATH")
	}
	for _, n := range []string{"apex-install-common.sh", "install.sh", "uninstall.sh"} {
		if out, err := exec.Command(sh, "-n", filepath.Join(scriptsDir(t), n)).CombinedOutput(); err != nil {
			t.Errorf("sh -n %s: %v\n%s", n, err, out)
		}
	}
}

// The real repo: workflows.conf lists t3 and apexcode only, every script has LF endings, and every
// listed global skill exists in skills/.
func TestRealRepoConsistency(t *testing.T) {
	dir := scriptsDir(t)
	conf := readConf(t, filepath.Join(dir, "workflows.conf"))
	name := regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	if len(conf) != 2 {
		t.Fatalf("workflows.conf has %d entries (%v), want exactly 2 (t3, apexcode)", len(conf), conf)
	}
	for _, integ := range []string{"t3", "apexcode"} {
		if len(conf[integ]) == 0 {
			t.Fatalf("workflows.conf lists no skills for %s", integ)
		}
		for _, s := range conf[integ] {
			if !name.MatchString(s) {
				t.Errorf("%s: bad skill name %q", integ, s)
			}
			skillPath := filepath.Join(dir, "..", "skills", s, "SKILL.md")
			b, err := os.ReadFile(skillPath)
			if err != nil {
				t.Errorf("%s lists skills/%s/SKILL.md, which does not exist", integ, s)
				continue
			}
			if strings.Contains(string(b), "\r") {
				t.Errorf("skills/%s/SKILL.md has CR line endings", s)
			}
		}
	}
	if !slices.Contains(conf["apexcode"], "fleet-hardware-agent") {
		t.Errorf("workflows.conf apexcode missing fleet-hardware-agent: %v", conf["apexcode"])
	}
	if slices.Contains(conf["t3"], "fleet-hardware-agent") {
		t.Errorf("workflows.conf t3 must not include ApexCode-only skill fleet-hardware-agent: %v", conf["t3"])
	}
	for _, n := range []string{
		"workflows.conf",
		"apex-install-common.sh",
		"install.sh",
		"uninstall.sh",
		"apex-install-common.ps1",
		"install.ps1",
		"uninstall.ps1",
		"build-apexcode-windows.ps1",
		"install-apexcode.ps1",
		"uninstall-apexcode.ps1",
	} {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Errorf("missing scripts/%s", n)
			continue
		}
		if strings.Contains(string(b), "\r") {
			t.Errorf("scripts/%s has CR line endings", n)
		}
	}
}

func TestWithAppAppleSiliconChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh installer test")
	}
	sh := runner{name: "sh", exe: "/bin/sh"}

	t.Run("rejects Intel macOS", func(t *testing.T) {
		f := newFx(t, sh)
		f.extraEnv = []string{"APEX_UNAME_S=Darwin", "APEX_UNAME_M=x86_64"}
		code, out := f.install("--yes", "--check", "--with-app", "--app-dir", filepath.Join(f.home, "Applications"))
		f.expect(code, out, 1)
		if !strings.Contains(out, "Apple Silicon") || !strings.Contains(out, "Intel") {
			t.Fatalf("unexpected output:\n%s", out)
		}
	})

	t.Run("rejects non-macOS", func(t *testing.T) {
		f := newFx(t, sh)
		f.extraEnv = []string{"APEX_UNAME_S=Linux", "APEX_UNAME_M=x86_64"}
		code, out := f.install("--yes", "--check", "--with-app", "--app-dir", filepath.Join(f.home, "Applications"))
		f.expect(code, out, 1)
		if !strings.Contains(out, "Apple Silicon") {
			t.Fatalf("unexpected output:\n%s", out)
		}
	})

	t.Run("preflight passes on Apple Silicon and respects ownership mark", func(t *testing.T) {
		f := newFx(t, sh)
		write(t, filepath.Join(f.repo, "app", "go.mod"), "module apex/app\n")
		toolDir := t.TempDir()
		for _, tool := range []string{"go", "npm", "codesign"} {
			p := filepath.Join(toolDir, tool)
			write(t, p, "#!/bin/sh\nexit 0\n")
			if err := os.Chmod(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		appDir := filepath.Join(f.home, "Applications")
		f.extraEnv = []string{
			"PATH=" + toolDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"APEX_UNAME_S=Darwin",
			"APEX_UNAME_M=arm64",
		}

		code, out := f.install("--yes", "--check", "--with-app", "--app-dir", appDir)
		f.expect(code, out, 0)

		unmarked := filepath.Join(appDir, "ApexCode.app")
		write(t, filepath.Join(unmarked, "Contents", "Info.plist"), "<plist/>")
		code, out = f.install("--yes", "--check", "--with-app", "--app-dir", appDir)
		f.expect(code, out, 1)
		if !strings.Contains(out, "not installed by apex") {
			t.Fatalf("unexpected output:\n%s", out)
		}

		code, out = f.uninstall("--app-dir", appDir)
		f.expect(code, out, 0)
		if !exists(unmarked) {
			t.Fatalf("uninstall removed unmarked %s", unmarked)
		}

		write(t, filepath.Join(unmarked, "Contents", "Resources", ".apex-installed"), "")
		code, out = f.install("--yes", "--check", "--with-app", "--app-dir", appDir)
		f.expect(code, out, 0)
		code, out = f.uninstall("--app-dir", appDir)
		f.expect(code, out, 0)
		if exists(unmarked) {
			t.Fatalf("uninstall left marked %s behind", unmarked)
		}
	})
}

func TestUninstallAndWithAppNoNeverTouchDefaultAppDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh installer test")
	}
	sh := runner{name: "sh", exe: "/bin/sh"}
	f := newFx(t, sh)

	// Plant a marked ApexCode.app in the default app directory (isolated to f.appDir() via APEX_DEFAULT_APP_DIR).
	defaultApp := filepath.Join(f.appDir(), "ApexCode.app")
	write(t, filepath.Join(defaultApp, "Contents", "Info.plist"), "<plist/>")
	write(t, filepath.Join(defaultApp, "Contents", "Resources", ".apex-installed"), "")

	// Plain install without --app-dir or --with-app leaves defaultApp untouched.
	code, out := f.script("install", "", "--yes", "--bin", f.fakeBin)
	f.expect(code, out, 0)
	if !exists(defaultApp) {
		t.Fatalf("plain install removed marked app in default app dir %s", defaultApp)
	}

	// install --with-app=no without --app-dir and with no manifest app entry leaves defaultApp untouched.
	code, out = f.script("install", "", "--yes", "--with-app=no", "--bin", f.fakeBin)
	f.expect(code, out, 0)
	if !exists(defaultApp) {
		t.Fatalf("install --with-app=no without --app-dir removed default app %s", defaultApp)
	}

	// uninstall without --app-dir and with no manifest app entry removes no app.
	code, out = f.script("uninstall", "")
	f.expect(code, out, 0)
	if !exists(defaultApp) {
		t.Fatalf("uninstall without manifest entry or --app-dir removed default app %s", defaultApp)
	}

	// uninstall with a manifest app entry removes ONLY the recorded app, leaving defaultApp untouched.
	recordedApp := filepath.Join(f.home, "RecordedApps", "ApexCode.app")
	write(t, filepath.Join(recordedApp, "Contents", "Info.plist"), "<plist/>")
	write(t, filepath.Join(recordedApp, "Contents", "Resources", ".apex-installed"), "")
	write(t, f.manifest(), "version\t2\nintegration\tt3\nbin\t"+f.defaultBin()+"\nconfig\t"+f.claude+"\napp\t"+recordedApp+"\n")

	code, out = f.script("uninstall", "")
	f.expect(code, out, 0)
	if exists(recordedApp) {
		t.Fatalf("uninstall left manifest-recorded app %s behind", recordedApp)
	}
	if !exists(defaultApp) {
		t.Fatalf("uninstall with manifest app removed unrelated default app %s", defaultApp)
	}

	// Explicit --app-dir removes the targeted marked app.
	code, out = f.script("uninstall", "", "--app-dir", f.appDir())
	f.expect(code, out, 0)
	if exists(defaultApp) {
		t.Fatalf("uninstall with explicit --app-dir left marked app %s behind", defaultApp)
	}
}

func startReadySleeper(t *testing.T, binPath string) func() {
	t.Helper()
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(), "APEX_TEST_SLEEPER=1")
	stdout, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(stop)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		stop()
		t.Fatalf("sleeper %s did not signal ready: line=%q err=%v", binPath, line, err)
	}
	return stop
}

func TestRefusesRemovingOrReplacingRunningApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh installer test")
	}
	sh := runner{name: "sh", exe: "/bin/sh"}

	// Copy the current test binary so ps sees the bundle's real executable path without needing go on PATH.
	selfExe, err := os.Executable()
	must(t, err)
	sleeperBytes, err := os.ReadFile(selfExe)
	must(t, err)

	cases := []struct {
		name    string
		relExec string
	}{
		{
			name:    "main-executable",
			relExec: filepath.Join("Contents", "MacOS", "apexcode"),
		},
		{
			name:    "helper-with-spaces",
			relExec: filepath.Join("Contents", "Frameworks", "ApexCode Helper (GPU).app", "Contents", "MacOS", "ApexCode Helper (GPU)"),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, sh)
			write(t, filepath.Join(f.repo, "app", "go.mod"), "module apex/app\n")
			toolDir := t.TempDir()
			for _, tool := range []string{"go", "npm", "codesign"} {
				p := filepath.Join(toolDir, tool)
				write(t, p, "#!/bin/sh\nexit 0\n")
				must(t, os.Chmod(p, 0o755))
			}
			f.extraEnv = []string{
				"PATH=" + toolDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"APEX_UNAME_S=Darwin",
				"APEX_UNAME_M=arm64",
			}

			// First perform a normal install so bin and manifest exist.
			code, out := f.install("--yes")
			f.expect(code, out, 0)

			appBundle := filepath.Join(f.appDir(), "ApexCode.app")
			write(t, filepath.Join(appBundle, "Contents", "Info.plist"), "<plist/>")
			write(t, filepath.Join(appBundle, "Contents", "Resources", ".apex-installed"), "")
			execPath := filepath.Join(appBundle, tc.relExec)
			must(t, os.MkdirAll(filepath.Dir(execPath), 0o755))
			must(t, os.WriteFile(execPath, sleeperBytes, 0o755))

			stop := startReadySleeper(t, execPath)

			// 1. uninstall --app-dir refuses before removing anything.
			code, out = f.uninstall("--app-dir", f.appDir())
			f.expect(code, out, 1)
			if !strings.Contains(out, "currently running") {
				t.Fatalf("expected running-app error, got:\n%s", out)
			}
			if !exists(appBundle) || !exists(f.defaultBin()) || !exists(f.manifest()) {
				t.Fatalf("refused uninstall deleted files")
			}

			// 2. install --with-app=no --app-dir refuses.
			code, out = f.install("--yes", "--with-app=no", "--app-dir", f.appDir())
			f.expect(code, out, 1)
			if !strings.Contains(out, "currently running") {
				t.Fatalf("expected running-app error for --with-app=no, got:\n%s", out)
			}
			if !exists(appBundle) {
				t.Fatalf("install --with-app=no removed running bundle")
			}

			// 3. install --with-app --check --app-dir refuses in preflight.
			code, out = f.install("--yes", "--check", "--with-app", "--app-dir", f.appDir())
			f.expect(code, out, 1)
			if !strings.Contains(out, "currently running") {
				t.Fatalf("expected running-app error for --with-app, got:\n%s", out)
			}

			// 4. After the process exits, uninstall removes the marked bundle cleanly.
			stop()
			code, out = f.uninstall("--app-dir", f.appDir())
			f.expect(code, out, 0)
			if exists(appBundle) {
				t.Fatalf("uninstall failed to remove stopped bundle %s", appBundle)
			}
		})
	}
}

func psRunners(t *testing.T) []runner {
	t.Helper()
	var rs []runner
	for _, n := range []string{"pwsh", "powershell"} {
		if p, err := exec.LookPath(n); err == nil {
			rs = append(rs, runner{n, p, true})
		}
	}
	if len(rs) == 0 {
		t.Skip("no pwsh or powershell on PATH")
	}
	return rs
}

func runPSScript(t *testing.T, r runner, scriptPath string, env []string, args ...string) (int, string) {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	words := []string{"&", quote(scriptPath)}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			words = append(words, a)
		} else {
			words = append(words, quote(a))
		}
	}
	cmdText := strings.Join(words, " ") + "; if (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }; exit 0"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.exe, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", cmdText)
	cmd.Dir = filepath.Dir(scriptPath)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running %s with %s: %v", filepath.Base(scriptPath), r.name, err)
	}
	return code, string(out)
}

func isolatedWinEnv(root string) []string {
	home := filepath.Join(root, "home")
	localAppData := filepath.Join(root, "localappdata")
	appData := filepath.Join(root, "appdata")
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA":
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"LOCALAPPDATA="+localAppData,
		"APPDATA="+appData,
	)
}

func TestScriptsPowerShellSyntax(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell syntax test")
	}
	dir := scriptsDir(t)
	files, err := filepath.Glob(filepath.Join(dir, "*.ps1"))
	must(t, err)
	if len(files) == 0 {
		t.Fatalf("no .ps1 files found in %s", dir)
	}
	for _, r := range psRunners(t) {
		r := r
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			parseExpr := `$errs = @(); foreach ($p in Get-ChildItem -LiteralPath '` +
				strings.ReplaceAll(dir, "'", "''") +
				`' -Filter '*.ps1') { $tok = $null; $e = $null; [void][System.Management.Automation.Language.Parser]::ParseFile($p.FullName, [ref]$tok, [ref]$e); foreach ($err in $e) { $errs += "$($p.Name):$($err.Extent.StartLineNumber): $($err.Message)" } }; if ($errs.Count -gt 0) { $errs -join [Environment]::NewLine | Write-Error; exit 1 }; exit 0`
			cmd := exec.Command(r.exe, "-NoProfile", "-NonInteractive", "-Command", parseExpr)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("PowerShell parse errors (%s):\n%s", r.name, out)
			}
		})
	}
}

func TestWindowsApexCodeInstaller(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell ApexCode installer test")
	}
	dir := scriptsDir(t)
	installScript := filepath.Join(dir, "install-apexcode.ps1")
	uninstallScript := filepath.Join(dir, "uninstall-apexcode.ps1")

	makeBundle := func(t *testing.T, root, exeName string) string {
		t.Helper()
		b := filepath.Join(root, "bundle")
		write(t, filepath.Join(b, exeName), "fake-exe-"+exeName)
		write(t, filepath.Join(b, "apexcode-cef.dll"), "fake-cef-bridge")
		write(t, filepath.Join(b, "apexcode-helper.exe"), "fake-cef-helper")
		write(t, filepath.Join(b, "libcef.dll"), "fake-libcef")
		write(t, filepath.Join(b, "icudtl.dat"), "fake-icu")
		write(t, filepath.Join(b, "resources.pak"), "fake-resources")
		write(t, filepath.Join(b, "locales", "en-US.pak"), "fake-locale")
		write(t, filepath.Join(b, "helpers", "checksums.json"), `{"version":"0.1.0","protocolVersion":1,"binaries":[]}`+"\n")
		write(t, filepath.Join(b, "helpers", "apex-remote-windows-amd64.exe"), "fake-remote")
		return b
	}

	for _, r := range psRunners(t) {
		r := r
		t.Run("active-bundle/"+r.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := isolatedWinEnv(root)
			must(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))
			bundle := makeBundle(t, root, "ApexCode.exe")
			installDir := filepath.Join(root, "install-active")
			startMenu := filepath.Join(root, "startmenu")
			desktop := filepath.Join(root, "desktop")

			code, out := runPSScript(t, r, installScript, env,
				"-Channel", "active",
				"-BundleDir", bundle,
				"-InstallDir", installDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-DesktopShortcut",
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("install active failed (%d):\n%s", code, out)
			}
			if strings.Contains(strings.ToLower(out), "webview2") {
				t.Fatalf("obsolete WebView2 warning still present:\n%s", out)
			}
			for _, rel := range []string{
				"ApexCode.exe",
				"apexcode-cef.dll",
				"apexcode-helper.exe",
				"libcef.dll",
				"icudtl.dat",
				"resources.pak",
				filepath.Join("locales", "en-US.pak"),
				filepath.Join("helpers", "checksums.json"),
				filepath.Join("helpers", "apex-remote-windows-amd64.exe"),
				"uninstall.ps1",
				".apex-installed",
			} {
				if !exists(filepath.Join(installDir, rel)) {
					t.Fatalf("missing installed file %s", rel)
				}
			}
			if !exists(filepath.Join(startMenu, "ApexCode.lnk")) || !exists(filepath.Join(desktop, "ApexCode.lnk")) {
				t.Fatalf("missing Active shortcuts")
			}

			stale := filepath.Join(installDir, "stale-old.dll")
			write(t, stale, "stale")
			code, out = runPSScript(t, r, installScript, env,
				"-Channel", "active",
				"-BundleDir", bundle,
				"-InstallDir", installDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("upgrade active failed (%d):\n%s", code, out)
			}
			if exists(stale) {
				t.Fatalf("stale file survived bundle upgrade")
			}
			if exists(filepath.Join(installDir, "locales", "locales")) {
				t.Fatalf("duplicate nested locales/locales created on upgrade")
			}

			for i := 0; i < 2; i++ {
				code, out = runPSScript(t, r, uninstallScript, env,
					"-Channel", "active",
					"-InstallDir", installDir,
					"-StartMenuDir", startMenu,
					"-DesktopDir", desktop,
					"-NoUninstallEntry",
				)
				if code != 0 {
					t.Fatalf("uninstall active pass %d failed (%d):\n%s", i+1, code, out)
				}
			}
			if exists(installDir) || exists(filepath.Join(startMenu, "ApexCode.lnk")) || exists(filepath.Join(desktop, "ApexCode.lnk")) {
				t.Fatalf("active uninstall left files or shortcuts behind")
			}
		})

		t.Run("canary-bundle-and-purge-state/"+r.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := isolatedWinEnv(root)
			must(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))
			activeState := filepath.Join(root, "appdata", "ApexCode", "keep.txt")
			canaryState := filepath.Join(root, "appdata", "ApexCode Canary", "state.json")
			write(t, activeState, "active-user-data")
			write(t, canaryState, "{}")

			bundle := makeBundle(t, root, "ApexCode Canary.exe")
			installDir := filepath.Join(root, "install-canary")
			startMenu := filepath.Join(root, "startmenu")
			desktop := filepath.Join(root, "desktop")

			code, out := runPSScript(t, r, installScript, env,
				"-Channel", "canary",
				"-BundleDir", bundle,
				"-InstallDir", installDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-DesktopShortcut",
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("install canary failed (%d):\n%s", code, out)
			}
			for _, rel := range []string{
				"ApexCode Canary.exe",
				"apexcode-cef.dll",
				"apexcode-helper.exe",
				"libcef.dll",
				filepath.Join("locales", "en-US.pak"),
				filepath.Join("helpers", "checksums.json"),
				"uninstall.ps1",
				".apex-installed",
			} {
				if !exists(filepath.Join(installDir, rel)) {
					t.Fatalf("missing canary installed file %s", rel)
				}
			}
			if !exists(filepath.Join(startMenu, "ApexCode Canary.lnk")) || !exists(filepath.Join(desktop, "ApexCode Canary.lnk")) {
				t.Fatalf("missing Canary shortcuts")
			}
			if exists(filepath.Join(startMenu, "ApexCode.lnk")) {
				t.Fatalf("canary install wrote active shortcut")
			}

			code, out = runPSScript(t, r, uninstallScript, env,
				"-Channel", "canary",
				"-InstallDir", installDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
				"-PurgeState",
			)
			if code != 0 {
				t.Fatalf("uninstall canary failed (%d):\n%s", code, out)
			}
			if exists(installDir) || exists(filepath.Join(startMenu, "ApexCode Canary.lnk")) || exists(filepath.Join(desktop, "ApexCode Canary.lnk")) {
				t.Fatalf("canary uninstall left files or shortcuts behind")
			}
			if exists(filepath.Dir(canaryState)) {
				t.Fatalf("canary -PurgeState did not remove %s", filepath.Dir(canaryState))
			}
			if !exists(activeState) {
				t.Fatalf("canary -PurgeState touched active state %s", activeState)
			}
		})

		t.Run("bin-compat-and-side-by-side/"+r.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := isolatedWinEnv(root)
			must(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))

			srcDir := filepath.Join(root, "bin-src")
			binPath := filepath.Join(srcDir, "apexcode.exe")
			write(t, binPath, "fake-bin")
			write(t, filepath.Join(srcDir, "apexcode-cef.dll"), "fake-dll")
			write(t, filepath.Join(srcDir, "apexcode-helper.exe"), "fake-helper")
			write(t, filepath.Join(srcDir, "libcef.dll"), "fake-libcef")
			write(t, filepath.Join(srcDir, "locales", "en-US.pak"), "fake-locale")
			write(t, filepath.Join(srcDir, "helpers", "checksums.json"), "{}\n")
			write(t, filepath.Join(srcDir, "unrelated.txt"), "do-not-copy")

			activeDir := filepath.Join(root, "active-dir")
			canaryDir := filepath.Join(root, "canary-dir")
			startMenu := filepath.Join(root, "startmenu")
			desktop := filepath.Join(root, "desktop")

			code, out := runPSScript(t, r, installScript, env,
				"-Channel", "active",
				"-Bin", binPath,
				"-InstallDir", activeDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("install active -Bin failed (%d):\n%s", code, out)
			}
			code, out = runPSScript(t, r, installScript, env,
				"-Channel", "canary",
				"-Bin", binPath,
				"-InstallDir", canaryDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("install canary -Bin failed (%d):\n%s", code, out)
			}

			for _, check := range []struct {
				dir string
				exe string
			}{
				{activeDir, "ApexCode.exe"},
				{canaryDir, "ApexCode Canary.exe"},
			} {
				for _, rel := range []string{check.exe, "apexcode-cef.dll", "apexcode-helper.exe", "libcef.dll", filepath.Join("locales", "en-US.pak"), filepath.Join("helpers", "checksums.json")} {
					if !exists(filepath.Join(check.dir, rel)) {
						t.Fatalf("missing %s in %s", rel, check.dir)
					}
				}
				if exists(filepath.Join(check.dir, "unrelated.txt")) {
					t.Fatalf("unrelated.txt was copied into %s", check.dir)
				}
			}
			if !exists(filepath.Join(startMenu, "ApexCode.lnk")) || !exists(filepath.Join(startMenu, "ApexCode Canary.lnk")) {
				t.Fatalf("side-by-side shortcuts missing")
			}

			code, out = runPSScript(t, r, uninstallScript, env,
				"-Channel", "canary",
				"-InstallDir", canaryDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("uninstall canary failed (%d):\n%s", code, out)
			}
			if exists(canaryDir) || exists(filepath.Join(startMenu, "ApexCode Canary.lnk")) {
				t.Fatalf("canary files left behind")
			}
			if !exists(filepath.Join(activeDir, "ApexCode.exe")) || !exists(filepath.Join(startMenu, "ApexCode.lnk")) {
				t.Fatalf("uninstalling canary affected active install")
			}
		})

		t.Run("ownership-guard-and-defaults/"+r.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := isolatedWinEnv(root)
			must(t, os.MkdirAll(filepath.Join(root, "home"), 0o755))

			unmarkedDir := filepath.Join(root, "user-folder")
			mine := filepath.Join(unmarkedDir, "mine.txt")
			write(t, mine, "keep-me")
			fakeBin := filepath.Join(root, "fake.exe")
			write(t, fakeBin, "exe")
			startMenu := filepath.Join(root, "startmenu")
			desktop := filepath.Join(root, "desktop")

			code, out := runPSScript(t, r, installScript, env,
				"-Channel", "active",
				"-Bin", fakeBin,
				"-InstallDir", unmarkedDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 1 {
				t.Fatalf("unmarked dir install: got exit %d, want 1:\n%s", code, out)
			}
			if b, _ := os.ReadFile(mine); string(b) != "keep-me" {
				t.Fatalf("unmarked dir modified: %q", b)
			}
			if exists(filepath.Join(unmarkedDir, ".apex-installed")) || exists(filepath.Join(startMenu, "ApexCode.lnk")) {
				t.Fatalf("failed preflight wrote marker or shortcut")
			}

			code, out = runPSScript(t, r, uninstallScript, env,
				"-Channel", "active",
				"-InstallDir", unmarkedDir,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("uninstall unmarked dir failed (%d):\n%s", code, out)
			}
			if !exists(mine) {
				t.Fatalf("uninstall deleted user file in unmarked dir")
			}

			activeBundle := makeBundle(t, filepath.Join(root, "b-active"), "ApexCode.exe")
			canaryBundle := makeBundle(t, filepath.Join(root, "b-canary"), "ApexCode Canary.exe")

			code, _ = runPSScript(t, r, installScript, env,
				"-Channel", "canary",
				"-BundleDir", activeBundle,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 1 {
				t.Fatalf("mismatched canary bundle: got exit %d, want 1", code)
			}

			code, _ = runPSScript(t, r, installScript, env,
				"-BundleDir", activeBundle,
				"-Bin", fakeBin,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 64 {
				t.Fatalf("both -BundleDir and -Bin: got exit %d, want 64", code)
			}

			code, out = runPSScript(t, r, installScript, env,
				"-Channel", "active",
				"-BundleDir", activeBundle,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("default active install failed (%d):\n%s", code, out)
			}
			code, out = runPSScript(t, r, installScript, env,
				"-Channel", "canary",
				"-BundleDir", canaryBundle,
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("default canary install failed (%d):\n%s", code, out)
			}
			defActive := filepath.Join(root, "localappdata", "Programs", "ApexCode")
			defCanary := filepath.Join(root, "localappdata", "Programs", "ApexCode Canary")
			if !exists(filepath.Join(defActive, "ApexCode.exe")) || !exists(filepath.Join(defCanary, "ApexCode Canary.exe")) {
				t.Fatalf("default channel install dirs not populated (%s, %s)", defActive, defCanary)
			}

			code, out = runPSScript(t, r, uninstallScript, env,
				"-Channel", "canary",
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("default canary uninstall failed (%d):\n%s", code, out)
			}
			if exists(defCanary) || !exists(filepath.Join(defActive, "ApexCode.exe")) {
				t.Fatalf("default canary uninstall left canary or damaged active")
			}

			code, out = runPSScript(t, r, uninstallScript, env,
				"-Channel", "active",
				"-StartMenuDir", startMenu,
				"-DesktopDir", desktop,
				"-NoUninstallEntry",
			)
			if code != 0 {
				t.Fatalf("default active uninstall failed (%d):\n%s", code, out)
			}
			if exists(defActive) {
				t.Fatalf("default active uninstall left %s behind", defActive)
			}
		})
	}
}
