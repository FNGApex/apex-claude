// Package privatefs sets Windows access controls for local application data.
// It cannot revoke already open handles or isolate processes running as the user.
package privatefs

import (
	"crypto/rand"
	"errors"
	"os"
	"strings"
)

// Mode specifies the protection to apply to a tree entry on Windows.
type Mode uint8

const (
	// Private grants full access to the process user, SYSTEM and Administrators.
	Private Mode = iota
	// SkipTree leaves this entry and all descendants untouched.
	SkipTree
	// SandboxRead also grants local CodexSandboxUsers read and execute access
	// if present. Select it for a directory and each permitted descendant.
	// A file without a SandboxRead parent stays private.
	SandboxRead
)

var errProtect = errors.New("privatefs: cannot secure filesystem entry")

func tempName(pattern string) string {
	if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
		return pattern[:i] + rand.Text() + pattern[i+1:]
	}
	return pattern + rand.Text()
}

// Do not include paths or caller-controlled names in errors.
func safeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrNotExist):
		return os.ErrNotExist
	case errors.Is(err, os.ErrPermission):
		return os.ErrPermission
	default:
		return errProtect
	}
}
