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
		cfg.StateDir = installTestDir(t)
		installMockHarnesses(t, cfg.StateDir)
		m := NewHarnessManager(cfg.StateDir, nil)
		m.hostOS = "linux"
		cfg.HarnessHost = NewHarnessLogins(m)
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
	if result, err := svc.RemoveHostHarnessAccount(id, "claude", acc.ID); err != nil || !result.OK || result.ProviderLogoutSkipped {
		t.Fatalf("remove: %+v %v", result, err)
	}
	if st, err = svc.StartHostHarnessLogin(id, "claude", second.ID); err != nil {
		t.Fatal(err)
	}
	if st, err = svc.CancelHostHarnessLogin(id, st.LoginID); err != nil || st.State != swarm.HarnessLoginCancelled {
		t.Fatalf("cancel: %+v %v", st, err)
	}

	if _, err := svc.RemoveHostHarnessAccount(id, "claude", acc.ID); err == nil || err.Error() != "this account no longer exists on the host" {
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
	if err := svc.InstallHostHarness(id, "claude"); err != swarm.HarnessInstallUnsupported {
		t.Fatalf("install: %v", err)
	}
}

func TestInstallHostHarness(t *testing.T) {
	svc := answeringHost(t, func(w http.ResponseWriter, params string) {
		if params != `{"harness":"codex"}` {
			t.Errorf("unexpected params: %s", params)
		}
		_, _ = w.Write([]byte(`{"result":{"ok":true}}`))
	})
	if err := svc.InstallHostHarness("h1", "codex"); err != nil {
		t.Fatal(err)
	}
	if err := svc.InstallHostHarness(localSwarmHostID, "codex"); err == nil {
		t.Fatal("accepted local host")
	}
	if err := svc.InstallHostHarness("h1", "../codex"); err != swarm.HarnessInstallUnknown {
		t.Errorf("invalid ID: %v", err)
	}
	legacy := answeringHost(t, func(w http.ResponseWriter, _ string) {
		_, _ = w.Write([]byte(`{"result":{"harnesses":[{"id":"codex"}],"logins":[]}}`))
	})
	if list, err := legacy.ListHostHarnesses("h1"); err != nil || !list.Supported || list.InstallSupported {
		t.Errorf("host with accounts only: %+v %v", list, err)
	}
}

