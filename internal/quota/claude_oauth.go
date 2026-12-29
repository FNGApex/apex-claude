package quota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultClaudeOAuthEndpoint is Anthropic's OAuth usage endpoint.
	DefaultClaudeOAuthEndpoint = "https://api.anthropic.com/api/oauth/usage"

	// DefaultClaudeOAuthTimeout bounds best-effort usage probes.
	DefaultClaudeOAuthTimeout = 4 * time.Second

	claudeOAuthBetaHeader = "oauth-2025-04-20"
)

var (
	// ErrNoCredentials is returned when Claude OAuth credentials are absent.
	ErrNoCredentials = errors.New("quota: claude oauth credentials not found")
	// ErrCredentialsExpired is returned when stored OAuth credentials have expired.
	ErrCredentialsExpired = errors.New("quota: claude oauth credentials expired")
)

// ClaudeOAuthProbe queries Anthropic's OAuth usage endpoint using credentials
// from a local Claude Code configuration directory. Access tokens are never
// logged, persisted, or included in returned errors.
type ClaudeOAuthProbe struct {
	ConfigDir  string
	Endpoint   string
	HTTPClient *http.Client
	Timeout    time.Duration
	Now        func() time.Time
}

type claudeCredentialsFile struct {
	ClaudeAIOAuth *claudeOAuthCreds `json:"claudeAiOauth"`
}

type claudeOAuthCreds struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   int64  `json:"expiresAt"`
}

type claudeOAuthUsageResponse struct {
	FiveHour       *claudeOAuthWindow `json:"five_hour"`
	SevenDay       *claudeOAuthWindow `json:"seven_day"`
	SevenDaySonnet *claudeOAuthWindow `json:"seven_day_sonnet"`
	SevenDayOpus   *claudeOAuthWindow `json:"seven_day_opus"`
	ExtraUsage     *claudeExtraUsage  `json:"extra_usage"`
}

type claudeOAuthWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

type claudeExtraUsage struct {
	IsEnabled    bool    `json:"is_enabled"`
	MonthlyLimit float64 `json:"monthly_limit"`
	UsedCredits  float64 `json:"used_credits"`
	Utilization  float64 `json:"utilization"`
}

// ProbeClaudeOAuth runs a best-effort, 4s-bounded usage probe against
// Anthropic's OAuth usage endpoint and updates store if non-nil.
func ProbeClaudeOAuth(ctx context.Context, store *Store, configDir, accountID string) ([]UsageWindow, error) {
	probe := &ClaudeOAuthProbe{ConfigDir: configDir}
	return probe.Probe(ctx, store, accountID)
}

// Probe reads the OAuth access token from configDir (or $CLAUDE_CONFIG_DIR /
// ~/.claude), queries the usage endpoint, parses utilization windows, and
// updates store when non-nil.
func (p *ClaudeOAuthProbe) Probe(ctx context.Context, store *Store, accountID string) ([]UsageWindow, error) {
	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	token, err := readClaudeAccessToken(p.ConfigDir, now)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimSpace(p.Endpoint)
	if endpoint == "" {
		endpoint = DefaultClaudeOAuthEndpoint
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultClaudeOAuthTimeout
	}
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("quota: build claude oauth request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", claudeOAuthBetaHeader)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "apex-quota/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("quota: claude oauth request failed: %w", err)
	}
	defer resp.Body.Close()

	// Clear local reference as soon as request completes.
	token = ""

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), now)
		if store != nil {
			store.RecordRateLimit(HarnessClaude, accountID, WildcardFamily, retryAfter, "claude oauth usage 429")
		}
		return nil, fmt.Errorf("quota: claude oauth usage returned 429 (retry after %s)", retryAfter)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("quota: claude oauth usage returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("quota: read claude oauth response: %w", err)
	}

	var parsed claudeOAuthUsageResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("quota: decode claude oauth response: %w", err)
	}

	accountWindows, sonnetWindows, opusWindows := parseClaudeOAuthWindows(parsed)
	all := make([]UsageWindow, 0, len(accountWindows)+len(sonnetWindows)+len(opusWindows))
	all = append(all, accountWindows...)
	all = append(all, sonnetWindows...)
	all = append(all, opusWindows...)

	if store != nil {
		if len(accountWindows) > 0 {
			store.UpdateWindows(HarnessClaude, accountID, WildcardFamily, accountWindows)
		}
		if len(sonnetWindows) > 0 {
			store.UpdateWindows(HarnessClaude, accountID, "sonnet", sonnetWindows)
		}
		if len(opusWindows) > 0 {
			store.UpdateWindows(HarnessClaude, accountID, "opus", opusWindows)
		}
	}

	return all, nil
}

