package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogSetSectionAndFixEOL(t *testing.T) {
	l := newLedger(t, "dev")
	it := mustAdd(t, l, "safe edits")

	if err := l.SetSection(it.ID, "goal", "From: user\r\nShip cleanly.\r\n"); err != nil {
		t.Fatalf("SetSection goal: %v", err)
	}
	if err := l.SetSection(it.ID, "approach", "direct"); err != nil {
		t.Fatalf("SetSection approach: %v", err)
	}
	if err := l.Log(it.ID, "step one\r"); err != nil {
		t.Fatalf("Log 1: %v", err)
	}
	if err := l.Log(it.ID, "- step two"); err != nil {
		t.Fatalf("Log 2: %v", err)
	}
	if err := l.SetSection(it.ID, "outcome", "Done."); err != nil {
		t.Fatalf("SetSection outcome: %v", err)
	}

	raw, err := os.ReadFile(l.Path(it.ID))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.ContainsRune(s, '\r') {
		t.Fatalf("ledger file contains CR after Log/SetSection:\n%q", s)
	}
	for _, want := range []string{"## Goal\nFrom: user\nShip cleanly.\n", "## Approach\ndirect\n", "## Log\n- step one\n- step two\n", "## Outcome\nDone.\n"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}

	// Corrupt the item and handoff with CRLF, verify Get fails with ErrCorrupt, then FixEOL repairs both.
	crlf := strings.ReplaceAll(s, "\n", "\r\n")
	if err := os.WriteFile(l.Path(it.ID), []byte(crlf), 0o644); err != nil {
		t.Fatal(err)
	}
	handoffPath := filepath.Join(l.Dir(), "handoff.md")
	if err := os.WriteFile(handoffPath, []byte("---\r\nbranch: main\r\n---\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Get(it.ID); err == nil {
		t.Fatalf("expected Get on CRLF file to fail")
	}

	fixed, err := l.FixEOL()
	if err != nil {
		t.Fatalf("FixEOL: %v", err)
	}
	if len(fixed) != 2 {
		t.Fatalf("FixEOL fixed %v, want 2 files", fixed)
	}
	got, err := l.Get(it.ID)
	if err != nil || got.Title != "safe edits" {
		t.Fatalf("Get after FixEOL = (%+v, %v)", got, err)
	}
	if hb, _ := os.ReadFile(handoffPath); strings.ContainsRune(string(hb), '\r') {
		t.Fatalf("handoff.md still has CR after FixEOL")
	}
}
