package shell

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"apex/internal/store"
)

const loginFileLimit = 32 << 20

// loginBackups holds what an account had before its new login was saved, for as long as that can be undone. The sign-in
// commands do not know this directory.
func (m *HarnessManager) loginBackups(harnessID, accountID string) string {
	return filepath.Join(m.root, "sign-in-backups", harnessID+"-"+accountID)
}

// readPlainFile reads dir/name without following links below dir. It never returns nil for a file that exists.
func readPlainFile(dir, name string) ([]byte, error) {
	path, parts := dir, strings.Split(filepath.Clean(name), string(filepath.Separator))
	for i, part := range parts {
		path = filepath.Join(path, part)
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if last := i == len(parts)-1; last && (!fi.Mode().IsRegular() || fi.Size() > loginFileLimit) || !last && !fi.IsDir() {
			return nil, errors.New("not a plain file")
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return append([]byte{}, data...), nil
}

// readLoginFile reads what a sign-in command wrote to dir, which must be a JSON object.
func readLoginFile(dir, name string) ([]byte, error) {
	data, err := readPlainFile(dir, name)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return nil, errors.New("not a JSON object")
	}
	return data, nil
}

// savedLogin reports whether a sign-in saved a login in dir. The auth probes alone are not strict enough: some only
// look at the size of the file.
func savedLogin(harnessID, dir string) bool {
	data, err := readLoginFile(dir, loginSpecs[harnessID].files[0])
	if err != nil {
		return false
	}
	filled := func(section json.RawMessage, key string) bool {
		var fields map[string]json.RawMessage
		var value string
		return json.Unmarshal(section, &fields) == nil && json.Unmarshal(fields[key], &value) == nil && strings.TrimSpace(value) != ""
	}
	var file map[string]json.RawMessage
	if json.Unmarshal(data, &file) != nil {
		return false
	}
	switch harnessID {
	case "claude":
		return filled(file["claudeAiOauth"], "accessToken")
	case "codex":
		return filled(file["tokens"], "access_token")
	case "agy":
		return filled(file["token"], "access_token")
	case "grok": // a login for each service
		for _, login := range file {
			if filled(login, "key") && filled(login, "refresh_token") {
				return true
			}
		}
	case "vibe":
		var entries map[string]json.RawMessage
		if json.Unmarshal(file["entries"], &entries) != nil {
			return false
		}
		for key := range entries {
			if filled(file["entries"], key) {
				return true
			}
		}
	}
	return false
}

// loginPromotion moves a new login into an account, and can undo that.
type loginPromotion struct {
	backups string // of this account
	dir     string // of this sign-in, in backups; "" until there is something to undo
	changes []promotedFile
}

type promotedFile struct {
	path string
	old  []byte // nil if the account did not have the file
}

// promote moves the login in dir into the account t. After an error, undo is needed.
func (p *loginPromotion) promote(t loginTarget, dir string) error {
	names := slices.Clone(t.spec.files)
	if t.harness == "claude" && mergeClaudeAccount(t.accDir, dir) {
		names = append(names, claudeStateFile)
	}
	var files []promotedFile
	var logins [][]byte
	for i, name := range names { // everything is checked before anything changes
		login, err := readLoginFile(dir, name)
		if errors.Is(err, os.ErrNotExist) && i > 0 {
			continue
		}
		if err != nil {
			return err
		}
		old, err := readPlainFile(t.accDir, name) // replacing a link would cut the account off from its target
		if errors.Is(err, os.ErrNotExist) {
			old = nil
		} else if err != nil {
			return err
		}
		files, logins = append(files, promotedFile{filepath.Join(t.accDir, name), old}), append(logins, login)
	}

	if err := os.MkdirAll(p.backups, 0o700); err != nil {
		return err
	}
	backup, err := os.MkdirTemp(p.backups, "")
	if err != nil {
		return err
	}
	p.dir = backup
	for _, f := range files {
		if f.old == nil {
			continue
		}
		if err := store.WriteMode(p.dir, filepath.Base(f.path), f.old, 0o600, os.Rename); err != nil {
			return err
		}
	}
	for i, f := range files {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		p.changes = append(p.changes, f) // before the change: undoing nothing does no harm
		if err := store.WriteMode(filepath.Dir(f.path), filepath.Base(f.path), logins[i], 0o600, os.Rename); err != nil {
			return err
		}
	}
	return nil
}

// undo gives the account its old files back and checks that it has them. After an error their backup must stay.
func (p *loginPromotion) undo() error {
	var errs []error
	for _, f := range slices.Backward(p.changes) {
		errs = append(errs, retryFile(func() error {
			if f.old == nil {
				if err := os.Remove(f.path); !errors.Is(err, os.ErrNotExist) {
					return err
				}
				return nil
			}
			if err := store.WriteMode(filepath.Dir(f.path), filepath.Base(f.path), f.old, 0o600, os.Rename); err != nil {
				return err
			}
			if got, err := os.ReadFile(f.path); err != nil || !bytes.Equal(got, f.old) {
				return errors.New("the restored file differs")
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

// retryFile repeats a file operation for a second: a file that another program has open cannot be changed on Windows.
func retryFile(op func() error) (err error) {
	for try := range 10 {
		if try > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		if err = op(); err == nil {
			return nil
		}
	}
	return err
}

// discard deletes a directory that can hold credentials. If one of its files is still open, it keeps trying after the
// sign-in has ended.
func (l *HarnessLogins) discard(dir string) {
	if retryFile(func() error { return os.RemoveAll(dir) }) == nil {
		return
	}
	log.Print("apex-swarmd: files of a harness sign-in cannot be deleted yet; trying again later")
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.open {
		return
	}
	quit := l.quit
	l.running.Go(func() {
		for {
			select {
			case <-quit:
				return
			case <-time.After(l.sweepInterval):
			}
			if os.RemoveAll(dir) == nil {
				return
			}
		}
	})
}

const claudeStateFile = ".claude.json"

// mergeClaudeAccount prepares the .claude.json of the sign-in in dir for the account: what the account has there, with
// the name of the new login. Claude keeps settings and history in the same file.
func mergeClaudeAccount(accDir, dir string) bool {
	var signedIn, account map[string]json.RawMessage
	data, err := readLoginFile(dir, claudeStateFile)
	if err != nil || json.Unmarshal(data, &signedIn) != nil {
		return false
	}
	data, err = os.ReadFile(filepath.Join(accDir, claudeStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || json.Unmarshal(data, &account) != nil || account == nil {
		return false
	}
	delete(account, "oauthAccount")
	if name, ok := signedIn["oauthAccount"]; ok {
		account["oauthAccount"] = name
	}
	data, err = json.MarshalIndent(account, "", "  ")
	return err == nil && os.WriteFile(filepath.Join(dir, claudeStateFile), data, 0o600) == nil
}
