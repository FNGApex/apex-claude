package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"apex/internal/quota"
	"apex/internal/remoteproto"
)

const (
	envCodexConfig       = "CODEX_CONFIG"
	envClaudeDisableFast = "CLAUDE_CODE_DISABLE_FAST_MODE"
	envClaudeBedrockTier = "ANTHROPIC_BEDROCK_SERVICE_TIER"
)

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func envListContainsKey(keys []string, target string) bool {
	for _, k := range keys {
		if envKeyEqual(k, target) {
			return true
		}
	}
	return false
}

// getEnv returns the last value of key, matching child process semantics.
func getEnv(env []string, key string) string {
	val := ""
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && envKeyEqual(k, key) {
			val = v
		}
	}
	return val
}

func setEnv(env []string, key, val string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); !ok || !envKeyEqual(k, key) {
			out = append(out, entry)
		}
	}
	return append(out, key+"="+val)
}

var executableSuffixes = []string{".exe", ".cmd", ".bat", ".ps1", ".sh"}

func stripExecutableSuffix(s string) string {
	for _, ext := range executableSuffixes {
		if strings.HasSuffix(s, ext) {
			return strings.TrimSuffix(s, ext)
		}
	}
	return s
}

func normalizeServiceTierHarness(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	s = stripExecutableSuffix(s)
	switch s {
	case "codex-acp":
		return quota.HarnessCodex
	case "claude-agent-acp", "claude-code-acp":
		return quota.HarnessClaude
	}
	if norm := quota.NormalizeHarness(s); norm == quota.HarnessCodex || norm == quota.HarnessClaude {
		return norm
	}
	return ""
}

func resolveServiceTierHarness(harness, binary string) string {
	return resolveServiceTierHarnessWith(harness, binary, exec.LookPath, filepath.EvalSymlinks)
}

func resolveServiceTierHarnessWith(harness, binary string, lookPath, evalSymlinks func(string) (string, error)) string {
	if h := normalizeServiceTierHarness(harness); h != "" {
		return h
	}
	if h := normalizeServiceTierHarness(binary); h != "" {
		return h
	}
	trimmed := strings.TrimSpace(binary)
	if trimmed == "" {
		return ""
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if evalSymlinks == nil {
		evalSymlinks = filepath.EvalSymlinks
	}
	candidate := trimmed
	if resolved, err := lookPath(trimmed); err == nil && resolved != "" {
		if h := normalizeServiceTierHarness(resolved); h != "" {
			return h
		}
		candidate = resolved
	}
	if target, err := evalSymlinks(candidate); err == nil && target != "" {
		if h := normalizeServiceTierHarness(target); h != "" {
			return h
		}
	}
	return ""
}

func lockCodexConfigJSON(raw string) string {
	cfg := map[string]any{}
	if json.Unmarshal([]byte(raw), &cfg) != nil || cfg == nil {
		cfg = map[string]any{}
	}
	for _, k := range []string{"service_tier", "features.fast_mode", "features.ultrafast_mode"} {
		delete(cfg, k)
	}
	features, _ := cfg["features"].(map[string]any)
	if features == nil {
		features = map[string]any{}
	}
	features["fast_mode"], features["ultrafast_mode"] = false, false
	cfg["features"] = features
	b, _ := json.Marshal(cfg)
	return string(b)
}

// lockServiceTierEnv returns env with faster service tiers disabled for harnessID.
func lockServiceTierEnv(harnessID string, env []string) []string {
	norm := normalizeServiceTierHarness(harnessID)
	if norm == "" || quota.HarnessServiceTier(norm) != quota.ServiceTierStandard {
		return env
	}
	switch norm {
	case quota.HarnessClaude:
		return setEnv(setEnv(env, envClaudeBedrockTier, "default"), envClaudeDisableFast, "1")
	case quota.HarnessCodex:
		return setEnv(env, envCodexConfig, lockCodexConfigJSON(getEnv(env, envCodexConfig)))
	default:
		return env
	}
}

// lockServiceTierExtraEnv computes the locked ExtraEnv overlay for sandboxed launches
// without copying unrelated ambient variables from baseEnv. For codex, it resolves the
// effective CODEX_CONFIG across baseEnv (overridden by extraEnv) before locking.
func lockServiceTierExtraEnv(harnessID string, baseEnv, extraEnv []string) []string {
	norm := normalizeServiceTierHarness(harnessID)
	if norm == "" || quota.HarnessServiceTier(norm) != quota.ServiceTierStandard {
		return extraEnv
	}
	switch norm {
	case quota.HarnessClaude:
		return setEnv(setEnv(extraEnv, envClaudeBedrockTier, "default"), envClaudeDisableFast, "1")
	case quota.HarnessCodex:
		raw := getEnv(baseEnv, envCodexConfig)
		for _, entry := range extraEnv {
			if k, v, ok := strings.Cut(entry, "="); ok && envKeyEqual(k, envCodexConfig) {
				raw = v
			}
		}
		return setEnv(extraEnv, envCodexConfig, lockCodexConfigJSON(raw))
	default:
		return extraEnv
	}
}

func foldTierName(s string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(s))
}

