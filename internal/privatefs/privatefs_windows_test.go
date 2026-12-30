package privatefs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func handle(t *testing.T, path string, access uint32) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	must(t, err)
	h, err := syscall.CreateFile(p, access, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	must(t, err)
	return h
}

func security(t *testing.T, path string) descriptor {
	t.Helper()
	h := handle(t, path, readControl)
	defer syscall.CloseHandle(h)
	d, err := queryDescriptor(h)
	must(t, err)
	return d
}

// Inspect the ACE type, flags, mask and SID independently of the builder.
func checkACL(t *testing.T, path string, dir, protected bool, extra string) {
	t.Helper()
	d := security(t, path)
	if (binary.LittleEndian.Uint16(d[2:])&0x1000 != 0) != protected {
		t.Fatalf("%s: wrong protection bit, control %x", filepath.Base(path), d[2:4])
	}
	user, err := processSID()
	must(t, err)
	const full = 0x1f01ff
	want := map[string]uint32{user: full, "S-1-5-18": full, "S-1-5-32-544": full}
	if extra != "" {
		want[extra] = 0x1200a9
	}
	acl := d.acl()
	if len(acl) < 8 || int(binary.LittleEndian.Uint16(acl[4:])) != len(want) {
		t.Fatalf("%s: wrong ACE count, ACL %x", filepath.Base(path), acl)
	}
	var flags byte
	if dir {
		flags = 3
	}
	data := acl[8:]
	for len(data) != 0 {
		size := binary.LittleEndian.Uint16(data[2:])
		sid, err := (*syscall.SID)(unsafe.Pointer(&data[8])).String()
		must(t, err)
		mask := binary.LittleEndian.Uint32(data[4:])
		// Windows may mark a newly inherited ACE with INHERITED_ACE.
		gotFlags := data[1]
		if !protected {
			gotFlags &^= 0x10
		}
		if data[0] != 0 || gotFlags != flags || mask != want[sid] || mask == 0 {
			t.Fatalf("%s: unexpected ACE %x for %s", filepath.Base(path), data[:size], sid)
		}
		delete(want, sid)
		data = data[size:]
	}
	if len(want) != 0 {
		t.Fatal("missing grants", want)
	}
}

func broad(t *testing.T, path string) {
	t.Helper()
	h := handle(t, path, readControl|writeDAC)
	defer syscall.CloseHandle(h)
	user, err := processSID()
	must(t, err)
	d, err := parseDescriptor("D:P(A;OICI;FA;;;" + user + ")(A;OICI;FRFX;;;WD)")
	must(t, err)
	must(t, d.apply(h, user))
}

func TestMkdirAndTemp(t *testing.T) {
	root := t.TempDir()
	broad(t, root)
	before := security(t, root)
	dir := filepath.Join(root, "parent", "private")
	for range 2 {
		must(t, MkdirAll(dir))
		checkACL(t, dir, true, true, "")
	}
	if !bytes.Equal(before, security(t, root)) {
		t.Fatal("ancestor changed")
	}
	inherited := filepath.Join(dir, "new")
	must(t, os.WriteFile(inherited, nil, 0600))
	checkACL(t, inherited, false, false, "")
	f, err := CreateTemp(root, "temp-*.tmp")
	must(t, err)
	defer f.Close()
	if !strings.HasPrefix(filepath.Base(f.Name()), "temp-") || !strings.HasSuffix(f.Name(), ".tmp") {
		t.Fatal("bad pattern")
	}
	checkACL(t, f.Name(), false, true, "")
	_, err = f.WriteString("dummy")
	must(t, err)
	must(t, f.Close())
	must(t, Protect(f.Name()))
	checkACL(t, f.Name(), false, true, "")
}

