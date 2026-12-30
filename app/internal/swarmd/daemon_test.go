package swarmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/internal/quota"
	"apex/internal/reflection"
	"apex/internal/swarm"
)

type fakeSession struct {
	spec    MemberSpec
	cb      SessionCallbacks
	mu      sync.Mutex
	prompts []string
	closed  bool
	prompt  func(ctx context.Context, text string) (string, error)
}

func (f *fakeSession) Prompt(ctx context.Context, text string) (string, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, text)
	fn := f.prompt
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, text)
	}
	if f.cb.OnLog != nil {
		f.cb.OnLog(MemberLogEntry{Kind: "message", Summary: "ack: " + text, Detail: "ack: " + text})
	}
	return "end_turn", nil
}

func (f *fakeSession) Cancel() error { return nil }

func (f *fakeSession) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeSession) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeSession) receivedPrompts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]string, len(f.prompts))
	copy(cp, f.prompts)
	return cp
}

type fakeFactory struct {
	mu       sync.Mutex
	sessions map[string]*fakeSession
	starts   []MemberSpec
	onPrompt func(spec MemberSpec, text string, cb SessionCallbacks) (string, error)
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{
		sessions: make(map[string]*fakeSession),
	}
}

func (ff *fakeFactory) Start(_ context.Context, spec MemberSpec, cb SessionCallbacks) (MemberSession, error) {
	fs := &fakeSession{
		spec: spec,
		cb:   cb,
		prompt: func(ctx context.Context, text string) (string, error) {
			ff.mu.Lock()
			fn := ff.onPrompt
			ff.mu.Unlock()
			if fn != nil {
				return fn(spec, text, cb)
			}
			if cb.OnLog != nil {
				cb.OnLog(MemberLogEntry{Kind: "message", Summary: "handled " + truncateLog(text, 40), Detail: "diag-ok: " + text})
			}
			return "end_turn", nil
		},
	}
	ff.mu.Lock()
	ff.starts = append(ff.starts, spec)
	ff.sessions[spec.Name] = fs
	ff.mu.Unlock()
	return fs, nil
}

func (ff *fakeFactory) get(name string) *fakeSession {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return ff.sessions[name]
}

func (ff *fakeFactory) startedNames() []string {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	out := make([]string, len(ff.starts))
	for i, s := range ff.starts {
		out[i] = s.Name
	}
	return out
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return dir
}

// idleHostProbes keeps the watchdog from denying work because the test machine is loaded.
func idleHostProbes() []swarm.WatchdogOption {
	return []swarm.WatchdogOption{
		swarm.WithCPUCount(8),
		swarm.WithProbes(
			func() (float64, float64, float64) { return 1.0, 1.0, 1.0 },
			func() (float64, float64) { return 24.0, 32.0 },
			func(string) (float64, float64) { return 100.0, 500.0 },
			func(string) (int, int, map[string]string) { return 0, 0, nil },
		),
	}
}