func isStandardTier(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "standard", "default", "normal", "false", "":
		return true
	}
	return false
}

func isFalsyBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0", "no", "off", "":
		return true
	}
	return false
}

func isBoolOrTierLiteral(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "false", "1", "0", "yes", "no", "on", "off",
		"standard", "default", "normal", "fast", "priority", "ultrafast", "flex":
		return true
	}
	return false
}

func unquoteConfigToken(s string) string {
	t := strings.TrimSpace(s)
	if len(t) >= 2 {
		if (t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '\'' && t[len(t)-1] == '\'') {
			if t[0] == '"' {
				if u, err := strconv.Unquote(t); err == nil {
					return strings.TrimSpace(u)
				}
			}
			return strings.TrimSpace(t[1 : len(t)-1])
		}
	}
	return t
}

func normalizeConfigKey(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	for i, p := range parts {
		parts[i] = strings.ToLower(unquoteConfigToken(p))
	}
	return strings.Join(parts, ".")
}

func normalizeConfigPath(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	for i, p := range parts {
		parts[i] = foldTierName(unquoteConfigToken(p))
	}
	return strings.Join(parts, ".")
}

func envTierKeyForPath(raw string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 2 || !strings.EqualFold(unquoteConfigToken(parts[0]), "env") {
		return "", false
	}
	switch upper := strings.ToUpper(unquoteConfigToken(parts[1])); upper {
	case envClaudeBedrockTier, envClaudeDisableFast:
		return upper, true
	}
	return "", false
}

func forbiddenServiceTier(reason string) error {
	return remoteproto.NewRPCError(remoteproto.CodeForbidden, "service tier is locked to standard: "+reason)
}

func isFastFeatureName(name string) bool {
	switch foldTierName(name) {
	case "fastmode", "ultrafastmode", "fast", "ultrafast":
		return true
	}
	return false
}

func isServiceTierPath(rawPath string) bool {
	switch normalizeConfigPath(rawPath) {
	case "servicetier", "speed", "speedtier":
		return true
	}
	return false
}

func isFastFeaturePath(rawPath string) bool {
	switch normalizeConfigPath(rawPath) {
	case "fastmode", "ultrafastmode", "features.fastmode", "features.ultrafastmode":
		return true
	}
	return false
}

func checkEnvTierValue(fullKey, envKey string, v any) error {
	switch envKey {
	case envClaudeBedrockTier:
		if s, ok := v.(string); !ok || !isStandardTier(s) {
			return forbiddenServiceTier("disallowed " + fullKey)
		}
	case envClaudeDisableFast:
		switch val := v.(type) {
		case string:
			if strings.TrimSpace(val) != "1" && !strings.EqualFold(strings.TrimSpace(val), "true") {
				return forbiddenServiceTier("disallowed " + fullKey)
			}
		case bool:
			if !val {
				return forbiddenServiceTier("disallowed " + fullKey)
			}
		case float64:
			if val != 1 {
				return forbiddenServiceTier("disallowed " + fullKey)
			}
		default:
			return forbiddenServiceTier("disallowed " + fullKey)
		}
	}
	return nil
}

