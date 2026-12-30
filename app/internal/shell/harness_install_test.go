package shell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"apex/internal/store"
	"apex/internal/swarm"
)

func newInstallRig(t *testing.T) (*loginRig, chan swarm.HostHarness) {
	t.Helper()
	state := installTestDir(t)
	t.Setenv("HOME", state)
	t.Setenv("USERPROFILE", state)
	m := NewHarnessManager(state, nil)
	m.probeAuth = nil
	m.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		t.Error("unexpected installer invocation")
		return nil, errors.New("unexpected installer invocation")
	}
	l := NewHarnessLogins(m)
	events := make(chan swarm.HostHarness, 32)
	l.Start(func(event string, payload any) {
		if event == swarm.EventHarnessChanged {
			events <- payload.(swarm.HostHarness)
		}
	})
	t.Cleanup(l.Close)
	return &loginRig{t: t, stateDir: state, m: m, l: l}, events
}

func installEvent(t *testing.T, events chan swarm.HostHarness, id string, active bool) swarm.HostHarness {
	t.Helper()
	select {
	case h := <-events:
		if h.ID != id || h.Installing != active || (active && (h.Installed || h.LoginSupported || h.InstallError != "")) {
			t.Fatalf("unexpected harness event: %+v", h)
		}
		return h
	case <-time.After(10 * time.Second):
		t.Fatalf("missing %s install event (active=%v)", id, active)
		return swarm.HostHarness{}
	}
}

func mockInstallFile(m *HarnessManager, id string) error {
	s, _ := specByID(id)
	p := filepath.Join(m.installDir(id), s.binRelPath)
	if id == "claude" {
		p = claudeSDKEntryPath(m.installDir(id))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	if id == "vibe" {
		if err := os.WriteFile(filepath.Join(filepath.Dir(p), "vibe-app-server"), []byte("mock"), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(m.installDir(id), vibeInterpreterRel()), []byte("mock"), 0700); err != nil {
			return err
		}
	}
	return os.WriteFile(p, []byte("mock"), 0700)
}

func TestHarnessInstallHostLockScope(t *testing.T) {
	r, _ := newInstallRig(t)
	other := NewHarnessManager(r.stateDir, nil)
	other.runCmd = r.m.runCmd
	var claimed context.Context
	r.m.runCmd = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		if claimed != nil {
			t.Fatal("reused the host lock for another install")
		}
		claimed = ctx
		for _, tc := range []struct {
			m          *HarnessManager
			id, source string
		}{
			{other, "codex", ""},
			{r.m, "claude", ""},
			{r.m, "codex", " "},
			{r.m, "codex", "untrusted"},
		} {
			if _, err := tc.m.InstallHarness(ctx, tc.id, tc.source); err != swarm.HarnessInstallPermissions {
				t.Fatalf("unexpected host lock reuse for %s with source %q: %v", tc.id, tc.source, err)
			}
		}
		return nil, mockInstallFile(r.m, "codex")
	}
	if err := r.m.installOnHost(t.Context(), "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.InstallHarness(claimed, "codex", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("reused a released lock: %v", err)
	}
}

func TestHarnessInstallRejectsUnsafeVibeInterpreter(t *testing.T) {
	r, events := newInstallRig(t)
	dir := r.m.installDir("vibe")
	python := filepath.Join(dir, vibeInterpreterRel())
	r.m.runCmd = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "venv" {
			return nil, mockInstallFile(r.m, "vibe")
		}
		// Keep the regular launcher intact. Replace only its interpreter.
		if err := os.Remove(python); err != nil {
			return nil, err
		}
		if runtime.GOOS == "windows" {
			return nil, os.Mkdir(python, 0700)
		}
		shared := filepath.Join(dir, "shared")
		if err := os.Mkdir(shared, 0700); err != nil {
			return nil, err
		}
		if err := os.Chmod(shared, 0777); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(shared, "python"), []byte("mock"), 0700); err != nil {
			return nil, err
		}
		return nil, os.Symlink("../../shared/python", python)
	}
	if err := r.l.InstallHarness("vibe"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "vibe", true)
	if h := installEvent(t, events, "vibe", false); h.Installed || h.InstallError != swarm.HarnessInstallPermissions.Error() || len(h.Accounts) != 0 {
		t.Fatalf("unsafe interpreter published: %+v", h)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed install left behind: %v", err)
	}
}

