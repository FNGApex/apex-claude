package shell

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"apex/internal/privatefs"
	"apex/internal/store"
	"apex/internal/swarm"
)

const (
	loginTimeout       = 15 * time.Minute // no longer than the device codes are valid
	loginPromptTimeout = time.Minute      // until the sign-in page is known
	loginUnknownPage   = 10 * time.Second // the same after a link that is not recognized
	loginOutputLimit   = 64 << 10
	loginsFile         = "logins.json"
	loginEndedKept     = 32 // ended sign-ins that a newer one or a removal replaced
)

// HarnessLogins manages the harness accounts of this machine for a remote operator and runs the harnesses' own sign-in
// commands. apex-swarmd serves it over its operator RPCs.
//
// What a sign-in command prints and what the operator pastes stay in here: callers get only parsed prompts and fixed
// messages.
type HarnessLogins struct {
	m    *HarnessManager
	file string // the last state of every account's sign-in; empty = memory only

	publishMu sync.Mutex // orders harness.changed events; taken before mu

	mu       sync.Mutex
	emit     func(event string, payload any)
	seq      int64
	latest   map[loginKey]*harnessLogin
	starting map[loginKey]*harnessLogin // reserved while validating the target outside mu
	ended    []swarm.HarnessLogin       // no longer in latest, but how they ended can still be asked for
	removing map[loginKey]bool
	open     bool

	installCtx     context.Context
	cancelInstalls context.CancelFunc
	installs       map[string]hostInstallState
	installSeq     uint64
	installTimeout time.Duration

	undeleted map[string]ownDir // directories that could not be deleted yet
	sweeping  bool              // a goroutine works on them

	quit    chan struct{}  // closed by Close; made by Start
	running sync.WaitGroup // Add only under mu while open

	timeout, promptTimeout, unknownPage, pollInterval, sweepInterval time.Duration // shortened by tests
}

type loginKey struct{ harness, account string }

type harnessLogin struct {
	st swarm.HarnessLogin // guarded by HarnessLogins.mu

	stop       <-chan struct{} // closed to end it early
	cancel     context.CancelFunc
	budget     *privatefs.RetryBudget
	stopReason swarm.HarnessLoginState
	stopMsg    string
	stopped    bool // guarded by HarnessLogins.mu, like the two above
	committed  bool // the new login was saved and verified; guarded by HarnessLogins.mu
	input      chan string
	lock       *store.FileLock // of the account
	done       chan struct{}   // closed once st is final
}

func newHarnessLogin() *harnessLogin {
	ctx, cancel := context.WithCancel(context.Background())
	return &harnessLogin{
		stop: ctx.Done(), cancel: cancel, budget: privatefs.NewRetryBudget(ctx),
		input: make(chan string, 1), done: make(chan struct{}),
	}
}

// NewHarnessLogins serves the accounts of m. Call Start before using it.
func NewHarnessLogins(m *HarnessManager) *HarnessLogins {
	m.daemon = true
	l := &HarnessLogins{
		m: m, latest: map[loginKey]*harnessLogin{}, starting: map[loginKey]*harnessLogin{}, removing: map[loginKey]bool{},
		timeout: loginTimeout, promptTimeout: loginPromptTimeout, unknownPage: loginUnknownPage, pollInterval: 2 * time.Second,
		sweepInterval:  time.Minute,
		installTimeout: 15 * time.Minute,
	}
	if m.root != "" {
		l.file = filepath.Join(m.root, loginsFile)
	}
	return l
}

// Start loads the last sign-in states and accepts requests. The caller must own the state directory by now. emit gets
// the swarm.EventHarness* events in order and must not block.
func (l *HarnessLogins) Start(emit func(event string, payload any)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.emit, l.open, l.quit = emit, true, make(chan struct{})
	l.installCtx, l.cancelInstalls = context.WithCancel(context.Background())
	l.installs = make(map[string]hostInstallState)
	if l.file == "" {
		return
	}
	// Left behind if the daemon was killed during a sign-in. Each on its own: new ones get their directories beside them.
	l.undeleted = map[string]ownDir{}
	staging, err := l.m.credentialDir(stagingName)
	if err == nil {
		var old []os.DirEntry
		old, err = os.ReadDir(staging)
		for _, e := range old {
			if dir, err := l.m.ownDir(stagingName, e.Name()); err == nil {
				l.sweepLocked(dir)
			}
		}
	}
	if err != nil {
		log.Print("apex-swarmd: the directory of harness sign-ins cannot be read")
	}
	if l.m.hasLoginBackups() {
		log.Print("apex-swarmd: a harness sign-in ended while it replaced a login; the previous files are in harnesses/sign-in-backups until the account is signed in again or removed")
	}
	data, err := os.ReadFile(l.file)
	if err != nil {
		return
	}
	var saved []swarm.HarnessLogin
	if json.Unmarshal(data, &saved) != nil {
		return
	}
	for _, st := range saved {
		st.Prompt, st.AcceptsInput, st.ExpiresAt = nil, false, ""
		if !st.State.Final() {
			st.State, st.Message = swarm.HarnessLoginFailed, loginStoppedByHost
		}
		lg := &harnessLogin{st: st, done: make(chan struct{})}
		close(lg.done)
		l.latest[loginKey{st.Harness, st.AccountID}] = lg
		l.seq = max(l.seq, st.Seq)
	}
	for _, lg := range l.latest { // newer than anything a client saw before the restart
		l.stampLocked(lg)
	}
}

