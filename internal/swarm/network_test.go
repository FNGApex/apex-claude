package swarm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPrivateNetworkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		ips               string
		private, loopback bool
	}{
		{"127.0.0.0 127.255.255.255 ::1 ::ffff:127.0.0.1", true, true},
		{"10.0.0.0 10.255.255.255 172.16.0.0 172.31.255.255 192.168.0.0 192.168.255.255", true, false},
		{"100.64.0.0 100.127.255.255 ::ffff:100.64.0.1 169.254.0.0 169.254.255.255", true, false},
		{"fc00:: fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff fe80:: febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true, false},
		{"0.0.0.0 9.255.255.255 11.0.0.0 126.255.255.255 128.0.0.0 172.15.255.255 172.32.0.0 192.167.255.255 192.169.0.0", false, false},
		{"100.63.255.255 100.128.0.0 169.253.255.255 169.255.0.0 224.0.0.1 :: ::ffff:8.8.8.8 fbff:: fe00:: fe7f:: fec0:: ff02::1", false, false},
	} {
		for _, ip := range strings.Fields(tc.ips) {
			if IsPrivateNetworkIP(net.ParseIP(ip)) != tc.private {
				t.Errorf("unexpected private classification for %s", ip)
			}
			for _, addr := range []string{ip, net.JoinHostPort(ip, "1234")} {
				if IsPrivateRemoteAddr(addr) != tc.private || IsLoopbackRemoteAddr(addr) != tc.loopback {
					t.Errorf("unexpected peer classification for %s", addr)
				}
			}
		}
	}
	if !IsPrivateRemoteAddr("[fe80::1%eth0]:5000") {
		t.Error("expected scoped link-local peer")
	}
	for _, addr := range []string{"", "localhost:80", "10.0.0.1:bad", "[::1]:65536", "127.0.0.1, 8.8.8.8"} {
		if IsPrivateRemoteAddr(addr) || IsLoopbackRemoteAddr(addr) {
			t.Errorf("accepted invalid peer %q", addr)
		}
	}
}

func TestResolveRemoteInfo(t *testing.T) {
	for raw, want := range map[string]string{
		" http://192.168.1.3:8080/// ":       "http://192.168.1.3:8080",
		"https://tunnel.example/host/a%2Fb/": "https://tunnel.example/host/a%2Fb",
		"http://[::1]:1234/":                 "http://[::1]:1234",
	} {
		info, err := ResolveRemoteInfo(raw, " secret ")
		if err != nil || info.URL != want || info.Token != "secret" {
			t.Errorf("ResolveRemoteInfo(%q) got URL %q, err %v or incorrect token", raw, info.URL, err)
		}
	}
	for _, raw := range []string{"", "localhost", "ftp://host", "https://", "http://:80", "http://host:0",
		"http://host:65536", "http://host:", "http://[bad]", "http://::1", "http://bad host",
		"https://user:secret@host", "http://host/?token=secret", "http://host#secret"} {
		if _, err := ResolveRemoteInfo(raw, "secret"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid URL accepted or leaked credentials for %q", raw)
		}
	}
	for _, token := range []string{"", "  ", "secret token", "secret\x00", "secret\tfoo", "secret\r\n", "secret\nX: bad"} {
		if _, err := ResolveRemoteInfo("http://host", token); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("invalid token accepted or echoed")
		}
	}
}

func TestClientRejectsRedirects(t *testing.T) {
	// Same hostname, different port. Go would normally forward Authorization.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect reached the second service")
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	c := NewClient(DaemonInfo{URL: server.URL, Token: "secret"})
	if err := c.Ping(t.Context()); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("RPC redirect: %v", err)
	}
	if err := c.StreamEventsSince(t.Context(), "5", nil); err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("SSE redirect: %v", err)
	}
}

