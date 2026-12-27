// Package toolbox manages Apex's Central Toolbox store: shared reusable tools and skills discovered across every
// project (with local project overrides winning), per-project version pinning, session sync, and `apex tool promote`.
package toolbox

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"apex/internal/config"
	"apex/internal/exit"
	"apex/internal/globalstore"
	"apex/internal/layout"
	"apex/internal/skills"
	"apex/internal/store"
)

var toolNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// PromoteOptions controls promoting a project-local tool or script into the Central Toolbox.
type PromoteOptions struct {
	SrcPath     string
	Name        string
	Description string
	Tags        []string
	Force       bool
}

// PromoteResult reports what Promote created inside the Central Toolbox.
type PromoteResult struct {
	Name        string `json:"name"`
	DestDir     string `json:"destDir"`
	SkillPath   string `json:"skillPath"`
	Scaffolded  bool   `json:"scaffoldedSkill"`
	CopiedFiles int    `json:"copiedFiles"`
}

// StatusResult summarizes the toolbox path, Git HEAD, project pin, drift, and discovered tools.
type StatusResult struct {
	Dir      string   `json:"dir"`
	Exists   bool     `json:"exists"`
	GitRoot  string   `json:"gitRoot,omitempty"`
	HeadSHA  string   `json:"headSha,omitempty"`
	Pinned   string   `json:"pinned,omitempty"`
	Drifted  bool     `json:"drifted"`
	Tools    []string `json:"tools"`
}

// PinResult reports an updated toolbox version pin in the repo's static config.
type PinResult struct {
	ConfigPath string `json:"configPath"`
	ToolboxDir string `json:"toolboxDir"`
	Pinned     string `json:"pinned"`
}

// SyncResult reports a toolbox pull/sync and whether the repo's pin drifted from the new HEAD.
type SyncResult struct {
	Dir     string `json:"dir"`
	Pulled  bool   `json:"pulled"`
	HeadSHA string `json:"headSha,omitempty"`
	Pinned  string `json:"pinned,omitempty"`
	Drifted bool   `json:"drifted"`
}

// ResolveDir returns the active toolbox directory and optional project version pin for root.
func ResolveDir(root string) (dir string, pin string, err error) {
	if root != "" {
		if cfg, _, lErr := config.Load(root); lErr == nil && cfg != nil && cfg.Toolbox != nil {
			pin = strings.TrimSpace(cfg.Toolbox.Pin)
			if strings.TrimSpace(cfg.Toolbox.Path) != "" {
				dir, err = config.ResolvePath(root, cfg.Toolbox.Path)
				if err != nil {
					return "", "", err
				}
				return dir, pin, nil
			}
		}
	}
	dir, err = globalstore.ToolboxDir()
	if err != nil {
		return "", "", err
	}
	return dir, pin, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg != "" {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(out.String()), nil
}

func gitInfo(dir string) (gitRoot, headSHA string) {
	if _, err := os.Stat(dir); err != nil {
		return "", ""
	}
	gr, err := runGit(dir, "--no-optional-locks", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", ""
	}
	sha, _ := runGit(gr, "--no-optional-locks", "rev-parse", "HEAD")
	return filepath.Clean(gr), sha
}

// List discovers skills specifically inside the active toolbox directory.
func List(root string) ([]*skills.Skill, error) {
	dir, _, err := ResolveDir(root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return []*skills.Skill{}, nil
	}
	all, _ := skills.Discover([]layout.Root{{Path: dir, Source: "toolbox"}})
	if all == nil {
		return []*skills.Skill{}, nil
	}
	return all, nil
}

// Status reports toolbox path, Git HEAD, project pin, drift, and promoted tool names.
func Status(root string) (StatusResult, error) {
	dir, pin, err := ResolveDir(root)
	if err != nil {
		return StatusResult{}, err
	}
	res := StatusResult{
		Dir:    dir,
		Pinned: pin,
		Tools:  []string{},
	}
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		res.Exists = true
	}
	res.GitRoot, res.HeadSHA = gitInfo(dir)
	if pin != "" && res.HeadSHA != "" && !strings.HasPrefix(res.HeadSHA, pin) && res.HeadSHA != pin {
		res.Drifted = true
	}
	list, err := List(root)
	if err == nil {
		for _, sk := range list {
			res.Tools = append(res.Tools, sk.Ref())
		}
		sort.Strings(res.Tools)
	}
	return res, nil
}

