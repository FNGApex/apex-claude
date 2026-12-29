package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// DefaultAgyUsageTimeout bounds best-effort `agy usage --json` probes.
const DefaultAgyUsageTimeout = 6 * time.Second

// ErrAgyBinaryNotFound is returned when the `agy` binary cannot be located.
var ErrAgyBinaryNotFound = errors.New("quota: agy binary not found")

// AgyUsageProbe invokes `agy usage --json` and records the account's 5-hour
// and weekly utilization windows into a quota.Store.
type AgyUsageProbe struct {
	BinPath string
	Env     []string
	Timeout time.Duration
	// Run overrides command execution for deterministic unit tests.
	Run func(ctx context.Context, bin string, args []string, env []string) ([]byte, error)
}

type agyUsageResponse struct {
	Status  string `json:"status"`
	Command *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []agyUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyUsageGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyUsageBucket `json:"buckets"`
}

type agyUsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
}

// ProbeAgyUsage runs a bounded `agy usage --json` probe and updates store if non-nil.
func ProbeAgyUsage(ctx context.Context, store *Store, binPath, accountID string, env []string) ([]UsageWindow, error) {
	probe := &AgyUsageProbe{
		BinPath: binPath,
		Env:     env,
	}
	return probe.Probe(ctx, store, accountID)
}

// Probe executes `agy usage --json`, parses 5-hour and weekly buckets, and
// stores them under (HarnessAgy, accountID, WildcardFamily).
func (p *AgyUsageProbe) Probe(ctx context.Context, store *Store, accountID string) ([]UsageWindow, error) {
	bin := strings.TrimSpace(p.BinPath)
	if bin == "" && p.Run == nil {
		resolved, err := exec.LookPath("agy")
		if err != nil {
			return nil, ErrAgyBinaryNotFound
		}
		bin = resolved
	}

	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultAgyUsageTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"usage", "--json"}
	var (
		raw []byte
		err error
	)
	if p.Run != nil {
		raw, err = p.Run(probeCtx, bin, args, p.Env)
	} else {
		cmd := exec.CommandContext(probeCtx, bin, args...)
		hideWindow(cmd)
		if len(p.Env) > 0 {
			cmd.Env = p.Env
		}
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		err = cmd.Run()
		raw = stdout.Bytes()
	}
	if err != nil {
		return nil, fmt.Errorf("quota: agy usage failed: %w", err)
	}

	windows, err := parseAgyUsageJSON(raw)
	if err != nil {
		return nil, err
	}
	if store != nil && len(windows) > 0 {
		store.UpdateWindows(HarnessAgy, accountID, WildcardFamily, windows)
	}
	return windows, nil
}

func parseAgyUsageJSON(raw []byte) ([]UsageWindow, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("quota: empty agy usage output")
	}
	// Tolerate any leading non-JSON warning lines before the JSON object.
	if idx := bytes.IndexByte(trimmed, '{'); idx > 0 {
		trimmed = trimmed[idx:]
	}
	var parsed agyUsageResponse
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, fmt.Errorf("quota: decode agy usage json: %w", err)
	}
	if parsed.Command == nil || parsed.Command.Data == nil || len(parsed.Command.Data.Groups) == 0 {
		return nil, errors.New("quota: agy usage response missing quota groups")
	}

	// Prefer the native "Gemini Models" group; fall back to the first group with buckets.
	var selected *agyUsageGroup
	for i := range parsed.Command.Data.Groups {
		g := &parsed.Command.Data.Groups[i]
		if strings.Contains(strings.ToLower(g.Name), "gemini") && len(g.Buckets) > 0 {
			selected = g
			break
		}
	}
	if selected == nil {
		for i := range parsed.Command.Data.Groups {
			if len(parsed.Command.Data.Groups[i].Buckets) > 0 {
				selected = &parsed.Command.Data.Groups[i]
				break
			}
		}
	}
	if selected == nil {
		return nil, nil
	}

	var out []UsageWindow
	for _, b := range selected.Buckets {
		winName := normalizeAgyWindowName(b.Window, b.ID, b.Name)
		if winName == "" {
			continue
		}
		rem := clamp01(b.RemainingFraction)
		out = append(out, UsageWindow{
			Name:        winName,
			Utilization: clamp01(1.0 - rem),
			ResetsAt:    parseRFC3339(b.ResetTime),
			Source:      "agy-cli",
		})
	}
	return out, nil
}

func normalizeAgyWindowName(window, id, name string) string {
	w := strings.ToLower(strings.TrimSpace(window))
	switch w {
	case "5h", "5_hour", "five_hour", "5-hour":
		return "5h"
	case "weekly", "7d", "7_day", "seven_day", "week":
		return "7d"
	}
	combined := strings.ToLower(id + " " + name)
	switch {
	case strings.Contains(combined, "5h") || strings.Contains(combined, "five hour") || strings.Contains(combined, "5-hour"):
		return "5h"
	case strings.Contains(combined, "weekly") || strings.Contains(combined, "7d") || strings.Contains(combined, "week"):
		return "7d"
	default:
		return w
	}
}
