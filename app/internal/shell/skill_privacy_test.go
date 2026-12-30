package shell

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func skillFixture(t *testing.T) (string, string) {
	t.Helper()
	home, acc := t.TempDir(), t.TempDir()
	if runtime.GOOS == "darwin" {
		var err error
		acc, err = filepath.EvalSymlinks(acc)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, env := range []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CONFIG_DIR", "GROK_HOME", "VIBE_HOME"} {
		t.Setenv(env, home)
	}
	return filepath.Join(home, "skills"), acc
}

func putSkillFile(t *testing.T, root, name, value string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func wantSkillFile(t *testing.T, path, value string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != value {
		t.Fatalf("%s: unexpected skill data or error %v", filepath.Base(path), err)
	}
}

func noSkillFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected %s: %v", filepath.Base(path), err)
	}
}

func TestAccountGlobalSkillsComplete(t *testing.T) {
	src, acc := skillFixture(t)
	dst := filepath.Join(acc, "skills")
	putSkillFile(t, src, "good/SKILL.md", "first")
	putSkillFile(t, src, "good/scripts/nested", "ok")
	putSkillFile(t, src, "good/"+accountSyncedMarker, "foreign")
	putSkillFile(t, filepath.Dir(src), ".agents/skills/good/SKILL.md", "secondary")
	putSkillFile(t, src, "manual/SKILL.md", "new")
	manual := putSkillFile(t, dst, "manual/SKILL.md", "override")
	for _, want := range []string{"first", "next"} {
		putSkillFile(t, src, "good/SKILL.md", want)
		SyncAccountGlobalSkills("codex", acc)
		wantSkillFile(t, filepath.Join(dst, "good/SKILL.md"), want)
		wantSkillFile(t, filepath.Join(dst, "good/scripts/nested"), "ok")
		wantSkillFile(t, filepath.Join(dst, "good", accountSyncedMarker), "synced by ApexCode\n")
		wantSkillFile(t, manual, "override")
		noSkillFile(t, filepath.Join(dst, "manual", accountSyncedMarker))
	}
}

func TestSkillPrivacyLinkedDestination(t *testing.T) {
	for _, where := range []string{"config", "config/skills", "config/skills/pkg", "config/skills/pkg/scripts", "config/skills/pkg/" + accountSyncedMarker} {
		t.Run(where, func(t *testing.T) {
			src, acc := skillFixture(t)
			putSkillFile(t, src, "pkg/SKILL.md", "replacement")
			putSkillFile(t, src, "pkg/scripts/file", "replacement")
			outside := t.TempDir()
			victim := putSkillFile(t, outside, "file", "untouched")
			putSkillFile(t, outside, accountSyncedMarker, "synced by ApexCode\n")
			link := filepath.Join(acc, where)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := linkDir(outside, link); err != nil {
				t.Fatal(err)
			}
			pkg := filepath.Join(acc, "config/skills/pkg")
			if strings.HasSuffix(where, "scripts") {
				putSkillFile(t, pkg, accountSyncedMarker, "synced by ApexCode\n")
			}
			SyncAccountGlobalSkills("agy", acc)
			wantSkillFile(t, victim, "untouched")
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 2 {
				t.Fatal("changed link target")
			}
			if _, err := os.Lstat(link); err != nil {
				t.Fatal("deleted link")
			}
			if strings.HasPrefix(where, "config/skills/pkg/") {
				noSkillFile(t, filepath.Join(pkg, "SKILL.md"))
			}
		})
	}
}

func TestSkillPrivacyLinkedMarker(t *testing.T) {
	src, acc := skillFixture(t)
	putSkillFile(t, src, "manual/SKILL.md", "new")
	dst := filepath.Join(acc, "skills/manual")
	manual := putSkillFile(t, dst, "SKILL.md", "original")
	outside := putSkillFile(t, t.TempDir(), "outside", "synced by ApexCode\n")
	if err := os.Link(outside, filepath.Join(dst, accountSyncedMarker)); err != nil {
		t.Fatal(err)
	}
	SyncAccountGlobalSkills("codex", acc)
	wantSkillFile(t, manual, "original")
	wantSkillFile(t, outside, "synced by ApexCode\n")
}

func TestSkillPrivacyLinkedFiles(t *testing.T) {
	for _, kind := range []string{"hard", "symbolic"} {
		t.Run(kind, func(t *testing.T) {
			src, acc := skillFixture(t)
			outside := putSkillFile(t, t.TempDir(), "outside", "dummy-outside")
			putSkillFile(t, src, "private-name/SKILL.md", "description")
			link := os.Link
			if kind == "symbolic" {
				link = os.Symlink
			}
			if err := link(outside, filepath.Join(src, "private-name/linked")); err != nil {
				if kind == "symbolic" && runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) { // ERROR_PRIVILEGE_NOT_HELD
					t.Skip("symlink rights unavailable")
				}
				t.Fatal(err)
			}
			var messages bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&messages)
			SyncAccountGlobalSkills("codex", acc)
			dst := filepath.Join(acc, "skills/private-name")
			if runtime.GOOS == "windows" {
				noSkillFile(t, dst)
				if !strings.Contains(messages.String(), "skipped 1 global skill") || strings.Contains(messages.String(), "private-name") || strings.Contains(messages.String(), acc) || strings.Contains(messages.String(), src) || strings.Contains(messages.String(), "dummy-outside") {
					t.Fatal("missing or unsafe log")
				}
			} else {
				wantSkillFile(t, filepath.Join(dst, "linked"), "dummy-outside")
			}
			SyncAccountGlobalSkills("claude", acc)
			wantSkillFile(t, filepath.Join(dst, "linked"), "dummy-outside")
		})
	}
}