// Promote copies a project tool (directory or single script file) into <toolbox>/<name>/ and ensures a searchable
// SKILL.md exists so every repository can discover it automatically via `apex skill search` and MCP `toolbox_search`.
func Promote(root string, opts PromoteOptions) (PromoteResult, error) {
	src := strings.TrimSpace(opts.SrcPath)
	if src == "" {
		return PromoteResult{}, fmt.Errorf("%w: source path is required", exit.Usage)
	}
	if !filepath.IsAbs(src) {
		src = filepath.Join(root, src)
	}
	src = filepath.Clean(src)
	srcInfo, err := os.Lstat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return PromoteResult{}, fmt.Errorf("%w: %s", exit.NotFound, src)
		}
		return PromoteResult{}, err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return PromoteResult{}, fmt.Errorf("%w: refusing to promote symlink %s", exit.Usage, src)
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		base := filepath.Base(src)
		if !srcInfo.IsDir() {
			base = strings.TrimSuffix(base, filepath.Ext(base))
		}
		name = sanitizeToolName(base)
	}
	if !toolNameRe.MatchString(name) {
		return PromoteResult{}, fmt.Errorf("%w: tool name must match %s, got %q", exit.Usage, toolNameRe, name)
	}

	tbDir, _, err := ResolveDir(root)
	if err != nil {
		return PromoteResult{}, err
	}
	if err := os.MkdirAll(tbDir, 0o755); err != nil {
		return PromoteResult{}, err
	}
	destDir := filepath.Join(tbDir, name)
	if _, err := os.Stat(destDir); err == nil {
		if !opts.Force {
			return PromoteResult{}, fmt.Errorf("%w: tool %q already exists in %s (pass --force to overwrite)", exit.Transition, name, tbDir)
		}
		if err := os.RemoveAll(destDir); err != nil {
			return PromoteResult{}, err
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return PromoteResult{}, err
	}

	copied := 0
	var primaryFiles []string
	if srcInfo.IsDir() {
		err = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: refusing symlink inside promoted tool: %s", exit.Usage, p)
			}
			rel, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "__pycache__" {
					return filepath.SkipDir
				}
				return os.MkdirAll(filepath.Join(destDir, rel), 0o755)
			}
			if err := copyFile(p, filepath.Join(destDir, rel)); err != nil {
				return err
			}
			copied++
			primaryFiles = append(primaryFiles, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			_ = os.RemoveAll(destDir)
			return PromoteResult{}, err
		}
	} else {
		dstFile := filepath.Join(destDir, filepath.Base(src))
		if err := copyFile(src, dstFile); err != nil {
			_ = os.RemoveAll(destDir)
			return PromoteResult{}, err
		}
		copied = 1
		primaryFiles = append(primaryFiles, filepath.Base(src))
	}

	skillPath := filepath.Join(destDir, "SKILL.md")
	scaffolded := false
	if _, err := os.Stat(skillPath); os.IsNotExist(err) {
		desc := strings.TrimSpace(opts.Description)
		if desc == "" {
			desc = fmt.Sprintf("Reusable shared tool %q promoted from %s.", name, filepath.Base(root))
		}
		var b strings.Builder
		b.WriteString("---\n")
		fmt.Fprintf(&b, "name: %s\n", name)
		fmt.Fprintf(&b, "description: %q\n", desc)
		b.WriteString("metadata:\n  kind: worker-skill\n  tier: standard\n")
		if len(opts.Tags) > 0 {
			b.WriteString("  tags:\n")
			for _, t := range opts.Tags {
				if t = strings.TrimSpace(t); t != "" {
					fmt.Fprintf(&b, "    - %s\n", t)
				}
			}
		}
		b.WriteString("---\n\n")
		fmt.Fprintf(&b, "# %s\n\n%s\n\n## Files\n\n", name, desc)
		sort.Strings(primaryFiles)
		for _, f := range primaryFiles {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
		if err := store.Write(destDir, "SKILL.md", []byte(b.String()), os.Rename); err != nil {
			return PromoteResult{}, err
		}
		scaffolded = true
	}

	return PromoteResult{
		Name:        name,
		DestDir:     destDir,
		SkillPath:   skillPath,
		Scaffolded:  scaffolded,
		CopiedFiles: copied,
	}, nil
}

