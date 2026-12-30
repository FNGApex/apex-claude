package shell

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"apex/internal/swarm"
)

// loginSpec describes a harness's own sign-in command on a machine without a browser. None of them needs a terminal.
// Checked on Linux with codex 0.179.0, claude 2.1.356, grok 1.0.122, vibe 3.2.9 and agy 1.6.5.
type loginSpec struct {
	kind string // a swarm.HarnessPrompt* kind
	// pages are the host and path of every page where this harness lets an operator sign in. Anything else that it
	// prints, such as a callback address, is not shown.
	pages []string
	// query are the parameters that such a page can have, and back is where it may send the browser afterwards. That is
	// never the remote host. Only the Desktop Vibe spec allows a loopback redirect.
	query []string
	back  string
	// files are what a sign-in writes to its directory, the credentials first. The others are optional.
	files []string
	hint  string // shown with the prompt and when nobody finished the sign-in
	// appServer logins are RPCs of vibe-app-server: the only sign-in command of Vibe is a full-screen wizard.
	appServer bool
}

var (
	deviceQuery    = []string{"user_code"}
	authorizeQuery = []string{"client_id", "code_challenge", "code_challenge_method", "redirect_uri", "response_type", "scope", "state"}
)

// Only a local, Desktop browser can send the callback to the right machine.
// Keep this separate from the device-only spec used for paired hosts.
var vibeBrowserLoginSpec = loginSpec{
	pages: []string{"auth.mistral.ai/oauth2/auth"},
	query: append([]string{"nonce", "audience"}, authorizeQuery...),
	back:  "http://127.0.0.1:8766/callback",
}

func vibeBrowserURL(raw string) string {
	if signInURL(raw, vibeBrowserLoginSpec) == "" {
		return ""
	}
	u, _ := url.Parse(raw)
	q := u.Query()
	if q.Get("response_type") != "code" || q.Get("redirect_uri") != vibeBrowserLoginSpec.back ||
		q.Get("code_challenge_method") != "S256" || strings.TrimSpace(q.Get("code_challenge")) == "" ||
		strings.TrimSpace(q.Get("state")) == "" {
		return ""
	}
	return raw
}

var loginSpecs = map[string]loginSpec{
	"codex": {
		kind: swarm.HarnessPromptDeviceCode, pages: []string{"auth.openai.com/codex/device"}, query: deviceQuery, files: []string{"auth.json"},
		hint: "If ChatGPT refuses the code, allow device code sign-in in its security settings, or ask the workspace admin to.",
	},
	"claude": {
		kind: swarm.HarnessPromptPasteCode,
		pages: []string{
			"claude.com/cai/oauth/authorize", "claude.ai/oauth/authorize", "platform.claude.com/oauth/authorize",
			"console.anthropic.com/oauth/authorize",
		},
		query: append([]string{"code"}, authorizeQuery...), back: "https://platform.claude.com/oauth/code/callback",
		files: []string{".credentials.json"}, // and the account's name in .claude.json, see mergeClaudeAccount
	},
	"grok": {
		kind: swarm.HarnessPromptDeviceCode, pages: []string{"accounts.x.ai/oauth2/device"}, query: deviceQuery, files: []string{"auth.json"},
	},
	"vibe": {
		kind: swarm.HarnessPromptDeviceCode, pages: []string{"auth.mistral.ai/oauth2/device/verify"},
		query: deviceQuery, files: []string{"oidc_tokens.json", "auth_mechanism.json"}, appServer: true,
	},
	"agy": {
		kind:  swarm.HarnessPromptPasteCode,
		pages: []string{"accounts.google.com/o/oauth2/auth", "accounts.google.com/o/oauth2/v2/auth"},
		query: append([]string{"access_type", "prompt"}, authorizeQuery...), back: "https://antigravity.google/oauth-callback",
		files: []string{
			filepath.Join("antigravity-cli", "antigravity-oauth-token"),
			filepath.Join("antigravity-cli", "cache", "acp-auth-state.json"),
		},
	},
}

// loginCommand returns the sign-in command of a harness that writes its login to dir. An empty bin means that the
// program is missing.
func (m *HarnessManager) loginCommand(harnessID, binPath, dir string) (bin string, args, env []string) {
	return m.hostTools().loginCommand(m.installDir(harnessID), harnessID, binPath, dir)
}

func (t harnessTools) loginCommand(installDir, harnessID, binPath, dir string) (bin string, args, env []string) {
	switch harnessID {
	case "codex":
		bin, args = t.resolveCodexCLI(installDir)
		args = append(slices.Clone(args), "-c", `cli_auth_credentials_store="file"`, "login", "--device-auth")
		env = []string{"CODEX_HOME=" + dir}
	case "claude":
		bin, args = t.resolveClaudeCLI(installDir), []string{"auth", "login"}
		env = []string{"CLAUDE_CONFIG_DIR=" + dir, "CLAUDE_CODE_FULL_SIGN_IN_LINK=1"}
	case "grok":
		bin, args = binPath, []string{"--no-auto-update", "login", "--device-auth"}
		env = []string{"GROK_HOME=" + dir}
	case "vibe":
		bin = vibeServerPath(installDir)
		if !t.canUseProgram(installDir, bin) || (testing.Testing() && !isWithinResolvedDir(installDir, bin)) {
			return "", nil, nil
		}
		// Always use the file store and disable the shared keyring, even with a saved API key.
		env = vibeAccountEnvWithKey(dir, "")
	case "agy":
		bin, args = binPath, append(append([]string{"acp"}, accountArgs("agy", dir)...), "--login")
		env = agyFileStorageEnv()
	}
	return bin, args, env
}