func TestClientStreamEventsReconnect(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/prefix/events" ||
			r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("wrong SSE endpoint or headers")
		}
		n := calls.Add(1)
		if n == 1 && r.Header.Values("Last-Event-ID") != nil || n == 2 && r.Header.Get("Last-Event-ID") != "event-1" {
			t.Errorf("unexpected Last-Event-ID on connection %d", n)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "id: event-%d\nevent: update\ndata: %d\n\n", n, n)
	}))
	defer server.Close()
	c := NewClient(DaemonInfo{URL: server.URL + "/prefix/", Token: "secret"})
	var events []DaemonEvent
	collect := func(ev DaemonEvent) { events = append(events, ev) }
	if err := c.StreamEvents(t.Context(), collect); err != nil || len(events) != 1 {
		t.Fatalf("initial stream: %v, %v", events, err)
	}
	if err := c.StreamEventsSince(t.Context(), events[0].ID, collect); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].ID != "event-2" || events[1].Type != "update" || string(events[1].Data) != "2" {
		t.Errorf("unexpected events: %v", events)
	}
}

func TestClientPingInfo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		response string
		wantErr  string
		legacy   bool
	}{
		{"host", 200, `{"result":{"version":"current","pid":42,"hostName":"server","capabilities":["sleep"]}}`, "", false},
		{"legacy", 200, `{"error":{"code":-32601,"message":"method not found"}}`, "", true},
		{"auth", 401, `{"error":{"code":-32601}}`, "HTTP 401", false},
		{"http", 404, "method not found", "HTTP 404", false},
		{"rpc", 200, `{"error":{"code":-32000,"message":"method not found"}}`, "-32000", false},
		{"invalid JSON", 200, "{", "decode", false},
		{"invalid result", 200, `{"result":{"pid":"oops"}}`, "decode", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/prefix/rpc" ||
					r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong RPC endpoint or headers")
				}
				var req jsonRPCRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if calls.Add(1) == 1 {
					if req.Method != "host.info" {
						t.Errorf("unexpected first method: %s", req.Method)
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.response)
					return
				}
				if !tc.legacy || req.Method != "ping" {
					t.Errorf("unexpected fallback: %s", req.Method)
				}
				fmt.Fprint(w, `{"result":{"ok":true,"version":"old","pid":7}}`)
			}))
			defer server.Close()
			c := NewClient(DaemonInfo{URL: server.URL + "/prefix", Token: "secret"})
			host, err := c.PingInfo(t.Context())
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || calls.Load() != 1 {
					t.Fatalf("expected %q without fallback, got %v after %d calls", tc.wantErr, err, calls.Load())
				}
			case err != nil:
				t.Fatal(err)
			case tc.legacy:
				if calls.Load() != 2 || host.Version != "old" || host.PID != 7 || host.URL != c.Info().URL {
					t.Errorf("unexpected legacy info: %+v", host)
				}
			default:
				if calls.Load() != 1 || host.Version != "current" || host.PID != 42 || host.HostName != "server" ||
					!reflect.DeepEqual(host.Capabilities, []string{"sleep"}) {
					t.Errorf("unexpected host info: %+v", host)
				}
			}
		})
	}
}

