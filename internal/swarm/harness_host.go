package swarm

import "errors"

// Daemon RPC error codes of the harness.* methods, next to the lock conflict code -32001.
const (
	// RPCHarnessError is a refused or failed harness request. Its message is safe to show.
	RPCHarnessError = -32010
	// RPCHarnessLoginActive means the account already has a sign-in running; the error data is its HarnessLogin.
	RPCHarnessLoginActive = -32011
)

// Daemon events of the harness.* methods. Neither carries credentials, pasted codes or process output.
const (
	EventHarnessLogin   = "harness.login"   // a HarnessLogin
	EventHarnessChanged = "harness.changed" // a HostHarness
)

// HostHarness is one harness of a swarmd host with its accounts.
type HostHarness struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Badge           string               `json:"badge,omitempty"`
	Installed       bool                 `json:"installed"`
	OnPath          bool                 `json:"onPath,omitempty"` // a CLI on PATH is separate from a managed install
	Installing      bool                 `json:"installing,omitempty"`
	InstallError    string               `json:"installError,omitempty"`
	BinPath         string               `json:"binPath,omitempty"`
	Version         string               `json:"version,omitempty"`
	ActiveAccountID string               `json:"activeAccountId,omitempty"`
	LoginSupported  bool                 `json:"loginSupported"`
	LoginNote       string               `json:"loginNote,omitempty"` // why sign-in is not offered
	Accounts        []HostHarnessAccount `json:"accounts"`
}

