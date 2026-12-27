package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"apex/internal/globalstore"
	"apex/internal/layout"
	"apex/internal/ledger"
	"apex/internal/repo"
	"apex/internal/skills"
)

type startupSkill struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Path   string `json:"path"`
}

type startupLedgerItem struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
}

type startupManifest struct {
	Root          string              `json:"root"`
	Layout        string              `json:"layout"`
	State         string              `json:"state"`
	Config        string              `json:"config,omitempty"`
	Offloaded     bool                `json:"offloaded,omitempty"`
	Branch        string              `json:"branch,omitempty"`
	Head          string              `json:"head,omitempty"`
	Agent         string              `json:"agent"`
	LedgerDir     string              `json:"ledger"`
	PerTicket     bool                `json:"per_ticket"`
	Concurrent    bool                `json:"concurrent"`
	HandoffStatus string              `json:"handoff_status"`
	ReadFiles     []string            `json:"read_files"`
	Skills        []startupSkill      `json:"skills"`
	LedgerItems   []startupLedgerItem `json:"ledger_items"`
	OpenCount     int                 `json:"open_count"`
	InProgCount   int                 `json:"in_progress_count"`
	ClosedCount   int                 `json:"closed_count"`
}

var backtickTokenRe = regexp.MustCompile("`([a-z0-9][a-z0-9-]{0,63})`")

// startupCmd prints a deterministic, zero-guess startup manifest for a stateful agent:
// only files that actually exist on disk, resolved skill paths, handoff freshness, and open ledger items.
func startupCmd(dir string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("startup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := fs.String("agent", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != 0 {
		return usageErr("startup takes no arguments, got %d", len(pos))
	}
	if *agent == "" {
		return usageErr("--agent is required")
	}
	if err := ledger.CheckAgent(*agent); err != nil {
		return err
	}

	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	lay, _, cfgPath, err := layout.ForRepoChecked(root)
	if err != nil {
		return err
	}
	if lay, err = layout.ForAgent(root, *agent); err != nil {
		return err
	}
	l, _, err := openLedger(dir, root, *agent)
	if err != nil {
		return err
	}
	mono, err := ledger.Open(root, *agent)
	if err != nil {
		return err
	}

	m := startupManifest{
		Root:        root,
		Layout:      lay.Name,
		State:       lay.StateDir(root),
		Config:      cfgPath,
		Offloaded:   lay.Offloaded,
		Branch:      gitOutput(dir, "rev-parse", "--abbrev-ref", "HEAD"),
		Head:        gitOutput(dir, "rev-parse", "HEAD"),
		Agent:       *agent,
		LedgerDir:   l.Dir(),
		PerTicket:   mono.PerTicket(),
		Concurrent:  l.Concurrent(),
		ReadFiles:   []string{},
		Skills:      []startupSkill{},
		LedgerItems: []startupLedgerItem{},
	}

	// Collect only startup files that actually exist on disk.
	seenFiles := map[string]bool{}
	addExistingFile := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if seenFiles[clean] {
			return
		}
		if st, err := os.Stat(clean); err == nil && !st.IsDir() {
			seenFiles[clean] = true
			m.ReadFiles = append(m.ReadFiles, clean)
		}
	}

	privDir := lay.Private(root, *agent)
	addExistingFile(filepath.Join(privDir, "LIVE.md"))
	addExistingFile(filepath.Join(privDir, "RULES.md"))
	if entries, err := os.ReadDir(filepath.Join(privDir, "skills")); err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			addExistingFile(filepath.Join(privDir, "skills", name))
		}
	}
	addExistingFile(lay.Shared(root, "LIVE.md"))
	if gNotes, err := globalstore.NotesPath(""); err == nil && gNotes != "" {
		addExistingFile(gNotes)
	}
	addExistingFile(lay.Shared(root, "git.md"))
	addExistingFile(lay.Shared(root, "tiers.md"))
	handoffPath := filepath.Join(l.Dir(), "handoff.md")
	addExistingFile(handoffPath)

	m.HandoffStatus = checkHandoffFreshness(handoffPath, lay.StateDir(root))
	m.Skills = resolveStartupSkills(root, *agent)

	items, err := l.List()
	if err != nil {
		return err
	}
	for _, it := range items {
		switch it.Status {
		case ledger.StatusOpen:
			m.OpenCount++
			m.LedgerItems = append(m.LedgerItems, startupLedgerItem{
				ID: fmt.Sprintf("%03d", it.ID), Status: it.Status, Kind: it.Kind, Title: it.Title,
			})
		case ledger.StatusInProgress:
			m.InProgCount++
			m.LedgerItems = append(m.LedgerItems, startupLedgerItem{
				ID: fmt.Sprintf("%03d", it.ID), Status: it.Status, Kind: it.Kind, Title: it.Title,
			})
		case ledger.StatusClosed:
			m.ClosedCount++
		}
	}

	if *asJSON {
		return printJSON(stdout, m)
	}

	fmt.Fprintf(stdout, "root: %s\n", m.Root)
	fmt.Fprintf(stdout, "layout: %s\n", m.Layout)
	fmt.Fprintf(stdout, "state: %s\n", m.State)
	if m.Config != "" {
		fmt.Fprintf(stdout, "config: %s\n", m.Config)
	}
	if m.Offloaded {
		fmt.Fprintln(stdout, "offloaded: true")
	}
	if m.Branch != "" {
		fmt.Fprintf(stdout, "branch: %s\n", m.Branch)
	}
	if m.Head != "" {
		fmt.Fprintf(stdout, "head: %s\n", m.Head)
	}
	fmt.Fprintf(stdout, "handoff_status: %s\n", m.HandoffStatus)
	fmt.Fprintln(stdout, "read_files:")
	if len(m.ReadFiles) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, p := range m.ReadFiles {
			fmt.Fprintf(stdout, "  - %s\n", p)
		}
	}
	fmt.Fprintln(stdout, "skills:")
	if len(m.Skills) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, s := range m.Skills {
			fmt.Fprintf(stdout, "  - %s (%s): %s\n", s.Name, s.Source, s.Path)
		}
	}
	fmt.Fprintln(stdout, "ledger:")
	for _, it := range m.LedgerItems {
		fmt.Fprintf(stdout, "  %s  %-11s  %-8s  %s\n", it.ID, it.Status, it.Kind, it.Title)
	}
	fmt.Fprintf(stdout, "  %d open, %d in-progress, %d closed\n", m.OpenCount, m.InProgCount, m.ClosedCount)
	return nil
}

