package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"apex/internal/privatefs"
)

func fileDACL(t *testing.T, path string) []byte {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	var size uint32
	buf := make([]byte, 65536)
	get := syscall.NewLazyDLL("advapi32.dll").NewProc("GetFileSecurityW")
	ok, _, err := get.Call(uintptr(unsafe.Pointer(name)), 4, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 {
		t.Fatal(err)
	}
	return buf[:size]
}

func TestLanTokenPrivacyStartup(t *testing.T) {
	dir := t.TempDir()
	control := filepath.Join(dir, "control")
	if err := privatefs.WriteFileAtomic(control, nil); err != nil {
		t.Fatal(err)
	}
	want := fileDACL(t, control)
	root := fileDACL(t, dir)
	other := filepath.Join(dir, "swarm_hosts.json")
	if err := os.WriteFile(other, []byte(`{"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	before := fileDACL(t, other)
	if bytes.Equal(want, before) {
		t.Fatal("fixture already private")
	}
	for _, args := range [][]string{{"--version"}, {"--lan", "--port=-1"}, {"--token=bad token"}, {"--token=bad", "--token-file=file"}, {"--listen=invalid"}} {
		_, err := parseOptions(args, dir)
		if args[0] != "--version" && err == nil {
			t.Fatal("accepted invalid flags")
		}
		if !bytes.Equal(before, fileDACL(t, other)) {
			t.Fatal("repaired state without a valid launch")
		}
	}

	path := filepath.Join(dir, "swarmd.token")
	for _, seed := range []string{"missing", "", strings.Repeat("AB", 32) + "\r\n"} {
		if seed != "missing" {
			if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
				t.Fatal(err)
			}
		}
		opts, err := parseOptions([]string{"--lan"}, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(want, fileDACL(t, path)) || !bytes.Equal(want, fileDACL(t, other)) || !bytes.Equal(root, fileDACL(t, dir)) {
			t.Fatal("unexpected startup DACL")
		}
		data, err := os.ReadFile(path)
		if err != nil || len(opts.cfg.Token) != 64 || strings.TrimSpace(string(data)) != opts.cfg.Token {
			t.Fatal("invalid stored LAN token")
		}
		if seed != "" && seed != "missing" && string(data) != seed {
			t.Fatal("rewrote a legacy pairing token")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLanTokenPrivacyRejectedState(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, mode := range []string{"hardlink", "symlink", "unreadable", "bad discovery"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "swarmd.token")
			target, content := path, token
			switch mode {
			case "hardlink", "symlink":
				target = filepath.Join(t.TempDir(), "target")
			case "bad discovery":
				target, content = filepath.Join(dir, "swarmd.json"), `{"token":"`+token+`",`
			}
			if err := os.WriteFile(target, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			var h syscall.Handle
			switch mode {
			case "symlink":
				if err := os.Symlink(target, path); errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD) {
					t.Skip("symlink privilege unavailable")
				} else if err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(target, path); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				name, err := syscall.UTF16PtrFromString(path)
				if err != nil {
					t.Fatal(err)
				}
				h, err = syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&logs)
			opts, err := parseOptions([]string{"--lan"}, dir)
			if h != 0 {
				syscall.CloseHandle(h)
			}
			if mode == "hardlink" {
				if err != nil || opts.cfg.Token != token || logs.Len() == 0 {
					t.Fatal("repair failure disabled readable pairing token or omitted warning")
				}
			} else if err == nil || errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), token) {
				t.Fatal("expected fixed error for invalid state")
			}
			if strings.Contains(logs.String(), dir) || strings.Contains(logs.String(), token) {
				t.Fatal("sensitive warning")
			}
			if after, err := os.ReadFile(target); err != nil || string(after) != content {
				t.Fatal("changed existing state")
			}
			if mode == "bad discovery" {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("initialized pairing despite invalid discovery")
				}
			}
			if mode == "symlink" {
				if _, err := os.Readlink(path); err != nil {
					t.Fatal("replaced linked token")
				}
			}
		})
	}
}

func TestLanTokenPrivacyRedirectedParent(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "redirect")
	if err := exec.Command("cmd", "/c", "mklink", "/J", link, target).Run(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{link, filepath.Join(link, "missing")} {
		if _, err := lanToken(dir); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatal("initialized token under redirected state")
		}
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatal("created a directory or file through redirected state")
	}
}
