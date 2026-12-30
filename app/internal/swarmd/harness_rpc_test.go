package swarmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/internal/swarm"
)

// fakeHarnessHost records the calls it gets.
type fakeHarnessHost struct {
	mu     sync.Mutex
	calls  []string
	err    error
	active string
	gone   map[string]bool // accounts that do not exist
	// selected is called after SessionAccount found its answer.
	selected func()
	emit     func(string, any)
}

func (f *fakeHarnessHost) call(parts ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(parts, " "))
	return f.err
}

func (f *fakeHarnessHost) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

var fakeLogin = swarm.HarnessLogin{LoginID: "login-1", Harness: "claude", AccountID: "acc-1", State: swarm.HarnessLoginWaiting, Seq: 7}

func (f *fakeHarnessHost) Start(emit func(string, any)) { f.emit = emit; _ = f.call("start") }
func (f *fakeHarnessHost) Close() {
	_ = f.call("close")
	ended := fakeLogin
	ended.State = swarm.HarnessLoginCancelled
	f.emit(swarm.EventHarnessLogin, ended)
}
func (f *fakeHarnessHost) List() swarm.HostHarnessList {
	_ = f.call("list")
	return swarm.HostHarnessList{InstallSupported: true, Harnesses: []swarm.HostHarness{{ID: "claude"}}, Logins: []swarm.HarnessLogin{fakeLogin}}
}
func (f *fakeHarnessHost) InstallHarness(h string) error { return f.call("install", h) }
func (f *fakeHarnessHost) ActiveAccountID(string) string { return f.active }
func (f *fakeHarnessHost) SessionAccount(_, id string) (string, error) {
	if f.selected != nil {
		defer f.selected()
	}
	if id = cmp.Or(id, f.active); id == "gone" || f.gone[id] {
		return "", swarm.HarnessError("this account no longer exists on the host")
	}
	return id, nil
}
func (f *fakeHarnessHost) AddAccount(h, label string) (swarm.HostHarnessAccount, error) {
	return swarm.HostHarnessAccount{ID: "acc-1", Label: label}, f.call("add", h, label)
}
func (f *fakeHarnessHost) SetActiveAccount(h, a string) error { return f.call("activate", h, a) }
func (f *fakeHarnessHost) RemoveAccountWithResult(h, a string) (swarm.HostHarnessAccountRemoval, error) {
	return swarm.HostHarnessAccountRemoval{OK: true}, f.call("remove", h, a)
}
func (f *fakeHarnessHost) Logins() []swarm.HarnessLogin { return []swarm.HarnessLogin{fakeLogin} }
func (f *fakeHarnessHost) Login(id string) (swarm.HarnessLogin, error) {
	return fakeLogin, f.call("login", id)
}
func (f *fakeHarnessHost) StartLogin(h, a string) (swarm.HarnessLogin, error) {
	return fakeLogin, f.call("start-login", h, a)
}
func (f *fakeHarnessHost) SubmitLogin(id, input string) (swarm.HarnessLogin, error) {
	return fakeLogin, f.call("submit", id, input)
}
func (f *fakeHarnessHost) CancelLogin(id string) (swarm.HarnessLogin, error) {
	return fakeLogin, f.call("cancel", id)
}

func rpcErrorOf(t *testing.T, err error) *swarm.RPCError {
	t.Helper()
	var rpcErr *swarm.RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("not an RPC error: %v", err)
	}
	return rpcErr
}

