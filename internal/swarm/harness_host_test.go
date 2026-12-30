package swarm

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHarnessInstallProtocol(t *testing.T) {
	for _, id := range []string{"agy", "claude", "codex", "grok", "vibe"} {
		if !ValidInstallHarness(id) {
			t.Errorf("refused %q", id)
		}
	}
	for _, id := range []string{"", "Claude", "codex ", " agy", "mistral", "./grok", "vibe.exe", "codex\x00"} {
		if ValidInstallHarness(id) {
			t.Errorf("accepted %q", id)
		}
	}
	var old, current HostHarnessList
	if err := json.Unmarshal([]byte(`{"harnesses":[{"id":"codex"}]}`), &old); err != nil || old.InstallSupported {
		t.Fatalf("old daemon: %+v, %v", old, err)
	}
	const state = `{"installSupported":true,"harnesses":[{"id":"codex","onPath":true,"installing":true},{"id":"vibe","installError":"install uv on this host and retry"}]}`
	if err := json.Unmarshal([]byte(state), &current); err != nil || !current.InstallSupported || len(current.Harnesses) != 2 ||
		!current.Harnesses[0].OnPath || !current.Harnesses[0].Installing || current.Harnesses[0].Installed ||
		current.Harnesses[1].InstallError != HarnessInstallNeedsUV.Error() {
		t.Fatalf("install state: %+v, %v", current, err)
	}
}

func TestSafeInstallError(t *testing.T) {
	for _, msg := range []HarnessError{"", HarnessInstallUnknown, HarnessInstallAlreadyInstalled, HarnessInstallClosed,
		HarnessInstallFailed, HarnessInstallTimedOut, HarnessInstallNeedsNode, HarnessInstallNeedsUV, HarnessInstallNeedsPython, HarnessInstallNeedsCurl,
		HarnessInstallNeedsPowerShell, HarnessInstallPermissions, HarnessInstallCancelled, HarnessInstallUnsupported, HarnessInstallUnavailable} {
		if got := SafeInstallError(string(msg)); got != string(msg) {
			t.Errorf("lost known message %q: %q", msg, got)
		}
		if got := SafeInstallError(string(msg) + "\n/home/op/secret"); got != HarnessInstallFailed.Error() {
			t.Errorf("unsafe message: %q", got)
		}
	}
}

type installTransport func(*http.Request) (*http.Response, error)

func (f installTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestClientInstallHarness(t *testing.T) {
	client := NewClient(DaemonInfo{URL: "http://host.invalid", Token: "test-token"})
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{200, `{"result":{"ok":true}}`, nil},
		{200, `{"result":{"ok":false,"reason":"/secret"}}`, HarnessInstallUnavailable},
		{200, `{"result":null}`, HarnessInstallUnavailable},
		{200, `{"error":{"code":-32601,"message":"secret"}}`, HarnessInstallUnsupported},
		{200, `{"error":{"code":-32010,"message":"install uv on this host and retry"}}`, HarnessInstallNeedsUV},
		{200, `{"error":{"code":-32010,"message":"secret","data":"test-token"}}`, HarnessInstallFailed},
		{200, `{"error":{"code":-32011,"message":"secret","data":"test-token"}}`, HarnessInstallFailed},
		{200, `secret`, HarnessInstallUnavailable},
		{502, `secret test-token`, HarnessInstallUnavailable},
	} {
		calls := 0
		client.httpClient.Transport = installTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			defer req.Body.Close()
			var rpc struct {
				Method string
				Params json.RawMessage
			}
			if req.Method != http.MethodPost || req.URL.Path != "/rpc" || req.Header.Get("Authorization") != "Bearer test-token" ||
				json.NewDecoder(req.Body).Decode(&rpc) != nil || rpc.Method != "harness.install" || string(rpc.Params) != `{"harness":"vibe"}` {
				t.Errorf("unexpected request: %s %s %+v", req.Method, req.URL.Path, rpc)
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		if err := client.InstallHarness(t.Context(), "Vibe"); err != HarnessInstallUnknown || calls != 0 {
			t.Fatalf("invalid ID: %v, %d calls", err, calls)
		}
		if err := client.InstallHarness(t.Context(), "vibe"); err != tc.want || calls != 1 {
			t.Errorf("response %s: %v, %d calls, want %v", tc.body, err, calls, tc.want)
		}
	}
}
