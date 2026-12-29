package shell

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// CommsSkillName is the skill directory name auto-installed by ApexCode into harness skill roots.
const CommsSkillName = "apexcode-comms"

const commsManagedMarker = ".apexcode-managed"
const accountSyncedMarker = ".apexcode-synced"

// CommsSkillMarkdown is the SKILL.md auto-installed by ApexCode for cross-ACP communication.
const CommsSkillMarkdown = `---
name: apexcode-comms
description: Cross-ACP communication and agent spawning inside ApexCode via the built-in apexcode MCP server. Covers launching top-level peer threads, spawning cross-ACP subagents on any harness, spawning same-harness internal subagents, and peer messaging.
metadata:
  kind: protocol
---

# ApexCode Cross-ACP Communication

Every ACP session running inside ApexCode is connected to the in-process ` + "`apexcode`" + ` MCP server with an authenticated per-thread identity. Use these tools to spawn and coordinate agents across ACP harnesses (` + "`agy`" + `, ` + "`claude`" + `, ` + "`codex`" + `, ` + "`grok`" + `, ` + "`vibe`" + `).

## Choosing the right primitive

| Primitive | MCP Tool | When to use | Reporting |
|---|---|---|---|
| **Top-Level Thread** | ` + "`launch_thread`" + ` | Start an independent peer thread (different task, workspace, or long-lived peer agent) on any harness/model/effort, with optional pre-launch skills and initial prompt. | Peer-to-peer via ` + "`send_message`" + ` (no auto-report). |
| **Cross-ACP Subagent** | ` + "`spawn_subagent`" + ` | Delegate a focused subtask to a child agent on **any** ACP harness (can differ from your own harness/model/effort) in the same workspace without needing a git worktree. | Nested under your thread; auto-reports completion back to you. |
| **Internal Subagent** | ` + "`spawn_internal_subagent`" + ` | Delegate a subtask to a fresh child session locked to **your own** ACP harness (e.g. faster/lighter model or clean context on the same provider). Use your harness's native subagent tool when in-process isolation is sufficient, or ` + "`spawn_internal_subagent`" + ` when you want an ApexCode-tracked child thread. | Nested under your thread; auto-reports completion back to you. |
| **Worktree Worker** | ` + "`delegate_worker`" + ` | Delegate an isolated git-worktree coding slice when ` + "`.apex/workers/`" + ` is enabled in the repo. | Nested under your thread; auto-reports with branch/ahead/dirty status. |

## Peer discovery & messaging

- ` + "`list_sessions`" + `: list active threads across workspaces (` + "`callerThreadId`" + `, ` + "`threadId`" + `, ` + "`title`" + `, ` + "`harness`" + `, ` + "`role`" + `, ` + "`parentThreadId`" + `).
- ` + "`send_message`" + `: send a direct message by ` + "`threadId`" + ` or unique title. Wakes idle sessions immediately; when busy, defaults to soft non-interrupting ` + "`steer`" + ` (front-of-queue priority delivery that does not cancel the active turn or block the sender; pass ` + "`delivery: \"queue\"`" + ` for FIFO tail queueing). Top-level threads can message any peer or child thread across harnesses; subagents and workers can only message their own parent thread.
- ` + "`worker_status`" + `: inspect live status and latest output of your delegated workers.

## Asking the operator

- ` + "`ask_question`" + ` (when listed; top-level threads only): show the operator an interactive card with one or more questions and get structured answers back. Each question has ` + "`question`" + `, optional ` + "`options`" + ` (` + "`label`" + `, ` + "`description`" + `), ` + "`isMultiSelect`" + ` and ` + "`allowOther`" + `; omit ` + "`options`" + ` for free text. Always prefer it over your harness's own question tool (for example ` + "`AskUserQuestion`" + ` or ` + "`request_user_input`" + `), which may not reach the operator inside ApexCode.
- Result ` + "`status`" + `: ` + "`answered`" + ` (read ` + "`answers`" + `), ` + "`dismissed`" + ` (the operator declined; do not assume a choice), or ` + "`pending`" + ` (the card is still open: do not ask again, end your turn, and the answer arrives as your next message).
- Subagents and workers do not have this tool: send the question to your parent thread with ` + "`send_message`" + `.

## Background commands & non-blocking schedules

- ` + "`run_background_command`" + ` / ` + "`bg_command_status`" + ` / ` + "`bg_command_output`" + ` / ` + "`bg_command_stop`" + ` (when listed): run long shell commands without blocking. End your turn instead of polling; ApexCode wakes you when the command finishes.
- ` + "`schedule_task`" + ` (when listed): create non-blocking background timers (` + "`durationSeconds`" + ` or ` + "`runAt`" + `) or recurring ` + "`cronExpression`" + ` schedules, then end your turn immediately so the thread stays idle and interactive. Always prefer ` + "`schedule_task`" + ` over built-in blocking ` + "`schedule`" + ` / sleep tools, which hold the ACP turn open.

## Persistent cross-ACP swarms, quota & reflections

- ` + "`swarm_start`" + ` / ` + "`swarm_request`" + ` / ` + "`swarm_status`" + ` / ` + "`swarm_post`" + ` / ` + "`swarm_read`" + ` / ` + "`swarm_conclude`" + `: manage persistent elastic cross-ACP swarms hosted by ` + "`apex-swarmd`" + ` (delegated workers may read/post/status but cannot start, request, or conclude swarms).
- ` + "`quota_status`" + ` / ` + "`quota_select`" + `: inspect provider usage headroom/cooldowns and select the best equivalent harness/model for a tier (` + "`fast`" + `, ` + "`standard`" + `, ` + "`deep`" + `, ` + "`audit`" + `, ` + "`security`" + `).
- ` + "`reflection_list`" + ` / ` + "`reflection_digest`" + `: list sign-off reflections or build a Markdown digest for improvement cycles.
`