func TestHarnessRPC(t *testing.T) {
	host := &fakeHarnessHost{}
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.HarnessHost = host })
	if got := host.taken(); !slices.Equal(got, []string{"start"}) {
		t.Fatalf("calls: %v", got)
	}
	for _, tc := range []struct{ method, params, call, result string }{
		{"harness.list", `null`, "list", `"id":"claude"`},
		{"harness.account.add", `{"harness":"claude","label":"Work"}`, "add claude Work", `"label":"Work"`},
		{"harness.account.activate", `{"harness":"claude","accountId":"acc-1"}`, "activate claude acc-1", `"ok":true`},
		{"harness.account.remove", `{"harness":"claude","accountId":"acc-1"}`, "remove claude acc-1", `"ok":true`},
		{"harness.login.start", `{"harness":"claude","accountId":"acc-1"}`, "start-login claude acc-1", `"loginId":"login-1"`},
		{"harness.login.status", `{}`, "", `{"logins":[{"loginId":"login-1"`},
		{"harness.login.status", `{"loginId":"login-1"}`, "login login-1", `{"logins":[{"loginId":"login-1"`},
		{"harness.login.submit", `{"loginId":"login-1","input":"secret-code"}`, "submit login-1 secret-code", `"loginId":"login-1"`},
		{"harness.login.cancel", `{"loginId":"login-1"}`, "cancel login-1", `"loginId":"login-1"`},
	} {
		var res json.RawMessage
		if err := client.Call(t.Context(), tc.method, json.RawMessage(tc.params), &res); err != nil {
			t.Fatalf("%s: %v", tc.method, err)
		}
		if got := strings.Join(host.taken(), ","); got != tc.call || !strings.Contains(string(res), tc.result) {
			t.Errorf("%s: called %q, result %s", tc.method, got, res)
		}
	}

	// Bad parameters are refused without quoting them.
	for _, tc := range [][2]string{
		{"harness.login.submit", `{"loginId":"login-1","input":{"secret-code":1}}`},
		{"harness.login.submit", `"secret-code"`},
		{"harness.login.submit", `{"input":"secret-code"}`},
		{"harness.login.start", `{"harness":"claude"}`},
		{"harness.account.remove", `{"accountId":"acc-1"}`},
		{"harness.account.activate", `{"harness":"claude"}`},
		{"harness.account.add", `{"label":"x"}`},
		{"harness.login.cancel", ``},
	} {
		var params any
		if tc[1] != "" {
			params = json.RawMessage(tc[1])
		}
		err := rpcErrorOf(t, client.Call(t.Context(), tc[0], params, nil))
		if err.Code != -32602 || strings.Contains(err.Message, "secret") {
			t.Errorf("%v: %v", tc, err)
		}
	}
	if err := rpcErrorOf(t, client.Call(t.Context(), "harness.nope", nil, nil)); err.Code != -32601 {
		t.Errorf("unknown method: %v", err)
	}
	if got := host.taken(); len(got) != 0 {
		t.Errorf("refused requests reached the host: %v", got)
	}

	for _, tc := range []struct {
		err  error
		code int
		msg  string
	}{
		{swarm.HarnessError("enter a name"), swarm.RPCHarnessError, "enter a name"},
		{errors.New("open /home/op/secret-code: denied"), swarm.RPCHarnessError, "the host could not do this"},
		{&swarm.HarnessLoginActiveError{Current: fakeLogin}, swarm.RPCHarnessLoginActive, "a sign-in is already running for this account"},
	} {
		host.err = tc.err
		err := rpcErrorOf(t, client.Call(t.Context(), "harness.login.start", map[string]string{"harness": "claude", "accountId": "acc-1"}, nil))
		if err.Code != tc.code || err.Message != tc.msg || (tc.code == swarm.RPCHarnessLoginActive) != strings.Contains(string(err.Data), "login-1") {
			t.Errorf("%v: %+v %s", tc.err, err, err.Data)
		}
	}
	host.err = nil
	host.taken()

	// Clients hear how a sign-in ends when the daemon stops.
	events := make(chan swarm.DaemonEvent, 16)
	go func() {
		_ = client.StreamEvents(t.Context(), func(ev swarm.DaemonEvent) { events <- ev })
		close(events)
	}()
	waitFor(t, 5*time.Second, "event stream", func() bool {
		d.sseMu.Lock()
		defer d.sseMu.Unlock()
		return len(d.sseClients) > 0
	})
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	last := swarm.DaemonEvent{}
	for ev := range events {
		if ev.Type == swarm.EventHarnessLogin {
			last = ev
		}
	}
	if !strings.Contains(string(last.Data), `"state":"cancelled"`) {
		t.Errorf("last sign-in event: %s", last.Data)
	}
}