// stagingDir holds the directories of running sign-ins and nothing else.
func (l *HarnessLogins) stagingDir() string { return filepath.Join(l.m.root, stagingName) }

const stagingName = "sign-ins"

// Close stops sign-ins and installations, including their process trees, and refuses new ones.
func (l *HarnessLogins) Close() {
	l.mu.Lock()
	if l.open {
		close(l.quit)
		l.cancelInstalls()
	}
	l.open = false
	for _, lg := range l.starting {
		l.stopLocked(lg, swarm.HarnessLoginCancelled, loginStoppedByHost)
	}
	for _, lg := range l.latest {
		l.stopLocked(lg, swarm.HarnessLoginCancelled, loginStoppedByHost)
	}
	l.mu.Unlock()
	l.running.Wait()
}

// --- Accounts ---

// List returns every harness with its accounts, and the latest sign-in of each account.
func (l *HarnessLogins) List() swarm.HostHarnessList {
	return swarm.HostHarnessList{InstallSupported: true, Harnesses: l.check(""), Logins: l.Logins()}
}

// check reads the state of one harness, or of all for "". Close waits for it, but at most for the login check that runs
// then: the others are skipped.
func (l *HarnessLogins) check(harnessID string) []swarm.HostHarness {
	l.mu.Lock()
	quit := l.quit
	if l.open {
		l.running.Add(1)
		defer l.running.Done()
	}
	// Probes can outlast an install. Never combine an earlier registry snapshot with a later install state.
	for {
		seq := l.installSeq
		l.mu.Unlock()
		list := l.m.listHarnesses(harnessID, quit)
		out := make([]swarm.HostHarness, 0, len(list))
		for _, h := range list {
			out = append(out, l.hostHarness(h))
		}
		l.mu.Lock()
		if seq == l.installSeq {
			l.mu.Unlock()
			return out
		}
	}
}

func (l *HarnessLogins) hostHarness(h ManagedHarnessStatus) swarm.HostHarness {
	l.mu.Lock()
	state := l.installs[h.ID]
	l.mu.Unlock()
	if state.active {
		h.Installed, h.BinPath, h.Version = false, "", ""
	}
	if h.Installed {
		state.message = ""
	}
	out := swarm.HostHarness{
		OnPath: hostCLIOnPath(h.ID), Installing: state.active, InstallError: state.message,
		ID: h.ID, Name: h.Name, Badge: h.Badge, Installed: h.Installed, Version: h.Version,
		ActiveAccountID: h.ActiveAccountID, Accounts: []swarm.HostHarnessAccount{},
	}
	if h.Installed {
		out.LoginNote = l.m.loginUnsupported(h.ID, h.BinPath)
		out.LoginSupported = out.LoginNote == ""
	} else {
		out.LoginNote = "Not installed on this host."
	}
	for _, a := range h.Accounts {
		out.Accounts = append(out.Accounts, swarm.HostHarnessAccount{
			ID: a.ID, Label: a.Label, Active: a.Active, AuthStatus: a.AuthStatus, AuthDetail: safeAuthDetail(a.AuthDetail),
			HasAPIKey: a.HasAPIKey, CreatedAt: a.CreatedAt, Shared: sharedLogin(a),
		})
	}
	return out
}

var authDetailRe = regexp.MustCompile(`^(?:[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,190}|oauth|oauth-personal|google oauth|credentials|chatgpt|api key|claude\.ai|xAI login|xAI login \(used instead of the saved API key\)|Mistral account)$`)

const accountPermissionsDetail = "check the permissions of this account directory on the host"

// Accept only the fixed permissions hint, an email address or a known kind of login from a probe.
func safeAuthDetail(detail string) string {
	if detail == accountPermissionsDetail || authDetailRe.MatchString(detail) {
		return detail
	}
	return ""
}

// sharedLogin reports whether a is ready only because of a login of the whole machine, which `agy login` makes.
func sharedLogin(a HarnessAccount) bool {
	if a.Harness != "agy" || a.AuthStatus != "ready" || a.HasAPIKey {
		return false
	}
	own, _ := agyAccountAuth(a.ConfigDir)
	return !own
}

// publishHarness emits the current state of one harness.
func (l *HarnessLogins) publishHarness(harnessID string) {
	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	for _, state := range l.check(harnessID) {
		l.mu.Lock()
		if l.emit != nil && l.open {
			l.emit(swarm.EventHarnessChanged, state)
		}
		l.mu.Unlock()
	}
}

func harnessRequestError(err error) error {
	switch {
	case errors.Is(err, ErrUnknownHarness):
		return swarm.HarnessError("unknown harness")
	case errors.Is(err, ErrUnknownAccount):
		return swarm.HarnessError("this account no longer exists on the host")
	case errors.Is(err, ErrEmptyAccountLabel):
		return swarm.HarnessError("enter a name for the account")
	case errors.Is(err, ErrNoDefaultAccount):
		return swarm.HarnessError(ErrNoDefaultAccount.Error())
	case errors.Is(err, ErrHarnessRegistryUnreadable):
		return swarm.HarnessError(ErrHarnessRegistryUnreadable.Error())
	case errors.Is(err, ErrHarnessRegistryBusy):
		return swarm.HarnessError(ErrHarnessRegistryBusy.Error())
	case errors.Is(err, ErrAccountBusy):
		return swarm.HarnessError(ErrAccountBusy.Error())
	case errors.Is(err, ErrAccountFilesLeft):
		return swarm.HarnessError(ErrAccountFilesLeft.Error())
	}
	return err
}