func TestClientRejectsMissingRPCResult(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"error":null}`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			c := NewClient(DaemonInfo{URL: server.URL})
			if err := c.ReleaseLock(t.Context(), "s", "l", "c", false); err == nil {
				t.Error("release accepted a missing result")
			}
			if _, err := c.GetLock(t.Context(), "s"); err == nil {
				t.Error("status treated a missing result as unlocked")
			}
		})
	}
}

func TestClientRejectsEmptyLockAndPowerResults(t *testing.T) {
	for _, result := range []string{`{}`, `null`, `{"clientId":"c"}`, `{"lockId":"l"}`} {
		t.Run(result, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"result":%s}`, result)
			}))
			defer server.Close()
			c := NewClient(DaemonInfo{URL: server.URL})
			ctx := t.Context()
			if _, err := c.AcquireLock(ctx, "s", "c", "", "", 60, false); err == nil && result != `{"lockId":"l"}` {
				t.Error("acquire accepted a missing lockId")
			}
			if _, err := c.HeartbeatLock(ctx, "s", "l", "c", 60); err == nil && result != `{"lockId":"l"}` {
				t.Error("heartbeat accepted a missing lockId")
			}
			// A host redacts the lock id from status, so only the holder's clientId is required.
			if l, err := c.GetLock(ctx, "s"); result == `{"clientId":"c"}` {
				if err != nil || l == nil || l.ClientID != "c" || l.LockID != "" {
					t.Errorf("status rejected a redacted lock: %+v, %v", l, err)
				}
			} else if result != "null" && err == nil {
				t.Error("status accepted a lock without clientId")
			}
			if _, err := c.SleepSwarm(ctx, "s", "", "l"); err == nil {
				t.Error("sleep accepted empty metadata")
			}
			if _, err := c.WakeSwarm(ctx, "s", "l"); err == nil {
				t.Error("wake accepted empty metadata")
			}
		})
	}
}

func TestClientLockAndPowerRPC(t *testing.T) {
	const lease = `{"lockId":"l","clientId":"c","fencingToken":9}`
	want := []struct {
		method string
		params map[string]any
		result string
	}{
		{"swarm.lock.acquire", map[string]any{"swarmId": "s", "clientId": "c", "clientLabel": "label", "sessionId": "session", "ttlSeconds": 60.0, "force": true}, lease},
		{"swarm.lock.heartbeat", map[string]any{"swarmId": "s", "lockId": "l", "clientId": "c", "ttlSeconds": 90.0}, lease},
		{"swarm.lock.status", map[string]any{"swarmId": "s"}, lease},
		{"swarm.sleep", map[string]any{"swarmId": "s", "reason": "idle", "lockId": "l"}, `{"powerState":"sleeping"}`},
		{"swarm.wake", map[string]any{"swarmId": "s", "lockId": "l"}, `{"powerState":"awake"}`},
		{"swarm.lock.release", map[string]any{"swarmId": "s", "lockId": "l", "clientId": "c", "force": false}, "null"},
		{"swarm.lock.status", map[string]any{"swarmId": "s"}, "null"},
		{"swarm.wake", map[string]any{"swarmId": "s", "lockId": "wrong"}, ""},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		i := int(calls.Add(1)) - 1
		if i >= len(want) || req.Method != want[i].method || !reflect.DeepEqual(req.Params, want[i].params) {
			t.Errorf("unexpected request %d: %+v", i, req)
			return
		}
		if want[i].result == "" {
			fmt.Fprint(w, `{"error":{"code":-32000,"message":"locked"}}`)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, req.ID, want[i].result)
	}))
	defer server.Close()
	c := NewClient(DaemonInfo{URL: server.URL, Token: "secret"})
	ctx := t.Context()
	lock, err := c.AcquireLock(ctx, "s", "c", "label", "session", 60, true)
	if err != nil || lock.LockID != "l" || lock.FencingToken != 9 {
		t.Fatalf("acquire: %+v, %v", lock, err)
	}
	if renewed, err := c.HeartbeatLock(ctx, "s", "l", "c", 90); err != nil || renewed.LockID != "l" {
		t.Fatalf("heartbeat: %+v, %v", renewed, err)
	}
	if active, err := c.GetLock(ctx, "s"); err != nil || active == nil || active.LockID != "l" {
		t.Fatalf("status: %+v, %v", active, err)
	}
	if meta, err := c.SleepSwarm(ctx, "s", "idle", "l"); err != nil || meta.PowerState != "sleeping" {
		t.Fatalf("sleep: %+v, %v", meta, err)
	}
	if meta, err := c.WakeSwarm(ctx, "s", "l"); err != nil || meta.PowerState != "awake" {
		t.Fatalf("wake: %+v, %v", meta, err)
	}
	if err := c.ReleaseLock(ctx, "s", "l", "c", false); err != nil {
		t.Fatal(err)
	}
	if active, err := c.GetLock(ctx, "s"); err != nil || active != nil {
		t.Fatalf("expected unlocked, got %+v, %v", active, err)
	}
	var rpcErr *RPCError
	if _, err := c.WakeSwarm(ctx, "s", "wrong"); !errors.As(err, &rpcErr) || rpcErr.Code != -32000 {
		t.Errorf("expected lock error, got %v", err)
	}
}