func TestHarnessInstallRPC(t *testing.T) {
	host := &fakeHarnessHost{}
	_, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.HarnessHost = host })
	var list swarm.HostHarnessList
	if err := client.Call(t.Context(), "harness.list", nil, &list); err != nil || !list.InstallSupported {
		t.Fatalf("install support: %+v, %v", list, err)
	}
	host.taken()
	for _, id := range []string{"agy", "claude", "codex", "grok", "vibe", "vibe"} {
		if err := client.InstallHarness(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if calls := host.taken(); !slices.Equal(calls, []string{"install " + id}) {
			t.Errorf("install %q: %v", id, calls)
		}
	}
	for _, raw := range []string{
		`null`, `{}`, `"codex"`, `["codex"]`, `{"harness":null}`, `{"harness":{}}`, `{"harness":42}`,
		`{"harness":""}`, `{"harness":"other"}`, `{"harness":"Codex"}`, `{"harness":"claude "}`,
		`{"harness":"../secret"}`, `{"harness":"codex --secret"}`, `{"Harness":"codex"}`,
		`{"harness":"agy","harness":"codex"}`, `{"harness":"codex","h\u0061rness":"codex"}`,
		`{"harness":"agy","sourcePath":"/secret"}`, `{"command":"secret","harness":"agy"}`,
		`{"harness":"codex","args":[]}`, `{"harness":"grok","input":"secret"}`, `{"harness":"vibe","label":null}`,
	} {
		err := rpcErrorOf(t, client.Call(t.Context(), "harness.install", json.RawMessage(raw), nil))
		if err.Code != -32602 || strings.Contains(err.Message, "secret") || len(err.Data) > 0 {
			t.Errorf("params %s: %+v", raw, err)
		}
	}
	if calls := host.taken(); len(calls) != 0 {
		t.Fatalf("invalid requests reached the host: %v", calls)
	}
	for _, tc := range []struct {
		err  error
		want swarm.HarnessError
	}{
		{swarm.HarnessInstallNeedsUV, swarm.HarnessInstallNeedsUV},
		{errors.New("open /secret: permission denied"), swarm.HarnessInstallFailed},
		{swarm.HarnessError("secret installer output"), swarm.HarnessInstallFailed},
		{&swarm.HarnessLoginActiveError{Current: fakeLogin}, swarm.HarnessInstallFailed},
	} {
		host.err = tc.err
		err := rpcErrorOf(t, client.Call(t.Context(), "harness.install", map[string]string{"harness": "vibe"}, nil))
		if err.Code != swarm.RPCHarnessError || err.Message != tc.want.Error() || len(err.Data) > 0 {
			t.Errorf("error %v: %+v %s", tc.err, err, err.Data)
		}
	}
}

func TestHarnessRPCIsForTheOperator(t *testing.T) {
	host := &fakeHarnessHost{}
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.HarnessHost = host })
	sw, err := d.Store().CreateSwarm(swarm.CreateSwarmOpts{Title: "s"})
	if err != nil {
		t.Fatal(err)
	}
	host.taken()
	hitl, revoke := d.Runner().IssueHITLToken(sw.SwarmID)
	defer revoke()
	tokens := map[string]string{"": "", "wrong": "wrong", swarm.RoleHITL: hitl}
	for _, role := range []string{swarm.RoleSwarmOrchestrator, swarm.RoleFeatureOrchestrator, swarm.RoleMergeResolver, swarm.RoleHardwareWatchdog, swarm.RoleSwarmWorker} {
		token := generateToken()
		d.Runner().mu.Lock()
		d.Runner().setTokenLocked(memberKey(sw.SwarmID, role), tokenRecord{
			hash: sha256.Sum256([]byte(token)), identity: MemberIdentity{SwarmID: sw.SwarmID, MemberName: role, Role: role},
		})
		d.Runner().mu.Unlock()
		tokens[role] = token
	}
	methods := []string{"harness.list", "harness.install", "harness.account.add", "harness.account.remove", "harness.account.activate",
		"harness.login.start", "harness.login.status", "harness.login.submit", "harness.login.cancel"}
	params := func(method string) map[string]string {
		if method == "harness.install" {
			return map[string]string{"harness": "claude"}
		}
		return map[string]string{"harness": "claude", "accountId": "acc-1", "loginId": "login-1", "input": "x", "label": "x"}
	}
	for role, token := range tokens {
		info := client.Info()
		info.Token = token
		member := swarm.NewClient(info)
		for _, method := range methods {
			if err := member.Call(t.Context(), method, params(method), nil); err == nil || !strings.Contains(err.Error(), "401") {
				t.Errorf("%s with the %q token: %v", method, role, err)
			}
		}
		if token == "" || token == "wrong" {
			continue
		}
		raw, rpcErr, status := mcpCall(t, d.MCPURL(), token, "tools/list", nil)
		if status != http.StatusOK || rpcErr != nil || !strings.Contains(string(raw), "swarm_post") {
			t.Fatalf("tools/list as %s: %d %v %s", role, status, rpcErr, raw)
		}
		var list struct{ Tools []mcpToolDef }
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		for _, tool := range list.Tools {
			if strings.HasPrefix(tool.Name, "harness") {
				t.Errorf("%s sees %s", role, tool.Name)
			}
		}
		for _, method := range methods {
			for _, name := range []string{method, strings.ReplaceAll(method, ".", "_"), strings.Replace(method, ".", "_", 1)} {
				raw, rpcErr, _ := mcpCall(t, d.MCPURL(), token, "tools/call", map[string]any{"name": name, "arguments": params(method)})
				var res mcpCallToolResult
				if rpcErr == nil && (json.Unmarshal(raw, &res) != nil || !res.IsError) {
					t.Errorf("%s called %s: %s", role, name, raw)
				}
			}
		}
	}
	for _, method := range methods {
		if _, rpcErr := d.dispatchHITL(t.Context(), method, nil); rpcErr == nil || rpcErr.Code != -32601 {
			t.Errorf("%s through HITL: %v", method, rpcErr)
		}
	}
	if got := host.taken(); len(got) != 0 {
		t.Errorf("unauthorized requests reached the host: %v", got)
	}
}