// ActiveAccountID returns the account that new sessions of a harness use by default.
func (l *HarnessLogins) ActiveAccountID(harnessID string) string {
	return l.m.ActiveAccountID(harnessID)
}

// SessionAccount returns the account of a new session: accountID, or the default one for "". It fails if that account
// does not exist now. "" means that the harness has no accounts.
func (l *HarnessLogins) SessionAccount(harnessID, accountID string) (string, error) {
	if _, ok := specByID(harnessID); !ok {
		return "", nil
	}
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	err := l.m.reloadLocked()
	if err == nil {
		accountID, err = l.m.sessionAccountLocked(harnessID, accountID)
	}
	if err != nil {
		return "", harnessRequestError(err)
	}
	return accountID, nil
}

// AddAccount creates an account without a login.
func (l *HarnessLogins) AddAccount(harnessID, label string) (swarm.HostHarnessAccount, error) {
	label = strings.TrimSpace(label)
	if len(label) > 100 || strings.ContainsFunc(label, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return swarm.HostHarnessAccount{}, swarm.HarnessError("the account name must be one line of at most 100 characters")
	}
	if _, ok := specByID(harnessID); !ok || harnessID == "" {
		return swarm.HostHarnessAccount{}, swarm.HarnessError("unknown harness")
	}
	a, err := l.m.AddAccount(harnessID, label)
	if err != nil {
		return swarm.HostHarnessAccount{}, harnessRequestError(err)
	}
	l.publishHarness(harnessID)
	return swarm.HostHarnessAccount{ID: a.ID, Label: a.Label, Active: a.Active, AuthStatus: a.AuthStatus, CreatedAt: a.CreatedAt}, nil
}

// SetActiveAccount makes an account the default of its harness for new sessions.
func (l *HarnessLogins) SetActiveAccount(harnessID, accountID string) error {
	if err := l.m.SetActiveAccount(harnessID, accountID); err != nil {
		return harnessRequestError(err)
	}
	l.publishHarness(harnessID)
	return nil
}

// RemoveAccount cancels the account's sign-in, if one runs, and deletes the account with its credentials.
func (l *HarnessLogins) RemoveAccount(harnessID, accountID string) error {
	_, err := l.RemoveAccountWithResult(harnessID, accountID)
	return err
}

// RemoveAccountWithResult also reports skipped provider logout to the paired client.
func (l *HarnessLogins) RemoveAccountWithResult(harnessID, accountID string) (swarm.HostHarnessAccountRemoval, error) {
	// Refuse an unsafe account before cancelling its sign-in or changing any saved state.
	if _, err := l.m.currentAccountDir(harnessID, accountID); err != nil {
		return swarm.HostHarnessAccountRemoval{}, harnessRequestError(err)
	}
	key := loginKey{harnessID, accountID}
	l.mu.Lock()
	l.removing[key] = true // no new sign-in may start in the directory from here on
	lg := l.latest[key]
	if pending := l.starting[key]; pending != nil {
		lg = pending
	}
	if lg != nil {
		l.stopLocked(lg, swarm.HarnessLoginCancelled, loginRemoved)
	}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.removing, key)
		l.mu.Unlock()
	}()
	if lg != nil {
		<-lg.done
	}
	skipped, err := l.m.removeAccount(harnessID, accountID)
	if err != nil && !errors.Is(err, ErrAccountFilesLeft) {
		return swarm.HostHarnessAccountRemoval{}, harnessRequestError(err)
	}
	l.mu.Lock()
	l.retireLocked(key)
	l.saveLocked()
	l.mu.Unlock()
	l.publishHarness(harnessID)
	return swarm.HostHarnessAccountRemoval{OK: err == nil, ProviderLogoutSkipped: skipped}, harnessRequestError(err)
}

// --- Sign-ins ---

// Logins returns the latest sign-in of each account, oldest first.
func (l *HarnessLogins) Logins() []swarm.HarnessLogin {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loginsLocked()
}

func (l *HarnessLogins) loginsLocked() []swarm.HarnessLogin {
	out := make([]swarm.HarnessLogin, 0, len(l.latest))
	for _, lg := range l.latest {
		out = append(out, lg.st)
	}
	slices.SortFunc(out, func(a, b swarm.HarnessLogin) int { return cmp.Compare(a.Seq, b.Seq) })
	return out
}

func (l *HarnessLogins) findLocked(loginID string) (*harnessLogin, error) {
	for _, lg := range l.latest {
		if loginID != "" && lg.st.LoginID == loginID {
			return lg, nil
		}
	}
	return nil, swarm.ErrHarnessLoginUnknown
}

