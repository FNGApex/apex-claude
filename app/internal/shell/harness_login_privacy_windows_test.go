package shell

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"apex/internal/swarm"
)

func TestLoginPrivacyBusyPromotion(t *testing.T) {
	// As in TestHarnessPrivacyLogin, keep t.TempDir under trusted ancestors.
	app, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", app)
	// Vibe has two files and a local, file-only auth probe.
	m, acc := privacyAccount(t, "vibe")
	l := NewHarnessLogins(m)
	target := loginTarget{harness: "vibe", accDir: acc.ConfigDir, spec: loginSpecs["vibe"]}
	staged, err := m.newStagedDir("vibe")
	if err != nil {
		t.Fatal(err)
	}
	old := []string{`{"version":1,"entries":{"test":"fake-old"}}`, `{"method":"old"}`}
	next := []string{`{"version":1,"entries":{"test":"fake-new"}}`, `{"method":"new"}`}
	for i, name := range target.spec.files {
		if err := writeCredential(filepath.Join(acc.ConfigDir, name), []byte(old[i])); err != nil {
			t.Fatal(err)
		}
		if err := writeCredential(filepath.Join(staged.path(), name), []byte(next[i])); err != nil {
			t.Fatal(err)
		}
	}
	backups, err := m.backupsDir("vibe", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	earlier, err := os.MkdirTemp(backups, backupPrefix)
	if err != nil {
		t.Fatal(err)
	}
	previous := filepath.Join(earlier, target.spec.files[0])
	const prior = `{"version":1,"entries":{"test":"fake-prior"}}`
	if err := writeCredential(previous, []byte(prior)); err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(acc.ConfigDir, target.spec.files[0])
	before, err := os.Stat(primary)
	if err != nil || !os.SameFile(before, before) { // cache the Windows file identity before replacement
		t.Fatal("cannot identify the original token file")
	}

	// Allow preflight and backup reads, but deny replacement of the second
	// file for the entire save, including all retries and rollback.
	busy := filepath.Join(acc.ConfigDir, target.spec.files[1])
	reader, err := os.Open(busy)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	path, err := syscall.UTF16PtrFromString(`\\?\` + busy)
	if err != nil {
		t.Fatal(err)
	}
	const deleteAccess = 0x10000
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	h, err := syscall.CreateFile(path, deleteAccess, share, nil, syscall.OPEN_EXISTING, 0, 0)
	if err == nil {
		syscall.CloseHandle(h)
		t.Fatal("reader did not block deletion")
	}
	if err != syscall.Errno(32) {
		t.Fatalf("unexpected delete access error: %v", err)
	}
	t.Logf("busy destination: ERROR_SHARING_VIOLATION (%d)", err)

	state, msg := l.saveLogin(target, acc.ID, staged)
	const legacy = "The host could not save the new login. The account has not changed."
	if state != swarm.HarnessLoginFailed || msg != legacy+" Try again." {
		t.Error("expected a fixed, path-free retry message")
	}
	for _, text := range []string{legacy, msg} {
		st := swarm.HarnessLogin{Harness: "vibe", State: state, Message: text}
		cleanHostLogin(&st)
		if st.Message != text {
			t.Error("paired host message was discarded")
		}
	}
	after, err := os.Stat(primary)
	if err != nil || !os.SameFile(after, after) || os.SameFile(before, after) {
		t.Fatal("save failed before the first file was replaced")
	}
	check := func(want []string) {
		t.Helper()
		if entries, err := os.ReadDir(acc.ConfigDir); err != nil || len(entries) != len(want) {
			t.Fatal("unexpected account files after save")
		}
		for i, name := range target.spec.files {
			path := filepath.Join(acc.ConfigDir, name)
			if got, err := os.ReadFile(path); err != nil || string(got) != want[i] {
				t.Fatalf("incorrect content for file %d", i)
			}
			assertPrivacy(t, path, true, false)
		}
		if !savedLogin("vibe", acc.ConfigDir) || !l.probeLogin("vibe", acc.ID, acc.ConfigDir, nil) {
			t.Fatal("account login no longer recognized")
		}
	}
	check(old)
	if dirs := m.loginBackups("vibe", acc.ID); len(dirs) != 1 || dirs[0].path() != earlier {
		t.Fatal("rollback did not retain just the earlier backup")
	}
	if got, err := os.ReadFile(previous); err != nil || string(got) != prior {
		t.Fatal("earlier backup changed during rollback")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if state, msg := l.saveLogin(target, acc.ID, staged); state != swarm.HarnessLoginSucceeded || msg != loginRestartNote {
		t.Fatal("retry after releasing the reader failed")
	}
	check(next)
	if m.hasLoginBackups() {
		t.Fatal("successful retry left backups behind")
	}
}
