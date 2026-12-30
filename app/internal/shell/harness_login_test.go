package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/internal/privatefs"
	"apex/internal/store"
	"apex/internal/swarm"
)

type loginRig struct {
	t        *testing.T
	stateDir string
	approve  string
	m        *HarnessManager
	l        *HarnessLogins

	mu     sync.Mutex
	events []emittedEvent
	conns  []net.Conn
	alive  int
}

// newLoginRig runs HarnessLogins with the mock CLIs in the given scenario.
func newLoginRig(t *testing.T, scenario string) *loginRig {
	t.Helper()
	r := &loginRig{t: t, stateDir: installTestDir(t), approve: t.TempDir()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			r.conns = append(r.conns, conn)
			r.alive++
			r.mu.Unlock()
			go func() {
				_, _ = io.Copy(io.Discard, conn) // ends with the process
				r.mu.Lock()
				r.alive--
				r.mu.Unlock()
			}()
		}
	}()
	installMockHarnesses(t, r.stateDir)
	t.Setenv(mockLoginEnv, scenario)
	t.Setenv(mockLoginDir, r.approve)
	t.Setenv(mockLoginAlive, ln.Addr().String())
	r.open()
	return r
}

func (r *loginRig) open() {
	r.m = NewHarnessManager(r.stateDir, nil)
	r.m.hostOS = "linux" // where every harness can be signed in
	r.l = NewHarnessLogins(r.m)
	r.l.pollInterval = 20 * time.Millisecond
	r.l.Start(func(event string, payload any) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, emittedEvent{event, payload})
	})
	r.t.Cleanup(r.l.Close)
}

func (r *loginRig) account(harness string) string {
	r.t.Helper()
	a, err := r.l.AddAccount(harness, "Work")
	if err != nil {
		r.t.Fatal(err)
	}
	return a.ID
}

func (r *loginRig) start(harness, account string) swarm.HarnessLogin {
	r.t.Helper()
	st, err := r.l.StartLogin(harness, account)
	if err != nil {
		r.t.Fatal(err)
	}
	return st
}

// wait polls the sign-in until ok accepts it.
func (r *loginRig) wait(id string, ok func(swarm.HarnessLogin) bool) swarm.HarnessLogin {
	r.t.Helper()
	var st swarm.HarnessLogin
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var err error
		if st, err = r.l.Login(id); err != nil {
			r.t.Fatal(err)
		}
		if ok(st) {
			return st
		}
	}
	r.t.Fatalf("sign-in is stuck: %+v", st)
	return st
}

func hasPrompt(st swarm.HarnessLogin) bool { return st.Prompt != nil }
func isFinal(st swarm.HarnessLogin) bool   { return st.State.Final() }

func (r *loginRig) confirm() {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.approve, "approved"), nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *loginRig) processes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.alive
}

// waitProcesses waits until n mock processes of sign-ins are alive.
func (r *loginRig) waitProcesses(n int) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); r.processes() != n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("%d sign-in processes are alive, want %d", r.processes(), n)
		}
	}
}

func (r *loginRig) harness(id string) swarm.HostHarness {
	r.t.Helper()
	for _, h := range r.l.List().Harnesses {
		if h.ID == id {
			return h
		}
	}
	r.t.Fatalf("no harness %s", id)
	return swarm.HostHarness{}
}

func TestHarnessListDuringInstall(t *testing.T) {
	r, events := newInstallRig(t)
	if err := mockInstallFile(r.m, "vibe"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.AddAccount("vibe", "Existing"); err != nil {
		t.Fatal(err)
	}
	checking, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	var blocked atomic.Bool
	r.m.probeAuth = func(id, _ string) (bool, string) {
		if id == "vibe" && blocked.CompareAndSwap(false, true) {
			close(checking)
			<-resume
		}
		return false, ""
	}
	r.m.runCmd = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, mockInstallFile(r.m, "grok")
	}
	result := make(chan swarm.HostHarnessList, 1)
	go func() { result <- r.l.List() }()
	select {
	case <-checking:
	case <-time.After(5 * time.Second):
		t.Fatal("list never reached the Vibe account")
	}
	if err := r.l.InstallHarness("grok"); err != nil {
		t.Fatal(err)
	}
	installEvent(t, events, "grok", true)
	installEvent(t, events, "grok", false)
	unblock()
	for _, h := range (<-result).Harnesses {
		if h.ID == "grok" && h.Installed && !h.Installing && len(h.Accounts) == 1 {
			return
		}
	}
	t.Fatal("list returned stale registry data after install")
}

func (r *loginRig) status(harness, account string) string {
	r.t.Helper()
	for _, a := range r.harness(harness).Accounts {
		if a.ID == account {
			return a.AuthStatus
		}
	}
	return "gone"
}

// assertNoSecrets looks for process output, credentials and pasted codes in everything that leaves the engine.
func (r *loginRig) assertNoSecrets(more ...string) {
	r.t.Helper()
	saved, _ := os.ReadFile(filepath.Join(r.stateDir, "harnesses", loginsFile))
	list, _ := json.Marshal(r.l.List())
	r.mu.Lock()
	events, _ := json.Marshal(func() (out []any) {
		for _, e := range r.events {
			out = append(out, e.data)
		}
		return out
	}())
	r.mu.Unlock()
	if len(events) < 10 {
		r.t.Fatal("no events were recorded")
	}
	all := strings.Join(append(more, string(saved), string(list), string(events)), "\n")
	for _, secret := range []string{mockLeak, mockToken, mockAttempt, "secret-state", mockGoodCode, "bad-code", mockLoginEnv, "invalid_grant"} {
		if strings.Contains(all, secret) {
			r.t.Errorf("%q leaked: %s", secret, all)
		}
	}
}

func loginHarnesses() []string {
	return []string{"claude", "codex", "grok", "vibe", "agy"} // the rig says that it is a Linux host
}

func newDesktopVibeRig(t *testing.T, scenario string) (*loginRig, string) {
	t.Helper()
	r := newLoginRig(t, "desktop:"+scenario)
	id := r.account("vibe")
	r.m = NewHarnessManager(r.stateDir, nil)
	t.Setenv("APEX_TEST_VIBE_HOME", r.m.accountDir("vibe", id))
	for _, key := range []string{"DISPLAY", "WAYLAND_DISPLAY", "BROWSER", "VIBE_AUTH_MECHANISM", "MISTRAL_API_KEY"} {
		t.Setenv(key, "must-not-inherit")
	}
	r.m.openGUI = func(string) error {
		t.Error("Vibe opened a terminal")
		return errors.New("unexpected terminal")
	}
	r.m.openURL = func(page string) error {
		if page != mockBrowserURL && page != mockVibeURL {
			t.Error("unexpected browser destination")
		}
		return nil
	}
	r.m.probeModels = func(context.Context, acp.AgentConfig) (*acp.SessionModelState, error) {
		t.Error("unexpected model discovery")
		return nil, nil
	}
	r.m.vibeLogins.pollInterval = 20 * time.Millisecond
	r.m.vibeLogins.promptTimeout = 5 * time.Second
	t.Cleanup(r.m.vibeLogins.shutdown)
	return r, id
}

func (r *loginRig) waitVibeDone(id string) {
	r.t.Helper()
	v := &r.m.vibeLogins
	waitUntil(r.t, "Vibe login cleanup", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.active[id] == nil
	})
	r.waitProcesses(0)
}

func checkVibeSecrets(t *testing.T, value string) {
	t.Helper()
	for _, secret := range []string{mockToken, mockLeak, mockAttempt, "secret-state", "WXYZ-1234", "https://auth.mistral.ai/"} {
		if strings.Contains(value, secret) {
			t.Fatal("Vibe login secret escaped")
		}
	}
}

func TestDesktopVibeBrowser(t *testing.T) {
	r, id := newDesktopVibeRig(t, "ok")
	events := newCaptureEmitter()
	r.m.emitter = events
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	var opened, probed atomic.Int32
	r.m.openURL = func(page string) error {
		opened.Add(1)
		if page != mockBrowserURL {
			t.Error("incorrect authorization page")
		}
		return nil
	}
	r.m.probeModels = func(ctx context.Context, cfg acp.AgentConfig) (*acp.SessionModelState, error) {
		if _, bounded := ctx.Deadline(); !bounded || !slices.Contains(cfg.Env, "VIBE_HOME="+r.m.accountDir("vibe", id)) {
			t.Error("unbounded or wrong-account discovery")
		}
		probed.Add(1)
		return &acp.SessionModelState{}, nil
	}
	result, err := r.m.LaunchAccountSignIn("vibe", id)
	if err != nil || !result.Launched || result.Command != "" {
		t.Fatal("native sign-in failed")
	}
	checkVibeSecrets(t, result.Detail)
	waitUntil(t, "repeated poll", func() bool {
		_, err := os.Stat(filepath.Join(r.approve, "repeated"))
		return err == nil
	})
	r.confirm()
	r.waitVibeDone(id)
	if opened.Load() != 1 || probed.Load() != 1 {
		t.Fatalf("opened %d times, probed %d times", opened.Load(), probed.Load())
	}
	ev := events.waitFor(t, EventHarnessesChanged, time.Second)
	if !slices.ContainsFunc(ev.data.([]ManagedHarnessStatus), func(h ManagedHarnessStatus) bool {
		return h.ID == "vibe" && slices.ContainsFunc(h.Accounts, func(a HarnessAccount) bool { return a.ID == id && a.AuthStatus == "ready" })
	}) {
		t.Fatal("missing ready status")
	}
	checkVibeSecrets(t, logs.String())
	for _, e := range events.events {
		raw, err := json.Marshal(e.data)
		if err != nil {
			t.Fatal(err)
		}
		checkVibeSecrets(t, string(raw))
	}
}

func TestVibeBrowserAllowlist(t *testing.T) {
	if vibeBrowserURL(mockBrowserURL) == "" || signInURL(mockBrowserURL, loginSpecs["vibe"]) != "" {
		t.Fatal("browser authorization must be Desktop-only")
	}
	for _, change := range [][2]string{
		{"https:", "http:"}, {"auth.mistral.ai", "evil.example"}, {"/oauth2/auth", "/oauth2/other"},
		{"auth.mistral.ai", "user@auth.mistral.ai"}, {"auth.mistral.ai", "auth.mistral.ai:443"},
		{"127.0.0.1", "evil.example"}, {"8766", "8765"}, {"response_type=code", "response_type=token"},
		{"response_type=code", ""}, {"redirect_uri=", "other="}, {"S256", "plain"},
		{"=challenge", "="}, {"=secret-state", "="}, {"state=", "state=x&state="}, {"callback", "callback#"},
	} {
		if vibeBrowserURL(strings.Replace(mockBrowserURL, change[0], change[1], 1)) != "" {
			t.Errorf("accepted invalid %s", change[0])
		}
	}
}

