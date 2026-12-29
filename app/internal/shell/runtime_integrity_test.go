package shell

import (
	"os"
	"path/filepath"
	"testing"
)

func writeRegularFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestRuntimeBundleMonitorDarwinBundle(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "ApexCode Canary.app")
	exe := filepath.Join(bundle, "Contents", "MacOS", "apexcode-canary")
	helper := filepath.Join(bundle, "Contents", "Frameworks", "ApexCode Canary Helper.app", "Contents", "MacOS", "ApexCode Canary Helper")
	writeRegularFile(t, exe)
	writeRegularFile(t, helper)

	mon := NewRuntimeBundleMonitor(exe, "darwin", os.Stat)
	if got := len(mon.WatchPaths()); got != 2 {
		t.Fatalf("WatchPaths count = %d (%v), want 2", got, mon.WatchPaths())
	}
	if st := mon.Check(); !st.Ready || st.Error != "" {
		t.Fatalf("initial Check = %+v, want Ready", st)
	}

	// Removing only the helper binary must fail Check immediately.
	if err := os.Remove(helper); err != nil {
		t.Fatalf("remove helper: %v", err)
	}
	st := mon.Check()
	if st.Ready || st.Error != BundleMovedOrDeletedMessage || st.MissingPath != helper {
		t.Fatalf("after helper removal Check = %+v, want missing %s", st, helper)
	}

	// Restore helper, then rename the whole .app bundle (simulating user/installer move).
	writeRegularFile(t, helper)
	if st := mon.Check(); !st.Ready {
		t.Fatalf("after restore Check = %+v, want Ready", st)
	}
	moved := bundle + ".moved"
	if err := os.Rename(bundle, moved); err != nil {
		t.Fatalf("rename bundle: %v", err)
	}
	st = mon.Check()
	if st.Ready || st.Error != BundleMovedOrDeletedMessage {
		t.Fatalf("after bundle rename Check = %+v, want not Ready with %q", st, BundleMovedOrDeletedMessage)
	}
}

func TestRuntimeBundleMonitorWindowsAndLinuxHelpers(t *testing.T) {
	cases := []struct {
		goos   string
		exe    string
		helper string
	}{
		{goos: "windows", exe: "ApexCode.exe", helper: "apexcode-helper.exe"},
		{goos: "linux", exe: "apexcode", helper: "apexcode-helper"},
	}

	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, tc.exe)
			helper := filepath.Join(dir, tc.helper)
			writeRegularFile(t, exe)
			writeRegularFile(t, helper)

			mon := NewRuntimeBundleMonitor(exe, tc.goos, os.Stat)
			if st := mon.Check(); !st.Ready {
				t.Fatalf("initial Check = %+v, want Ready", st)
			}
			if err := os.Remove(helper); err != nil {
				t.Fatalf("remove helper: %v", err)
			}
			st := mon.Check()
			if st.Ready || st.Error != BundleMovedOrDeletedMessage || st.MissingPath != helper {
				t.Fatalf("after helper removal Check = %+v, want missing %s", st, helper)
			}
		})
	}
}

func TestRuntimeBundleMonitorDevBinaryWithoutBundle(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "apexcode")
	writeRegularFile(t, exe)

	mon := NewRuntimeBundleMonitor(exe, "darwin", os.Stat)
	if st := mon.Check(); !st.Ready {
		t.Fatalf("dev Check = %+v, want Ready", st)
	}
}
