package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const harnessUpdateCheckTimeout = 8 * time.Second

var semverTokenRE = regexp.MustCompile(`(?i)\bv?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?`)

// HarnessUpdateInfo describes the update availability state for one installed managed harness.
type HarnessUpdateInfo struct {
	HarnessID        string `json:"harnessId"`
	InstalledVersion string `json:"installedVersion,omitempty"`
	LatestVersion    string `json:"latestVersion,omitempty"`
	UpdateAvailable  bool   `json:"updateAvailable"`
	CanUpdateInPlace bool   `json:"canUpdateInPlace"`
	Note             string `json:"note,omitempty"`
	CheckedAt        string `json:"checkedAt"`
}

// HarnessUpdateResult reports the outcome of an in-place managed harness update.
type HarnessUpdateResult struct {
	HarnessID       string               `json:"harnessId"`
	PreviousVersion string               `json:"previousVersion,omitempty"`
	NewVersion      string               `json:"newVersion,omitempty"`
	Updated         bool                 `json:"updated"`
	Status          ManagedHarnessStatus `json:"status"`
}

type parsedSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(raw string) (parsedSemver, bool) {
	m := semverTokenRE.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 4 {
		return parsedSemver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return parsedSemver{}, false
	}
	pre := ""
	if len(m) >= 5 {
		pre = m[4]
	}
	return parsedSemver{major: maj, minor: min, patch: pat, pre: pre}, true
}

// extractSemver returns the normalized MAJOR.MINOR.PATCH[-PRERELEASE] token from raw,
// or the trimmed raw string if no semver token is present.
func extractSemver(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	sv, ok := parseSemver(trimmed)
	if !ok {
		return trimmed
	}
	base := fmt.Sprintf("%d.%d.%d", sv.major, sv.minor, sv.patch)
	if sv.pre != "" {
		return base + "-" + sv.pre
	}
	return base
}

// compareSemver compares two version strings.
// Returns -1 if a < b, 0 if a == b, and 1 if a > b.
func compareSemver(a, b string) int {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA || !okB {
		sa := strings.TrimPrefix(strings.TrimSpace(a), "v")
		sb := strings.TrimPrefix(strings.TrimSpace(b), "v")
		if sa == sb {
			return 0
		}
		if sa < sb {
			return -1
		}
		return 1
	}
	if pa.major != pb.major {
		if pa.major < pb.major {
			return -1
		}
		return 1
	}
	if pa.minor != pb.minor {
		if pa.minor < pb.minor {
			return -1
		}
		return 1
	}
	if pa.patch != pb.patch {
		if pa.patch < pb.patch {
			return -1
		}
		return 1
	}
	// Release version > prerelease version when major.minor.patch match.
	if pa.pre == pb.pre {
		return 0
	}
	if pa.pre == "" {
		return 1
	}
	if pb.pre == "" {
		return -1
	}
	if pa.pre < pb.pre {
		return -1
	}
	return 1
}

// isNewerVersion reports whether latest is strictly newer than installed.
func isNewerVersion(installed, latest string) bool {
	lat := strings.TrimSpace(latest)
	if lat == "" {
		return false
	}
	inst := strings.TrimSpace(installed)
	if inst == "" {
		return false
	}
	return compareSemver(inst, lat) < 0
}

// readNPMPackageVersion reads the "version" field from <installDir>/node_modules/<pkg>/package.json.
func readNPMPackageVersion(installDir, npmPackage string) string {
	if installDir == "" || npmPackage == "" {
		return ""
	}
	parts := append([]string{installDir, "node_modules"}, strings.Split(npmPackage, "/")...)
	parts = append(parts, "package.json")
	data, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		return ""
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return ""
	}
	return strings.TrimSpace(pkg.Version)
}

func detectInstalledHarnessVersion(ctx context.Context, spec harnessSpec, installDir, binPath, recordedVersion string) string {
	if spec.npmPackage != "" {
		if v := readNPMPackageVersion(installDir, spec.npmPackage); v != "" {
			return extractSemver(v)
		}
	}
	if v := readPyPackageVersion(installDir, spec.pyPackage); v != "" {
		return extractSemver(v)
	}
	if v := strings.TrimSpace(recordedVersion); v != "" {
		return extractSemver(v)
	}
	if binPath != "" {
		if v := probeBinaryVersion(ctx, binPath); v != "" {
			return extractSemver(v)
		}
	}
	return ""
}

func parseNPMViewVersion(output []byte) string {
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, ok := parseSemver(line); ok {
			return extractSemver(line)
		}
	}
	return strings.TrimSpace(string(output))
}

