package shell

import (
	"crypto/rand"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"apex/internal/privatefs"
)

const skillTempPrefix = ".apexcode-skill-"

// Serialize replacement and stale-copy sweeps for concurrent session launches.
var skillSyncMu sync.Mutex
var errUnsafeSkill = errors.New("unsafe skill entry")

// Neither startup nor session preparation knows the provenance of a previous
// mirror. Keep it private until sync has built a fresh, complete replacement.
// An ambiguous marker or interrupted stage must also fail closed.
func skillPrivacyPolicy(root string, accounts bool) func(string) privatefs.Mode {
	private := map[string]bool{}
	return func(rel string) privatefs.Mode {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if accounts {
			if len(parts) < 4 || parts[0] != "codex" || parts[2] != "skills" {
				return accountPrivacy(rel)
			}
			parts = parts[:4]
		} else {
			if rel == "." {
				return privatefs.SandboxRead
			}
			parts = parts[:1]
		}
		path := filepath.Join(root, filepath.Join(parts...))
		if _, ok := private[path]; !ok {
			marked, err := skillMarker(path)
			private[path] = marked || err != nil || strings.HasPrefix(filepath.Base(path), skillTempPrefix)
		}
		if private[path] {
			return privatefs.Private
		}
		return privatefs.SandboxRead
	}
}

func syncSkillsFromRoots(sources []string, dest string, strict bool) {
	skillSyncMu.Lock()
	defer skillSyncMu.Unlock()

	seen := map[string]bool{}
	skipped := map[string]bool{}
	var candidates []string
	for _, src := range sources {
		if strings.EqualFold(filepath.Clean(src), filepath.Clean(dest)) {
			continue
		}
		entries, err := skillEntries(src, strict)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Print("apexcode: skipped an unsafe or unreadable global skill root")
			}
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			key := skillKey(name)
			if strings.HasPrefix(name, ".") || seen[key] {
				continue
			}
			if !entry.IsDir() && (!strict || entry.Type()&os.ModeSymlink == 0) {
				continue
			}
			path := filepath.Join(src, name)
			ok, err := hasSkillMarkdown(path, strict)
			if err != nil {
				seen[key], skipped[key] = true, true
				continue
			}
			if ok {
				seen[key] = true
				candidates = append(candidates, path)
			}
		}
	}

	// Sweep by destination too. A vanished source or refused source root may
	// leave a previously published copy even though it yielded no candidates.
	published := map[string]bool{}
	err := withSkillRoot(dest, func() error {
		for _, src := range candidates {
			key := skillKey(filepath.Base(src))
			if err := publishSkill(src, dest, strict); err != nil {
				skipped[key] = true
				continue
			}
			published[key] = true
		}
		if !strict {
			return nil
		}
		entries, err := os.ReadDir(dest)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			key := skillKey(name)
			if !entry.IsDir() || published[key] || strings.HasPrefix(name, ".") {
				continue
			}
			path := filepath.Join(dest, name)
			marked, err := skillMarker(path)
			if err != nil {
				skipped[key] = true
				continue
			}
			if marked {
				skipped[key] = true
				if retireSkill(path) != nil {
					log.Print(harnessPrivacyWarning)
				}
			}
		}
		return nil
	})
	if err != nil {
		for _, src := range candidates {
			skipped[skillKey(filepath.Base(src))] = true
		}
		log.Print("apexcode: unsafe or inaccessible account skill directory")
	}
	if len(skipped) > 0 {
		log.Printf("apexcode: skipped %d global skill(s) due to linked, unsafe or inaccessible entries", len(skipped))
	}
}

func skillKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}

func skillEntries(path string, strict bool) ([]os.DirEntry, error) {
	if !strict {
		return os.ReadDir(path)
	}
	var entries []os.DirEntry
	err := withPlainSkill(path, func(f *os.File) error {
		var err error
		entries, err = f.ReadDir(-1)
		return err
	})
	return entries, err
}

func hasSkillMarkdown(path string, strict bool) (bool, error) {
	md := filepath.Join(path, "SKILL.md")
	if !strict {
		info, err := os.Stat(md)
		return err == nil && info.Mode().IsRegular(), nil
	}
	err := withPlainSkill(md, regularSkillFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// The mirror owns only directories with a real marker, including when a
// user override lacks SKILL.md. Never read a destination file for comparison.
func publishSkill(src, dest string, strict bool) error {
	name := filepath.Base(src)
	path := filepath.Join(dest, name)
	marked := false
	if info, err := os.Lstat(path); err == nil {
		if !info.IsDir() {
			return errUnsafeSkill
		}
		marked, err = skillMarker(path)
		if err != nil || !marked {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	stage, err := os.MkdirTemp(dest, skillTempPrefix)
	if err != nil {
		return err
	}
	defer func() {
		if stage != "" {
			_ = os.RemoveAll(stage)
		}
	}()
	// A staged Windows copy must not inherit sandbox read access while incomplete.
	if err := privatefs.Protect(stage); err != nil {
		return err
	}
	err = withPlainSkill(stage, func(_ *os.File) error {
		root, err := os.OpenRoot(stage)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := copySkill(root, src, ".", strict); err != nil {
			return err
		}
		return writeSkillEntry(root, accountSyncedMarker, strings.NewReader("synced by ApexCode\n"))
	})
	if err != nil {
		return err
	}
	if strict {
		if err := privatefs.ProtectTree(stage, func(string) privatefs.Mode { return privatefs.SandboxRead }); err != nil {
			return err
		}
	}
	if marked {
		if err := retireSkill(path); err != nil {
			return err
		}
	}
	if err := renameSkill(stage, name); err != nil {
		return err
	}
	stage = ""
	return nil
}

func retireSkill(path string) error {
	// Refuse even nested redirects. Revoke the previous Windows exception
	// before moving the tree, including when an open file prevents cleanup.
	if err := checkSkillTree(path); err != nil {
		return err
	}
	leaf := skillTempPrefix + rand.Text()
	if err := renameSkill(path, leaf); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(filepath.Dir(path), leaf))
}

func copySkill(root *os.Root, src, rel string, strict bool) error {
	entries, err := skillEntries(filepath.Join(src, rel), strict)
	if err != nil {
		return err
	}
	found := false
	for _, entry := range entries {
		child := filepath.Join(rel, entry.Name())
		if entry.IsDir() {
			if err := root.Mkdir(child, 0755); err != nil {
				return err
			}
			if err := copySkill(root, src, child, strict); err != nil {
				return err
			}
			continue
		}
		if err := copySkillFile(root, src, child, strict); err != nil {
			return err
		}
		if strings.EqualFold(child, "SKILL.md") {
			found = true
		}
	}
	if rel == "." && !found {
		return errUnsafeSkill
	}
	return nil
}

func copySkillFile(root *os.Root, src, rel string, strict bool) error {
	open := withLinkedSkill
	if strict {
		open = withPlainSkill
	}
	return open(filepath.Join(src, rel), func(f *os.File) error {
		if err := regularSkillFile(f); err != nil {
			return err
		}
		if skillKey(filepath.Base(rel)) == accountSyncedMarker {
			return nil
		}
		return writeSkillEntry(root, rel, f)
	})
}

func regularSkillFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errUnsafeSkill
	}
	return nil
}

func withLinkedSkill(path string, fn func(*os.File) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return fn(f)
}

func writeSkillEntry(root *os.Root, name string, src io.Reader) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	return errors.Join(err, f.Close())
}
