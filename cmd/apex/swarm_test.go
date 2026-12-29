package main

import (
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"apex/internal/swarm"
)

const testToken = "s3cr3t-token-value"

type rpcCall struct {
	method, auth string
	params       map[string]any
}

type fakeDaemon struct {
	*httptest.Server
	mu    sync.Mutex
	calls []rpcCall
}

// newFakeDaemon answers each method with reply's result, or with its error when non-nil.
func newFakeDaemon(t *testing.T, reply func(method string) (any, *swarm.RPCError)) *fakeDaemon {
	t.Helper()
	d := &fakeDaemon{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		d.mu.Lock()
		d.calls = append(d.calls, rpcCall{req.Method, r.Header.Get("Authorization"), req.Params})
		d.mu.Unlock()
		result, rpcErr := reply(req.Method)
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *fakeDaemon) methods() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.calls {
		out = append(out, c.method)
	}
	return out
}

func (d *fakeDaemon) last() rpcCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[len(d.calls)-1]
}

func okReply(method string) (any, *swarm.RPCError) {
	lock := map[string]any{"lockId": "L1", "swarmId": "sw", "clientId": "c1", "clientLabel": "laptop", "fencingToken": 1}
	switch method {
	case "swarm.list", "swarm.archived.list":
		return []any{map[string]any{"swarmId": "remote-sw", "title": "Remote", "live": true, "lock": lock}}, nil
	case "swarm.board", "swarm.hitl":
		return []any{}, nil
	case "swarm.lock.acquire", "swarm.lock.heartbeat", "swarm.lock.status":
		return lock, nil
	case "swarm.sleep":
		return map[string]any{"swarmId": "sw", "powerState": "sleeping"}, nil
	case "host.info":
		return map[string]any{"version": "9.9", "pid": 42, "hostName": "box"}, nil
	}
	return map[string]any{"swarmId": "sw"}, nil
}

