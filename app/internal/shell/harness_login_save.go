package shell

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"apex/internal/privatefs"
)

const loginFileLimit = 32 << 20

// privateDir returns a directory below the root of the harness state and creates what is missing of it. It refuses links,
// also Windows junctions: with one, a login would be saved, or files be deleted, somewhere else.
func (m *HarnessManager) privateDir(parts ...string) (string, error) {
	if m.root == "" {
		return "", errors.New("no state directory")
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return "", err
	}
	dir := m.root
	for _, part := range parts {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if fi, err := os.Lstat(dir); err != nil {
			return "", err
		} else if !fi.IsDir() {
			return "", errors.New("not a plain directory")
		}
	}
	return dir, nil
}

// ownDir is one certain directory below the root of the harness state. Another one can take its place: a sign-in command
// could do that, or whoever else changes the state directory.
type ownDir struct {
	m     *HarnessManager
	parts []string
	info  os.FileInfo
}

func (m *HarnessManager) ownDir(parts ...string) (ownDir, error) {
	info, err := os.Lstat(filepath.Join(m.root, filepath.Join(parts...)))
	if err == nil && !os.SameFile(info, info) { // on Windows, this is what reads the identity of the directory
		err = errors.New("no identity")
	}
	return ownDir{m, parts, info}, err
}

// newStagedDir makes the directory for a sign-in command.
func (m *HarnessManager) newStagedDir(b *privatefs.RetryBudget, harnessID string) (ownDir, error) {
	staging, err := m.credentialDirWith(b.MkdirAll, stagingName)
	if err != nil {
		return ownDir{}, err
	}
	path, err := os.MkdirTemp(staging, harnessID+"-")
	if err != nil {
		return ownDir{}, err
	}
	if err := b.Protect(path); err != nil {
		return ownDir{}, errCredentialProtection
	}
	return m.ownDir(stagingName, filepath.Base(path))
}

func (d ownDir) path() string { return filepath.Join(d.m.root, filepath.Join(d.parts...)) }

var errDirReplaced = errors.New("another directory took the place of this one")

// check reports whether the directory is still there, and still the same one.
func (d ownDir) check() error {
	if _, err := d.m.privateDir(d.parts[:len(d.parts)-1]...); err != nil {
		return err
	}
	now, err := os.Lstat(d.path())
	if err != nil {
		return err
	}
	if !os.SameFile(d.info, now) {
		return errDirReplaced
	}
	return nil
}

// remove deletes the directory, but not another one in its place.
func (d ownDir) remove() error {
	err := d.check()
	if err == nil {
		err = d.m.removePrivate(d.parts...)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Backups hold what an account had before its new login was saved, for as long as that can be undone. The sign-in
// commands do not know their directory.
const (
	backupsName  = "sign-in-backups"
	backupPrefix = "before-"
)

func (m *HarnessManager) backupsDir(b *privatefs.RetryBudget, harnessID, accountID string) (string, error) {
	return m.credentialDirWith(b.MkdirAll, backupsName, harnessID+"-"+accountID)
}

// loginBackups returns the backups of an account.
func (m *HarnessManager) loginBackups(b *privatefs.RetryBudget, harnessID, accountID string) []ownDir {
	dir, err := m.backupsDir(b, harnessID, accountID)
	if err != nil {
		return nil
	}
	var out []ownDir
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), backupPrefix) {
			if d, err := m.ownDir(backupsName, filepath.Base(dir), e.Name()); err == nil {
				out = append(out, d)
			}
		}
	}
	return out
}

// removePrivate deletes a directory below the root of the harness state with everything in it, but nothing behind a link.
func (m *HarnessManager) removePrivate(parts ...string) error {
	last := len(parts) - 1
	if _, err := m.privateDir(parts[:last]...); err != nil {
		return err
	}
	root, err := os.OpenRoot(m.root)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(filepath.Join(parts...))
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

func jsonObject(data []byte) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return nil, errors.New("not a JSON object")
	}
	return object, nil
}

// savedLogin reports whether a sign-in saved a login in dir. The auth probes alone are not strict enough: some only
// look at the size of the file.
func savedLogin(harnessID, dir string) bool {
	data, err := readPlainFile(dir, loginSpecs[harnessID].files[0])
	return err == nil && isLogin(harnessID, data)
}