func TestDesktopVibeFallback(t *testing.T) {
	for _, scenario := range []string{"bind", "start-error", "internal", "invalid-page"} {
		t.Run(scenario, func(t *testing.T) {
			r, id := newDesktopVibeRig(t, scenario)
			if scenario == "invalid-page" {
				t.Setenv("APEX_TEST_VIBE_BAD_URL", strings.Replace(mockBrowserURL, "127.0.0.1", "evil.example", 1))
			}
			var opened atomic.Int32
			r.m.openURL = func(page string) error {
				opened.Add(1)
				if page != mockVibeURL {
					t.Error("opened an unexpected page")
				}
				return nil
			}
			result, err := r.m.LaunchAccountSignIn("vibe", id)
			if err != nil || !result.Launched || result.Command != "" || !strings.Contains(result.Detail, "WXYZ-1234") || opened.Load() != 1 {
				t.Fatal("expected a single device prompt")
			}
			checkVibeSecrets(t, strings.ReplaceAll(result.Detail, "WXYZ-1234", ""))
		})
	}
}

func TestDesktopVibeRejectsUnsafePrompt(t *testing.T) {
	for _, scenario := range []string{"wrong-version", "missing-version", "evil", "bad-code", "opener-error", "silent"} {
		t.Run(scenario, func(t *testing.T) {
			r, id := newDesktopVibeRig(t, scenario)
			if scenario == "silent" {
				r.m.vibeLogins.promptTimeout = 500 * time.Millisecond
			}
			r.m.openURL = func(page string) error {
				if scenario != "opener-error" {
					t.Error("unexpected browser launch")
				}
				return errors.New(page + mockToken)
			}
			result, err := r.m.LaunchAccountSignIn("vibe", id)
			if err != nil || result.Launched || result.Command != "" || result.Detail == "" {
				t.Fatal("expected a safe failure")
			}
			checkVibeSecrets(t, result.Detail)
			r.waitVibeDone(id)
		})
	}
}

func TestDesktopVibeStopsAfterPrompt(t *testing.T) {
	for _, reason := range []string{"access_denied", "timeout", "network_error", "storage_error"} {
		t.Run(reason, func(t *testing.T) {
			r, id := newDesktopVibeRig(t, "fail-"+reason)
			var opened atomic.Int32
			r.m.openURL = func(string) error { opened.Add(1); return nil }
			result, err := r.m.LaunchAccountSignIn("vibe", id)
			if err != nil || !result.Launched {
				t.Fatal("missing prompt")
			}
			r.waitVibeDone(id)
			if opened.Load() != 1 {
				t.Fatal("second flow after failure")
			}
		})
	}
}

func TestDesktopVibeShutdownDuringDiscovery(t *testing.T) {
	r, id := newDesktopVibeRig(t, "ok")
	started := make(chan struct{})
	r.m.probeModels = func(ctx context.Context, _ acp.AgentConfig) (*acp.SessionModelState, error) {
		close(started)
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Error("model discovery outlived shutdown")
		}
		return nil, ctx.Err()
	}
	result, err := r.m.LaunchAccountSignIn("vibe", id)
	if err != nil || !result.Launched {
		t.Fatal("missing prompt")
	}
	r.confirm()
	waitUntil(t, "model discovery", func() bool { return isClosed(started) })
	if err := NewHarnessService(r.m).ServiceShutdown(); err != nil {
		t.Fatal(err)
	}
	r.waitVibeDone(id)
}

func TestDesktopVibeRequiresSavedLogin(t *testing.T) {
	r, id := newDesktopVibeRig(t, "empty-login")
	events := newCaptureEmitter()
	r.m.emitter = events
	result, err := r.m.LaunchAccountSignIn("vibe", id)
	if err != nil || !result.Launched {
		t.Fatal("missing prompt")
	}
	r.confirm()
	r.waitVibeDone(id)
	if len(events.events) != 0 {
		t.Fatal("announced success without a saved login")
	}
}

func TestDesktopVibeCancellation(t *testing.T) {
	for _, action := range []string{"cancel", "shutdown", "remove", "save", "timeout"} {
		t.Run(action, func(t *testing.T) {
			r, id := newDesktopVibeRig(t, "ok")
			m := r.m
			if action == "timeout" {
				m.vibeLogins.timeout = 2 * time.Second
			}
			result, err := m.LaunchAccountSignIn("vibe", id)
			if err != nil || !result.Launched {
				t.Fatal("missing prompt")
			}
			r.waitProcesses(2) // server and its child
			if _, err := m.LaunchAccountSignIn("vibe", id); !errors.Is(err, ErrAccountBusy) {
				t.Fatal("duplicate login")
			}
			if lock, err := m.lockAccount("vibe", id, 0); !errors.Is(err, ErrAccountBusy) {
				lock.Release()
				t.Fatal("account unlocked during login")
			}
			switch action {
			case "cancel":
				m.vibeLogins.cancelAccount(id)
			case "shutdown":
				err = NewHarnessService(m).ServiceShutdown()
			case "remove":
				err = m.RemoveAccount("vibe", id)
			case "save":
				err = m.SetAccountAPIKey("vibe", id, "saved-key")
				if readAccountEnvFile(m.accountDir("vibe", id))["MISTRAL_API_KEY"] != "saved-key" {
					t.Error("API key missing")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			r.waitVibeDone(id)
			if action != "remove" {
				lock, err := m.lockAccount("vibe", id, 0)
				if err != nil {
					t.Fatal(err)
				}
				lock.Release()
			}
		})
	}
}

func TestHarnessLoginSucceeds(t *testing.T) {
	want := map[string]swarm.HarnessLoginPrompt{
		"claude": {Kind: swarm.HarnessPromptPasteCode, URL: mockClaudeURL},
		"codex":  {Kind: swarm.HarnessPromptDeviceCode, URL: mockCodexURL, UserCode: "TOG8-E1N33"},
		"grok":   {Kind: swarm.HarnessPromptDeviceCode, URL: mockGrokURL, UserCode: "VGB5-A5AR"},
		"vibe":   {Kind: swarm.HarnessPromptDeviceCode, URL: mockVibeURL, UserCode: "WXYZ-1234"},
		"agy":    {Kind: swarm.HarnessPromptPasteCode, URL: mockAgyURL},
	}
	for _, harness := range loginHarnesses() {
		t.Run(harness, func(t *testing.T) {
			r := newLoginRig(t, "ok")
			acc, other := r.account(harness), r.account(harness)
			first := r.start(harness, acc)
			if first.State != swarm.HarnessLoginStarting || first.LoginID == "" || first.ExpiresAt == "" {
				t.Fatalf("start: %+v", first)
			}
			st := r.wait(first.LoginID, hasPrompt)
			if *st.Prompt != want[harness] || st.Message != loginSpecs[harness].hint || st.State != swarm.HarnessLoginWaiting ||
				st.AcceptsInput != (st.Prompt.Kind == swarm.HarnessPromptPasteCode) {
				t.Fatalf("prompt: %+v %+v", st, st.Prompt)
			}
			if got := r.status(harness, acc); got != "auth-needed" {
				t.Fatalf("status before the sign-in is confirmed: %s", got)
			}
			if st.AcceptsInput {
				if st, err := r.l.SubmitLogin(st.LoginID, "  "+mockGoodCode+"\n"); err != nil || st.AcceptsInput || st.State != swarm.HarnessLoginVerifying {
					t.Fatalf("submit: %+v %v", st, err)
				}
				if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err == nil {
					t.Fatal("a second code was accepted")
				}
			} else {
				if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err == nil {
					t.Fatal("a device-code sign-in accepted a pasted code")
				}
				r.confirm()
			}
			st = r.wait(first.LoginID, isFinal)
			if st.State != swarm.HarnessLoginSucceeded || st.Prompt != nil || st.AcceptsInput || st.Message != "" {
				t.Fatalf("final: %+v", st)
			}
			if a, b := r.status(harness, acc), r.status(harness, other); a != "ready" || b != "auth-needed" {
				t.Fatalf("signed in: %s, other account: %s", a, b)
			}
			r.waitProcesses(0)

			// The refreshed account state follows the end of the sign-in.
			isReady := func(e emittedEvent) bool {
				h, ok := e.data.(swarm.HostHarness)
				return ok && slices.ContainsFunc(h.Accounts, func(a swarm.HostHarnessAccount) bool {
					return a.ID == acc && a.AuthStatus == "ready"
				})
			}
			var events []emittedEvent
			for deadline := time.Now().Add(10 * time.Second); !slices.ContainsFunc(events, isReady); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no harness.changed event with the ready account")
				}
				r.mu.Lock()
				events = slices.Clone(r.events)
				r.mu.Unlock()
			}
			var last swarm.HarnessLogin
			for _, e := range events {
				if v, ok := e.data.(swarm.HarnessLogin); ok {
					if v.Seq <= last.Seq {
						t.Fatalf("seq went from %d to %d", last.Seq, v.Seq)
					}
					last = v
				} else if isReady(e) && !last.State.Final() {
					t.Fatal("the account was reported ready before the sign-in ended")
				}
			}
			if last != st {
				t.Fatalf("last event: %+v", last)
			}
			r.assertNoSecrets()
			if stale, _ := os.ReadDir(r.l.stagingDir()); len(stale) > 0 {
				t.Errorf("left behind: %v", stale)
			}
		})
	}
}

func TestHarnessLoginRejectedCode(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("claude")
	st := r.wait(r.start("claude", acc).LoginID, hasPrompt)
	var texts []string
	for _, bad := range []string{"", "  ", "bad-code with spaces", "bad-code\nsecond", "bad-code" + strings.Repeat("x", 5000), "bad-codé"} {
		_, err := r.l.SubmitLogin(st.LoginID, bad)
		if err == nil {
			t.Fatalf("%q was accepted", bad)
		}
		texts = append(texts, err.Error())
	}
	if _, err := r.l.SubmitLogin(st.LoginID, "bad-code"); err != nil {
		t.Fatal(err)
	}
	st = r.wait(st.LoginID, isFinal)
	if st.State != swarm.HarnessLoginFailed || !strings.Contains(st.Message, "not accepted") {
		t.Fatalf("final: %+v", st)
	}
	if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err == nil {
		t.Fatal("an ended sign-in accepted a code")
	}
	r.waitProcesses(0)
	r.assertNoSecrets(texts...)
}