// HostHarnessAccount is one account of a HostHarness.
type HostHarnessAccount struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Active     bool   `json:"active"`
	AuthStatus string `json:"authStatus"` // "ready" | "auth-needed"
	AuthDetail string `json:"authDetail,omitempty"`
	HasAPIKey  bool   `json:"hasApiKey,omitempty"`
	// Shared means the account is ready only through a login that belongs to the whole machine, not to this account.
	Shared    bool   `json:"shared,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
}

// HostHarnessAccountRemoval is the successful result of harness.account.remove.
// Older daemons return only ok.
type HostHarnessAccountRemoval struct {
	OK                    bool `json:"ok"`
	ProviderLogoutSkipped bool `json:"providerLogoutSkipped,omitempty"`
}

// HostHarnessList is the result of harness.list.
type HostHarnessList struct {
	InstallSupported bool           `json:"installSupported,omitempty"`
	Harnesses        []HostHarness  `json:"harnesses"`
	Logins           []HarnessLogin `json:"logins"` // the latest sign-in of each account
}

// HarnessLoginState is the state of a sign-in.
type HarnessLoginState string

const (
	HarnessLoginStarting  HarnessLoginState = "starting"
	HarnessLoginWaiting   HarnessLoginState = "waiting"   // for the operator; Prompt is set
	HarnessLoginVerifying HarnessLoginState = "verifying" // a code was submitted, or the login command finished
	HarnessLoginSucceeded HarnessLoginState = "succeeded"
	HarnessLoginFailed    HarnessLoginState = "failed"
	HarnessLoginCancelled HarnessLoginState = "cancelled"
	HarnessLoginTimedOut  HarnessLoginState = "timed-out"
)

// Final reports whether the sign-in has ended.
func (s HarnessLoginState) Final() bool {
	switch s {
	case HarnessLoginSucceeded, HarnessLoginFailed, HarnessLoginCancelled, HarnessLoginTimedOut:
		return true
	}
	return false
}

// Kinds of HarnessLoginPrompt.
const (
	HarnessPromptDeviceCode = "device-code" // open URL, then enter or confirm UserCode there
	HarnessPromptPasteCode  = "paste-code"  // open URL, then submit the code it shows
)

// HarnessLoginPrompt is what the operator needs to do in a browser.
type HarnessLoginPrompt struct {
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	UserCode string `json:"userCode,omitempty"`
}

// HarnessLogin is the state of one sign-in on a swarmd host.
type HarnessLogin struct {
	LoginID   string              `json:"loginId"`
	Harness   string              `json:"harness"`
	AccountID string              `json:"accountId"`
	State     HarnessLoginState   `json:"state"`
	Seq       int64               `json:"seq"` // increases with every change of any sign-in on the host
	Prompt    *HarnessLoginPrompt `json:"prompt,omitempty"`
	// AcceptsInput means harness.login.submit is possible now.
	AcceptsInput bool   `json:"acceptsInput"`
	Message      string `json:"message,omitempty"` // a hint or how it ended; fixed text, never process output
	StartedAt    string `json:"startedAt"`
	UpdatedAt    string `json:"updatedAt"`
	ExpiresAt    string `json:"expiresAt,omitempty"`
}

// HarnessError is a refused harness request with a message that is safe to show.
type HarnessError string

func (e HarnessError) Error() string { return string(e) }

// ValidInstallHarness accepts only canonical IDs. An install request cannot select a path or command.
func ValidInstallHarness(harness string) bool {
	switch harness {
	case "agy", "claude", "codex", "grok", "vibe":
		return true
	}
	return false
}

// Install errors cross the pairing boundary as fixed messages, never as installer output.
const (
	HarnessInstallUnknown          HarnessError = "unknown harness"
	HarnessInstallAlreadyInstalled HarnessError = "harness is already installed"
	HarnessInstallClosed           HarnessError = "harness service is closed"
	HarnessInstallFailed           HarnessError = "could not install harness on this host"
	HarnessInstallTimedOut         HarnessError = "harness installation timed out"
	HarnessInstallNeedsNode        HarnessError = "install Node.js and npm on this host and retry"
	HarnessInstallNeedsUV          HarnessError = "install uv on this host and retry"
	HarnessInstallNeedsPython      HarnessError = "check that uv can set up managed Python 3.14 on this host and retry"
	HarnessInstallNeedsCurl        HarnessError = "install curl and bash on this host and retry"
	HarnessInstallNeedsPowerShell  HarnessError = "install PowerShell on this host and retry"
	HarnessInstallPermissions      HarnessError = "check harness data directory permissions on this host and retry"
	HarnessInstallCancelled        HarnessError = "harness installation was cancelled"
	HarnessInstallUnsupported      HarnessError = "update apex-swarmd on this host to install harnesses"
	HarnessInstallUnavailable      HarnessError = "could not confirm the install request; check the host connection and retry"
)

// SafeInstallError keeps only known messages from a host. An empty status means no failure.
func SafeInstallError(message string) string {
	switch HarnessError(message) {
	case "", HarnessInstallUnknown, HarnessInstallAlreadyInstalled, HarnessInstallClosed, HarnessInstallFailed,
		HarnessInstallTimedOut, HarnessInstallNeedsNode, HarnessInstallNeedsUV, HarnessInstallNeedsPython, HarnessInstallNeedsCurl,
		HarnessInstallNeedsPowerShell, HarnessInstallPermissions, HarnessInstallCancelled,
		HarnessInstallUnsupported, HarnessInstallUnavailable:
		return message
	}
	return HarnessInstallFailed.Error()
}

// HarnessLoginActiveError reports the sign-in that already runs for an account.
type HarnessLoginActiveError struct{ Current HarnessLogin }

func (e *HarnessLoginActiveError) Error() string {
	return "a sign-in is already running for this account"
}

// ErrHarnessLoginUnknown means the login id is not the latest sign-in of any account.
var ErrHarnessLoginUnknown error = HarnessError("this sign-in has ended or was replaced; start a new one")

// SafeHarnessMessage returns the message of an error made for display, and fallback for any other error, whose text may
// hold paths or process output.
func SafeHarnessMessage(err error, fallback string) string {
	var safe HarnessError
	if errors.As(err, &safe) {
		return safe.Error()
	}
	return fallback
}
