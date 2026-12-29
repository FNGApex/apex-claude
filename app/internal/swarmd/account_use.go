package swarmd

import (
	"cmp"
	"strings"
	"sync"

	"apex/app/internal/acp"
	"apex/internal/quota"
	"apex/internal/swarm"
)

type launchResolver func(harnessID, accountID string) (acp.AgentConfig, error)

// accountUse knows the accounts that running sessions were started with, so that none is removed under a session. A
// session of the default account keeps that account when another becomes the default.
type accountUse struct {
	host HarnessHost // nil if this daemon does not manage harnesses

	mu       sync.Mutex
	sessions map[accountKey]int
	removing map[accountKey]bool
}

type accountKey struct{ harness, account string }

func newAccountUse(host HarnessHost) *accountUse {
	return &accountUse{host: host, sessions: map[accountKey]int{}, removing: map[accountKey]bool{}}
}

// launch finds the command for a session. The account counts as used until release is called, once.
func (u *accountUse) launch(resolve launchResolver, harness, account string) (cfg acp.AgentConfig, release func(), err error) {
	release = func() {}
	if u != nil && u.host != nil {
		if account, release, err = u.take(harness, hostAccount(account)); err != nil {
			return cfg, release, err
		}
	}
	if cfg, err = resolveLaunchConfig(resolve, harness, account); err != nil {
		release()
		return cfg, func() {}, err
	}
	return cfg, release, nil
}

// take counts a session of an account, or of the default one for "", and returns which account that is. A session of an
// account that does not exist is refused: without the account's directory it would use the logins of the whole machine.
func (u *accountUse) take(harness, account string) (string, func(), error) {
	harness = cmp.Or(quota.NormalizeHarness(harness), harness)
	for {
		id := cmp.Or(account, strings.TrimSpace(u.host.ActiveAccountID(harness)))
		if id == "" {
			return "", func() {}, nil
		}
		key := accountKey{harness, id}
		u.mu.Lock()
		if u.removing[key] {
			u.mu.Unlock()
			return "", func() {}, swarm.HarnessError("the harness account of this session is being removed")
		}
		u.sessions[key]++
		u.mu.Unlock()
		release := func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			if u.sessions[key]--; u.sessions[key] <= 0 {
				delete(u.sessions, key)
			}
		}
		if u.host.HasAccount(harness, id) {
			return id, release, nil
		}
		release()
		if account != "" || strings.TrimSpace(u.host.ActiveAccountID(harness)) == id {
			return "", func() {}, swarm.HarnessError("the harness account of this session does not exist on this host; choose another account")
		}
		// The default was removed just now, and another account took its place.
	}
}

// reserve keeps new sessions away from an account that is about to be removed, until release is called.
func (u *accountUse) reserve(harness, account string) (release func(), err error) {
	key := accountKey{cmp.Or(quota.NormalizeHarness(harness), harness), account}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.sessions[key] > 0 {
		return nil, swarm.HarnessError("a running session still uses this account; conclude its swarm or retire it first")
	}
	if u.removing[key] {
		return nil, swarm.HarnessError("this account is being removed")
	}
	u.removing[key] = true
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		delete(u.removing, key)
	}, nil
}