func TestHarnessLoginFailures(t *testing.T) {
	for _, tc := range []struct {
		scenario, harness string
		state             swarm.HarnessLoginState
		message           string
	}{
		{"silent", "claude", swarm.HarnessLoginFailed, loginNoPrompt},
		{"silent", "vibe", swarm.HarnessLoginFailed, loginNoPrompt},
		{"wrong-version", "vibe", swarm.HarnessLoginFailed, loginNoPrompt},
		{"missing-version", "vibe", swarm.HarnessLoginFailed, loginNoPrompt},
		{"evil", "codex", swarm.HarnessLoginFailed, loginNoPrompt},
		{"evil", "vibe", swarm.HarnessLoginFailed, loginNoPrompt},
		{"no-prompt", "claude", swarm.HarnessLoginFailed, loginNoPrompt},
		{"no-prompt", "codex", swarm.HarnessLoginFailed, loginNoPrompt},
		{"crash", "grok", swarm.HarnessLoginFailed, "The host could not reach the sign-in service. Check its network connection."},
		{"crash", "vibe", swarm.HarnessLoginFailed, loginFailedMessage},
		// Exit code 0 is not enough: the probe has to see the login.
		{"no-login", "codex", swarm.HarnessLoginFailed, loginNotSeen},
		{"no-login", "vibe", swarm.HarnessLoginFailed, loginNotSeen},
		{"no-login", "claude", swarm.HarnessLoginFailed, loginNotSeen},
		{"empty-login", "claude", swarm.HarnessLoginFailed, loginNotSeen},
		{"empty-login", "grok", swarm.HarnessLoginFailed, loginNotSeen},
		{"empty-login", "vibe", swarm.HarnessLoginFailed, loginNotSeen},
		{"callback", "claude", swarm.HarnessLoginFailed, loginNoPrompt},
		{"swap", "codex", swarm.HarnessLoginFailed, loginNotSaved},
		// A status command that fails without an answer does not confirm the login.
		{"status:1:{}", "claude", swarm.HarnessLoginFailed, loginNotSeen},
		{"status:0:", "claude", swarm.HarnessLoginFailed, loginNotSeen},
	} {
		t.Run(tc.scenario+"/"+tc.harness, func(t *testing.T) {
			r := newLoginRig(t, tc.scenario)
			switch tc.scenario {
			case "silent":
				r.l.promptTimeout = 1500 * time.Millisecond
			case "evil", "callback":
				r.l.unknownPage = 300 * time.Millisecond // much earlier than the prompt timeout
			}
			acc := r.account(tc.harness)
			st := r.start(tc.harness, acc)
			if tc.message == loginNotSeen || tc.scenario == "swap" {
				if r.wait(st.LoginID, hasPrompt).AcceptsInput {
					if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err != nil {
						t.Fatal(err)
					}
				}
				r.confirm()
			}
			st = r.wait(st.LoginID, isFinal)
			if st.State != tc.state || st.Message != tc.message {
				t.Fatalf("final: %+v", st)
			}
			if got := r.status(tc.harness, acc); got != "auth-needed" {
				t.Fatalf("status: %s", got)
			}
			r.waitProcesses(0)
			r.assertNoSecrets()
		})
	}
}

// Every way to end a sign-in early kills the CLI with its descendants and keeps the login that the account had.
func TestHarnessLoginEndedEarly(t *testing.T) {
	files := map[string][]string{
		"claude": {".credentials.json"}, "codex": {"auth.json"}, "grok": {"auth.json"}, "vibe": {"oidc_tokens.json"},
		"agy": {"antigravity-cli/antigravity-oauth-token", "antigravity-cli/cache/acp-auth-state.json"},
	}
	seed := func(t *testing.T, r *loginRig, harness, acc string) map[string]string {
		old := map[string]string{}
		for _, name := range files[harness] {
			path := filepath.Join(r.m.accountDir(harness, acc), filepath.FromSlash(name))
			old[path] = strings.ReplaceAll(mockCredential(filepath.Base(path)), mockToken, "sk-old-login")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(old[path]), 0o600); err != nil {
				t.Fatal(err)
			}
			hourAgo := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, hourAgo, hourAgo); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.status(harness, acc); got != "ready" {
			t.Fatalf("seeded login: %s", got)
		}
		return old
	}
	unchanged := func(t *testing.T, old map[string]string) {
		t.Helper()
		for path, want := range old {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("the old login changed: %q %v", got, err)
			}
		}
	}
	for _, harness := range loginHarnesses() {
		// A command that ends well without a new login is not a success, although the probe still sees the old one.
		for scenario, state := range map[string]swarm.HarnessLoginState{
			"ok": swarm.HarnessLoginSucceeded, "no-login": swarm.HarnessLoginFailed, "save-crash": swarm.HarnessLoginFailed,
		} {
			t.Run(harness+"/again/"+scenario, func(t *testing.T) {
				r := newLoginRig(t, scenario)
				acc := r.account(harness)
				old := seed(t, r, harness, acc)
				st := r.wait(r.start(harness, acc).LoginID, hasPrompt)
				if st.AcceptsInput {
					if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err != nil {
						t.Fatal(err)
					}
				}
				r.confirm()
				if st = r.wait(st.LoginID, isFinal); st.State != state || st.Message == "" {
					t.Fatalf("final: %+v", st)
				}
				if state == swarm.HarnessLoginFailed {
					unchanged(t, old)
				} else if got, err := os.ReadFile(filepath.Join(r.m.accountDir(harness, acc), loginSpecs[harness].files[0])); err != nil ||
					!strings.Contains(string(got), mockToken) {
					t.Errorf("new login: %q %v", got, err)
				}
				if got := r.status(harness, acc); got != "ready" {
					t.Errorf("status: %s", got)
				}
			})
		}
		for _, how := range []string{"cancel", "timeout", "shutdown", "remove"} {
			t.Run(harness+"/"+how, func(t *testing.T) {
				r := newLoginRig(t, "ok")
				if how == "timeout" {
					r.l.timeout = 3 * time.Second
				}
				acc := r.account(harness)
				dir := r.m.accountDir(harness, acc)
				old := seed(t, r, harness, acc)
				st := r.wait(r.start(harness, acc).LoginID, hasPrompt)
				r.waitProcesses(2) // the CLI and its child

				state, msg := swarm.HarnessLoginCancelled, ""
				switch how {
				case "cancel":
					got, err := r.l.CancelLogin(st.LoginID)
					if err != nil || got.State != state {
						t.Fatalf("cancel: %+v %v", got, err)
					}
					if again, err := r.l.CancelLogin(st.LoginID); err != nil || again != got {
						t.Fatalf("second cancel: %+v %v", again, err)
					}
				case "timeout":
					state, msg = swarm.HarnessLoginTimedOut, loginTooLong
					if harness == "codex" {
						msg += " " + loginSpecs["codex"].hint
					}
				case "shutdown":
					msg = loginStoppedByHost
					r.l.Close()
					if _, err := r.l.StartLogin(harness, acc); err == nil {
						t.Fatal("a sign-in started after Close")
					}
				case "remove":
					if err := r.l.RemoveAccount(harness, acc); err != nil {
						t.Fatal(err)
					}
					r.waitProcesses(0)
					if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("account directory: %v", err)
					}
					if got, err := r.l.Login(st.LoginID); err != nil || got.State != state || got.Message != loginRemoved || got.Prompt != nil {
						t.Fatalf("sign-in of a removed account: %+v %v", got, err)
					}
					if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); !errors.Is(err, swarm.ErrHarnessLoginUnknown) {
						t.Fatalf("submit to a removed account: %v", err)
					}
					return
				}
				st = r.wait(st.LoginID, isFinal)
				if st.State != state || st.Message != msg || st.Prompt != nil || st.AcceptsInput {
					t.Fatalf("final: %+v", st)
				}
				r.waitProcesses(0)
				unchanged(t, old)
				if how != "shutdown" {
					if got := r.status(harness, acc); got != "ready" {
						t.Errorf("status: %s", got)
					}
				}
				if left, _ := os.ReadDir(r.l.stagingDir()); len(left) > 0 {
					t.Errorf("left behind: %v", left)
				}
				r.assertNoSecrets()
			})
		}
	}
}

func TestHarnessLoginOnePerAccount(t *testing.T) {
	r := newLoginRig(t, "ok")
	a, b := r.account("claude"), r.account("claude")
	first := r.start("claude", a)
	_, err := r.l.StartLogin("claude", a)
	var active *swarm.HarnessLoginActiveError
	if !errors.As(err, &active) || active.Current.LoginID != first.LoginID {
		t.Fatalf("second start: %v", err)
	}
	other := r.wait(r.start("claude", b).LoginID, hasPrompt)
	r.wait(first.LoginID, hasPrompt)
	if _, err := r.l.CancelLogin(first.LoginID); err != nil {
		t.Fatal(err)
	}
	second := r.wait(r.start("claude", a).LoginID, hasPrompt)

	// Whatever still refers to the replaced sign-in must not reach the new one.
	if _, err := r.l.SubmitLogin(first.LoginID, mockGoodCode); !errors.Is(err, swarm.ErrHarnessLoginUnknown) {
		t.Fatalf("late submit: %v", err)
	}
	if _, err := r.l.CancelLogin(first.LoginID); !errors.Is(err, swarm.ErrHarnessLoginUnknown) {
		t.Fatalf("late cancel: %v", err)
	}
	for _, id := range []string{other.LoginID, second.LoginID} {
		if st, err := r.l.Login(id); err != nil || !st.AcceptsInput {
			t.Fatalf("%+v %v", st, err)
		}
	}
	if got := r.l.Logins(); len(got) != 2 {
		t.Fatalf("logins: %+v", got)
	}
}

