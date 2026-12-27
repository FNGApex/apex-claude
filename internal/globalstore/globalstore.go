// Package globalstore manages Apex's encapsulated machine-wide store: Global Apex Notes (GLOBAL.md, RULES.md),
// offloaded per-project state directories (projects/<name>/), central reusable toolbox (toolbox/), and Git-backed
// sync (normal private remotes or git-remote-gcrypt encrypted remotes).
package globalstore

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"apex/internal/exit"
	"apex/internal/store"
)

const (
	EnvStoreDir      = "APEX_STORE_DIR"
	DefaultNotesFile = "GLOBAL.md"
	DefaultBranch    = "main"
	maxSyncFileBytes = 5 * 1024 * 1024 // 5 MiB safety guard against large binaries/model outputs
	lockTimeout      = 15 * time.Second
)

var safeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

const defaultGitignore = `# Apex global store — never commit transient locks, temp files, or worktree checkouts
*.lock
*.tmp
.tmp-*
workers/
**/workers/
.DS_Store
Thumbs.db
`

const defaultGlobalNotes = `# Global Apex Notes

Machine-wide notes shared across all repositories (loaded at startup alongside repo LIVE.md).
Use ` + "`apex notes append \"...\"`" + ` or ` + "`apex notes set`" + ` to persist durable cross-project facts here.
`

// Dir resolves Apex's encapsulated global store root: $APEX_STORE_DIR if set, else <UserConfigDir>/apex/store.
func Dir() (string, error) {
	if env := strings.TrimSpace(os.Getenv(EnvStoreDir)); env != "" {
		abs, err := filepath.Abs(env)
		if err != nil {
			return "", err
		}
		return filepath.Clean(abs), nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(cfgDir, "apex", "store"), nil
}

// NotesPath returns the path to a global notes file (GLOBAL.md or RULES.md) inside the global store.
func NotesPath(file string) (string, error) {
	root, err := Dir()
	if err != nil {
		return "", err
	}
	name, err := validateNotesFile(file)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name), nil
}

func validateNotesFile(file string) (string, error) {
	file = strings.TrimSpace(file)
	if file == "" {
		return DefaultNotesFile, nil
	}
	switch file {
	case "GLOBAL.md", "RULES.md":
		return file, nil
	default:
		return "", fmt.Errorf("%w: global notes file must be GLOBAL.md or RULES.md, got %q", exit.Usage, file)
	}
}

// ProjectStateDir returns <store>/projects/<project> for offloading a repository's .apex state into the global store.
func ProjectStateDir(project string) (string, error) {
	project = strings.TrimSpace(project)
	if !safeNameRe.MatchString(project) {
		return "", fmt.Errorf("%w: project name must match %s, got %q", exit.Usage, safeNameRe, project)
	}
	root, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", project), nil
}

// ToolboxDir returns <store>/toolbox where shared reusable tools and skills live.
func ToolboxDir() (string, error) {
	root, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "toolbox"), nil
}

// InitResult describes the initialized global store.
type InitResult struct {
	Dir       string `json:"dir"`
	Branch    string `json:"branch"`
	Remote    string `json:"remote,omitempty"`
	NotesPath string `json:"notesPath"`
	Toolbox   string `json:"toolboxDir"`
	Created   bool   `json:"created"`
}

// StatusResult summarizes the global store's Git and project state.
type StatusResult struct {
	Dir         string   `json:"dir"`
	Exists      bool     `json:"exists"`
	GitRepo     bool     `json:"gitRepo"`
	Branch      string   `json:"branch,omitempty"`
	Remote      string   `json:"remote,omitempty"`
	DirtyFiles  []string `json:"dirtyFiles"`
	Ahead       int      `json:"ahead"`
	Behind      int      `json:"behind"`
	Projects    []string `json:"projects"`
	NotesPath   string   `json:"notesPath"`
	ToolboxDir  string   `json:"toolboxDir"`
}

// SyncOptions controls apex state sync behavior.
type SyncOptions struct {
	Message string
	NoPull  bool
	NoPush  bool
}