// swarmFixture makes a local state dir with one swarm and isolates the environment.
func swarmFixture(t *testing.T) (dir, stateDir, swarmID string) {
	t.Helper()
	dir, stateDir = t.TempDir(), t.TempDir()
	t.Setenv("APEX_STATE_DIR", stateDir)
	t.Setenv("APEX_SWARM_URL", "")
	t.Setenv("APEX_SWARM_TOKEN", "")
	meta, err := swarm.NewStore(stateDir).CreateSwarm(swarm.CreateSwarmOpts{Title: "Local Secret Swarm", RepoPaths: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	return dir, stateDir, meta.SwarmID
}

func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		out[p] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func remoteVerbs(swarmID string) [][]string {
	return [][]string{
		{"status"},
		{"list"},
		{"list", "--archived"},
		{"board", swarmID},
		{"features", swarmID},
		{"merges", swarmID},
		{"watchdog"},
		{"hitl", swarmID},
		{"start", "--title", "t"},
		{"request", swarmID, "do", "it"},
		{"archive", swarmID},
		{"conclude", swarmID},
		{"sleep", swarmID},
		{"wake", swarmID},
		{"lock", swarmID},
		{"lock", swarmID, "--acquire"},
		{"lock", swarmID, "--release", "--lock", "L1"},
		{"lock", swarmID, "--force"},
		{"host-info"},
	}
}

func TestSwarmRemoteNeverTouchesLocalState(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	local := newFakeDaemon(t, okReply)
	if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{URL: local.URL, Token: "local-token"}); err != nil {
		t.Fatal(err)
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	failing := func(code int) string {
		return newFakeDaemon(t, func(string) (any, *swarm.RPCError) {
			return nil, &swarm.RPCError{Code: code, Message: "nope " + testToken}
		}).URL
	}
	unauthorized := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad token "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer unauthorized.Close()
	before := treeSnapshot(t, stateDir)

	for name, host := range map[string]string{
		"unreachable": dead.URL, "rpc error": failing(-32000), "old daemon": failing(-32601), "401": unauthorized.URL,
	} {
		for _, verb := range remoteVerbs(id) {
			args := append([]string{"swarm"}, verb...)
			args = append(args, "--host", host, "--token", testToken)
			rc, out, errOut := apex(t, dir, args...)
			// host-info may succeed against an old daemon through the client's ping fallback.
			if rc == 0 && !(name == "old daemon" && verb[0] == "host-info") {
				t.Errorf("%s %v: succeeded: %s", name, verb, out)
			}
			if strings.Contains(out+errOut, testToken) || strings.Contains(out, "Local Secret") {
				t.Errorf("%s %v: leaked: %q %q", name, verb, out, errOut)
			}
		}
	}
	if got := local.methods(); len(got) != 0 {
		t.Errorf("local daemon was called: %v", got)
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, stateDir)) {
		t.Error("local state changed")
	}
}

func TestSwarmRemoteFlagsAndEnv(t *testing.T) {
	dir, _, _ := swarmFixture(t)
	d := newFakeDaemon(t, okReply)
	rc, _, errOut := apex(t, dir, "swarm", "list", "--host", d.URL)
	if rc != 64 || !strings.Contains(strings.ToLower(errOut), "token") || strings.Contains(errOut, "invalid --host") || len(d.methods()) != 0 {
		t.Fatalf("missing token: rc=%d %q calls=%v", rc, errOut, d.methods())
	}
	for name, args := range map[string][]string{
		"before verb":      {"swarm", "--host", d.URL, "--token", testToken, "board", "sw"},
		"after positional": {"swarm", "board", "sw", "--host=" + d.URL, "--token=" + testToken},
		"split":            {"swarm", "--host", d.URL, "board", "sw", "--token", testToken},
	} {
		if rc, _, errOut := apex(t, dir, args...); rc != 0 {
			t.Fatalf("%s: rc=%d %s", name, rc, errOut)
		}
		if c := d.last(); c.method != "swarm.board" || c.auth != "Bearer "+testToken || c.params["swarmId"] != "sw" {
			t.Fatalf("%s: %+v", name, c)
		}
	}

	t.Setenv("APEX_SWARM_URL", d.URL)
	t.Setenv("APEX_SWARM_TOKEN", testToken)
	rc, out, errOut := apex(t, dir, "swarm", "status")
	if rc != 0 || !strings.Contains(out, "awake  locked by laptop") || !strings.Contains(out, "| remote |") {
		t.Fatalf("status: rc=%d %q %q", rc, out, errOut)
	}
	if c := d.last(); c.auth != "Bearer "+testToken {
		t.Fatalf("env token not sent: %+v", c)
	}
	rc, out, _ = apex(t, dir, "swarm", "--json", "list")
	if rc != 0 || !strings.Contains(out, `"powerState": "awake"`) || strings.Contains(out, testToken) {
		t.Fatalf("list: rc=%d %s", rc, out)
	}

	// Remote start and request send no local path.
	apex(t, dir, "swarm", "start", "--title", "t")
	if c := d.last(); c.params["repoPaths"] != nil {
		t.Fatalf("start sent local repo: %v", c.params)
	}
	apex(t, dir, "swarm", "request", "sw", "go")
	if c := d.last(); c.params["repoPath"] != nil {
		t.Fatalf("request sent local repo: %v", c.params)
	}

	for _, args := range [][]string{
		{"swarm", "--host", "", "list"},
		{"swarm", "list", "--host", "http://user:pw@example.invalid"},
		{"swarm", "list", "--host", "ftp://example.invalid"},
		{"swarm", "list", "--tokne=" + testToken},
	} {
		rc, out, errOut := apex(t, dir, args...)
		if rc != 64 || strings.Contains(out+errOut, testToken) || strings.Contains(errOut, "pw@") {
			t.Errorf("%v: rc=%d %q", args, rc, errOut)
		}
	}
}

func TestSwarmNewVerbsRPC(t *testing.T) {
	dir, _, _ := swarmFixture(t)
	d := newFakeDaemon(t, okReply)
	t.Setenv("APEX_SWARM_URL", d.URL)
	t.Setenv("APEX_SWARM_TOKEN", testToken)
	for _, tc := range []struct {
		args   []string
		method string
		params map[string]any
		out    string
	}{
		{[]string{"sleep", "sw", "--reason", "night", "--lock", "L1"}, "swarm.sleep", map[string]any{"swarmId": "sw", "reason": "night", "lockId": "L1"}, "sleeping"},
		{[]string{"wake", "sw", "--lock", "L1"}, "swarm.wake", map[string]any{"swarmId": "sw", "lockId": "L1"}, "awake"},
		{[]string{"lock", "sw"}, "swarm.lock.status", map[string]any{"swarmId": "sw"}, "locked by laptop"},
		{[]string{"lock", "sw", "--acquire", "--client", "c1", "--label", "laptop", "--ttl", "30"}, "swarm.lock.acquire", map[string]any{"swarmId": "sw", "clientId": "c1", "clientLabel": "laptop", "ttlSeconds": float64(30)}, "lock=L1"},
		{[]string{"lock", "sw", "--release", "--lock", "L1", "--client", "c1"}, "swarm.lock.release", map[string]any{"swarmId": "sw", "lockId": "L1", "clientId": "c1"}, "released"},
		{[]string{"host-info"}, "host.info", nil, "host: box"},
	} {
		rc, out, errOut := apex(t, dir, append([]string{"swarm"}, tc.args...)...)
		if rc != 0 || !strings.Contains(out, tc.out) {
			t.Fatalf("%v: rc=%d %q %q", tc.args, rc, out, errOut)
		}
		c := d.last()
		if c.auth != "Bearer "+testToken {
			t.Errorf("%v: expected bearer authentication", tc.args)
		}
		if c.method != tc.method {
			t.Fatalf("%v: method %s", tc.args, c.method)
		}
		for k, v := range tc.params {
			if c.params[k] != v {
				t.Errorf("%v: param %s = %v, want %v", tc.args, k, c.params[k], v)
			}
		}
	}
	for _, args := range [][]string{
		{"sleep"},
		{"lock", "sw", "--acquire", "--release"},
		{"lock", "sw", "--status", "--force"},
		{"lock", "sw", "--release"},
		{"lock", "sw", "--acquire", "--ttl", "-1"},
	} {
		if rc, _, _ := apex(t, dir, append([]string{"swarm"}, args...)...); rc != 64 {
			t.Errorf("%v: rc=%d, want 64", args, rc)
		}
	}
}

func TestSwarmLiveDaemonNotBypassed(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	code := -32000
	d := newFakeDaemon(t, func(method string) (any, *swarm.RPCError) {
		if method == "ping" {
			return map[string]any{"ok": true}, nil
		}
		return nil, &swarm.RPCError{Code: code, Message: "swarm is locked"}
	})
	if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{URL: d.URL, Token: testToken}); err != nil {
		t.Fatal(err)
	}
	before := treeSnapshot(t, stateDir)
	for _, verb := range remoteVerbs(id) {
		if verb[0] == "host-info" {
			continue
		}
		if rc, out, errOut := apex(t, dir, append([]string{"swarm"}, verb...)...); rc == 0 {
			t.Errorf("%v: bypassed daemon error: %q %q", verb, out, errOut)
		}
	}
	// An older daemon: legacy verbs still use the store, new verbs do not write beneath it.
	code = -32601
	for _, verb := range [][]string{{"sleep", id}, {"wake", id}, {"lock", id, "--acquire"}} {
		if rc, _, _ := apex(t, dir, append([]string{"swarm"}, verb...)...); rc == 0 {
			t.Errorf("%v: fell back to disk", verb)
		}
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, stateDir)) {
		t.Error("local state changed")
	}
	rc, out, errOut := apex(t, dir, "swarm", "list")
	if rc != 0 || !strings.Contains(out, "Local Secret Swarm") {
		t.Fatalf("legacy fallback: rc=%d %q %q", rc, out, errOut)
	}
}