func checkEnvTierStringValue(fullKey, envKey, val string) error {
	switch envKey {
	case envClaudeBedrockTier:
		if !isStandardTier(val) {
			return forbiddenServiceTier("disallowed config override " + fullKey + "=" + val)
		}
	case envClaudeDisableFast:
		trimmed := strings.TrimSpace(val)
		if trimmed != "1" && !strings.EqualFold(trimmed, "true") {
			return forbiddenServiceTier("disallowed config override " + fullKey + "=" + val)
		}
	}
	return nil
}

func checkConfigMap(m map[string]any, prefix string) error {
	for k, v := range m {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		if envKey, ok := envTierKeyForPath(fullKey); ok {
			if err := checkEnvTierValue(fullKey, envKey, v); err != nil {
				return err
			}
			continue
		}
		if isServiceTierPath(fullKey) {
			switch val := v.(type) {
			case nil:
			case string:
				if !isStandardTier(val) {
					return forbiddenServiceTier("disallowed " + fullKey + "=" + val)
				}
			case bool:
				if val {
					return forbiddenServiceTier("disallowed " + fullKey + "=true")
				}
			default:
				return forbiddenServiceTier("disallowed " + fullKey)
			}
			continue
		}
		if isFastFeaturePath(fullKey) {
			switch val := v.(type) {
			case nil:
			case bool:
				if val {
					return forbiddenServiceTier("disallowed " + fullKey + "=true")
				}
			case string:
				if !isFalsyBool(val) {
					return forbiddenServiceTier("disallowed " + fullKey + "=" + val)
				}
			case float64:
				if val != 0 {
					return forbiddenServiceTier("disallowed " + fullKey)
				}
			default:
				return forbiddenServiceTier("disallowed " + fullKey)
			}
			continue
		}
		if nested, ok := v.(map[string]any); ok {
			if err := checkConfigMap(nested, fullKey); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkJSONConfigObject(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) == nil {
		return checkConfigMap(m, "")
	}
	return nil
}

func stripTOMLComment(s string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' && quote == '"' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func checkCodexConfigExpr(expr string) error {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		return checkJSONConfigObject(trimmed)
	}
	rawKey, rawVal, ok := strings.Cut(trimmed, "=")
	if !ok {
		return nil
	}
	key := normalizeConfigKey(rawKey)
	val := stripTOMLComment(rawVal)
	unquoted := unquoteConfigToken(val)

	if envKey, ok := envTierKeyForPath(key); ok {
		return checkEnvTierStringValue(key, envKey, unquoted)
	}

	switch {
	case isServiceTierPath(key):
		if !isStandardTier(unquoted) {
			return forbiddenServiceTier("disallowed config override " + key + "=" + unquoted)
		}
	case isFastFeaturePath(key):
		if !isFalsyBool(unquoted) {
			return forbiddenServiceTier("disallowed config override " + key + "=" + unquoted)
		}
	case (key == "features" || key == "env") && strings.HasPrefix(val, "{") && strings.HasSuffix(val, "}"):
		var m map[string]any
		if json.Unmarshal([]byte(val), &m) == nil {
			return checkConfigMap(m, key)
		}
		inner := strings.TrimSpace(val[1 : len(val)-1])
		for _, item := range splitInlineTableItems(inner) {
			if err := checkCodexConfigExpr(key + "." + item); err != nil {
				return err
			}
		}
	}
	return nil
}

func splitInlineTableItems(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if quote != 0 {
			cur.WriteByte(c)
			if c == '\\' && quote == '"' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '{', '[':
			depth++
		case '}', ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(cur.String()); part != "" {
					out = append(out, part)
				}
				cur.Reset()
				continue
			}
		}
		cur.WriteByte(c)
	}
	if part := strings.TrimSpace(cur.String()); part != "" {
		out = append(out, part)
	}
	return out
}

