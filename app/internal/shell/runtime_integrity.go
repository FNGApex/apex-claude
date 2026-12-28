package shell

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// BundleMovedOrDeletedMessage is shown to users when the running ApexCode application bundle
// or its CEF helper executable has been moved or deleted from disk.
const BundleMovedOrDeletedMessage = "ApexCode was moved or deleted. Please restart it."

// RuntimeBundleStatus reports whether the running ApexCode binary and its CEF helper
// executable are still present on disk at the paths recorded when the app started.
type RuntimeBundleStatus struct {
	Ready       bool   `json:"ready"`
	Error       string `json:"error,omitempty"`
	MissingPath string `json:"missingPath,omitempty"`
}

// RuntimeBundleMonitor snapshots the executable and CEF helper paths present at startup
// and verifies they remain accessible before operations that spawn new Chromium helpers
// (such as Web Audio getUserMedia or embedded browser tabs).
type RuntimeBundleMonitor struct {
	watchPaths []string
	statFn     func(string) (os.FileInfo, error)
}

var (
	defaultBundleMonitorOnce sync.Once
	defaultBundleMonitor     *RuntimeBundleMonitor
)

// DefaultRuntimeBundleMonitor initializes (once, at startup) and returns the process-wide
// RuntimeBundleMonitor for the currently running ApexCode executable.
func DefaultRuntimeBundleMonitor() *RuntimeBundleMonitor {
	defaultBundleMonitorOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			exe = ""
		}
		defaultBundleMonitor = NewRuntimeBundleMonitor(exe, runtime.GOOS, os.Stat)
	})
	return defaultBundleMonitor
}

// NewRuntimeBundleMonitor constructs a monitor for exePath on goos. Only paths that exist
// as regular files at construction time are recorded, so dev builds and unit tests without
// a packaged bundle never false-positive.
func NewRuntimeBundleMonitor(exePath, goos string, statFn func(string) (os.FileInfo, error)) *RuntimeBundleMonitor {
	if statFn == nil {
		statFn = os.Stat
	}
	m := &RuntimeBundleMonitor{statFn: statFn}
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return m
	}

	addIfRegular := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		info, err := statFn(p)
		if err != nil || info == nil || info.IsDir() {
			return
		}
		for _, existing := range m.watchPaths {
			if existing == p {
				return
			}
		}
		m.watchPaths = append(m.watchPaths, p)
	}

	addIfRegular(exePath)

	for _, helper := range expectedHelperCandidates(exePath, goos) {
		addIfRegular(helper)
	}
	return m
}

func expectedHelperCandidates(exePath, goos string) []string {
	exeDir := filepath.Dir(exePath)
	switch goos {
	case "darwin":
		// macOS bundle layout: <App>.app/Contents/MacOS/<exe>
		// Helper layout:       <App>.app/Contents/Frameworks/<App> Helper.app/Contents/MacOS/<App> Helper
		if filepath.Base(exeDir) == "MacOS" {
			contentsDir := filepath.Dir(exeDir)
			if filepath.Base(contentsDir) == "Contents" {
				bundleDir := filepath.Dir(contentsDir)
				bundleBase := filepath.Base(bundleDir)
				if strings.HasSuffix(bundleBase, ".app") && len(bundleBase) > len(".app") {
					appName := strings.TrimSuffix(bundleBase, ".app")
					helperName := appName + " Helper"
					return []string{
						filepath.Join(contentsDir, "Frameworks", helperName+".app", "Contents", "MacOS", helperName),
					}
				}
			}
		}
		return nil
	case "windows":
		return []string{
			filepath.Join(exeDir, "apexcode-helper.exe"),
		}
	default:
		return []string{
			filepath.Join(exeDir, "apexcode-helper"),
		}
	}
}

// WatchPaths returns a copy of the startup-snapshotted paths checked by Check.
func (m *RuntimeBundleMonitor) WatchPaths() []string {
	if m == nil || len(m.watchPaths) == 0 {
		return nil
	}
	out := make([]string, len(m.watchPaths))
	copy(out, m.watchPaths)
	return out
}

// Check verifies every startup-snapshotted executable/helper path still exists on disk.
func (m *RuntimeBundleMonitor) Check() RuntimeBundleStatus {
	if m == nil || len(m.watchPaths) == 0 {
		return RuntimeBundleStatus{Ready: true}
	}
	statFn := m.statFn
	if statFn == nil {
		statFn = os.Stat
	}
	for _, p := range m.watchPaths {
		info, err := statFn(p)
		if err != nil || info == nil || info.IsDir() {
			return RuntimeBundleStatus{
				Ready:       false,
				Error:       BundleMovedOrDeletedMessage,
				MissingPath: p,
			}
		}
	}
	return RuntimeBundleStatus{Ready: true}
}