// Pin records a Git commit SHA (defaulting to current toolbox HEAD) into the project's .apex/config.json.
func Pin(root, ref string, clear bool) (PinResult, error) {
	tbDir, _, err := ResolveDir(root)
	if err != nil {
		return PinResult{}, err
	}
	cfg, cfgPath, err := config.Load(root)
	if err != nil {
		return PinResult{}, err
	}
	if cfg == nil {
		cfg = &config.Config{Version: config.CurrentVersion}
	}
	if cfg.Toolbox == nil {
		cfg.Toolbox = &config.ToolboxConfig{}
	}
	pinned := ""
	if !clear {
		gitRoot, headSHA := gitInfo(tbDir)
		if gitRoot == "" {
			return PinResult{}, fmt.Errorf("%w: toolbox %s is not a git repository (run `apex state init`)", exit.NotFound, tbDir)
		}
		target := strings.TrimSpace(ref)
		if target == "" || strings.EqualFold(target, "HEAD") {
			pinned = headSHA
		} else {
			sha, err := runGit(gitRoot, "rev-parse", "--verify", target)
			if err != nil {
				return PinResult{}, fmt.Errorf("%w: cannot resolve toolbox ref %q: %v", exit.NotFound, target, err)
			}
			pinned = sha
		}
	}
	cfg.Toolbox.Pin = pinned
	rootFile := cfgPath != "" && filepath.Base(cfgPath) == config.RootRelPath
	savedPath, err := config.Save(root, cfg, rootFile)
	if err != nil {
		return PinResult{}, err
	}
	return PinResult{
		ConfigPath: savedPath,
		ToolboxDir: tbDir,
		Pinned:     pinned,
	}, nil
}

// Sync pulls updates for the toolbox Git repository and reports any drift relative to the project's pin.
func Sync(root string) (SyncResult, error) {
	tbDir, pin, err := ResolveDir(root)
	if err != nil {
		return SyncResult{}, err
	}
	gitRoot, _ := gitInfo(tbDir)
	if gitRoot == "" {
		return SyncResult{}, fmt.Errorf("%w: toolbox %s is not a git repository", exit.NotFound, tbDir)
	}
	pulled := false
	if remote, err := runGit(gitRoot, "remote", "get-url", "origin"); err == nil && remote != "" {
		branch, _ := runGit(gitRoot, "rev-parse", "--abbrev-ref", "HEAD")
		if branch != "" {
			if lsOut, lsErr := runGit(gitRoot, "ls-remote", "--heads", "origin", branch); lsErr == nil && strings.TrimSpace(lsOut) != "" {
				if _, err := runGit(gitRoot, "pull", "--ff-only", "origin", branch); err != nil {
					return SyncResult{}, fmt.Errorf("%w: toolbox sync failed: %v", exit.Conflict, err)
				}
				pulled = true
			}
		}
	}
	_, headSHA := gitInfo(tbDir)
	drifted := pin != "" && headSHA != "" && !strings.HasPrefix(headSHA, pin) && headSHA != pin
	return SyncResult{
		Dir:     tbDir,
		Pulled:  pulled,
		HeadSHA: headSHA,
		Pinned:  pin,
		Drifted: drifted,
	}, nil
}

func sanitizeToolName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