func TestHarnessLoginRefused(t *testing.T) {
	r := newLoginRig(t, "ok")
	key, plain := r.account("grok"), r.account("grok")
	if err := r.m.SetAccountAPIKey("grok", key, "xai-key"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{{"grok", key}, {"grok", ""}, {"grok", "acc-99"}, {"grok", "../grok/" + plain}, {"claude", plain}, {"nope", plain}, {"", plain}} {
		_, err := r.l.StartLogin(tc[0], tc[1])
		if swarm.SafeHarnessMessage(err, "unsafe") == "unsafe" {
			t.Errorf("start %v: %v", tc, err)
		}
	}
	for _, label := range []string{"", " ", "a\nb", strings.Repeat("x", 101)} {
		if _, err := r.l.AddAccount("grok", label); swarm.SafeHarnessMessage(err, "unsafe") == "unsafe" {
			t.Errorf("label %q: %v", label, err)
		}
	}
	for _, err := range []error{r.l.RemoveAccount("grok", "acc-99"), r.l.SetActiveAccount("grok", "acc-99"), r.l.SetActiveAccount("nope", key)} {
		if swarm.SafeHarnessMessage(err, "unsafe") == "unsafe" {
			t.Error(err)
		}
	}
	if err := os.RemoveAll(r.m.installDir("codex")); err != nil {
		t.Fatal(err)
	}
	if h := r.harness("codex"); h.Installed || h.LoginSupported || h.LoginNote == "" {
		t.Errorf("not installed: %+v", h)
	}
}

func TestHarnessLoginSurvivesRestart(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("codex")
	st := r.wait(r.start("codex", acc).LoginID, hasPrompt)
	file := filepath.Join(r.stateDir, "harnesses", loginsFile)
	saved, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(saved), "TOG8") || strings.Contains(string(saved), "https:") {
		t.Fatalf("saved state: %s %v", saved, err)
	}
	r.l.Close()
	// As if the daemon had been killed instead.
	if err := os.WriteFile(file, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(r.l.stagingDir(), "codex-123")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	r.open()
	got, err := r.l.Login(st.LoginID)
	if err != nil || got.State != swarm.HarnessLoginFailed || got.Message != loginStoppedByHost || got.Seq <= st.Seq {
		t.Fatalf("after the restart: %+v %v", got, err)
	}
	waitGone(t, stale)
	if next := r.start("codex", acc); next.Seq <= st.Seq {
		t.Fatalf("seq went back from %d to %d", st.Seq, next.Seq)
	}
}

// A machine-wide Google login makes every agy account usable, but it is not the account's own.
func TestHarnessListMarksSharedAgyLogin(t *testing.T) {
	r := newLoginRig(t, "shared")
	acc := r.account("agy")
	if a := r.harness("agy").Accounts[0]; a.ID != acc || a.AuthStatus != "ready" || !a.Shared {
		t.Fatalf("shared: %+v", a)
	}
	if r.l.probeLogin("agy", acc, r.m.accountDir("agy", acc), nil) {
		t.Fatal("the shared login counts as the account's own")
	}
	state := filepath.Join(r.m.accountDir("agy", acc), "antigravity-cli", "cache", "acp-auth-state.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte(mockCredential("acp-auth-state.json")), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := r.harness("agy").Accounts[0]; a.AuthStatus != "ready" || a.Shared {
		t.Fatalf("own: %+v", a)
	}
}

// The desktop app and apex-swarmd each have a HarnessManager on the same directory.
func TestHarnessManagersShareRegistry(t *testing.T) {
	dir := t.TempDir()
	noProbe := func(string, string) (bool, string) { return false, "" }
	a, b := NewHarnessManager(dir, nil), NewHarnessManager(dir, nil)
	a.probeAuth, b.probeAuth = noProbe, noProbe
	var wg sync.WaitGroup
	for i, m := range []*HarnessManager{a, b, a, b, a, b} {
		wg.Go(func() {
			if _, err := m.AddAccount("grok", fmt.Sprint("n", i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	ids := map[string]bool{}
	for _, acc := range a.ListAccountsMeta() {
		ids[acc.ID] = true
	}
	if len(ids) != 6 {
		t.Fatalf("accounts of a: %v", ids)
	}
	var first string
	for id := range ids {
		first = id
	}
	if err := b.SetActiveAccount("grok", first); err != nil {
		t.Fatal(err)
	}
	if got := a.ActiveAccountID("grok"); got != first {
		t.Fatalf("active account of a: %q, want %q", got, first)
	}
	if err := a.RemoveAccount("grok", first); err != nil {
		t.Fatal(err)
	}
	if err := b.SetActiveAccount("grok", first); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("removed account in b: %v", err)
	}
}

// Another process that hangs with a lock delays a change, which then fails without changing anything. Reading goes on. A
// dead process holds no lock.
func TestHarnessRegistryStuckLock(t *testing.T) {
	m := NewHarnessManager(t.TempDir(), nil)
	first, err := m.AddAccount("grok", "First")
	if err != nil {
		t.Fatal(err)
	}
	stuck, err := store.Lock(filepath.Join(m.root, "registry.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = m.AddAccount("grok", "Second")
	if took := time.Since(start); !errors.Is(err, ErrHarnessRegistryBusy) || took > registryLockTimeout+3*time.Second {
		t.Fatalf("add: %v after %s", err, took)
	}
	start = time.Now()
	if got := m.ListAccountsMeta(); len(got) != 1 || got[0].ID != first.ID || time.Since(start) > time.Second {
		t.Fatalf("read: %+v after %s", got, time.Since(start))
	}
	stuck.Release()
	if second, err := m.AddAccount("grok", "Second"); err != nil || second.ID != "acc-2" {
		t.Fatalf("add after the lock is free: %+v %v", second, err)
	}
}

// A registry that cannot be read or written is not replaced, and a failed removal leaves the account whole.
func TestHarnessRegistryErrors(t *testing.T) {
	m := NewHarnessManager(t.TempDir(), nil)
	acc, err := m.AddAccount("grok", "Work")
	if err != nil {
		t.Fatal(err)
	}
	login := filepath.Join(acc.ConfigDir, "auth.json")
	if err := os.WriteFile(login, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		if _, err := m.AddAccount("grok", "More"); err == nil {
			t.Errorf("%s: added", what)
		}
		if err := m.RemoveAccount("grok", acc.ID); err == nil {
			t.Errorf("%s: removed", what)
		}
		if got := m.ListAccountsMeta(); len(got) != 1 || got[0].ID != acc.ID {
			t.Errorf("%s: accounts %+v", what, got)
		}
		if _, err := os.Stat(login); err != nil {
			t.Errorf("%s: the login is gone: %v", what, err)
		}
	}
	if err := os.WriteFile(m.registryPath(), []byte(`{"accounts":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	check("damaged")
	if got, _ := os.ReadFile(m.registryPath()); string(got) != `{"accounts":[` {
		t.Errorf("the damaged file was replaced: %s", got)
	}
	for _, bad := range []string{
		"", "null", "{}", `{"version":2}`, `{"version":1,"accounts":[{"id":"../x","harness":"grok"}]}`,
		`{"version":1,"accounts":[{"id":"acc-1","harness":"grok"},{"id":"acc-1","harness":"grok"}]}`,
		`{"version":1,"activeAccounts":{"grok":"acc-1"}}`,
		`{"version":1,"activeAccounts":{"grok":"acc-1"},"accounts":[{"id":"acc-1","harness":"codex"}]}`,
	} {
		if err := os.WriteFile(m.registryPath(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewHarnessManager(filepath.Dir(m.root), nil).AddAccount("grok", "More"); err == nil { // reads it first
			t.Errorf("%q was taken for a registry", bad)
		}
	}
	if err := os.Remove(m.registryPath()); err != nil {
		t.Fatal(err)
	}
	check("deleted") // m knows that there was one
	if _, err := m.AddCustomModel("grok", "", "grok-test", ""); err == nil {
		t.Error("a model was added to the default account of a deleted registry")
	}
	// Without a registry, a new account does not get the directory of an old one.
	other := NewHarnessManager(filepath.Dir(m.root), nil)
	if more, err := other.AddAccount("grok", "More"); err != nil || more.ID != "acc-2" || other.RemoveAccount("grok", more.ID) != nil {
		t.Errorf("without a registry: %+v %v", more, err)
	}
	if err := os.Remove(m.registryPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.registryPath(), "in the way"), 0o700); err != nil { // cannot be read or replaced
		t.Fatal(err)
	}
	check("unwritable")
	if err := os.RemoveAll(m.registryPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.registryPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveAccount("grok", acc.ID); err != nil {
		t.Error(err)
	}
}

func TestHarnessLoginUnsupported(t *testing.T) {
	r := newLoginRig(t, "ok")
	for goos, refused := range map[string][]string{"linux": nil, "windows": {"agy"}, "darwin": {"agy", "claude"}} {
		r.m.hostOS = goos
		for _, h := range r.l.List().Harnesses {
			if want := !slices.Contains(refused, h.ID); h.LoginSupported != want || (h.LoginNote == "") != want {
				t.Errorf("%s on %s: %v %q", h.ID, goos, h.LoginSupported, h.LoginNote)
			}
		}
	}
	acc := r.account("claude")
	r.m.hostOS = "darwin"
	if _, err := r.l.StartLogin("claude", acc); err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Errorf("claude on a Mac: %v", err)
	}
}

func TestHarnessUnknownAccountTouchesNothing(t *testing.T) {
	r := newLoginRig(t, "ok")
	r.account("claude")
	for _, id := range []string{"", "acc-9", "../acc-1", "x/../../../../escaped"} {
		if err := r.l.RemoveAccount("claude", id); err == nil {
			t.Errorf("%q was removed", id)
		}
		if _, err := r.l.StartLogin("claude", id); err == nil {
			t.Errorf("%q was signed in", id)
		}
	}
	if files, _ := os.ReadDir(filepath.Join(r.m.root, "locks")); len(files) > 0 {
		t.Errorf("lock files: %v", files)
	}
}

// While an account is signed in, no other process changes it: the desktop app can use the same state directory.
func TestHarnessLoginLocksAccount(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("claude")
	desktop := NewHarnessManager(r.stateDir, nil)
	opened := 0
	desktop.openGUI = func(string) error { opened++; return nil }
	st := r.wait(r.start("claude", acc).LoginID, hasPrompt)
	if err := desktop.RemoveAccount("claude", acc); !errors.Is(err, ErrAccountBusy) {
		t.Errorf("remove: %v", err)
	}
	if err := desktop.SetAccountAPIKey("claude", acc, "sk-key"); !errors.Is(err, ErrAccountBusy) {
		t.Errorf("api key: %v", err)
	}
	if _, err := desktop.LaunchAccountSignIn("claude", acc); !errors.Is(err, ErrAccountBusy) || opened > 0 {
		t.Errorf("sign in: %v", err)
	}
	if got := r.status("claude", acc); got != "auth-needed" {
		t.Errorf("status: %s", got)
	}
	if _, err := r.l.CancelLogin(st.LoginID); err != nil {
		t.Fatal(err)
	}
	if _, err := desktop.LaunchAccountSignIn("claude", acc); err != nil || opened != 1 {
		t.Errorf("sign in afterwards: %v", err)
	}
	if err := desktop.RemoveAccount("claude", acc); err != nil {
		t.Errorf("remove afterwards: %v", err)
	}
}

// Commands that do not read their input cannot stop a sign-in from being cancelled.
func TestHarnessLoginCommandDoesNotRead(t *testing.T) {
	r := newLoginRig(t, "no-read")
	for _, harness := range []string{"claude", "vibe"} {
		st := r.start(harness, r.account(harness))
		if harness == "claude" {
			r.wait(st.LoginID, hasPrompt)
			if _, err := r.l.SubmitLogin(st.LoginID, strings.Repeat("x", 4096)); err != nil {
				t.Fatal(err)
			}
		} else {
			r.waitProcesses(1)
		}
		start := time.Now()
		if st, err := r.l.CancelLogin(st.LoginID); err != nil || st.State != swarm.HarnessLoginCancelled || time.Since(start) > 5*time.Second {
			t.Fatalf("%s: %+v %v after %s", harness, st, err, time.Since(start))
		}
		r.waitProcesses(0)
	}
}

// A status command that hangs, prints without end and leaves processes behind costs a few seconds.
func TestHarnessAuthProbeIsBounded(t *testing.T) {
	r := newLoginRig(t, "stuck-probe")
	acc := r.account("claude")
	r.waitProcesses(0)
	start := time.Now()
	if got := r.status("claude", acc); got != "auth-needed" || time.Since(start) > authProbeTimeout+10*time.Second {
		t.Fatalf("%s after %s", got, time.Since(start))
	}
	r.waitProcesses(0)
}

// A cancellation counts until the new login is moved into the account.
func TestHarnessLoginCancelledWhileVerifying(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("codex")
	probe := r.m.probeAuth
	probing, proceed := make(chan string, 10), make(chan struct{})
	r.m.probeAuth = func(harness, dir string) (bool, string) {
		if strings.HasPrefix(dir, r.l.stagingDir()) {
			probing <- dir
			<-proceed
		}
		return probe(harness, dir)
	}
	st := r.wait(r.start("codex", acc).LoginID, hasPrompt)
	r.confirm()
	<-probing
	ended := make(chan swarm.HarnessLogin)
	go func() {
		st, _ := r.l.CancelLogin(st.LoginID)
		ended <- st
	}()
	r.l.mu.Lock()
	lg := r.l.latest[loginKey{"codex", acc}]
	r.l.mu.Unlock()
	<-lg.stop
	close(proceed)
	if got := <-ended; got.State != swarm.HarnessLoginCancelled {
		t.Fatalf("cancel: %+v", got)
	}
	if got := r.status("codex", acc); got != "auth-needed" {
		t.Fatalf("status: %s", got)
	}
}

// If the account does not work with the new login, it gets its old files back.
func TestHarnessLoginRollsBack(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("claude")
	dir := r.m.accountDir("claude", acc)
	old := map[string]string{
		".credentials.json": `{"claudeAiOauth":{"accessToken":"sk-old-login"}}`,
		claudeStateFile:     `{"oauthAccount":{"emailAddress":"old@example.com"},"projects":{"a":1}}`,
	}
	for name, data := range old {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	probe := r.m.probeAuth
	signIn := func() swarm.HarnessLogin {
		t.Helper()
		st := r.wait(r.start("claude", acc).LoginID, hasPrompt)
		if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err != nil {
			t.Fatal(err)
		}
		return r.wait(st.LoginID, isFinal)
	}
	r.m.probeAuth = func(harness, d string) (bool, string) { return d != dir, "" }
	if st := signIn(); st.State != swarm.HarnessLoginFailed || st.Message != loginNotSeen {
		t.Fatalf("final: %+v", st)
	}
	for name, want := range old {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s: %s %v", name, got, err)
		}
	}
	noBackups := func(what string) {
		t.Helper()
		if left := r.m.loginBackups(privatefs.NewRetryBudget(t.Context()), "claude", acc); len(left) > 0 {
			t.Errorf("%s: backups are left: %v", what, left)
		}
	}
	noBackups("undone")

	// If that is not possible, the operator is told, and the old login stays in the backup.
	credentials := filepath.Join(dir, ".credentials.json")
	r.m.probeAuth = func(harness, d string) (bool, string) {
		if d == dir { // something else takes the place of the file
			_ = os.Remove(credentials)
			_ = os.MkdirAll(filepath.Join(credentials, "in the way"), 0o700)
		}
		return d != dir, ""
	}
	if st := signIn(); st.State != swarm.HarnessLoginFailed || st.Message != loginNotRestored {
		t.Fatalf("final: %+v", st)
	}
	kept := r.m.loginBackups(privatefs.NewRetryBudget(t.Context()), "claude", acc)
	if len(kept) != 1 {
		t.Fatalf("backups: %v", kept)
	}
	if got, err := os.ReadFile(filepath.Join(kept[0].path(), ".credentials.json")); err != nil || string(got) != old[".credentials.json"] {
		t.Errorf("backup: %s %v", got, err)
	}
	r.l.Close() // ends the probes of the first sign-in
	if err := os.RemoveAll(credentials); err != nil {
		t.Fatal(err)
	}
	r.open()
	if err := os.WriteFile(credentials, []byte(old[".credentials.json"]), 0o600); err != nil {
		t.Fatal(err)
	}
	r.m.probeAuth = probe
	if st := signIn(); st.State != swarm.HarnessLoginSucceeded || st.Message != loginRestartNote {
		t.Fatalf("final: %+v", st)
	}
	noBackups("signed in")
	var state struct {
		OAuthAccount struct{ EmailAddress string }
		Projects     map[string]int
		UserID       string
	}
	data, err := os.ReadFile(filepath.Join(dir, claudeStateFile))
	if err != nil || json.Unmarshal(data, &state) != nil || state.OAuthAccount.EmailAddress != "new@example.com" ||
		state.Projects["a"] != 1 || state.UserID != "" {
		t.Errorf("%s: %s %v", claudeStateFile, data, err)
	}
}

// A login that somebody else saved during the last check is newer than the one that is put back.
func TestHarnessLoginUndoKeepsNewerLogin(t *testing.T) {
	for name, newer := range map[string]string{
		"login":           `{"tokens":{"access_token":"sk-newer-login-0001"}}`,
		"API key":         `{"OPENAI_API_KEY":"sk-newer-key-0000001"}`,
		"short login":     `{"tokens":{"access_token":"x"}}`,
		"unknown kind":    `{"auth_mode":"future","session":{"value":"0123456789abcdef"}}`,
		"not JSON at all": `half a fi`,
	} {
		t.Run(name, func(t *testing.T) { testUndoKeeps(t, newer) })
	}
}

func testUndoKeeps(t *testing.T, newer string) {
	r := newLoginRig(t, "ok")
	acc := r.account("codex")
	dir := r.m.accountDir("codex", acc)
	path := filepath.Join(dir, "auth.json")
	const old = `{"tokens":{"access_token":"sk-old-login"}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	r.m.probeAuth = func(_, d string) (bool, string) {
		if d == dir {
			once.Do(func() { _ = os.WriteFile(path, []byte(newer), 0o600) })
		}
		return d != dir, ""
	}
	st := r.wait(r.start("codex", acc).LoginID, hasPrompt)
	r.confirm()
	if st = r.wait(st.LoginID, isFinal); st.State != swarm.HarnessLoginFailed || st.Message != loginFilesChanged {
		t.Fatalf("final: %+v", st)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != newer {
		t.Errorf("the newer login: %s %v", got, err)
	}
	kept := r.m.loginBackups(privatefs.NewRetryBudget(t.Context()), "codex", acc)
	if len(kept) != 1 {
		t.Fatalf("backups: %v", kept)
	}
	if got, err := os.ReadFile(filepath.Join(kept[0].path(), "auth.json")); err != nil || string(got) != old {
		t.Errorf("backup: %s %v", got, err)
	}
	if err := r.l.RemoveAccount("codex", acc); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept[0].path()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the backup of a removed account: %v", err)
	}
}

// The terminal of a local sign-in keeps the account's lock until its command has ended.
func TestTerminalSignInHoldsLock(t *testing.T) {
	m := NewHarnessManager(filepath.Join(t.TempDir(), "it's"), nil)
	acc, err := m.AddAccount("grok", "Wörk \"1\"")
	if err != nil {
		t.Fatal(err)
	}
	dir, lock := t.TempDir(), m.accountLockPath("grok", acc.ID)
	dirs := []string{acc.ConfigDir, filepath.Dir(acc.ConfigDir), filepath.Dir(filepath.Dir(acc.ConfigDir))}
	started, finish := filepath.Join(dir, "started"), filepath.Join(dir, "finish")
	terminal := func(wait time.Duration) *exec.Cmd {
		s := terminalSignIn{lock: lock, registry: m.registryPath(), dirs: dirs, harness: "grok", account: acc.ID, wait: wait}
		if runtime.GOOS == "windows" {
			s.cmd = fmt.Sprintf("Set-Content -Path %s -Value x\nwhile (-not (Test-Path %s)) { Start-Sleep -Milliseconds 20 }", psQuote(started), psQuote(finish))
			return exec.Command("powershell.exe", "-NoProfile", "-EncodedCommand", encodePowerShellCommand(s.script()))
		}
		if exec.Command("perl", "-MJSON::PP", "-e", "1").Run() != nil {
			t.Skip("no Perl")
		}
		s.cmd = "V=x; echo $V > " + shellQuote(started) + "; while [ ! -e " + shellQuote(finish) + " ]; do sleep 0.02; done"
		return exec.Command("/bin/sh", "-c", s.script())
	}

	held, err := store.Lock(lock, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := terminal(0).CombinedOutput(); !strings.Contains(string(out), terminalLockBusy) {
		t.Errorf("without the lock: %s", out)
	}
	if _, err := os.Stat(started); err == nil {
		t.Fatal("the command ran without the lock")
	}
	cmd := terminal(time.Minute) // waits for ApexCode to let go
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	held.Release()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
	}
	if fl, err := store.Lock(lock, 0); err == nil {
		fl.Release()
		t.Error("the lock is free while the command runs")
	}
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Error(err)
	}
	fl, err := store.Lock(lock, 0)
	if err != nil {
		t.Fatalf("the lock after the command: %v", err)
	}
	fl.Release()

	// The account can change until the terminal has the lock.
	refused := func(what string) {
		t.Helper()
		if err := os.RemoveAll(started); err != nil {
			t.Fatal(err)
		}
		out, _ := terminal(0).CombinedOutput()
		if _, err := os.Stat(started); err == nil || !strings.Contains(string(out), terminalAccountGone) {
			t.Errorf("%s: the command ran: %v, output %s", what, err == nil, out)
		}
	}
	for _, dir := range dirs {
		aside := filepath.Join(m.root, "aside")
		if err := errors.Join(os.Rename(dir, aside), linkDir(aside, dir)); err != nil {
			t.Fatal(err)
		}
		refused("linked " + filepath.Base(dir))
		if err := errors.Join(os.Remove(dir), os.Rename(aside, dir)); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.RemoveAccount("grok", acc.ID); err != nil {
		t.Fatal(err)
	}
	refused("removed")
	if err := os.MkdirAll(acc.ConfigDir, 0o700); err != nil { // files that could not be deleted
		t.Fatal(err)
	}
	refused("removed, with files left")
	if err := os.WriteFile(m.registryPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("damaged registry")
}

// An account that another process removed is not used again because the registry cannot be read any more.
func TestHarnessStaleAccountIsNotUsed(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("grok")
	if id, err := r.l.SessionAccount("grok", ""); err != nil || id != acc {
		t.Fatalf("default account: %q %v", id, err)
	}
	if _, err := r.m.ResolveAccountLaunch("grok", acc); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, want error) {
		t.Helper()
		if _, err := r.l.SessionAccount("grok", acc); swarm.SafeHarnessMessage(err, "unsafe") == "unsafe" {
			t.Errorf("%s: session account: %v", what, err)
		}
		if _, err := r.l.StartLogin("grok", acc); swarm.SafeHarnessMessage(err, "unsafe") == "unsafe" {
			t.Errorf("%s: sign-in: %v", what, err)
		}
		if _, err := r.m.ResolveAccountLaunch("grok", acc); !errors.Is(err, acp.ErrAccountUnavailable) || !errors.Is(err, want) {
			t.Errorf("%s: launch: %v", what, err)
		}
		if fl, err := r.m.lockAccount("grok", acc, 0); !errors.Is(err, want) {
			fl.Release()
			t.Errorf("%s: lock: %v", what, err)
		}
		if _, err := os.Stat(r.m.accountDir("grok", acc)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: account directory: %v", what, err)
		}
	}
	registry := r.m.registryPath()
	if err := NewHarnessManager(r.stateDir, nil).RemoveAccount("grok", acc); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("damaged", ErrHarnessRegistryUnreadable)
	if _, err := r.m.ResolveAccountLaunch("grok", ""); !errors.Is(err, acp.ErrAccountUnavailable) {
		t.Errorf("default account of a damaged registry: %v", err)
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	refused("missing", ErrHarnessRegistryUnreadable)
	if err := os.WriteFile(registry, after, 0o600); err != nil {
		t.Fatal(err)
	}
	refused("removed", ErrUnknownAccount)
}

// With accounts but no default, a session does not get the login of the machine.
func TestSessionAccountNeedsDefault(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("grok")
	data, err := os.ReadFile(r.m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	without := strings.Replace(string(data), `"grok": "`+acc+`"`, "", 1)
	if without == string(data) || os.WriteFile(r.m.registryPath(), []byte(without), 0o600) != nil {
		t.Fatalf("registry: %s", data)
	}
	if id, err := r.l.SessionAccount("grok", ""); err == nil || err.Error() != ErrNoDefaultAccount.Error() {
		t.Errorf("default: %q %v", id, err)
	}
	if id, err := r.l.SessionAccount("grok", acc); err != nil || id != acc {
		t.Errorf("named: %q %v", id, err)
	}
	if id, err := r.l.SessionAccount("codex", ""); err != nil || id != "" {
		t.Errorf("harness without accounts: %q %v", id, err)
	}
	if err := r.l.SetActiveAccount("grok", acc); err != nil {
		t.Fatal(err)
	}
	if id, err := r.l.SessionAccount("grok", ""); err != nil || id != acc {
		t.Errorf("after choosing one: %q %v", id, err)
	}
}

// Removing an account deletes nothing behind a link.
func TestRemoveAccountDoesNotFollowLinks(t *testing.T) {
	for _, what := range []string{"account", "harness", "accounts"} {
		t.Run(what, func(t *testing.T) {
			m := NewHarnessManager(t.TempDir(), nil)
			acc, err := m.AddAccount("grok", "Work")
			if err != nil {
				t.Fatal(err)
			}
			link := map[string]string{
				"account": acc.ConfigDir, "harness": filepath.Dir(acc.ConfigDir), "accounts": filepath.Dir(filepath.Dir(acc.ConfigDir)),
			}[what]
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			if err := errors.Join(os.Rename(link, elsewhere), linkDir(elsewhere, link)); err != nil {
				t.Fatal(err)
			}
			login := filepath.Join(acc.ConfigDir, "auth.json")
			if err := os.WriteFile(login, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(link, login)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.SetAccountAPIKey("grok", acc.ID, "xai-key"); err == nil {
				t.Error("an API key was saved behind the link")
			}
			if _, err := m.ResolveAccountLaunch("grok", acc.ID); !errors.Is(err, acp.ErrAccountUnavailable) {
				t.Errorf("launch: %v", err)
			}
			err = m.RemoveAccount("grok", acc.ID)
			if known := len(m.ListAccountsMeta()) == 1; known != (what != "account") || (err != nil) != known {
				t.Errorf("remove: %v, account still known: %v", err, known)
			}
			if _, err := os.Stat(filepath.Join(elsewhere, rel)); err != nil {
				t.Errorf("behind the link: %v", err)
			}
		})
	}
}

// A command from the environment does not make a session of apex-swarmd lose its account.
func TestAccountLaunchWithCommandOverride(t *testing.T) {
	m := newLoginRig(t, "ok").m // removing a claude account runs its logout command
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_CONNECTION", "")
	for harness, want := range map[string]string{"grok": "GROK_HOME=", "codex": "CODEX_HOME=", "claude": "CLAUDE_CONFIG_DIR=", "agy": ""} {
		t.Setenv(acp.OverrideEnv(harness), self+" --mock")
		acc, err := m.AddAccount(harness, "Work")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := m.ResolveAccountLaunch(harness, acc.ID)
		if err != nil || cfg.Command != self || cfg.Args[0] != "--mock" {
			t.Fatalf("%s: %+v %v", harness, cfg, err)
		}
		if harness == "agy" && !slices.Contains(cfg.Args, acc.ConfigDir) || harness != "agy" && !slices.Contains(cfg.Env, want+acc.ConfigDir) {
			t.Errorf("%s without its account: %+v", harness, cfg)
		}
		if _, err := m.ResolveAccountLaunch(harness, ""); !errors.Is(err, acp.ErrAccountUnavailable) {
			t.Errorf("%s: a session without an account although there is one: %v", harness, err)
		}
		if err := m.RemoveAccount(harness, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ResolveAccountLaunch(harness, acc.ID); !errors.Is(err, acp.ErrAccountUnavailable) {
			t.Errorf("%s: removed account: %v", harness, err)
		}
		if cfg, err := m.ResolveAccountLaunch(harness, ""); err != nil || cfg.Command != self {
			t.Errorf("%s: a harness without accounts: %+v %v", harness, cfg, err)
		}
	}
}

// A sign-in command cannot put a link to another file, or a file that is not a login, into the account.
func TestHarnessLoginPromotesOnlyPlainFiles(t *testing.T) {
	const good, first, second = `{"token":{"access_token":"x"}}`, "antigravity-cli/antigravity-oauth-token", "antigravity-cli/cache/acp-auth-state.json"
	for name, tc := range map[string]struct {
		staged, account func(dir string) error
		ok              bool
	}{
		"good":        {nil, nil, true},
		"not JSON":    {func(dir string) error { return os.WriteFile(filepath.Join(dir, second), []byte("x"), 0o600) }, nil, false},
		"a directory": {func(dir string) error { return os.Mkdir(filepath.Join(dir, second), 0o700) }, nil, false},
		"linked file": {func(dir string) error { return os.Symlink(filepath.Join(dir, first), filepath.Join(dir, second)) }, nil, false},
		"linked parent": {func(dir string) error {
			return errors.Join(os.Remove(filepath.Join(dir, "antigravity-cli", "cache")), linkDir(t.TempDir(), filepath.Join(dir, "antigravity-cli", "cache")),
				os.WriteFile(filepath.Join(dir, second), []byte("{}"), 0o600))
		}, nil, false},
		"linked account": {nil, func(dir string) error { return linkDir(t.TempDir(), filepath.Join(dir, "antigravity-cli")) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewHarnessManager(installTestDir(t), nil)
			budget := privatefs.NewRetryBudget(t.Context())
			staged, err := m.newStagedDir(budget, "agy")
			if err != nil {
				t.Fatal(err)
			}
			dir, accDir := staged.path(), m.accountDir("agy", "acc-1")
			if err := os.MkdirAll(accDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "antigravity-cli", "cache"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, first), []byte(good), 0o600); err != nil {
				t.Fatal(err)
			}
			for f, d := range map[*func(string) error]string{&tc.staged: dir, &tc.account: accDir} {
				if *f != nil {
					if err := (*f)(d); err != nil {
						t.Skip(err) // Windows without the right to make links
					}
				}
			}
			p := loginPromotion{m: m, t: loginTarget{spec: loginSpecs["agy"], harness: "agy", accDir: accDir}, account: "acc-1"}
			err = p.promote(budget, staged)
			if (err == nil) != tc.ok {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(accDir, first)); (err == nil) != tc.ok {
				t.Errorf("credentials in the account: %v", err)
			}
			if err := p.undo(); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(filepath.Join(accDir, first)); err == nil {
				t.Error("still there after undo")
			}
		})
	}
}

// A file that cannot be deleted yet is deleted later, or at the latest when the daemon starts again.
func TestHarnessLoginDiscardsLater(t *testing.T) {
	r := newLoginRig(t, "ok")
	r.l.sweepInterval = 50 * time.Millisecond
	dir := filepath.Join(r.l.stagingDir(), "claude-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	release := keepUndeletable(t, dir)
	own, err := r.m.ownDir(stagingName, "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	r.l.discard(own)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the test directory could be deleted: %v", err)
	}
	release()
	waitGone(t, dir)

	// The same for what an interrupted sign-in left. The directory of a new one stays.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	release = keepUndeletable(t, dir)
	r.l.Close()
	r.l.sweepInterval = 50 * time.Millisecond
	r.l.Start(func(string, any) {})
	time.Sleep(1200 * time.Millisecond) // the first attempts are over
	fresh := filepath.Join(r.l.stagingDir(), "claude-2")
	if err := os.Mkdir(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	release()
	waitGone(t, dir)
	if _, err := os.Stat(fresh); err != nil {
		t.Error(err)
	}
}

// What is deleted later is the directory that was meant, not one that has its path by then.
func TestHarnessLoginSweepsOnlyItsOwn(t *testing.T) {
	r := newLoginRig(t, "ok")
	for _, what := range []string{"replaced", "linked parent"} {
		staging, err := r.m.privateDir(stagingName)
		if err != nil {
			t.Fatal(err)
		}
		dir, elsewhere := filepath.Join(staging, "claude-1"), t.TempDir()
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		own, err := r.m.ownDir(stagingName, "claude-1")
		if err != nil {
			t.Fatal(err)
		}
		if what == "replaced" {
			err = errors.Join(os.Rename(dir, filepath.Join(elsewhere, "aside")), os.Mkdir(dir, 0o700))
		} else { // the same directory, but behind a link
			moved := filepath.Join(elsewhere, "staging")
			err = errors.Join(os.Rename(staging, moved), linkDir(moved, staging))
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := own.remove(); err == nil {
			t.Errorf("%s: no error", what)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func waitGone(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not deleted", path)
		}
	}
}

func TestHarnessLoginRefusesUnsafeAccount(t *testing.T) {
	r, _ := newInstallRig(t)
	if err := mockInstallFile(r.m, "grok"); err != nil {
		t.Fatal(err)
	}
	first, unsafe, last := r.account("grok"), r.account("grok"), r.account("grok")
	dir := r.m.accountDir("grok", unsafe)
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	makeWritableAccountDir(t, dir)
	env := filepath.Join(dir, "env.json")
	const original = `{"XAI_API_KEY":"mock"}`
	if err := os.WriteFile(env, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	h := r.harness("grok")
	if len(h.Accounts) != 3 || h.Accounts[1].AuthStatus != "auth-needed" || h.Accounts[1].HasAPIKey ||
		h.Accounts[1].AuthDetail != "check the permissions of this account directory on the host" {
		t.Fatalf("unsafe account not identified: %+v", h)
	}
	if safeAuthDetail(accountPermissionsDetail+" "+dir) != "" {
		t.Fatal("accepted host data appended to permission hint")
	}
	if r.l.probeLogin("grok", unsafe, dir, nil) {
		t.Fatal("verified a login in an unsafe account")
	}
	_, startErr := r.l.StartLogin("grok", unsafe)
	_, sessionErr := r.l.SessionAccount("grok", unsafe)
	for _, err := range []error{startErr, sessionErr, r.l.SetActiveAccount("grok", unsafe),
		r.m.SetAccountAPIKey("grok", unsafe, ""), r.l.RemoveAccount("grok", unsafe)} {
		if err != swarm.HarnessInstallPermissions {
			t.Fatalf("expected fixed permissions error, got %v", err)
		}
	}
	if r.m.resolveAccountDir("grok", unsafe) != "" || r.l.ActiveAccountID("grok") != first {
		t.Fatal("used or activated unsafe account")
	}
	if err := r.l.RemoveAccount("grok", first); err != nil {
		t.Fatal(err)
	}
	if h := r.harness("grok"); h.ActiveAccountID != last || len(h.Accounts) != 2 || h.Accounts[0].ID != unsafe {
		t.Fatalf("unsafe account removed or selected as default: %+v", h)
	}
	if got, err := os.ReadFile(env); err != nil || string(got) != original {
		t.Fatal("unsafe account contents changed")
	}
}

func TestHarnessLoginRefusesUnsafePromotionAndUndo(t *testing.T) {
	r, _ := newInstallRig(t)
	id := r.account("codex")
	dir := r.m.accountDir("codex", id)
	budget := privatefs.NewRetryBudget(t.Context())
	staged, err := r.m.newStagedDir(budget, "codex")
	if err != nil {
		t.Fatal(err)
	}
	const login = `{"tokens":{"access_token":"mock"}}`
	if err := os.WriteFile(filepath.Join(staged.path(), "auth.json"), []byte(login), 0600); err != nil {
		t.Fatal(err)
	}
	target := loginTarget{spec: loginSpecs["codex"], harness: "codex", accDir: dir}
	p := loginPromotion{m: r.m, t: target, account: id}
	if err := p.promote(budget, staged); err != nil {
		t.Fatal(err)
	}
	// A writable replacement with identical content must not be touched even by rollback.
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	makeWritableAccountDir(t, dir)
	file := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(file, []byte(login), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.undo(); err != swarm.HarnessInstallPermissions {
		t.Fatalf("undo: %v", err)
	}
	next := loginPromotion{m: r.m, t: target, account: id}
	if err := next.promote(privatefs.NewRetryBudget(t.Context()), staged); err != swarm.HarnessInstallPermissions || next.backup.info != nil {
		t.Fatalf("promote: %v", err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != login {
		t.Fatal("changed a login in an unsafe account")
	}
}

// linkDir makes a link to a directory: on Windows a junction, which needs no special rights.
func linkDir(target, link string) error {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
	}
	return os.Symlink(target, link)
}

// No directory between the harness state and the files of a sign-in may be a link.
func TestHarnessLoginRefusesLinkedDirectories(t *testing.T) {
	for name, where := range map[string]func(m *HarnessManager, acc string) string{
		"account":         func(m *HarnessManager, acc string) string { return m.accountDir("claude", acc) },
		"accounts":        func(m *HarnessManager, _ string) string { return filepath.Join(m.root, "accounts", "claude") },
		"staging":         func(m *HarnessManager, _ string) string { return filepath.Join(m.root, stagingName) },
		"backups":         func(m *HarnessManager, _ string) string { return filepath.Join(m.root, backupsName) },
		"account backups": func(m *HarnessManager, acc string) string { return filepath.Join(m.root, backupsName, "claude-"+acc) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newLoginRig(t, "ok")
			acc := r.account("claude")
			link := where(r.m, acc)
			elsewhere := t.TempDir()
			victim := filepath.Join(elsewhere, backupPrefix+"1", "victim")
			if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(victim, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.RemoveAll(link), os.MkdirAll(filepath.Dir(link), 0o700), linkDir(elsewhere, link)); err != nil {
				t.Fatal(err)
			}
			st, err := r.l.StartLogin("claude", acc)
			if err == nil {
				if st = r.wait(st.LoginID, func(st swarm.HarnessLogin) bool { return hasPrompt(st) || isFinal(st) }); hasPrompt(st) {
					if _, err := r.l.SubmitLogin(st.LoginID, mockGoodCode); err != nil {
						t.Fatal(err)
					}
				}
				if st = r.wait(st.LoginID, isFinal); st.State != swarm.HarnessLoginFailed {
					t.Errorf("final: %+v", st)
				}
			}
			if name == "backups" { // of all accounts; in place of the account's own ones, only the link is deleted
				if err := r.l.RemoveAccount("claude", acc); err == nil {
					t.Error("the account was removed without a word about the linked backups")
				}
			}
			r.l.Close()
			if files, _ := os.ReadDir(elsewhere); len(files) != 1 {
				t.Errorf("behind the link: %v", files)
			}
			if _, err := os.Stat(victim); err != nil {
				t.Error(err)
			}
		})
	}
}

// Whatever happens to the credentials between the check and the end, an account does not end with an empty login.
func TestHarnessLoginChecksWhatItSaves(t *testing.T) {
	const old, empty = `{"tokens":{"access_token":"sk-old-login"}}`, `{"tokens":{"access_token":""}}`
	for _, when := range []string{"staged", "saved"} {
		t.Run(when, func(t *testing.T) {
			r := newLoginRig(t, "ok")
			acc := r.account("codex")
			dir := r.m.accountDir("codex", acc)
			if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			var once sync.Once
			r.m.probeAuth = func(_, d string) (bool, string) {
				if (d == dir) == (when == "saved") {
					once.Do(func() { _ = os.WriteFile(filepath.Join(d, "auth.json"), []byte(empty), 0o600) })
				}
				return true, ""
			}
			st := r.wait(r.start("codex", acc).LoginID, hasPrompt)
			r.confirm()
			if st = r.wait(st.LoginID, isFinal); st.State != swarm.HarnessLoginFailed {
				t.Errorf("final: %+v", st)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "auth.json")); err != nil || string(got) != old {
				t.Errorf("the old login: %s %v", got, err)
			}
			if left := r.m.loginBackups(privatefs.NewRetryBudget(t.Context()), "codex", acc); len(left) > 0 {
				t.Errorf("backups: %v", left)
			}
		})
	}
}

func TestBlankLogin(t *testing.T) {
	for harness, files := range map[string]map[string]bool{
		"codex": {
			`{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"","refresh_token":""},"last_refresh":"2026-12-29T21:57:05.6468276Z"}`: true,
			`{"tokens":null}`: true, `{"OPENAI_API_KEY":"k"}`: false, `{"tokens":{"access_token":"","refresh_token":"r"}}`: false,
			`{"tokens":{"access_token":"","new_kind":"x"}}`: false, `{"tokens":"x"}`: false, `{"new_kind":null}`: false, `{"access_token":""}`: false,
		},
		"claude": {`{"claudeAiOauth":{"accessToken":"","expiresAt":1798000000000,"scopes":["user:inference"]}}`: true, `{"claudeAiOauth":{"accessToken":"a"}}`: false},
		"agy":    {`{"token":{"access_token":"","token_type":"Bearer"},"auth_method":"consumer"}`: true, `{"token":{"refresh_token":"r"}}`: false},
		"vibe":   {`{"version":1,"entries":{}}`: true, `{"version":1,"entries":{"email":"x"}}`: false, `{"version":1,"entries":{"email":""}}`: false},
		"grok":   {`{"email":{"key":"k","refresh_token":"r"}}`: false, `{"https://auth.x.ai::client":{"key":"k"}}`: false},
	} {
		for data, want := range map[string]bool{"": true, " \n": true, "{}": true, "null": false, "[]": false, "x": false} {
			files[data] = want
		}
		for data, want := range files {
			if got := blankLogin(harness, []byte(data)); got != want {
				t.Errorf("%s %s: %v", harness, data, got)
			}
		}
	}
}

// Only what is in the sign-in's own directory becomes the login, also if the directory is replaced during the check.
func TestHarnessLoginDirectoryReplacedDuringCheck(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("codex")
	probe := r.m.probeAuth
	var once sync.Once
	r.m.probeAuth = func(harness, d string) (bool, string) {
		if strings.HasPrefix(d, r.l.stagingDir()) {
			once.Do(func() {
				if err := errors.Join(os.Rename(d, filepath.Join(t.TempDir(), "aside")), os.Mkdir(d, 0o700),
					os.WriteFile(filepath.Join(d, "auth.json"), []byte(`{"tokens":{"access_token":"sk-of-somebody-else"}}`), 0o600)); err != nil {
					t.Error(err)
				}
			})
		}
		return probe(harness, d)
	}
	st := r.wait(r.start("codex", acc).LoginID, hasPrompt)
	r.confirm()
	if st = r.wait(st.LoginID, isFinal); st.State != swarm.HarnessLoginFailed || st.Message != loginNotSaved {
		t.Errorf("final: %+v", st)
	}
	if got := r.status("codex", acc); got != "auth-needed" {
		t.Errorf("status: %s", got)
	}
}

func TestMergeClaudeAccount(t *testing.T) {
	for _, tc := range []struct{ login, old, want string }{
		{"", "", ""},
		{`{"oauthAccount":1,"x":2}`, "", `{"oauthAccount":1,"x":2}`},
		{`{"oauthAccount":1,"x":2}`, `{"oauthAccount":0,"projects":3}`, `{"oauthAccount":1,"projects":3}`},
		{"", `{"oauthAccount":0,"projects":3}`, `{"projects":3}`}, // not the name of the login before
		{"{", `{}`, "error"},
		{"null", "", "error"},
		{`{}`, "x", "error"},
	} {
		file := func(s string) []byte {
			if s == "" {
				return nil
			}
			return []byte(s)
		}
		data, err := mergeClaudeAccount(file(tc.login), file(tc.old))
		got := strings.Join(strings.Fields(string(data)), "")
		if err != nil {
			got = "error"
		}
		if got != tc.want {
			t.Errorf("%q into %q: %s", tc.login, tc.old, got)
		}
	}
}

// What claude says about the login counts, whatever else it prints or returns.
func TestClaudeProbeHonorsLoggedOut(t *testing.T) {
	stateDir := t.TempDir()
	installMockHarnesses(t, stateDir)
	m := NewHarnessManager(stateDir, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(mockCredential(".credentials.json")), 0o600); err != nil {
		t.Fatal(err)
	}
	for out, want := range map[string]bool{
		`{"loggedIn":true,"email":"a@example.com"}`: true, `{"loggedIn":true,"email":5}`: true,
		`{"loggedIn":false,"email":5}`: false, `{"loggedIn":false}`: false, `{"loggedIn":null}`: false, `{"loggedIn":"yes"}`: false,
	} {
		for _, exit := range []string{"0", "1"} {
			t.Setenv(mockLoginEnv, "status:"+exit+":"+out)
			if got, detail := probeClaudeAuthWithDir(m.installDir("claude"), dir); got != want {
				t.Errorf("%s, exit code %s: %v %q", out, exit, got, detail)
			}
		}
	}
}

// keepUndeletable makes deleting dir fail until release is called.
func keepUndeletable(t *testing.T, dir string) (release func()) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "open"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" { // an open file cannot be deleted
		release = func() { _ = f.Close() }
	} else {
		_ = f.Close()
		if os.Geteuid() == 0 {
			t.Skip("root can delete everything")
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		release = func() { _ = os.Chmod(dir, 0o700) }
	}
	t.Cleanup(release)
	return release
}

// The default account of another process is used, and a registry that cannot be read stops a change of the models.
func TestModelChangesReadTheRegistry(t *testing.T) {
	dir := t.TempDir()
	a, b := NewHarnessManager(dir, nil), NewHarnessManager(dir, nil)
	for range 2 {
		if _, err := a.AddAccount("grok", "Work"); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.SetActiveAccount("grok", "acc-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.AddCustomModel("grok", "", "grok-test", ""); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	_, saved := b.loadModelRepoLocked().Accounts[accountCatalogKey("grok", "acc-2")]
	b.mu.Unlock()
	if !saved {
		t.Error("the model was not added to the default account")
	}
	if err := os.WriteFile(b.registryPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func() (ModelRepositorySnapshot, error){
		"add":     func() (ModelRepositorySnapshot, error) { return b.AddCustomModel("grok", "", "grok-more", "") },
		"disable": func() (ModelRepositorySnapshot, error) { return b.SetModelEnabled("grok", "", "grok-test", false) },
		"remove":  func() (ModelRepositorySnapshot, error) { return b.RemoveCustomModel("grok", "", "grok-test") },
	} {
		if _, err := change(); err == nil {
			t.Errorf("%s: no error", what)
		}
	}
}

func TestSavedLoginNeedsCredentials(t *testing.T) {
	for harness, files := range map[string]map[string]bool{
		"claude": {`{"claudeAiOauth":{"accessToken":"x"}}`: true, `{"claudeAiOauth":{"accessToken":""}}`: false, `{"claudeAiOauth":null}`: false},
		"codex":  {`{"tokens":{"access_token":"x"}}`: true, `{"tokens":{"access_token":" "}}`: false, `{"tokens":{"id_token":"x"}}`: false},
		"grok": {
			`{"s":{"key":"x","refresh_token":"y","auth_mode":"oidc"}}`: true, `{"s":{}}`: false, `{"s":{"key":"x","auth_mode":"api_key"}}`: false,
		},
		"vibe": {`{"version":1,"entries":{"s":"x"}}`: true, `{"version":1,"entries":{"s":null}}`: false, `{"version":1,"entries":{"s":""}}`: false},
		"agy":  {`{"token":{"access_token":"x"}}`: true, `{"token":{}}`: false},
	} {
		for _, bad := range []string{"", "null", "[]", "{}", "x"} {
			files[bad] = false
		}
		for data, want := range files {
			dir := t.TempDir()
			path := filepath.Join(dir, loginSpecs[harness].files[0])
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := savedLogin(harness, dir); got != want {
				t.Errorf("%s %s: %v", harness, data, got)
			}
		}
	}
}

// Close waits for a login check that runs, and starts no other.
func TestHarnessLoginsCloseEndsChecks(t *testing.T) {
	for name, list := range map[string]func(*HarnessLogins){
		"publish": func(l *HarnessLogins) { l.publishHarness("grok") },
		"list":    func(l *HarnessLogins) { l.List() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newLoginRig(t, "ok")
			for range 3 {
				r.account("grok")
			}
			var checks atomic.Int32
			checking, proceed := make(chan struct{}), make(chan struct{})
			r.m.probeAuth = func(string, string) (bool, string) {
				if checks.Add(1) == 1 {
					close(checking)
					<-proceed
				}
				return false, ""
			}
			go list(r.l)
			<-checking
			closed := make(chan struct{})
			go func() {
				r.l.Close()
				close(closed)
			}()
			<-r.l.quit
			select {
			case <-closed:
				t.Fatal("closed during a check")
			case <-time.After(50 * time.Millisecond):
			}
			close(proceed)
			<-closed
			r.l.List()
			if n := checks.Load(); n != 1 {
				t.Errorf("%d checks", n)
			}
		})
	}
}

func TestSafeAuthDetail(t *testing.T) {
	for _, ok := range []string{"a.b+c@example.com", "chatgpt", "xAI login", "oauth-personal"} {
		if safeAuthDetail(ok) != ok {
			t.Errorf("%q was dropped", ok)
		}
	}
	for _, bad := range []string{"a@example.com token=" + mockToken, mockToken, "a@example.com\nx", "@", "<b>a@example.com</b>"} {
		if got := safeAuthDetail(bad); got != "" {
			t.Errorf("%q became %q", bad, got)
		}
	}
}

// The sign-in and the sessions of an account must look for its login in the same place.
func TestHarnessLoginMatchesSessions(t *testing.T) {
	r := newLoginRig(t, "ok")
	t.Setenv("SSH_CONNECTION", "")
	where := map[string][]string{
		"claude": {"CLAUDE_CONFIG_DIR"}, "codex": {"CODEX_HOME"}, "grok": {"GROK_HOME"},
		"vibe": {"VIBE_HOME", "VIBE_TOKEN_STORE", "VIBE_TEST_DISABLE_KEYRING"}, "agy": {"SSH_CONNECTION"},
	}
	value := func(env []string, key string) string {
		for _, kv := range slices.Backward(env) {
			if k, v, _ := strings.Cut(kv, "="); k == key {
				return v
			}
		}
		return ""
	}
	for harness, keys := range where {
		acc := r.account(harness)
		dir := r.m.accountDir(harness, acc)
		if harness == "agy" {
			before, err := r.m.ResolveLaunch(harness, acc)
			if err != nil {
				t.Fatal(err)
			}
			if got := value(before.Env, "SSH_CONNECTION"); got != "" {
				t.Errorf("an agy account without a login of its own gets SSH_CONNECTION=%s", got)
			}
			path := filepath.Join(dir, loginSpecs[harness].files[0])
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		session, err := r.m.ResolveLaunch(harness, acc)
		if err != nil {
			if harness == "claude" || harness == "vibe" {
				t.Logf("%s: %v", harness, err) // no Node.js on this machine
				session.Env = accountEnvPairs(harness, dir)
			} else {
				t.Fatal(err)
			}
		}
		install, _ := r.m.harnessInstall(harness)
		_, args, env := r.m.loginCommand(harness, install.BinPath, dir)
		for _, key := range keys {
			got, want := value(session.Env, key), value(env, key)
			if got != want || (got == "") != (harness == "agy" && runtime.GOOS != "linux") {
				t.Errorf("%s: %s is %q in sessions and %q in the sign-in", harness, key, got, want)
			}
			if harness != "agy" && value(session.Env, "SSH_CONNECTION") != "" {
				t.Errorf("%s sessions get SSH_CONNECTION", harness)
			}
		}
		if harness == "agy" {
			for _, a := range [][]string{args, session.Args} {
				if !slices.Contains(a, dir) || !slices.Contains(a, "antigravity-cli") {
					t.Errorf("agy arguments without the account: %v", a)
				}
			}
		}
	}
}

func TestCodexLoginNeedsFileStore(t *testing.T) {
	r := newLoginRig(t, "ok")
	acc := r.account("codex")
	config := filepath.Join(r.m.accountDir("codex", acc), "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	for content, other := range map[string]bool{
		"cli_auth_credentials_store = \"keyring\"\n":           true,
		"model = \"x\"\n  cli_auth_credentials_store='auto'\n": true,
		"cli_auth_credentials_store = \"file\"\n":              false,
		"# cli_auth_credentials_store = \"keyring\"\n":         false,
	} {
		if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := codexUsesOtherStore(filepath.Dir(config)); got != other {
			t.Errorf("%q: %v", content, got)
		}
		if _, err := r.l.target(privatefs.NewRetryBudget(t.Context()), "codex", acc); (err != nil) != other {
			t.Errorf("%q: %v", content, err)
		}
	}
}

func TestParseLoginPrompt(t *testing.T) {
	codex, claude := loginSpecs["codex"], loginSpecs["claude"]
	for name, tc := range map[string]struct {
		spec loginSpec
		out  string
		want string
	}{
		"incomplete url":  {claude, "visit: https://claude.com/cai/oauth/auth", ""},
		"complete url":    {claude, "visit: https://claude.com/cai/oauth/authorize?state=b\nPaste", "https://claude.com/cai/oauth/authorize?state=b"},
		"code missing":    {codex, mockCodexURL + "\n", ""},
		"code incomplete": {codex, mockCodexURL + "\nTOG8-E1", ""},
		"code":            {codex, mockCodexURL + "\r\n \x1b[94mTOG8-E1N33\x1b[0m \r\n", mockCodexURL + " TOG8-E1N33"},
		"code first":      {codex, "TOG8-E1N33\n" + mockCodexURL + "\n", ""},
		"other site":      {codex, "https://openai.com.evil.example/\nTOG8-E1N33\n", ""},
		"callback first":  {claude, "https://platform.claude.com/oauth/code/callback?code=secret\n" + mockClaudeURL + "\n", mockClaudeURL},
		"hyperlink":       {claude, "\x1b]8;;https://evil.example/\x07https://claude.ai/oauth/authorize\x1b]8;;\x07\n", "https://claude.ai/oauth/authorize"},
	} {
		got := ""
		if p := parseLoginPrompt(tc.spec, tc.out); p != nil {
			got = strings.TrimSpace(p.URL + " " + p.UserCode)
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestSignInURL(t *testing.T) {
	const authorize = "https://claude.com/cai/oauth/authorize"
	for _, tc := range []struct {
		harness, raw string
		ok           bool
	}{
		{"claude", mockClaudeURL, true},
		{"agy", mockAgyURL, true},
		{"codex", mockCodexURL, true},
		{"grok", mockGrokURL, true},
		{"vibe", mockVibeURL, true},
		{"claude", mockAgyURL, false},
		{"nope", mockClaudeURL, false},
		{"claude", "", false},
		{"claude", "http://claude.com/cai/oauth/authorize", false},
		{"claude", "https://claude.com:8443/cai/oauth/authorize", false},
		{"claude", "https://user@claude.com/cai/oauth/authorize", false},
		{"claude", "https://notclaude.com/cai/oauth/authorize", false},
		{"claude", "https://claude.com/cai/oauth/authorize/../../../x", false},
		{"claude", "https://claude.com/", false},
		{"claude", authorize + "#access_token=1", false},
		{"claude", authorize + "?access_token=1", false},
		{"claude", authorize + "?code_verifier=1", false},
		{"claude", authorize + "?code=the-code&state=1", false},
		{"claude", authorize + "?code=true&code=the-code", false},
		{"claude", authorize + "?Code=the-code", false},
		{"claude", authorize + "?state=1;code=the-code", false},
		{"claude", authorize + "?state=%zz", false},
		{"claude", authorize + "?state=1&next=x", false},
		{"claude", authorize + "?state=1&state=2", false},
		{"claude", authorize + "?response_type=token", false},
		{"claude", authorize + "#", false},
		{"claude", "https:claude.com/cai/oauth/authorize", false},
		{"claude", authorize + "\"onclick=", false},
		{"claude", "javascript:alert(1)//" + authorize, false},
		{"claude", "https://platform.claude.com/oauth/code/callback?code=the-code&state=1", false},
		{"claude", authorize + "?redirect_uri=http%3A%2F%2Flocalhost%3A54545%2Fcallback", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2F127.0.0.1%2Fcallback", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2Fclaude.com%2Fcallback%3Fcode%3D1", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2Fevil.example%2Foauth%2Fcode%2Fcallback", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2Fx%40platform.claude.com%2Foauth%2Fcode%2Fcallback", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback%23", false},
		{"claude", authorize + "?redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback", false},
		{"agy", mockAgyURL + "&code=true", false},
		{"agy", mockAgyURL + "&access_type=offline&prompt=consent&response_type=code&scope=x&code_challenge=y&code_challenge_method=S256", true},
		{"claude", mockClaudeURL + "&response_type=code&scope=x&code_challenge=y&code_challenge_method=S256", true},
		{"grok", "https://accounts.x.ai/oauth2/device?code=the-code", false},
		{"grok", "https://accounts.x.ai/oauth2/device?user_code=" + strings.Repeat("a", 40), false},
		{"codex", "https://auth.openai.com/codex/device?token=1", false},
	} {
		if got := signInURL(tc.raw, loginSpecs[tc.harness]); (got == tc.raw && tc.raw != "") != tc.ok {
			t.Errorf("%s %s: %q", tc.harness, tc.raw, got)
		}
	}
}

// What an operator is told survives the check that a paired host's text has to pass.
func TestKnownLoginMessages(t *testing.T) {
	hint := loginSpecs["codex"].hint
	for _, msg := range []string{loginNoPrompt, loginRestartNote, hint, loginTooLong + " " + hint, loginFailure("invalid_grant"), vibeLoginFailure("timeout")} {
		if !knownLoginMessage("codex", msg) {
			t.Errorf("%q is not known", msg)
		}
	}
	for _, msg := range []string{"", mockGoodCode, loginNoPrompt + " " + mockGoodCode} {
		if knownLoginMessage("codex", msg) {
			t.Errorf("%q is known", msg)
		}
	}
}

func TestLoginEnviron(t *testing.T) {
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "host-token")
	t.Setenv("DISPLAY", ":0")
	env := NewHarnessManager(t.TempDir(), nil).hostTools().loginEnviron([]string{"CLAUDE_CONFIG_DIR=/acc"})
	for _, kv := range env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=") || strings.HasPrefix(kv, "DISPLAY=") {
			t.Errorf("kept %s", kv)
		}
	}
	if !slices.Contains(env, "CLAUDE_CONFIG_DIR=/acc") || !slices.Contains(env, "BROWSER=false") {
		t.Errorf("missing variables: %v", env)
	}
}
