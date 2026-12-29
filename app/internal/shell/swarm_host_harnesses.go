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

// callHostHarness calls a harness.* method of a paired host. secret is what the operator pasted; no error contains it.
func (s *SwarmService) callHostHarness(hostID, method string, params map[string]any, out any, secret string) error {
	if hostID == localSwarmHostID {
		return errors.New("manage the harness accounts of this computer in Settings, under Harnesses")
	}
	client, _, err := s.hostClient(hostID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.sseCtx, swarmHostHarnessTimeout)
	defer cancel()
	err = client.Call(ctx, method, params, out)
	var rpcErr *swarm.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case rpcMethodNotFound:
			return errHostHarnessOutdated
		case swarm.RPCHarnessLoginActive:
			err = &swarm.HarnessLoginActiveError{}
			var active swarm.HarnessLoginActiveError
			if json.Unmarshal(rpcErr.Data, &active.Current) == nil {
				err = &active
			}
		case swarm.RPCHarnessError:
			err = errors.New(rpcErr.Message)
		}
	}
	escaped, _ := json.Marshal(secret) // as it stood in the request, which a proxy could quote
	for _, hidden := range []string{client.Info().Token, secret, strings.Trim(string(escaped), `"`)} {
		err = redactSwarmError(err, hidden)
	}
	return err
}

// ListHostHarnesses returns the harnesses and accounts of a paired host, with the running and last sign-ins.
func (s *SwarmService) ListHostHarnesses(hostID string) (SwarmHostHarnesses, error) {
	out := SwarmHostHarnesses{HostID: hostID, Supported: true}
	err := s.callHostHarness(hostID, "harness.list", nil, &out.HostHarnessList, "")
	if errors.Is(err, errHostHarnessOutdated) {
		out.Supported, err = false, nil
	}
	if out.Harnesses == nil {
		out.Harnesses = []swarm.HostHarness{}
	}
	if out.Logins == nil {
		out.Logins = []swarm.HarnessLogin{}
	}
	return out, err
}

// AddHostHarnessAccount creates an account on a paired host. It still needs a sign-in.
func (s *SwarmService) AddHostHarnessAccount(hostID, harness, label string) (swarm.HostHarnessAccount, error) {
	var out swarm.HostHarnessAccount
	err := s.callHostHarness(hostID, "harness.account.add", map[string]any{"harness": harness, "label": label}, &out, "")
	return out, err
}

// RemoveHostHarnessAccount deletes an account and its login from a paired host.
func (s *SwarmService) RemoveHostHarnessAccount(hostID, harness, accountID string) error {
	return s.callHostHarness(hostID, "harness.account.remove", map[string]any{"harness": harness, "accountId": accountID}, nil, "")
}

// SetActiveHostHarnessAccount makes an account the default for new sessions on a paired host.
func (s *SwarmService) SetActiveHostHarnessAccount(hostID, harness, accountID string) error {
	return s.callHostHarness(hostID, "harness.account.activate", map[string]any{"harness": harness, "accountId": accountID}, nil, "")
}

// StartHostHarnessLogin starts the harness's own sign-in command on a paired host. If the account has one running, that
// one is returned.
func (s *SwarmService) StartHostHarnessLogin(hostID, harness, accountID string) (swarm.HarnessLogin, error) {
	var out swarm.HarnessLogin
	err := s.callHostHarness(hostID, "harness.login.start", map[string]any{"harness": harness, "accountId": accountID}, &out, "")
	var active *swarm.HarnessLoginActiveError
	if errors.As(err, &active) && active.Current.LoginID != "" {
		return active.Current, nil
	}
	return out, err
}

// HostHarnessLogins returns the running and last sign-ins of a paired host.
func (s *SwarmService) HostHarnessLogins(hostID string) ([]swarm.HarnessLogin, error) {
	var out struct {
		Logins []swarm.HarnessLogin `json:"logins"`
	}
	err := s.callHostHarness(hostID, "harness.login.status", nil, &out, "")
	if out.Logins == nil {
		out.Logins = []swarm.HarnessLogin{}
	}
	return out.Logins, err
}

// SubmitHostHarnessLogin sends the code that the operator pasted to the sign-in command.
func (s *SwarmService) SubmitHostHarnessLogin(hostID, loginID, input string) (swarm.HarnessLogin, error) {
	var out swarm.HarnessLogin
	input, err := cleanLoginInput(input)
	if err != nil {
		return out, err
	}
	err = s.callHostHarness(hostID, "harness.login.submit", map[string]any{"loginId": loginID, "input": input}, &out, input)
	return out, err
}

// CancelHostHarnessLogin ends a sign-in on a paired host.
func (s *SwarmService) CancelHostHarnessLogin(hostID, loginID string) (swarm.HarnessLogin, error) {
	var out swarm.HarnessLogin
	err := s.callHostHarness(hostID, "harness.login.cancel", map[string]any{"loginId": loginID}, &out, "")
	return out, err
}

// OpenHostHarnessLogin opens the sign-in page of a harness in the operator's browser. The page comes from the host, so
// only the pages that this harness is known to use are opened.
func (s *SwarmService) OpenHostHarnessLogin(harness, page string) error {
	if signInURL(page, loginSpecs[harness].hosts) == "" {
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
	out := SwarmHostHarnessEvent{HostID: hostID}
	switch ev.Type {
	case swarm.EventHarnessLogin:
		if json.Unmarshal(ev.Data, &out.Login) != nil || out.Login == nil {
			return
		}
	case swarm.EventHarnessChanged:
		if json.Unmarshal(ev.Data, &out.Harness) != nil || out.Harness == nil {
			return
		}
	}
	s.emit(EventSwarmHostHarness, out)
}
