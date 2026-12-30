package swarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type fleetGitDirs struct {
	git, common string
}

type fleetRepo struct {
	root string
	fleetGitDirs
}

type expectedFleetDirsKey struct{}
type resolvedFleetRepoKey struct{}

// WithFleetGitDirs binds subsequent fleet operations to previously authorized
// canonical metadata paths. Discovery must still run independently on each use.
func WithFleetGitDirs(ctx context.Context, gitDir, commonDir string) context.Context {
	return context.WithValue(ctx, expectedFleetDirsKey{}, fleetGitDirs{gitDir, commonDir})
}

// ResolveFleetGitDirs returns the canonical absolute per-worktree Git directory
// and shared Git directory. Callers must authorize both before binding them.
func ResolveFleetGitDirs(ctx context.Context, repoPath string) (gitDir, commonDir string, err error) {
	repo, err := resolveFleetRepo(ctx, repoPath, nil)
	return repo.git, repo.common, err
}

func validFleetPath(path string) bool {
	return filepath.IsAbs(path) && strings.TrimSpace(path) == path &&
		!strings.ContainsAny(path, "\x00\r\n\t") && !strings.HasPrefix(filepath.ToSlash(path), "//")
}

func resolveFleetRepo(ctx context.Context, repoPath string, allowlist []string) (fleetRepo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	root, err := canonicalFleetRoot(repoPath, allowlist)
	if err != nil {
		return fleetRepo{}, err
	}
	marker, err := os.Lstat(filepath.Join(root, ".git"))
	if err != nil || (!marker.IsDir() && !marker.Mode().IsRegular()) || marker.Mode()&os.ModeIrregular != 0 {
		return fleetRepo{}, ErrGitRepoInvalid
	}
	gitPath, err := resolveGitBinary()
	if err != nil {
		return fleetRepo{}, err
	}
	hooksDir, err := os.MkdirTemp("", "apex-git-nohooks-*")
	if err != nil {
		return fleetRepo{}, err
	}
	defer os.RemoveAll(hooksDir)

	// Read all three values together, without ambient GIT_* variables or
	// caller-supplied pins. Never trim a path into a different authorized one.
	out, _, err := runHardenedGitOutput(ctx, gitPath, root, hooksDir, "rev-parse",
		"--path-format=absolute", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	if ctx.Err() != nil {
		return fleetRepo{}, ctx.Err()
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if err != nil || len(lines) != 3 {
		return fleetRepo{}, ErrGitRepoInvalid
	}
	for i, line := range lines {
		path := filepath.FromSlash(line)
		if !validFleetPath(path) {
			return fleetRepo{}, ErrGitRepoInvalid
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !validFleetPath(real) || !sameResolvedPath(path, real) {
			return fleetRepo{}, ErrGitRepoInvalid
		}
		fi, err := os.Lstat(real)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeIrregular != 0 {
			return fleetRepo{}, ErrGitRepoInvalid
		}
		lines[i] = real
	}
	if !sameResolvedPath(root, lines[0]) {
		return fleetRepo{}, ErrGitRepoInvalid
	}
	dirs := fleetGitDirs{lines[1], lines[2]}
	if expected, ok := ctx.Value(expectedFleetDirsKey{}).(fleetGitDirs); ok && dirs != expected {
		return fleetRepo{}, ErrGitRepoNotAllowed
	}
	return fleetRepo{root, dirs}, nil
}

// Pin every subprocess in an operation, including index-pack and update-ref,
// even if a gitfile or commondir is rewritten between commands.
func resolveFleetTransfer(ctx context.Context, path string) (context.Context, fleetRepo, error) {
	repo, err := resolveFleetRepo(ctx, path, nil)
	if err != nil {
		return ctx, fleetRepo{}, err
	}
	return context.WithValue(ctx, resolvedFleetRepoKey{}, repo), repo, nil
}
