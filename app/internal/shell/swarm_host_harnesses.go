package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"apex/internal/swarm"
)

// swarmHostHarnessTimeout allows for the auth probes, which run the harnesses' CLIs on the host.
const swarmHostHarnessTimeout = 30 * time.Second

// SwarmHostHarnesses are the harness accounts of a paired host.
type SwarmHostHarnesses struct {
	HostID    string `json:"hostId"`
	Supported bool   `json:"supported"` // false = the host's apex-swarmd is too old
	swarm.HostHarnessList
}

// SwarmHostHarnessEvent is the payload of EventSwarmHostHarness. One of the other fields is set.
type SwarmHostHarnessEvent struct {
	HostID  string              `json:"hostId"`
	Login   *swarm.HarnessLogin `json:"login,omitempty"`
	Harness *swarm.HostHarness  `json:"harness,omitempty"`
	Resync  bool                `json:"resync,omitempty"` // events were missed: read the state again
}

const rpcMethodNotFound = -32601

var errHostHarnessOutdated = errors.New("the host needs a newer apex-swarmd to manage harness accounts")

// callHostHarness calls a harness.* method of a paired host.
func (s *SwarmService) callHostHarness(hostID, method string, params map[string]any, out any) error {
	if hostID == localSwarmHostID {
		return errors.New("manage the harness accounts of this computer in Settings, under Harnesses")
	}
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostHarnessTimeout)
	defer cancel()
	token := client.Info().Token
	var raw json.RawMessage
	err = client.Call(ctx, method, params, &raw)
	if err == nil && out != nil {
		return decodeFromHost(raw, token, out)
	}
	var rpcErr *swarm.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case rpcMethodNotFound:
			return errHostHarnessOutdated
		case swarm.RPCHarnessLoginActive:
			active := &swarm.HarnessLoginActiveError{}
			if decodeFromHost(rpcErr.Data, token, &active.Current) == nil {
				cleanHostLogin(&active.Current)
			}
			return active
		case swarm.RPCHarnessError:
			err = hostHarnessError(rpcErr.Message)
		}
	}
	return redactSwarmError(err, token)
}

// hostHarnessError is what a host answered to a request that it refused.
type hostHarnessError string

func (e hostHarnessError) Error() string { return string(e) }

// decodeFromHost decodes an answer or event of a paired host into out. The host is not trusted: it does not get the
// pairing token into the UI.
func decodeFromHost(raw []byte, token string, out any) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return errors.New("the host sent an invalid answer")
	}
	var clean func(any) any
	clean = func(v any) any {
		switch v := v.(type) {
		case string:
			if token != "" {
				return strings.ReplaceAll(v, token, "[redacted]")
			}
		case []any:
			for i := range v {
				v[i] = clean(v[i])
			}
		case map[string]any:
			for k := range v {
				v[k] = clean(v[k])
			}
		}
		return v
	}
	data, err := json.Marshal(clean(value))
	if err != nil || json.Unmarshal(data, out) != nil {
		return errors.New("the host sent an invalid answer")
	}
	return nil
}

// cleanHostLogin keeps only what a sign-in of a paired host can say: a known page and a known message. So the host
// cannot send back a pasted code, or show the operator text of its own.
func cleanHostLogin(st *swarm.HarnessLogin) {
	switch st.State {
	case swarm.HarnessLoginStarting, swarm.HarnessLoginWaiting, swarm.HarnessLoginVerifying,
		swarm.HarnessLoginSucceeded, swarm.HarnessLoginFailed, swarm.HarnessLoginCancelled, swarm.HarnessLoginTimedOut:
	default:
		st.State = swarm.HarnessLoginFailed
	}
	st.StartedAt, st.UpdatedAt, st.ExpiresAt = cleanTime(st.StartedAt), cleanTime(st.UpdatedAt), cleanTime(st.ExpiresAt)
	if st.Message != "" && !knownLoginMessage(st.Harness, st.Message) {
		st.Message = ""
		if st.State == swarm.HarnessLoginFailed {
			st.Message = loginFailedMessage
		}
	}
	spec := loginSpecs[st.Harness]
	if st.State != swarm.HarnessLoginWaiting {
		st.Prompt = nil
	}
	if p := st.Prompt; p != nil {
		if p.URL = signInURL(p.URL, spec); p.Kind != spec.kind {
			p.URL = ""
		}
		if p.Kind = spec.kind; p.Kind != swarm.HarnessPromptDeviceCode || !userCodeRe.MatchString(p.UserCode) {
			p.UserCode = ""
		}
	}
	st.AcceptsInput = st.AcceptsInput && st.Prompt != nil && st.Prompt.URL != "" && spec.kind == swarm.HarnessPromptPasteCode
}

func cleanTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func cleanHostHarness(h *swarm.HostHarness) {
	h.InstallError = swarm.SafeInstallError(h.InstallError)
	for i := range h.Accounts {
		cleanHostAccount(&h.Accounts[i])
	}
}

func cleanHostAccount(a *swarm.HostHarnessAccount) {
	a.AuthDetail, a.CreatedAt = safeAuthDetail(a.AuthDetail), cleanTime(a.CreatedAt)
	if a.AuthStatus != "ready" {
		a.AuthStatus = "auth-needed"
	}
}

// callHostLogin calls a method that answers with the sign-in for which ok is true.
func (s *SwarmService) callHostLogin(hostID, method string, params map[string]any, ok func(swarm.HarnessLogin) bool) (swarm.HarnessLogin, error) {
	var out swarm.HarnessLogin
	err := s.callHostHarness(hostID, method, params, &out)
	var active *swarm.HarnessLoginActiveError
	if errors.As(err, &active) && active.Current.LoginID != "" {
		out, err = active.Current, nil
	}
	if err != nil {
		return swarm.HarnessLogin{}, err
	}
	if !ok(out) {
		return swarm.HarnessLogin{}, errors.New("the host answered for another sign-in")
	}
	cleanHostLogin(&out)
	return out, nil
}

// ListHostHarnesses returns the harnesses and accounts of a paired host, with the running and last sign-ins.
func (s *SwarmService) ListHostHarnesses(hostID string) (SwarmHostHarnesses, error) {
	out := SwarmHostHarnesses{HostID: hostID, Supported: true}
	err := s.callHostHarness(hostID, "harness.list", nil, &out.HostHarnessList)
	if errors.Is(err, errHostHarnessOutdated) {
		out.Supported, err = false, nil
	} else if err != nil {
		return SwarmHostHarnesses{}, errors.New("could not list harnesses on this host; check the connection and retry")
	}
	if out.Harnesses == nil {
		out.Harnesses = []swarm.HostHarness{}
	}
	if out.Logins == nil {
		out.Logins = []swarm.HarnessLogin{}
	}
	for i := range out.Harnesses {
		cleanHostHarness(&out.Harnesses[i])
	}
	for i := range out.Logins {
		cleanHostLogin(&out.Logins[i])
	}
	return out, err
}

// InstallHostHarness starts a managed install on a paired host. ListHostHarnesses reports its progress.
func (s *SwarmService) InstallHostHarness(hostID, harness string) error {
	if hostID == localSwarmHostID {
		return errors.New("install harnesses on this computer in Settings, under Harnesses")
	}
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return swarm.HarnessInstallUnavailable
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostHarnessTimeout)
	defer cancel()
	return client.InstallHarness(ctx, harness)
}

// AddHostHarnessAccount creates an account on a paired host. It still needs a sign-in.
func (s *SwarmService) AddHostHarnessAccount(hostID, harness, label string) (swarm.HostHarnessAccount, error) {
	var out swarm.HostHarnessAccount
	err := s.callHostHarness(hostID, "harness.account.add", map[string]any{"harness": harness, "label": label}, &out)
	cleanHostAccount(&out)
	return out, err
}

// RemoveHostHarnessAccount deletes an account and its login from a paired host.
func (s *SwarmService) RemoveHostHarnessAccount(hostID, harness, accountID string) (swarm.HostHarnessAccountRemoval, error) {
	var out swarm.HostHarnessAccountRemoval
	err := s.callHostHarness(hostID, "harness.account.remove", map[string]any{"harness": harness, "accountId": accountID}, &out)
	return out, err
}

// SetActiveHostHarnessAccount makes an account the default for new sessions on a paired host.
func (s *SwarmService) SetActiveHostHarnessAccount(hostID, harness, accountID string) error {
	return s.callHostHarness(hostID, "harness.account.activate", map[string]any{"harness": harness, "accountId": accountID}, nil)
}

// StartHostHarnessLogin starts the harness's own sign-in command on a paired host. If the account has one running, that
// one is returned.
func (s *SwarmService) StartHostHarnessLogin(hostID, harness, accountID string) (swarm.HarnessLogin, error) {
	return s.callHostLogin(hostID, "harness.login.start", map[string]any{"harness": harness, "accountId": accountID},
		func(st swarm.HarnessLogin) bool {
			return matchesHostLoginStart(st, harness, accountID)
		})
}

func matchesHostLoginStart(st swarm.HarnessLogin, harness, accountID string) bool {
	return st.Harness == harness && st.AccountID == accountID && st.LoginID != ""
}

