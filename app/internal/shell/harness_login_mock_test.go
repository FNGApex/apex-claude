package shell

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The mock harness CLIs are the test executable, run with this variable set to a scenario. They print what the real
// CLIs printed when their sign-in was started in a sandbox.
const (
	mockLoginEnv   = "APEX_TEST_LOGIN"      // the scenario, see runMockHarness
	mockLoginDir   = "APEX_TEST_LOGIN_DIR"  // a file named "approved" there means that the operator confirmed the code
	mockLoginAlive = "APEX_TEST_LOGIN_ADDR" // each process of a sign-in keeps a connection to this address open
)

const (
	mockGoodCode = "good-code-7Qx#state-91"
	mockLeak     = "LEAKED-PROCESS-OUTPUT"
	mockToken    = "sk-mock-credential-5521"
)

const (
	mockCodexURL   = "https://auth.openai.com/codex/device"
	mockClaudeURL  = "https://claude.com/cai/oauth/authorize?code=true&client_id=abc&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&state=xyz"
	mockGrokURL    = "https://accounts.x.ai/oauth2/device?user_code=VGB5-A5AR"
	mockBrowserURL = "https://auth.mistral.ai/oauth2/auth?client_id=test&scope=openid&nonce=xyz&audience=vibe&response_type=code&code_challenge_method=S256&code_challenge=challenge&state=secret-state&redirect_uri=http%3A%2F%2F127.0.0.1%3A8766%2Fcallback"
	mockAttempt    = "attempt-secret"
	mockVibeURL    = "https://auth.mistral.ai/oauth2/device/verify?user_code=WXYZ-1234"
	mockAgyURL     = "https://accounts.google.com/o/oauth2/auth?client_id=abc&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&state=xyz"
)

func mockHoldOpen() {
	addr := os.Getenv(mockLoginAlive)
	if addr == "" {
		return
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		os.Exit(97)
	}
	go func() { _, _ = io.Copy(io.Discard, conn) }()
}

func mockApproved() {
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(os.Getenv(mockLoginDir), "approved")); err == nil {
			return
		}
	}
	os.Exit(96)
}

func mockSave(parts ...string) {
	path := filepath.Join(parts...)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil || os.WriteFile(path, []byte(mockCredential(filepath.Base(path))), 0o600) != nil {
		os.Exit(95)
	}
}

func mockCredential(name string) string {
	switch name {
	case "auth.json":
		if slices.Contains(os.Args, "--no-auto-update") {
			return `{"https://auth.x.ai::client":{"auth_mode":"oidc","key":"k","refresh_token":"` + mockToken + `"}}`
		}
		return `{"auth_mode":"chatgpt","tokens":{"access_token":"` + mockToken + `"}}`
	case ".credentials.json":
		return `{"claudeAiOauth":{"accessToken":"` + mockToken + `"}}`
	case ".claude.json":
		return `{"oauthAccount":{"emailAddress":"new@example.com"},"userID":"of-the-sign-in"}`
	case "oidc_tokens.json":
		return `{"version":1,"entries":{"vibe":"` + mockToken + `"}}`
	case "acp-auth-state.json":
		return `{"methodId":"oauth-personal"}`
	}
	return `{"token":{"access_token":"` + mockToken + `"},"auth_method":"consumer"}`
}