// CheckHarnessUpdates concurrently checks each installed managed harness against its latest available version.
func (m *HarnessManager) CheckHarnessUpdates(ctx context.Context) []HarnessUpdateInfo {
	if ctx == nil {
		ctx = context.Background()
	}
	statuses := m.ListHarnesses()
	var installed []ManagedHarnessStatus
	for _, st := range statuses {
		if st.Installed {
			installed = append(installed, st)
		}
	}
	if len(installed) == 0 {
		return []HarnessUpdateInfo{}
	}

	results := make([]HarnessUpdateInfo, len(installed))
	var wg sync.WaitGroup
	for i, st := range installed {
		wg.Add(1)
		go func(idx int, status ManagedHarnessStatus) {
			defer wg.Done()
			results[idx] = m.checkSingleHarnessUpdate(ctx, status)
		}(i, st)
	}
	wg.Wait()
	return results
}

func (m *HarnessManager) checkSingleHarnessUpdate(ctx context.Context, status ManagedHarnessStatus) HarnessUpdateInfo {
	checkCtx, cancel := context.WithTimeout(ctx, harnessUpdateCheckTimeout)
	defer cancel()

	checkedAt := m.now().UTC().Format(time.RFC3339)
	spec, ok := specByID(status.ID)
	if !ok {
		return HarnessUpdateInfo{
			HarnessID: status.ID,
			CheckedAt: checkedAt,
			Note:      "Unknown harness",
		}
	}

	installedVer := detectInstalledHarnessVersion(checkCtx, spec, status.InstallDir, status.BinPath, status.Version)
	info := HarnessUpdateInfo{
		HarnessID:        spec.id,
		InstalledVersion: installedVer,
		CanUpdateInPlace: true,
		CheckedAt:        checkedAt,
	}

	switch spec.installKind {
	case "npm", "claude-sdk":
		out, err := m.runCmd(checkCtx, "npm", "view", spec.npmPackage, "version")
		if err != nil {
			info.Note = fmt.Sprintf("Could not query npm registry for %s", spec.npmPackage)
			return info
		}
		latest := parseNPMViewVersion(out)
		info.LatestVersion = latest
		info.UpdateAvailable = isNewerVersion(installedVer, latest)
		if info.UpdateAvailable {
			info.Note = fmt.Sprintf("Update available for %s", spec.npmPackage)
		} else if latest != "" {
			info.Note = "Up to date"
		}
		return info

	case "uv":
		latest, err := m.latestPyPackageVersion(checkCtx, status.InstallDir, spec.pyPackage, installedVer)
		if err != nil {
			info.Note = fmt.Sprintf("Could not check PyPI for %s: %v", spec.pyPackage, err)
			return info
		}
		info.LatestVersion = latest
		info.UpdateAvailable = isNewerVersion(installedVer, latest)
		info.Note = "Up to date"
		if info.UpdateAvailable {
			info.Note = fmt.Sprintf("Update available for %s", spec.pyPackage)
		}
		return info

	case "binary":
		if status.DetectedSource != "" && filepath.Clean(status.DetectedSource) != filepath.Clean(status.BinPath) {
			if srcVer := extractSemver(probeBinaryVersion(checkCtx, status.DetectedSource)); srcVer != "" && isNewerVersion(installedVer, srcVer) {
				info.LatestVersion = srcVer
				info.UpdateAvailable = true
				info.Note = fmt.Sprintf("Newer local %s binary detected; click Update to refresh in-place", spec.id)
				return info
			}
		}
		info.Note = "Managed via official Antigravity CLI installer; click Update to refresh in-place"
		return info

	default:
		info.CanUpdateInPlace = false
		info.Note = fmt.Sprintf("In-place updates not supported for %s", spec.installKind)
		return info
	}
}