// CommsSessionPreamble returns the compact instruction block injected into the first turn of every ACP session
// started by ApexCode.
func CommsSessionPreamble() string {
	return `<apexcode_comms>
You are running inside ApexCode with the built-in "apexcode" MCP server attached.
Cross-ACP communication primitives available to you:
1. Top-Level Thread: call MCP tool "launch_thread" (optional: title, prompt, harness [agy|claude|codex|grok|vibe], model, effort, workspaceId, cwd, skills) to start an independent peer thread. Communicate via "list_sessions" and "send_message" (no auto-report).
2. Cross-ACP Subagent: call MCP tool "spawn_subagent" (brief, optional: title, role, harness [agy|claude|codex|grok|vibe], model, effort, cwd, skills) to spawn a child subagent on ANY ACP harness. It auto-reports its final result back to you.
3. Internal Subagent: call MCP tool "spawn_internal_subagent" (brief, optional: title, role, model, effort, cwd, skills) to spawn a same-harness child subagent locked to your current ACP harness. It auto-reports its final result back to you.
4. Peer messaging & workers: use "list_sessions" and "send_message" to coordinate across threads (defaults to soft non-interrupting steer when busy, or pass delivery="queue" for FIFO tail; top-level threads can message any thread across harnesses, while subagents/workers can only message their own parent; self-prompting is blocked), and "delegate_worker" / "worker_status" for git-worktree-isolated Apex workers.
5. App control & guide: use "get_app_state", "configure_settings", "manage_app_window", and "manage_mcp_servers" to inspect or configure ApexCode; call the passive "read_apexcode_guide" tool whenever you need to understand how ApexCode works.
6. Persistent swarms, quota & reflections: use "swarm_start", "swarm_request", "swarm_status", "swarm_post", "swarm_read", "swarm_conclude" for apex-swarmd cross-ACP swarms; "quota_status" / "quota_select" for cross-provider headroom routing; and "reflection_list" / "reflection_digest" for sign-off reflections.
7. Background commands (when listed): use "run_background_command" for long builds, tests or servers, then end your turn instead of polling; ApexCode wakes you when it finishes. Inspect or end them with "bg_command_status", "bg_command_output" and "bg_command_stop".
8. Non-blocking timers & schedules (when listed): ALWAYS use "schedule_task" (action="create" with durationSeconds, runAt, or cronExpression) instead of built-in "schedule" or shell sleep, then end your turn immediately so the thread stays idle and interactive; ApexCode wakes the thread in the background when due.
9. Questions to the operator (when listed): ALWAYS use "ask_question" (questions: [{question, options: [{label, description}], isMultiSelect, allowOther}]) instead of your harness's own question tool, which may not reach the operator here. If it returns status "pending", end your turn; the answer arrives as your next message.
</apexcode_comms>`
}

// DefaultCommsSkillRoots returns the user-level skill roots read by ACP harnesses (Agents, Claude, Codex, Gemini).
// Grok Build and Mistral Vibe read ~/.agents/skills themselves, so they need no root of their own.
func DefaultCommsSkillRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	under := func(env string, rel ...string) string {
		if env != "" {
			if v := strings.TrimSpace(os.Getenv(env)); v != "" {
				return filepath.Join(v, "skills")
			}
		}
		return filepath.Join(append([]string{home}, rel...)...)
	}
	candidates := []string{
		under("", ".agents", "skills"),
		under("CLAUDE_CONFIG_DIR", ".claude", "skills"),
		under("CODEX_HOME", ".codex", "skills"),
		under("GEMINI_CONFIG_DIR", ".gemini", "config", "skills"),
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		clean := filepath.Clean(dir)
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}

// InstallCommsSkill auto-installs apexcode-comms/SKILL.md into the default harness skill roots.
// Existing directories without the .apexcode-managed marker are left untouched.
func InstallCommsSkill() []string {
	return InstallCommsSkillTo(DefaultCommsSkillRoots())
}

