package shell

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"apex/internal/privatefs"
	"apex/internal/swarm"
)

func TestLoginPrivacyUndoChangedFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		old    []byte
		remove bool
	}{
		{"initially-absent", nil, false},
		{"changed", []byte("fake-old"), false},
		{"removed", []byte("fake-old"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := promotedFile{dir: t.TempDir(), name: "auth.json", old: tc.old, login: []byte("fake-new")}
			path := filepath.Join(f.dir, f.name)
			if err := os.WriteFile(path, f.login, 0600); err != nil {
				t.Fatal(err)
			}
			reader, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			synctest.Test(t, func(t *testing.T) {
				// Block both replacement and removal until another login intervenes.
				time.AfterFunc(500*time.Millisecond, func() {
					if err := reader.Close(); err != nil {
						t.Error(err)
					}
					if tc.remove {
						if err := os.Remove(path); err != nil {
							t.Error(err)
						}
					} else if err := os.WriteFile(path, []byte("fake-other"), 0600); err != nil {
						t.Error(err)
					}
				})
				err := f.restore(privatefs.NewRetryBudget(t.Context()), func([]byte) bool { return true })
				if err != errLoginFilesChanged {
					t.Errorf("expected changed-file warning, got %v", err)
				}
			})
			got, err := os.ReadFile(path)
			if tc.remove {
				if !os.IsNotExist(err) {
					t.Fatal("undo recreated a removed login")
				}
			} else if err != nil || string(got) != "fake-other" {
				t.Fatal("undo lost another login")
			}
		})
	}
}