// leaseHost answers lock RPCs with a settable grant and records the lockId each call presented.
type leaseHost struct {
	mu     sync.Mutex
	lockID string
	token  int
	code   int // non-zero: answer every call with this error
	sent   []any
	hold   map[string]chan struct{} // method: signal arrival, then wait before answering
}

func newLeaseHost(t *testing.T) (*leaseHost, *Client) {
	t.Helper()
	h := &leaseHost{lockID: "l1", token: 1, hold: map[string]chan struct{}{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		h.mu.Lock()
		h.sent = append(h.sent, req.Params["lockId"])
		reply := fmt.Sprintf(`{"result":{"lockId":%q,"clientId":"c","fencingToken":%d}}`, h.lockID, h.token)
		if h.code != 0 {
			reply = fmt.Sprintf(`{"error":{"code":%d,"message":"refused"}}`, h.code)
		}
		gate := h.hold[req.Method]
		delete(h.hold, req.Method)
		h.mu.Unlock()
		if gate != nil {
			gate <- struct{}{}
			<-gate
		}
		fmt.Fprint(w, reply)
	}))
	t.Cleanup(server.Close)
	return h, NewClient(DaemonInfo{URL: server.URL})
}

func (h *leaseHost) set(lockID string, token, code int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lockID, h.token, h.code = lockID, token, code
}

// presented acquires and returns the lockId that call carried, or nil.
func (h *leaseHost) presented(t *testing.T, c *Client, swarmID, clientID string) any {
	t.Helper()
	h.mu.Lock()
	n := len(h.sent)
	h.mu.Unlock()
	_, _ = c.AcquireLock(t.Context(), swarmID, clientID, "", "", 60, false)
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sent[n]
}

func TestClientPresentsItsHeldLockID(t *testing.T) {
	h, c := newLeaseHost(t)
	ctx := t.Context()
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("first acquire presented %v", got)
	}
	if got := h.presented(t, c, "s", "c"); got != "l1" {
		t.Fatalf("re-acquire presented %v, want l1", got)
	}
	for _, other := range [][2]string{{"s", "other"}, {"t", "c"}} {
		if got := h.presented(t, c, other[0], other[1]); got != nil {
			t.Fatalf("acquire of %v presented %v", other, got)
		}
	}

	// Release forgets the id, and the next grant is remembered.
	if err := c.ReleaseLock(ctx, "s", "l1", "c", false); err != nil {
		t.Fatal(err)
	}
	h.set("l2", 2, 0)
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("acquire after release presented %v", got)
	}
	if err := c.ReleaseLock(ctx, "s", "", "", true); err != nil {
		t.Fatal(err)
	}
	h.set("l3", 3, 0)
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("acquire after forced release presented %v", got)
	}

	// Only a lock refusal of a call that used the id forgets it.
	h.set("l3", 3, -32000)
	_, _ = c.SleepSwarm(ctx, "s", "", "l3")
	h.set("l3", 3, RPCCodeLocked)
	_, _ = c.SleepSwarm(ctx, "s", "", "unrelated")
	if got := h.presented(t, c, "s", "c"); got != "l3" {
		t.Fatalf("presented %v, want l3", got)
	}
	// That acquire was itself refused.
	h.set("l4", 4, 0)
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("presented a refused id: %v", got)
	}
	h.set("l4", 4, RPCCodeLocked)
	_ = c.Call(ctx, "swarm.wake", map[string]any{"swarmId": "s", "lockId": "l4"}, nil)
	h.set("l5", 5, 0)
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("presented %v after a refused wake", got)
	}

	// A heartbeat teaches a client that did not acquire, such as one rebuilt after a reconnect.
	h2, c2 := newLeaseHost(t)
	if _, err := c2.HeartbeatLock(ctx, "s", "l1", "c", 60); err != nil {
		t.Fatal(err)
	}
	if got := h2.presented(t, c2, "s", "c"); got != "l1" {
		t.Fatalf("after a heartbeat presented %v", got)
	}
}