// UpdateHarness updates an already-installed managed harness in-place while preserving all accounts and credentials.
func (m *HarnessManager) UpdateHarness(ctx context.Context, harnessID string) (HarnessUpdateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, ok := specByID(harnessID)
	if !ok {
		return HarnessUpdateResult{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
	}
	lock, err := m.lockDesktopInstall(spec.id)
	if err != nil {
		return HarnessUpdateResult{}, err
	}
	defer lock.Release()
	dir := m.installDir(spec.id)

	m.mu.Lock()
	if err := m.reloadLocked(); err != nil {
		m.mu.Unlock()
		return HarnessUpdateResult{}, err
	}
	rec := m.installs[spec.id]
	m.mu.Unlock()

	existingBin := rec.BinPath
	if existingBin != "" {
		if st, err := os.Stat(existingBin); err != nil || st.IsDir() {
			existingBin = ""
		}
	}
	if existingBin == "" {
		existingBin = resolveManagedBin(dir, spec.binRelPath)
	}
	isInstalled := false
	if spec.installKind == "claude-sdk" {
		isInstalled = isClaudeSDKInstalled(dir)
		if isInstalled {
			existingBin = filepath.Join(dir, spec.binRelPath)
		}
	} else if existingBin != "" {
		if st, err := os.Stat(existingBin); err == nil && !st.IsDir() {
			isInstalled = true
		}
	}
	if !isInstalled {
		return HarnessUpdateResult{}, fmt.Errorf("%w: %s", ErrHarnessNotInstalled, spec.name)
	}

	prevVer := detectInstalledHarnessVersion(ctx, spec, dir, existingBin, rec.Version)

	var binPath string
	switch spec.installKind {
	case "claude-sdk":
		if _, err := ensureClaudeSDKBridge(dir); err != nil {
			return HarnessUpdateResult{}, fmt.Errorf("prepare claude-sdk bridge: %w", err)
		}
		out, err := m.runCmd(ctx, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", spec.npmPackage+"@latest")
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return HarnessUpdateResult{}, fmt.Errorf("npm update %s failed: %w (%s)", spec.npmPackage, err, msg)
			}
			return HarnessUpdateResult{}, fmt.Errorf("npm update %s failed: %w", spec.npmPackage, err)
		}
		if st, err := os.Stat(claudeSDKEntryPath(dir)); err != nil || st.IsDir() {
			return HarnessUpdateResult{}, fmt.Errorf("updated package missing SDK entry %s", claudeSDKEntryPath(dir))
		}
		bridgePath, err := ensureClaudeSDKBridge(dir)
		if err != nil {
			return HarnessUpdateResult{}, fmt.Errorf("refresh claude-sdk bridge: %w", err)
		}
		binPath = bridgePath

	case "npm":
		if err := ensureNPMDirPackageJSON(dir, "apexcode-"+spec.id); err != nil {
			return HarnessUpdateResult{}, fmt.Errorf("prepare %s package.json: %w", spec.id, err)
		}
		out, err := m.runCmd(ctx, "npm", "install", "--prefix", dir, "--no-audit", "--no-fund", spec.npmPackage+"@latest")
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return HarnessUpdateResult{}, fmt.Errorf("npm update %s failed: %w (%s)", spec.npmPackage, err, msg)
			}
			return HarnessUpdateResult{}, fmt.Errorf("npm update %s failed: %w", spec.npmPackage, err)
		}
		binPath = resolveManagedBin(dir, spec.binRelPath)
		if binPath == "" {
			return HarnessUpdateResult{}, fmt.Errorf("updated package missing binary under %s", filepath.Join(dir, spec.binRelPath))
		}

	case "uv":
		var err error
		if binPath, err = m.installUVPackage(ctx, spec, dir, true); err != nil {
			return HarnessUpdateResult{}, err
		}

	case "binary":
		if err := m.downloadManagedBinary(ctx, spec, dir); err != nil {
			return HarnessUpdateResult{}, err
		}
		binPath = resolveManagedBin(dir, spec.binRelPath)
		if binPath == "" {
			return HarnessUpdateResult{}, fmt.Errorf("%s updater completed but binary was not found in %s", spec.id, dir)
		}

	default:
		return HarnessUpdateResult{}, fmt.Errorf("unsupported install kind %q", spec.installKind)
	}

	var newVer string
	if spec.npmPackage != "" {
		newVer = extractSemver(readNPMPackageVersion(dir, spec.npmPackage))
	}
	if newVer == "" {
		newVer = extractSemver(readPyPackageVersion(dir, spec.pyPackage))
	}
	if newVer == "" {
		newVer = extractSemver(probeBinaryVersion(ctx, binPath))
	}

	err = m.change(func() error {
		m.installs[spec.id] = persistedHarnessInstall{
			Installed:   true,
			BinPath:     binPath,
			Version:     newVer,
			InstalledAt: m.now().UTC().Format(time.RFC3339),
		}
		return nil
	})
	if err != nil {
		return HarnessUpdateResult{}, err
	}

	list := m.ListHarnesses()
	m.emitChangedWith(list)
	for _, st := range list {
		if st.ID == spec.id {
			return HarnessUpdateResult{
				HarnessID:       spec.id,
				PreviousVersion: prevVer,
				NewVersion:      newVer,
				Updated:         prevVer == "" || newVer == "" || prevVer != newVer,
				Status:          st,
			}, nil
		}
	}
	return HarnessUpdateResult{}, fmt.Errorf("%w: %q", ErrUnknownHarness, harnessID)
}