func TestLoginPrivacyUndoBlank(t *testing.T) {
	f := promotedFile{dir: t.TempDir(), name: "auth.json", old: []byte{}, login: []byte("fake-new")}
	path := filepath.Join(f.dir, f.name)
	if err := os.WriteFile(path, []byte(`{"tokens":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.restore(privatefs.NewRetryBudget(t.Context()), func(got []byte) bool {
		return !blankLogin("codex", got)
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || len(got) != 0 {
		t.Fatal("undo did not restore an existing zero-length file")
	}
}

func TestLoginPrivacyBusyAncestor(t *testing.T) {
	m, acc := privacyAccount(t, "grok")
	// DELETE access conflicts with the required read-only ancestor pin.
	path, err := syscall.UTF16PtrFromString(`\\?\` + filepath.Dir(acc.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	const deleteAccess = 0x10000
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	h, err := syscall.CreateFile(path, deleteAccess, share, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	timer := time.AfterFunc(500*time.Millisecond, func() { released <- syscall.CloseHandle(h) })
	err = m.prepareAccountSignIn("grok", acc.ID)
	if timer.Stop() {
		syscall.CloseHandle(h)
		t.Fatalf("sign-in did not wait for the ancestor: %v", err)
	}
	if closeErr := <-released; closeErr != nil || err != nil {
		t.Fatalf("sign-in after ancestor release: %v, close: %v", err, closeErr)
	}
	assertPrivacy(t, acc.ConfigDir, true, false)
}

func TestLoginPrivacyChangedPromotion(t *testing.T) {
	const updated = `{"version":1,"entries":{"test":"fake-other"}}`
	for _, tc := range []struct {
		name          string
		block, change int
		update        []byte
		absentSecond  bool
	}{
		{"changed-primary", 0, 0, []byte(updated), false},
		{"removed-primary", 0, 0, nil, false},
		// A concurrent update identical to the staged bytes is still not ours to undo.
		{"changed-second", 1, 1, []byte(`{"method":"new"}`), false},
		{"appeared-second", 0, 1, []byte{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, acc := loginPrivacyVibeAccount(t)
			l := NewHarnessLogins(m)
			target := loginTarget{harness: "vibe", accDir: acc.ConfigDir, spec: loginSpecs["vibe"]}
			b := privatefs.NewRetryBudget(t.Context())
			staged, err := m.newStagedDir(b, "vibe")
			if err != nil {
				t.Fatal(err)
			}
			old := [][]byte{[]byte(`{"version":1,"entries":{"test":"fake-old"}}`), []byte(`{"method":"old"}`)}
			next := []string{`{"version":1,"entries":{"test":"fake-new"}}`, `{"method":"new"}`}
			if tc.absentSecond {
				old[1] = nil
			}
			var paths []string
			for i, name := range target.spec.files {
				path := filepath.Join(acc.ConfigDir, name)
				paths = append(paths, path)
				if old[i] != nil {
					if err := writeCredential(path, old[i]); err != nil {
						t.Fatal(err)
					}
				}
				if err := writeCredential(filepath.Join(staged.path(), name), []byte(next[i])); err != nil {
					t.Fatal(err)
				}
			}
			reader, err := os.Open(paths[tc.block])
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			synctest.Test(t, func(t *testing.T) {
				lg := newHarnessLogin()
				defer lg.cancel()
				lg.st.AccountID = acc.ID
				time.AfterFunc(500*time.Millisecond, func() {
					if tc.block == 1 {
						if data, err := os.ReadFile(paths[0]); err != nil || string(data) != next[0] {
							t.Error("first file was not promoted")
						}
					}
					if err := reader.Close(); err != nil {
						t.Error(err)
					}
					if tc.update == nil {
						if err := os.Remove(paths[tc.change]); err != nil {
							t.Error(err)
						}
					} else if err := os.WriteFile(paths[tc.change], tc.update, 0600); err != nil {
						t.Error(err)
					}
				})
				if state, msg := l.saveLogin(target, lg, staged); state != swarm.HarnessLoginFailed || msg != loginFilesChanged {
					t.Error("missing changed-file warning")
				}
			})
			check := func(path string, want []byte) {
				t.Helper()
				got, err := os.ReadFile(path)
				if want == nil {
					if !os.IsNotExist(err) {
						t.Error("unexpected file")
					}
				} else if err != nil || string(got) != string(want) {
					t.Error("wrong file contents")
				}
			}
			for i, path := range paths {
				if i == tc.change {
					check(path, tc.update)
				} else {
					check(path, old[i])
				}
			}
			backups := m.loginBackups(b, "vibe", acc.ID)
			if len(backups) != 1 {
				t.Fatal("missing backup")
			}
			for i, name := range target.spec.files {
				check(filepath.Join(backups[0].path(), name), old[i])
			}
		})
	}
}

func loginPrivacyVibeAccount(t *testing.T) (*HarnessManager, HarnessAccount) {
	t.Helper()
	// As in TestHarnessPrivacyLogin, keep t.TempDir under trusted ancestors.
	app, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", app)
	// Vibe has two files and a local, file-only auth probe.
	return privacyAccount(t, "vibe")
}

func TestLoginPrivacyBusyPromotion(t *testing.T) {
	m, acc := loginPrivacyVibeAccount(t)
	l := NewHarnessLogins(m)
	target := loginTarget{harness: "vibe", accDir: acc.ConfigDir, spec: loginSpecs["vibe"]}
	lg := newHarnessLogin()
	defer lg.cancel()
	lg.st.AccountID = acc.ID
	staged, err := m.newStagedDir(lg.budget, "vibe")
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
	backups, err := m.backupsDir(privatefs.NewRetryBudget(t.Context()), "vibe", acc.ID)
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

	start := time.Now()
	state, msg := l.saveLogin(target, lg, staged)
	if elapsed := time.Since(start); elapsed < 1900*time.Millisecond || elapsed > 4*time.Second {
		t.Errorf("unexpected wait for sustained conflict: %v", elapsed)
	}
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
	checkRollback := func() {
		t.Helper()
		check(old)
		if dirs := m.loginBackups(privatefs.NewRetryBudget(t.Context()), "vibe", acc.ID); len(dirs) != 1 || dirs[0].path() != earlier {
			t.Fatal("rollback did not retain just the earlier backup")
		}
		if got, err := os.ReadFile(previous); err != nil || string(got) != prior {
			t.Fatal("earlier backup changed during rollback")
		}
	}
	checkRollback()

	// Cancel only after the primary has changed. Hold that replacement too,
	// so rollback has to wait with a live budget after cancellation.
	cancelled := newHarnessLogin()
	defer cancelled.cancel()
	cancelled.st.AccountID = acc.ID
	done := make(chan struct{})
	go func() {
		defer close(done)
		state, msg = l.saveLogin(target, cancelled, staged)
	}()
	for {
		if data, err := os.ReadFile(primary); err == nil && string(data) == next[0] {
			break
		}
		select {
		case <-done:
			t.Fatal("save ended before cancellation")
		case <-time.After(5 * time.Millisecond):
		}
	}
	first, err := os.Open(primary)
	if err != nil {
		cancelled.cancel()
		<-done
		t.Fatal(err)
	}
	start = time.Now()
	l.giveUp(cancelled, swarm.HarnessLoginCancelled, "")
	time.Sleep(500 * time.Millisecond)
	first.Close()
	<-done
	if state != swarm.HarnessLoginCancelled || msg != "" || time.Since(start) > 1500*time.Millisecond {
		t.Fatal("cancellation failed to interrupt promotion and undo the first write promptly")
	}
	checkRollback()

	retry := newHarnessLogin()
	defer retry.cancel()
	retry.st.AccountID = acc.ID
	released := make(chan error, 1)
	time.AfterFunc(500*time.Millisecond, func() { released <- reader.Close() })
	state, msg = l.saveLogin(target, retry, staged)
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if state != swarm.HarnessLoginSucceeded || msg != loginRestartNote {
		t.Fatal("retry with a 500ms reader failed")
	}
	check(next)
	if m.hasLoginBackups() {
		t.Fatal("successful retry left backups behind")
	}
}