func TestSwarmInvalidDiscoveryBlocksSleep(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	for _, data := range []string{
		`{"token":"` + testToken + `",`,
		`{"url":"http://user:` + testToken + `@%"}`,
	} {
		if err := os.WriteFile(swarm.DaemonInfoPath(stateDir), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		before := treeSnapshot(t, stateDir)
		rc, out, errOut := apex(t, dir, "swarm", "sleep", id)
		if rc != 2 || !strings.Contains(errOut, "swarmd.json") || strings.Contains(out+errOut, testToken) {
			t.Fatalf("sleep: rc=%d %q %q", rc, out, errOut)
		}
		if !reflect.DeepEqual(before, treeSnapshot(t, stateDir)) {
			t.Fatal("sleep changed local state with invalid daemon metadata")
		}
	}
}

func TestSwarmConnectionRefusedAllowsOfflineSleep(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	d := httptest.NewServer(http.NotFoundHandler())
	d.Close()
	if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{URL: d.URL, Token: testToken}); err != nil {
		t.Fatal(err)
	}
	if rc, out, errOut := apex(t, dir, "swarm", "sleep", id); rc != 0 || !strings.Contains(out, "sleeping") {
		t.Fatalf("sleep: rc=%d %q %q", rc, out, errOut)
	}
}

