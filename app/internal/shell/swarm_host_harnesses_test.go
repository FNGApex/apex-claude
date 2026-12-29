package shell

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

// newHarnessHost pairs a daemon that has the mock harness CLIs.
func newHarnessHost(t *testing.T) (*testSwarmHost, *SwarmService, *captureEmitter, string) {
	t.Helper()
	t.Setenv(mockLoginEnv, "ok")
	t.Setenv(mockLoginDir, t.TempDir())
	host := startTestSwarmHost(t, func(cfg *swarmd.Config) {
		installMockHarnesses(t, cfg.StateDir)
		cfg.HarnessHost = NewHarnessLogins(NewHarnessManager(cfg.StateDir, nil))
	})
	svc, em, _ := newHostTestService(t, t.TempDir())
	added, err := svc.AddHost(AddSwarmHostRequest{Name: "Remote", URL: host.d.URL(), Token: testHostToken})
	if err != nil {
		t.Fatal(err)
	}
	return host, svc, em, added.Profile.ID
}

// waitHarnessEvent returns the first recorded event that ok accepts.
func waitHarnessEvent(t *testing.T, em *captureEmitter, what string, ok func(SwarmHostHarnessEvent) bool) SwarmHostHarnessEvent {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, e := range em.all() {
			if ev, is := e.data.(SwarmHostHarnessEvent); is && e.name == EventSwarmHostHarness && ok(ev) {
				return ev
			}
		}
	}
	t.Fatalf("no event: %s", what)
	return SwarmHostHarnessEvent{}
}

