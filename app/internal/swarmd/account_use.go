package swarmd

import (
	"cmp"
	"errors"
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
	none := func() {}
	if u == nil || u.host == nil || resolve == nil {
		cfg, err = resolveLaunchConfig(resolve, harness, account)
		return cfg, none, err
	}
	account = hostAccount(account)
	for try := 1; ; try++ {
		id, release, err := u.take(harness, account)
		if err != nil {
			return cfg, none, err
		}
		if id == "" {
			cfg, err = resolveLaunchConfig(resolve, harness, id)
		} else {
			cfg, err = resolve(harness, id) // or nothing: another command would not use the account
		}
		if err == nil {
			return cfg, release, nil
		}
		release()
		if account != "" || !errors.Is(err, acp.ErrAccountUnavailable) || try == 3 {
			return acp.AgentConfig{}, none, err
		}
		// The default account appeared or changed just now.
	}
}

// take counts a session of an account, or of the default one for "", and returns which account that is. A session of an
// account that does not exist is refused: without the account's directory it would use the logins of the whole machine.
func (u *accountUse) take(harness, account string) (string, func(), error) {
	harness = cmp.Or(quota.NormalizeHarness(harness), harness)
	none := func() {}
	for try := 1; ; try++ {
		id, err := u.host.SessionAccount(harness, account)
		if err != nil || id == "" {
			return "", none, err
		}
		key := accountKey{harness, id}
		u.mu.Lock()
		if u.removing[key] {
			u.mu.Unlock()
			return "", none, swarm.HarnessError("the harness account of this session is being removed")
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
		if _, err = u.host.SessionAccount(harness, id); err == nil {
			return id, release, nil
		}
		release()
		if account != "" || try == 3 {
			return "", none, err
		}
		// The default was removed just now, and another account may have taken its place.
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
