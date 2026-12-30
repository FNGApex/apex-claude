package shell

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

func installPathOwner(path string, info os.FileInfo) bool {
	path = filepath.Clean(path)
	return plainInstallObject(info) && checkInstallACLs(path, path)
}

func trustedManagedInstallPath(root, rel string) bool {
	root = filepath.Clean(root)
	rel = filepath.FromSlash(rel)
	if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
		return false
	}
	path := filepath.Join(root, rel)
	if !checkInstallACLs(root, path) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// Restrict tools to system locations even when another directory is private.
func trustedInstallPath(path string) bool {
	// Windows PATH entries often include a trailing separator.
	path = strings.TrimRight(filepath.FromSlash(path), `\`)
	for _, key := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)"} {
		root := os.Getenv(key)
		if !filepath.IsAbs(root) {
			continue
		}
		if key == "SystemRoot" {
			root = filepath.Join(root, "System32")
		}
		rel, err := filepath.Rel(root, path)
		if err == nil && filepath.IsLocal(rel) {
			return checkInstallACLs(filepath.Clean(root), path)
		}
	}
	return false
}

func plainInstallObject(info os.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// Walk from the volume down so a junction cannot redirect a later ACL query.
// Above root, allowing a sibling to be created (common on C:\) is harmless,
// but a grant to delete or replace an existing component is not.
func checkInstallACLs(root, path string) bool {
	if !filepath.IsAbs(path) || len(filepath.VolumeName(path)) != 2 ||
		filepath.Clean(path) != path || !filepath.IsLocal(path[3:]) {
		return false
	}
	dir := path[:3]
	if !installACLTrusted(dir, false) {
		return false
	}
	inside := false
	for part := range strings.SplitSeq(path[3:], `\`) {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
		dir = filepath.Join(dir, part)
		inside = inside || strings.EqualFold(dir, root)
		info, err := os.Lstat(dir)
		if err != nil || !plainInstallObject(info) || !installACLTrusted(dir, inside) {
			return false
		}
	}
	return inside
}

var (
	installAdvapi       = syscall.NewLazyDLL("advapi32.dll")
	installSecurityInfo = installAdvapi.NewProc("GetNamedSecurityInfoW")
	installGetAce       = installAdvapi.NewProc("GetAce")
)

var installUserSID = sync.OnceValue(func() string {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return ""
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return ""
	}
	sid, _ := user.User.Sid.String()
	return sid
})

func trustedInstallSID(sid string) bool {
	switch sid {
	case "S-1-5-18", // SYSTEM
		"S-1-5-32-544", // Administrators
		"S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464": // TrustedInstaller
		return true
	}
	// Shared service identities are trusted only when running as that account.
	return sid != "" && sid == installUserSID()
}

// Win32 ACL and ACCESS_ALLOWED_ACE layouts. The descriptor owns the DACL,
// owner and variable-length SIDs until LocalFree.
type installACL struct {
	revision, reserved   byte
	size, count, padding uint16
}

type installACE struct {
	kind, flags    byte
	size           uint16
	mask, sidStart uint32
}

func installACLTrusted(path string, inside bool) bool {
	const (
		fileObject   = 1
		ownerAndDACL = 0x1 | 0x4
	)
	name, err := syscall.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		return false
	}
	var owner *syscall.SID
	var acl *installACL
	var descriptor syscall.Handle
	status, _, _ := installSecurityInfo.Call(uintptr(unsafe.Pointer(name)), fileObject, ownerAndDACL,
		uintptr(unsafe.Pointer(&owner)), 0, uintptr(unsafe.Pointer(&acl)), 0, uintptr(unsafe.Pointer(&descriptor)))
	if status != 0 {
		return false
	}
	defer syscall.LocalFree(descriptor)
	return installACLAllowed(owner, acl, inside)
}

func installACLAllowed(owner *syscall.SID, acl *installACL, inside bool) bool {
	if owner == nil || acl == nil { // A null DACL grants everyone full control.
		return false
	}
	sid, err := owner.String()
	if err != nil || !trustedInstallSID(sid) {
		return false
	}
	for i := uint16(0); i < acl.count; i++ {
		var ace *installACE
		ok, _, _ := installGetAce.Call(uintptr(unsafe.Pointer(acl)), uintptr(i), uintptr(unsafe.Pointer(&ace)))
		if ok == 0 || !ace.trusted(inside) {
			return false
		}
	}
	return true
}

// Conservatively reject any untrusted write grant, even if a separate deny
// might mask it for some tokens. Unknown ACE types fail closed.
func (ace *installACE) trusted(inside bool) bool {
	const (
		allow        = 0
		deny         = 1
		inheritOnly  = 0x8
		writeData    = 0x2
		writeEA      = 0x10
		deleteChild  = 0x40
		deleteAccess = 0x10000
		writeDAC     = 0x40000
		writeOwner   = 0x80000
	)
	if ace.kind == deny || (!inside && ace.flags&inheritOnly != 0) {
		return true
	}
	if ace.kind != allow {
		return false
	}
	mask := uint32(syscall.GENERIC_ALL | syscall.GENERIC_WRITE | writeEA | deleteChild |
		syscall.FILE_WRITE_ATTRIBUTES | deleteAccess | writeDAC | writeOwner)
	if inside {
		mask |= writeData | syscall.FILE_APPEND_DATA
	}
	if ace.mask&mask == 0 {
		return true
	}
	sid, err := (*syscall.SID)(unsafe.Pointer(&ace.sidStart)).String()
	// CREATOR OWNER is replaced with the actual owner's SID on inheritance.
	return err == nil && (trustedInstallSID(sid) || (ace.flags&inheritOnly != 0 && sid == "S-1-3-0"))
}