func TestSwarmUnansweredPing(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	d := newFakeDaemon(t, func(string) (any, *swarm.RPCError) {
		return nil, &swarm.RPCError{Code: -32000, Message: "unauthorized " + testToken}
	})
	if err := swarm.WriteDaemonInfo(stateDir, swarm.DaemonInfo{URL: d.URL, Token: testToken}); err != nil {
		t.Fatal(err)
	}
	before := treeSnapshot(t, stateDir)
	rc, out, errOut := apex(t, dir, "swarm", "conclude", id)
	if rc == 0 || strings.Contains(out+errOut, testToken) {
		t.Fatalf("conclude: rc=%d %q %q", rc, out, errOut)
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, stateDir)) {
		t.Error("local state changed")
	}
	if rc, _, errOut := apex(t, dir, "swarm", "list"); rc != 0 {
		t.Fatalf("list should still read: rc=%d %s", rc, errOut)
	}
}

func TestSwarmOfflinePowerWithLock(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	lock, err := swarm.NewStore(stateDir).AcquireLock(id, "a", "", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"sleep", "wake"} {
		if rc, _, errOut := apex(t, dir, "swarm", verb, id, "--lock", "stale"); rc != 3 {
			t.Fatalf("%s with stale lock: rc=%d %q", verb, rc, errOut)
		}
		if rc, _, errOut := apex(t, dir, "swarm", verb, id, "--lock", lock.LockID); rc != 0 {
			t.Fatalf("%s with current lock: rc=%d %q", verb, rc, errOut)
		}
	}
}

func TestSwarmOfflineVerbs(t *testing.T) {
	dir, _, id := swarmFixture(t)
	for _, tc := range []struct {
		args []string
		rc   int
		out  string
	}{
		{[]string{"status"}, 0, "awake"},
		{[]string{"lock", id}, 0, "unlocked"},
		{[]string{"lock", id, "--acquire", "--client", "a", "--label", "alice"}, 0, "locked by alice"},
		{[]string{"lock", id, "--acquire", "--client", "b"}, 3, ""},
		{[]string{"sleep", id}, 3, ""},
		{[]string{"list"}, 0, "locked by alice"},
		{[]string{"lock", id, "--release", "--force"}, 0, "released"},
		{[]string{"sleep", id, "--reason", "night"}, 0, "sleeping"},
		{[]string{"list"}, 0, "sleeping"},
		{[]string{"wake", id}, 0, "awake"},
		{[]string{"host-info"}, 2, ""},
	} {
		rc, out, errOut := apex(t, dir, append([]string{"swarm"}, tc.args...)...)
		if rc != tc.rc || !strings.Contains(out, tc.out) {
			t.Fatalf("%v: rc=%d %q %q", tc.args, rc, out, errOut)
		}
	}
}