// retireLocked drops the sign-in of an account from latest and keeps how it ended.
func (l *HarnessLogins) retireLocked(key loginKey) {
	if lg := l.latest[key]; lg != nil {
		l.ended = append(l.ended, lg.st)
		l.ended = l.ended[max(0, len(l.ended)-loginEndedKept):]
		delete(l.latest, key)
	}
}

// Login returns one sign-in. It also knows the last ones that were replaced, or whose account was removed.
func (l *HarnessLogins) Login(loginID string) (swarm.HarnessLogin, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, st := range l.ended {
		if loginID != "" && st.LoginID == loginID {
			return st, nil
		}
	}
	lg, err := l.findLocked(loginID)
	if err != nil {
		return swarm.HarnessLogin{}, err
	}
	return lg.st, nil
}

// loginTarget is an account that can be signed in.
type loginTarget struct {
	spec                     loginSpec
	harness, accDir, binPath string
}

func (l *HarnessLogins) target(b *privatefs.RetryBudget, harnessID, accountID string) (loginTarget, error) {
	var none loginTarget
	install, ok := l.m.harnessInstall(harnessID)
	if !ok {
		return none, swarm.HarnessError("unknown harness")
	}
	if !install.Installed {
		return none, swarm.HarnessError(install.Name + " is not installed on the host")
	}
	if note := l.m.loginUnsupported(harnessID, install.BinPath); note != "" {
		return none, swarm.HarnessError(note)
	}
	accDir, err := l.m.currentAccountDir(harnessID, accountID)
	if err != nil {
		return none, harnessRequestError(err)
	}
	if _, err := l.m.credentialDirWith(b.MkdirAll, "accounts", harnessID, accountID); err != nil {
		return none, swarm.HarnessError("the directory of this account on the host is a link or cannot be used")
	}
	if harnessID == "codex" && codexUsesOtherStore(accDir) {
		return none, swarm.HarnessError("the config.toml of this account keeps the Codex login in another store than its files; remove cli_auth_credentials_store there")
	}
	spec, _ := specByID(harnessID)
	env, err := accountEnv(spec, accDir, true)
	if err != nil {
		return none, err
	}
	if accountHasAPIKey(env) {
		return none, swarm.HarnessError("this account uses a saved API key, which would win over a sign-in; add another account")
	}
	return loginTarget{spec: loginSpecs[harnessID], harness: harnessID, accDir: accDir, binPath: install.BinPath}, nil
}

func (l *HarnessLogins) canStartLocked(key loginKey) error {
	switch old := l.latest[key]; {
	case !l.open:
		return swarm.HarnessError("the host's apex-swarmd is shutting down")
	case l.removing[key]:
		return swarm.HarnessError("this account is being removed")
	case old != nil && !old.st.State.Final():
		return &swarm.HarnessLoginActiveError{Current: old.st}
	case l.starting[key] != nil:
		return harnessRequestError(ErrAccountBusy)
	}
	return nil
}