// StartNewHostHarnessLogin only returns a sign-in started by this request, so setup can safely cancel it.
func (s *SwarmService) StartNewHostHarnessLogin(hostID, harness, accountID string) (swarm.HarnessLogin, error) {
	var out swarm.HarnessLogin
	err := s.callHostHarness(hostID, "harness.login.start", map[string]any{"harness": harness, "accountId": accountID}, &out)
	var active *swarm.HarnessLoginActiveError
	if errors.As(err, &active) {
		return swarm.HarnessLogin{}, errors.New("a sign-in is already running for this account")
	}
	if err != nil || !matchesHostLoginStart(out, harness, accountID) {
		return swarm.HarnessLogin{}, errors.New("could not confirm sign-in on this host")
	}
	cleanHostLogin(&out)
	return out, nil
}

// HostHarnessLogins returns the running and last sign-ins of a paired host.
func (s *SwarmService) HostHarnessLogins(hostID string) ([]swarm.HarnessLogin, error) {
	var out struct {
		Logins []swarm.HarnessLogin `json:"logins"`
	}
	err := s.callHostHarness(hostID, "harness.login.status", nil, &out)
	if out.Logins == nil {
		out.Logins = []swarm.HarnessLogin{}
	}
	for i := range out.Logins {
		cleanHostLogin(&out.Logins[i])
	}
	return out.Logins, err
}

// SubmitHostHarnessLogin sends the code that the operator pasted to the sign-in command.
func (s *SwarmService) SubmitHostHarnessLogin(hostID, loginID, input string) (swarm.HarnessLogin, error) {
	input, err := cleanLoginInput(input)
	if err != nil {
		return swarm.HarnessLogin{}, err
	}
	out, err := s.callHostLogin(hostID, "harness.login.submit", map[string]any{"loginId": loginID, "input": input},
		func(st swarm.HarnessLogin) bool {
			return st.LoginID == loginID && !strings.Contains(st.Harness, input) && !strings.Contains(st.AccountID, input)
		})
	out.Prompt, out.AcceptsInput = nil, false // the answer only confirms the state
	// Whatever else failed, the text could quote the request with the code.
	var refused hostHarnessError
	switch {
	case err == nil, errors.Is(err, errHostHarnessOutdated):
	case errors.As(err, &refused) && (refused == hostHarnessError(errLoginNotWaiting) || string(refused) == swarm.ErrHarnessLoginUnknown.Error()):
	case refused != "":
		err = errors.New("the host did not take the code; start the sign-in again")
	default:
		err = errors.New("the code could not be sent to the host; check the connection and try again")
	}
	return out, err
}

// CancelHostHarnessLogin ends a sign-in on a paired host.
func (s *SwarmService) CancelHostHarnessLogin(hostID, loginID string) (swarm.HarnessLogin, error) {
	return s.callHostLogin(hostID, "harness.login.cancel", map[string]any{"loginId": loginID},
		func(st swarm.HarnessLogin) bool { return st.LoginID == loginID })
}

// OpenHostHarnessLogin opens the sign-in page of a harness in the operator's browser. The page comes from the host, so
// only the pages that this harness is known to use are opened.
func (s *SwarmService) OpenHostHarnessLogin(harness, page string) error {
	if signInURL(page, loginSpecs[harness]) == "" {
		return errors.New("the host sent a page that is not a known sign-in page of this harness, so it was not opened")
	}
	if err := s.openURL(page); err != nil {
		return errors.New("no browser could be opened; copy the link instead")
	}
	return nil
}

func openInBrowser(page string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows": // not through cmd.exe, which would interpret the & in a URL
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", page)
	case "darwin":
		cmd = exec.Command("open", page)
	default:
		cmd = exec.Command("xdg-open", page)
	}
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// handleHostHarnessEvent passes the harness events of a paired host on. The local host's accounts have their own view.
func (s *SwarmService) handleHostHarnessEvent(hostID string, ev swarm.DaemonEvent) {
	if hostID == localSwarmHostID {
		return
	}
	token := ""
	if client := s.liveHostClient(hostID); client != nil {
		token = client.Info().Token
	}
	out := SwarmHostHarnessEvent{HostID: hostID}
	switch ev.Type {
	case swarm.EventHarnessLogin:
		if decodeFromHost(ev.Data, token, &out.Login) != nil || out.Login == nil {
			return
		}
		cleanHostLogin(out.Login)
	case swarm.EventHarnessChanged:
		if decodeFromHost(ev.Data, token, &out.Harness) != nil || out.Harness == nil {
			return
		}
		cleanHostHarness(out.Harness)
	}
	s.emit(EventSwarmHostHarness, out)
}