func readClaudeAccessToken(configDir string, now time.Time) (string, error) {
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", ErrNoCredentials
		}
		dir = filepath.Join(home, ".claude")
	}

	credPath := filepath.Join(dir, ".credentials.json")
	data, err := os.ReadFile(credPath)
	if err != nil {
		if os.IsNotExist(err) {
			if kcData, ok := readClaudeKeychainCredentials(dir); ok {
				data = kcData
			} else {
				return "", ErrNoCredentials
			}
		} else {
			return "", fmt.Errorf("quota: read claude credentials: %w", err)
		}
	}

	var creds claudeCredentialsFile
	if err := json.Unmarshal(data, &creds); err != nil {
		return "", errors.New("quota: invalid claude credentials json")
	}
	if creds.ClaudeAIOAuth == nil || strings.TrimSpace(creds.ClaudeAIOAuth.AccessToken) == "" {
		return "", ErrNoCredentials
	}
	if creds.ClaudeAIOAuth.ExpiresAt > 0 && creds.ClaudeAIOAuth.ExpiresAt <= now.UnixMilli() {
		return "", ErrCredentialsExpired
	}
	return strings.TrimSpace(creds.ClaudeAIOAuth.AccessToken), nil
}

// readClaudeKeychainCredentials attempts a best-effort macOS Keychain lookup
// for Claude Code OAuth credentials when .credentials.json is absent.
// Secrets are never logged or written to disk.
func readClaudeKeychainCredentials(configDir string) ([]byte, bool) {
	if runtime.GOOS != "darwin" {
		return nil, false
	}
	cleanDir := filepath.Clean(configDir)
	home, _ := os.UserHomeDir()
	defaultDir := ""
	if home != "" {
		defaultDir = filepath.Clean(filepath.Join(home, ".claude"))
	}

	services := make([]string, 0, 2)
	if cleanDir != "" && cleanDir != defaultDir {
		sum := sha256.Sum256([]byte(cleanDir))
		services = append(services, "Claude Code-credentials-"+hex.EncodeToString(sum[:])[:8])
	}
	if cleanDir == "" || cleanDir == defaultDir {
		services = append(services, "Claude Code-credentials")
	}

	for _, svc := range services {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		out, err := exec.CommandContext(ctx, "security", "find-generic-password", "-s", svc, "-w").Output()
		cancel()
		trimmed := strings.TrimSpace(string(out))
		if err == nil && strings.HasPrefix(trimmed, "{") {
			return []byte(trimmed), true
		}
	}
	return nil, false
}

func parseClaudeOAuthWindows(r claudeOAuthUsageResponse) (account, sonnet, opus []UsageWindow) {
	if r.FiveHour != nil {
		account = append(account, UsageWindow{
			Name:        "5h",
			Utilization: normalizeOAuthUtilization(r.FiveHour.Utilization),
			ResetsAt:    parseRFC3339(r.FiveHour.ResetsAt),
			Source:      "oauth",
		})
	}
	if r.SevenDay != nil {
		account = append(account, UsageWindow{
			Name:        "7d",
			Utilization: normalizeOAuthUtilization(r.SevenDay.Utilization),
			ResetsAt:    parseRFC3339(r.SevenDay.ResetsAt),
			Source:      "oauth",
		})
	}
	if r.ExtraUsage != nil && r.ExtraUsage.IsEnabled {
		util := r.ExtraUsage.Utilization
		if util == 0 && r.ExtraUsage.MonthlyLimit > 0 && r.ExtraUsage.UsedCredits > 0 {
			util = r.ExtraUsage.UsedCredits / r.ExtraUsage.MonthlyLimit
		}
		account = append(account, UsageWindow{
			Name:        "extra",
			Utilization: normalizeOAuthUtilization(util),
			Source:      "oauth",
		})
	}
	if r.SevenDaySonnet != nil {
		sonnet = append(sonnet, UsageWindow{
			Name:        "7d",
			Utilization: normalizeOAuthUtilization(r.SevenDaySonnet.Utilization),
			ResetsAt:    parseRFC3339(r.SevenDaySonnet.ResetsAt),
			Source:      "oauth",
		})
	}
	if r.SevenDayOpus != nil {
		opus = append(opus, UsageWindow{
			Name:        "7d",
			Utilization: normalizeOAuthUtilization(r.SevenDayOpus.Utilization),
			ResetsAt:    parseRFC3339(r.SevenDayOpus.ResetsAt),
			Source:      "oauth",
		})
	}
	return account, sonnet, opus
}

// Anthropic's OAuth usage endpoint reports utilization as 0..100 percentages;
// values already in [0, 1] are kept as fractions.
func normalizeOAuthUtilization(v float64) float64 {
	if v > 1.0 {
		v = v / 100.0
	}
	return clamp01(v)
}

func parseRFC3339(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseRetryAfter(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 60 * time.Second
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 60 * time.Second
}
