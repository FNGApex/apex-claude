package shell

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func vibeInterpreterRel() string {
	name := "python"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join("venv", venvBinDir(), name)
}

// uv's entry points use the venv interpreter even when the launcher itself
// is a regular file. Check the interpreter independently on every validation.
func validateVibeInterpreter(dir string) bool {
	return trustedVibeInterpreter(dir, trustedInstallPath)
}

func trustedVibeInterpreter(dir string, trustedHostPath func(string) bool) bool {
	rel := vibeInterpreterRel()
	path := filepath.Join(dir, rel)
	// Unix venvs commonly link to an external Python. Walk the original
	// path so a writable intermediate hop cannot hide behind a safe target.
	if !trustedManagedInstallPath(dir, rel) && (runtime.GOOS == "windows" || !trustedHostPath(path)) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	_, err = exec.LookPath(path)
	return err == nil
}
