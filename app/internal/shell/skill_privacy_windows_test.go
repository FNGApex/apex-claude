package shell

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestSkillPrivacyBeforeGrant(t *testing.T) {
	src, state := skillFixture(t)
	acc := filepath.Join(state, "harnesses/accounts/codex/old")
	dst := filepath.Join(acc, "skills")
	manual := putSkillFile(t, dst, "manual/SKILL.md", "manual")
	outside := t.TempDir()
	victim := putSkillFile(t, outside, "SKILL.md", "dummy")
	for _, name := range []string{"unsafe", "gone", "safe", "redirect", "multi"} {
		putSkillFile(t, dst, name+"/SKILL.md", "stale")
		putSkillFile(t, dst, name+"/"+accountSyncedMarker, "synced by ApexCode\n")
	}
	putSkillFile(t, src, "unsafe/SKILL.md", "first")
	putSkillFile(t, src, "safe/SKILL.md", "clean")
	putSkillFile(t, dst, "safe/obsolete", "stale")
	putSkillFile(t, src, "manual/SKILL.md", "new")
	if err := linkDir(outside, filepath.Join(src, "unsafe/nested")); err != nil {
		t.Fatal(err)
	}
	if err := linkDir(outside, filepath.Join(src, "redirect")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "multi"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, filepath.Join(src, "multi/SKILL.md")); err != nil {
		t.Fatal(err)
	}
	NewHarnessManager(state, nil)
	for range 2 {
		assertPrivacy(t, manual, true, true)
		assertPrivacy(t, filepath.Join(dst, "unsafe/SKILL.md"), true, false)
		if err := prepareCodexTools(acc); err != nil {
			t.Fatal(err)
		}
	}
	SyncAccountGlobalSkills("codex", acc)
	for _, name := range []string{"unsafe", "gone", "redirect", "multi", "safe/obsolete"} {
		noSkillFile(t, filepath.Join(dst, name))
	}
	wantSkillFile(t, manual, "manual")
	wantSkillFile(t, victim, "dummy")
	safe := filepath.Join(dst, "safe/SKILL.md")
	wantSkillFile(t, safe, "clean")
	assertPrivacy(t, safe, true, true)
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 2 {
		t.Fatal("leftover stage or stale mirror")
	}
}

func TestSkillPrivacyCodexLinkedSibling(t *testing.T) {
	src, acc := skillFixture(t)
	dst := filepath.Join(acc, "skills")
	outside := t.TempDir()
	victim := oldAccountFile(t, outside, "SKILL.md")
	putSkillFile(t, outside, accountSyncedMarker, "synced by ApexCode\n")
	before := readPrivacyACL(t, victim)
	putSkillFile(t, src, "bad/SKILL.md", "new")
	putSkillFile(t, src, "good/SKILL.md", "new")
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := linkDir(outside, filepath.Join(dst, "bad")); err != nil {
		t.Fatal(err)
	}
	if err := prepareCodexTools(acc); err != nil {
		t.Fatal(err)
	}
	SyncAccountGlobalSkills("codex", acc)
	wantSkillFile(t, victim, `{"tokens":{"access_token":"fake"}}`)
	after := readPrivacyACL(t, victim)
	if before.protected != after.protected || !maps.Equal(before.grants, after.grants) {
		t.Fatal("changed target DACL")
	}
	wantSkillFile(t, filepath.Join(dst, "good/SKILL.md"), "new")
}
