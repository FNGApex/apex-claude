package shell

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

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