// isLogin reports whether data is a credentials file with a login.
func isLogin(harnessID string, data []byte) bool {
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

// credentialKeys are the known keys of the credentials files, by the section that they are in, and whether each holds a
// credential. The keys of grok's logins and of vibe's entries can be anything, so those are not here.
var credentialKeys = map[string]map[string]map[string]bool{
	"codex": {
		"":       {"OPENAI_API_KEY": true, "auth_mode": false, "last_refresh": false},
		"tokens": {"access_token": true, "refresh_token": true, "id_token": true, "account_id": false},
	},
	"claude": {
		"claudeAiOauth": {
			"accessToken": true, "refreshToken": true, "expiresAt": false, "scopes": false, "subscriptionType": false, "rateLimitTier": false,
		},
	},
	"agy": {
		"":      {"auth_method": false, "id_token_email": false},
		"token": {"access_token": true, "refresh_token": true, "token_type": false, "expiry": false, "expires_in": false},
	},
	"vibe": {
		"":        {"version": false},
		"entries": {},
	},
}

// blankLogin reports whether data is a credentials file whose credentials are all empty. For anything that is not
// understood completely it returns false.
func blankLogin(harnessID string, data []byte) bool {
	if len(bytes.TrimSpace(data)) == 0 {
		return true
	}
	file, err := jsonObject(data)
	if err != nil {
		return false
	}
	sections := credentialKeys[harnessID]
	blank := func(section string, fields map[string]json.RawMessage) bool {
		for key, value := range fields {
			credential, known := sections[section][key]
			if !known || credential && string(value) != "null" && string(value) != `""` {
				return false
			}
		}
		return true
	}
	for section := range sections {
		value, ok := file[section]
		if section == "" || !ok {
			continue
		}
		if fields, err := jsonObject(value); string(value) != "null" && (err != nil || !blank(section, fields)) {
			return false
		}
		delete(file, section)
	}
	return blank("", file)
}

// loginPromotion moves a new login into an account, and can undo that.
type loginPromotion struct {
	m       *HarnessManager
	t       loginTarget
	account string
	backup  ownDir
	changes []promotedFile
}

type promotedFile struct {
	dir   string // of the account
	name  string
	old   []byte // nil if the account did not have the file
	login []byte // the new one
}

// promote moves the login in dir into the account. After an error, undo is needed.
func (p *loginPromotion) promote(b *privatefs.RetryBudget, staged ownDir) error {
	if err := p.m.checkHostAccount(p.t.harness, p.account); err != nil {
		return err
	}
	if _, err := p.m.credentialDirWith(b.MkdirAll, "accounts", p.t.harness, p.account); err != nil {
		return err
	}
	if err := staged.check(); err != nil {
		return err
	}
	if err := b.ProtectTree(staged.path(), nil); err != nil {
		return errCredentialProtection
	}
	var files []promotedFile
	add := func(name string, change func(login, old []byte) ([]byte, error)) error {
		login, err := readPlainFile(staged.path(), name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := protectExistingCredential(b, filepath.Join(p.t.accDir, name)); err != nil {
			return err
		}
		old, err := readPlainFile(p.t.accDir, name) // replacing a link would cut the account off from its target
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if login, err = change(login, old); err != nil || login == nil {
			return err
		}
		files = append(files, promotedFile{p.t.accDir, name, old, login})
		return nil
	}
	// Everything is checked before anything changes.
	for i, name := range p.t.spec.files {
		err := add(name, func(login, _ []byte) ([]byte, error) {
			if i == 0 && !isLogin(p.t.harness, login) {
				return nil, errors.New("not a login")
			}
			if login == nil {
				return nil, nil
			}
			_, err := jsonObject(login)
			return login, err
		})
		if err != nil {
			return err
		}
	}
	if p.t.harness == "claude" {
		if err := add(claudeStateFile, mergeClaudeAccount); err != nil {
			return err
		}
	}

	if err := staged.check(); err != nil { // so everything was read from there
		return err
	}

	backups, err := p.m.backupsDir(b, p.t.harness, p.account)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(backups, backupPrefix)
	if err != nil {
		return err
	}
	if p.backup, err = p.m.ownDir(backupsName, filepath.Base(backups), filepath.Base(dir)); err != nil {
		return err
	}
	if err := b.Protect(dir); err != nil {
		return errCredentialProtection
	}
	for _, f := range files {
		if f.old == nil {
			continue
		}
		if err := writeCredentialWith(b, filepath.Join(dir, filepath.Base(f.name)), f.old, nil); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := prepareCredentialParents(b, f.dir, f.name); err != nil {
			return err
		}
		// A failed Windows rename changed nothing. Even a file with the
		// staged bytes could belong to another sign-in.
		err := f.write(b, f.login, f.old)
		if err == nil || runtime.GOOS != "windows" {
			p.changes = append(p.changes, f)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var errLoginFilesChanged = errors.New("another program changed the login files")

// undo gives the account its old files back and checks that it has them. A file that no longer is what promote wrote
// stays: a login that somebody made meanwhile, without the account's lock, is newer. After an error the backup must stay.
func (p *loginPromotion) undo() error {
	if len(p.changes) == 0 {
		return nil
	}
	// Rollback must still work after cancellation or an exhausted promotion.
	b := privatefs.NewRetryBudget(context.Background())
	if err := p.m.checkHostAccount(p.t.harness, p.account); err != nil {
		return err
	}
	if _, err := p.m.credentialDirWith(b.MkdirAll, "accounts", p.t.harness, p.account); err != nil {
		return err
	}
	var errs []error
	for i, f := range p.changes { // the credentials first: if they were changed, the other files belong to them
		err := f.restore(b, func(got []byte) bool { return i > 0 || isLogin(p.t.harness, got) || !blankLogin(p.t.harness, got) })
		errs = append(errs, err)
		if i == 0 && errors.Is(err, errLoginFilesChanged) {
			break
		}
	}
	return errors.Join(errs...)
}

func (f promotedFile) write(b *privatefs.RetryBudget, data, expected []byte) error {
	return writeCredentialWith(b, filepath.Join(f.dir, f.name), data, &expected)
}

// restore puts the old file back, unless another program changed it to something that keep accepts, or deleted it.
func (f promotedFile) restore(b *privatefs.RetryBudget, keep func(got []byte) bool) error {
	restore := func() error {
		got, err := readPlainFile(f.dir, f.name)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if f.old == nil {
				return nil
			}
			return errLoginFilesChanged
		case err != nil:
			return err
		case f.old != nil && bytes.Equal(got, f.old):
			return nil
		case !bytes.Equal(got, f.login) && keep(got):
			return errLoginFilesChanged
		case f.old == nil:
			return os.Remove(filepath.Join(f.dir, f.name))
		}
		if err := f.write(b, f.old, got); err != nil {
			return err
		}
		if got, err := readPlainFile(f.dir, f.name); err != nil || !bytes.Equal(got, f.old) {
			return cmp.Or(err, errLoginFilesChanged)
		}
		return nil
	}
	if runtime.GOOS != "windows" {
		return retryFile(restore)
	}
	// A busy read or removal must recheck the contents before trying again.
	// Atomic writes already consume this budget and return a fixed error.
	var changed bool
	err := b.RetrySharing(func() error {
		err := restore()
		changed = errors.Is(err, errLoginFilesChanged)
		return err
	})
	if changed { // preserve the domain error across privatefs error redaction
		return errLoginFilesChanged
	}
	return err
}

// retryFile repeats a file operation for a second: a file that another program has open cannot be changed on Windows.
func retryFile(op func() error) (err error) {
	for try := range 10 {
		if try > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		if err = op(); err == nil || errors.Is(err, errLoginFilesChanged) || errors.Is(err, errDirReplaced) {
			return err
		}
	}
	return err
}

// discard deletes a directory that can hold credentials. If one of its files is still open, it keeps trying after the
// sign-in has ended.
func (l *HarnessLogins) discard(dir ownDir) {
	err := retryFile(dir.remove)
	if err == nil {
		return
	}
	log.Print("apex-swarmd: files of a harness sign-in cannot be deleted yet; trying again later")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open && !errors.Is(err, errDirReplaced) {
		l.sweepLocked(dir)
	}
}

// sweepLocked deletes a directory in the background, as soon as that is possible. One goroutine does all of them.
func (l *HarnessLogins) sweepLocked(dir ownDir) {
	l.undeleted[dir.path()] = dir
	if l.sweeping {
		return
	}
	l.sweeping = true
	quit := l.quit
	l.running.Go(func() {
		for {
			l.mu.Lock()
			dirs := maps.Clone(l.undeleted)
			l.mu.Unlock()
			for path, dir := range dirs {
				if err := dir.remove(); err == nil || errors.Is(err, errDirReplaced) {
					l.mu.Lock()
					delete(l.undeleted, path)
					l.mu.Unlock()
				}
			}
			l.mu.Lock()
			l.sweeping = len(l.undeleted) > 0 && !isClosed(quit)
			more := l.sweeping
			l.mu.Unlock()
			if !more {
				return
			}
			select {
			case <-quit:
			case <-time.After(l.sweepInterval):
			}
		}
	})
}

const claudeStateFile = ".claude.json"

// mergeClaudeAccount returns the new .claude.json of an account: what the account has there, with the name of the new
// login. Claude keeps settings and history in the same file. Either file can be missing, which is nil.
func mergeClaudeAccount(login, old []byte) ([]byte, error) {
	signedIn, account := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	var err error
	if login != nil {
		if signedIn, err = jsonObject(login); err != nil {
			return nil, err
		}
	}
	if old == nil {
		return login, nil
	}
	if account, err = jsonObject(old); err != nil {
		return nil, err
	}
	delete(account, "oauthAccount")
	if name, ok := signedIn["oauthAccount"]; ok {
		account["oauthAccount"] = name
	}
	return json.MarshalIndent(account, "", "  ")
}