// InstallCommsSkillTo installs apexcode-comms/SKILL.md into each specified skills root directory,
// returning the paths of SKILL.md files written or verified up-to-date.
func InstallCommsSkillTo(roots []string) []string {
	want := []byte(CommsSkillMarkdown)
	var installed []string
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		skillDir := filepath.Join(root, CommsSkillName)
		skillPath := filepath.Join(skillDir, "SKILL.md")
		markerPath := filepath.Join(skillDir, commsManagedMarker)

		if _, err := os.Stat(skillPath); err == nil {
			// Respect user-owned overrides that lack our managed marker.
			if _, mErr := os.Stat(markerPath); mErr != nil {
				continue
			}
			if existing, rErr := os.ReadFile(skillPath); rErr == nil && bytes.Equal(existing, want) {
				installed = append(installed, skillPath)
				continue
			}
		}

		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			log.Printf("apexcode: auto-install %s in %s: %v", CommsSkillName, skillDir, err)
			continue
		}
		if err := writeFileAtomic(skillPath, want, 0o644); err != nil {
			log.Printf("apexcode: write %s: %v", skillPath, err)
			continue
		}
		if err := writeFileAtomic(markerPath, []byte("managed by ApexCode\n"), 0o644); err != nil {
			log.Printf("apexcode: mark %s: %v", markerPath, err)
			continue
		}
		installed = append(installed, skillPath)
	}
	return installed
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".apexcode-skill-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// SyncAccountGlobalSkills mirrors user-level global skills (e.g. ~/.gemini/config/skills, ~/.claude/skills,
// ~/.codex/skills, ~/.agents/skills) into an isolated ApexCode harness account directory so AGY/Claude/Codex
// sessions running with account-isolated config dirs still discover globally installed skills like state-protocol.
// Account-local skill directories without the .apexcode-synced marker are treated as user overrides and left untouched.
func SyncAccountGlobalSkills(harnessID, accDir string) {
	accDir = strings.TrimSpace(accDir)
	if accDir == "" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	var dest string
	var sources []string
	under := func(env string, rel ...string) string {
		if env != "" {
			if v := strings.TrimSpace(os.Getenv(env)); v != "" {
				return filepath.Join(v, "skills")
			}
		}
		return filepath.Join(append([]string{home}, rel...)...)
	}
	switch harnessID {
	case "agy":
		dest = filepath.Join(accDir, "config", "skills")
		sources = []string{
			under("GEMINI_CONFIG_DIR", ".gemini", "config", "skills"),
			under("", ".agents", "skills"),
		}
	case "claude":
		dest = filepath.Join(accDir, "skills")
		sources = []string{
			under("CLAUDE_CONFIG_DIR", ".claude", "skills"),
			under("", ".agents", "skills"),
		}
	case "codex":
		dest = filepath.Join(accDir, "skills")
		sources = []string{
			under("CODEX_HOME", ".codex", "skills"),
			under("", ".agents", "skills"),
		}
	case "grok": // also reads ~/.agents/skills itself, whatever GROK_HOME is
		dest = filepath.Join(accDir, "skills")
		sources = []string{under("GROK_HOME", ".grok", "skills")}
	case "vibe": // also reads ~/.agents/skills itself, whatever VIBE_HOME is
		dest = filepath.Join(accDir, "skills")
		sources = []string{under("VIBE_HOME", ".vibe", "skills")}
	default:
		return
	}
	syncSkillsFromRoots(sources, dest)
}

func syncSkillsFromRoots(sources []string, dest string) {
	cleanDest := filepath.Clean(dest)
	seenSkills := map[string]bool{}
	for _, srcRoot := range sources {
		cleanSrc := filepath.Clean(srcRoot)
		if cleanSrc == "" || strings.EqualFold(cleanSrc, cleanDest) {
			continue
		}
		entries, err := os.ReadDir(cleanSrc)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			name := e.Name()
			if seenSkills[name] {
				continue
			}
			srcSkillDir := filepath.Join(cleanSrc, name)
			if st, err := os.Stat(filepath.Join(srcSkillDir, "SKILL.md")); err != nil || st.IsDir() {
				continue
			}
			seenSkills[name] = true
			dstSkillDir := filepath.Join(cleanDest, name)
			markerPath := filepath.Join(dstSkillDir, accountSyncedMarker)
			if _, err := os.Stat(filepath.Join(dstSkillDir, "SKILL.md")); err == nil {
				// Respect manual account-local overrides that lack our synced marker.
				if _, mErr := os.Stat(markerPath); mErr != nil {
					continue
				}
			}
			if err := mirrorSkillDir(srcSkillDir, dstSkillDir); err != nil {
				log.Printf("apexcode: sync global skill %s -> %s: %v", srcSkillDir, dstSkillDir, err)
				continue
			}
			_ = writeFileAtomic(markerPath, []byte("synced by ApexCode\n"), 0o644)
		}
	}
}

func mirrorSkillDir(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dstDir, 0o755)
		}
		// Never copy foreign markers into the synced copy.
		if d.Name() == accountSyncedMarker {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if existing, rErr := os.ReadFile(target); rErr == nil && bytes.Equal(existing, data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return writeFileAtomic(target, data, 0o644)
	})
}
