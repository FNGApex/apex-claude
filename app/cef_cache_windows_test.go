package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"unsafe"

	"apex/app/internal/envexec"
	"apex/app/internal/vault"
	"apex/internal/privatefs"
)

func requirePrivacy(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readPrivacySD(t *testing.T, path string) []byte {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	requirePrivacy(t, err)
	get := syscall.NewLazyDLL("advapi32.dll").NewProc("GetFileSecurityW")
	const daclSecurityInformation = 4
	var size uint32
	get.Call(uintptr(unsafe.Pointer(p)), daclSecurityInformation, 0, 0, uintptr(unsafe.Pointer(&size)))
	if size < 20 {
		t.Fatal("no security descriptor")
	}
	sd := make([]byte, size)
	ok, _, err := get.Call(uintptr(unsafe.Pointer(p)), daclSecurityInformation, uintptr(unsafe.Pointer(&sd[0])), uintptr(size), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		t.Fatal(err)
	}
	return sd
}

// Check the kernel's DACL, including protection, ACE type, flags and mask.
// An exact allowlist also excludes any sandbox group without a name lookup.
func checkPrivateTree(t *testing.T, root string) {
	t.Helper()
	current, err := user.Current()
	requirePrivacy(t, err)
	requirePrivacy(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		requirePrivacy(t, err)
		sd := readPrivacySD(t, path)
		le := binary.LittleEndian
		if le.Uint16(sd[2:])&0x1004 != 0x1004 || le.Uint32(sd[16:]) == 0 {
			t.Fatalf("%s lacks a protected DACL", entry.Name())
		}
		acl := sd[le.Uint32(sd[16:]):]
		want := map[string]bool{current.Uid: true, "S-1-5-18": true, "S-1-5-32-544": true}
		var flags byte
		if entry.IsDir() {
			flags = 3 // OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE
		}
		ace := acl[8:]
		for range le.Uint16(acl[4:]) {
			sid, err := (*syscall.SID)(unsafe.Pointer(&ace[8])).String()
			requirePrivacy(t, err)
			if !want[sid] || ace[0] != 0 || ace[1] != flags || le.Uint32(ace[4:]) != 0x1f01ff {
				t.Fatalf("unexpected access on %s", entry.Name())
			}
			delete(want, sid)
			ace = ace[le.Uint16(ace[2:]):]
		}
		if len(want) != 0 {
			t.Fatalf("missing grants on %s", entry.Name())
		}
		return nil
	}))
}

func TestCachePrivacyWindowsDACL(t *testing.T) {
	state := t.TempDir()
	before := readPrivacySD(t, state)
	root := testCache(t, state)
	profile := prepareCEFProfile(root)
	if profile == "" {
		t.Fatal("no private profile")
	}
	checkPrivateTree(t, root)
	file := filepath.Join(profile, "Cookies")
	requirePrivacy(t, os.WriteFile(file, []byte("dummy"), 0600))
	for range 2 {
		if testCache(t, state) != root {
			t.Fatal("could not reuse cache")
		}
		checkPrivateTree(t, root)
	}
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	requirePrivacy(t, err)
	defer f.Close()
	if testCache(t, state) != root {
		t.Fatal("failed to retain a real cache with a busy file")
	}
	if !bytes.Equal(before, readPrivacySD(t, state)) {
		t.Fatal("changed state root permissions")
	}
}

func TestEnvPrivacyWindowsDACL(t *testing.T) {
	state := t.TempDir()
	before := readPrivacySD(t, state)
	root := filepath.Join(state, "tmp-env")
	legacy := filepath.Join(root, "old", "nested")
	requirePrivacy(t, os.MkdirAll(legacy, 0700))
	requirePrivacy(t, os.WriteFile(filepath.Join(legacy, "pass"), []byte("dummy"), 0600))
	envexec.SweepStaleTempDir(state)
	checkPrivateTree(t, root)
	mc, err := envexec.MaterializeCredential(state, vault.EnvCredentialMaterial{
		Kind: vault.KindSSHKey, PrivateKey: "dummy", Passphrase: "dummy",
	})
	requirePrivacy(t, err)
	defer mc.Cleanup()
	checkPrivateTree(t, root)
	if !bytes.Equal(before, readPrivacySD(t, state)) {
		t.Fatal("changed state root permissions")
	}
}

