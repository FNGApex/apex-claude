package shell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"apex/internal/swarm"
)

func TestHarnessInstallVibeManagedDiscovery(t *testing.T) {
	r, _ := newInstallRig(t)
	// A trusted PATH directory can still contain a delegated Python executable.
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	uv := mockTool(t, bin, "uv")
	node := mockTool(t, bin, "node")
	mockTool(t, bin, "python"+uvPythonVersion)
	r.m.trustToolPath = func(path string) bool { return path == bin || path == uv || path == node }

	dir := r.m.installDir("vibe")
	python := filepath.Join(dir, vibeInterpreterRel())
	var calls []string
	r.m.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd, err := r.m.hostTools().hostInstallerCommand(name, args...)
		if err != nil {
			return nil, err
		}
		if cmd.Path != uv || !slices.Contains(cmd.Args, "--managed-python") {
			t.Fatalf("unrestricted Python discovery: %q", cmd.Args)
		}
		calls = append(calls, args[0])
		if args[0] == "venv" {
			if err := os.MkdirAll(filepath.Dir(python), 0700); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(python, nil, 0700)
		}
		i := slices.Index(args, "--python")
		if i < 0 || i+1 >= len(args) || args[i+1] != python {
			t.Fatalf("pip did not target the checked interpreter: %q", args)
		}
		return nil, mockInstallFile(r.m, "vibe")
	}
	if err := r.m.installOnHost(t.Context(), "vibe"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"venv", "pip"}) {
		t.Fatalf("unexpected uv calls: %q", calls)
	}
}

func TestHarnessInstallVibePythonPrerequisite(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want swarm.HarnessError
	}{
		{"missing uv", swarm.HarnessInstallNeedsUV, swarm.HarnessInstallNeedsUV},
		{"missing node", swarm.HarnessInstallNeedsNode, swarm.HarnessInstallNeedsNode},
		{"venv failed", errors.New("exit status 1"), swarm.HarnessInstallNeedsPython},
		{"missing interpreter", nil, swarm.HarnessInstallNeedsPython},
		{"pip failed", nil, swarm.HarnessInstallFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, events := newInstallRig(t)
			r.m.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
				if args[0] == "venv" {
					if tc.want == swarm.HarnessInstallFailed {
						return nil, mockInstallFile(r.m, "vibe")
					}
					return []byte("/private/secret"), tc.err
				}
				if tc.want != swarm.HarnessInstallFailed || args[0] != "pip" {
					t.Errorf("unexpected call: %s %q", name, args)
				}
				return nil, errors.New("/private/secret")
			}
			if err := r.l.InstallHarness("vibe"); err != nil {
				t.Fatal(err)
			}
			installEvent(t, events, "vibe", true)
			if h := installEvent(t, events, "vibe", false); h.Installed || h.InstallError != tc.want.Error() {
				t.Fatalf("install result: %+v, want %q", h, tc.want)
			}
		})
	}
}

func TestHarnessInstallVibeUnsafeInterpreterStopsBeforePip(t *testing.T) {
	r, _ := newInstallRig(t)
	dir := r.m.installDir("vibe")
	var calls []string
	r.m.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+args[0])
		python := filepath.Join(dir, vibeInterpreterRel())
		if runtime.GOOS == "windows" {
			return nil, os.MkdirAll(python, 0700)
		}
		if err := os.MkdirAll(filepath.Dir(python), 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(python, nil, 0700); err != nil {
			return nil, err
		}
		return nil, os.Chmod(python, 0777)
	}
	err := r.m.installOnHost(t.Context(), "vibe")
	if err != swarm.HarnessInstallNeedsPython || !slices.Equal(calls, []string{"uv venv"}) {
		t.Fatalf("unsafe venv: calls %q, error %v", calls, err)
	}
}

func TestHarnessInstallVibeInterpreter(t *testing.T) {
	r, _ := newInstallRig(t)
	if err := mockInstallFile(r.m, "vibe"); err != nil {
		t.Fatal(err)
	}
	dir := r.m.installDir("vibe")
	if !validateVibeInterpreter(dir) {
		t.Fatal("rejected managed interpreter")
	}
	name := "python"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	python := filepath.Join(dir, "venv", venvBinDir(), name)
	if err := os.Remove(python); err != nil {
		t.Fatal(err)
	}
	if validateVibeInterpreter(dir) {
		t.Fatal("accepted missing interpreter")
	}
	if err := os.Mkdir(python, 0700); err != nil {
		t.Fatal(err)
	}
	if validateVibeInterpreter(dir) {
		t.Fatal("accepted interpreter directory")
	}
}
