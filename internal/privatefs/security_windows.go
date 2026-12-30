package privatefs

import (
	"bytes"
	"encoding/binary"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	advapi              = syscall.NewLazyDLL("advapi32.dll")
	convertSD           = advapi.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	getSecurity         = advapi.NewProc("GetKernelObjectSecurity")
	ntSetSecurityObject = ntdll.NewProc("NtSetSecurityObject")
)

const (
	ownerInformation         = 0x1
	daclInformation          = 0x4
	daclPresent              = 0x4
	daclProtected            = 0x1000
	protectedDACLInformation = 0x80000000
)

func processSID() (string, error) {
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		return "", errProtect
	}
	var token syscall.Token
	if syscall.OpenProcessToken(process, syscall.TOKEN_QUERY, &token) != nil {
		return "", errProtect
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", errProtect
	}
	sid, err := user.User.Sid.String()
	if err != nil {
		return "", errProtect
	}
	return sid, nil
}

func sandboxSID() (string, error) {
	// Qualify the lookup and check the result to exclude domain namesakes
	// and ordinary user accounts. ERROR_NONE_MAPPED means no local group.
	var buf [syscall.MAX_COMPUTERNAME_LENGTH + 1]uint16
	n := uint32(len(buf))
	if syscall.GetComputerName(&buf[0], &n) != nil {
		return "", errProtect
	}
	host := syscall.UTF16ToString(buf[:])
	sid, domain, kind, err := syscall.LookupSID("", host+"\\CodexSandboxUsers")
	if err == syscall.Errno(1332) {
		return "", nil
	}
	if err != nil || kind != syscall.SidTypeAlias || !strings.EqualFold(domain, host) {
		return "", errProtect
	}
	s, err := sid.String()
	if err != nil {
		return "", errProtect
	}
	return s, nil
}

// Cache the self-relative descriptors only for the duration of one walk.
type permissions struct {
	budget      *RetryBudget
	user        string
	sandbox     func() (string, error)
	descriptors [2][2]descriptor // indexed by private/read and file/directory
}

func newPermissions() (*permissions, error) {
	return (*RetryBudget)(nil).newPermissions()
}

func (b *RetryBudget) newPermissions() (*permissions, error) {
	if err := b.err(); err != nil {
		return nil, err
	}
	user, err := processSID()
	if err != nil {
		return nil, err
	}
	return &permissions{budget: b, user: user, sandbox: sync.OnceValues(sandboxSID)}, nil
}

func (p *permissions) descriptor(dir, read bool) (descriptor, error) {
	var i, j int
	flags := ""
	if dir {
		j = 1
		flags = "OICI"
	}
	if read {
		i = 1
	}
	if d := p.descriptors[i][j]; d != nil {
		return d, nil
	}
	sddl := "D:P"
	for _, sid := range []string{p.user, "SY", "BA"} {
		sddl += "(A;" + flags + ";FA;;;" + sid + ")"
	}
	if read {
		sid, err := p.sandbox()
		if err != nil {
			return nil, err
		}
		if sid != "" {
			sddl += "(A;" + flags + ";FRFX;;;" + sid + ")"
		}
	}
	d, err := parseDescriptor(sddl)
	if err == nil {
		p.descriptors[i][j] = d
	}
	return d, err
}

type descriptor []byte

func parseDescriptor(sddl string) (descriptor, error) {
	s, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return nil, errProtect
	}
	var ptr *byte
	var size uint32
	ok, _, _ := convertSD.Call(uintptr(unsafe.Pointer(s)), 1, uintptr(unsafe.Pointer(&ptr)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return nil, errProtect
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(ptr)))
	return bytes.Clone(unsafe.Slice(ptr, size)), nil
}

// Read the ACL in a self-relative SECURITY_DESCRIPTOR. The DACL offset
// follows the revision, control, owner, group and SACL fields.
func (d descriptor) acl() []byte {
	if len(d) < 20 || binary.LittleEndian.Uint16(d[2:])&daclPresent == 0 {
		return nil
	}
	offset := binary.LittleEndian.Uint32(d[16:])
	if offset < 20 || offset > uint32(len(d)-8) {
		return nil
	}
	size := binary.LittleEndian.Uint16(d[offset+2:])
	if size < 8 || int(size) > len(d)-int(offset) {
		return nil
	}
	return d[offset : offset+uint32(size)]
}

func queryDescriptor(h syscall.Handle) (descriptor, error) {
	var size uint32
	getSecurity.Call(uintptr(h), ownerInformation|daclInformation, 0, 0, uintptr(unsafe.Pointer(&size)))
	if size < 20 || size > 1<<17 {
		return nil, errProtect
	}
	d := make(descriptor, size)
	ok, _, _ := getSecurity.Call(uintptr(h), ownerInformation|daclInformation, uintptr(unsafe.Pointer(&d[0])), uintptr(size), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		return nil, errProtect
	}
	return d, nil
}

// Owners can change their own DACL. Report unexpected ownership even
// after removing broad grants. Never change the owner during repair.
func (d descriptor) trustedOwner(user string) bool {
	if len(d) < 20 {
		return false
	}
	offset := binary.LittleEndian.Uint32(d[4:])
	if offset < 20 || offset > uint32(len(d)-8) {
		return false
	}
	sid := d[offset:]
	if 8+4*int(sid[1]) > len(sid) {
		return false
	}
	owner, err := (*syscall.SID)(unsafe.Pointer(&sid[0])).String()
	return err == nil && (owner == user || owner == "S-1-5-18" || owner == "S-1-5-32-544")
}

func (d descriptor) verify(h syscall.Handle, user string) error {
	got, err := queryDescriptor(h)
	if err != nil || !got.trustedOwner(user) || binary.LittleEndian.Uint16(got[2:])&daclProtected == 0 ||
		d.acl() == nil || !bytes.Equal(got.acl(), d.acl()) {
		return errProtect
	}
	return nil
}

func (d descriptor) apply(h syscall.Handle, user string) error {
	// SetSecurityInfo can propagate changes into children, including trees
	// owned by other components. Set only this object's DACL in one call.
	status, _, _ := ntSetSecurityObject.Call(uintptr(h), daclInformation|protectedDACLInformation, uintptr(unsafe.Pointer(&d[0])))
	if status != 0 {
		return errProtect
	}
	return d.verify(h, user)
}
