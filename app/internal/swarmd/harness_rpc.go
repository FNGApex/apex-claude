package swarmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"apex/internal/quota"
	"apex/internal/swarm"
)

// HarnessHost installs harnesses and manages their accounts on this machine. Its methods return a swarm.HarnessError
// for everything an operator may read. Any other error is reported without its text.
type HarnessHost interface {
	// Start is called once the daemon owns the state directory. emit does not block.
	Start(emit func(event string, payload any))
	// Close ends every install and sign-in with its processes.
	Close()

	List() swarm.HostHarnessList
	// InstallHarness starts a managed install, returning nil also if one is already running for this harness.
	InstallHarness(harness string) error
	ActiveAccountID(harness string) string
	// SessionAccount returns accountID, or the default account for "", if it exists now. "" means that the harness has
	// no accounts here.
	SessionAccount(harness, accountID string) (string, error)
	AddAccount(harness, label string) (swarm.HostHarnessAccount, error)
	SetActiveAccount(harness, accountID string) error
	RemoveAccountWithResult(harness, accountID string) (swarm.HostHarnessAccountRemoval, error)

	Logins() []swarm.HarnessLogin
	Login(loginID string) (swarm.HarnessLogin, error)
	StartLogin(harness, accountID string) (swarm.HarnessLogin, error)
	SubmitLogin(loginID, input string) (swarm.HarnessLogin, error)
	CancelLogin(loginID string) (swarm.HarnessLogin, error)
}

func harnessRPCError(err error) *daemonRPCError {
	var active *swarm.HarnessLoginActiveError
	if errors.As(err, &active) {
		return &daemonRPCError{Code: swarm.RPCHarnessLoginActive, Message: active.Error(), Data: active.Current}
	}
	return &daemonRPCError{Code: swarm.RPCHarnessError, Message: swarm.SafeHarnessMessage(err, "the host could not do this")}
}

// installHarnessID accepts exactly one "harness" key. Decoding into a struct would also accept
// case variants and repeated keys, even with DisallowUnknownFields.
func installHarnessID(raw json.RawMessage) (string, bool) {
	if !json.Valid(raw) {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	open, _ := dec.Token()
	key, _ := dec.Token()
	var id string
	if open != json.Delim('{') || key != "harness" || dec.Decode(&id) != nil || dec.More() {
		return "", false
	}
	return id, swarm.ValidInstallHarness(id)
}

// harnessRPC serves the harness.* methods of /rpc. They are for the operator: /mcp does not offer them, and dispatchHITL
// refuses them.
func (d *Daemon) harnessRPC(method string, raw json.RawMessage) (any, *daemonRPCError) {
	host := d.cfg.HarnessHost
	if host == nil {
		return nil, &daemonRPCError{Code: -32601, Message: "this daemon does not manage harnesses"}
	}
	if method == "harness.install" {
		id, ok := installHarnessID(raw)
		if !ok {
			return nil, &daemonRPCError{Code: -32602, Message: "invalid harness install params"}
		}
		if err := host.InstallHarness(id); err != nil {
			msg := swarm.SafeHarnessMessage(err, swarm.HarnessInstallFailed.Error())
			return nil, &daemonRPCError{Code: swarm.RPCHarnessError, Message: swarm.SafeInstallError(msg)}
		}
		return map[string]bool{"ok": true}, nil
	}
	var p struct {
		Harness   string `json:"harness"`
		AccountID string `json:"accountId"`
		Label     string `json:"label"`
		LoginID   string `json:"loginId"`
		Input     string `json:"input"` // a secret
	}
	if raw = bytes.TrimSpace(raw); len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
		// The JSON error could quote the input.
		return nil, &daemonRPCError{Code: -32602, Message: "invalid params"}
	}
	missing := false
	switch method {
	case "harness.account.add":
		missing = p.Harness == ""
	case "harness.account.remove", "harness.account.activate", "harness.login.start":
		missing = p.Harness == "" || p.AccountID == ""
	case "harness.login.submit", "harness.login.cancel":
		missing = p.LoginID == ""
	}
	if missing {
		return nil, &daemonRPCError{Code: -32602, Message: "invalid params: a required field is missing"}
	}

	var res any
	var err error
	switch method {
	case "harness.list":
		res = host.List()
	case "harness.account.add":
		res, err = host.AddAccount(p.Harness, p.Label)
	case "harness.account.activate":
		err = host.SetActiveAccount(p.Harness, p.AccountID)
	case "harness.account.remove":
		var release func()
		if release, err = d.accounts.reserve(p.Harness, p.AccountID); err == nil {
			if err = d.harnessAccountFree(p.Harness, p.AccountID); err == nil {
				res, err = host.RemoveAccountWithResult(p.Harness, p.AccountID)
			}
			release()
		}
	case "harness.login.start":
		res, err = host.StartLogin(p.Harness, p.AccountID)
	case "harness.login.status":
		logins := []swarm.HarnessLogin{}
		if p.LoginID == "" {
			logins = append(logins, host.Logins()...)
		} else {
			var login swarm.HarnessLogin
			login, err = host.Login(p.LoginID)
			logins = append(logins, login)
		}
		res = map[string]any{"logins": logins}
	case "harness.login.submit":
		res, err = host.SubmitLogin(p.LoginID, p.Input)
	case "harness.login.cancel":
		res, err = host.CancelLogin(p.LoginID)
	default:
		return nil, &daemonRPCError{Code: -32601, Message: "method not found: " + method}
	}
	if err != nil {
		return nil, harnessRPCError(err)
	}
	if res == nil {
		res = map[string]bool{"ok": true}
	}
	return res, nil
}

// harnessAccountFree refuses the removal of an account that a live swarm would still need, now or after a wake.
func (d *Daemon) harnessAccountFree(harness, accountID string) error {
	active := d.cfg.HarnessHost.ActiveAccountID(harness) == accountID
	uses := func(h, account string) bool {
		if quota.NormalizeHarness(h) != quota.NormalizeHarness(harness) {
			return false
		}
		account = hostAccount(account)
		return account == accountID || account == "" && active
	}
	swarms, err := d.store.ListSwarms()
	if err != nil {
		return swarm.HarnessError("the host could not check which swarms use this account")
	}
	for _, sw := range swarms {
		var users []string
		for _, m := range sw.Members {
			if !m.Killed && uses(m.Harness, m.AccountID) {
				users = append(users, m.Name)
			}
		}
		if h, account := d.hostSessions.account(sw.SwarmID); h != "" && uses(h, account) {
			users = append(users, "the host session")
		}
		if len(users) > 0 {
			return swarm.HarnessError(fmt.Sprintf("swarm %q still uses this account (%s); conclude the swarm or retire them first",
				sw.Title, strings.Join(users, ", ")))
		}
	}
	return nil
}
