package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultCodexUsageEndpoint is ChatGPT/Codex's OAuth usage endpoint.
	DefaultCodexUsageEndpoint = "https://chatgpt.com/backend-api/wham/usage"

	// DefaultCodexUsageTimeout bounds best-effort Codex usage probes.
	DefaultCodexUsageTimeout = 4 * time.Second
)

// CodexUsageProbe queries ChatGPT/Codex OAuth usage windows using credentials
// stored in $CODEX_HOME/auth.json (or ~/.codex/auth.json). Access tokens are
// never logged, persisted, or included in returned errors.
type CodexUsageProbe struct {
	CodexHome  string
	Endpoint   string
	HTTPClient *http.Client
	Timeout    time.Duration
	Now        func() time.Time
}

type codexAuthFile struct {
	Tokens *struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	} `json:"tokens"`
}

type codexUsageResponse struct {
	RateLimit *struct {
		Allowed         *bool            `json:"allowed"`
		LimitReached    *bool            `json:"limit_reached"`
		PrimaryWindow   *codexRateWindow `json:"primary_window"`
		SecondaryWindow *codexRateWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

type codexRateWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

// ProbeCodexUsage runs a bounded best-effort usage probe for Codex OAuth accounts.
func ProbeCodexUsage(ctx context.Context, store *Store, codexHome, accountID string) ([]UsageWindow, error) {
	probe := &CodexUsageProbe{CodexHome: codexHome}
	return probe.Probe(ctx, store, accountID)
}

// Probe reads the OAuth access token from codexHome/auth.json, queries the
// Codex usage endpoint, parses primary (5h) and secondary (7d weekly) windows,
// and updates store when non-nil.
func (p *CodexUsageProbe) Probe(ctx context.Context, store *Store, accountID string) ([]UsageWindow, error) {
	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	token, chatgptAccountID, err := readCodexAccessToken(p.CodexHome)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimSpace(p.Endpoint)
	if endpoint == "" {
		endpoint = DefaultCodexUsageEndpoint
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultCodexUsageTimeout
	}
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("quota: build codex usage request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "apex-quota/1.0")
	if chatgptAccountID != "" {
		req.Header.Set("ChatGPT-Account-Id", chatgptAccountID)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("quota: codex usage request failed: %w", err)
	}
	defer resp.Body.Close()

	token = ""

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), now)
		if store != nil {
			store.RecordRateLimit(HarnessCodex, accountID, WildcardFamily, retryAfter, "codex usage 429")
		}
		return nil, fmt.Errorf("quota: codex usage returned 429 (retry after %s)", retryAfter)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("quota: codex usage returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("quota: read codex usage response: %w", err)
	}

	var parsed codexUsageResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("quota: decode codex usage response: %w", err)
	}

	windows := parseCodexUsageWindows(parsed, now)
	if store != nil && len(windows) > 0 {
		store.UpdateWindows(HarnessCodex, accountID, WildcardFamily, windows)
	}
	return windows, nil
}

func readCodexAccessToken(codexHome string) (string, string, error) {
	dir := strings.TrimSpace(codexHome)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("CODEX_HOME"))
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", "", ErrNoCredentials
		}
		dir = filepath.Join(home, ".codex")
	}

	authPath := filepath.Join(dir, "auth.json")
	data, err := os.ReadFile(authPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", ErrNoCredentials
		}
		return "", "", fmt.Errorf("quota: read codex auth: %w", err)
	}

	var auth codexAuthFile
	if err := json.Unmarshal(data, &auth); err != nil {
		return "", "", errors.New("quota: invalid codex auth json")
	}
	if auth.Tokens == nil || strings.TrimSpace(auth.Tokens.AccessToken) == "" {
		return "", "", ErrNoCredentials
	}
	return strings.TrimSpace(auth.Tokens.AccessToken), strings.TrimSpace(auth.Tokens.AccountID), nil
}

func parseCodexUsageWindows(r codexUsageResponse, now time.Time) []UsageWindow {
	if r.RateLimit == nil {
		return nil
	}
	var out []UsageWindow
	if w := r.RateLimit.PrimaryWindow; w != nil {
		name := "5h"
		if w.LimitWindowSeconds >= 6*24*3600 {
			name = "7d"
		}
		var resets time.Time
		if w.ResetAt > 0 {
			resets = time.Unix(w.ResetAt, 0).UTC()
		}
		out = append(out, UsageWindow{
			Name:        name,
			Utilization: normalizeOAuthUtilization(w.UsedPercent),
			ResetsAt:    resets,
			Source:      "codex-oauth",
		})
	}
	if w := r.RateLimit.SecondaryWindow; w != nil {
		name := "7d"
		if w.LimitWindowSeconds > 0 && w.LimitWindowSeconds <= 6*3600 {
			name = "5h"
		}
		var resets time.Time
		if w.ResetAt > 0 {
			resets = time.Unix(w.ResetAt, 0).UTC()
		}
		out = append(out, UsageWindow{
			Name:        name,
			Utilization: normalizeOAuthUtilization(w.UsedPercent),
			ResetsAt:    resets,
			Source:      "codex-oauth",
		})
	}
	exhausted := (r.RateLimit.Allowed != nil && !*r.RateLimit.Allowed) ||
		(r.RateLimit.LimitReached != nil && *r.RateLimit.LimitReached)
	if exhausted {
		bestIdx := -1
		for i, w := range out {
			// Require a future ResetsAt so exhaustion flags never create an unexpirable block.
			if w.ResetsAt.IsZero() || !w.ResetsAt.After(now) {
				continue
			}
			if bestIdx < 0 || w.Utilization > out[bestIdx].Utilization {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			out[bestIdx].Utilization = 1.0
		}
	}
	return out
}
