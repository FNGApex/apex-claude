package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"apex/internal/lease"
)

func TestLeaseDurationFlags(t *testing.T) {
	cases := []struct {
		in      string
		seconds int
		wait    time.Duration
	}{
		{"0", 0, 0},
		{"30", 30, 30 * time.Second},
		{"1800", 1800, 30 * time.Minute},
		{"0x1E", 30, 30 * time.Second},
		{"30m", 1800, 30 * time.Minute},
		{"1h", 3600, time.Hour},
		{"90s", 90, 90 * time.Second},
		{"2m30s", 150, 150 * time.Second},
		{"500ms", 1, 500 * time.Millisecond},
		{"1500ms", 2, 1500 * time.Millisecond},
		{"1ns", 1, time.Nanosecond},
	}
	for _, c := range cases {
		var sec secondsFlag
		if err := sec.Set(c.in); err != nil || int(sec) != c.seconds {
			t.Errorf("secondsFlag.Set(%q) = %d, %v; want %d", c.in, sec, err, c.seconds)
		}
		var wait waitFlag
		if err := wait.Set(c.in); err != nil || time.Duration(wait) != c.wait {
			t.Errorf("waitFlag.Set(%q) = %s, %v; want %s", c.in, time.Duration(wait), err, c.wait)
		}
	}
	for _, in := range []string{"", "abc", "30x", "1.5", "1d", "-5", "-1s", "-500ms", "9223372036854775807", "99999999999999999999"} {
		var sec secondsFlag
		if err := sec.Set(in); err == nil {
			t.Errorf("secondsFlag.Set(%q) = %d, want error", in, sec)
		}
		var wait waitFlag
		if err := wait.Set(in); err == nil {
			t.Errorf("waitFlag.Set(%q) = %s, want error", in, time.Duration(wait))
		}
	}
}

// isolateLeases points the lease manager at empty temp state so tests never touch the host's real leases.
func isolateLeases(t *testing.T) string {
	t.Helper()
	t.Setenv("APEX_LEASE_DIR", t.TempDir())
	machine := filepath.Join(t.TempDir(), "machine.json")
	// A custom pool has no RAM or VRAM floor, so acquiring it never depends on the host.
	if err := os.WriteFile(machine, []byte(`{"version":1,"pools":{"test":{"max":1}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APEX_MACHINE_CONFIG", machine)
	return t.TempDir()
}

func runLease(dir string, args ...string) (int, string, error) {
	var stdout, stderr bytes.Buffer
	rc, err := leaseCmd(dir, args, &stdout, &stderr)
	return rc, stdout.String(), err
}

func TestLeaseInvalidDurationIsUsageError(t *testing.T) {
	dir := isolateLeases(t)
	for _, args := range [][]string{
		{"acquire", "--pool", "gpu", "--owner", "t", "--ttl", "-5"},
		{"acquire", "--pool", "gpu", "--owner", "t", "--ttl=-1"},
		{"acquire", "--pool", "gpu", "--owner", "t", "--wait", "soon"},
		{"run", "--pool", "gpu", "--owner", "t", "--wait=-1m", "--", "x"},
		{"run", "--pool", "gpu", "--owner", "t", "--max-runtime", "-1", "--", "x"},
		{"set-limit", "--pool", "gpu", "--max", "1", "--max-runtime", "-2"},
		{"set-limit", "--pool", "gpu", "--max", "1", "--max-runtime=-1h"},
	} {
		rc, _, err := runLease(dir, args...)
		if rc != 64 || err == nil {
			t.Errorf("lease %s: rc=%d err=%v, want 64 and an error", strings.Join(args, " "), rc, err)
		}
	}
}

func TestLeaseAcquireTTL(t *testing.T) {
	for in, want := range map[string]float64{"1800": 1800, "30m": 1800, "2m30s": 150, "90s": 90, "500ms": 1} {
		t.Run(in, func(t *testing.T) {
			dir := isolateLeases(t)
			_, out, err := runLease(dir, "acquire", "--pool", "test", "--owner", "t", "--ttl", in,
				"--wait", "1s", "--pid", strconv.Itoa(os.Getpid()), "--json")
			if err != nil {
				t.Fatal(err)
			}
			var l lease.Lease
			if err := json.Unmarshal([]byte(out), &l); err != nil {
				t.Fatal(err)
			}
			if got := l.ExpiresAt - l.AcquiredAt; got < want-0.01 || got > want+0.01 {
				t.Errorf("ttl = %v, want %v", got, want)
			}
		})
	}
}

func TestLeaseSetLimitMaxRuntime(t *testing.T) {
	dir := isolateLeases(t)
	steps := []struct {
		args []string
		want int
	}{
		{nil, 900}, // cpu_heavy default
		{[]string{"--max-runtime", "1h"}, 3600},
		{[]string{"--max-runtime", "-1"}, 3600}, // explicit unset keeps the override
		{nil, 3600},
		{[]string{"--max-runtime", "1800"}, 1800},
		{[]string{"--max-runtime=2m30s"}, 150},
		{[]string{"--max-runtime", "500ms"}, 1},
		{[]string{"--max-runtime", "0"}, 0},
	}
	for _, s := range steps {
		_, out, err := runLease(dir, append([]string{"set-limit", "--pool", "cpu_heavy", "--max", "2", "--json"}, s.args...)...)
		if err != nil {
			t.Fatalf("set-limit %v: %v", s.args, err)
		}
		var got struct {
			Config struct {
				MaxRuntimeSec int `json:"maxRuntimeSec"`
			} `json:"config"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if got.Config.MaxRuntimeSec != s.want {
			t.Errorf("set-limit %v: max_runtime_sec = %d, want %d (%s)", s.args, got.Config.MaxRuntimeSec, s.want, out)
		}
	}
}