func TestHarnessInstallIndependent(t *testing.T) {
	r, events := newInstallRig(t)
	if !r.l.List().InstallSupported {
		t.Fatal("missing install capability")
	}
	for _, id := range []string{"", "Codex", "codex ", "../agy", "foo", "vibe\x00", "claude.exe"} {
		if err := r.l.InstallHarness(id); err != swarm.HarnessInstallUnknown {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	release, partial := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	r.m.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls.Add(1)
		id := filepath.Base(args[2])
		spec, ok := specByID(id)
		if !ok || name != "npm" || args[1] != "--prefix" || args[2] != r.m.installDir(id) || args[len(args)-1] != spec.npmPackage {
			return nil, errors.New("unexpected package or destination")
		}
		if err := mockInstallFile(r.m, id); err != nil {
			return nil, err
		}
		if id == "codex" {
			close(partial)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return nil, nil
	}
	if err := r.l.InstallHarness("codex"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "codex", true)
	select {
	case <-partial:
	case <-time.After(5 * time.Second):
		t.Fatal("installer did not start")
	}
	if err := r.l.InstallHarness("codex"); err != nil {
		t.Fatal(err)
	}
	if h := r.harness("codex"); !h.Installing || h.Installed || h.BinPath != "" {
		t.Fatalf("partial: %+v", h)
	}
	if _, err := r.m.ResolveAccountLaunch("codex", ""); !errors.Is(err, ErrHarnessNotInstalled) {
		t.Fatalf("partial launch: %v", err)
	}
	if err := r.l.InstallHarness("claude"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "claude", true)
	if h := installEvent(t, events, "claude", false); !h.Installed || h.InstallError != "" {
		t.Fatalf("Claude: %+v", h)
	}
	close(release)
	if h := installEvent(t, events, "codex", false); !h.Installed || h.InstallError != "" {
		t.Fatalf("Codex: %+v", h)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d invocations", calls.Load())
	}
	for _, id := range []string{"claude", "codex"} {
		h := r.harness(id)
		if !h.Installed || h.Installing || len(h.Accounts) != 1 || h.ActiveAccountID != h.Accounts[0].ID {
			t.Fatalf("bad registry: %+v", h)
		}
		if err := r.l.InstallHarness(id); err != swarm.HarnessInstallAlreadyInstalled {
			t.Fatalf("reinstall: %v", err)
		}
		if _, err := r.l.AddAccount(id, "Work"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHarnessInstallRetry(t *testing.T) {
	r, events := newInstallRig(t)
	for i, want := range []string{swarm.HarnessInstallFailed.Error(), swarm.HarnessInstallFailed.Error(), swarm.HarnessInstallNeedsNode.Error(), swarm.HarnessInstallTimedOut.Error(), ""} {
		r.m.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if err := mockInstallFile(r.m, "grok"); err != nil {
				return nil, err
			}
			switch i {
			case 0:
				return []byte(mockToken), fmt.Errorf("%s: %w", r.stateDir, swarm.HarnessError(mockToken))
			case 1:
				panic(mockToken)
			case 2:
				return []byte(mockToken), swarm.HarnessInstallNeedsNode
			case 3:
				<-ctx.Done()
			}
			return nil, nil
		}
		r.l.installTimeout = time.Minute
		if i == 3 {
			r.l.installTimeout = 100 * time.Millisecond
		}
		if err := r.l.InstallHarness("grok"); err != nil {
			t.Fatal(err)
		}
		installEvent(t, events, "grok", true)
		h := installEvent(t, events, "grok", false)
		if h.InstallError != want || h.Installed != (want == "") || r.harness("grok").InstallError != want {
			t.Fatalf("attempt %d: %+v", i, h)
		}
		if want != "" {
			if _, err := os.Stat(r.m.installDir("grok")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("leftover: %v", err)
			}
		}
	}
}

func TestHarnessInstallClose(t *testing.T) {
	r, events := newInstallRig(t)
	started := make(chan struct{})
	r.m.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != "uv" {
			return nil, errors.New("expected uv")
		}
		if err := mockInstallFile(r.m, "vibe"); err != nil {
			return nil, err
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := r.l.InstallHarness("vibe"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "vibe", true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing uv invocation")
	}
	r.l.Close()
	if err := r.l.InstallHarness("vibe"); err != swarm.HarnessInstallClosed {
		t.Fatal(err)
	}
	if h := r.harness("vibe"); h.Installed || h.Installing || h.InstallError != swarm.HarnessInstallCancelled.Error() {
		t.Fatalf("stale: %+v", h)
	}
	if h, _ := NewHarnessManager(r.stateDir, nil).harnessInstall("vibe"); h.Installed {
		t.Fatal("partial install after restart")
	}
}

func TestHarnessInstallPath(t *testing.T) {
	r, _ := newInstallRig(t)
	bin := t.TempDir()
	for _, id := range []string{"codex", "vibe", "grok", "agy", "claude"} {
		if runtime.GOOS == "windows" {
			id += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, id), nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, h := range r.l.List().Harnesses {
		if h.OnPath != (h.ID != "claude") || h.Installed || h.LoginSupported || h.BinPath != "" {
			t.Fatalf("PATH detection: %+v", h)
		}
	}
	for tool, want := range map[string]swarm.HarnessError{"npm": swarm.HarnessInstallNeedsNode, "uv": swarm.HarnessInstallNeedsUV, "sh": swarm.HarnessInstallNeedsCurl, "powershell.exe": swarm.HarnessInstallNeedsPowerShell, "other": swarm.HarnessInstallFailed} {
		if _, err := (harnessTools{trusted: trustedInstallPath}).hostInstallerCommand(tool); err != want {
			t.Errorf("%s: %v", tool, err)
		}
	}
}

func TestHarnessInstallRefusesLinks(t *testing.T) {
	for _, part := range []string{"bin", "bin/agy", "bin/agy/node_modules"} {
		t.Run(part, func(t *testing.T) {
			r, events := newInstallRig(t)
			link := filepath.Join(r.m.root, part)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			if err := linkDir(outside, link); err != nil {
				t.Skip(err)
			}
			if err := r.l.InstallHarness("agy"); err != nil {
				t.Fatal(err)
			}
			installEvent(t, events, "agy", true)
			if h := installEvent(t, events, "agy", false); h.Installed || h.InstallError != swarm.HarnessInstallPermissions.Error() {
				t.Fatalf("link: %+v", h)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatal("wrote through link")
			}
		})
	}
}

func TestHarnessInstallFailedCleanup(t *testing.T) {
	r, events := newInstallRig(t)
	r.m.runCmd = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		// Simulate an installer replacing its own directory. Cleanup must leave the replacement alone.
		dir := r.m.installDir("agy")
		if err := os.Rename(dir, dir+"-old"); err != nil {
			return nil, err
		}
		if err := mockInstallFile(r.m, "agy"); err != nil {
			return nil, err
		}
		return nil, errors.New(mockToken)
	}
	if err := r.l.InstallHarness("agy"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "agy", true)
	if h := installEvent(t, events, "agy", false); h.Installed || h.InstallError != swarm.HarnessInstallFailed.Error() {
		t.Fatalf("replacement: %+v", h)
	}
	if _, err := os.Stat(filepath.Join(r.m.installDir("agy"), "agy")); err != nil {
		t.Fatal(err)
	}
	if h, _ := NewHarnessManager(r.stateDir, nil).harnessInstall("agy"); h.Installed {
		t.Fatal("replacement became installed on restart")
	}
}

// A real process tree, using only the test executable and a temporary file lock.
func TestHarnessInstallerProcessTree(t *testing.T) {
	const mode = "APEX_TEST_INSTALL_PROCESS"
	switch os.Getenv(mode) {
	case "child":
		lock, err := store.Lock("child.lock", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		if err := os.WriteFile("ready", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		return
	case "parent":
		t.Setenv(mode, "child")
		if err := exec.Command(os.Args[0], "-test.run=^TestHarnessInstallerProcessTree$").Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHarnessInstallerProcessTree$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), mode+"=parent")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runInstallProcess(ctx, cmd) }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("process exited early: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	lock, err := store.Lock(filepath.Join(dir, "child.lock"), 2*time.Second)
	if err != nil {
		t.Fatal("installer descendant survived cancellation")
	}
	lock.Release()
}
