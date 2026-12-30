package shell

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"apex/internal/swarm"
)

const legacyHosts = `{"version":1,"hosts":[{"id":"old","name":"Legacy","url":"https://example.invalid","token":"private-fixture","mode":"lan"}]}`

func TestSwarmHostPrivacyRegistry(t *testing.T) {
	dir := t.TempDir()
	_, parent := stateSecurity(t, dir)
	path := filepath.Join(dir, swarmHostsFile)
	s := &SwarmService{stateDir: dir}
	for _, fixture := range []string{"new", "legacy", "replace"} {
		if fixture == "legacy" {
			stateMust(t, os.Remove(path))
			stateBroadFile(t, path)
			stateMust(t, os.WriteFile(path, []byte(legacyHosts), 0600))
			ProtectStateFiles(dir)
			assertStatePrivate(t, path)
		}
		stateMust(t, s.updateSwarmHosts(func(doc *swarmHostsDocument) bool {
			if fixture == "new" {
				doc.Hosts = []storedSwarmHost{{ID: "old", URL: "https://example.invalid", Token: "private-fixture"}}
			}
			if len(doc.Hosts) != 1 || doc.Hosts[0].Token != "private-fixture" || !doc.Fleet.PreferLinux {
				t.Fatal("lost pairing or default preferences")
			}
			doc.Hosts[0].Name = fixture
			return true
		}))
		assertStatePrivate(t, path)
		data, err := os.ReadFile(path)
		stateMust(t, err)
		var old struct {
			Version int
			Hosts   []struct{ Name, Token string }
		}
		if json.Unmarshal(data, &old) != nil || old.Version != 1 || len(old.Hosts) != 1 || old.Hosts[0].Name != fixture ||
			old.Hosts[0].Token != "private-fixture" || data[len(data)-1] != '\n' {
			t.Fatal("legacy reader lost pairing")
		}
		if _, acl := stateSecurity(t, dir); acl != parent {
			t.Fatal("registry write changed state root")
		}
	}
}

func TestSwarmHostPrivacyReadFailures(t *testing.T) {
	for _, mode := range []string{"busy", "hardlink", "unreadable", "junction", "symlink", "null", "{}", `{"version":2}`, `{"version":1,"hosts":[{"token":"private-fixture"}]}`, `{"version":1,`} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, swarmHostsFile)
			target, contents := path, legacyHosts
			release := func() {}
			switch mode {
			case "busy", "unreadable":
				stateMust(t, os.WriteFile(path, []byte(contents), 0600))
				var share uint32
				if mode == "busy" {
					share = syscall.FILE_SHARE_READ
				}
				release = holdStateFile(t, path, share)
			case "symlink", "junction", "hardlink":
				target = filepath.Join(t.TempDir(), "fixture")
				stateMust(t, os.WriteFile(target, []byte(contents), 0600))
				switch mode {
				case "hardlink":
					stateMust(t, os.Link(target, path))
				case "junction":
					stateMust(t, linkDir(filepath.Dir(target), path))
				case "symlink":
					if err := os.Symlink(target, path); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
						t.Skip("symlink privilege unavailable")
					} else {
						stateMust(t, err)
					}
				}
			default:
				contents = mode
				stateMust(t, os.WriteFile(path, []byte(contents), 0600))
			}
			ProtectStateFiles(dir)
			doc, err := readSwarmHosts(dir)
			if mode == "busy" || mode == "hardlink" {
				stateMust(t, err)
				if len(doc.Hosts) != 1 || doc.Hosts[0].Token != "private-fixture" {
					t.Fatal("lost readable registry")
				}
			} else {
				if err == nil || len(doc.Hosts) != 0 || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private-fixture") {
					t.Fatal("accepted unsafe registry or leaked contents")
				}
				s := &SwarmService{stateDir: dir}
				err = s.updateSwarmHosts(func(*swarmHostsDocument) bool {
					t.Fatal("attempted update of unreadable state")
					return true
				})
				if err == nil || errors.Is(err, os.ErrNotExist) {
					t.Fatal("treated registry as missing")
				}
			}
			release()
			if data, err := os.ReadFile(target); err != nil || string(data) != contents {
				t.Fatal("registry changed")
			}
		})
	}
}

func TestSwarmHostPrivacyNoLocalWrite(t *testing.T) {
	for _, mode := range []string{"malformed", "unreadable", "junction"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := &SwarmService{stateDir: dir, locks: newSwarmLockKeeper(), sseCtx: t.Context()}
			st := swarm.NewStore(dir)
			meta, err := st.CreateSwarm(swarm.CreateSwarmOpts{Title: "fixture"})
			stateMust(t, err)
			id := meta.SwarmID
			seq := enqueueTestHITL(t, st, id)
			before := readLocalState(t, st, id)
			path := swarm.DaemonInfoPath(dir)
			switch mode {
			case "malformed":
				stateMust(t, os.WriteFile(path, []byte("{"), 0600))
			case "unreadable":
				stateMust(t, os.WriteFile(path, nil, 0600))
				holdStateFile(t, path, 0)
			case "junction":
				stateMust(t, linkDir(t.TempDir(), path))
			}
			for name, call := range localMutations(s, id, seq) {
				if err := call(); err == nil || !strings.Contains(err.Error(), "swarmd.json") {
					t.Fatalf("%s: expected discovery rejection, got %v", name, err)
				}
			}
			if readLocalState(t, st, id) != before {
				t.Fatal("changed local store")
			}
			msgs, err := s.ListHITL(id, false)
			stateMust(t, err)
			if len(msgs) != 1 {
				t.Fatal("lost offline read")
			}
			if mode == "malformed" {
				stateMust(t, os.Remove(path))
				stateMust(t, s.AckHITL(id, seq))
			}
		})
	}
}