// loginUnsupported explains why sign-in is not offered for an installed harness, or returns "".
func (m *HarnessManager) loginUnsupported(harnessID, binPath string) string {
	if harnessID == "agy" && m.hostOS != "linux" {
		return "Antigravity accounts can be signed in remotely only on Linux hosts. Elsewhere it may keep one login for the whole machine."
	}
	if harnessID == "claude" && m.hostOS == "darwin" {
		return "Claude Code keeps its login in the macOS keychain, where a remote sign-in cannot check or replace it safely. Sign in on that Mac."
	}
	if _, ok := loginSpecs[harnessID]; !ok {
		return "This harness has no sign-in that works without a browser on the host."
	}
	if bin, _, _ := m.loginCommand(harnessID, binPath, ""); bin == "" {
		return "The sign-in program of this harness is missing on the host. Update the harness there."
	}
	return ""
}

// agyFileStorageEnv makes agy keep an account's login in its --gemini-dir instead of the OS keyring. It relies on a side
// effect: agy avoids the keyring when it sees an SSH session, and has no documented switch for it. The sign-in and every
// session of the account need it. Checked with agy 1.6.5, a running gnome-keyring and a machine-wide `agy login`:
// without it the account's sign-in is refused, and a session silently uses the machine-wide login instead of the
// account's own. Tools that agy runs in the session see the variable too.
func agyFileStorageEnv() []string {
	if runtime.GOOS != "linux" || os.Getenv("SSH_CONNECTION") != "" {
		return nil
	}
	return []string{"SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22"}
}

// codexUsesOtherStore reports whether the config.toml of an account makes Codex keep its login somewhere else than in
// auth.json, where the sign-in saves it.
func codexUsesOtherStore(accDir string) bool {
	data, err := os.ReadFile(filepath.Join(accDir, "config.toml"))
	if err != nil {
		return false
	}
	m := codexStoreRe.FindSubmatch(data)
	return m != nil && string(m[1]) != "file"
}

var codexStoreRe = regexp.MustCompile(`(?m)^\s*"?cli_auth_credentials_store"?\s*=\s*["']([^"']*)["']`)

// agyKeepsLoginInFile reports whether a sign-in with agyFileStorageEnv saved this account's login.
func agyKeepsLoginInFile(accDir string) bool {
	if accDir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(accDir, loginSpecs["agy"].files[0]))
	return err == nil && fi.Mode().IsRegular()
}

// loginEnvDrop holds variables that would sign in with something else than the operator's answer, or show a browser
// on the host.
var loginEnvDrop = []string{
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "CLAUDE_CODE_OAUTH_SCOPES", "CODEX_ACCESS_TOKEN",
	"GROK_AUTH_PROVIDER_COMMAND", "VIBE_AUTH_MECHANISM", "AGY_ADC_AUTH", "DISPLAY", "WAYLAND_DISPLAY", "BROWSER",
}

func (t harnessTools) loginEnviron(extra []string) []string {
	env := slices.DeleteFunc(t.environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(loginEnvDrop, func(drop string) bool { return strings.EqualFold(key, drop) })
	})
	return append(append(env, "NO_COLOR=1", "BROWSER=false"), extra...)
}

var (
	ansiSequenceRe = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	loginURLRe     = regexp.MustCompile(`https://\S+`)
	// printedUserCodeRe is a device code alone on its line. The dash tells it from a word.
	printedUserCodeRe = regexp.MustCompile(`^[A-Z0-9]{3,10}(?:-[A-Z0-9]{3,10}){1,3}$`)
	userCodeRe        = regexp.MustCompile(`^[A-Za-z0-9-]{4,32}$`)
)

// parseLoginPrompt finds the sign-in prompt in what a login command printed so far. It looks at complete lines only, so
// it never returns half a URL, and returns nil until everything the prompt needs is there.
func parseLoginPrompt(spec loginSpec, output string) *swarm.HarnessLoginPrompt {
	output = ansiSequenceRe.ReplaceAllString(output, "")
	lines := strings.Split(strings.ReplaceAll(output, "\r", "\n"), "\n")
	page := ""
	for _, line := range lines[:len(lines)-1] { // the last one may be incomplete
		line = strings.TrimSpace(line)
		if page == "" {
			page = signInURL(loginURLRe.FindString(line), spec)
			if page != "" && spec.kind == swarm.HarnessPromptPasteCode {
				return &swarm.HarnessLoginPrompt{Kind: spec.kind, URL: page}
			}
		} else if printedUserCodeRe.MatchString(line) {
			return &swarm.HarnessLoginPrompt{Kind: spec.kind, URL: page, UserCode: line}
		}
	}
	return nil
}