// runMockHarness plays a harness CLI. Scenarios: "ok"; "silent" never shows a page; "no-login" succeeds without saving
// a login; "empty-login" saves a file without one; "no-prompt" succeeds without asking for anything; "evil" sends the
// operator to another site; "callback" shows only the address that the browser is sent back to; "crash" fails before it
// shows a page; "save-crash" fails after it saved a login; "swap" puts a link in place of its directory; "no-read" ignores its input; "stuck-probe" has a status
// command that prints a lot and leaves a process with its output open; "status:1:text" has one that prints text and exits
// with code 1.
func runMockHarness() {
	scenario := os.Getenv(mockLoginEnv)
	if want := os.Getenv("APEX_TEST_LOGIN_PATH"); want != "" && os.Getenv("PATH") != want {
		os.Exit(98)
	}
	args := os.Args[1:]
	has := func(arg string) bool { return slices.Contains(args, arg) }
	switch {
	case has("grandchild"):
		mockHoldOpen()
		time.Sleep(time.Minute)
		return
	case has("status") && strings.HasPrefix(scenario, "status:"):
		parts := strings.SplitN(scenario, ":", 3)
		fmt.Println(parts[2])
		if parts[1] != "0" {
			os.Exit(1)
		}
		return
	case has("status") || has("--status") || has("logout"):
		if scenario == "stuck-probe" && has("status") {
			child := exec.Command(os.Args[0], "grandchild")
			child.Stdout = os.Stdout
			_ = child.Start()
			fmt.Println(strings.Repeat(mockLeak, 100_000))
			time.Sleep(time.Minute)
		}
		if has("auth") {
			_, err := os.Stat(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".credentials.json"))
			fmt.Printf(`{"loggedIn":%v,"email":"mock@example.com"}`, err == nil)
			if err != nil {
				os.Exit(1)
			}
			return
		}
		if scenario == "shared" {
			fmt.Println("Signed in as shared@example.com (Google)")
			return
		}
		fmt.Println("Not logged in")
		os.Exit(1)
	}

	mockHoldOpen()
	child := exec.Command(os.Args[0], "grandchild")
	child.Stdout = os.Stdout // a daemonized helper can keep the output open
	if child.Start() != nil {
		os.Exit(94)
	}
	fmt.Fprintln(os.Stderr, mockLeak, mockLoginEnv+"="+scenario)
	fmt.Println(mockLeak, mockToken)
	switch scenario {
	case "silent", "desktop:silent":
		time.Sleep(time.Minute)
	case "crash":
		fmt.Fprintln(os.Stderr, "Error: error sending request for url (https://auth.example.com/"+mockLeak+")")
		os.Exit(1)
	case "evil":
		if has("--device-auth") {
			fmt.Println("Open https://openai.com.evil.example/login?x=" + mockLeak + "\nTOG8-E1N33")
			time.Sleep(time.Minute)
		}
	case "no-prompt":
		fmt.Println("Already signed in.")
		return
	}
	save := func(path ...string) {
		switch scenario {
		case "no-login":
			return
		case "empty-login":
			if os.WriteFile(filepath.Join(path...), []byte(`{"version":1}`), 0o600) != nil {
				os.Exit(92)
			}
			return
		}
		mockSave(path...)
		if scenario == "swap" {
			other := filepath.Join(os.Getenv(mockLoginDir), "other")
			if os.Rename(path[0], other) != nil || linkDir(other, path[0]) != nil {
				os.Exit(91)
			}
		}
		if scenario == "save-crash" {
			os.Exit(1)
		}
	}
	device := func(path ...string) {
		mockApproved()
		save(path...)
	}
	paste := func(path ...string) {
		if scenario == "no-read" {
			time.Sleep(time.Minute)
		}
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != mockGoodCode {
			fmt.Fprintf(os.Stderr, "Couldn't log in: That code wasn't accepted. invalid_grant: %s\n", line)
			os.Exit(1)
		}
		save(path...)
	}
	switch {
	case has("--no-auto-update"):
		fmt.Fprintf(os.Stderr, "To sign in, open this URL in your browser:\n\n  %s\n\nand confirm this code:\n\n  VGB5-A5AR\n\n", mockGrokURL)
		device(os.Getenv("GROK_HOME"), "auth.json")
	case has("--device-auth"):
		// The real CLI drops the login that $CODEX_HOME has before it asks for a new one.
		_ = os.Remove(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"))
		fmt.Printf("\nFollow these steps to sign in with ChatGPT using device code authorization:\n\n1. Open this link in your browser and sign in to your account\n   \x1b[94m%s\x1b[0m\n", mockCodexURL)
		time.Sleep(20 * time.Millisecond)
		fmt.Print("\n2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\n   \x1b[94mTOG8-E1N33\x1b[0m\n\n")
		device(os.Getenv("CODEX_HOME"), "auth.json")
	case has("acp"):
		fmt.Printf("Open this URL to sign in:\n%s\nPaste the code: ", mockAgyURL)
		dir := args[slices.Index(args, "--gemini-dir")+1]
		paste(dir, "antigravity-cli", "antigravity-oauth-token")
		if scenario != "no-login" {
			mockSave(dir, "antigravity-cli", "cache", "acp-auth-state.json")
		}
	case has("auth"):
		if scenario == "callback" {
			fmt.Println("debug: https://platform.claude.com/oauth/code/callback?code=" + mockLeak + "&state=xyz")
			fmt.Println("debug: https://claude.com/cai/oauth/authorize?code=" + mockLeak + "&state=xyz")
			time.Sleep(time.Minute)
		}
		fmt.Printf("Opening browser to sign in…\nIf the browser didn't open, visit: %s\nPaste code here if prompted > ", mockClaudeURL)
		mockSave(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json")
		paste(os.Getenv("CLAUDE_CONFIG_DIR"), ".credentials.json")
	default:
		mockVibeServer(scenario)
	}
}

func mockVibeServer(scenario string) {
	if scenario == "no-read" {
		time.Sleep(time.Minute)
	}
	desktop := strings.HasPrefix(scenario, "desktop:")
	scenario = strings.TrimPrefix(scenario, "desktop:")
	if os.Getenv("VIBE_TEST_DISABLE_KEYRING") != "1" || os.Getenv("VIBE_TOKEN_STORE") != "file" ||
		os.Getenv("BROWSER") != "false" || os.Getenv("NO_COLOR") != "1" || os.Getenv("VIBE_AUTH_MECHANISM") != "" ||
		os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("MISTRAL_API_KEY") != "" {
		os.Exit(89)
	}
	dir := os.Getenv(mockLoginDir)
	if desktop && os.Getenv("VIBE_HOME") != os.Getenv("APEX_TEST_VIBE_HOME") {
		os.Exit(88)
	}
	flow := ""
	initialized := false
	polls := 0
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil {
			os.Exit(93)
		}
		var res any
		switch req.Method {
		case "initialize":
			info, _ := req.Params["clientInfo"].(map[string]any)
			if info["entrypoint"] != "acp" || info["name"] != "apexcode" || info["version"] != "1" {
				os.Exit(87)
			}
			res = map[string]any{"protocolVersion": 1}
			switch scenario {
			case "wrong-version":
				res = map[string]any{"protocolVersion": 2}
			case "missing-version":
				res = map[string]any{}
			}
		case "initialized":
			initialized = true
			continue
		case "setup/oidc-start":
			want := "device"
			if desktop && flow == "" {
				want = "browser"
			}
			if !initialized || req.Params["flow"] != want || flow == "device" {
				os.Exit(86)
			}
			flow = want
			if flow == "browser" && scenario == "start-error" {
				fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"error\":{\"message\":%q}}\n", req.ID, mockToken)
				continue
			}
			if scenario == "internal" {
				flow = "device"
			}
			res = map[string]any{"attemptId": mockAttempt + flow, "flow": flow}
		case "setup/oidc-poll":
			poll := map[string]any{"status": "waiting", "verificationUriComplete": mockVibeURL, "userCode": "WXYZ-1234", "expiresIn": 599}
			if req.Params["attemptId"] != mockAttempt+flow {
				os.Exit(85)
			}
			polls++
			if desktop && polls == 2 {
				_ = os.WriteFile(filepath.Join(dir, "repeated"), nil, 0600)
			}
			if flow == "browser" {
				page := mockBrowserURL
				if bad := os.Getenv("APEX_TEST_VIBE_BAD_URL"); bad != "" {
					page = bad
				}
				poll = map[string]any{"status": "waiting", "authorizationUrl": page}
			}
			if flow == "browser" && (scenario == "bind" || scenario == "evil" || scenario == "bad-code") {
				poll = map[string]any{"status": "failed", "errorReason": "callback_bind_error"}
			} else if strings.HasPrefix(scenario, "fail-") && polls > 1 {
				poll = map[string]any{"status": "failed", "errorReason": strings.TrimPrefix(scenario, "fail-"), "detail": mockToken}
			} else if scenario == "bad-code" {
				poll["userCode"] = "unsafe code"
			} else if scenario == "evil" {
				poll["verificationUriComplete"] = "https://mistral.ai.evil.example/"
			} else if _, err := os.Stat(filepath.Join(os.Getenv(mockLoginDir), "approved")); err == nil {
				poll["status"] = "completed"
				switch path := filepath.Join(os.Getenv("VIBE_HOME"), "oidc_tokens.json"); scenario {
				case "no-login":
				case "empty-login":
					_ = os.WriteFile(path, []byte(`{"version":1,"entries":{}}`), 0o600)
				case "save-crash":
					mockSave(path)
					os.Exit(1)
				default:
					mockSave(path)
				}
			}
			res = poll
		}
		line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"method\":\"log\",\"params\":%q}\n%s\n", mockLeak, line)
	}
}