func TestSwarmLockFlagSentOverRPC(t *testing.T) {
	dir, _, _ := swarmFixture(t)
	d := newFakeDaemon(t, okReply)
	t.Setenv("APEX_SWARM_URL", d.URL)
	t.Setenv("APEX_SWARM_TOKEN", testToken)
	for _, tc := range []struct {
		args   []string
		method string
	}{
		{[]string{"request", "sw", "do", "it", "--lock", "L1"}, "swarm.request"},
		{[]string{"archive", "sw", "--lock", "L1"}, "swarm.archive.checkpoint"},
		{[]string{"conclude", "sw", "--lock", "L1"}, "swarm.conclude"},
		{[]string{"lock", "sw", "--acquire", "--lock", "L1"}, "swarm.lock.acquire"},
	} {
		if rc, _, errOut := apex(t, dir, append([]string{"swarm"}, tc.args...)...); rc != 0 {
			t.Fatalf("%v: rc=%d %q", tc.args, rc, errOut)
		}
		if c := d.last(); c.method != tc.method || c.params["lockId"] != "L1" {
			t.Errorf("%v: sent %s %v", tc.args, c.method, c.params)
		}
	}
}

func TestSwarmOfflineMutationsHonorLock(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	st := swarm.NewStore(stateDir)
	lock, err := st.AcquireLock(id, "a", "alice", "", 60, false)
	if err != nil {
		t.Fatal(err)
	}
	verbs := [][]string{{"request", id, "do", "it"}, {"archive", id}, {"conclude", id}}
	before := treeSnapshot(t, st.SwarmDir(id))
	for _, verb := range verbs {
		for _, extra := range [][]string{nil, {"--lock", "stale"}} {
			args := append(append([]string{"swarm"}, verb...), extra...)
			if rc, _, errOut := apex(t, dir, args...); rc != 3 || !strings.Contains(errOut, "held by alice") || strings.Contains(errOut, lock.LockID) {
				t.Errorf("%v: rc=%d %q", args, rc, errOut)
			}
		}
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, st.SwarmDir(id))) {
		t.Fatal("a refused verb changed the swarm")
	}
	for _, verb := range verbs {
		args := append(append([]string{"swarm"}, verb...), "--lock", lock.LockID)
		if rc, _, errOut := apex(t, dir, args...); rc != 0 {
			t.Fatalf("%v: rc=%d %q", args, rc, errOut)
		}
	}
}

func TestSwarmDaemonErrorExitCodes(t *testing.T) {
	dir, _, _ := swarmFixture(t)
	const held = `swarm is locked: "sw" is held by alice (a) until later`
	reply := &swarm.RPCError{Code: -32001, Message: held}
	d := newFakeDaemon(t, func(string) (any, *swarm.RPCError) { return nil, reply })
	t.Setenv("APEX_SWARM_URL", d.URL)
	t.Setenv("APEX_SWARM_TOKEN", testToken)
	verbs := [][]string{
		{"request", "sw", "go"}, {"archive", "sw"}, {"conclude", "sw"}, {"sleep", "sw"}, {"wake", "sw"},
		{"lock", "sw", "--acquire"}, {"lock", "sw", "--release", "--lock", "L1"},
	}
	check := func(want int, message string) {
		t.Helper()
		for _, verb := range verbs {
			rc, _, errOut := apex(t, dir, append([]string{"swarm"}, verb...)...)
			if rc != want || !strings.Contains(errOut, message) {
				t.Errorf("%v: rc=%d %q, want %d with %q", verb, rc, errOut, want, message)
			}
		}
	}
	check(3, "apex swarm: "+held)
	if _, _, errOut := apex(t, dir, "swarm", "lock", "sw", "--acquire"); !strings.Contains(errOut, "--force") {
		t.Errorf("conflict does not mention --force: %q", errOut)
	}

	reply = &swarm.RPCError{Code: -32000, Message: `not found: swarm "sw"`, Data: json.RawMessage(`{"class":"not found"}`)}
	check(1, reply.Message)
	// The message alone does not classify an error.
	reply = &swarm.RPCError{Code: -32000, Message: `not found: swarm "sw"`}
	check(2, reply.Message)
}