// signInURL returns raw if it is a page where the harness lets an operator sign in, and "" otherwise.
func signInURL(raw string, spec loginSpec) string {
	if len(raw) > 4096 || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune("\"'<>\\`", r) }) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Port() != "" || strings.Contains(raw, "#") ||
		!slices.Contains(spec.pages, strings.ToLower(u.Host)+u.EscapedPath()) {
		return ""
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	for key, values := range query {
		if len(values) != 1 || !slices.Contains(spec.query, key) || !signInValue(spec, key, values[0]) {
			return ""
		}
	}
	return raw
}

// signInValue checks the parameters that could carry a secret or the result of an authorization.
func signInValue(spec loginSpec, key, value string) bool {
	switch key {
	case "user_code":
		return userCodeRe.MatchString(value)
	case "code": // Claude asks its page to show the code
		return value == "true"
	case "response_type":
		return value == "code"
	case "redirect_uri":
		return value == spec.back
	}
	return true
}

type loginFailureRule struct {
	re  *regexp.Regexp
	msg string
}

// loginFailures maps what a login command printed to a message of ours. The first match wins.
var loginFailures = []loginFailureRule{
	{regexp.MustCompile(`(?i)error sending request|\bdns\b|no such host|connection (?:refused|reset)|unreachable|certificate|ENOTFOUND|ECONN`),
		loginNoNetwork},
	{regexp.MustCompile(`(?i)invalid_grant|wasn't accepted|malformed auth code|token exchange failed|state mismatch`),
		"The code was not accepted. Start again to get a new sign-in page and code."},
	{regexp.MustCompile(`(?i)access.denied|authorization denied|rejected the request`), loginDeclined},
	{regexp.MustCompile(`(?i)device.code login is not (?:enabled|available)`),
		"The service does not allow signing in with a device code. Check the security settings of the account or workspace."},
	{regexp.MustCompile(`(?i)login is disabled|not allowed|administrator|managed settings`), "A policy on the host or of the account does not allow this sign-in."},
	{regexp.MustCompile(`(?i)expired|timed out after`), loginCodeExpired},
}

// What a sign-in says besides loginFailures. A new message also belongs in loginMessages.
const (
	loginStoppedByHost = "The host's apex-swarmd stopped before the sign-in finished. Start again."
	loginNoPrompt      = "The sign-in of the harness version on this host is not recognized. Update the harness and apex-swarmd there."
	loginTooLong       = "Nobody finished the sign-in in time. Start again to get a new code."
	loginNotSeen       = "The sign-in command finished, but the host does not see a new login. The account has not changed."
	oldLoginNotSaved   = "The host could not save the new login. The account has not changed." // older hosts and saved results
	loginNotSaved      = oldLoginNotSaved + " Try again."
	loginNoDirectory   = "The host could not prepare a directory for the sign-in."
	loginNotStarted    = "The host could not start the sign-in command."
	loginRestartNote   = "Sessions that were already running may need a restart to use the new login."
	loginNotRestored   = "The new login does not work, and the previous one could not be put back completely. Sign in again. The previous files are in harnesses/sign-in-backups in the state directory of apex-swarmd."
	loginFilesChanged  = "The new login does not work, and another program changed the login of the account meanwhile. That change was kept. Sign in again if the account is not ready. The previous files are in harnesses/sign-in-backups in the state directory of apex-swarmd."
	loginRemoved       = "The account was removed."
	loginNoNetwork     = "The host could not reach the sign-in service. Check its network connection."
	loginDeclined      = "The sign-in was declined in the browser."
	loginCodeExpired   = "The code expired. Start again to get a new one."
	loginFailedMessage = "The sign-in command ended without signing in. Try again, or update the harness on the host."
)

var loginMessages = []string{
	loginStoppedByHost, loginNoPrompt, loginTooLong, loginNotSeen, loginNotSaved, oldLoginNotSaved, loginNoDirectory, loginNotStarted,
	loginRestartNote, loginNotRestored, loginFilesChanged, loginRemoved, loginFailedMessage,
}

func loginFailure(output string) string {
	for _, f := range loginFailures {
		if f.re.MatchString(output) {
			return f.msg
		}
	}
	return loginFailedMessage
}

// knownLoginMessage reports whether a sign-in of this version can end or wait with msg. A paired host is not trusted, so
// other text from it is not shown.
func knownLoginMessage(harnessID, msg string) bool {
	if hint := loginSpecs[harnessID].hint; hint != "" {
		if msg == hint {
			return true
		}
		msg = strings.TrimSuffix(msg, " "+hint)
	}
	return slices.Contains(loginMessages, msg) ||
		slices.ContainsFunc(loginFailures, func(f loginFailureRule) bool { return f.msg == msg })
}

// cleanLoginInput checks a pasted code or URL. Its errors never quote the input.
func cleanLoginInput(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", swarm.HarnessError("paste the code from the sign-in page")
	}
	if len(input) > 4096 || strings.ContainsFunc(input, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", swarm.HarnessError("that is not a sign-in code: it must be one line without spaces")
	}
	return input, nil
}