// SyncResult reports what apex state sync performed.
type SyncResult struct {
	Dir       string `json:"dir"`
	Branch    string `json:"branch"`
	Remote    string `json:"remote,omitempty"`
	Committed bool   `json:"committed"`
	CommitSHA string `json:"commitSha,omitempty"`
	Pulled    bool   `json:"pulled"`
	Pushed    bool   `json:"pushed"`
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg != "" {
			return out.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return out.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(out.String()), nil
}

// Init creates and initializes the Global Apex Store as an LF-clean Git repository.
func Init(remoteURL, branch string) (InitResult, error) {
	root, err := Dir()
	if err != nil {
		return InitResult{}, err
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = DefaultBranch
	}
	remoteURL = strings.TrimSpace(remoteURL)

	lk, err := store.Lock(store.LockPath(root, "globalstore"), lockTimeout)
	if err != nil {
		return InitResult{}, err
	}
	defer lk.Release()

	created := false
	if _, err := os.Stat(filepath.Join(root, ".git")); os.IsNotExist(err) {
		created = true
	}
	for _, sub := range []string{root, filepath.Join(root, "projects"), filepath.Join(root, "toolbox")} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return InitResult{}, err
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".gitignore")); os.IsNotExist(err) {
		if err := store.Write(root, ".gitignore", []byte(defaultGitignore), os.Rename); err != nil {
			return InitResult{}, err
		}
	}
	notesPath := filepath.Join(root, DefaultNotesFile)
	if _, err := os.Stat(notesPath); os.IsNotExist(err) {
		if err := store.Write(root, DefaultNotesFile, []byte(defaultGlobalNotes), os.Rename); err != nil {
			return InitResult{}, err
		}
	}
	if _, err := os.Stat(filepath.Join(root, "projects", ".gitkeep")); os.IsNotExist(err) {
		_ = store.Write(filepath.Join(root, "projects"), ".gitkeep", []byte(""), os.Rename)
	}
	if _, err := os.Stat(filepath.Join(root, "toolbox", ".gitkeep")); os.IsNotExist(err) {
		_ = store.Write(filepath.Join(root, "toolbox"), ".gitkeep", []byte(""), os.Rename)
	}

	if created {
		if _, err := runGit(root, "init", "-q", "-b", branch); err != nil {
			return InitResult{}, err
		}
	}
	_, _ = runGit(root, "config", "core.autocrlf", "false")

	if remoteURL != "" {
		if _, err := runGit(root, "remote", "get-url", "origin"); err == nil {
			if _, err := runGit(root, "remote", "set-url", "origin", remoteURL); err != nil {
				return InitResult{}, err
			}
		} else {
			if _, err := runGit(root, "remote", "add", "origin", remoteURL); err != nil {
				return InitResult{}, err
			}
		}
	}
	// Ensure initial commit exists if repo has no commits yet.
	if _, err := runGit(root, "rev-parse", "--verify", "HEAD"); err != nil {
		if _, err := runGit(root, "add", ".gitignore", DefaultNotesFile, "projects/.gitkeep", "toolbox/.gitkeep"); err != nil {
			return InitResult{}, err
		}
		if _, err := runGit(root, "commit", "-q", "-m", "chore(state): initialize global apex store"); err != nil {
			return InitResult{}, err
		}
	}

	curBranch, _ := runGit(root, "rev-parse", "--abbrev-ref", "HEAD")
	curRemote, _ := runGit(root, "remote", "get-url", "origin")
	return InitResult{
		Dir:       root,
		Branch:    curBranch,
		Remote:    curRemote,
		NotesPath: notesPath,
		Toolbox:   filepath.Join(root, "toolbox"),
		Created:   created,
	}, nil
}

// Status inspects the global store without mutating it.
func Status() (StatusResult, error) {
	root, err := Dir()
	if err != nil {
		return StatusResult{}, err
	}
	res := StatusResult{
		Dir:        root,
		DirtyFiles: []string{},
		Projects:   []string{},
		NotesPath:  filepath.Join(root, DefaultNotesFile),
		ToolboxDir: filepath.Join(root, "toolbox"),
	}
	if fi, err := os.Stat(root); err == nil && fi.IsDir() {
		res.Exists = true
	} else {
		return res, nil
	}
	if entries, err := os.ReadDir(filepath.Join(root, "projects")); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				res.Projects = append(res.Projects, e.Name())
			}
		}
		sort.Strings(res.Projects)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return res, nil
	}
	res.GitRepo = true
	res.Branch, _ = runGit(root, "--no-optional-locks", "rev-parse", "--abbrev-ref", "HEAD")
	res.Remote, _ = runGit(root, "--no-optional-locks", "remote", "get-url", "origin")
	if out, err := runGit(root, "--no-optional-locks", "status", "--porcelain", "-uall"); err == nil && out != "" {
		for _, ln := range strings.Split(out, "\n") {
			if strings.TrimSpace(ln) != "" {
				res.DirtyFiles = append(res.DirtyFiles, strings.TrimSpace(ln))
			}
		}
	}
	if counts, err := runGit(root, "--no-optional-locks", "rev-list", "--left-right", "--count", "HEAD...@{u}"); err == nil {
		fields := strings.Fields(counts)
		if len(fields) == 2 {
			res.Ahead, _ = strconv.Atoi(fields[0])
			res.Behind, _ = strconv.Atoi(fields[1])
		}
	}
	return res, nil
}