func TestConcurrentTempsAndActiveWriter(t *testing.T) {
	dir := t.TempDir()
	first, err := CreateTemp(dir, "first-")
	must(t, err)
	defer first.Close()
	second, err := CreateTemp(dir, "second-")
	must(t, err)
	defer second.Close()
	if first.Name() == second.Name() {
		t.Fatal("duplicate temp")
	}
	_, err = first.WriteString("dummy")
	must(t, err)
	_, err = second.WriteString("dummy")
	must(t, err)
	sibling := filepath.Join(dir, "other")
	must(t, withParent(sibling, false, func(_ syscall.Handle, _ string) error {
		// This also walks the same ancestors while they are held.
		return MkdirAll(sibling)
	}))
	child := filepath.Join(sibling, "file")
	must(t, os.WriteFile(child, nil, 0600))
	refused(t, Protect(first.Name()))
	refused(t, ProtectTree(dir, nil))
	checkACL(t, child, false, true, "")
}

func TestCreatePrivateTemp(t *testing.T) {
	dir := t.TempDir()
	broad(t, dir)
	f, err := CreatePrivateTemp(dir, "test-*")
	must(t, err)
	defer f.Close()
	if filepath.Dir(f.Name()) != dir {
		t.Fatal("wrong directory in file name")
	}
	checkACL(t, dir, true, true, "")
	checkACL(t, f.Name(), false, true, "")
	_, err = f.WriteString("dummy")
	must(t, err)
	must(t, f.Close())
	dst := filepath.Join(dir, "new")
	must(t, os.Rename(f.Name(), dst))
	checkACL(t, dst, false, true, "")
}

func TestProtectTree(t *testing.T) {
	root := t.TempDir()
	broad(t, root)
	skip := filepath.Join(root, ".sandbox")
	must(t, os.Mkdir(skip, 0700))
	child := filepath.Join(skip, "untouched")
	must(t, os.WriteFile(child, nil, 0600))
	beforeDir, beforeFile := security(t, skip), security(t, child)
	auth := filepath.Join(root, "auth.json")
	must(t, os.WriteFile(auth, nil, 0600))
	broad(t, auth)
	beforeAuth := security(t, auth)
	must(t, Protect(root))
	if !bytes.Equal(beforeAuth, security(t, auth)) {
		t.Fatal("Protect propagated")
	}
	for range 2 {
		must(t, ProtectTree(root, func(rel string) Mode {
			if rel == ".sandbox" {
				return SkipTree
			}
			if rel == filepath.Join(".sandbox", "untouched") {
				t.Fatal("entered skipped tree")
			}
			return Private
		}))
		checkACL(t, root, true, true, "")
		checkACL(t, auth, false, true, "")
		if !bytes.Equal(beforeDir, security(t, skip)) || !bytes.Equal(beforeFile, security(t, child)) {
			t.Fatal("skipped DACL changed")
		}
	}
}

func TestFailedUpdateKeepsAccess(t *testing.T) {
	dir := t.TempDir()
	before := security(t, dir)
	p, err := newPermissions()
	must(t, err)
	d, err := p.descriptor(true, false)
	must(t, err)
	h := handle(t, dir, readControl) // deliberately lacks WRITE_DAC
	defer syscall.CloseHandle(h)
	refused(t, d.apply(h, p.user))
	if !bytes.Equal(before, security(t, dir)) {
		t.Fatal("failed update changed permissions")
	}
	must(t, os.WriteFile(filepath.Join(dir, "still-writable"), nil, 0600))
	unexpected, err := parseDescriptor("O:WDD:P(A;;FA;;;SY)")
	must(t, err)
	if unexpected.trustedOwner(p.user) {
		t.Fatal("unexpected owner accepted")
	}
}

func TestInvalidNames(t *testing.T) {
	root := t.TempDir()
	if !errors.Is(Protect(filepath.Join(root, "absent")), os.ErrNotExist) {
		t.Fatal("missing entry not reported")
	}
	for _, name := range []string{"../dummy", "dummy:stream", "dummy.", "dummy\\x", "dummy\x00"} {
		if err := Protect(filepath.Join(root, "private") + string(filepath.Separator) + name); err == nil || strings.Contains(err.Error(), "dummy") {
			t.Fatal("unsafe path or error")
		}
	}
}