func TestHostHarnessSignIn(t *testing.T) {
	_, svc, em, id := newHarnessHost(t)
	waitHarnessEvent(t, em, "resync after connecting", func(ev SwarmHostHarnessEvent) bool { return ev.HostID == id && ev.Resync })

	list, err := svc.ListHostHarnesses(id)
	if err != nil || !list.Supported || list.HostID != id || len(list.Harnesses) != 5 || list.Logins == nil {
		t.Fatalf("list: %+v %v", list, err)
	}
	acc, err := svc.AddHostHarnessAccount(id, "claude", "Work")
	if err != nil || acc.AuthStatus != "auth-needed" || !acc.Active {
		t.Fatalf("add: %+v %v", acc, err)
	}
	st, err := svc.StartHostHarnessLogin(id, "claude", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := svc.StartHostHarnessLogin(id, "claude", acc.ID); err != nil || again.LoginID != st.LoginID {
		t.Fatalf("second start: %+v %v", again, err)
	}
	ev := waitHarnessEvent(t, em, "prompt", func(ev SwarmHostHarnessEvent) bool {
		return ev.Login != nil && ev.Login.LoginID == st.LoginID && ev.Login.Prompt != nil
	})
	if ev.HostID != id || ev.Login.Prompt.URL != mockClaudeURL || !ev.Login.AcceptsInput {
		t.Fatalf("prompt: %+v", ev.Login)
	}
	if logins, err := svc.HostHarnessLogins(id); err != nil || len(logins) != 1 || *logins[0].Prompt != *ev.Login.Prompt {
		t.Fatalf("status: %+v %v", logins, err)
	}
	if _, err := svc.SubmitHostHarnessLogin(id, st.LoginID, mockGoodCode); err != nil {
		t.Fatal(err)
	}
	ev = waitHarnessEvent(t, em, "end", func(ev SwarmHostHarnessEvent) bool { return ev.Login != nil && ev.Login.State.Final() })
	if ev.Login.State != swarm.HarnessLoginSucceeded {
		t.Fatalf("end: %+v", ev.Login)
	}
	waitHarnessEvent(t, em, "ready account", func(ev SwarmHostHarnessEvent) bool {
		return ev.Harness != nil && len(ev.Harness.Accounts) == 1 && ev.Harness.Accounts[0].AuthStatus == "ready"
	})

	second, err := svc.AddHostHarnessAccount(id, "claude", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetActiveHostHarnessAccount(id, "claude", second.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.RemoveHostHarnessAccount(id, "claude", acc.ID); err != nil {
		t.Fatal(err)
	}
	if st, err = svc.StartHostHarnessLogin(id, "claude", second.ID); err != nil {
		t.Fatal(err)
	}
	if st, err = svc.CancelHostHarnessLogin(id, st.LoginID); err != nil || st.State != swarm.HarnessLoginCancelled {
		t.Fatalf("cancel: %+v %v", st, err)
	}

	if err := svc.RemoveHostHarnessAccount(id, "claude", acc.ID); err == nil || err.Error() != "this account no longer exists on the host" {
		t.Errorf("remove twice: %v", err)
	}
	if _, err := svc.StartHostHarnessLogin(localSwarmHostID, "claude", second.ID); err == nil {
		t.Error("the local host was accepted")
	}
	events, _ := json.Marshal(func() (out []any) {
		for _, e := range em.all() {
			out = append(out, e.data)
		}
		return out
	}())
	for _, secret := range []string{mockGoodCode, mockLeak, mockToken, testHostToken} {
		if strings.Contains(string(events), secret) {
			t.Errorf("%q leaked", secret)
		}
	}
}

// A daemon that stops during a sign-in ends it, and says so after its restart.
func TestHostHarnessSignInDaemonRestart(t *testing.T) {
	host, svc, _, id := newHarnessHost(t)
	acc, err := svc.AddHostHarnessAccount(id, "codex", "Work")
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.StartHostHarnessLogin(id, "codex", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.d.Close(); err != nil {
		t.Fatal(err)
	}
	host.cfg.ListenAddr = strings.TrimPrefix(host.d.URL(), "http://")
	host.cfg.HarnessHost = NewHarnessLogins(NewHarnessManager(host.cfg.StateDir, nil))
	host.start(t)
	logins, err := svc.HostHarnessLogins(id)
	if err != nil || len(logins) != 1 || logins[0].LoginID != st.LoginID || logins[0].State != swarm.HarnessLoginCancelled ||
		logins[0].Message != loginStoppedByHost {
		t.Fatalf("after the restart: %+v %v", logins, err)
	}
}

func TestHostHarnessOutdatedDaemon(t *testing.T) {
	host := startTestSwarmHost(t) // answers harness.* like a daemon that does not know them
	svc, _, _ := newHostTestService(t, t.TempDir())
	added, err := svc.AddHost(AddSwarmHostRequest{Name: "Old", URL: host.d.URL(), Token: testHostToken})
	if err != nil {
		t.Fatal(err)
	}
	id := added.Profile.ID
	list, err := svc.ListHostHarnesses(id)
	if err != nil || list.Supported || list.Harnesses == nil || list.Logins == nil {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := svc.StartHostHarnessLogin(id, "claude", "acc-1"); err != errHostHarnessOutdated {
		t.Fatalf("start: %v", err)
	}
}

func TestOpenHostHarnessLogin(t *testing.T) {
	svc, _, _ := newHostTestService(t, t.TempDir())
	var opened []string
	svc.openURL = func(page string) error { opened = append(opened, page); return nil }
	for harness, page := range map[string]string{
		"claude": mockClaudeURL, "codex": mockCodexURL, "grok": mockGrokURL, "vibe": mockVibeURL, "agy": mockAgyURL,
	} {
		if err := svc.OpenHostHarnessLogin(harness, page); err != nil || opened[len(opened)-1] != page {
			t.Errorf("%s: %v", harness, err)
		}
	}
	opened = nil
	for _, tc := range [][2]string{
		{"codex", mockClaudeURL}, {"codex", "https://openai.com.evil.example/"}, {"codex", "http://auth.openai.com/"},
		{"codex", "file:///c:/windows/system32/calc.exe"}, {"codex", ""}, {"nope", mockCodexURL}, {"", mockCodexURL},
		{"codex", "https://auth.openai.com/ --flag"},
	} {
		if err := svc.OpenHostHarnessLogin(tc[0], tc[1]); err == nil || len(opened) > 0 {
			t.Errorf("%v: %v, opened %v", tc, err, opened)
		}
	}
	svc.openURL = func(string) error { return errors.New("exec: not found") }
	if err := svc.OpenHostHarnessLogin("codex", mockCodexURL); err == nil || strings.Contains(err.Error(), "exec") {
		t.Error(err)
	}
}

// Whatever a host answers, the pasted code and the pairing token do not end up in an error.
func TestHostHarnessErrorsAreRedacted(t *testing.T) {
	const code = "code<&>7Qx"
	for name, answer := range map[string]func(http.ResponseWriter, string){
		"rpc error": func(w http.ResponseWriter, _ string) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1,
				"error": map[string]any{"code": swarm.RPCHarnessError, "message": "refused " + code + " " + testHostToken}})
		},
		"echo": func(w http.ResponseWriter, body string) { http.Error(w, testHostToken+body, http.StatusBadGateway) },
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var rpc struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.NewDecoder(req.Body).Decode(&rpc) != nil || rpc.Method != "harness.login.submit" {
				http.NotFound(w, req)
				return
			}
			answer(w, string(rpc.Params))
		}))
		t.Cleanup(srv.Close)
		svc, _, _ := newHostTestService(t, t.TempDir())
		host := svc.startSwarmHost(storedSwarmHost{ID: "h1", Name: "h", URL: srv.URL, Token: testHostToken},
			swarm.DaemonInfo{URL: srv.URL, Token: testHostToken}, nil)
		svc.hosts.mu.Lock()
		svc.hosts.list = append(svc.hosts.list, host)
		svc.hosts.mu.Unlock()
		_, err := svc.SubmitHostHarnessLogin("h1", "login-1", code)
		if err == nil || strings.Contains(err.Error(), "7Qx") || strings.Contains(err.Error(), testHostToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