// Sync commits local global-store changes, pulls with rebase when a remote is configured (stopping cleanly on conflict),
// and pushes to origin.
func Sync(opts SyncOptions) (SyncResult, error) {
	root, err := Dir()
	if err != nil {
		return SyncResult{}, err
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return SyncResult{}, fmt.Errorf("%w: global store %s is not initialized (run `apex state init`)", exit.NotFound, root)
	}
	lk, err := store.Lock(store.LockPath(root, "globalstore"), lockTimeout)
	if err != nil {
		return SyncResult{}, err
	}
	defer lk.Release()

	// Safety guard: refuse syncing oversized binaries (> 5 MiB) inside the state repo.
	if err := checkOversizedFiles(root); err != nil {
		return SyncResult{}, err
	}

	branch, err := runGit(root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return SyncResult{}, err
	}
	remote, _ := runGit(root, "remote", "get-url", "origin")
	res := SyncResult{
		Dir:    root,
		Branch: branch,
		Remote: remote,
	}

	statusOut, err := runGit(root, "status", "--porcelain", "-uall")
	if err != nil {
		return res, err
	}
	if strings.TrimSpace(statusOut) != "" {
		if _, err := runGit(root, "add", "-A"); err != nil {
			return res, err
		}
		msg := strings.TrimSpace(opts.Message)
		if msg == "" {
			msg = fmt.Sprintf("chore(state): sync %s", time.Now().UTC().Format("2006-01-02T15:04:05Z"))
		}
		if _, err := runGit(root, "commit", "-q", "-m", msg); err != nil {
			return res, err
		}
		res.Committed = true
		res.CommitSHA, _ = runGit(root, "rev-parse", "--short", "HEAD")
	}

	if remote == "" {
		return res, nil
	}

	if !opts.NoPull {
		// Check whether remote branch exists before pulling so initial push to an empty repo succeeds cleanly.
		lsOut, lsErr := runGit(root, "ls-remote", "--heads", "origin", branch)
		if lsErr == nil && strings.TrimSpace(lsOut) != "" {
			if _, err := runGit(root, "pull", "--rebase", "origin", branch); err != nil {
				_, _ = runGit(root, "rebase", "--abort")
				return res, fmt.Errorf("%w: state sync conflict pulling origin/%s (aborted cleanly; resolve manually in %s): %v", exit.Conflict, branch, root, err)
			}
			res.Pulled = true
		}
	}

	if !opts.NoPush {
		if _, err := runGit(root, "push", "-u", "origin", branch); err != nil {
			return res, err
		}
		res.Pushed = true
	}
	if res.CommitSHA == "" {
		res.CommitSHA, _ = runGit(root, "rev-parse", "--short", "HEAD")
	}
	return res, nil
}

func checkOversizedFiles(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "workers" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > maxSyncFileBytes {
			rel, _ := filepath.Rel(root, p)
			return fmt.Errorf("%w: %s is %.1f MiB (limit 5 MiB; keep large media/builds out of apex state)", exit.Transition, rel, float64(info.Size())/(1024*1024))
		}
		return nil
	})
}

// ReadNotes reads the requested Global Apex Notes file (empty string if not yet created).
func ReadNotes(file string) (string, string, error) {
	p, err := NotesPath(file)
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return p, "", nil
	}
	if err != nil {
		return p, "", err
	}
	return p, string(data), nil
}

// AppendNote appends one LF-safe bullet line to the requested Global Apex Notes file.
func AppendNote(file, line string) (string, error) {
	name, err := validateNotesFile(file)
	if err != nil {
		return "", err
	}
	clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(line, "\r\n", "\n"), "\r", "\n"))
	if clean == "" {
		return "", fmt.Errorf("%w: note line is empty", exit.Usage)
	}
	if strings.ContainsRune(clean, '\n') {
		return "", fmt.Errorf("%w: note line must be a single line", exit.Usage)
	}
	if !strings.HasPrefix(clean, "- ") {
		clean = "- " + clean
	}
	root, err := Dir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	lk, err := store.Lock(store.LockPath(root, "notes-"+name), lockTimeout)
	if err != nil {
		return "", err
	}
	defer lk.Release()

	p := filepath.Join(root, name)
	existing, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	body := strings.ReplaceAll(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(body) == "" && name == DefaultNotesFile {
		body = defaultGlobalNotes
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	body += clean + "\n"
	if err := store.Write(root, name, []byte(body), os.Rename); err != nil {
		return "", err
	}
	return p, nil
}

// SetNotes atomically replaces the requested Global Apex Notes file with LF-normalized content.
func SetNotes(file, content string) (string, error) {
	name, err := validateNotesFile(file)
	if err != nil {
		return "", err
	}
	root, err := Dir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	lk, err := store.Lock(store.LockPath(root, "notes-"+name), lockTimeout)
	if err != nil {
		return "", err
	}
	defer lk.Release()

	norm := strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	if norm != "" && !strings.HasSuffix(norm, "\n") {
		norm += "\n"
	}
	if err := store.Write(root, name, []byte(norm), os.Rename); err != nil {
		return "", err
	}
	return filepath.Join(root, name), nil
}