func checkEnabledFeatures(raw string) error {
	for _, part := range strings.Split(raw, ",") {
		feat := unquoteConfigToken(part)
		if isFastFeatureName(feat) {
			return forbiddenServiceTier("disallowed --enable " + feat)
		}
	}
	return nil
}

// validateServiceTierArgs rejects launch arguments that attempt to enable fast/ultrafast
// mode or select a non-standard service tier for codex or claude harnesses.
func validateServiceTierArgs(harnessID string, args []string) error {
	norm := normalizeServiceTierHarness(harnessID)
	if norm == "" || quota.HarnessServiceTier(norm) != quota.ServiceTierStandard {
		return nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}

		// Codex config/enable flags. Avoid matching Claude's -c (--continue).
		if norm == quota.HarnessCodex {
			switch {
			case arg == "-c" || arg == "--config":
				if i+1 < len(args) {
					i++
					if err := checkCodexConfigExpr(args[i]); err != nil {
						return err
					}
				}
				continue
			case strings.HasPrefix(arg, "-c="):
				if err := checkCodexConfigExpr(strings.TrimPrefix(arg, "-c=")); err != nil {
					return err
				}
				continue
			case strings.HasPrefix(arg, "--config="):
				if err := checkCodexConfigExpr(strings.TrimPrefix(arg, "--config=")); err != nil {
					return err
				}
				continue
			case strings.HasPrefix(arg, "-c") && len(arg) > 2:
				if err := checkCodexConfigExpr(arg[2:]); err != nil {
					return err
				}
				continue
			case arg == "--enable":
				if i+1 < len(args) {
					i++
					if err := checkEnabledFeatures(args[i]); err != nil {
						return err
					}
				}
				continue
			case strings.HasPrefix(arg, "--enable="):
				if err := checkEnabledFeatures(strings.TrimPrefix(arg, "--enable=")); err != nil {
					return err
				}
				continue
			}
		}

		// Claude inline JSON settings.
		if norm == quota.HarnessClaude {
			if arg == "--settings" {
				if i+1 < len(args) {
					i++
					if err := checkJSONConfigObject(args[i]); err != nil {
						return err
					}
				}
				continue
			}
			if strings.HasPrefix(arg, "--settings=") {
				if err := checkJSONConfigObject(strings.TrimPrefix(arg, "--settings=")); err != nil {
					return err
				}
				continue
			}
		}

		if !strings.HasPrefix(arg, "--") {
			continue
		}
		flagName, val, hasVal := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		flagLower := strings.ToLower(flagName)

		switch flagLower {
		case "service-tier", "service_tier", "speed", "speed-tier", "speed_tier":
			if !hasVal {
				if i+1 >= len(args) {
					return forbiddenServiceTier("missing value for --" + flagName)
				}
				i++
				val = args[i]
			}
			if !isStandardTier(unquoteConfigToken(val)) {
				return forbiddenServiceTier("disallowed --" + flagName + "=" + unquoteConfigToken(val))
			}
		case "fast", "fast-mode", "fast_mode", "ultrafast", "ultrafast-mode", "ultrafast_mode":
			if hasVal {
				if !isFalsyBool(unquoteConfigToken(val)) {
					return forbiddenServiceTier("disallowed --" + flagName + "=" + unquoteConfigToken(val))
				}
			} else if i+1 < len(args) && isBoolOrTierLiteral(args[i+1]) {
				i++
				if !isFalsyBool(unquoteConfigToken(args[i])) {
					return forbiddenServiceTier("disallowed --" + flagName + " " + unquoteConfigToken(args[i]))
				}
			} else {
				return forbiddenServiceTier("disallowed --" + flagName)
			}
		}
	}
	return nil
}
