package shell

import (
	"bytes"
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func stateMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Inspect the actual on-disk owner and DACL, including the protected bit.
func stateSecurity(t *testing.T, path string) (owner, dacl string) {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	stateMust(t, err)
	var sid *syscall.SID
	var sd syscall.Handle
	status, _, _ := installSecurityInfo.Call(uintptr(unsafe.Pointer(name)), 1, 5,
		uintptr(unsafe.Pointer(&sid)), 0, 0, 0, uintptr(unsafe.Pointer(&sd)))
	if status != 0 {
		t.Fatal(syscall.Errno(status))
	}
	defer syscall.LocalFree(sd)
	owner, err = sid.String()
	stateMust(t, err)
	var out *uint16
	var count uint32
	convert := installAdvapi.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
	ok, _, err := convert.Call(uintptr(sd), 1, 4, uintptr(unsafe.Pointer(&out)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		t.Fatal(err)
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(out)))
	return owner, syscall.UTF16ToString(unsafe.Slice(out, count))
}

func stateBroadFile(t *testing.T, path string) {
	t.Helper()
	stateMust(t, os.WriteFile(path, []byte("fixture"), 0600))
	name, err := syscall.UTF16PtrFromString(path)
	stateMust(t, err)
	sddl, err := syscall.UTF16PtrFromString("D:P(A;;FA;;;" + installUserSID() + ")(A;;FR;;;WD)")
	stateMust(t, err)
	var sd syscall.Handle
	convert := installAdvapi.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	ok, _, err := convert.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&sd)), 0)
	if ok == 0 {
		t.Fatal(err)
	}
	defer syscall.LocalFree(sd)
	ok, _, err = installAdvapi.NewProc("SetFileSecurityW").Call(uintptr(unsafe.Pointer(name)), 0x80000004, uintptr(sd))
	if ok == 0 {
		t.Fatal(err)
	}
	if _, acl := stateSecurity(t, path); !strings.Contains(acl, ";;;WD)") {
		t.Fatal("fixture missing Everyone grant")
	}
}

func assertStatePrivate(t *testing.T, path string) {
	t.Helper()
	_, acl := stateSecurity(t, path)
	want := "D:P(A;;FA;;;" + installUserSID() + ")(A;;FA;;;SY)(A;;FA;;;BA)"
	if acl != want {
		t.Fatalf("%s: expected protected user/SYSTEM/Administrators grants, got %s", filepath.Base(path), acl)
	}
}

func TestStatePrivacyStartup(t *testing.T) {
	dir := t.TempDir()
	_, rootACL := stateSecurity(t, dir)
	var logs bytes.Buffer
	output, flags := log.Writer(), log.Flags()
	defer log.SetOutput(output)
	defer log.SetFlags(flags)
	log.SetFlags(0)
	log.SetOutput(&logs)
	ProtectStateFiles("")
	ProtectStateFiles(filepath.Join(dir, "missing"))
	ProtectStateFiles(dir)
	owners := make(map[string]string)
	for _, name := range []string{
		"swarm_hosts.json", "swarmd.json", "swarmd.token", "vault.enc", "vault.key.dpapi",
		"vault_mcp.json", "browser_mcp.json", "canary-hooks.json", "mcp_servers.json",
		".swarm-12.tmp", ".swarmd.json-0.tmp", ".swarmd.token-4294967295.tmp",
		".vault-tmp-987", ".state-29.tmp", ".apexcode-skill-10",
	} {
		path := filepath.Join(dir, name)
		stateBroadFile(t, path)
		owners[path], _ = stateSecurity(t, path)
	}
	stateMust(t, os.Mkdir(filepath.Join(dir, "nested"), 0700))
	unrelated := make(map[string]string)
	for _, name := range []string{"nested/.state-1.tmp", "nested/vault.enc", "workspaces.json",
		"vault_audit.jsonl", ".state-not-a-temp.tmp", ".swarm-01.tmp", ".state-4294967296.tmp",
		".apexcode-skill-1.bak", ".swarmd.lock-1.tmp", ".vault-tmp-1.tmp"} {
		path := filepath.Join(dir, name)
		stateBroadFile(t, path)
		_, unrelated[path] = stateSecurity(t, path)
	}
	for range 2 {
		ProtectStateFiles(dir)
	}
	if logs.Len() != 0 {
		t.Fatal("unexpected repair warning")
	}
	for path, before := range owners {
		assertStatePrivate(t, path)
		owner, _ := stateSecurity(t, path)
		data, err := os.ReadFile(path)
		stateMust(t, err)
		if owner != before || string(data) != "fixture" {
			t.Fatal("owner or contents changed")
		}
	}
	unrelated[dir] = rootACL
	for path, before := range unrelated {
		if _, acl := stateSecurity(t, path); acl != before {
			t.Fatal("unrelated ACL changed")
		}
	}
}