func TestHostHarnessInstallErrors(t *testing.T) {
	const leak = "/home/operator/secret"
	svc := answeringHost(t, func(w http.ResponseWriter, _ string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": swarm.RPCError{
			Code: swarm.RPCHarnessError, Message: leak + testHostToken,
		}})
	})
	if err := svc.InstallHostHarness("h1", "codex"); err != swarm.HarnessInstallFailed {
		t.Errorf("unsafe install refusal: %v", err)
	}
	if _, err := svc.ListHostHarnesses("h1"); err == nil || strings.Contains(err.Error(), leak) || strings.Contains(err.Error(), testHostToken) {
		t.Errorf("unsafe list refusal: %v", err)
	}

	harnesses := []swarm.HostHarness{
		{ID: "codex", Installing: true, OnPath: true},
		{ID: "vibe", InstallError: swarm.HarnessInstallNeedsUV.Error()},
		{ID: "grok", InstallError: leak + testHostToken},
	}
	svc = answeringHost(t, func(w http.ResponseWriter, _ string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": swarm.HostHarnessList{
			InstallSupported: true, Harnesses: harnesses,
		}})
	})
	list, err := svc.ListHostHarnesses("h1")
	if err != nil || !list.InstallSupported || len(list.Harnesses) != len(harnesses) {
		t.Fatalf("list: %+v %v", list, err)
	}
	em := svc.emitter.(*captureEmitter)
	for i, h := range harnesses {
		data, _ := json.Marshal(h)
		svc.handleHostHarnessEvent("h1", swarm.DaemonEvent{Type: swarm.EventHarnessChanged, Data: data})
		ev := waitHarnessEvent(t, em, h.ID, func(ev SwarmHostHarnessEvent) bool {
			return ev.HostID == "h1" && ev.Harness != nil && ev.Harness.ID == h.ID
		})
		want := h.InstallError
		if h.ID == "grok" {
			want = swarm.HarnessInstallFailed.Error()
		}
		for _, got := range []swarm.HostHarness{list.Harnesses[i], *ev.Harness} {
			if got.InstallError != want || got.OnPath != h.OnPath || got.Installing != h.Installing || got.Installed {
				t.Errorf("install state: %+v", got)
			}
		}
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

func TestCleanHostLogin(t *testing.T) {
	paste, device := swarm.HarnessPromptPasteCode, swarm.HarnessPromptDeviceCode
	type prompt = swarm.HarnessLoginPrompt
	for name, tc := range map[string]struct {
		harness   string
		state     swarm.HarnessLoginState
		got, want *prompt
		input     bool // stays possible
	}{
		"paste":            {"claude", swarm.HarnessLoginWaiting, &prompt{Kind: paste, URL: mockClaudeURL}, &prompt{Kind: paste, URL: mockClaudeURL}, true},
		"device":           {"codex", swarm.HarnessLoginWaiting, &prompt{Kind: device, URL: mockCodexURL, UserCode: "TOG8-E1N33"}, &prompt{Kind: device, URL: mockCodexURL, UserCode: "TOG8-E1N33"}, false},
		"wrong kind":       {"codex", swarm.HarnessLoginWaiting, &prompt{Kind: paste, URL: mockCodexURL}, &prompt{Kind: device}, false},
		"wrong page":       {"claude", swarm.HarnessLoginWaiting, &prompt{Kind: paste, URL: mockCodexURL}, &prompt{Kind: paste}, false},
		"code with paste":  {"claude", swarm.HarnessLoginWaiting, &prompt{Kind: paste, URL: mockClaudeURL, UserCode: "ABCD"}, &prompt{Kind: paste, URL: mockClaudeURL}, true},
		"ended":            {"claude", swarm.HarnessLoginFailed, &prompt{Kind: paste, URL: mockClaudeURL}, nil, false},
		"checking":         {"claude", swarm.HarnessLoginVerifying, &prompt{Kind: paste, URL: mockClaudeURL}, nil, false},
		"input, no prompt": {"claude", swarm.HarnessLoginWaiting, nil, nil, false},
	} {
		st := swarm.HarnessLogin{Harness: tc.harness, State: tc.state, Prompt: tc.got, AcceptsInput: true}
		cleanHostLogin(&st)
		if (st.Prompt == nil) != (tc.want == nil) || st.Prompt != nil && *st.Prompt != *tc.want || st.AcceptsInput != tc.input {
			t.Errorf("%s: %+v %+v", name, st, st.Prompt)
		}
	}
}

// answeringHost pairs a host whose harness.* methods all give the same answer.
func answeringHost(t *testing.T, answer func(w http.ResponseWriter, params string)) *SwarmService {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var rpc struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.NewDecoder(req.Body).Decode(&rpc) != nil || !strings.HasPrefix(rpc.Method, "harness.") {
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
	return svc
}

func TestStartNewHostHarnessLogin(t *testing.T) {
	login := swarm.HarnessLogin{
		LoginID: "login-1", Harness: "codex", AccountID: "acc-1", State: swarm.HarnessLoginWaiting,
		Prompt: &swarm.HarnessLoginPrompt{Kind: swarm.HarnessPromptDeviceCode, URL: mockCodexURL, UserCode: "ABCD-1234"},
	}
	fresh := answeringHost(t, func(w http.ResponseWriter, params string) {
		if params != `{"accountId":"acc-1","harness":"codex"}` {
			t.Errorf("unexpected params: %s", params)
		}
		result := login
		result.Message, result.AcceptsInput = "untrusted "+testHostToken, true
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	})
	got, err := fresh.StartNewHostHarnessLogin("h1", "codex", "acc-1")
	if err != nil || got.LoginID != login.LoginID || got.Prompt == nil || *got.Prompt != *login.Prompt || got.Message != "" || got.AcceptsInput {
		t.Fatalf("fresh sign-in: %+v %v", got, err)
	}
	if _, err := fresh.StartNewHostHarnessLogin(localSwarmHostID, "codex", "acc-1"); err == nil {
		t.Error("accepted local host")
	}

	const conflict = "a sign-in is already running for this account"
	const failed = "could not confirm sign-in on this host"
	refusal := func(code int, data any) any {
		return map[string]any{"error": map[string]any{
			"code": code, "message": login.LoginID + mockCodexURL + login.Prompt.UserCode + testHostToken, "data": data,
		}}
	}
	for name, tc := range map[string]struct {
		reply any
		want  string
	}{
		"active":         {refusal(swarm.RPCHarnessLoginActive, login), conflict},
		"invalid active": {refusal(swarm.RPCHarnessLoginActive, "invalid"), conflict},
		"missing active": {refusal(swarm.RPCHarnessLoginActive, nil), conflict},
		"host error":     {refusal(swarm.RPCHarnessError, login), failed},
		"wrong harness":  {map[string]any{"result": swarm.HarnessLogin{Harness: "other", AccountID: "acc-1", LoginID: "login-1"}}, failed},
		"wrong account":  {map[string]any{"result": swarm.HarnessLogin{Harness: "codex", AccountID: "other", LoginID: "login-1"}}, failed},
		"missing ID":     {map[string]any{"result": swarm.HarnessLogin{Harness: "codex", AccountID: "acc-1"}}, failed},
	} {
		t.Run(name, func(t *testing.T) {
			svc := answeringHost(t, func(w http.ResponseWriter, _ string) {
				_ = json.NewEncoder(w).Encode(tc.reply)
			})
			got, err := svc.StartNewHostHarnessLogin("h1", "codex", "acc-1")
			if got != (swarm.HarnessLogin{}) || err == nil || err.Error() != tc.want {
				t.Errorf("expected empty login and %q, got %+v %v", tc.want, got, err)
			}
			if name == "active" {
				if old, err := svc.StartHostHarnessLogin("h1", "codex", "acc-1"); err != nil || old.LoginID != login.LoginID {
					t.Errorf("existing start did not resume the active sign-in: %+v %v", old, err)
				}
			}
		})
	}
}

const echoedCode = "code<&>7Qx"

// Whatever a host answers, the pasted code and the pairing token do not end up in an error.
func TestHostHarnessErrorsAreRedacted(t *testing.T) {
	refuse := func(message string) func(http.ResponseWriter, string) {
		return func(w http.ResponseWriter, _ string) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1,
				"error": map[string]any{"code": swarm.RPCHarnessError, "message": message}})
		}
	}
	for name, answer := range map[string]func(http.ResponseWriter, string){
		"rpc error": refuse("refused " + echoedCode + " " + testHostToken),
		"echo":      func(w http.ResponseWriter, body string) { http.Error(w, testHostToken+body, http.StatusBadGateway) },
	} {
		svc := answeringHost(t, answer)
		_, err := svc.SubmitHostHarnessLogin("h1", "login-1", echoedCode)
		if err == nil || strings.Contains(err.Error(), "7Qx") || strings.Contains(err.Error(), testHostToken) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := svc.CancelHostHarnessLogin("h1", "login-1"); err == nil || strings.Contains(err.Error(), testHostToken) {
			t.Errorf("%s: cancel: %v", name, err)
		}
	}
	svc := answeringHost(t, refuse(string(errLoginNotWaiting)))
	if _, err := svc.SubmitHostHarnessLogin("h1", "login-1", echoedCode); err == nil || err.Error() != string(errLoginNotWaiting) {
		t.Errorf("a known reason: %v", err)
	}
}

