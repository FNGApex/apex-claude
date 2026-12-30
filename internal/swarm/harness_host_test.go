package swarm

import (
	"encoding/json"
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
		HarnessInstallFailed, HarnessInstallTimedOut, HarnessInstallNeedsNode, HarnessInstallNeedsUV, HarnessInstallNeedsCurl,
		HarnessInstallNeedsPowerShell, HarnessInstallPermissions, HarnessInstallCancelled, HarnessInstallUnsupported, HarnessInstallUnavailable} {
		if got := SafeInstallError(string(msg)); got != string(msg) {
			t.Errorf("lost known message %q: %q", msg, got)
		}
		if got := SafeInstallError(string(msg) + "\n/home/op/secret"); got != HarnessInstallFailed.Error() {
			t.Errorf("unsafe message: %q", got)
		}
	}
}