func makePrivacyJunction(t *testing.T, link, target string) {
	t.Helper()
	requirePrivacy(t, os.Mkdir(link, 0700))
	p, err := syscall.UTF16PtrFromString(link)
	requirePrivacy(t, err)
	h, err := syscall.CreateFile(p, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	requirePrivacy(t, err)
	// Mount point reparse buffer with a substitute name and empty print name.
	name, err := syscall.UTF16FromString("\\??\\" + target)
	requirePrivacy(t, err)
	buf := make([]byte, 16+len(name)*2+2)
	le := binary.LittleEndian
	le.PutUint32(buf, 0xa0000003)
	le.PutUint16(buf[4:], uint16(len(buf)-8))
	le.PutUint16(buf[10:], uint16(len(name)*2-2))
	le.PutUint16(buf[12:], uint16(len(name)*2))
	for i, c := range name {
		le.PutUint16(buf[16+i*2:], c)
	}
	var n uint32
	err = syscall.DeviceIoControl(h, 0x900a4, &buf[0], uint32(len(buf)), nil, 0, &n, nil)
	syscall.CloseHandle(h)
	requirePrivacy(t, err)
}

func TestCachePrivacyJunction(t *testing.T) {
	state, target := t.TempDir(), t.TempDir()
	before := readPrivacySD(t, target)
	root := testCache(t, state)
	if root == "" {
		t.Fatal("missing cache")
	}
	makePrivacyJunction(t, filepath.Join(root, "workspace-profile"), target)
	if testCache(t, state) != filepath.Join(state, "cef-cache-private") || prepareCEFProfile(root) != "" {
		t.Fatal("accepted a linked cache")
	}
	if !bytes.Equal(before, readPrivacySD(t, target)) {
		t.Fatal("changed junction target DACL")
	}
}

func TestEnvPrivacyJunction(t *testing.T) {
	state, target := t.TempDir(), t.TempDir()
	root := filepath.Join(state, "tmp-env")
	makePrivacyJunction(t, root, target)
	name := "apex-env-" + strconv.Itoa(os.Getpid()) + "-nonce"
	requirePrivacy(t, os.Mkdir(filepath.Join(target, name), 0700))
	pass := filepath.Join(target, name, "pass")
	requirePrivacy(t, os.WriteFile(pass, []byte("untouched"), 0600))
	before := readPrivacySD(t, pass)
	envexec.SweepStaleTempDir(state)
	envexec.ZeroAndRemoveAll(filepath.Join(root, name))
	if _, err := envexec.MaterializeCredential(state, vault.EnvCredentialMaterial{Kind: vault.KindPassword, Password: "dummy"}); err == nil {
		t.Fatal("accepted junction")
	}
	data, err := os.ReadFile(pass)
	requirePrivacy(t, err)
	if string(data) != "untouched" || !bytes.Equal(before, readPrivacySD(t, pass)) {
		t.Fatal("changed junction target")
	}
}

func TestCachePrivacyHardLink(t *testing.T) {
	state := t.TempDir()
	root := testCache(t, state)
	if root == "" {
		t.Fatal("missing cache")
	}
	target := filepath.Join(state, "outside")
	requirePrivacy(t, os.WriteFile(target, []byte("untouched"), 0600))
	before := readPrivacySD(t, target)
	requirePrivacy(t, os.Link(target, filepath.Join(root, "Cookies")))
	if testCache(t, state) != root || !bytes.Equal(before, readPrivacySD(t, target)) {
		t.Fatal("redirected the cache for a child file or changed external permissions")
	}
}

func TestCachePrivacyFallbacks(t *testing.T) {
	state, target, temp := t.TempDir(), t.TempDir(), t.TempDir()
	marker := filepath.Join(target, "marker")
	requirePrivacy(t, os.WriteFile(marker, []byte("untouched"), 0600))
	before := readPrivacySD(t, marker)
	primary := filepath.Join(state, "cef-cache")
	makePrivacyJunction(t, primary, target)
	sibling := filepath.Join(state, "cef-cache-private")
	for range 2 {
		if testCache(t, state) != sibling {
			t.Fatal("did not reuse protected sibling")
		}
		checkPrivateTree(t, sibling)
	}
	makePrivacyJunction(t, filepath.Join(sibling, "workspace-profile"), target)
	run, cleanup := prepareWindowsCEFCache(state, temp, privatefs.NewRepairBudget(t.Context()))
	if filepath.Dir(run) != temp {
		t.Fatal("missing temporary cache")
	}
	profile := prepareCEFProfile(run)
	if profile == "" {
		t.Fatal("missing temporary profile")
	}
	checkPrivateTree(t, run)
	requirePrivacy(t, os.WriteFile(filepath.Join(profile, "Cookies"), []byte("dummy"), 0600))
	cleanup()
	if _, err := os.Lstat(run); !os.IsNotExist(err) {
		t.Fatalf("temporary cache retained: %v", err)
	}
	run, cleanup = prepareWindowsCEFCache(state, temp, privatefs.NewRepairBudget(t.Context()))
	if filepath.Dir(run) != temp {
		t.Fatal("missing second temporary cache")
	}
	makePrivacyJunction(t, filepath.Join(run, "redirect"), target)
	cleanup()
	if !cefReparsePoint(filepath.Join(run, "redirect")) {
		t.Fatal("temporary cleanup removed a junction")
	}
	blocked := filepath.Join(temp, "file")
	requirePrivacy(t, os.WriteFile(blocked, nil, 0600))
	empty, cleanup := prepareWindowsCEFCache(state, blocked, privatefs.NewRepairBudget(t.Context()))
	cleanup()
	if empty != "" || prepareCEFProfile(empty) != "" {
		t.Fatal("unverified cache accepted")
	}
	if !cefReparsePoint(primary) || !cefReparsePoint(filepath.Join(sibling, "workspace-profile")) {
		t.Fatal("removed a junction")
	}
	got, err := os.ReadFile(marker)
	requirePrivacy(t, err)
	if string(got) != "untouched" || !bytes.Equal(before, readPrivacySD(t, marker)) {
		t.Fatal("modified junction target")
	}
}

func TestCachePrivacyRedirectedState(t *testing.T) {
	state := t.TempDir()
	link := filepath.Join(t.TempDir(), "state")
	makePrivacyJunction(t, link, state)
	if testCache(t, link) != filepath.Join(state, "cef-cache") {
		t.Fatal("did not preserve redirected state location")
	}
	checkPrivateTree(t, filepath.Join(state, "cef-cache"))
}