func newTestDaemon(t *testing.T, ff *fakeFactory, extraOpts ...func(*Config)) (*Daemon, *swarm.Client, string) {
	t.Helper()
	stateDir := t.TempDir()
	reflDir := filepath.Join(stateDir, "reflections")
	cfg := Config{
		StateDir:         stateDir,
		ListenAddr:       "127.0.0.1:0",
		Version:          "test-1.0",
		WatchdogInterval: 50 * time.Millisecond,
		SessionFactory:   ff,
		WatchdogOptions:  idleHostProbes(),
		ReflectionStoreResolver: func(string) *reflection.Store {
			return reflection.NewStore(reflDir)
		},
	}
	for _, fn := range extraOpts {
		fn(&cfg)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatalf("swarmd.New: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("swarmd.Start: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	client := swarm.NewClient(d.Info())
	return d, client, reflDir
}

func mcpCall(t *testing.T, mcpURL, token, method string, params any) (json.RawMessage, *mcpRPCError, int) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return raw, nil, resp.StatusCode
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *mcpRPCError    `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode mcp resp %s: %v", raw, err)
	}
	return env.Result, env.Error, resp.StatusCode
}

func mcpCallTool(t *testing.T, mcpURL, token, name string, args any) mcpCallToolResult {
	t.Helper()
	raw, rpcErr, code := mcpCall(t, mcpURL, token, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if code != http.StatusOK {
		t.Fatalf("mcp %s HTTP %d: %s", name, code, raw)
	}
	if rpcErr != nil {
		t.Fatalf("mcp %s RPC error %d: %s", name, rpcErr.Code, rpcErr.Message)
	}
	var res mcpCallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode tool result: %v (%s)", err, raw)
	}
	return res
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestLANHostDiscoveryAndLocalMCP(t *testing.T) {
	// Every bind is loopback: anything else opens a firewall prompt on Windows.
	// So Start's LAN derivation is not exercised here; the "lan" case only checks
	// that configured LAN values are reported.
	for _, tc := range []struct {
		name, host, mode, advertise, wantMode, wantAdvertise string
	}{
		{name: "default", host: "127.0.0.1", wantMode: "local"},
		// Not 127.0.0.1, so Start must add the local MCP listener.
		{name: "explicit interface", host: "127.0.0.2", wantMode: "local"},
		{name: "lan", host: "127.0.0.1", mode: "lan", advertise: "http://192.168.1.4:7777/",
			wantMode: "lan", wantAdvertise: "http://192.168.1.4:7777"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.host == "127.0.0.2" && runtime.GOOS == "darwin" {
				t.Skip("macOS does not assign 127.0.0.2 by default")
			}
			host, wantMode, advertise := tc.host, tc.wantMode, tc.wantAdvertise
			d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) {
				cfg.ListenAddr = net.JoinHostPort(host, "0")
				cfg.NetworkMode = tc.mode
				cfg.AdvertiseURL = tc.advertise
				cfg.DefaultRepoPath = cfg.StateDir
				cfg.HarnessesProvider = func() []map[string]any {
					return []map[string]any{{"id": "fake"}}
				}
			})
			info := d.Info()
			bound, port, err := net.SplitHostPort(info.ListenAddr)
			if err != nil || bound != host || port == "0" {
				t.Fatalf("listen address %q: %v", info.ListenAddr, err)
			}
			if info.NetworkMode != wantMode || info.AdvertiseURL != advertise || info.Token == "" ||
				info.PID != os.Getpid() || info.StartedAt == "" || info.HostName == "" ||
				!slices.Equal(info.Capabilities, []string{"host-acp", "locks", "sleep-wake", "lan"}) {
				t.Fatalf("host discovery mismatch: %q %q %v", info.NetworkMode, info.AdvertiseURL, info.Capabilities)
			}
			if want := "http://127.0.0.1:" + port + "/mcp"; d.MCPURL() != want {
				t.Fatalf("MCPURL = %q, want %q", d.MCPURL(), want)
			}
			var sw swarm.SwarmSnapshot
			if err := client.Call(t.Context(), "swarm.create", map[string]string{"title": "LAN"}, &sw); err != nil {
				t.Fatal(err)
			}
			token, ok := d.runner.MemberToken(sw.SwarmID, defaultSwarmOrchName)
			if !ok {
				t.Fatal("missing member token")
			}
			if _, rpcErr, code := mcpCall(t, d.MCPURL(), token, "tools/list", nil); code != 200 || rpcErr != nil {
				t.Fatalf("local MCP HTTP %d: %v", code, rpcErr)
			}
			got, err := client.PingInfo(t.Context())
			if err != nil || got.NetworkMode != wantMode || got.AdvertiseURL != advertise ||
				got.DefaultRepoPath != d.cfg.StateDir || got.SwarmCount != 1 || got.Watchdog == nil ||
				got.URL != info.URL || got.HostName != info.HostName || got.OS == "" || got.Arch == "" ||
				!slices.Equal(got.Capabilities, info.Capabilities) {
				t.Fatalf("PingInfo = %+v, %v", got, err)
			}
			var raw json.RawMessage
			if err := client.Call(t.Context(), "host.info", nil, &raw); err != nil || bytes.Contains(raw, []byte(info.Token)) {
				t.Fatalf("host.info failed or exposed credentials: %v", err)
			}
			var harnesses []map[string]any
			if err := client.Call(t.Context(), "host.harnesses", nil, &harnesses); err != nil || len(harnesses) != 1 || harnesses[0]["id"] != "fake" {
				t.Fatalf("host.harnesses = %v, %v", harnesses, err)
			}
		})
	}
}

func TestDaemonPeerBoundaries(t *testing.T) {
	for _, public := range []bool{false, true} {
		d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) {
			cfg.ListenAddr = "127.0.0.1:0"
			cfg.AllowPublic = public
			cfg.NetworkMode = "tunnel"
			cfg.AdvertiseURL = "https://example.test/path/"
		})
		if info := d.Info(); info.NetworkMode != "tunnel" || info.AdvertiseURL != "https://example.test/path" {
			t.Fatalf("explicit tunnel settings: %s %s", info.NetworkMode, info.AdvertiseURL)
		}
		var sw swarm.SwarmSnapshot
		if err := client.Call(t.Context(), "swarm.create", map[string]string{"title": "auth"}, &sw); err != nil {
			t.Fatal(err)
		}
		member, ok := d.runner.MemberToken(sw.SwarmID, defaultSwarmOrchName)
		if !ok {
			t.Fatal("missing MCP token")
		}
		for _, peer := range []struct {
			addr          string
			private, loop bool
		}{
			{"127.0.0.1:1234", true, true}, {"[::1]:1234", true, true},
			{"192.168.1.4:1234", true, false}, {"100.64.1.1:1234", true, false},
			{"[fd00::1]:1234", true, false}, {"203.0.113.9:1234", false, false},
		} {
			for _, path := range []string{"/rpc", "/events", "/mcp"} {
				method, token, want := http.MethodPost, d.Info().Token, http.StatusOK
				if !peer.private && !public {
					want = http.StatusForbidden
				}
				switch path {
				case "/mcp":
					method, token, want = http.MethodDelete, member, http.StatusNoContent
					if !peer.loop {
						want = http.StatusForbidden
					}
				case "/events":
					method = http.MethodGet
				}
				req := httptest.NewRequest(method, d.URL()+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
				req.RemoteAddr = peer.addr
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Forwarded-For", "127.0.0.1")
				ctx, cancel := context.WithCancel(t.Context())
				cancel() // SSE writes its handshake then exits.
				w := httptest.NewRecorder()
				d.server.Handler.ServeHTTP(w, req.WithContext(ctx))
				if w.Code != want {
					t.Errorf("%s peer=%s allowPublic=%t: HTTP %d, want %d", path, peer.addr, public, w.Code, want)
				}
			}
		}
	}
}

func TestClientLockFencing(t *testing.T) {
	d, client, _ := newTestDaemon(t, newFakeFactory())
	ctx := t.Context()
	const id = "locked"
	if _, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: id}); err != nil {
		t.Fatal(err)
	}
	if lock, err := client.GetLock(ctx, id); err != nil || lock != nil {
		t.Fatalf("initial lock = %v, %v", lock, err)
	}
	events := make(chan sseMessage, 64)
	d.sseMu.Lock()
	d.sseClients[events] = struct{}{}
	d.sseMu.Unlock()
	first, err := client.AcquireLock(ctx, id, "one", "Laptop", "s1", 90, false)
	if err != nil || first.ClientLabel != "Laptop" || first.SessionID != "s1" || first.TTLSeconds != 90 {
		t.Fatalf("acquire: %+v, %v", first, err)
	}
	beat, err := client.HeartbeatLock(ctx, id, first.LockID, "one", 120)
	if err != nil || beat.LockID != first.LockID || beat.TTLSeconds != 120 {
		t.Fatalf("heartbeat: %+v, %v", beat, err)
	}
	assertLocked := func(method string, err error, secret string) {
		t.Helper()
		var rpcErr *swarm.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32001 {
			t.Fatalf("%s: want lock conflict, got %v", method, err)
		}
		if strings.Contains(err.Error(), secret) || bytes.Contains(rpcErr.Data, []byte(secret)) || bytes.Contains(rpcErr.Data, []byte("lockId")) {
			t.Fatalf("%s exposed lockId", method)
		}
	}
	_, err = client.AcquireLock(ctx, id, "two", "", "", 60, false)
	assertLocked("acquire", err, first.LockID)
	var second swarm.SwarmLock
	if err := client.Call(ctx, "swarm.lock.acquire", map[string]any{
		"swarmId": id, "clientId": "two", "ttlSec": 73, "force": true,
	}, &second); err != nil || second.TTLSeconds != 73 || second.FencingToken <= first.FencingToken || second.LockID == first.LockID {
		t.Fatalf("takeover: %+v, %v", second, err)
	}
	var secondBeat swarm.SwarmLock
	if err := client.Call(ctx, "swarm.lock.heartbeat", map[string]any{
		"swarmId": id, "clientId": "two", "lockId": second.LockID, "ttlSec": 99,
	}, &secondBeat); err != nil || secondBeat.TTLSeconds != 99 || secondBeat.LockID != second.LockID {
		t.Fatalf("legacy heartbeat: %+v, %v", secondBeat, err)
	}
	if got, err := client.GetLock(ctx, id); err != nil || got == nil || *got != *secondBeat.Redacted() {
		t.Fatalf("active lock: %+v, %v", got, err)
	}
	_, err = client.HeartbeatLock(ctx, id, first.LockID, "one", 90)
	assertLocked("heartbeat", err, second.LockID)
	assertLocked("release", client.ReleaseLock(ctx, id, first.LockID, "one", false), second.LockID)
	if _, err := client.SleepSwarm(ctx, id, "quiet", second.LockID); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{
		"swarm.request", "swarm.post", "swarm.sleep", "swarm.wake", "swarm.autosleep.set",
		"swarm.hitl.ack", "swarm.member.add", "swarm.member.retire", "swarm.feature.complete",
		"swarm.merge.submit", "swarm.merge.hold", "swarm.merge.verdict", "watchdog.tool.request", "watchdog.tool.decide",
		"swarm.conclude", "swarm.archive.checkpoint", "host.session.start", "host.session.prompt",
		"host.session.cancel", "host.session.permission", "host.session.config", "host.session.stop",
	} {
		params := map[string]any{"swarmId": id, "text": "blocked", "prompt": "blocked", "afterSec": 3, "force": true}
		assertLocked(method, client.Call(ctx, method, params, nil), second.LockID)
		params["lockId"] = first.LockID
		assertLocked(method, client.Call(ctx, method, params, nil), second.LockID)
	}
	if sw, err := d.store.LoadSwarm(id); err != nil || !sw.Live || sw.PowerState != swarm.PowerStateSleeping || len(sw.Features) != 0 || sw.AutoSleepAfterSec != 0 {
		t.Fatalf("rejected calls mutated swarm: %+v, %v", sw, err)
	}
	if _, rpcErr := d.dispatchHITL(ctx, "swarm.wake", json.RawMessage(`{"swarmId":"locked"}`)); rpcErr != nil {
		t.Fatalf("trusted wake: %v", rpcErr)
	}
	if _, rpcErr := d.dispatchHITL(ctx, "swarm.lock.release", json.RawMessage(`{"swarmId":"locked","force":true}`)); rpcErr == nil {
		t.Fatal("HITL can change a client lease")
	}
	if err := client.Call(ctx, "swarm.post", map[string]string{"swarmId": id, "text": "accepted", "lockId": second.LockID}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.ReleaseLock(ctx, id, second.LockID, "two", false); err != nil {
		t.Fatal(err)
	}
	if lock, err := client.GetLock(ctx, id); err != nil || lock != nil {
		t.Fatalf("released lock = %v, %v", lock, err)
	}
	if err := client.Call(ctx, "swarm.post", map[string]string{"swarmId": id, "text": "legacy"}, nil); err != nil {
		t.Fatal(err)
	}
	if posts, err := d.store.ReadBoard(id, 0, 0, nil); err != nil || len(posts) != 2 || posts[0].Text != "accepted" || posts[1].Text != "legacy" {
		t.Fatalf("posts: %v, %v", posts, err)
	}
	counts := map[string]int{}
	for len(events) > 0 {
		counts[(<-events).typ]++
	}
	if counts["swarm.lock.changed"] != 3 || counts["swarm.power"] != 2 || counts["swarm.updated"] < 5 {
		t.Fatalf("events: %v", counts)
	}
}

func TestLockExpiryRPC(t *testing.T) {
	d, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: "expired"}); err != nil {
		t.Fatal(err)
	}
	// Seed the persisted lease before starting the listener, without a TTL sleep.
	lock, err := d.store.AcquireLock("expired", "old", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	lock.ExpiresAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.store.SwarmDir("expired"), "lock.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	client := swarm.NewClient(d.Info())
	if active, err := client.GetLock(t.Context(), "expired"); active != nil || err != nil {
		t.Fatalf("expired lock: %+v, %v", active, err)
	}
	var conflict *swarm.RPCError
	if _, err := client.HeartbeatLock(t.Context(), "expired", lock.LockID, "old", 60); !errors.As(err, &conflict) || conflict.Code != -32001 {
		t.Fatalf("expired heartbeat: %v", err)
	}
	if next, err := client.AcquireLock(t.Context(), "expired", "new", "", "", 60, false); err != nil || next.FencingToken <= lock.FencingToken {
		t.Fatalf("new lease: %v, %v", next, err)
	}
}

func TestClientPowerLifecycleAndTakeover(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)
	ctx := t.Context()
	const id = "power"
	for _, name := range []string{id, "other"} {
		if _, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: name}); err != nil {
			t.Fatal(err)
		}
	}
	repo := initTestGitRepo(t)
	var worker swarm.Member
	if err := client.Call(ctx, "swarm.member.add", map[string]any{
		"swarmId": id, "role": swarm.RoleSwarmWorker, "name": "worker", "repoPath": repo,
	}, &worker); err != nil {
		t.Fatal(err)
	}
	session := ff.get(worker.Name)
	if session == nil || worker.WorktreePath == "" || worker.WorktreePath == repo {
		t.Fatalf("missing session or worktree: %+v", worker)
	}
	lock, err := client.AcquireLock(ctx, id, "owner", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	// An alias can resolve on disk even though the runtime map is case-sensitive.
	alias := strings.ToUpper(id)
	if _, err := client.SleepSwarm(ctx, alias, "alias", lock.LockID); err == nil {
		t.Fatal("accepted a differently cased swarm ID for sleep")
	}
	if _, err := client.AcquireLock(ctx, alias, "alias", "", "", 60, true); err == nil {
		t.Fatal("accepted a differently cased swarm ID for takeover")
	}
	if sw, err := d.store.LoadSwarm(id); err != nil || sw.PowerState != swarm.PowerStateAwake ||
		sw.Lock == nil || sw.Lock.LockID != lock.LockID || session.isClosed() {
		t.Fatalf("alias affected active swarm: %+v, %v", sw, err)
	}
	var meta swarm.SwarmMeta
	if err := client.Call(ctx, "swarm.autosleep.set", map[string]any{
		"swarmId": id, "afterSec": 3600, "lockId": lock.LockID,
	}, &meta); err != nil || meta.AutoSleepAfterSec != 3600 {
		t.Fatalf("set auto-sleep: %+v, %v", meta, err)
	}
	// Hold Close in the middle of a sleep. Takeover must wait for this
	// swarm's entire transition, while an unrelated swarm stays available.
	session.mu.Lock()
	unblock := sync.OnceFunc(session.mu.Unlock)
	defer unblock()
	slept := make(chan error, 1)
	go func() {
		asleep, err := client.SleepSwarm(ctx, id, "pause", lock.LockID)
		if err == nil && (asleep.PowerState != swarm.PowerStateSleeping || asleep.SleepReason != "pause") {
			err = fmt.Errorf("sleep: %+v", asleep)
		}
		slept <- err
	}()
	waitFor(t, 3*time.Second, "member token revocation", func() bool {
		_, ok := d.runner.MemberToken(id, worker.Name)
		return !ok
	})
	mu, release := d.mutationsFor(id)
	defer release()
	if mu.operation.TryLock() {
		mu.operation.Unlock()
		t.Fatal("sleep released the fence before stopping the member")
	}
	type acquireResult struct {
		lock swarm.SwarmLock
		err  error
	}
	taken := make(chan acquireResult, 1)
	go func() {
		lock, err := client.AcquireLock(ctx, id, "next", "", "", 60, true)
		taken <- acquireResult{lock: lock, err: err}
	}()
	// A permission reply must still reach validation while startup or
	// shutdown holds the operation mutex and takeover is waiting.
	permissionCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, method := range []string{"host.session.permission", "host.session.cancel"} {
		var conflict *swarm.RPCError
		err = client.Call(permissionCtx, method, map[string]string{"swarmId": id}, nil)
		if !errors.As(err, &conflict) || conflict.Code != -32001 {
			t.Fatalf("%s blocked or unfenced: %v", method, err)
		}
	}
	if _, err := client.AcquireLock(ctx, "other", "owner", "", "", 60, false); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-taken:
		t.Fatalf("takeover returned during sleep: %+v", res)
	default:
	}
	unblock()
	if err := <-slept; err != nil {
		t.Fatal(err)
	}
	acquired := <-taken
	if acquired.err != nil || acquired.lock.LockID == "" {
		t.Fatalf("takeover acquire: %+v, %v", acquired.lock, acquired.err)
	}
	if m := d.lookupMember(id, worker.Name); !session.isClosed() || m == nil || m.State != swarm.MemberStateStopped {
		t.Fatalf("member not suspended: %+v", m)
	}
	if _, err := os.Stat(filepath.Join(worker.WorktreePath, "README.md")); err != nil {
		t.Fatalf("worktree not preserved: %v", err)
	}
	next, err := client.GetLock(ctx, id)
	if err != nil || next == nil || next.ClientID != "next" || next.LockID != "" {
		t.Fatalf("takeover: %+v, %v", next, err)
	}
	if woke, err := client.WakeSwarm(ctx, id, acquired.lock.LockID); err != nil || woke.PowerState != swarm.PowerStateAwake || woke.SleepReason != "" {
		t.Fatalf("wake: %+v, %v", woke, err)
	}
	if m := d.lookupMember(id, worker.Name); m == nil || m.State != swarm.MemberStateWaiting {
		t.Fatalf("member not waiting: %+v", m)
	}
	if _, err := client.SleepSwarm(ctx, id, "again", acquired.lock.LockID); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(ctx, "swarm.request", map[string]string{
		"swarmId": id, "lockId": acquired.lock.LockID, "prompt": "wake the swarm",
	}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "request auto-wake", func() bool {
		s := ff.get(defaultSwarmOrchName)
		return s != nil && len(s.receivedPrompts()) != 0
	})
	if sw, err := d.store.LoadSwarm(id); err != nil || sw.PowerState != swarm.PowerStateAwake || len(sw.Features) != 1 {
		t.Fatalf("auto-wake: %+v, %v", sw, err)
	}
}

func TestAutoSleepExplicitOffSurvivesRestart(t *testing.T) {
	state := t.TempDir()
	d, err := New(Config{StateDir: state, DefaultAutoSleep: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := t.Context()
	for _, id := range []string{"off", "inherited"} {
		raw, _ := json.Marshal(map[string]any{"swarmId": id, "autoStart": false})
		got, rpcErr := d.dispatchRPC(ctx, "swarm.create", raw)
		if rpcErr != nil || got.(swarm.SwarmSnapshot).AutoSleepAfterSec != 1800 {
			t.Fatalf("create should report inherited timeout: %+v, %v", got, rpcErr)
		}
	}
	off := json.RawMessage(`{"swarmId":"off","afterSec":0}`)
	if _, rpcErr := d.dispatchRPC(ctx, "swarm.autosleep.set", json.RawMessage(`{"swarmId":"inherited"}`)); rpcErr == nil || rpcErr.Code != -32602 {
		t.Fatalf("missing afterSec should not disable inheritance: %v", rpcErr)
	}
	for range 2 {
		got, rpcErr := d.dispatchRPC(ctx, "swarm.autosleep.set", off)
		if rpcErr != nil || got.(swarm.SwarmMeta).AutoSleepAfterSec != 0 {
			t.Fatalf("Off: %+v, %v", got, rpcErr)
		}
	}
	list, rpcErr := d.dispatchRPC(ctx, "swarm.list", nil)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for _, sw := range list.([]swarm.SwarmSnapshot) {
		if (sw.AutoSleepAfterSec == 0) != (sw.SwarmID == "off") {
			t.Fatalf("list reported wrong effective timeout: %+v", sw)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(Config{StateDir: state, DefaultAutoSleep: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restarted.tickWatchdog()
	for id, want := range map[string]string{"off": swarm.PowerStateAwake, "inherited": swarm.PowerStateSleeping} {
		got, rpcErr := restarted.dispatchRPC(ctx, "swarm.get", json.RawMessage(fmt.Sprintf(`{"swarmId":%q}`, id)))
		if rpcErr != nil || got.(swarm.SwarmSnapshot).PowerState != want {
			t.Fatalf("after restart %s: %+v, %v", id, got, rpcErr)
		}
	}
	got, rpcErr := restarted.dispatchRPC(ctx, "swarm.autosleep.set", json.RawMessage(`{"swarmId":"off","afterSec":900}`))
	if rpcErr != nil || got.(swarm.SwarmMeta).AutoSleepAfterSec != 900 {
		t.Fatalf("re-enable: %+v, %v", got, rpcErr)
	}
	got, rpcErr = restarted.dispatchRPC(ctx, "swarm.get", json.RawMessage(`{"swarmId":"off"}`))
	if rpcErr != nil || got.(swarm.SwarmSnapshot).AutoSleepAfterSec != 900 {
		t.Fatalf("explicit timeout did not override Off: %+v, %v", got, rpcErr)
	}
}

func TestWatchdogIdleAutoSleep(t *testing.T) {
	d, err := New(Config{StateDir: t.TempDir(), DefaultAutoSleep: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, id := range []string{"idle", "working", "feature", "override", "recent", "short"} {
		meta, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: id})
		if err != nil {
			t.Fatal(err)
		}
		if id != "recent" {
			meta.LastActivityAt = time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339Nano)
			if id == "short" {
				meta.LastActivityAt = time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)
			}
			raw, err := json.Marshal(meta)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d.store.SwarmDir(id), "swarm.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := d.store.AddMember("working", swarm.Member{Name: "busy", Role: swarm.RoleSwarmWorker, State: swarm.MemberStateWorking}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.store.CreateFeature("feature", swarm.CreateFeatureOpts{Title: "active"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.store.SetAutoSleep("override", 3600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.store.SetAutoSleep("short", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.store.AcquireLock("idle", "attached", "", "", 60, false); err != nil {
		t.Fatal(err)
	}
	d.tickWatchdog()
	for _, id := range []string{"idle", "working", "feature", "override", "recent", "short"} {
		sw, err := d.store.LoadSwarm(id)
		if err != nil {
			t.Fatal(err)
		}
		if id == "idle" || id == "short" {
			if sw.PowerState != swarm.PowerStateSleeping || sw.SleepReason != "idle auto-sleep" {
				t.Errorf("%s did not auto-sleep: %+v", id, sw)
			}
		} else if sw.PowerState != swarm.PowerStateAwake {
			t.Errorf("%s unexpectedly slept", id)
		}
	}
}

func TestTUIDisconnectReconnectAndAuth(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	// Unauthenticated /rpc, /events, and /mcp must fail with 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/rpc"},
		{http.MethodGet, "/events"},
		{http.MethodPost, "/mcp"},
	} {
		req, _ := http.NewRequest(tc.method, d.URL()+tc.path, bytes.NewReader([]byte(`{}`)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: got %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Verify ping shape.
	var ping map[string]any
	if err := client.Call(context.Background(), "ping", nil, &ping); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if ok, _ := ping["ok"].(bool); !ok || ping["version"] != "test-1.0" {
		t.Fatalf("unexpected ping: %#v", ping)
	}

	// First SSE client connects and receives swarm.updated on create.
	ctx1, cancel1 := context.WithCancel(context.Background())
	evCh1 := make(chan swarm.DaemonEvent, 16)
	go func() {
		_ = client.StreamEvents(ctx1, func(ev swarm.DaemonEvent) { evCh1 <- ev })
	}()

	// Wait briefly for SSE subscription registration.
	time.Sleep(50 * time.Millisecond)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title": "Reconnect Test",
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}

	waitFor(t, 2*time.Second, "first SSE client swarm.updated", func() bool {
		select {
		case ev := <-evCh1:
			return ev.Type == "swarm.updated"
		default:
			return false
		}
	})

	// Simulate TUI disconnect.
	cancel1()
	time.Sleep(30 * time.Millisecond)

	// While TUI is disconnected, swarm-orch reports a HITL completion update via MCP.
	soTok, ok := d.Runner().MemberToken(snap.SwarmID, "swarm-orch")
	if !ok {
		t.Fatal("missing swarm-orch token")
	}
	res := mcpCallTool(t, d.MCPURL(), soTok, "swarm_report_hitl", map[string]any{
		"kind":    swarm.HITLKindCompleted,
		"summary": "Delivered offline",
		"body":    "All checks passed while TUI was away",
	})
	if res.IsError {
		t.Fatalf("swarm_report_hitl failed: %+v", res)
	}

	// Second SSE client reconnects and drains persisted inbox.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	var (
		mu2     sync.Mutex
		events2 []string
	)
	go func() {
		_ = client.StreamEvents(ctx2, func(ev swarm.DaemonEvent) {
			mu2.Lock()
			events2 = append(events2, ev.Type)
			mu2.Unlock()
		})
	}()
	time.Sleep(50 * time.Millisecond)

	var pending []swarm.HITLMessage
	if err := client.Call(context.Background(), "swarm.hitl", map[string]any{
		"swarmId": snap.SwarmID,
	}, &pending); err != nil {
		t.Fatalf("swarm.hitl: %v", err)
	}
	if len(pending) != 1 || pending[0].Summary != "Delivered offline" || pending[0].Delivered {
		t.Fatalf("unexpected pending HITL inbox: %+v", pending)
	}

	if err := client.Call(context.Background(), "swarm.hitl.ack", map[string]any{
		"swarmId": snap.SwarmID,
		"upToSeq": pending[0].Seq,
	}, nil); err != nil {
		t.Fatalf("swarm.hitl.ack: %v", err)
	}

	pending = nil
	if err := client.Call(context.Background(), "swarm.hitl", map[string]any{
		"swarmId": snap.SwarmID,
	}, &pending); err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected empty pending inbox after ack, got %+v", pending)
	}

	// Confirm second SSE client receives live swarm.hitl & watchdog.updated events.
	_ = mcpCallTool(t, d.MCPURL(), soTok, "swarm_report_hitl", map[string]any{
		"kind":    swarm.HITLKindUpdate,
		"summary": "Live update after reconnect",
	})
	waitFor(t, 2*time.Second, "second SSE client receives swarm.hitl", func() bool {
		mu2.Lock()
		defer mu2.Unlock()
		return slices.Contains(events2, "swarm.hitl") && slices.Contains(events2, "watchdog.updated")
	})
}

func TestFullFiveTierHandshakeAndRBAC(t *testing.T) {
	repoDir := initTestGitRepo(t)
	ff := newFakeFactory()
	d, client, reflDir := newTestDaemon(t, ff)

	// 1. Create swarm with autoStart (default true) -> seeds swarm-orch, hw-watchdog (lazy), merge-<repo>.
	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":     "Five Tier Handshake",
		"repoPaths": []string{repoDir},
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}
	var resolverName string
	hasOrch, hasWD := false, false
	for _, m := range snap.Members {
		switch m.Role {
		case swarm.RoleSwarmOrchestrator:
			hasOrch = true
		case swarm.RoleHardwareWatchdog:
			hasWD = true
		case swarm.RoleMergeResolver:
			resolverName = m.Name
		}
	}
	if !hasOrch || !hasWD || resolverName == "" {
		t.Fatalf("expected seeded swarm-orch, hw-watchdog, and merge-resolver; got %+v", snap.Members)
	}
	if slices.Contains(ff.startedNames(), "hw-watchdog") {
		t.Fatal("hw-watchdog must stay lazy (not started) on swarm.create")
	}

	// Also verify swarm.create result decodes into SwarmMeta (cmd/apex/swarm.go compatibility).
	var metaCompat swarm.SwarmMeta
	rawSnap, _ := json.Marshal(snap)
	if err := json.Unmarshal(rawSnap, &metaCompat); err != nil || metaCompat.SwarmID != snap.SwarmID || !metaCompat.Live {
		t.Fatalf("SwarmSnapshot must be JSON-compatible with SwarmMeta: err=%v meta=%+v", err, metaCompat)
	}

	// 2. HITL submits request -> creates FeatureTask and wakes swarm-orch.
	var ft swarm.FeatureTask
	if err := client.Call(context.Background(), "swarm.request", map[string]any{
		"swarmId":  snap.SwarmID,
		"prompt":   "Add persistent telemetry endpoint",
		"repoPath": repoDir,
		"tier":     "deep",
	}, &ft); err != nil {
		t.Fatalf("swarm.request: %v", err)
	}
	waitFor(t, 2*time.Second, "swarm-orch woken by swarm.request", func() bool {
		fs := ff.get("swarm-orch")
		return fs != nil && len(fs.receivedPrompts()) > 0
	})
	if slices.Contains(ff.startedNames(), "hw-watchdog") {
		t.Fatal("hw-watchdog must remain lazy during swarm.request")
	}

	// 3. Swarm Orchestrator spawns Feature Orchestrator (mainline comb worktree).
	soTok, _ := d.Runner().MemberToken(snap.SwarmID, "swarm-orch")
	foRes := mcpCallTool(t, d.MCPURL(), soTok, "swarm_member_add", map[string]any{
		"name":      "fo-" + ft.ID,
		"role":      swarm.RoleFeatureOrchestrator,
		"brief":     "Own " + ft.ID,
		"repoPath":  repoDir,
		"featureId": ft.ID,
	})
	if foRes.IsError {
		t.Fatalf("swarm-orch spawn feature-orchestrator failed: %+v", foRes)
	}
	var foMember swarm.Member
	_ = json.Unmarshal([]byte(foRes.Content[0].Text), &foMember)
	if foMember.Branch != "swarm/"+ft.ID {
		t.Fatalf("expected feature branch swarm/%s, got %q", ft.ID, foMember.Branch)
	}
	foTok, _ := d.Runner().MemberToken(snap.SwarmID, foMember.Name)

	// Feature orchestrator MUST NOT be allowed to spawn non-worker roles.
	denyRole := mcpCallTool(t, d.MCPURL(), foTok, "swarm_member_add", map[string]any{
		"name":  "rogue-mr",
		"role":  swarm.RoleMergeResolver,
		"brief": "should fail",
	})
	if !denyRole.IsError || !strings.Contains(strings.ToLower(denyRole.Content[0].Text), "permission denied") {
		t.Fatalf("expected feature-orchestrator spawning merge-resolver to be denied, got %+v", denyRole)
	}

	// 4. Feature Orchestrator spawns Swarm Worker (isolated worktree).
	wRes := mcpCallTool(t, d.MCPURL(), foTok, "swarm_member_add", map[string]any{
		"name":     "w-impl",
		"role":     swarm.RoleSwarmWorker,
		"brief":    "Implement endpoint",
		"repoPath": repoDir,
	})
	if wRes.IsError {
		t.Fatalf("feature-orchestrator spawn worker failed: %+v", wRes)
	}
	var wMember swarm.Member
	_ = json.Unmarshal([]byte(wRes.Content[0].Text), &wMember)
	if wMember.WorktreePath == "" || wMember.WorktreePath == repoDir {
		t.Fatalf("expected isolated git worktree for worker, got %q", wMember.WorktreePath)
	}
	if _, err := os.Stat(wMember.WorktreePath); err != nil {
		t.Fatalf("worker worktree does not exist: %v", err)
	}
	wTok, _ := d.Runner().MemberToken(snap.SwarmID, "w-impl")

	// 5. Verify STRICT server-side MCP RBAC for swarm-worker in BOTH tools/list and tools/call.
	listRaw, rpcErr, _ := mcpCall(t, d.MCPURL(), wTok, "tools/list", map[string]any{})
	if rpcErr != nil {
		t.Fatalf("worker tools/list: %+v", rpcErr)
	}
	var listResp struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(listRaw, &listResp); err != nil {
		t.Fatal(err)
	}
	gotTools := make([]string, len(listResp.Tools))
	for i, td := range listResp.Tools {
		gotTools[i] = td.Name
	}
	slices.Sort(gotTools)
	wantCommon := append([]string(nil), commonMCPTools...)
	slices.Sort(wantCommon)
	if !slices.Equal(gotTools, wantCommon) {
		t.Fatalf("worker tools/list = %v, want strictly common %v", gotTools, wantCommon)
	}

	forbiddenForWorker := []struct {
		name string
		args map[string]any
	}{
		{"swarm_member_add", map[string]any{"name": "x", "role": swarm.RoleSwarmWorker, "brief": "no"}},
		{"swarm_member_retire", map[string]any{"name": "swarm-orch"}},
		{"swarm_spawn_subagent", map[string]any{"brief": "no subagents"}},
		{"swarm_feature_create", map[string]any{"title": "no"}},
		{"swarm_merge_submit", map[string]any{"featureId": ft.ID}},
		{"swarm_merge_verdict", map[string]any{"mrId": "mr-001", "status": "approved", "reason": "no"}},
		{"swarm_watchdog_decide", map[string]any{"requestId": "hw-001", "status": "approved"}},
		{"swarm_report_hitl", map[string]any{"summary": "no"}},
	}
	for _, tc := range forbiddenForWorker {
		denied := mcpCallTool(t, d.MCPURL(), wTok, tc.name, tc.args)
		if !denied.IsError || !strings.Contains(strings.ToLower(denied.Content[0].Text), "permission denied") {
			t.Fatalf("worker calling %s MUST be denied, got %+v", tc.name, denied)
		}
	}

	// 6. Worker writes reflection, posts completion mentioning @fo, and retires (worktree cleaned up, swarm stays live!).
	reflRes := mcpCallTool(t, d.MCPURL(), wTok, "swarm_reflect", map[string]any{
		"summary":          "Implemented endpoint cleanly",
		"wentRight":        []string{"isolated worktree worked"},
		"toolingProposals": []string{"auto-format board summaries"},
	})
	if reflRes.IsError {
		t.Fatalf("worker swarm_reflect failed: %+v", reflRes)
	}
	postRes := mcpCallTool(t, d.MCPURL(), wTok, "swarm_post", map[string]any{
		"text": "@" + foMember.Name + " slice complete",
	})
	if postRes.IsError {
		t.Fatalf("worker swarm_post failed: %+v", postRes)
	}

	var retired swarm.Member
	if err := client.Call(context.Background(), "swarm.member.retire", map[string]any{
		"swarmId":    snap.SwarmID,
		"name":       "w-impl",
		"reflection": "Worker sign-off summary",
	}, &retired); err != nil {
		t.Fatalf("swarm.member.retire: %v", err)
	}
	if !retired.Killed {
		t.Fatalf("expected retired worker killed=true")
	}
	if _, err := os.Stat(wMember.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed worker worktree to be removed, stat err=%v", err)
	}

	// Verify swarm is still live (elastic!).
	var midSnap swarm.SwarmSnapshot
	_ = client.Call(context.Background(), "swarm.get", map[string]any{"swarmId": snap.SwarmID}, &midSnap)
	if !midSnap.Live {
		t.Fatal("retiring a worker must NEVER auto-conclude the swarm")
	}

	// 7. Feature Orchestrator submits MR -> wakes Merge Resolver.
	mrRes := mcpCallTool(t, d.MCPURL(), foTok, "swarm_merge_submit", map[string]any{
		"featureId":  ft.ID,
		"branch":     foMember.Branch,
		"baseBranch": "main",
	})
	if mrRes.IsError {
		t.Fatalf("swarm_merge_submit failed: %+v", mrRes)
	}
	var mr swarm.MergeRequest
	_ = json.Unmarshal([]byte(mrRes.Content[0].Text), &mr)
	if mr.Status != swarm.MergeStatusReviewing || mr.ResolverName != resolverName {
		t.Fatalf("unexpected MR state: %+v (want resolver %s)", mr, resolverName)
	}
	waitFor(t, 2*time.Second, "merge resolver woken", func() bool {
		fs := ff.get(resolverName)
		return fs != nil && len(fs.receivedPrompts()) > 0
	})

	// 8. Merge Resolver spawns diagnostic subagent (ALLOWED!) and renders approved verdict.
	mrTok, _ := d.Runner().MemberToken(snap.SwarmID, resolverName)
	diagRes := mcpCallTool(t, d.MCPURL(), mrTok, "swarm_spawn_subagent", map[string]any{
		"brief": "check CI conflict status",
	})
	if diagRes.IsError {
		t.Fatalf("merge-resolver swarm_spawn_subagent MUST be allowed, got %+v", diagRes)
	}
	if !strings.Contains(diagRes.Content[0].Text, "diag-ok") {
		t.Fatalf("unexpected diagnostic subagent response: %+v", diagRes)
	}

	verdRes := mcpCallTool(t, d.MCPURL(), mrTok, "swarm_merge_verdict", map[string]any{
		"mrId":        mr.ID,
		"status":      swarm.MergeStatusApproved,
		"reason":      "tests & precommit green",
		"mergeCommit": "abc123def",
	})
	if verdRes.IsError {
		t.Fatalf("swarm_merge_verdict failed: %+v", verdRes)
	}

	// 9. Feature Orchestrator closes task + writes reflection -> wakes Swarm Orchestrator.
	foRefl := mcpCallTool(t, d.MCPURL(), foTok, "swarm_reflect", map[string]any{
		"summary": "Feature merged smoothly",
	})
	if foRefl.IsError {
		t.Fatalf("feature-orchestrator swarm_reflect failed: %+v", foRefl)
	}
	var foReflEntry reflection.Reflection
	_ = json.Unmarshal([]byte(foRefl.Content[0].Text), &foReflEntry)

	compRes := mcpCallTool(t, d.MCPURL(), foTok, "swarm_feature_complete", map[string]any{
		"featureId":    ft.ID,
		"summary":      "Telemetry endpoint merged",
		"reflectionId": foReflEntry.ID,
	})
	if compRes.IsError {
		t.Fatalf("swarm_feature_complete failed: %+v", compRes)
	}

	// 10. Swarm Orchestrator reports summary to HITL.
	hitlRes := mcpCallTool(t, d.MCPURL(), soTok, "swarm_report_hitl", map[string]any{
		"kind":      swarm.HITLKindCompleted,
		"featureId": ft.ID,
		"summary":   "Telemetry endpoint ready on main",
	})
	if hitlRes.IsError {
		t.Fatalf("swarm_report_hitl failed: %+v", hitlRes)
	}

	// Verify swarm stays live (elastic!), reflections persisted LF-only.
	var finalSnap swarm.SwarmSnapshot
	_ = client.Call(context.Background(), "swarm.get", map[string]any{"swarmId": snap.SwarmID}, &finalSnap)
	if !finalSnap.Live {
		t.Fatal("swarm must stay live after feature completion (elastic lifecycle)")
	}
	if len(finalSnap.Features) != 1 || finalSnap.Features[0].Status != swarm.FeatureStatusCompleted {
		t.Fatalf("expected completed feature, got %+v", finalSnap.Features)
	}
	entries, err := os.ReadDir(reflDir)
	if err != nil || len(entries) < 2 {
		t.Fatalf("expected >= 2 reflections in %s, err=%v count=%d", reflDir, err, len(entries))
	}
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(reflDir, e.Name()))
		if bytes.Contains(data, []byte("\r")) {
			t.Fatalf("reflection %s contains CRLF/CR", e.Name())
		}
	}
}

func TestHardwareWatchdogThrottlingAndToolRBAC(t *testing.T) {
	repoDir := initTestGitRepo(t)
	ff := newFakeFactory()
	var (
		ramMu   sync.Mutex
		freeRAM = 1.0 // 97% used -> THROTTLED!
	)
	d, client, _ := newTestDaemon(t, ff, func(cfg *Config) {
		cfg.WatchdogOptions = []swarm.WatchdogOption{
			swarm.WithCPUCount(8),
			swarm.WithProbes(
				func() (float64, float64, float64) { return 1.0, 1.0, 1.0 },
				func() (float64, float64) {
					ramMu.Lock()
					defer ramMu.Unlock()
					return freeRAM, 32.0
				},
				func(string) (float64, float64) { return 100.0, 500.0 },
				func(string) (int, int, map[string]string) { return 0, 0, nil },
			),
		}
	})

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":     "Watchdog Test",
		"repoPaths": []string{repoDir},
	}, &snap); err != nil {
		t.Fatal(err)
	}

	// Attempt to spawn a worktree worker while RAM is throttled -> MUST fail!
	err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId":  snap.SwarmID,
		"name":     "w-throttled",
		"role":     swarm.RoleSwarmWorker,
		"brief":    "should be blocked",
		"repoPath": repoDir,
	}, nil)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "watchdog denied") {
		t.Fatalf("expected watchdog admission denial under RAM pressure, got %v", err)
	}

	// Recover RAM headroom -> worker spawns cleanly.
	ramMu.Lock()
	freeRAM = 24.0
	ramMu.Unlock()

	var w swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId":  snap.SwarmID,
		"name":     "w-ok",
		"role":     swarm.RoleSwarmWorker,
		"brief":    "request gpu wrapper",
		"repoPath": repoDir,
	}, &w); err != nil {
		t.Fatalf("expected worker spawn after recovery, got %v", err)
	}

	// Worker requests hardware tool via MCP -> wakes hw-watchdog lazily!
	wTok, _ := d.Runner().MemberToken(snap.SwarmID, "w-ok")
	reqRes := mcpCallTool(t, d.MCPURL(), wTok, "swarm_hardware_request", map[string]any{
		"toolName": "gpu-bench-wrapper",
		"purpose":  "serialized benchmark run",
		"pool":     "gpu",
	})
	if reqRes.IsError {
		t.Fatalf("swarm_hardware_request failed: %+v", reqRes)
	}
	var hwReq swarm.HardwareToolRequest
	_ = json.Unmarshal([]byte(reqRes.Content[0].Text), &hwReq)

	waitFor(t, 2*time.Second, "hw-watchdog lazily woken on tool request", func() bool {
		fs := ff.get("hw-watchdog")
		return fs != nil && len(fs.receivedPrompts()) > 0
	})

	// Non-watchdog roles MUST be denied approval via RPC.
	for _, role := range []string{swarm.RoleSwarmWorker, swarm.RoleFeatureOrchestrator, swarm.RoleMergeResolver, swarm.RoleSwarmOrchestrator} {
		err := client.Call(context.Background(), "watchdog.tool.decide", map[string]any{
			"swarmId":   snap.SwarmID,
			"requestId": hwReq.ID,
			"actorRole": role,
			"status":    swarm.ToolRequestApproved,
		}, nil)
		if err == nil {
			t.Fatalf("role %s MUST NOT be permitted to approve hardware tool requests", role)
		}
	}

	// hw-watchdog approves via MCP.
	wdTok, _ := d.Runner().MemberToken(snap.SwarmID, "hw-watchdog")
	decRes := mcpCallTool(t, d.MCPURL(), wdTok, "swarm_watchdog_decide", map[string]any{
		"requestId": hwReq.ID,
		"status":    swarm.ToolRequestApproved,
		"note":      "wrapper verified safe",
	})
	if decRes.IsError {
		t.Fatalf("hw-watchdog approval failed: %+v", decRes)
	}
	var decided swarm.HardwareToolRequest
	_ = json.Unmarshal([]byte(decRes.Content[0].Text), &decided)
	if decided.Status != swarm.ToolRequestApproved {
		t.Fatalf("expected approved, got %+v", decided)
	}
}

func TestQuotaTierFailoverAnd429Feedback(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	// Record 429 cooldown on claude/sonnet and claude/opus.
	// Per TOS isolation, quota routing MUST stay strictly within the requested provider (claude)
	// and never silently swap to agy/codex.
	d.Quota().RecordRateLimit(quota.HarnessClaude, quota.DefaultAccountID, "sonnet", 5*time.Minute, "429 rate limit")
	d.Quota().RecordRateLimit(quota.HarnessClaude, quota.DefaultAccountID, "opus", 5*time.Minute, "429 overloaded")

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":            "Per-Provider Quota",
		"preferredHarness": "claude",
	}, &snap); err != nil {
		t.Fatal(err)
	}

	var stdWorker swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "w-std",
		"role":    swarm.RoleSwarmWorker,
		"tier":    "standard",
		"brief":   "run standard task",
	}, &stdWorker); err != nil {
		t.Fatal(err)
	}
	if stdWorker.Harness != quota.HarnessClaude || quota.NormalizeModelFamily(stdWorker.Harness, stdWorker.Model) != "sonnet" {
		t.Fatalf("expected standard member to stay strictly on claude/sonnet (no cross-provider swap), got %s/%s", stdWorker.Harness, stdWorker.Model)
	}

	// Explicit security tier on claude MUST resolve to fable (not mythos).
	var secMember swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "fo-sec",
		"role":    swarm.RoleFeatureOrchestrator,
		"tier":    "security",
		"brief":   "run security review",
	}, &secMember); err != nil {
		t.Fatal(err)
	}
	if secMember.Harness != quota.HarnessClaude || quota.NormalizeModelFamily(secMember.Harness, secMember.Model) != "fable" {
		t.Fatalf("expected claude security -> fable, got %s/%s", secMember.Harness, secMember.Model)
	}

	// Explicit agy harness stays on agy/neon for deep tier.
	var deepAgy swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "fo-deep",
		"role":    swarm.RoleFeatureOrchestrator,
		"harness": "agy",
		"tier":    "deep",
		"brief":   "run deep task on agy",
	}, &deepAgy); err != nil {
		t.Fatal(err)
	}
	if deepAgy.Harness != quota.HarnessAgy || quota.NormalizeModelFamily(deepAgy.Harness, deepAgy.Model) != "neon" {
		t.Fatalf("expected agy deep -> agy/neon, got %s/%s", deepAgy.Harness, deepAgy.Model)
	}

	// Verify 429 error returned by session Prompt automatically feeds back into quota.Store cooldown.
	ff.mu.Lock()
	ff.onPrompt = func(spec MemberSpec, _ string, _ SessionCallbacks) (string, error) {
		if spec.Name == "w-rate" {
			return "", errors.New("HTTP 429: too many requests / rate limit exceeded")
		}
		return "end_turn", nil
	}
	ff.mu.Unlock()

	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "w-rate",
		"role":    swarm.RoleSwarmWorker,
		"harness": "codex",
		"model":   "default",
		"brief":   "trigger 429",
	}, nil); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, "codex cooldown recorded from prompt 429 error", func() bool {
		qs := d.Quota().Snapshot()
		for _, a := range qs.Accounts {
			if a.Harness == quota.HarnessCodex && a.Status == quota.StatusCooldown {
				return true
			}
		}
		return false
	})
}

func TestExplicitConcludeStopsSessionsPreservesHistory(t *testing.T) {
	ff := newFakeFactory()
	d, client, reflDir := newTestDaemon(t, ff)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title": "Conclude Test",
	}, &snap); err != nil {
		t.Fatal(err)
	}

	var w swarm.Member
	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "w-run",
		"role":    swarm.RoleSwarmWorker,
		"brief":   "active work",
	}, &w); err != nil {
		t.Fatal(err)
	}
	wTok, ok := d.Runner().MemberToken(snap.SwarmID, "w-run")
	if !ok {
		t.Fatal("missing worker token")
	}

	if err := client.Call(context.Background(), "swarm.post", map[string]any{
		"swarmId": snap.SwarmID,
		"agent":   "hitl",
		"text":    "Final milestone reached",
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Write a sign-off reflection before concluding.
	var reflEntry reflection.Reflection
	if err := client.Call(context.Background(), "reflection.write", map[string]any{
		"entry": reflection.Reflection{
			SwarmID:   snap.SwarmID,
			Role:      reflection.RoleSwarmOrchestrator,
			AgentName: "swarm-orch",
			Summary:   "Concluding cleanly",
		},
	}, &reflEntry); err != nil {
		t.Fatal(err)
	}

	var meta swarm.SwarmMeta
	if err := client.Call(context.Background(), "swarm.conclude", map[string]any{
		"swarmId":      snap.SwarmID,
		"reflectionId": reflEntry.ID,
	}, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Live || meta.ConcludedAt == "" || meta.ArchivedAt == "" || meta.ArchivePath == "" || meta.ReflectionID != reflEntry.ID {
		t.Fatalf("unexpected concluded meta: %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(meta.ArchivePath, "transcript.md")); err != nil {
		t.Fatalf("expected archived transcript.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(meta.ArchivePath, "member_logs", "w-run.jsonl")); err != nil {
		t.Fatalf("expected archived member log for w-run: %v", err)
	}
	var activeList []swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.list", nil, &activeList); err != nil {
		t.Fatal(err)
	}
	if len(activeList) != 0 {
		t.Fatalf("expected concluded swarm removed from swarm.list, got %d", len(activeList))
	}
	var archivedList []swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.archived.list", nil, &archivedList); err != nil {
		t.Fatal(err)
	}
	if len(archivedList) != 1 || archivedList[0].SwarmID != snap.SwarmID {
		t.Fatalf("expected concluded swarm in swarm.archived.list, got %+v", archivedList)
	}

	fs := ff.get("w-run")
	if fs == nil || !fs.isClosed() {
		t.Fatal("expected active member session to be closed on swarm.conclude")
	}

	// Revoked MCP token must now return 401.
	_, _, code := mcpCall(t, d.MCPURL(), wTok, "tools/list", map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected revoked token after conclude to return 401, got %d", code)
	}

	// Board history and reflections remain intact.
	var posts []swarm.BoardPost
	if err := client.Call(context.Background(), "swarm.board", map[string]any{
		"swarmId": snap.SwarmID,
	}, &posts); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 1 || posts[0].Text != "Final milestone reached" {
		t.Fatalf("expected board history preserved, got %+v", posts)
	}
	var refls []reflection.Reflection
	if err := client.Call(context.Background(), "reflection.list", map[string]any{
		"swarmId": snap.SwarmID,
	}, &refls); err != nil {
		t.Fatal(err)
	}
	if len(refls) != 1 || refls[0].ID != reflEntry.ID {
		t.Fatalf("expected reflection preserved in %s, got %+v", reflDir, refls)
	}
}

func TestMCPToolsCallAcceptsMetaAndRolePreambleInjectedOnce(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title": "Meta & Preamble Test",
	}, &snap); err != nil {
		t.Fatal(err)
	}

	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "w-meta",
		"role":    swarm.RoleSwarmWorker,
		"brief":   "first turn task",
	}, nil); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, "worker receives first prompt", func() bool {
		fs := ff.get("w-meta")
		return fs != nil && len(fs.receivedPrompts()) >= 1
	})

	// Second wake should NOT repeat the <apex_swarm_role> preamble.
	if err := d.Runner().WakeMember(snap.SwarmID, "w-meta", "follow-up ping"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "worker receives second prompt", func() bool {
		fs := ff.get("w-meta")
		return fs != nil && len(fs.receivedPrompts()) >= 2
	})

	prompts := ff.get("w-meta").receivedPrompts()
	if !strings.Contains(prompts[0], "<apex_swarm_role>") || !strings.Contains(prompts[0], "first turn task") {
		t.Fatalf("expected first prompt to contain role preamble and brief, got: %q", prompts[0])
	}
	if strings.Contains(prompts[1], "<apex_swarm_role>") || prompts[1] != "follow-up ping" {
		t.Fatalf("expected second prompt to omit role preamble, got: %q", prompts[1])
	}

	// MCP tools/call with standard MCP 2025 _meta field must succeed.
	tok, ok := d.Runner().MemberToken(snap.SwarmID, "w-meta")
	if !ok {
		t.Fatal("missing worker token")
	}
	res, rpcErr, code := mcpCall(t, d.MCPURL(), tok, "tools/call", map[string]any{
		"name":      "swarm_status",
		"arguments": map[string]any{},
		"_meta":     map[string]any{"progressToken": "p-swarm-1"},
	})
	if code != http.StatusOK || rpcErr != nil {
		t.Fatalf("expected tools/call with _meta to succeed, got code=%d err=%+v res=%s", code, rpcErr, string(res))
	}
}

func TestMatchSwarmConfigOptionValue(t *testing.T) {
	opt := &acp.ConfigOption{
		ID:       "model",
		Category: "model",
		Options: []acp.ConfigOptionValue{
			{Value: "MODEL_NEON_HIGH", Name: "Gemini Neon (High)"},
			{Value: "MODEL_HELIUM_LOW", Name: "Gemini Helium (Low)"},
		},
	}
	if got := matchSwarmConfigOptionValue(opt, "Gemini Neon (High)"); got != "MODEL_NEON_HIGH" {
		t.Fatalf("expected MODEL_NEON_HIGH, got %q", got)
	}
	if got := matchSwarmConfigOptionValue(opt, "Gemini Helium (Medium)"); got != "MODEL_HELIUM_LOW" {
		t.Fatalf("expected base fallback MODEL_HELIUM_LOW, got %q", got)
	}
}

func TestLazyMembersDefaultMentionsOnly(t *testing.T) {
	repoDir := initTestGitRepo(t)
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":     "Lazy MentionsOnly Test",
		"repoPaths": []string{repoDir},
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}

	var resolverName string
	foundOrch, foundWD := false, false
	for _, m := range snap.Members {
		switch m.Role {
		case swarm.RoleSwarmOrchestrator:
			foundOrch = true
			if !m.MentionsOnly {
				t.Fatalf("seeded %s must default to MentionsOnly=true, got %+v", m.Name, m)
			}
		case swarm.RoleHardwareWatchdog:
			foundWD = true
			if !m.MentionsOnly {
				t.Fatalf("seeded %s must default to MentionsOnly=true, got %+v", m.Name, m)
			}
		case swarm.RoleMergeResolver:
			resolverName = m.Name
			if !m.MentionsOnly {
				t.Fatalf("seeded %s must default to MentionsOnly=true, got %+v", m.Name, m)
			}
		}
	}
	if !foundOrch || !foundWD || resolverName == "" {
		t.Fatalf("expected swarm-orch, hw-watchdog, and merge-* members; got %+v", snap.Members)
	}

	// Verify RegisterLazyMember directly creates new lazy member with MentionsOnly=true
	// and returns existing non-killed members untouched.
	extra, created, err := d.Runner().RegisterLazyMember(snap.SwarmID, "merge-extra", swarm.RoleMergeResolver, repoDir, "")
	if err != nil {
		t.Fatalf("RegisterLazyMember(merge-extra): %v", err)
	}
	if !created || !extra.MentionsOnly {
		t.Fatalf("expected newly seeded merge-extra with created=true and MentionsOnly=true, got created=%v member=%+v", created, extra)
	}
	if _, err := d.Store().SetMemberWait(snap.SwarmID, "merge-extra", 2, false); err != nil {
		t.Fatalf("SetMemberWait(merge-extra): %v", err)
	}
	existing, created, err := d.Runner().RegisterLazyMember(snap.SwarmID, "merge-extra", swarm.RoleMergeResolver, repoDir, "")
	if err != nil {
		t.Fatalf("RegisterLazyMember existing: %v", err)
	}
	if created || existing.MentionsOnly || existing.WaitSince != 2 {
		t.Fatalf("expected existing merge-extra returned as-is (created=false, MentionsOnly=false, WaitSince=2), got created=%v member=%+v", created, existing)
	}

	// A non-mentioned board post must NOT wake idle hw-watchdog or merge-*.
	var postRes swarm.PostResult
	if err := client.Call(context.Background(), "swarm.post", map[string]any{
		"swarmId": snap.SwarmID,
		"agent":   "hitl",
		"text":    "general progress update without mentions",
	}, &postRes); err != nil {
		t.Fatalf("swarm.post non-mentioned: %v", err)
	}
	for _, idleName := range []string{"swarm-orch", "hw-watchdog", resolverName} {
		if slices.Contains(postRes.WakeTargets, idleName) {
			t.Fatalf("non-mentioned post must not wake %s, got wakeTargets=%v", idleName, postRes.WakeTargets)
		}
	}
	time.Sleep(50 * time.Millisecond)
	for _, idleName := range []string{"swarm-orch", "hw-watchdog", resolverName} {
		if slices.Contains(ff.startedNames(), idleName) {
			t.Fatalf("non-mentioned post must not start idle %s, started=%v", idleName, ff.startedNames())
		}
	}

	// An explicit @hw-watchdog mention MUST still wake hw-watchdog.
	var mentionRes swarm.PostResult
	if err := client.Call(context.Background(), "swarm.post", map[string]any{
		"swarmId": snap.SwarmID,
		"agent":   "hitl",
		"text":    "@hw-watchdog please check status",
	}, &mentionRes); err != nil {
		t.Fatalf("swarm.post mentioned: %v", err)
	}
	if !slices.Contains(mentionRes.WakeTargets, "hw-watchdog") {
		t.Fatalf("expected @hw-watchdog in wakeTargets, got %v", mentionRes.WakeTargets)
	}
	waitFor(t, 2*time.Second, "hw-watchdog woken by explicit mention", func() bool {
		fs := ff.get("hw-watchdog")
		return fs != nil && len(fs.receivedPrompts()) > 0
	})
}

func TestSwarmWaitMidTurnPreservesWorkingState(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseMu sync.Mutex

	ff := newFakeFactory()
	ff.onPrompt = func(spec MemberSpec, _ string, _ SessionCallbacks) (string, error) {
		if spec.Name == "w-busy" {
			entered <- struct{}{}
			releaseMu.Lock()
			ch := release
			releaseMu.Unlock()
			<-ch
		}
		return "end_turn", nil
	}
	d, client, _ := newTestDaemon(t, ff)

	var snap swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title": "Mid-Turn Wait Test",
	}, &snap); err != nil {
		t.Fatalf("swarm.create: %v", err)
	}

	if d.Runner().IsMemberBusy(snap.SwarmID, "no-such-member") {
		t.Fatal("expected IsMemberBusy=false for unknown member")
	}

	if err := client.Call(context.Background(), "swarm.member.add", map[string]any{
		"swarmId": snap.SwarmID,
		"name":    "w-busy",
		"role":    swarm.RoleSwarmWorker,
		"brief":   "hold turn open",
	}, nil); err != nil {
		t.Fatalf("swarm.member.add: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for w-busy to enter prompt")
	}
	waitFor(t, 2*time.Second, "w-busy marked busy and working", func() bool {
		if !d.Runner().IsMemberBusy(snap.SwarmID, "w-busy") {
			return false
		}
		m := d.lookupMember(snap.SwarmID, "w-busy")
		return m != nil && m.State == swarm.MemberStateWorking
	})

	tok, ok := d.Runner().MemberToken(snap.SwarmID, "w-busy")
	if !ok {
		t.Fatal("missing w-busy token")
	}

	// Mid-turn swarm_wait (mentionsOnly omitted -> default true) must record WaitSince/MentionsOnly/LastReadSeq
	// while keeping State == working.
	res := mcpCallTool(t, d.MCPURL(), tok, "swarm_wait", map[string]any{
		"since": 5,
	})
	if res.IsError {
		t.Fatalf("mid-turn swarm_wait failed: %+v", res)
	}
	var midResp swarm.Member
	if err := json.Unmarshal([]byte(res.Content[0].Text), &midResp); err != nil {
		t.Fatalf("decode swarm_wait response: %v", err)
	}
	if midResp.Task != "" || midResp.Name != "w-busy" || midResp.State != swarm.MemberStateWorking || midResp.WaitSince != 5 || !midResp.MentionsOnly || midResp.LastReadSeq != 5 {
		t.Fatalf("unexpected mid-turn swarm_wait member: %+v", midResp)
	}
	storedMid := d.lookupMember(snap.SwarmID, "w-busy")
	if storedMid == nil || storedMid.State != swarm.MemberStateWorking || storedMid.WaitSince != 5 || !storedMid.MentionsOnly || storedMid.LastReadSeq != 5 {
		t.Fatalf("unexpected stored mid-turn member: %+v", storedMid)
	}

	// Release the first turn -> runDeliveryLoop transitions working -> waiting while keeping WaitSince/MentionsOnly intact.
	close(release)
	waitFor(t, 2*time.Second, "w-busy transitions to waiting after turn end", func() bool {
		if d.Runner().IsMemberBusy(snap.SwarmID, "w-busy") {
			return false
		}
		m := d.lookupMember(snap.SwarmID, "w-busy")
		return m != nil && m.State == swarm.MemberStateWaiting
	})
	afterTurn1 := d.lookupMember(snap.SwarmID, "w-busy")
	if afterTurn1 == nil || afterTurn1.State != swarm.MemberStateWaiting || afterTurn1.WaitSince != 5 || !afterTurn1.MentionsOnly || afterTurn1.LastReadSeq != 5 {
		t.Fatalf("expected WaitSince=5, MentionsOnly=true, LastReadSeq=5 preserved after turn completion, got %+v", afterTurn1)
	}

	// Second turn: verify negative since clamping and explicit mentionsOnly=false while busy.
	releaseMu.Lock()
	release = make(chan struct{})
	release2 := release
	releaseMu.Unlock()

	if err := d.Runner().WakeMember(snap.SwarmID, "w-busy", "second turn"); err != nil {
		t.Fatalf("WakeMember: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for w-busy second turn")
	}
	waitFor(t, 2*time.Second, "w-busy working on second turn", func() bool {
		m := d.lookupMember(snap.SwarmID, "w-busy")
		return d.Runner().IsMemberBusy(snap.SwarmID, "w-busy") && m != nil && m.State == swarm.MemberStateWorking
	})

	res2 := mcpCallTool(t, d.MCPURL(), tok, "swarm_wait", map[string]any{
		"since":        -3,
		"mentionsOnly": false,
	})
	if res2.IsError {
		t.Fatalf("second mid-turn swarm_wait failed: %+v", res2)
	}
	storedMid2 := d.lookupMember(snap.SwarmID, "w-busy")
	if storedMid2 == nil || storedMid2.State != swarm.MemberStateWorking || storedMid2.WaitSince != 0 || storedMid2.MentionsOnly || storedMid2.LastReadSeq != 5 {
		t.Fatalf("unexpected second stored mid-turn member: %+v", storedMid2)
	}

	close(release2)
	waitFor(t, 2*time.Second, "w-busy waiting after second turn", func() bool {
		m := d.lookupMember(snap.SwarmID, "w-busy")
		return !d.Runner().IsMemberBusy(snap.SwarmID, "w-busy") && m != nil && m.State == swarm.MemberStateWaiting
	})
	afterTurn2 := d.lookupMember(snap.SwarmID, "w-busy")
	if afterTurn2 == nil || afterTurn2.State != swarm.MemberStateWaiting || afterTurn2.WaitSince != 0 || afterTurn2.MentionsOnly || afterTurn2.LastReadSeq != 5 {
		t.Fatalf("expected WaitSince=0, MentionsOnly=false, LastReadSeq=5 preserved after second turn, got %+v", afterTurn2)
	}
}

func TestDaemonOneSwarmPerTUIAndCheckpointArchiveResetsIdleCore(t *testing.T) {
	ff := newFakeFactory()
	d, client, _ := newTestDaemon(t, ff)

	var first swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":        "TUI Swarm 1",
		"rootThreadId": "t-tui-99",
	}, &first); err != nil {
		t.Fatalf("swarm.create first: %v", err)
	}

	// Second concurrent swarm on the same TUI thread must be rejected.
	var second swarm.SwarmSnapshot
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":        "TUI Swarm 2",
		"rootThreadId": "t-tui-99",
	}, &second); err == nil {
		t.Fatalf("expected second live swarm on t-tui-99 to fail, got %+v", second)
	}

	// Wake swarm-orch once so it has an active idle session, then wait for it to finish turning.
	if err := d.Runner().WakeMember(first.SwarmID, "swarm-orch", "initial hello"); err != nil {
		t.Fatalf("WakeMember swarm-orch: %v", err)
	}
	waitFor(t, 2*time.Second, "swarm-orch idle after turn", func() bool {
		sess := ff.get("swarm-orch")
		if sess == nil || len(sess.receivedPrompts()) == 0 || d.Runner().IsMemberBusy(first.SwarmID, "swarm-orch") {
			return false
		}
		m := d.lookupMember(first.SwarmID, "swarm-orch")
		return m != nil && m.State == swarm.MemberStateWaiting
	})
	firstSession := ff.get("swarm-orch")

	// A working turn clears MentionsOnly. Restore it before posting so
	// ordinary board traffic cannot race the quiet checkpoint with a wake.
	if _, err := d.store.SetMemberWait(first.SwarmID, "swarm-orch", 0, true); err != nil {
		t.Fatal(err)
	}

	// Post 8 messages and trigger a forced checkpoint archive retaining 2.
	for i := 1; i <= 8; i++ {
		if err := client.Call(context.Background(), "swarm.post", map[string]any{
			"swarmId": first.SwarmID,
			"agent":   "hitl",
			"text":    fmt.Sprintf("wave msg %d", i),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var cpResp struct {
		Archived   bool                    `json:"archived"`
		Checkpoint swarm.ArchiveCheckpoint `json:"checkpoint"`
	}
	if err := client.Call(context.Background(), "swarm.archive.checkpoint", map[string]any{
		"swarmId":     first.SwarmID,
		"retainPosts": 2,
		"force":       true,
	}, &cpResp); err != nil {
		t.Fatalf("swarm.archive.checkpoint: %v", err)
	}
	if !cpResp.Archived || cpResp.Checkpoint.ArchivedPosts != 6 || cpResp.Checkpoint.ArchivePath == "" {
		t.Fatalf("unexpected checkpoint resp: %+v", cpResp)
	}
	// Idle core session should have been reset so the next wave starts with a fresh context.
	if !firstSession.isClosed() {
		t.Fatal("expected idle swarm-orch session to be reset after quiet wave checkpoint archive")
	}

	// Concluding the swarm frees t-tui-99 to start a new swarm.
	if err := client.Call(context.Background(), "swarm.conclude", map[string]any{
		"swarmId": first.SwarmID,
	}, nil); err != nil {
		t.Fatalf("swarm.conclude: %v", err)
	}
	if err := client.Call(context.Background(), "swarm.create", map[string]any{
		"title":        "TUI Swarm 2 Fresh",
		"rootThreadId": "t-tui-99",
	}, &second); err != nil {
		t.Fatalf("expected swarm.create on t-tui-99 to succeed after concluding first: %v", err)
	}
}

// childFactory starts childSessions and counts how many sessions and turns of a member are live at once.
type childFactory struct {
	mu                 sync.Mutex
	starts             int
	liveSessions       int
	liveTurns          int
	maxSessions        int
	maxTurns           int
	startErr           error
	onStart            func(n int)
	sessions           chan *childSession
	entered, startGate chan struct{} // when set, Start signals entered and then waits for startGate
}

func newChildFactory() *childFactory {
	return &childFactory{sessions: make(chan *childSession, 16)}
}

func (f *childFactory) Start(_ context.Context, spec MemberSpec, cb SessionCallbacks) (MemberSession, error) {
	f.mu.Lock()
	f.starts++
	n, onStart, err, gate := f.starts, f.onStart, f.startErr, f.startGate
	f.mu.Unlock()
	if onStart != nil {
		onStart(n)
	}
	if gate != nil {
		f.entered <- struct{}{}
		<-gate
	}
	if err != nil {
		return nil, err
	}
	s := &childSession{f: f, spec: spec, cb: cb, turns: make(chan *childTurn, 16), cancels: make(chan struct{}, 16), closed: make(chan struct{})}
	f.mu.Lock()
	f.liveSessions++
	f.maxSessions = max(f.maxSessions, f.liveSessions)
	f.mu.Unlock()
	f.sessions <- s
	return s, nil
}

func (f *childFactory) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

func (f *childFactory) assertNoOverlap(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maxTurns > 1 || f.maxSessions > 1 {
		t.Fatalf("overlap: %d turns, %d sessions at once", f.maxTurns, f.maxSessions)
	}
}

// childSession behaves like a real ACP child: a turn runs until the child ends it or its process is closed. Ending the
// prompt's context only makes the caller stop waiting.
type childSession struct {
	f         *childFactory
	spec      MemberSpec
	cb        SessionCallbacks
	turns     chan *childTurn
	cancels   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

type childTurn struct {
	text string
	end  chan string
}

func (s *childSession) Prompt(ctx context.Context, text string) (string, error) {
	select {
	case <-s.closed:
		return "", acp.ErrClosed
	default:
	}
	s.f.mu.Lock()
	s.f.liveTurns++
	s.f.maxTurns = max(s.f.maxTurns, s.f.liveTurns)
	s.f.mu.Unlock()
	turn := &childTurn{text: text, end: make(chan string, 1)}
	done := make(chan string, 1)
	go func() {
		reason := ""
		select {
		case reason = <-turn.end:
		case <-s.closed:
		}
		s.f.mu.Lock()
		s.f.liveTurns--
		s.f.mu.Unlock()
		done <- reason
	}()
	s.turns <- turn
	select {
	case reason := <-done:
		if reason == "" {
			return "", acp.ErrClosed
		}
		return reason, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *childSession) Cancel() error {
	s.cancels <- struct{}{}
	return nil
}

func (s *childSession) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.f.mu.Lock()
		s.f.liveSessions--
		s.f.mu.Unlock()
	})
}

// crash ends the process without the runner asking for it.
func (s *childSession) crash() {
	s.Close()
	s.cb.OnExit(errors.New("exit status 1"))
}

// recv waits for a value that another goroutine is about to send.
func recv[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// newChildDaemon returns a daemon without listeners or watchdog loop, holding one empty swarm.
func newChildDaemon(t *testing.T, f *childFactory) (*Daemon, string) {
	t.Helper()
	d, err := New(Config{StateDir: t.TempDir(), SessionFactory: f, WatchdogOptions: idleHostProbes()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if _, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: "sw"}); err != nil {
		t.Fatal(err)
	}
	return d, "sw"
}

func spawnChild(t *testing.T, d *Daemon, id, name, brief string) {
	t.Helper()
	noWorktree := false
	if _, err := d.runner.SpawnMember(t.Context(), SpawnMemberOpts{
		SwarmID: id, Name: name, Role: swarm.RoleSwarmWorker, Harness: "claude", Model: "fake", Brief: brief, Worktree: &noWorktree,
	}); err != nil {
		t.Fatal(err)
	}
}

func wakeChild(t *testing.T, d *Daemon, id, name, prompt string) {
	t.Helper()
	if err := d.runner.WakeMember(id, name, prompt); err != nil {
		t.Fatal(err)
	}
}

// recordWait stores what a mid-turn swarm_wait stores.
func recordWait(t *testing.T, d *Daemon, id, name string, since int) {
	t.Helper()
	if _, err := d.store.UpdateMember(id, name, func(m *swarm.Member) error {
		m.WaitSince, m.MentionsOnly = since, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func waitParked(t *testing.T, d *Daemon, id, name string) swarm.Member {
	t.Helper()
	waitFor(t, 10*time.Second, name+" parked", func() bool {
		m := d.lookupMember(id, name)
		return m != nil && m.State == swarm.MemberStateWaiting && !d.runner.IsMemberBusy(id, name)
	})
	return *d.lookupMember(id, name)
}

func TestIdleTurnIsCancelledBeforeTheNextOne(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	d.runner.turnIdle, d.runner.cancelGrace = 50*time.Millisecond, time.Hour
	spawnChild(t, d, id, "w", "first")
	s := recv(t, "session", f.sessions)

	first := recv(t, "first turn", s.turns)
	recordWait(t, d, id, "w", 4)
	recv(t, "cancel of the idle turn", s.cancels)
	// The child has not answered the cancel, so its turn still counts as running.
	if m := d.lookupMember(id, "w"); m.State != swarm.MemberStateWorking || !d.runner.IsMemberBusy(id, "w") {
		t.Fatalf("parked while the turn may still run: %+v", m)
	}
	first.end <- "cancelled"
	if m := waitParked(t, d, id, "w"); m.WaitSince != 4 || !m.MentionsOnly {
		t.Fatalf("timeout lost the recorded swarm_wait: %+v", m)
	}

	wakeChild(t, d, id, "w", "second")
	second := recv(t, "second turn", s.turns)
	recv(t, "cancel of the second turn", s.cancels)
	wakeChild(t, d, id, "w", "third")
	wakeChild(t, d, id, "w", "fourth")
	select {
	case turn := <-s.turns:
		t.Fatalf("turn %q started before the cancelled one ended", turn.text)
	default:
	}
	second.end <- "cancelled"
	last := recv(t, "queued turn", s.turns)
	if !strings.Contains(last.text, "third") || !strings.Contains(last.text, "fourth") {
		t.Fatalf("queued prompts lost: %q", last.text)
	}
	last.end <- "end_turn"
	waitParked(t, d, id, "w")
	f.assertNoOverlap(t)
	if n := f.startCount(); n != 1 {
		t.Fatalf("started %d sessions, want 1", n)
	}
}

func TestTurnIgnoringCancelLosesItsSession(t *testing.T) {
	t.Parallel()
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprintf("queued=%v", queued), func(t *testing.T) {
			t.Parallel()
			f := newChildFactory()
			d, id := newChildDaemon(t, f)
			d.runner.turnIdle, d.runner.cancelGrace = 50*time.Millisecond, 50*time.Millisecond
			if queued {
				d.runner.cancelGrace = time.Second // leaves time to queue a prompt after the cancel
			}
			f.onStart = func(n int) {
				if n == 2 {
					d.runner.turnIdle = time.Hour // only the first session hangs
				}
			}
			spawnChild(t, d, id, "w", "first")
			s := recv(t, "session", f.sessions)
			recv(t, "hanging turn", s.turns)
			recordWait(t, d, id, "w", 7)
			recv(t, "cancel", s.cancels)
			if queued {
				wakeChild(t, d, id, "w", "second")
			}
			recv(t, "session close", s.closed)
			if !queued {
				if m := waitParked(t, d, id, "w"); m.WaitSince != 7 || !m.MentionsOnly {
					t.Fatalf("lost the recorded swarm_wait: %+v", m)
				}
				if n := f.startCount(); n != 1 {
					t.Fatalf("restarted without a wake: %d starts", n)
				}
				wakeChild(t, d, id, "w", "second")
			}
			next := recv(t, "replacement session", f.sessions)
			turn := recv(t, "replacement turn", next.turns)
			if !strings.Contains(turn.text, "<apex_swarm_role>") || strings.Count(turn.text, "first") != 1 || !strings.Contains(turn.text, "second") {
				t.Fatalf("replacement prompt: %q", turn.text)
			}
			turn.end <- "end_turn"
			waitParked(t, d, id, "w")
			f.assertNoOverlap(t)
		})
	}
}

func TestActiveTurnOutlivesTheIdleLimit(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	d.runner.turnIdle = 500 * time.Millisecond
	spawnChild(t, d, id, "w", "long work")
	s := recv(t, "session", f.sessions)
	turn := recv(t, "turn", s.turns)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for end := time.Now().Add(3 * d.runner.turnIdle); time.Now().Before(end); <-tick.C {
		s.cb.OnLog(MemberLogEntry{Kind: "tool_call", Summary: "still working"})
	}
	turn.end <- "end_turn"
	waitParked(t, d, id, "w")
	if len(s.cancels) != 0 {
		t.Fatal("cancelled a turn that was still active")
	}
}

func TestSleepAndFailedStartKeepWaitFilter(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	spawnChild(t, d, id, "w", "")
	if _, err := d.store.SetMemberWait(id, "w", 5, true); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		if m := d.lookupMember(id, "w"); m.State != swarm.MemberStateWaiting || m.WaitSince != 5 || !m.MentionsOnly {
			t.Fatalf("%s: %+v", when, m)
		}
	}
	if _, err := d.sleepSwarmInternal(id, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.wakeSwarm(id, nil, false); err != nil {
		t.Fatal(err)
	}
	check("sleep and wake")
	f.mu.Lock()
	f.startErr = errors.New("no binary")
	f.mu.Unlock()
	if err := d.runner.WakeMember(id, "w", "keep me"); err == nil {
		t.Fatal("start should have failed")
	}
	if m := d.lookupMember(id, "w"); m.State != swarm.MemberStateStopped {
		t.Fatalf("after failed start: %+v", m)
	}
	if _, err := d.runner.runtimeForWake(id, "w"); err != nil {
		t.Fatal(err)
	}
	check("retry after failed start")
	f.mu.Lock()
	f.startErr = nil
	f.mu.Unlock()
	recv(t, "first session", f.sessions)
	wakeChild(t, d, id, "w", "again")
	turn := recv(t, "turn", recv(t, "session", f.sessions).turns)
	if !strings.Contains(turn.text, "keep me") || !strings.Contains(turn.text, "again") {
		t.Fatalf("prompt of the failed start lost: %q", turn.text)
	}
	turn.end <- "end_turn"
}

// bridgeStubSDK reports how many queries are live in every turn's text. A "hold" turn runs until it is interrupted or
// steered, a "stuck" one until it is aborted, and each takes a moment to unwind.
const bridgeStubSDK = `
import { writeSync } from 'node:fs';
let live = 0;
export function query({ prompt, options }) {
  if (options.strictMcpConfig) return { supportedModels: async () => [], close() {} };
  const input = prompt[Symbol.asyncIterator]();
  let interrupt;
  const interrupted = new Promise((resolve) => { interrupt = resolve; });
  const aborted = new Promise((_, reject) => {
    options.abortController.signal.addEventListener('abort', () => {
      writeSync(2, 'aborted\n');
      reject(new Error('aborted'));
    });
  });
  aborted.catch(() => {});
  async function* run() {
    live++;
    try {
      const mode = (await input.next()).value.message.content;
      let more = input.next();
      yield { type: 'system', subtype: 'init', session_id: 'sdk-1' };
      const text = mode + ' live=' + live + ' resume=' + (options.resume ?? '');
      yield { type: 'assistant', message: { content: [{ type: 'text', text }] } };
      if (mode === 'hold') {
        await Promise.race([interrupted, aborted, more.then(() => { more = input.next(); })]);
      } else if (mode === 'stuck') {
        await aborted;
      }
      yield { type: 'result', session_id: 'sdk-1', is_error: false };
      await Promise.race([more, aborted]);
    } finally {
      await new Promise((resolve) => setTimeout(resolve, 30));
      live--;
    }
  }
  return Object.assign(run(), { interrupt: async () => interrupt() });
}
`

// bridgeProc drives the Claude bridge with raw lines, so the order of requests on its stdin is exact.
type bridgeProc struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	msgs   chan map[string]any
	stderr *bytes.Buffer
	texts  []string
	nextID int
}

func startBridge(t *testing.T) *bridgeProc {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src, err := os.ReadFile(filepath.Join("..", "shell", "claude_sdk_acp.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	const bound = "const CANCEL_ABORT_MS = 5000;"
	if !bytes.Contains(src, []byte(bound)) {
		t.Fatalf("bridge no longer has %q", bound)
	}
	src = bytes.Replace(src, []byte(bound), []byte("const CANCEL_ABORT_MS = 100;"), 1)
	dir := t.TempDir()
	sdk := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-agent-sdk")
	if err := os.MkdirAll(sdk, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		filepath.Join(sdk, "package.json"): `{"name":"@anthropic-ai/claude-agent-sdk","type":"module","exports":"./index.mjs"}`,
		filepath.Join(sdk, "index.mjs"):    bridgeStubSDK,
		filepath.Join(dir, "bridge.mjs"):   string(src),
	} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b := &bridgeProc{t: t, cmd: exec.Command(node, "bridge.mjs"), msgs: make(chan map[string]any, 256), stderr: new(bytes.Buffer)}
	b.cmd.Dir = dir
	b.cmd.Stderr = b.stderr
	if b.stdin, err = b.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := b.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(b.msgs)
		dec := json.NewDecoder(stdout)
		for {
			var m map[string]any
			if dec.Decode(&m) != nil {
				return
			}
			b.msgs <- m
		}
	}()
	t.Cleanup(func() {
		if b.cmd.ProcessState == nil {
			_ = b.cmd.Process.Kill()
			_ = b.cmd.Wait()
		}
	})
	return b
}

func (b *bridgeProc) write(msg map[string]any) {
	b.t.Helper()
	msg["jsonrpc"] = "2.0"
	raw, err := json.Marshal(msg)
	if err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.stdin.Write(append(raw, '\n')); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bridgeProc) call(method string, params map[string]any) float64 {
	b.t.Helper()
	b.nextID++
	b.write(map[string]any{"id": b.nextID, "method": method, "params": params})
	return float64(b.nextID)
}

func (b *bridgeProc) prompt(session, text string) float64 {
	b.t.Helper()
	return b.call("session/prompt", map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": text}}})
}

func (b *bridgeProc) cancel(session string) {
	b.t.Helper()
	b.write(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": session}})
}

// next returns the next response, recording turn texts on the way. With text set it stops at that turn's text instead.
func (b *bridgeProc) next(text string) map[string]any {
	b.t.Helper()
	for {
		m := recv(b.t, "bridge output", b.msgs)
		if m == nil {
			b.t.Fatalf("bridge exited: %s", b.stderr)
		}
		if m["method"] != "session/update" {
			if text != "" {
				b.t.Fatalf("got %v while waiting for turn %q", m, text)
			}
			return m
		}
		update := m["params"].(map[string]any)["update"].(map[string]any)
		if content, ok := update["content"].(map[string]any); ok {
			got := content["text"].(string)
			b.texts = append(b.texts, got)
			if text != "" && strings.HasPrefix(got, text+" ") {
				return nil
			}
		}
	}
}

func (b *bridgeProc) wantStop(id float64, reason string) {
	b.t.Helper()
	m := b.next("")
	result, _ := m["result"].(map[string]any)
	if m["id"] != id || result["stopReason"] != reason {
		b.t.Fatalf("got %v, want id %v to stop with %q", m, id, reason)
	}
}

func (b *bridgeProc) newSession() string {
	b.t.Helper()
	b.call("session/new", map[string]any{"cwd": b.cmd.Dir})
	return b.next("")["result"].(map[string]any)["sessionId"].(string)
}

func TestClaudeBridgeRunsOneQueryPerSession(t *testing.T) {
	t.Parallel()
	b := startBridge(t)
	id := b.newSession()

	// Prompt sent while the cancelled turn still unwinds.
	held := b.prompt(id, "hold")
	b.next("hold")
	b.cancel(id)
	after := b.prompt(id, "after-cancel")
	b.wantStop(held, "cancelled")
	b.wantStop(after, "end_turn")

	// A cancel also ends prompts still waiting; a later prompt is unaffected.
	held = b.prompt(id, "hold")
	b.next("hold")
	queued := b.prompt(id, "never-runs")
	b.cancel(id)
	b.wantStop(queued, "cancelled")
	b.wantStop(held, "cancelled")
	b.wantStop(b.prompt(id, "after-queue"), "end_turn")

	// interrupt() has no effect here, so the bound aborts the turn.
	stuck := b.prompt(id, "stuck")
	b.next("stuck")
	b.cancel(id)
	after = b.prompt(id, "after-abort")
	b.wantStop(stuck, "cancelled")
	b.wantStop(after, "end_turn")

	// Cancelling an idle session must not mark the next turn.
	b.cancel(id)
	b.wantStop(b.prompt(id, "after-idle-cancel"), "end_turn")

	// Loading the running session under its SDK id keeps the guard, and steering ends the held turn normally.
	held = b.prompt(id, "hold")
	b.next("hold")
	load := b.call("session/load", map[string]any{"sessionId": "sdk-1", "cwd": b.cmd.Dir})
	if m := b.next(""); m["id"] != load || m["error"] != nil {
		t.Fatalf("session/load: %v", m)
	}
	after = b.prompt("sdk-1", "after-load")
	steer := b.call("_session/steering", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go on"}}})
	if m := b.next(""); m["id"] != steer || m["result"].(map[string]any)["outcome"] != "injected" {
		t.Fatalf("steer: %v", m)
	}
	b.wantStop(held, "end_turn")
	b.wantStop(after, "end_turn")

	for i, text := range b.texts {
		if !strings.Contains(text, " live=1 ") || (i > 0 && !strings.HasSuffix(text, " resume=sdk-1")) {
			t.Fatalf("turn %d overlapped or did not resume: %q", i, b.texts)
		}
		if strings.HasPrefix(text, "never-runs") {
			t.Fatal("a cancelled prompt ran")
		}
	}

	// stdin close aborts the running turn and exits.
	b.prompt(id, "hold")
	b.next("hold")
	b.prompt(id, "never-runs")
	if err := b.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	for m := range b.msgs {
		t.Fatalf("output after stdin close: %v", m)
	}
	if err := b.cmd.Wait(); err != nil {
		t.Fatalf("bridge exit: %v (%s)", err, b.stderr)
	}
	if got := strings.Count(b.stderr.String(), "aborted"); got != 2 {
		t.Fatalf("aborted %d turns, want the stuck one and the one running at stdin close", got)
	}
}

func waitTokenGone(t *testing.T, d *Daemon, id, name string) {
	t.Helper()
	waitFor(t, 10*time.Second, name+" unregistered", func() bool {
		_, ok := d.runner.MemberToken(id, name)
		return !ok
	})
}

func TestStopAllWaitsForStartsAndRefusesNewOnes(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	f.entered, f.startGate = make(chan struct{}, 1), make(chan struct{})
	d, id := newChildDaemon(t, f)
	if _, _, err := d.runner.RegisterLazyMember(id, "lazy", swarm.RoleSwarmOrchestrator, "", "claude"); err != nil {
		t.Fatal(err)
	}
	d.runner.WakeAsync(id, "lazy", "hello")
	recv(t, "start in flight", f.entered)
	stopped := make(chan struct{})
	go func() {
		d.runner.StopAll()
		close(stopped)
	}()
	waitTokenGone(t, d, id, "lazy")
	select {
	case <-stopped:
		t.Fatal("StopAll returned while a session was still starting")
	default:
	}
	close(f.startGate)
	recv(t, "StopAll", stopped)
	recv(t, "close of the late session", recv(t, "late session", f.sessions).closed)

	if err := d.runner.WakeMember(id, "lazy", "late"); !errors.Is(err, errRunnerClosed) {
		t.Fatalf("WakeMember after StopAll: %v", err)
	}
	if _, err := d.runner.SpawnMember(t.Context(), SpawnMemberOpts{SwarmID: id, Name: "late", Role: swarm.RoleSwarmWorker, Harness: "claude"}); !errors.Is(err, errRunnerClosed) {
		t.Fatalf("SpawnMember after StopAll: %v", err)
	}
	if _, err := d.runner.SpawnDiagnosticSubagent(t.Context(), id, "lazy", "", "check", "", "", "claude", "fake", ""); !errors.Is(err, errRunnerClosed) {
		t.Fatalf("SpawnDiagnosticSubagent after StopAll: %v", err)
	}
	d.runner.WakeAsync(id, "lazy", "late")
	d.runner.work.Wait()
	if n := f.startCount(); n != 1 {
		t.Fatalf("%d starts, want only the one before StopAll", n)
	}
}

func TestStopAllEndsDiagnosticSubagent(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	done := make(chan error, 1)
	go func() {
		_, err := d.runner.SpawnDiagnosticSubagent(context.Background(), id, "merge", "", "check", "", "", "claude", "fake", "")
		done <- err
	}()
	s := recv(t, "diagnostic session", f.sessions)
	recv(t, "diagnostic turn", s.turns)
	d.runner.StopAll()
	select {
	case <-s.closed:
	default:
		t.Fatal("diagnostic session outlived StopAll")
	}
	if err := recv(t, "diagnostic result", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("diagnostic error: %v", err)
	}
}

func TestCrashedMemberRestartsOnlyOnWake(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	worker, err := d.runner.SpawnMember(t.Context(), SpawnMemberOpts{
		SwarmID: id, Name: "w", Role: swarm.RoleSwarmWorker, Harness: "claude", Model: "fake", Brief: "first", RepoPath: initTestGitRepo(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	s1 := recv(t, "session", f.sessions)
	recv(t, "first turn", s1.turns)
	s1.crash()
	waitTokenGone(t, d, id, "w")
	waitParked(t, d, id, "w")
	d.runner.work.Wait()
	if n := f.startCount(); n != 1 {
		t.Fatalf("restarted without a wake: %d starts", n)
	}
	if !slices.ContainsFunc(d.runner.GetMemberLog(id, "w", 0), func(e MemberLogEntry) bool { return e.Kind == "exit" }) {
		t.Fatal("logs lost with the session")
	}

	wakeChild(t, d, id, "w", "second")
	s2 := recv(t, "second session", f.sessions)
	turn := recv(t, "second turn", s2.turns)
	if strings.Count(turn.text, "first") != 1 || !strings.Contains(turn.text, "second") || !strings.Contains(turn.text, resumeNote) {
		t.Fatalf("prompt after crash: %q", turn.text)
	}
	s1.cb.OnExit(errors.New("late")) // must not touch the replacement
	d.runner.work.Wait()
	if _, ok := d.runner.MemberToken(id, "w"); !ok || !d.runner.IsMemberBusy(id, "w") {
		t.Fatal("late exit of the old session stopped its replacement")
	}

	// A wake accepted before the crash restarts the member once. "first" has now cost two sessions and is dropped.
	wakeChild(t, d, id, "w", "third")
	s2.crash()
	s3 := recv(t, "third session", f.sessions)
	turn = recv(t, "third turn", s3.turns)
	if !strings.Contains(turn.text, "third") || !strings.Contains(turn.text, "second") {
		t.Fatalf("prompts lost: %q", turn.text)
	}
	if strings.Count(turn.text, "first") != 1 || !strings.Contains(turn.text, "Your brief:\nfirst") {
		t.Fatalf("prompt that crashed two sessions was sent again: %q", turn.text)
	}
	s3.crash()
	waitTokenGone(t, d, id, "w")
	waitParked(t, d, id, "w")
	d.runner.work.Wait()
	if n := f.startCount(); n != 3 {
		t.Fatalf("%d starts, want 3: a crash must not restart by itself", n)
	}
	f.assertNoOverlap(t)

	if _, err := os.Stat(filepath.Join(worker.WorktreePath, "README.md")); err != nil {
		t.Fatalf("crash removed the worktree: %v", err)
	}
	d.runner.StopMember(id, "w")
	if _, err := os.Stat(worker.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree of a crashed member not cleaned up: %v", err)
	}
}

func TestReplacementRuntimeGetsBriefOnce(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	spawnChild(t, d, id, "w", "the brief")
	spawnChild(t, d, id, "plain", "")
	var turn *childTurn
	finish := func(name string) {
		t.Helper()
		turn.end <- "end_turn"
		waitParked(t, d, id, name)
	}
	s := recv(t, "session", f.sessions)
	turn = recv(t, "first turn", s.turns)
	if strings.Count(turn.text, "the brief") != 1 {
		t.Fatalf("brief repeated: %q", turn.text)
	}
	finish("w")
	recv(t, "plain session", f.sessions)

	check := func(when string) {
		t.Helper()
		wakeChild(t, d, id, "w", "news")
		s := recv(t, "session "+when, f.sessions)
		turn = recv(t, "turn "+when, s.turns)
		if strings.Count(turn.text, "Your brief:\nthe brief") != 1 || !strings.HasSuffix(turn.text, "news") || strings.Contains(turn.text, resumeNote) {
			t.Fatalf("first turn %s: %q", when, turn.text)
		}
		finish("w")
		wakeChild(t, d, id, "w", "more")
		if turn = recv(t, "next turn "+when, s.turns); turn.text != "more" {
			t.Fatalf("second turn %s: %q", when, turn.text)
		}
		finish("w")
	}
	if _, err := d.sleepSwarmInternal(id, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.wakeSwarm(id, nil, false); err != nil {
		t.Fatal(err)
	}
	check("after sleep")
	wakeChild(t, d, id, "plain", "news")
	turn = recv(t, "plain turn", recv(t, "plain session", f.sessions).turns)
	if strings.Contains(turn.text, "Your brief") {
		t.Fatalf("empty brief announced: %q", turn.text)
	}
	finish("plain")

	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := New(Config{StateDir: d.cfg.StateDir, SessionFactory: f, WatchdogOptions: idleHostProbes()})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	d = next
	check("after a daemon restart")
}

func TestResumeInterruptedWakesOnlyCutOffMembers(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	spawnChild(t, d, id, "idle", "small job")
	turn := recv(t, "idle turn", recv(t, "idle session", f.sessions).turns)
	turn.end <- "end_turn"
	waitParked(t, d, id, "idle")
	spawnChild(t, d, id, "busy", "big job")
	recv(t, "busy turn", recv(t, "busy session", f.sessions).turns)
	wakeChild(t, d, id, "busy", "queued news")

	if _, err := d.sleepSwarmInternal(id, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.wakeSwarm(id, nil, false); err != nil {
		t.Fatal(err)
	}
	s := recv(t, "resumed session", f.sessions)
	turn = recv(t, "resumed turn", s.turns)
	if s.spec.Name != "busy" || strings.Count(turn.text, "big job") != 1 ||
		!strings.Contains(turn.text, "queued news") || !strings.Contains(turn.text, resumeNote) {
		t.Fatalf("resumed %s with %q", s.spec.Name, turn.text)
	}
	d.runner.ResumeInterrupted(id) // nothing left to resume
	d.runner.work.Wait()
	if n := f.startCount(); n != 3 {
		t.Fatalf("%d starts, want 3: the idle member must stay idle", n)
	}
	turn.end <- "end_turn"
	waitParked(t, d, id, "busy")
}

// backdateActivity makes the swarm look idle for an hour. No one else may write swarm.json meanwhile.
func backdateActivity(t *testing.T, d *Daemon, id string) {
	t.Helper()
	meta, err := d.store.LoadSwarmMeta(id)
	if err != nil {
		t.Fatal(err)
	}
	meta.LastActivityAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.store.SwarmDir(id), "swarm.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTurnsCountAsSwarmActivity(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	f.entered, f.startGate = make(chan struct{}, 1), make(chan struct{})
	d, id := newChildDaemon(t, f)
	d.cfg.DefaultAutoSleep = time.Minute
	idle := func() bool {
		t.Helper()
		sw, err := d.store.LoadSwarm(id)
		if err != nil {
			t.Fatal(err)
		}
		sw.WorkingCount = 0 // only the activity time matters here
		return d.idleForSleep(sw)
	}
	backdate := func() {
		t.Helper()
		backdateActivity(t, d, id)
		if !idle() {
			t.Fatal("backdated swarm should be idle")
		}
	}
	if _, _, err := d.runner.RegisterLazyMember(id, "m", swarm.RoleSwarmOrchestrator, "", "claude"); err != nil {
		t.Fatal(err)
	}
	if d.runner.SwarmBusy(id) {
		t.Fatal("a member without a session is not busy")
	}
	backdate()
	d.runner.WakeAsync(id, "m", "go")
	recv(t, "start in flight", f.entered)
	if !d.runner.SwarmBusy(id) || idle() {
		t.Fatal("a starting member must keep the swarm awake")
	}
	backdate()
	close(f.startGate)
	s := recv(t, "session", f.sessions)
	turn := recv(t, "turn", s.turns)
	if !d.runner.SwarmBusy(id) || idle() {
		t.Fatal("turn start did not count as activity")
	}
	d.runner.work.Wait()
	backdate()
	turn.end <- "end_turn"
	waitParked(t, d, id, "m")
	if idle() {
		t.Fatal("turn end did not count as activity")
	}
	if d.runner.SwarmBusy(id) || d.runner.SwarmBusy("other") {
		t.Fatal("an idle swarm must not be busy")
	}
}

func TestLookupTokenIgnoresRunnerLock(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	d, id := newChildDaemon(t, f)
	spawnChild(t, d, id, "w", "")
	token, ok := d.runner.MemberToken(id, "w")
	if !ok {
		t.Fatal("missing token")
	}
	found := make(chan bool, 1)
	d.runner.mu.Lock() // as held during disk writes
	go func() {
		_, ok := d.runner.LookupToken("Bearer " + token)
		found <- ok
	}()
	ok = recv(t, "lookup while the runner lock is held", found)
	d.runner.mu.Unlock()
	if !ok {
		t.Fatal("valid token rejected")
	}
	d.runner.StopSwarm(id)
	if _, ok := d.runner.LookupToken("Bearer " + token); ok {
		t.Fatal("token valid after StopSwarm returned")
	}
}

// gatedHosts starts host sessions once gate is closed; a nil gate does not wait.
type gatedHosts struct {
	entered chan struct{}
	gate    chan struct{}
	started chan *gatedHost
}

type gatedHost struct {
	spec      HostSessionSpec
	closed    chan struct{}
	closeOnce sync.Once
}

func newGatedHosts() *gatedHosts {
	return &gatedHosts{entered: make(chan struct{}, 4), started: make(chan *gatedHost, 4)}
}

func (f *gatedHosts) Start(ctx context.Context, spec HostSessionSpec, _ acp.Handler) (*HostSession, error) {
	f.entered <- struct{}{}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	h := &gatedHost{spec: spec, closed: make(chan struct{})}
	f.started <- h
	return &HostSession{MemberSession: h, ACPSessionID: "acp-1"}, nil
}

func (h *gatedHost) Prompt(context.Context, string) (string, error) { return "end_turn", nil }
func (h *gatedHost) Cancel() error                                  { return nil }
func (h *gatedHost) Close() {
	h.closeOnce.Do(func() {
		close(h.closed)
		h.spec.OnExit(nil)
	})
}

// quietDaemon serves RPC without periodic watchdog ticks, so tests control when auto-sleep runs.
func quietDaemon(t *testing.T, sessions SessionFactory, hosts HostSessionFactory) (*Daemon, *swarm.Client) {
	t.Helper()
	d, client, _ := newTestDaemon(t, newFakeFactory(), func(cfg *Config) {
		cfg.WatchdogInterval = time.Hour
		cfg.HostSessionFactory = hosts
		cfg.DefaultRepoPath = cfg.StateDir
		if sessions != nil {
			cfg.SessionFactory = sessions
		}
	})
	return d, client
}

func createSwarms(t *testing.T, d *Daemon, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := d.store.CreateSwarm(swarm.CreateSwarmOpts{SwarmID: id}); err != nil {
			t.Fatal(err)
		}
	}
}

func wantLocked(t *testing.T, what string, err error) {
	t.Helper()
	var rpcErr *swarm.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != swarm.RPCCodeLocked {
		t.Fatalf("%s: want a lock conflict, got %v", what, err)
	}
}

func TestHeartbeatPassesSlowOperations(t *testing.T) {
	t.Parallel()
	members, hosts := newChildFactory(), newGatedHosts()
	members.entered, members.startGate = make(chan struct{}, 1), make(chan struct{})
	hosts.gate = make(chan struct{})
	d, client := quietDaemon(t, members, hosts)
	createSwarms(t, d, "sw")
	lock, err := client.AcquireLock(t.Context(), "sw", "me", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method  string
		entered chan struct{}
		gate    chan struct{}
	}{
		{"swarm.member.add", members.entered, members.startGate},
		{"host.session.start", hosts.entered, hosts.gate},
	} {
		done := make(chan error, 1)
		go func() {
			done <- client.Call(context.Background(), tc.method, map[string]any{
				"swarmId": "sw", "lockId": lock.LockID, "name": "w", "role": swarm.RoleSwarmWorker, "harness": "claude",
			}, nil)
		}()
		recv(t, tc.method+" in its factory", tc.entered)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		beat, err := client.HeartbeatLock(ctx, "sw", lock.LockID, "me", 90)
		cancel()
		if err != nil || beat.TTLSeconds != 90 {
			t.Fatalf("heartbeat during %s: %+v, %v", tc.method, beat, err)
		}
		select {
		case err := <-done:
			t.Fatalf("%s finished early: %v", tc.method, err)
		default:
		}
		close(tc.gate)
		if err := recv(t, tc.method, done); err != nil {
			t.Fatalf("%s: %v", tc.method, err)
		}
	}
}

func TestCorruptLockAffectsOnlyItsSwarm(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	createSwarms(t, d, "damaged", "other")
	ctx := t.Context()
	lockFile := filepath.Join(d.store.SwarmDir("damaged"), "lock.json")
	corrupt := func() {
		t.Helper()
		if err := os.WriteFile(lockFile, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range swarm.DefaultArchiveMaxPosts + 1 {
		if _, err := d.store.PostMessage("damaged", "hitl", "old news", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"damaged", "other"} {
		if _, err := d.store.SetAutoSleep(id, 1); err != nil {
			t.Fatal(err)
		}
		backdateActivity(t, d, id)
	}
	corrupt()

	d.tickWatchdog()
	if sw, err := d.store.LoadSwarm("other"); err != nil || sw.PowerState != swarm.PowerStateSleeping {
		t.Fatalf("another swarm no longer auto-sleeps: %+v, %v", sw, err)
	}
	if sw, err := d.store.LoadSwarm("damaged"); err != nil || sw.PowerState != swarm.PowerStateAwake || sw.PostCount != swarm.DefaultArchiveMaxPosts+1 {
		t.Fatalf("swarm with an unknown holder was put to sleep or archived: %+v, %v", sw, err)
	}
	var list []swarm.SwarmSnapshot
	if err := client.Call(ctx, "swarm.list", nil, &list); err != nil || len(list) != 2 {
		t.Fatalf("swarm.list: %d swarms, %v", len(list), err)
	}
	for _, sw := range list {
		if (sw.LockError != "") != (sw.SwarmID == "damaged") {
			t.Fatalf("lockError of %s: %q", sw.SwarmID, sw.LockError)
		}
	}
	if info, err := client.PingInfo(ctx); err != nil || info.SwarmCount != 2 {
		t.Fatalf("host.info: %+v, %v", info, err)
	}
	for _, method := range []string{"swarm.post", "swarm.request", "swarm.sleep", "swarm.wake", "swarm.autosleep.set", "swarm.member.add", "swarm.conclude", "host.session.start"} {
		for _, lockID := range []string{"", "lock-guess"} {
			if err := client.Call(ctx, method, map[string]any{
				"swarmId": "damaged", "lockId": lockID, "text": "x", "prompt": "x", "afterSec": 5, "name": "w", "role": swarm.RoleSwarmWorker,
			}, nil); err == nil {
				t.Fatalf("%s went through although the holder is unknown", method)
			}
		}
	}
	if _, err := client.AcquireLock(ctx, "damaged", "me", "", "", 60, false); err == nil {
		t.Fatal("acquired a damaged lock without force")
	}

	lock, err := client.AcquireLock(ctx, "damaged", "me", "", "", 60, true)
	if err != nil {
		t.Fatalf("forced acquire: %v", err)
	}
	if err := client.Call(ctx, "swarm.post", map[string]any{"swarmId": "damaged", "lockId": lock.LockID, "text": "repaired"}, nil); err != nil {
		t.Fatal(err)
	}
	corrupt()
	if err := client.ReleaseLock(ctx, "damaged", "", "me", true); err != nil {
		t.Fatalf("forced release: %v", err)
	}
	if err := client.Call(ctx, "swarm.post", map[string]any{"swarmId": "damaged", "text": "unlocked"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSupersededLockIDStaysRefused(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	createSwarms(t, d, "sw")
	ctx := t.Context()
	post := func(lockID string) error {
		return client.Call(ctx, "swarm.post", map[string]any{"swarmId": "sw", "lockId": lockID, "text": "hi"}, nil)
	}
	old, err := client.AcquireLock(ctx, "sw", "old", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	next, err := client.AcquireLock(ctx, "sw", "next", "", "", 60, true)
	if err != nil {
		t.Fatal(err)
	}
	wantLocked(t, "post while superseded", post(old.LockID))
	for range 2 {
		if err := client.ReleaseLock(ctx, "sw", next.LockID, "next", false); err != nil {
			t.Fatalf("release must be idempotent: %v", err)
		}
	}
	wantLocked(t, "post after the successor's release", post(old.LockID))
	_, err = client.HeartbeatLock(ctx, "sw", old.LockID, "old", 60)
	wantLocked(t, "heartbeat after the successor's release", err)

	last, err := client.AcquireLock(ctx, "sw", "last", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	last.ExpiresAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(last)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.store.SwarmDir("sw"), "lock.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{old.LockID, next.LockID, last.LockID} {
		wantLocked(t, "post after the successor's lease expired", post(id))
	}
	if err := post(""); err != nil {
		t.Fatalf("unlocked swarm refuses a caller without a lock: %v", err)
	}
}

func TestLockIDReachesOnlyItsHolder(t *testing.T) {
	t.Parallel()
	hosts := newGatedHosts()
	d, _ := quietDaemon(t, nil, hosts)
	request := func(method, path string, body []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, d.URL()+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+d.Info().Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	stream := request(http.MethodGet, "/events", nil)
	defer stream.Body.Close()
	if _, err := io.ReadFull(stream.Body, make([]byte, len(": connected\n\n"))); err != nil {
		t.Fatal(err)
	}
	events := make(chan []byte, 1)
	go func() {
		raw, _ := io.ReadAll(stream.Body)
		events <- raw
	}()
	rpc := func(method string, params map[string]any) (raw []byte, failed bool) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		resp := request(http.MethodPost, "/rpc", body)
		defer resp.Body.Close()
		if raw, err = io.ReadAll(resp.Body); err != nil {
			t.Fatal(err)
		}
		return raw, bytes.Contains(raw, []byte(`"error":{`))
	}

	created, failed := rpc("swarm.create", map[string]any{"swarmId": "sw", "title": "Secrets"})
	if failed {
		t.Fatalf("create: %s", created)
	}
	rpc("swarm.lock.acquire", map[string]any{"swarmId": "sw", "clientId": "holder"})
	held, err := d.store.GetLock("sw")
	if err != nil || held == nil || held.LockID == "" {
		t.Fatalf("no lock taken: %+v, %v", held, err)
	}
	secret := held.LockID
	for _, method := range []string{"swarm.lock.acquire", "swarm.lock.heartbeat"} {
		if raw, _ := rpc(method, map[string]any{"swarmId": "sw", "clientId": "holder", "lockId": secret}); !bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s must return the holder's id: %s", method, raw)
		}
	}

	seen := map[string][]byte{}
	for _, method := range []string{
		"swarm.get", "swarm.list", "swarm.lock.status", "host.info", "swarm.board", "swarm.hitl", "watchdog.status",
		"swarm.autosleep.set", "swarm.hitl.ack", "swarm.post", "swarm.request", "swarm.member.add", "swarm.member.log",
		"host.session.start", "host.session.snapshot", "host.session.config", "host.session.prompt", "host.session.stop",
		"swarm.sleep", "swarm.wake", "swarm.archive.checkpoint",
	} {
		raw, failed := rpc(method, map[string]any{
			"swarmId": "sw", "lockId": secret, "text": "hi", "prompt": "do it", "afterSec": 600, "name": "w", "role": swarm.RoleSwarmWorker,
		})
		if failed {
			t.Fatalf("%s: %s", method, raw)
		}
		seen[method] = raw
	}
	for method, params := range map[string]map[string]any{
		"swarm.lock.acquire":   {"swarmId": "sw", "clientId": "holder"},
		"swarm.lock.heartbeat": {"swarmId": "sw", "clientId": "holder", "lockId": "lock-guess"},
		"swarm.lock.release":   {"swarmId": "sw", "clientId": "holder", "lockId": "lock-guess"},
		"swarm.post":           {"swarmId": "sw", "text": "no lock"},
	} {
		raw, failed := rpc(method, params)
		if !failed {
			t.Fatalf("%s without the lock id succeeded: %s", method, raw)
		}
		seen["refused "+method] = raw
	}
	token, ok := d.runner.MemberToken("sw", defaultSwarmOrchName)
	if !ok {
		// The sleep above revoked it; a wake issues a new one.
		if err := d.runner.WakeMember("sw", defaultSwarmOrchName, "status?"); err != nil {
			t.Fatal(err)
		}
		token, _ = d.runner.MemberToken("sw", defaultSwarmOrchName)
	}
	hitl, revoke := d.runner.IssueHITLToken("sw")
	defer revoke()
	for _, call := range []struct {
		name, token, tool string
		reissueHITL       bool
	}{
		{name: "member swarm_status", token: token, tool: "swarm_status"},
		{name: "host swarm_status", token: hitl, tool: "swarm_status"},
		{name: "host swarm_sleep", token: hitl, tool: "swarm_sleep"},
		{name: "host swarm_wake", tool: "swarm_wake", reissueHITL: true},
	} {
		tok := call.token
		if call.reissueHITL {
			var rev func()
			tok, rev = d.runner.IssueHITLToken("sw")
			defer rev()
		}
		raw, rpcErr, code := mcpCall(t, d.MCPURL(), tok, "tools/call", map[string]any{"name": call.tool, "arguments": map[string]any{}})
		if code != http.StatusOK || rpcErr != nil {
			t.Fatalf("%s: HTTP %d, %+v", call.name, code, rpcErr)
		}
		seen[call.name] = raw
	}
	for _, method := range []string{"swarm.conclude", "swarm.archived.list"} {
		raw, failed := rpc(method, map[string]any{"swarmId": "sw", "lockId": secret})
		if failed {
			t.Fatalf("%s: %s", method, raw)
		}
		seen[method] = raw
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	seen["/events"] = recv(t, "end of the event stream", events)
	for _, want := range []string{"swarm.lock.changed", "swarm.updated", "swarm.power", "host_session.state", "swarm.archived", `"clientId":"holder"`} {
		if !bytes.Contains(seen["/events"], []byte(want)) {
			t.Fatalf("event stream lacks %s", want)
		}
	}
	for _, name := range []string{"swarm.get", "swarm.list", "swarm.lock.status", "host.session.snapshot", "member swarm_status", "host swarm_status"} {
		if !bytes.Contains(seen[name], []byte("holder")) {
			t.Fatalf("%s does not name the holder: %s", name, seen[name])
		}
	}
	for name, raw := range seen {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%s exposes the lock id", name)
		}
	}
}

func TestStateDirHasOneDaemon(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	start := func(listen string) (*Daemon, error) {
		t.Helper()
		d, err := New(Config{StateDir: dir, ListenAddr: listen, WatchdogInterval: time.Hour, WatchdogOptions: idleHostProbes()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		return d, d.Start(t.Context())
	}
	if _, err := New(Config{StateDir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("New touched the state directory: %v", err)
	}

	blocked, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	if _, err := start(blocked.Addr().String()); err == nil || errors.Is(err, ErrStateDirInUse) {
		t.Fatalf("start on a taken port: %v", err)
	}
	first, err := start("127.0.0.1:0") // the failed start gave the directory back
	if err != nil {
		t.Fatal(err)
	}
	createSwarms(t, first, "sw")
	if _, err := first.store.AddMember("sw", swarm.Member{Name: "busy", Role: swarm.RoleSwarmWorker, State: swarm.MemberStateWorking}); err != nil {
		t.Fatal(err)
	}
	second, err := start("127.0.0.1:0")
	if !errors.Is(err, ErrStateDirInUse) {
		t.Fatalf("second daemon on one directory: %v", err)
	}
	if m := first.lookupMember("sw", "busy"); m == nil || m.State != swarm.MemberStateWorking {
		t.Fatalf("refused daemon changed the state: %+v", m)
	}
	if err := swarm.NewClient(first.Info()).Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- first.Close() }()
	if err := second.Start(t.Context()); err != nil {
		t.Fatalf("successor of a closing daemon: %v", err)
	}
	if err := recv(t, "close", closed); err != nil {
		t.Fatal(err)
	}
	if m := second.lookupMember("sw", "busy"); m == nil || m.State != swarm.MemberStateWaiting {
		t.Fatalf("successor kept a stale working member: %+v", m)
	}
}

func TestInterruptedWakeRecovers(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	createSwarms(t, d, "sw", "asleep")
	ctx := t.Context()
	if _, err := d.store.AddMember("sw", swarm.Member{Name: "w", Role: swarm.RoleSwarmWorker, State: swarm.MemberStateWaiting}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.store.SetMemberWait("sw", "w", 3, true); err != nil {
		t.Fatal(err)
	}
	power := func(d *Daemon, id string) string {
		t.Helper()
		sw, err := d.store.LoadSwarm(id)
		if err != nil {
			t.Fatal(err)
		}
		return sw.PowerState
	}
	halfWake := func(id string) {
		t.Helper()
		if _, err := d.sleepSwarmInternal(id, "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.store.MarkSwarmWaking(id); err != nil {
			t.Fatal(err)
		}
	}

	lock, err := client.AcquireLock(ctx, "sw", "me", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SleepSwarm(ctx, "sw", "", lock.LockID); err != nil {
		t.Fatal(err)
	}
	wrong := "lock-guess"
	if _, err := d.wakeSwarm("sw", &wrong, false); !errors.Is(err, swarm.ErrSwarmLocked) {
		t.Fatalf("wake with a wrong lock: %v", err)
	}
	if got := power(d, "sw"); got != swarm.PowerStateSleeping {
		t.Fatalf("refused wake left the swarm %q", got)
	}
	if err := client.ReleaseLock(ctx, "sw", lock.LockID, "me", false); err != nil {
		t.Fatal(err)
	}

	halfWake("sw")
	if err := client.Call(ctx, "swarm.request", map[string]any{"swarmId": "sw", "prompt": "go"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := power(d, "sw"); got != swarm.PowerStateAwake {
		t.Fatalf("a request left the swarm %q", got)
	}

	if _, err := d.sleepSwarmInternal("asleep", "test"); err != nil {
		t.Fatal(err)
	}
	halfWake("sw")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := New(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := power(next, "sw"); got != swarm.PowerStateAwake {
		t.Fatalf("restart left the swarm %q", got)
	}
	if got := power(next, "asleep"); got != swarm.PowerStateSleeping {
		t.Fatalf("restart woke a sleeping swarm: %q", got)
	}
	if m := next.lookupMember("sw", "w"); m.State != swarm.MemberStateWaiting || m.WaitSince != 3 || !m.MentionsOnly {
		t.Fatalf("restart lost the wait filter: %+v", m)
	}
}

func TestAutoSleepWaitsForStartingMembers(t *testing.T) {
	t.Parallel()
	f := newChildFactory()
	f.entered, f.startGate = make(chan struct{}, 1), make(chan struct{})
	d, id := newChildDaemon(t, f)
	if _, err := d.store.SetAutoSleep(id, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.runner.RegisterLazyMember(id, "m", swarm.RoleSwarmOrchestrator, "", "claude"); err != nil {
		t.Fatal(err)
	}
	asleep := func() bool {
		t.Helper()
		backdateActivity(t, d, id)
		d.autoSleep(id)
		sw, err := d.store.LoadSwarm(id)
		if err != nil {
			t.Fatal(err)
		}
		return sw.PowerState == swarm.PowerStateSleeping
	}
	d.runner.WakeAsync(id, "m", "go")
	recv(t, "start in flight", f.entered)
	if asleep() {
		t.Fatal("slept while a member was starting")
	}
	close(f.startGate)
	turn := recv(t, "turn", recv(t, "session", f.sessions).turns)
	turn.end <- "end_turn"
	waitParked(t, d, id, "m")
	d.runner.work.Wait()
	if !asleep() {
		t.Fatal("idle swarm did not sleep")
	}
}

func TestFeatureAndMergeStepsCountAsActivity(t *testing.T) {
	t.Parallel()
	d, id := newChildDaemon(t, newChildFactory())
	d.runner.StopAll() // so that no wake touches the activity time instead
	ft, err := d.store.CreateFeature(id, swarm.CreateFeatureOpts{Title: "f"})
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if _, err := d.store.AddMember(id, swarm.Member{Name: "mr", Role: swarm.RoleMergeResolver, RepoPath: repo, State: swarm.MemberStateWaiting}); err != nil {
		t.Fatal(err)
	}
	var mr swarm.MergeRequest
	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"merge submit", func() (err error) {
			mr, err = d.submitMergeAndWake(id, swarm.SubmitMergeRequestOpts{FeatureID: ft.ID, RepoPath: repo, Branch: "b", BaseBranch: "main", SubmittedBy: "fo"})
			return err
		}},
		{"merge verdict", func() error {
			_, err := d.verdictMergeAndWake(id, mr.ID, mr.ResolverName, swarm.MergeStatusApproved, "ok", "abc")
			return err
		}},
		{"feature complete", func() error {
			_, err := d.completeFeatureAndWake(id, ft.ID, "done", "")
			return err
		}},
	} {
		backdateActivity(t, d, id)
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		meta, err := d.store.LoadSwarmMeta(id)
		if err != nil {
			t.Fatal(err)
		}
		if at, err := time.Parse(time.RFC3339Nano, meta.LastActivityAt); err != nil || time.Since(at) > 30*time.Minute {
			t.Fatalf("%s did not count as activity: %s", step.name, meta.LastActivityAt)
		}
	}
}

func TestBrokenHostSessionDoesNotBlockSleepOrConclude(t *testing.T) {
	t.Parallel()
	hosts := newGatedHosts()
	d, client := quietDaemon(t, nil, hosts)
	ctx := t.Context()
	createSwarms(t, d, "sleep", "conclude", "garbage-sleep", "garbage-conclude")
	checkpoint := func(id string) string { return filepath.Join(d.store.SwarmDir(id), hostMetaFile) }
	for _, id := range []string{"sleep", "conclude"} {
		if err := client.Call(ctx, "host.session.start", map[string]any{"swarmId": id}, nil); err != nil {
			t.Fatal(err)
		}
		host := recv(t, "host session", hosts.started)
		// A directory in its place makes every later checkpoint write fail.
		if err := os.Remove(checkpoint(id)); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(checkpoint(id), "in-the-way"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := client.Call(ctx, "swarm."+id, map[string]any{"swarmId": id}, nil); err != nil {
			t.Fatalf("swarm.%s with a failing host session: %v", id, err)
		}
		select {
		case <-host.closed:
		default:
			t.Fatalf("swarm.%s left the host process running", id)
		}
		if _, ok := d.runner.LookupToken("Bearer " + host.spec.MCPToken); ok {
			t.Fatalf("swarm.%s left the host token valid", id)
		}
	}
	for _, id := range []string{"garbage-sleep", "garbage-conclude"} {
		if err := os.WriteFile(checkpoint(id), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		method := "swarm." + strings.TrimPrefix(id, "garbage-")
		if err := client.Call(ctx, method, map[string]any{"swarmId": id}, nil); err != nil {
			t.Fatalf("%s with an unreadable host session: %v", method, err)
		}
	}
	for _, id := range []string{"sleep", "garbage-sleep"} {
		if sw, err := d.store.LoadSwarm(id); err != nil || sw.PowerState != swarm.PowerStateSleeping {
			t.Fatalf("%s is not asleep: %+v, %v", id, sw, err)
		}
	}
	for _, id := range []string{"conclude", "garbage-conclude"} {
		if sw, err := d.store.LoadSwarm(id); err != nil || sw.Live {
			t.Fatalf("%s is still live: %v", id, err)
		}
	}
}

// stalledClient is an SSE client that reads its greeting and then nothing until release is closed.
type stalledClient struct {
	*httptest.ResponseRecorder
	greeted chan struct{}
	release chan struct{}
	writes  int
}

func (c *stalledClient) Write(p []byte) (int, error) {
	if c.writes++; c.writes == 1 {
		defer close(c.greeted)
	} else {
		<-c.release
	}
	return c.ResponseRecorder.Write(p)
}

func (c *stalledClient) WriteString(s string) (int, error) { return c.Write([]byte(s)) }

func TestSlowEventClientIsToldToResync(t *testing.T) {
	t.Parallel()
	d, _ := newChildDaemon(t, newChildFactory())
	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+d.cfg.Token)
	c := &stalledClient{ResponseRecorder: httptest.NewRecorder(), greeted: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.handleEvents(c, req)
	}()
	recv(t, "subscription", c.greeted)
	sent := sseClientBuffer + 100
	for i := range sent { // returns only if broadcast never blocks
		d.broadcast("test.event", i)
	}
	d.sseMu.Lock()
	clients := len(d.sseClients)
	d.sseMu.Unlock()
	if clients != 0 {
		t.Fatal("overflowed client is still subscribed")
	}
	close(c.release)
	recv(t, "end of the stream", done)

	events := strings.Split(strings.TrimSpace(c.Body.String()), "\n\n")[1:] // without the greeting
	last := len(events) - 1
	if last < sseClientBuffer || last >= sent || events[last] != "event: resync\ndata: {\"reason\":\"overflow\"}" {
		t.Fatalf("%d events, last %q", len(events), events[last])
	}
	for i, ev := range events[:last] {
		if !strings.HasSuffix(ev, fmt.Sprintf("event: test.event\ndata: %d", i)) {
			t.Fatalf("gap before the resync: event %d is %q", i, ev)
		}
	}
}

func TestReconnectingEventClientIsToldToResync(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	for _, lastID := range []string{"", "7"} {
		ctx, cancel := context.WithCancel(t.Context())
		events := make(chan swarm.DaemonEvent, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = client.StreamEventsSince(ctx, lastID, func(ev swarm.DaemonEvent) { events <- ev })
		}()
		if lastID != "" {
			if ev := recv(t, "resync", events); ev.Type != "resync" || ev.ID != "" || string(ev.Data) != `{"reason":"reconnect"}` {
				t.Fatalf("first event after a reconnect: %+v", ev)
			}
		} else {
			waitFor(t, 10*time.Second, "subscription", func() bool {
				d.sseMu.Lock()
				defer d.sseMu.Unlock()
				return len(d.sseClients) == 1
			})
		}
		d.broadcast("test.event", 1)
		for {
			ev := recv(t, "event", events)
			if ev.Type == "watchdog.updated" {
				continue
			}
			if ev.Type != "test.event" {
				t.Fatalf("event with Last-Event-ID %q: %+v", lastID, ev)
			}
			break
		}
		cancel()
		recv(t, "stream end", done)
		waitFor(t, 10*time.Second, "unsubscribe", func() bool {
			d.sseMu.Lock()
			defer d.sseMu.Unlock()
			return len(d.sseClients) == 0
		})
	}
}

func TestRPCErrorsAreExplicit(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	createSwarms(t, d, "sw")
	var rpcErr *swarm.RPCError
	for _, badID := range []string{"x:y", "sw."} {
		if err := client.Call(t.Context(), "swarm.sleep", map[string]any{"swarmId": badID}, nil); !errors.As(err, &rpcErr) || rpcErr.Code != -32602 {
			t.Fatalf("unsafe swarmId %q: %v", badID, err)
		}
	}
	if err := client.Call(t.Context(), "swarm.get", map[string]any{"swarmId": "missing"}, nil); !errors.As(err, &rpcErr) || string(rpcErr.Data) != `{"class":"not found"}` {
		t.Fatalf("not found: %v, data %s", err, rpcErr.Data)
	}
	if _, err := d.store.PostMessage("sw", "hitl", strings.Repeat("x", maxRPCResponseBytes), ""); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(t.Context(), "swarm.board", map[string]any{"swarmId": "sw"}, nil); !errors.As(err, &rpcErr) || !strings.Contains(rpcErr.Message, "exceeds the limit") {
		t.Fatalf("oversized result: %v", err)
	}
}

func TestConcludeForgetsSwarm(t *testing.T) {
	t.Parallel()
	d, client := quietDaemon(t, nil, nil)
	ctx := t.Context()
	if err := client.Call(ctx, "swarm.create", map[string]any{"swarmId": "sw", "preferredHarness": "claude"}, nil); err != nil {
		t.Fatal(err)
	}
	var hostSnap swarm.HostSessionSnapshot
	if err := client.Call(ctx, "host.session.snapshot", map[string]any{"swarmId": "sw"}, &hostSnap); err != nil {
		t.Fatal(err)
	}
	d.watchdogFor("sw")
	one, releaseOne := d.mutationsFor("sw")
	two, releaseTwo := d.mutationsFor("SW.")
	if one != two {
		t.Fatal("two users of one swarm got different mutexes")
	}
	releaseOne()
	if three, release := d.mutationsFor("sw"); three != two {
		t.Fatal("mutexes replaced while in use")
	} else {
		release()
	}
	releaseTwo()
	if err := client.Call(ctx, "swarm.conclude", map[string]any{"swarmId": "sw"}, nil); err != nil {
		t.Fatal(err)
	}
	d.prefMu.RLock()
	preferred := len(d.preferred)
	d.prefMu.RUnlock()
	d.wdMu.Lock()
	watchdogs := len(d.swarmWDs)
	d.wdMu.Unlock()
	d.mutationsMu.Lock()
	mutations := len(d.mutations)
	d.mutationsMu.Unlock()
	d.hostSessions.mu.Lock()
	hostSessions := len(d.hostSessions.sessions)
	d.hostSessions.mu.Unlock()
	if preferred+watchdogs+mutations+hostSessions != 0 {
		t.Fatalf("left after conclude: %d preferences, %d watchdogs, %d mutexes, %d host sessions", preferred, watchdogs, mutations, hostSessions)
	}
}