func TestSwarmOfflineLockRenewAndRedaction(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	rc, out, errOut := apex(t, dir, "swarm", "lock", id, "--acquire")
	if rc != 0 {
		t.Fatalf("acquire: rc=%d %q", rc, errOut)
	}
	lock, err := swarm.NewStore(stateDir).GetLock(id)
	if err != nil || lock == nil || !strings.Contains(out, "lock="+lock.LockID) {
		t.Fatalf("acquire output %q for %+v, %v", out, lock, err)
	}

	// The default client id is shared by every CLI on this machine, so it must not renew alone.
	rc, _, errOut = apex(t, dir, "swarm", "lock", id, "--acquire")
	if rc != 3 || !strings.Contains(errOut, lock.ClientID) || !strings.Contains(errOut, "--force") || strings.Contains(errOut, lock.LockID) {
		t.Fatalf("second acquire: rc=%d %q", rc, errOut)
	}
	rc, out, errOut = apex(t, dir, "swarm", "lock", id, "--acquire", "--lock", lock.LockID)
	if rc != 0 || !strings.Contains(out, "lock="+lock.LockID) {
		t.Fatalf("renewal: rc=%d %q %q", rc, out, errOut)
	}

	for _, args := range [][]string{
		{"lock", id}, {"lock", id, "--json"}, {"list"}, {"list", "--json"}, {"status"}, {"status", "--json"},
	} {
		rc, out, errOut := apex(t, dir, append([]string{"swarm"}, args...)...)
		if rc != 0 || !strings.Contains(out, lock.ClientID) || strings.Contains(out+errOut, lock.LockID) || strings.Contains(out, "lock= ") {
			t.Errorf("%v: rc=%d %q %q", args, rc, out, errOut)
		}
	}
}

func TestSwarmRedactedAndDamagedLockOutput(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	d := newFakeDaemon(t, func(string) (any, *swarm.RPCError) {
		return map[string]any{"lockId": "", "swarmId": "sw", "clientId": "c1", "clientLabel": "laptop", "fencingToken": 2}, nil
	})
	rc, out, errOut := apex(t, dir, "swarm", "lock", "sw", "--host", d.URL, "--token", testToken)
	if rc != 0 || !strings.Contains(out, "locked by laptop  token=2") || strings.Contains(out, "lock=") {
		t.Fatalf("redacted status: rc=%d %q %q", rc, out, errOut)
	}

	if err := os.WriteFile(filepath.Join(swarm.NewStore(stateDir).SwarmDir(id), "lock.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut = apex(t, dir, "swarm", "list")
	if rc != 0 || !strings.Contains(out, id) || !strings.Contains(out, "lock unreadable") {
		t.Fatalf("list: rc=%d %q %q", rc, out, errOut)
	}
	if rc, _, errOut := apex(t, dir, "swarm", "conclude", id); rc != 4 {
		t.Fatalf("conclude with a damaged lock: rc=%d %q", rc, errOut)
	}
	if rc, _, errOut := apex(t, dir, "swarm", "lock", id, "--force"); rc != 0 {
		t.Fatalf("repair: rc=%d %q", rc, errOut)
	}
}