// resolveStartupSkills discovers the agent's own skill and transitively referenced protocol skills,
// returning only verified existing SKILL.md files.
func resolveStartupSkills(root, agent string) []startupSkill {
	all, _ := skills.Discover(layout.SkillRoots(root))
	byName := make(map[string]*skills.Skill, len(all))
	for _, s := range all {
		if _, exists := byName[s.Name]; !exists {
			byName[s.Name] = s
		}
	}

	var out []startupSkill
	seen := map[string]bool{}
	var queue []string
	enqueue := func(name string) {
		if name == "" || seen[name] {
			return
		}
		if s, ok := byName[name]; ok && s.Path != "" {
			if st, err := os.Stat(s.Path); err == nil && !st.IsDir() {
				seen[name] = true
				queue = append(queue, name)
			}
		}
	}

	enqueue(agent)
	enqueue("state-protocol")
	enqueue("git-discipline")

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		s := byName[cur]
		out = append(out, startupSkill{
			Name:   s.Name,
			Kind:   s.Kind,
			Source: s.Source,
			Path:   filepath.Clean(s.Path),
		})
		// Follow backticked skill references inside agent/protocol skills (e.g. `agent-protocol`, `reply-style`).
		if s.Kind == "agent" || s.Kind == "protocol" {
			if raw, err := os.ReadFile(s.Path); err == nil {
				for _, m := range backtickTokenRe.FindAllStringSubmatch(string(raw), -1) {
					ref := m[1]
					if target, ok := byName[ref]; ok && (target.Kind == "protocol" || ref == "reply-style") {
						enqueue(ref)
					}
				}
			}
		}
	}
	return out
}

func checkHandoffFreshness(handoffPath, stateDir string) string {
	f, err := os.Open(handoffPath)
	if err != nil {
		return "missing"
	}
	defer f.Close()

	var checkout, branch, head string
	sc := bufio.NewScanner(f)
	inFM := false
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimRight(sc.Text(), "\r")
		if lineNo == 1 && line == "---" {
			inFM = true
			continue
		}
		if inFM {
			if line == "---" {
				break
			}
			if k, v, ok := strings.Cut(line, ":"); ok {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				switch k {
				case "checkout":
					checkout = v
				case "branch":
					branch = v
				case "head":
					head = v
				}
			}
		}
	}
	if checkout == "" || branch == "" || head == "" {
		return "stale (incomplete frontmatter)"
	}
	if st, err := os.Stat(checkout); err != nil || !st.IsDir() {
		return "stale (checkout missing)"
	}
	curBranch := gitOutput(checkout, "rev-parse", "--abbrev-ref", "HEAD")
	if curBranch == "" {
		return "stale (git branch unreadable)"
	}
	if curBranch != branch {
		return fmt.Sprintf("stale (branch %s != %s)", curBranch, branch)
	}
	excludeSpec := ":(exclude).apex"
	if rel, err := filepath.Rel(checkout, stateDir); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		excludeSpec = ":(exclude)" + filepath.ToSlash(rel)
	}
	cmd := exec.Command("git", "--no-optional-locks", "-C", checkout, "diff", "--quiet", head, "HEAD", "--", ".", excludeSpec)
	if err := cmd.Run(); err != nil {
		return "stale (code changed since handoff head)"
	}
	return "fresh"
}

func gitOutput(dir string, args ...string) string {
	full := append([]string{"--no-optional-locks", "-C", dir}, args...)
	out, err := exec.Command("git", full...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