func TestClientIgnoresLateLeaseReplies(t *testing.T) {
	h, c := newLeaseHost(t)
	ctx := t.Context()
	// late starts a heartbeat whose reply, carrying the current grant, arrives only after meanwhile has run.
	late := func(meanwhile func()) {
		t.Helper()
		gate := make(chan struct{})
		h.mu.Lock()
		h.hold["swarm.lock.heartbeat"] = gate
		h.mu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := c.HeartbeatLock(ctx, "s", "old", "c", 60)
			done <- err
		}()
		<-gate
		meanwhile()
		gate <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	h.presented(t, c, "s", "c")
	late(func() {
		if err := c.ReleaseLock(ctx, "s", "l1", "c", false); err != nil {
			t.Fatal(err)
		}
	})
	if got := h.presented(t, c, "s", "other"); got != nil {
		t.Fatalf("presented %v", got)
	}
	h.set("l1", 1, -32000)
	if got := h.presented(t, c, "s", "c"); got != nil {
		t.Fatalf("a late reply restored a released id: %v", got)
	}

	h.set("l2", 2, 0)
	h.presented(t, c, "s", "c")
	late(func() {
		h.set("l3", 3, 0)
		h.presented(t, c, "s", "c")
	})
	h.set("l3", 3, -32000)
	if got := h.presented(t, c, "s", "c"); got != "l3" {
		t.Fatalf("after a late reply presented %v, want the newer l3", got)
	}
}

func TestClientNullAndOversizedResults(t *testing.T) {
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body.Load())
	}))
	defer server.Close()
	c := NewClient(DaemonInfo{URL: server.URL})
	ctx := t.Context()

	body.Store(`{"result":null}`)
	var meta SwarmMeta
	var text string
	for _, out := range []any{&meta, &text} {
		if err := c.Call(ctx, "swarm.create", nil, out); err == nil || !strings.Contains(err.Error(), "swarm.create: null result") {
			t.Errorf("null into %T: %v", out, err)
		}
	}
	lock := &SwarmLock{}
	list := []int{1}
	dict := map[string]int{"a": 1}
	var anything any = 1
	for _, out := range []any{&lock, &list, &dict, &anything, nil} {
		if err := c.Call(ctx, "swarm.lock.status", nil, out); err != nil {
			t.Errorf("null into %T: %v", out, err)
		}
	}
	if lock != nil || list != nil || dict != nil || anything != nil {
		t.Errorf("null left values behind: %v %v %v %v", lock, list, dict, anything)
	}

	body.Store(`{"result":"` + strings.Repeat("x", maxRPCResponseBytes) + `"}`)
	err := c.Call(ctx, "host.session.snapshot", nil, &text)
	if err == nil || !strings.Contains(err.Error(), "host.session.snapshot: response too large") {
		t.Fatalf("oversized response: %v", err)
	}
	const frame = len(`{"result":""}`)
	body.Store(`{"result":"` + strings.Repeat("x", maxRPCResponseBytes-frame) + `"}`)
	if err := c.Call(ctx, "host.session.snapshot", nil, &text); err != nil || len(text) != maxRPCResponseBytes-frame {
		t.Fatalf("response at the limit: %d bytes, %v", len(text), err)
	}
}