func TestStatePrivacyFixedWarningAndContinue(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside")
	stateBroadFile(t, target)
	_, before := stateSecurity(t, target)
	stateMust(t, os.Link(target, filepath.Join(dir, "swarm_hosts.json")))
	stateMust(t, os.Link(target, filepath.Join(dir, ".state-7.tmp")))
	subdir := filepath.Join(dir, "vault.enc")
	stateMust(t, os.Mkdir(subdir, 0700))
	_, subACL := stateSecurity(t, subdir)
	good := filepath.Join(dir, "mcp_servers.json")
	stateBroadFile(t, good)
	var logs bytes.Buffer
	output, flags := log.Writer(), log.Flags()
	defer log.SetOutput(output)
	defer log.SetFlags(flags)
	log.SetFlags(0)
	log.SetOutput(&logs)
	ProtectStateFiles(dir)
	if logs.String() != stateProtectionWarning+"\n" {
		t.Fatal("expected a single fixed warning")
	}
	assertStatePrivate(t, good)
	if _, acl := stateSecurity(t, target); acl != before {
		t.Fatal("changed hard link target")
	}
	if _, acl := stateSecurity(t, subdir); acl != subACL {
		t.Fatal("changed directory")
	}
}

type stateTestListener struct{ net.Listener }

func (stateTestListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234} }

func TestStatePrivacyWriters(t *testing.T) {
	dir := t.TempDir()
	_, before := stateSecurity(t, dir)
	const dummy = "fake-fixture-value"
	h := &CanaryHooks{manifestPath: filepath.Join(dir, CanaryHooksManifestFile), listener: stateTestListener{}, token: dummy}
	for name, write := range map[string]func() error{
		"canary-hooks.json": h.writeManifest,
		"vault_mcp.json":    (&VaultManager{stateDir: dir, extTok: dummy}).persistConfigLocked,
		"browser_mcp.json":  func() error { return (&BrowserManager{stateDir: dir}).persistConfig(BrowserMCPConfig{}, dummy) },
		"mcp_servers.json":  func() error { return (&MCPStore{dir: dir}).persist(1, []GlobalMCPServer{{Name: dummy}}) },
	} {
		path := filepath.Join(dir, name)
		stateBroadFile(t, path)
		for range 2 {
			stateMust(t, write())
			assertStatePrivate(t, path)
			data, err := os.ReadFile(path)
			stateMust(t, err)
			if !json.Valid(data) || !bytes.Contains(data, []byte(dummy)) || !bytes.HasSuffix(data, []byte("\n")) {
				t.Fatal("invalid state JSON")
			}
		}
	}
	if _, acl := stateSecurity(t, dir); acl != before {
		t.Fatal("writer changed root")
	}
	// Ordinary state and skill writers retain the directory defaults.
	normal := filepath.Join(dir, "ui.json")
	skill := filepath.Join(dir, "SKILL.md")
	stateMust(t, writeAtomicJSON(normal, struct{}{}))
	stateMust(t, writeFileAtomic(skill, []byte("ordinary"), 0644))
	control := filepath.Join(dir, "control")
	stateMust(t, os.WriteFile(control, nil, 0600))
	_, expected := stateSecurity(t, control)
	for _, path := range []string{normal, skill} {
		if _, acl := stateSecurity(t, path); acl != expected {
			t.Fatal("ordinary writer changed ACL")
		}
	}
}
