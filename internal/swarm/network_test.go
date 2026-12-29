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
	for _, result := range []string{`{}`, `null`, `{"clientId":"c"}`} {
		t.Run(result, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"result":%s}`, result)
			}))
			defer server.Close()
			c := NewClient(DaemonInfo{URL: server.URL})
			ctx := t.Context()
			if _, err := c.AcquireLock(ctx, "s", "c", "", "", 60, false); err == nil {
				t.Error("acquire accepted a missing lockId")
			}
			if _, err := c.HeartbeatLock(ctx, "s", "l", "c", 60); err == nil {
				t.Error("heartbeat accepted a missing lockId")
			}
			if result != "null" {
				if _, err := c.GetLock(ctx, "s"); err == nil {
					t.Error("status accepted a missing lockId")
				}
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
	const lease = `{"lockId":"l","fencingToken":9}`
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
