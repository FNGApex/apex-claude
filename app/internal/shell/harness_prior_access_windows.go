package shell

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"apex/internal/privatefs"
)

const priorAccessWarning = "apexcode: other accounts on this PC may have been able to change saved harness settings. Check your settings. If anything looks wrong, re-enter your API key or sign in again."

var installHandleSecurityInfo = installAdvapi.NewProc("GetSecurityInfo")

func trustedAccountHandle(h syscall.Handle) bool {
	const (
		fileObject   = 1
		ownerAndDACL = 0x1 | 0x4
	)
	var owner *syscall.SID
	var acl *installACL
	var descriptor syscall.Handle
	status, _, _ := installHandleSecurityInfo.Call(uintptr(h), fileObject, ownerAndDACL,
		uintptr(unsafe.Pointer(&owner)), 0, uintptr(unsafe.Pointer(&acl)), 0, uintptr(unsafe.Pointer(&descriptor)))
	if status != 0 {
		return false
	}
	defer syscall.LocalFree(descriptor)
	return installACLAllowed(owner, acl, true)
}

func repairAccountTree(repairs *privatefs.RetryBudget, path string) error {
	return repairAccountTreeWith(repairs, path, trustedAccountHandle)
}

func repairAccountTreeWith(repairs *privatefs.RetryBudget, path string, trusted func(syscall.Handle) bool) error {
	checked, warn := false, false
	err := repairs.ProtectTreeWithInspection(path, skillPrivacyPolicy(path, true), func(rel string, h syscall.Handle, dir bool) {
		// Match checkHostAccount and accountEnv, including unregistered accounts.
		checked = true
		switch strings.Count(rel, `\`) {
		case 0, 1:
			if h != 0 && !dir {
				return
			}
		case 2:
			if dir || !strings.EqualFold(filepath.Base(rel), "env.json") {
				return
			}
		default:
			return
		}
		if h == 0 || !trusted(h) {
			warn = true
		}
	})
	if warn || !checked && err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Print(priorAccessWarning)
	}
	return err
}
