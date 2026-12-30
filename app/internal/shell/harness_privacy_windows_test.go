package shell

import (
	"bytes"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"apex/internal/privatefs"
)

type privacyACL struct {
	protected bool
	grants    map[string]uint32
}

func readPrivacyACL(t *testing.T, path string) privacyACL {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		t.Fatal(err)
	}
	var acl *installACL
	var descriptor syscall.Handle
	status, _, _ := installSecurityInfo.Call(uintptr(unsafe.Pointer(name)), 1, 4,
		0, 0, uintptr(unsafe.Pointer(&acl)), 0, uintptr(unsafe.Pointer(&descriptor)))
	if status != 0 || acl == nil {
		t.Fatalf("cannot inspect %s DACL (%d)", filepath.Base(path), status)
	}
	defer syscall.LocalFree(descriptor)
	var control uint16
	var revision uint32
	ok, _, _ := installAdvapi.NewProc("GetSecurityDescriptorControl").Call(uintptr(descriptor),
		uintptr(unsafe.Pointer(&control)), uintptr(unsafe.Pointer(&revision)))
	if ok == 0 {
		t.Fatal("cannot inspect protection")
	}
	result := privacyACL{control&0x1000 != 0, map[string]uint32{}}
	for i := uint16(0); i < acl.count; i++ {
		var ace *installACE
		ok, _, _ := installGetAce.Call(uintptr(unsafe.Pointer(acl)), uintptr(i), uintptr(unsafe.Pointer(&ace)))
		if ok == 0 || ace.kind != 0 || result.protected && ace.flags&0x10 != 0 {
			t.Fatal("unexpected ACE")
		}
		sid, err := (*syscall.SID)(unsafe.Pointer(&ace.sidStart)).String()
		if err != nil || result.grants[sid] != 0 {
			t.Fatal("invalid or duplicate SID")
		}
		result.grants[sid] = ace.mask
	}
	return result
}

func assertPrivacy(t *testing.T, path string, protected, tools bool) {
	t.Helper()
	const full = 0x1f01ff
	want := map[string]uint32{installUserSID(): full, "S-1-5-18": full, "S-1-5-32-544": full}
	if tools {
		host, err := os.Hostname()
		if err != nil {
			t.Fatal(err)
		}
		sid, domain, kind, err := syscall.LookupSID("", host+`\CodexSandboxUsers`)
		if err == nil && kind == syscall.SidTypeAlias && strings.EqualFold(host, domain) {
			group, err := sid.String()
			if err != nil {
				t.Fatal(err)
			}
			want[group] = 0x1200a9 // FILE_GENERIC_READ | FILE_GENERIC_EXECUTE
		} else if err != syscall.Errno(1332) {
			t.Fatal("cannot verify the local sandbox group")
		}
	}
	got := readPrivacyACL(t, path)
	if got.protected != protected || !maps.Equal(got.grants, want) {
		t.Errorf("%s: unexpected protected=%v grants=%v", filepath.Base(path), got.protected, got.grants)
	}
}