// installMockHarnesses puts the mock CLIs where the managed harnesses of a state directory are.
func installMockHarnesses(t *testing.T, stateDir string) {
	t.Helper()
	home := t.TempDir() // nothing here may look at the logins and settings of whoever runs the tests
	for _, key := range []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "VIBE_HOME", "GEMINI_CONFIG_DIR"} {
		t.Setenv(key, home)
	}
	t.Setenv("APEX_SCRATCH_DIR", filepath.Join(home, "scratch"))
	t.Setenv("APEX_MACHINE_CONFIG", filepath.Join(home, "machine.json"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := NewHarnessManager(stateDir, nil)
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	shim := func(path string) {
		if runtime.GOOS == "windows" { // what npm installs
			write(path+".cmd", "@\""+self+"\" %*\r\n")
		} else {
			write(path, "#!/bin/sh\nexec "+shellQuote(self)+" \"$@\"\n")
		}
	}
	shim(filepath.Join(m.installDir("agy"), "agy"))
	shim(filepath.Join(m.installDir("codex"), "node_modules", ".bin", "codex-acp"))
	shim(filepath.Join(m.installDir("codex"), "node_modules", ".bin", "codex"))
	shim(filepath.Join(m.installDir("grok"), "node_modules", "@xai-official", "grok", "bin", "grok-native"))
	shim(filepath.Join(m.installDir("vibe"), "venv", venvBinDir(), "vibe-acp"))
	shim(filepath.Join(m.installDir("vibe"), "venv", venvBinDir(), "vibe-app-server"))
	write(filepath.Join(m.installDir("vibe"), vibeInterpreterRel()), "mock")

	write(claudeSDKEntryPath(m.installDir("claude")), "")
	write(filepath.Join(m.installDir("claude"), "claude-sdk-acp.mjs"), "")
	platform := strings.NewReplacer("windows", "win32", "amd64", "x64").Replace(runtime.GOOS + "-" + runtime.GOARCH)
	claude := filepath.Join(m.installDir("claude"), "node_modules", "@anthropic-ai", "claude-agent-sdk-"+platform, "claude")
	if runtime.GOOS != "windows" {
		shim(claude)
	} else if err := os.MkdirAll(filepath.Dir(claude), 0o700); err != nil {
		t.Fatal(err)
	} else if err := copyExecutableAtomic(self, claude+".exe"); err != nil {
		t.Fatal(err)
	}
	// Never fall back to a real CLI of this machine.
	server := vibeServerPath(m.installDir("vibe"))
	if !strings.HasPrefix(server, stateDir+string(filepath.Separator)) {
		t.Fatal("Vibe resolved outside the temporary installation")
	}
	if data, err := os.ReadFile(server); err != nil || !strings.Contains(string(data), self) {
		t.Fatal("Vibe test server must be the temporary test executable shim")
	}
	if got := resolveClaudeCLI(m.installDir("claude")); !strings.HasPrefix(got, stateDir) {
		t.Fatalf("claude resolves to %s", got)
	}
	if got, _ := resolveCodexCLI(m.installDir("codex")); !strings.HasPrefix(got, stateDir) {
		t.Fatalf("codex resolves to %s", got)
	}
}
