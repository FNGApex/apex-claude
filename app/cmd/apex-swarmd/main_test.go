package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/shell"
	"apex/internal/swarm"
)

func TestListenerAndPairingOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "swarmd.token")
	local, err := parseOptions(nil, dir)
	if err != nil || local.cfg.ListenAddr != "127.0.0.1:0" || local.cfg.AllowPublic ||
		local.cfg.DefaultAutoSleep != 0 || local.cfg.Token != "" || local.printPairing {
		t.Fatalf("unexpected local defaults (err=%v)", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local startup touched LAN token: %v", err)
	}
	lan, err := parseOptions([]string{"--lan"}, dir)
	if err != nil || lan.cfg.ListenAddr != "0.0.0.0:48910" || lan.cfg.NetworkMode != "lan" {
		t.Fatalf("LAN defaults: %v", err)
	}
	if b, err := hex.DecodeString(lan.cfg.Token); err != nil || len(b) != 32 {
		t.Fatal("expected a random 256-bit LAN token")
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("LAN token permissions: %v, %v", info, err)
	}
	next, err := parseOptions([]string{"--lan", "--port=54321", "--auto-sleep=30m",
		"--allow-public", "--print-pairing", "--advertise-url=https://example.org/host/"}, dir)
	if err != nil || next.cfg.ListenAddr != "0.0.0.0:54321" || next.cfg.Token != lan.cfg.Token ||
		next.cfg.DefaultAutoSleep != 30*time.Minute || !next.cfg.AllowPublic ||
		!next.printPairing || next.cfg.AdvertiseURL != "https://example.org/host" {
		t.Fatalf("LAN restart: %v", err)
	}
	override, err := parseOptions([]string{"--lan", "--port=54321", "--listen=127.0.0.1:0"}, dir)
	if err != nil || override.cfg.ListenAddr != "127.0.0.1:0" {
		t.Fatalf("explicit --listen lost: %v", err)
	}
}

func TestTokenOverridesAndInvalidOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "custom")
	if err := os.WriteFile(path, []byte("custom-token\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"--token=custom-token", "--token-file=" + path} {
		opts, err := parseOptions([]string{"--lan", arg}, dir)
		if err != nil || opts.cfg.Token != "custom-token" {
			t.Fatalf("explicit token: %v", err)
		}
	}
	for _, args := range [][]string{
		{"--token=secret", "--token-file=" + path}, {"--token="}, {"--token=a b"},
		{"--token-file=" + path + ".missing"}, {"--lan", "--port=65536"},
		{"--auto-sleep=-1m"}, {"--lan", "--advertise-url=http://user:secret@example.org"},
	} {
		if _, err := parseOptions(args, dir); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected sanitized option error, got %v", err)
		}
	}
	auto := filepath.Join(dir, "swarmd.token")
	if _, err := os.Stat(auto); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected LAN token: %v", err)
	}
	if err := os.WriteFile(auto, []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseOptions([]string{"--lan"}, dir); err == nil {
		t.Fatal("accepted malformed stored token")
	}
}

func TestPairingAndHarnessFields(t *testing.T) {
	var buf bytes.Buffer
	info := swarm.DaemonInfo{URL: "http://localhost", AdvertiseURL: "https://example.org", Token: "pair"}
	if err := writePairing(&buf, info); err != nil {
		t.Fatal(err)
	}
	var pair map[string]string
	if err := json.Unmarshal(buf.Bytes(), &pair); err != nil || len(pair) != 2 ||
		pair["url"] != info.AdvertiseURL || pair["token"] != info.Token {
		t.Fatalf("unexpected pairing output: %v", err)
	}
	list := installedHarnesses([]shell.ManagedHarnessStatus{
		{ID: "missing"},
		{ID: "managed", Installed: true, BinPath: "private", Accounts: []shell.HarnessAccount{
			{ID: "active", ConfigDir: "private", AuthDetail: "private"},
		}},
	})
	raw, err := json.Marshal(list)
	if err != nil || len(list) != 1 || list[0]["id"] != "managed" || bytes.Contains(raw, []byte("private")) {
		t.Fatalf("unexpected harness exposure: %v", err)
	}
}

// fakeDaemon stands in for *swarmd.Daemon, so that serve is tested without listening.
type fakeDaemon struct {
	info             swarm.DaemonInfo
	startErr         error
	closeErr         error
	onClose          func()
	started, stopped bool
}