// StartLogin starts the harness's own sign-in command for an account. An account has at most one running sign-in; a
// second start returns a *swarm.HarnessLoginActiveError. Sessions that already use the account keep what they loaded.
func (l *HarnessLogins) StartLogin(harnessID, accountID string) (swarm.HarnessLogin, error) {
	key := loginKey{harnessID, accountID}
	l.mu.Lock()
	if err := l.canStartLocked(key); err != nil {
		l.mu.Unlock()
		return swarm.HarnessLogin{}, err
	}
	// Keep exclusion local to the account while either target check waits.
	lg := newHarnessLogin()
	l.starting[key] = lg
	l.running.Add(1)
	l.mu.Unlock()

	t, err := l.target(lg.budget, harnessID, accountID)
	if err == nil {
		if lg.lock, err = l.m.lockAccount(harnessID, accountID, 0); err != nil {
			err = harnessRequestError(err)
		} else {
			t, err = l.target(lg.budget, harnessID, accountID) // another process may have changed it before the lock
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.starting, key)
	err = cmp.Or(l.canStartLocked(key), err)
	if err != nil {
		lg.cancel()
		lg.lock.Release()
		close(lg.done)
		l.running.Done()
		return swarm.HarnessLogin{}, err
	}
	now := time.Now().UTC()
	lg.st = swarm.HarnessLogin{
		LoginID: randomSwarmID("login-", 16), Harness: harnessID, AccountID: accountID,
		State: swarm.HarnessLoginStarting, StartedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(l.timeout).Format(time.RFC3339),
	}
	l.retireLocked(key)
	l.latest[key] = lg
	l.publishLocked(lg)
	l.saveLocked()
	go l.run(lg, t)
	return lg.st, nil
}

const errLoginNotWaiting = swarm.HarnessError("this sign-in is not waiting for a code")

// SubmitLogin passes the code from the sign-in page to the waiting sign-in command.
func (l *HarnessLogins) SubmitLogin(loginID, input string) (swarm.HarnessLogin, error) {
	input, err := cleanLoginInput(input)
	if err != nil {
		return swarm.HarnessLogin{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lg, err := l.findLocked(loginID)
	if err != nil {
		return swarm.HarnessLogin{}, err
	}
	if !lg.st.AcceptsInput {
		return swarm.HarnessLogin{}, errLoginNotWaiting
	}
	lg.st.State, lg.st.Prompt, lg.st.AcceptsInput = swarm.HarnessLoginVerifying, nil, false
	lg.input <- input // never blocks: AcceptsInput is set once per sign-in
	l.publishLocked(lg)
	return lg.st, nil
}

// CancelLogin ends a sign-in and returns its final state. An ended sign-in stays as it is.
func (l *HarnessLogins) CancelLogin(loginID string) (swarm.HarnessLogin, error) {
	l.mu.Lock()
	lg, err := l.findLocked(loginID)
	if err != nil {
		l.mu.Unlock()
		return swarm.HarnessLogin{}, err
	}
	l.stopLocked(lg, swarm.HarnessLoginCancelled, "")
	l.mu.Unlock()
	<-lg.done // its processes are being killed
	l.mu.Lock()
	defer l.mu.Unlock()
	return lg.st, nil
}

func (l *HarnessLogins) stopLocked(lg *harnessLogin, reason swarm.HarnessLoginState, msg string) {
	if lg.stopped || lg.committed || lg.st.State.Final() {
		return
	}
	lg.stopped, lg.stopReason, lg.stopMsg = true, reason, msg
	lg.cancel()
}

// publishLocked stamps a change of lg and emits it.
func (l *HarnessLogins) publishLocked(lg *harnessLogin) {
	l.stampLocked(lg)
	lg.st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if l.emit != nil {
		l.emit(swarm.EventHarnessLogin, lg.st)
	}
}

func (l *HarnessLogins) stampLocked(lg *harnessLogin) {
	l.seq = max(l.seq+1, time.Now().UnixMilli()) // also increases across daemon restarts
	lg.st.Seq = l.seq
}

// saveLocked keeps the states, but not the prompts, for after a restart. It is best effort.
func (l *HarnessLogins) saveLocked() {
	if l.file == "" {
		return
	}
	list := l.loginsLocked()
	for i := range list {
		list[i].Prompt, list[i].AcceptsInput = nil, false
	}
	if data, err := json.MarshalIndent(list, "", "  "); err == nil {
		_ = writeFileAtomic(l.file, data, 0o600)
	}
}

func (l *HarnessLogins) run(lg *harnessLogin, t loginTarget) {
	defer l.running.Done()
	defer lg.cancel()
	state, msg := l.attempt(lg, t)
	lg.lock.Release()
	l.mu.Lock()
	lg.st.State, lg.st.Message = state, msg
	lg.st.Prompt, lg.st.AcceptsInput, lg.st.ExpiresAt = nil, false, ""
	l.publishLocked(lg)
	l.saveLocked()
	l.mu.Unlock()
	close(lg.done)
	l.publishHarness(t.harness)
}

// attempt runs one sign-in to its end. Its processes are gone when it returns.
//
// The command writes its login to an empty directory of its own, and only a confirmed one is moved into the account.
// So an account keeps its login whatever happens to the command, and an old login is not taken for a new one.
func (l *HarnessLogins) attempt(lg *harnessLogin, t loginTarget) (swarm.HarnessLoginState, string) {
	staged, err := l.m.newStagedDir(lg.budget, t.harness)
	if err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		if lg.stopped {
			return lg.stopReason, lg.stopMsg
		}
		return swarm.HarnessLoginFailed, loginNoDirectory
	}
	defer l.discard(staged)
	dir := staged.path()
	install, _ := l.m.harnessInstall(t.harness)
	if !install.Installed || install.BinPath != t.binPath {
		return swarm.HarnessLoginFailed, loginNotStarted
	}
	tools := l.m.hostTools()
	bin, args, env := tools.loginCommand(l.m.installDir(t.harness), t.harness, t.binPath, dir)
	if bin == "" {
		return swarm.HarnessLoginFailed, loginNotStarted
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = tools.loginEnviron(env)

	var ok bool
	var msg string
	if t.spec.appServer {
		ok, msg = l.runAppServer(lg, cmd, t.spec)
	} else {
		ok, msg = l.runCommand(lg, cmd, t.spec)
	}
	if !ok {
		l.mu.Lock()
		defer l.mu.Unlock()
		state := swarm.HarnessLoginFailed
		if lg.stopped {
			state, msg = lg.stopReason, lg.stopMsg
		}
		if t.spec.hint != "" && (msg == loginTooLong || msg == loginFailedMessage) {
			msg += " " + t.spec.hint
		}
		return state, msg
	}

	if staged.check() != nil { // the processes are gone
		return swarm.HarnessLoginFailed, loginNotSaved
	}

	l.mu.Lock()
	lg.st.State, lg.st.Prompt, lg.st.AcceptsInput, lg.st.Message = swarm.HarnessLoginVerifying, nil, false, ""
	l.publishLocked(lg)
	l.mu.Unlock()
	seen := savedLogin(t.harness, dir) && l.probeLogin(t.harness, "", dir, lg.stop)
	l.mu.Lock()
	if lg.stopped {
		defer l.mu.Unlock()
		return lg.stopReason, lg.stopMsg
	}
	l.mu.Unlock()
	if !seen {
		return swarm.HarnessLoginFailed, loginNotSeen
	}
	return l.saveLogin(t, lg, staged)
}

// saveLogin promotes a verified staged login under the account lock. Keep earlier
// backups until the replacement has also passed the account's own probe.
func (l *HarnessLogins) saveLogin(t loginTarget, lg *harnessLogin, staged ownDir) (swarm.HarnessLoginState, string) {
	accountID := lg.st.AccountID
	if _, err := l.m.currentAccountDir(t.harness, accountID); errors.Is(err, ErrUnknownAccount) {
		return swarm.HarnessLoginCancelled, loginRemoved // by a program that does not know the account's lock
	} else if err != nil {
		return swarm.HarnessLoginFailed, loginNotSaved
	}
	_, err := os.Stat(filepath.Join(t.accDir, t.spec.files[0]))
	replaced := err == nil
	backups := l.m.loginBackups(lg.budget, t.harness, accountID) // of earlier sign-ins that could not be undone
	p := loginPromotion{m: l.m, t: t, account: accountID}
	msg := ""
	promoteErr := p.promote(lg.budget, staged)
	if promoteErr != nil {
		msg = loginNotSaved
	} else if !l.probeLogin(t.harness, p.account, t.accDir, lg.stop) || !savedLogin(t.harness, t.accDir) {
		msg = loginNotSeen
	}
	l.mu.Lock()
	lg.committed = msg == "" && !lg.stopped
	stopped, reason, stopMsg := lg.stopped, lg.stopReason, lg.stopMsg
	l.mu.Unlock()
	if msg != "" || stopped {
		switch err := p.undo(); { // the backup stays after an error
		case errors.Is(promoteErr, errLoginFilesChanged), errors.Is(err, errLoginFilesChanged):
			return swarm.HarnessLoginFailed, loginFilesChanged
		case err != nil:
			return swarm.HarnessLoginFailed, loginNotRestored
		}
		if p.backup.info != nil {
			l.discard(p.backup)
		}
		if stopped {
			return reason, stopMsg
		}
		return swarm.HarnessLoginFailed, msg
	}
	for _, dir := range append(backups, p.backup) {
		l.discard(dir)
	}
	if replaced {
		return swarm.HarnessLoginSucceeded, loginRestartNote
	}
	return swarm.HarnessLoginSucceeded, ""
}

// probeLogin asks whether dir holds a login of its own. Only the staged login has no account ID.
func (l *HarnessLogins) probeLogin(harnessID, accountID, dir string, stop <-chan struct{}) bool {
	for try := range 3 { // a probe runs the CLI with a short timeout, which a busy host can miss
		if try > 0 {
			select {
			case <-time.After(500 * time.Millisecond):
			case <-stop:
				return false
			}
		}
		if accountID != "" && l.m.checkHostAccount(harnessID, accountID) != nil {
			return false
		}
		if ok, detail := l.m.probeAuth(harnessID, dir); ok && (harnessID != "claude" || detail != claudeFileOnly) {
			if accountID != "" && l.m.checkHostAccount(harnessID, accountID) != nil {
				return false
			}
			return !sharedLogin(HarnessAccount{Harness: harnessID, ConfigDir: dir, AuthStatus: "ready"})
		}
	}
	return false
}

// setPrompt shows the operator what to do. expiresIn is 0 if the harness does not say how long the code is valid.
func (l *HarnessLogins) setPrompt(lg *harnessLogin, p *swarm.HarnessLoginPrompt, hint string, expiresIn time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if expiresIn > 0 && expiresIn < l.timeout {
		lg.st.ExpiresAt = time.Now().UTC().Add(expiresIn).Format(time.RFC3339)
	}
	lg.st.State, lg.st.Prompt, lg.st.Message = swarm.HarnessLoginWaiting, p, hint
	lg.st.AcceptsInput = p.Kind == swarm.HarnessPromptPasteCode
	l.publishLocked(lg)
}

// loginProcess is a running sign-in command with its descendants.
type loginProcess struct {
	proc  *bgProcess
	stdin io.WriteCloser
	exit  chan struct{} // closed once the whole tree is gone
	cmd   *exec.Cmd
}

func startLoginProcess(cmd *exec.Cmd) (*loginProcess, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	cmd.WaitDelay = bgDrainTimeout // for output held open by a descendant
	proc, err := startBgProcess(cmd)
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	p := &loginProcess{proc: proc, stdin: stdin, exit: make(chan struct{}), cmd: cmd}
	go func() {
		defer close(p.exit)
		_ = cmd.Wait()
		proc.finish()
	}()
	return p, nil
}

// kill ends the tree and waits until it is gone.
func (p *loginProcess) kill() {
	p.proc.terminate(true)
	<-p.exit
}

// loginOutput keeps the start of what a sign-in command prints, in memory only.
type loginOutput struct {
	mu   sync.Mutex
	data []byte
	more chan struct{} // has a value after new output
}

func (o *loginOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.data = append(o.data, p[:min(len(p), loginOutputLimit-len(o.data))]...)
	o.mu.Unlock()
	select {
	case o.more <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (o *loginOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.data)
}

// giveUp stops lg from inside its attempt.
func (l *HarnessLogins) giveUp(lg *harnessLogin, state swarm.HarnessLoginState, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopLocked(lg, state, msg)
}

// runCommand runs a sign-in command that prints its prompt. ok means that the command reported success.
func (l *HarnessLogins) runCommand(lg *harnessLogin, cmd *exec.Cmd, spec loginSpec) (ok bool, msg string) {
	out := &loginOutput{more: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = out, out
	p, err := startLoginProcess(cmd)
	if err != nil {
		return false, loginNotStarted
	}
	overall, prompt := time.NewTimer(l.timeout), time.NewTimer(l.promptTimeout)
	defer overall.Stop()
	defer prompt.Stop()
	prompted, unknown, killed := false, false, false
	for ended := false; !ended; {
		select {
		case <-out.more:
			if !prompted {
				if found := parseLoginPrompt(spec, out.String()); found != nil {
					prompted = true
					l.setPrompt(lg, found, spec.hint, 0)
				} else if !unknown && loginURLRe.MatchString(out.String()) {
					unknown = true
					prompt.Reset(min(l.unknownPage, l.promptTimeout)) // the rest of a known prompt follows at once
				}
			}
		case input := <-lg.input:
			// Not here: a command that does not read could block it. Its end closes the pipe. An error means that it is
			// ending, which p.exit reports.
			go func() { _, _ = io.WriteString(p.stdin, input+"\n") }()
		case <-prompt.C:
			if !prompted {
				l.giveUp(lg, swarm.HarnessLoginFailed, loginNoPrompt)
			}
		case <-overall.C:
			l.giveUp(lg, swarm.HarnessLoginTimedOut, loginTooLong)
		case <-lg.stop:
			select {
			case <-p.exit:
			default:
				killed = true
				p.kill()
			}
			ended = true
		case <-p.exit:
			ended = true
		}
	}
	// A command that finished just before it was stopped has already saved the new login. On Windows the exit code of a
	// killed tree says nothing.
	if killed && runtime.GOOS == "windows" {
		return false, loginFailedMessage
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
		return false, loginFailure(out.String())
	}
	if !prompted {
		return false, loginNoPrompt // whatever it did, the operator did not sign in
	}
	return true, ""
}

// --- vibe-app-server ---

type appServerReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type vibeLoginPoll struct {
	AuthorizationURL        string `json:"authorizationUrl"`
	Status                  string `json:"status"`
	ErrorReason             string `json:"errorReason"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete"`
	UserCode                string `json:"userCode"`
	ExpiresIn               int    `json:"expiresIn"`
}

const (
	appServerExitGrace    = 3 * time.Second
	appServerWriteTimeout = 10 * time.Second
)

const vibeAppServerProtocol = 1 // the same as in vibe_app_server_acp.mjs

// A paired host can only publish a device prompt. In particular, it must
// never direct the operator's browser to a loopback callback.
func (l *HarnessLogins) runAppServer(lg *harnessLogin, cmd *exec.Cmd, spec loginSpec) (bool, string) {
	login := vibeLogin{
		stop: lg.stop, timeout: l.timeout, promptTimeout: l.promptTimeout, pollInterval: l.pollInterval,
		present: func(page, code string, expires time.Duration) bool {
			l.setPrompt(lg, &swarm.HarnessLoginPrompt{Kind: spec.kind, URL: page, UserCode: code}, spec.hint, expires)
			return true
		},
	}
	ok, msg := login.run(cmd)
	if msg == loginTooLong {
		l.giveUp(lg, swarm.HarnessLoginTimedOut, msg)
	}
	return ok, msg
}

type vibeLogin struct {
	stop                                 <-chan struct{}
	timeout, promptTimeout, pollInterval time.Duration
	browser                              bool
	present                              func(page, code string, expires time.Duration) bool
}

// run owns the process tree. Only validated prompts and fixed messages can
// leave this client. In particular, RPC errors may contain credentials.
func (l vibeLogin) run(cmd *exec.Cmd) (ok bool, msg string) {
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	p, err := startLoginProcess(cmd)
	if err != nil {
		return false, loginNotStarted
	}
	replies := make(chan appServerReply)
	quit := make(chan struct{})
	go func() {
		<-p.exit
		_ = pw.Close()
	}()
	go func() {
		defer close(replies)
		lines := bufio.NewScanner(pr)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var r appServerReply
			if json.Unmarshal(lines.Bytes(), &r) != nil || r.ID == 0 {
				continue // a notification or a log line
			}
			select {
			case replies <- r:
			case <-quit:
				return
			}
		}
	}()
	defer func() {
		_ = pr.Close() // before the kill: the output copy of cmd must not block
		close(quit)
		p.kill()
	}()

	overall := time.NewTimer(l.timeout)
	defer overall.Stop()
	prompt := time.NewTimer(l.promptTimeout)
	defer prompt.Stop()
	nextID := 0
	var deadlineMessage string
	defer func() {
		if deadlineMessage != "" {
			ok, msg = false, deadlineMessage
		}
	}()
	errStopped := errors.New("stopped")
	send := func(msg map[string]any) error {
		msg["jsonrpc"] = "2.0"
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		written := make(chan error, 1)
		go func() {
			_, err := p.stdin.Write(append(data, '\n'))
			written <- err
		}()
		select {
		case err := <-written:
			return err
		case <-prompt.C:
			deadlineMessage = loginNoPrompt
			return errStopped
		case <-overall.C:
			deadlineMessage = loginTooLong
			return errStopped
		case <-l.stop:
			return errStopped
		case <-time.After(appServerWriteTimeout): // it does not read; the kill ends the write
			return os.ErrDeadlineExceeded
		}
	}
	// wait returns the reply with the given id, or nil after d if id is 0.
	wait := func(id int, d time.Duration) (json.RawMessage, error) {
		var pause <-chan time.Time
		if id == 0 {
			timer := time.NewTimer(d)
			defer timer.Stop()
			pause = timer.C
		}
		for {
			select {
			case r, open := <-replies:
				if !open {
					return nil, io.ErrUnexpectedEOF
				}
				if id != 0 && r.ID == id {
					if len(r.Error) > 0 && string(r.Error) != "null" {
						return nil, errVibeRefused
					}
					return r.Result, nil
				}
			case <-pause:
				return nil, nil
			case <-prompt.C:
				deadlineMessage = loginNoPrompt
				return nil, errStopped
			case <-overall.C:
				deadlineMessage = loginTooLong
				return nil, errStopped
			case <-l.stop:
				return nil, errStopped
			}
		}
	}
	call := func(method string, params, result any) error {
		nextID++
		if err := send(map[string]any{"id": nextID, "method": method, "params": params}); err != nil {
			return err
		}
		raw, err := wait(nextID, 0)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, result)
	}

	var hello struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	client := map[string]any{"clientInfo": map[string]any{"name": "apexcode", "version": "1", "entrypoint": "acp"}, "capabilities": map[string]any{}}
	if err := call("initialize", client, &hello); err != nil {
		return false, loginFailedMessage
	}
	if hello.ProtocolVersion != vibeAppServerProtocol {
		return false, loginNoPrompt
	}
	if err := send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return false, loginFailedMessage
	}

	oidc := vibeOIDC{
		call: call,
		pause: func() error {
			_, err := wait(0, l.pollInterval)
			return err
		},
		present: func(page, code string, expires time.Duration) bool {
			if isClosed(l.stop) || !l.present(page, code, expires) {
				return false
			}
			prompt.Stop()
			return true
		},
	}
	msg, retry := oidc.attempt(l.browser)
	if retry && !isClosed(l.stop) {
		// A new start requests device flow on the same connection.
		msg, _ = oidc.attempt(false)
	}
	if msg != "" {
		return false, msg
	}

	// Let it end by itself: it may still be writing its files.
	_ = p.stdin.Close()
	for grace := time.After(appServerExitGrace); ; {
		select {
		case _, open := <-replies:
			if !open {
				return true, ""
			}
		case <-grace:
			return true, ""
		case <-l.stop:
			return false, loginFailedMessage
		}
	}
}

var errVibeRefused = errors.New("app server refused request")

type vibeOIDC struct {
	call    func(method string, params, result any) error
	pause   func() error
	present func(page, code string, expires time.Duration) bool
}

// attempt returns a fixed failure message, or "" on completion. Only a
// browser attempt that hasn't opened a page may retry with a device code.
// A broken connection or cancellation always ends the login.
func (o vibeOIDC) attempt(browser bool) (msg string, retryDevice bool) {
	flow := "device"
	if browser {
		flow = "browser"
	}
	var attempt struct {
		AttemptID string `json:"attemptId"`
		Flow      string `json:"flow"`
	}
	err := o.call("setup/oidc-start", map[string]any{"flow": flow}, &attempt)
	if err != nil || attempt.AttemptID == "" || len(attempt.AttemptID) > 256 {
		return loginFailedMessage, browser && (err == nil || err == errVibeRefused)
	}
	if attempt.Flow == "device" {
		browser = false
	}
	prompted := false
	for {
		var poll vibeLoginPoll
		if err := o.call("setup/oidc-poll", map[string]any{"attemptId": attempt.AttemptID}, &poll); err != nil {
			return loginFailedMessage, browser && !prompted && err == errVibeRefused
		}
		switch poll.Status {
		case "completed":
			if !prompted {
				return loginNoPrompt, false
			}
			return "", false
		case "cancelled", "canceled":
			return loginFailedMessage, false
		case "failed":
			return vibeLoginFailure(poll.ErrorReason), browser && !prompted
		}
		if !prompted && poll.hasPrompt() {
			var page, code string
			if browser && poll.AuthorizationURL != "" {
				page = vibeBrowserURL(poll.AuthorizationURL)
			} else {
				// The server can also select device flow itself.
				browser = false
				page = signInURL(firstNonEmpty(poll.VerificationURIComplete, poll.VerificationURI), loginSpecs["vibe"])
				code = poll.UserCode
				if !userCodeRe.MatchString(code) {
					return loginNoPrompt, false
				}
			}
			if page == "" || !o.present(page, code, time.Duration(poll.ExpiresIn)*time.Second) {
				return loginNoPrompt, browser
			}
			prompted = true
		}
		if o.pause() != nil {
			return loginFailedMessage, false
		}
	}
}

func (p vibeLoginPoll) hasPrompt() bool {
	return p.AuthorizationURL != "" || p.VerificationURIComplete != "" || p.VerificationURI != "" || p.UserCode != ""
}

func vibeLoginFailure(reason string) string {
	switch reason {
	case "access_denied":
		return loginDeclined
	case "timeout", "browser_timeout":
		return loginCodeExpired
	case "network_error":
		return loginNoNetwork
	case "storage_error":
		return loginNotSaved
	}
	return loginFailedMessage
}