func TestHarnessRPCWithoutHost(t *testing.T) {
	_, client, _ := newTestDaemon(t, newFakeFactory())
	if err := rpcErrorOf(t, client.Call(t.Context(), "harness.list", nil, nil)); err.Code != -32601 {
		t.Fatal(err)
	}
}

func TestHarnessAccountInUse(t *testing.T) {
	host := &fakeHarnessHost{active: "acc-1"}
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) { cfg.HarnessHost = host })
	sw, err := d.Store().CreateSwarm(swarm.CreateSwarmOpts{Title: "Night run"})
	if err != nil {
		t.Fatal(err)
	}
	host.taken()
	remove := func(harness, account string) error {
		return client.Call(t.Context(), "harness.account.remove", map[string]string{"harness": harness, "accountId": account}, nil)
	}
	add := func(name, harness, account string) {
		t.Helper()
		if _, err := d.Store().AddMember(sw.SwarmID, swarm.Member{Name: name, Role: swarm.RoleSwarmWorker, Harness: harness, AccountID: account}); err != nil {
			t.Fatal(err)
		}
	}
	add("w-explicit", "claude", "acc-2")
	add("w-default", "claude", "default")
	add("w-codex", "codex", "acc-3")
	for account, name := range map[string]string{"acc-1": "w-default", "acc-2": "w-explicit"} {
		err := rpcErrorOf(t, remove("claude", account))
		if err.Code != swarm.RPCHarnessError || !strings.Contains(err.Message, "Night run") || !strings.Contains(err.Message, name) {
			t.Errorf("%s: %v", account, err)
		}
	}
	if err := remove("claude", "acc-3"); err != nil {
		t.Errorf("an account that only another harness uses under this id: %v", err)
	}
	if got := host.taken(); !slices.Equal(got, []string{"remove claude acc-3"}) {
		t.Errorf("calls: %v", got)
	}
	if _, err := d.Store().ConcludeSwarm(sw.SwarmID, ""); err != nil {
		t.Fatal(err)
	}
	if err := remove("claude", "acc-2"); err != nil {
		t.Errorf("after the swarm ended: %v", err)
	}
}

func TestHarnessAccountInUseByHostSession(t *testing.T) {
	h := newHostFixture(t)
	host := &fakeHarnessHost{active: "work"}
	h.d.cfg.HarnessHost = host
	host.Start(func(string, any) {})
	h.rpc("start", map[string]any{"harness": "codex", "accountId": "work", "cwd": t.TempDir()}, nil)
	hostReceive(t, h.f.starts)
	if _, rpcErr := h.d.dispatchRPC(t.Context(), "harness.account.remove", json.RawMessage(`{"harness":"codex","accountId":"work"}`)); rpcErr == nil ||
		!strings.Contains(rpcErr.Message, "the host session") {
		t.Fatalf("remove: %v", rpcErr)
	}
	if _, rpcErr := h.d.dispatchRPC(t.Context(), "harness.account.remove", json.RawMessage(`{"harness":"codex","accountId":"other"}`)); rpcErr != nil {
		t.Fatalf("remove another account: %v", rpcErr)
	}
}