// A successful answer or an event can carry the same secrets, a page of another site, or somebody else's sign-in.
func TestHostHarnessAnswersAreChecked(t *testing.T) {
	st := swarm.HarnessLogin{
		LoginID: "login-1", Harness: "claude", AccountID: "acc-1", State: swarm.HarnessLoginWaiting, Seq: 1_798_000_000_123,
		Message: "you sent " + echoedCode, AcceptsInput: true,
		Prompt: &swarm.HarnessLoginPrompt{Kind: swarm.HarnessPromptPasteCode, URL: "https://evil.example/?t=" + testHostToken, UserCode: "<b>"},
	}
	harness := swarm.HostHarness{ID: "claude", Name: testHostToken, Accounts: []swarm.HostHarnessAccount{
		{ID: "acc-1", Label: "Work " + testHostToken, AuthStatus: "ready", AuthDetail: "you sent " + echoedCode},
	}}
	check := func(what string, got any) {
		t.Helper()
		data, _ := json.Marshal(got)
		for _, bad := range []string{testHostToken, "7Qx", "evil.example"} {
			if strings.Contains(string(data), bad) {
				t.Errorf("%s: %q in %s", what, bad, data)
			}
		}
	}
	svc := answeringHost(t, func(w http.ResponseWriter, params string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
			"loginId": st.LoginID, "harness": st.Harness, "accountId": st.AccountID, "state": st.State, "seq": st.Seq, "message": st.Message,
			"prompt": st.Prompt, "acceptsInput": true, "logins": []any{st}, "harnesses": []any{harness},
			"startedAt": "you sent " + echoedCode, "authDetail": "you sent " + echoedCode, "authStatus": echoedCode, "createdAt": echoedCode,
		}})
	})
	got, err := svc.SubmitHostHarnessLogin("h1", "login-1", echoedCode)
	if err != nil || got.Seq != st.Seq || got.State != st.State || got.Prompt != nil || got.AcceptsInput {
		t.Fatalf("submit: %+v %v", got, err)
	}
	check("submit", got)
	if got, err := svc.SubmitHostHarnessLogin("h1", "login-1", st.AccountID); err == nil || got.AccountID != "" { // the host sends the input back
		t.Fatalf("echo: %+v %v", got, err)
	}
	added, err := svc.AddHostHarnessAccount("h1", "claude", "Work")
	if err != nil {
		t.Fatal(err)
	}
	check("add", added)
	list, err := svc.ListHostHarnesses("h1")
	if err != nil || len(list.Harnesses) != 1 || len(list.Logins) != 1 {
		t.Fatalf("list: %+v %v", list, err)
	}
	check("list", list)
	logins, err := svc.HostHarnessLogins("h1")
	if err != nil || len(logins) != 1 {
		t.Fatalf("logins: %+v %v", logins, err)
	}
	check("logins", logins)

	em := svc.emitter.(*captureEmitter)
	for kind, payload := range map[string]any{swarm.EventHarnessLogin: st, swarm.EventHarnessChanged: harness} {
		data, _ := json.Marshal(payload)
		svc.handleHostHarnessEvent("h1", swarm.DaemonEvent{Type: kind, Data: data})
	}
	waitHarnessEvent(t, em, "login", func(ev SwarmHostHarnessEvent) bool { return ev.Login != nil })
	waitHarnessEvent(t, em, "harness", func(ev SwarmHostHarnessEvent) bool { return ev.Harness != nil })
	for _, e := range em.all() {
		check(e.name, e.data)
	}

	if _, err := svc.StartHostHarnessLogin("h1", "claude", "acc-1"); err != nil {
		t.Errorf("start: %v", err)
	}
	if _, err := svc.StartHostHarnessLogin("h1", "claude", "acc-2"); err == nil {
		t.Error("the sign-in of another account was taken")
	}
	if _, err := svc.CancelHostHarnessLogin("h1", "login-2"); err == nil {
		t.Error("another sign-in was taken")
	}
}