func (d *fakeDaemon) Start(context.Context) error {
	d.started = d.startErr == nil
	return d.startErr
}

func (d *fakeDaemon) Info() swarm.DaemonInfo { return d.info }

func (d *fakeDaemon) Close() error {
	d.stopped = true
	if d.onClose != nil {
		d.onClose()
	}
	return d.closeErr
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func stoppedContext(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

func TestServeWithdrawsDaemonInfoBeforeClose(t *testing.T) {
	info := swarm.DaemonInfo{URL: "http://127.0.0.1:1", PID: 41, Token: "mine"}
	successor := swarm.DaemonInfo{URL: "http://127.0.0.1:2", PID: 42, Token: "theirs"}
	for name, closeErr := range map[string]error{"clean": nil, "failing close": errors.New("close failed")} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			d := &fakeDaemon{info: info, closeErr: closeErr}
			// A slow Close must not delay this, so the file is already gone when Close begins.
			d.onClose = func() {
				if _, err := os.Stat(swarm.DaemonInfoPath(dir)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("swarmd.json present during Close: %v", err)
				}
			}
			advertised := false
			err := serve(stoppedContext(t), d, dir, writerFunc(func(p []byte) (int, error) {
				got, err := swarm.ReadDaemonInfo(dir)
				advertised = err == nil && got.Token == info.Token && bytes.Contains(p, []byte(info.Token))
				return len(p), nil
			}))
			if !errors.Is(err, closeErr) || !advertised || !d.stopped {
				t.Fatalf("serve = %v, advertised %v, stopped %v", err, advertised, d.stopped)
			}
		})
	}

	t.Run("another daemon's file", func(t *testing.T) {
		dir := t.TempDir()
		err := serve(stoppedContext(t), &fakeDaemon{info: info}, dir, writerFunc(func(p []byte) (int, error) {
			return len(p), swarm.WriteDaemonInfo(dir, successor)
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := swarm.ReadDaemonInfo(dir); err != nil || got.Token != successor.Token {
			t.Fatalf("successor's swarmd.json: %+v, %v", got, err)
		}
	})
}

func TestServeRefusedStartLeavesStateAlone(t *testing.T) {
	dir := t.TempDir()
	owner, err := parseOptions([]string{"--lan"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := swarm.WriteDaemonInfo(dir, swarm.DaemonInfo{URL: "http://127.0.0.1:1", PID: 41, Token: owner.cfg.Token}); err != nil {
		t.Fatal(err)
	}
	read := func() (files string) {
		t.Helper()
		for _, name := range []string{"swarmd.json", "swarmd.token"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			files += string(data)
		}
		return files
	}
	before := read()

	second, err := parseOptions([]string{"--lan"}, dir)
	if err != nil || second.cfg.Token != owner.cfg.Token {
		t.Fatalf("second start read another token: %v", err)
	}
	owned := errors.New("state directory is in use")
	d := &fakeDaemon{startErr: owned}
	err = serve(stoppedContext(t), d, dir, writerFunc(func(p []byte) (int, error) {
		t.Error("printed a pairing secret without starting")
		return len(p), nil
	}))
	if !errors.Is(err, owned) || !strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), owner.cfg.Token) {
		t.Fatalf("serve = %v", err)
	}
	if read() != before {
		t.Fatal("a refused start changed swarmd.json or swarmd.token")
	}
}

func TestLANTokenIsSharedByConcurrentStarts(t *testing.T) {
	for name, seed := range map[string]bool{"no file": false, "empty file from a crash": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "swarmd.token")
			if seed {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			var tokens [8]string
			start := make(chan struct{})
			for i := range tokens {
				wg.Go(func() {
					<-start
					var err error
					if tokens[i], err = lanToken(dir); err != nil {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, token := range tokens {
				if token == "" || string(data) != token+"\n" {
					t.Fatalf("tokens differ from the stored one: %q, stored %q", tokens, data)
				}
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("temporary files left behind: %v, %v", entries, err)
			}
		})
	}
}

func TestLANTokenRejectsDamagedFiles(t *testing.T) {
	for _, content := range []string{"truncated", "\n", "\x00\x00\x00", strings.Repeat("ab", 31)} {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarmd.token")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lanToken(dir); err == nil {
			t.Errorf("accepted %q", content)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Errorf("replaced %q with %q, %v", content, data, err)
		}
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "swarmd.token"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := lanToken(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("directory as token file: %v", err)
	}
}
