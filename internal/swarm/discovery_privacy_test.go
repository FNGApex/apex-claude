package swarm

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func rejectDiscovery(t *testing.T, dir string) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err == nil || errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private-fixture") {
			t.Fatalf("expected safe discovery error, got %v", err)
		}
	}
	_, err := ReadDaemonInfo(dir)
	check(err)
	_, _, err = ensureDaemon(t.Context(), dir, filepath.Join(dir, "fake"), readDiscoveryFile, func(*exec.Cmd) error {
		t.Fatal("attempted launch despite invalid discovery")
		return nil
	})
	check(err)
	check(RemoveDaemonInfoIf(dir, 1, "private-fixture"))
}

func TestDaemonPrivacyMalformedDiscovery(t *testing.T) {
	for _, contents := range []string{
		"", "null", `{"token":"private-fixture",`, `{"url":"invalid","token":"private-fixture","pid":1}`,
		`{"url":"http://127.0.0.1:1"}`, `{"url":"http://127.0.0.1:1","token":"private-fixture bad"}`,
	} {
		dir := t.TempDir()
		path := DaemonInfoPath(dir)
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		rejectDiscovery(t, dir)
		if data, err := os.ReadFile(path); err != nil || string(data) != contents {
			t.Fatal("changed malformed discovery file")
		}
	}
}
