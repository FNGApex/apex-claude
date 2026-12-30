package privatefs

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestSkillPinnedSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	must(t, os.WriteFile(path, []byte("fixture"), 0600))
	alias := filepath.Join(dir, "alias")
	outside := filepath.Join(t.TempDir(), "alias")
	linked := false
	err := WithSkillEntry(path, func(f *os.File) error {
		if os.Link(path, alias) == nil || os.Rename(path, alias) == nil {
			t.Fatal("source directory was not pinned")
		}
		data, err := io.ReadAll(f)
		must(t, err)
		if string(data) != "fixture" {
			t.Fatal("wrong source data")
		}
		linked = os.Link(path, outside) == nil
		return nil
	})
	if linked {
		refused(t, err)
	} else {
		must(t, err)
		must(t, os.Link(path, alias))
	}
	fail := func(*os.File) error { t.Fatal("unsafe entry opened"); return nil }
	refused(t, WithSkillEntry(path, fail))
	link := filepath.Join(t.TempDir(), "redirect")
	junction(t, link, dir)
	must(t, os.WriteFile(filepath.Join(dir, "other"), nil, 0600))
	refused(t, WithSkillEntry(filepath.Join(link, "other"), fail))
	refused(t, WithSkillRoot(link, func() error { t.Fatal("entered a junction"); return nil }))
}

func TestSkillRenameNeedsMarker(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	const marker = ".apexcode-synced"
	must(t, os.Mkdir(src, 0700))
	refused(t, RenameSkill(src, "dst", marker))
	outside := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(outside, nil, 0600))
	mark := filepath.Join(src, marker)
	must(t, os.Link(outside, mark))
	refused(t, RenameSkill(src, "dst", marker))
	must(t, os.Remove(mark))
	must(t, os.WriteFile(mark, nil, 0600))
	must(t, os.Mkdir(dst, 0700))
	refused(t, RenameSkill(src, "dst", marker))
	must(t, os.Remove(dst))
	must(t, RenameSkill(src, "dst", marker))
	if _, err := os.Stat(filepath.Join(dst, marker)); err != nil {
		t.Fatal(err)
	}
}
