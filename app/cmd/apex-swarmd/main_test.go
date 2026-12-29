package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
