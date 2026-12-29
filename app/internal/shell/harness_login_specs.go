package shell

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"apex/app/internal/acp"
	"apex/internal/swarm"
)

// loginSpec describes a harness's own sign-in command on a machine without a browser. None of them needs a terminal.
// Checked on Linux with codex 0.179.0, claude 2.1.356, grok 1.0.122, vibe 3.2.9 and agy 1.6.5.
type loginSpec struct {
	kind  string   // a swarm.HarnessPrompt* kind
	hosts []string // the sign-in page is on one of these domains

	// credential is the file in the account directory that a sign-in writes. On macOS, Claude uses the keychain instead.
	credential string
	// staged logins run in an empty directory, and credential is moved into the account after success. Codex needs
	// it: it deletes the login the account already has as soon as a new sign-in starts.
	staged bool
	hint   string // shown with the prompt and when nobody finished the sign-in
	// appServer logins are RPCs of vibe-app-server: the only sign-in command of Vibe is a full-screen wizard.
	appServer bool
}

var loginSpecs = map[string]loginSpec{
	"codex": {
		kind: swarm.HarnessPromptDeviceCode, hosts: []string{"openai.com", "chatgpt.com"},
		staged: true, credential: "auth.json",
		hint: "If ChatGPT refuses the code, allow device code sign-in in its security settings, or ask the workspace admin to.",
	},
	"claude": {
		kind: swarm.HarnessPromptPasteCode, hosts: []string{"claude.ai", "claude.com", "anthropic.com"},
		credential: ".credentials.json",
	},
	"grok": {kind: swarm.HarnessPromptDeviceCode, hosts: []string{"x.ai", "grok.com"}, credential: "auth.json"},
	"vibe": {
		kind: swarm.HarnessPromptDeviceCode, hosts: []string{"mistral.ai"}, credential: "oidc_tokens.json", appServer: true,
	},
	"agy": {
		kind: swarm.HarnessPromptPasteCode, hosts: []string{"google.com"},
		credential: filepath.Join("antigravity-cli", "antigravity-oauth-token"),
	},
}

// loginCommand returns the sign-in command of a harness that writes its login to dir. An empty bin means that the
// program is missing.
func (m *HarnessManager) loginCommand(harnessID, binPath, dir string) (bin string, args, env []string) {
	installDir := m.installDir(harnessID)
	switch harnessID {
	case "codex":
		bin, args = resolveCodexCLI(installDir)
		args = append(slices.Clone(args), "-c", `cli_auth_credentials_store="file"`, "login", "--device-auth")
		env = []string{"CODEX_HOME=" + dir}
	case "claude":
		bin, args = resolveClaudeCLI(installDir), []string{"auth", "login"}
		env = []string{"CLAUDE_CONFIG_DIR=" + dir, "CLAUDE_CODE_FULL_SIGN_IN_LINK=1"}
	case "grok":
		bin, args = binPath, []string{"--no-auto-update", "login", "--device-auth"}
		env = []string{"GROK_HOME=" + dir}
	case "vibe":
		bin = resolveManagedBin(installDir, filepath.Join("venv", venvBinDir(), "vibe-app-server"))
		env = vibeAccountEnv(dir)
	case "agy":
		bin, args = binPath, append(append([]string{"acp"}, accountArgs("agy", dir)...), "--login")
		env = agyFileStorageEnv()
	}
	return bin, args, env
}

// loginUnsupported explains why sign-in is not offered for an installed harness, or returns "".
func (m *HarnessManager) loginUnsupported(harnessID, binPath string) string {
	if harnessID == "agy" && runtime.GOOS != "linux" {
		return "Antigravity accounts can be signed in remotely only on Linux hosts. Elsewhere it may keep one login for the whole machine."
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
	fi, err := os.Stat(filepath.Join(accDir, "antigravity-cli", "antigravity-oauth-token"))
	return err == nil && fi.Mode().IsRegular()
}

// loginEnvDrop holds variables that would sign in with something else than the operator's answer, or show a browser
// on the host.
var loginEnvDrop = []string{
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "CLAUDE_CODE_OAUTH_SCOPES", "CODEX_ACCESS_TOKEN",
	"GROK_AUTH_PROVIDER_COMMAND", "VIBE_AUTH_MECHANISM", "AGY_ADC_AUTH", "DISPLAY", "WAYLAND_DISPLAY", "BROWSER",
}

func loginEnviron(bin string, extra []string) []string {
	dirs := []string{filepath.Dir(bin)}
	if node, err := acp.Resolve("node", acp.FallbackDirs()); err == nil {
		dirs = append(dirs, filepath.Dir(node))
	}
	env := slices.DeleteFunc(acp.EnrichedEnviron(dirs...), func(kv string) bool {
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
			page = signInURL(loginURLRe.FindString(line), spec.hosts)
			if page != "" && spec.kind == swarm.HarnessPromptPasteCode {
				return &swarm.HarnessLoginPrompt{Kind: spec.kind, URL: page}
			}
		} else if printedUserCodeRe.MatchString(line) {
			return &swarm.HarnessLoginPrompt{Kind: spec.kind, URL: page, UserCode: line}
		}
	}
	return nil
}

// signInURL returns raw if it is a sign-in page on one of the domains, and "" otherwise. A page that would send the
// browser back to this host is refused: the browser runs on the operator's machine.
func signInURL(raw string, domains []string) string {
	if len(raw) > 4096 || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune("\"'<>\\`", r) }) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !slices.ContainsFunc(domains, func(d string) bool { return host == d || strings.HasSuffix(host, "."+d) }) {
		return ""
	}
	for key, values := range u.Query() {
		switch strings.ToLower(key) {
		case "access_token", "refresh_token", "id_token", "token", "client_secret", "code_verifier", "device_code":
			return ""
		case "redirect_uri":
			for _, v := range values {
				back, err := url.Parse(v)
				if err != nil || back.Scheme != "https" || back.Hostname() == "localhost" || net.ParseIP(back.Hostname()) != nil {
					return ""
				}
			}
		}
	}
	return raw
}

// loginFailures maps what a login command printed to a message of ours. The first match wins.
var loginFailures = []struct {
	re  *regexp.Regexp
	msg string
}{
	{regexp.MustCompile(`(?i)error sending request|\bdns\b|no such host|connection (?:refused|reset)|unreachable|certificate|ENOTFOUND|ECONN`),
		"The host could not reach the sign-in service. Check its network connection."},
	{regexp.MustCompile(`(?i)invalid_grant|wasn't accepted|malformed auth code|token exchange failed|state mismatch`),
		"The code was not accepted. Start again to get a new sign-in page and code."},
	{regexp.MustCompile(`(?i)access.denied|authorization denied|rejected the request`), "The sign-in was declined in the browser."},
	{regexp.MustCompile(`(?i)device.code login is not (?:enabled|available)`),
		"The service does not allow signing in with a device code. Check the security settings of the account or workspace."},
	{regexp.MustCompile(`(?i)login is disabled|not allowed|administrator|managed settings`), "A policy on the host or of the account does not allow this sign-in."},
	{regexp.MustCompile(`(?i)expired|timed out after`), "The code expired. Start again to get a new one."},
}

const loginFailedMessage = "The sign-in command ended without signing in. Try again, or update the harness on the host."

func loginFailure(output string) string {
	for _, f := range loginFailures {
		if f.re.MatchString(output) {
			return f.msg
		}
	}
	return loginFailedMessage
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