// Model old explicit permissions that cannot be repaired by inheritance.
func oldAccountFile(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	ptr, err := syscall.UTF16PtrFromString(`\\?\` + path)
	if err != nil {
		t.Fatal(err)
	}
	attrs := installTestSecurity(t, "D:P(A;;FA;;;"+installUserSID()+")(A;;FR;;;S-1-5-21-1-2-3-1001)")
	h, err := syscall.CreateFile(ptr, syscall.GENERIC_WRITE, 0, attrs, syscall.CREATE_NEW, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	_, err = f.WriteString(`{"tokens":{"access_token":"fake"}}`)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHarnessPrivacyStartup(t *testing.T) {
	state := t.TempDir()
	root := filepath.Join(state, "harnesses")
	var private []string
	for _, name := range []string{
		"accounts/codex/old/auth.json", "accounts/codex/old/config.toml", "accounts/codex/old/env.json",
		"accounts/codex/old/tmp/other", "accounts/codex/old/.sandbox-other/data",
		"accounts/claude/old/.credentials.json", "accounts/claude/old/.sandbox/data",
		"accounts/agy/old/antigravity-cli/antigravity-oauth-token",
		"accounts/vibe/old/oidc_tokens.json", "accounts/grok/old/auth.json",
		"accounts/codex/other/skills", "accounts/claude/old/skills/example/SKILL.md",
		"sign-ins/codex-test/auth.json", "sign-in-backups/vibe-old/before-1/oidc_tokens.json",
	} {
		private = append(private, oldAccountFile(t, root, name))
	}
	untouched := map[string]privacyACL{}
	for _, name := range []string{"bin", "accounts/codex/old/.sandbox",
		"accounts/codex/old/.sandbox-bin", "accounts/codex/old/.sandbox-secrets"} {
		dir := filepath.Join(root, name)
		installTestACLDir(t, dir, "FR")
		for _, path := range []string{dir, oldAccountFile(t, dir, "data")} {
			untouched[path] = readPrivacyACL(t, path)
		}
	}
	skill := oldAccountFile(t, root, "accounts/codex/old/skills/example/SKILL.md")
	alias := oldAccountFile(t, root, "accounts/codex/old/tmp/arg0-windows/codex-arg0-x/apply_patch.bat")
	for range 2 {
		NewHarnessManager(state, nil)
		for _, path := range private {
			for p := path; p != root; p = filepath.Dir(p) {
				assertPrivacy(t, p, true, false)
			}
		}
		for path, before := range untouched {
			if after := readPrivacyACL(t, path); before.protected != after.protected || !maps.Equal(before.grants, after.grants) {
				t.Errorf("changed %s", filepath.Base(path))
			}
		}
		assertPrivacy(t, skill, true, true)
		assertPrivacy(t, alias, true, true)
	}
}

func TestHarnessPrivacyFirstWrite(t *testing.T) {
	m, acc := privacyAccount(t, "codex")
	dir := acc.ConfigDir
	for p := dir; p != m.root; p = filepath.Dir(p) {
		assertPrivacy(t, p, true, false)
	}
	staged, err := m.newStagedDir(privatefs.NewRetryBudget(t.Context()), "codex")
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{staged.path(), dir} {
		assertPrivacy(t, parent, true, false)
		path := filepath.Join(parent, "auth.json")
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		assertPrivacy(t, path, false, false)
	}
	for range 2 {
		if err := m.SetAccountAPIKey("codex", acc.ID, "fake"); err != nil {
			t.Fatal(err)
		}
		assertPrivacy(t, filepath.Join(dir, "env.json"), true, false)
	}
	backups, err := m.backupsDir(privatefs.NewRetryBudget(t.Context()), "codex", acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(backups, "auth.json")
	if err := writeCredential(backup, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	for path := backup; path != m.root; path = filepath.Dir(path) {
		assertPrivacy(t, path, true, false)
	}
	config := oldAccountFile(t, dir, "config.toml")
	if ok, err := m.prepareAccountSession("codex", acc.ID, true); err != nil || !ok {
		t.Fatalf("first session: %v", err)
	}
	assertPrivacy(t, config, true, false)
	for _, name := range []string{".", "tmp", "auth.json"} {
		assertPrivacy(t, filepath.Join(dir, name), true, false)
	}
	for _, name := range []string{"skills", "tmp/arg0-windows"} {
		path := filepath.Join(dir, name)
		assertPrivacy(t, path, true, true)
		child := filepath.Join(path, "example")
		if err := os.WriteFile(child, nil, 0600); err != nil {
			t.Fatal(err)
		}
		assertPrivacy(t, child, false, true)
	}
}

func TestHarnessPrivacyWriteCredential(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "account")
	path := filepath.Join(dir, "auth.json")
	next := []byte(`{"tokens":{"access_token":"fake-next"}}`)
	if err := writeCredential(path, next); err != errCredentialProtection {
		t.Fatal("accepted missing parent or returned an unexpected error")
	}
	installTestACLDir(t, dir, "FR")
	oldAccountFile(t, dir, "auth.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the old file readable but deny deletion through the retry window.
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = writeCredential(path, next)
	if closeErr := reader.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != errCredentialProtection {
		t.Fatal("expected a fixed failure while the old file was busy")
	}
	assertPrivacy(t, dir, true, false)
	assertPrivacy(t, path, true, false)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, before) {
		t.Fatal("busy credential changed")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary credential left behind")
	}
	if err := writeCredential(path, next); err != nil {
		t.Fatal(err)
	}
	assertPrivacy(t, path, true, false)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, next) {
		t.Fatal("credential replacement failed")
	}
}

func TestHarnessPrivacyBusyLogin(t *testing.T) {
	m, acc := privacyAccount(t, "codex")
	auth := oldAccountFile(t, acc.ConfigDir, "auth.json")
	busy, err := os.OpenFile(auth, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	m = NewHarnessManager(m.stateDir, nil)
	if ok, err := m.prepareAccountSession("codex", acc.ID, false); err != nil || ok || !savedLogin("codex", acc.ConfigDir) {
		t.Fatal("busy sign-in lost or skill sync allowed")
	}
	if err := m.prepareAccountSignIn("codex", acc.ID); !errors.Is(err, errCredentialProtection) {
		t.Fatal("unsafe sign-in allowed")
	}
	if err := busy.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareAccountSignIn("codex", acc.ID); err != nil {
		t.Fatal(err)
	}
	assertPrivacy(t, auth, true, false)
}

func TestHarnessPrivacyRepairFailure(t *testing.T) {
	m, acc := privacyAccount(t, "codex")
	old := oldAccountFile(t, acc.ConfigDir, "auth.json")
	external := t.TempDir()
	victim := oldAccountFile(t, external, "outside")
	before := readPrivacyACL(t, victim)
	if err := linkDir(external, filepath.Join(acc.ConfigDir, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, filepath.Join(acc.ConfigDir, "env.json")); err != nil {
		t.Fatal(err)
	}
	var messages bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&messages)
	m = NewHarnessManager(m.stateDir, nil)
	if !strings.Contains(messages.String(), harnessPrivacyWarning) || strings.Contains(messages.String(), m.root) || strings.Contains(messages.String(), "fake") {
		t.Fatal("missing or unsafe warning")
	}
	assertPrivacy(t, old, true, false)
	if !savedLogin("codex", acc.ConfigDir) {
		t.Fatal("lost existing sign-in")
	}
	if ok, err := m.prepareAccountSession("codex", acc.ID, true); err != nil || ok {
		t.Fatal("expected existing login without skill sync")
	}
	if err := m.SetAccountAPIKey("codex", acc.ID, "fake-new"); !errors.Is(err, errCredentialProtection) {
		t.Fatal("accepted linked credential")
	}
	if err := prepareCodexTools(acc.ConfigDir); err == nil {
		t.Fatal("accepted linked skills")
	}
	if after := readPrivacyACL(t, victim); !maps.Equal(before.grants, after.grants) || !savedLogin("codex", acc.ConfigDir) {
		t.Fatal("changed an outside ACL or existing login")
	}
}