// A session of the default account keeps that account when another one becomes the default.
func TestAccountUse(t *testing.T) {
	host := &fakeHarnessHost{active: "acc-1"}
	u := newAccountUse(host)
	var launched []string
	resolve := func(_, account string) (acp.AgentConfig, error) {
		launched = append(launched, account)
		return acp.AgentConfig{}, nil
	}
	_, endDefault, err := u.launch(resolve, "claude", "default")
	if err != nil {
		t.Fatal(err)
	}
	host.active = "acc-2"
	_, endNamed, err := u.launch(resolve, "claude", "acc-3")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(launched, []string{"acc-1", "acc-3"}) {
		t.Fatalf("launched: %v", launched)
	}
	for _, account := range []string{"acc-1", "acc-3"} {
		if _, err := u.reserve("claude", account); err == nil {
			t.Errorf("%s can be removed under a session", account)
		}
	}
	endDefault()
	removed, err := u.reserve("claude", "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.launch(resolve, "claude", "acc-1"); err == nil || len(launched) != 2 {
		t.Error("a session started on an account that is being removed")
	}
	removed()
	if _, end, err := u.launch(resolve, "claude", "acc-1"); err != nil {
		t.Error(err)
	} else {
		end()
	}
	if _, _, err := u.launch(resolve, "claude", "gone"); err == nil || len(launched) != 3 {
		t.Error("a session started on an account that does not exist")
	}
	// Without the managed command nothing else is started, which would use another login.
	failed := func(string, string) (acp.AgentConfig, error) { return acp.AgentConfig{}, errors.New("not installed") }
	if _, _, err := u.launch(failed, "claude", "acc-1"); err == nil || err.Error() != "not installed" {
		t.Errorf("fallback for an account: %v", err)
	}
	host.active = ""
	unavailable := func(string, string) (acp.AgentConfig, error) { return acp.AgentConfig{}, acp.ErrAccountUnavailable }
	if _, _, err := u.launch(unavailable, "claude", ""); !errors.Is(err, acp.ErrAccountUnavailable) {
		t.Errorf("fallback without a readable registry: %v", err)
	}
	// The first account is added after the session was found to have none.
	appears := func(_, account string) (acp.AgentConfig, error) {
		if account == "" {
			host.active = "acc-7"
			return acp.AgentConfig{}, acp.ErrAccountUnavailable
		}
		return acp.AgentConfig{ID: account}, nil
	}
	if cfg, end, err := u.launch(appears, "claude", ""); err != nil || cfg.ID != "acc-7" || u.sessions[accountKey{"claude", "acc-7"}] != 1 {
		t.Errorf("new default account: %+v %v %v", cfg, err, u.sessions)
	} else {
		end()
	}
	// The only account is removed after the session has selected it. The session does not go on with the machine's login.
	remove := func() { host.gone, host.active = map[string]bool{"acc-7": true}, "" }
	host.active = "acc-7"
	launched = nil
	removedMeanwhile := func(_, account string) (acp.AgentConfig, error) {
		launched = append(launched, account)
		remove()
		if account == "" {
			return acp.AgentConfig{}, nil
		}
		return acp.AgentConfig{}, acp.ErrAccountUnavailable
	}
	if _, _, err := u.launch(removedMeanwhile, "claude", ""); err == nil || !slices.Equal(launched, []string{"acc-7"}) {
		t.Errorf("removed while the command was looked up: %v, launched %q", err, launched)
	}
	host.active, host.gone, host.selected, launched = "acc-7", nil, remove, nil
	if _, _, err := u.launch(resolve, "claude", ""); err == nil || len(launched) > 0 {
		t.Errorf("removed before it was counted: %v, launched %q", err, launched)
	}
	host.selected = nil
	endNamed()
	if len(u.sessions) != 0 || len(u.removing) != 0 {
		t.Errorf("left: %v %v", u.sessions, u.removing)
	}
}

// The account counts as used until the process of the session is gone.
func TestHarnessAccountInUseByRunningProcess(t *testing.T) {
	host := &fakeHarnessHost{active: "acc-1"}
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) {
		cfg.HarnessHost = host
		cfg.SessionFactory = ACPSessionFactory{ResolveLaunch: func(string, string) (acp.AgentConfig, error) {
			return acp.AgentConfig{ID: "script", Command: acptest.Command(), Args: acptest.Args(), Env: acptest.Env()}, nil
		}}
	})
	session, err := d.cfg.SessionFactory.Start(t.Context(), MemberSpec{Harness: "script", Cwd: t.TempDir()}, SessionCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	host.active = "acc-2"
	remove := func() error {
		return client.Call(t.Context(), "harness.account.remove", map[string]string{"harness": "script", "accountId": "acc-1"}, nil)
	}
	if err := remove(); err == nil {
		t.Error("the account was removed under its session")
	}
	session.Close()
	waitFor(t, 10*time.Second, "removal after the session", func() bool { return remove() == nil })
}
