package shell

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"apex/internal/privatefs"
)

func priorAccessLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var messages bytes.Buffer
	writer, flags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	log.SetOutput(&messages)
	log.SetFlags(0)
	return &messages
}

func TestPriorAccessStartup(t *testing.T) {
	for _, grant := range []string{"accounts", "grok", "fake-account", "EnV.JsOn", "multiple", "read-only"} {
		t.Run(grant, func(t *testing.T) {
			state := t.TempDir()
			root := filepath.Join(state, "harnesses")
			if err := privatefs.MkdirAll(root); err != nil {
				t.Fatal(err)
			}
			dir := root
			for _, name := range []string{"accounts", "grok", "fake-account"} {
				dir = filepath.Join(dir, name)
				switch {
				case grant == name || grant == "multiple":
					installTestACLDir(t, dir, "0x2")
				case grant == "read-only" && name == "accounts":
					attrs := installTestSecurity(t, "D:P(A;OICI;FA;;;"+installUserSID()+")(A;OICI;FRFX;;;S-1-5-21-1-2-3-1001)")
					ptr, err := syscall.UTF16PtrFromString(dir)
					if err != nil {
						t.Fatal(err)
					}
					if err := syscall.CreateDirectory(ptr, attrs); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			env := filepath.Join(dir, "EnV.JsOn")
			if grant == "EnV.JsOn" || grant == "multiple" {
				createDelegatedFile(t, env)
			}
			if err := os.WriteFile(env, []byte(`{"XAI_API_KEY":"fake-value"}`), 0600); err != nil {
				t.Fatal(err)
			}
			want := priorAccessWarning + "\n"
			if grant == "read-only" {
				want = ""
				if readPrivacyACL(t, env).grants["S-1-5-21-1-2-3-1001"] != 0x1200a9 {
					t.Fatal("missing inherited read and execute grant")
				}
				for _, path := range []string{
					filepath.Join(dir, "auth.json"), filepath.Join(dir, "nested", "env.json"),
					filepath.Join(root, "accounts", "unrelated"), filepath.Join(root, stagingName, "grok", "fake-account", "env.json"),
				} {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					createDelegatedFile(t, path)
				}
			}
			messages := priorAccessLog(t)
			for range 2 {
				NewHarnessManager(state, nil)
				if messages.String() != want {
					t.Fatalf("unexpected startup log %q", messages.String())
				}
				for path := env; path != root; path = filepath.Dir(path) {
					assertPrivacy(t, path, true, false)
				}
				messages.Reset()
				want = ""
			}
		})
	}
}

func TestPriorAccessFailedCheck(t *testing.T) {
	root := filepath.Join(t.TempDir(), "accounts")
	env := oldAccountFile(t, root, "grok/fake-account/env.json")
	messages := priorAccessLog(t)
	err := repairAccountTreeWith(privatefs.NewRepairBudget(t.Context()), root, func(syscall.Handle) bool {
		return trustedAccountHandle(0)
	})
	if err != nil || messages.String() != priorAccessWarning+"\n" {
		t.Fatalf("failed check: repair %v, log %q", err, messages.String())
	}
	assertPrivacy(t, env, true, false)
}

func TestPriorAccessInaccessible(t *testing.T) {
	m, acc := privacyAccount(t, "grok")
	env := oldAccountFile(t, acc.ConfigDir, "env.json")
	sibling := oldAccountFile(t, acc.ConfigDir, "auth.json")
	busy, err := os.OpenFile(env, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	messages := priorAccessLog(t)
	NewHarnessManager(m.stateDir, nil)
	if messages.String() != priorAccessWarning+"\n"+harnessPrivacyWarning+"\n" {
		t.Fatalf("unexpected startup log %q", messages.String())
	}
	assertPrivacy(t, sibling, true, false)
}
