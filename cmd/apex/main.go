// Command apex is the deterministic backbone of the Agent protocol: it resolves the main checkout and its layout, keeps
// each Agent's ledger, manages an Orchestrator's worker worktrees, and indexes skills.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"apex/internal/exit"
	"apex/internal/globalstore"
	"apex/internal/layout"
	"apex/internal/ledger"
	"apex/internal/repo"
)

const usage = `usage: apex <verb> [args] --agent <name>

  add <task|followup> <title>          file a new open item, print its path
  list [--status s,s|all] [--kind k]   default status: in-progress,open
  show <id> [--json]                   print one item's frontmatter and body
  log <id> <line>                      append one LF-safe bullet under ## Log
  set <id> --section <goal|approach|log|outcome> [--stdin] [text]
                                       replace one body section with LF-safe text
  start <id>                           open -> in-progress
  claim <id> --owner <name> [--ttl 30m] [--start] [--json]
                                       acquire/renew an expiring exclusive claim on an item
  release <id> [--owner <name>] [--force] [--json]
                                       release an item claim
  close <id> <reason>                  -> closed
  reopen <id>                          in-progress|closed -> open
  retitle <id> <title>                 replace an item's title, any status
  ledger fix-eol [--json]              repair CRLF -> LF on ledger items and handoff

an Agent whose ledger dir holds a file named per-ticket keeps one ledger per ticket: the ticket id in the current
branch (ENG-42), else the branch name; detached or outside git, the mono ledger. One holding a file named concurrent
may have several items in progress.

usage: apex where [--agent <name>] [--json]
  print the resolved root, layout (apex: .apex/ + .agents/skills/, legacy: .claude/) and every protocol path

usage: apex startup --agent <name> [--json]
  print a zero-guess startup manifest: only existing startup files, resolved skill paths, handoff freshness, and open ledger items

usage: apex worker <verb> [args] [--json]
  spawn <slug> [--base b] [--skill a,b] [--item ref] [--sparse profile]
                                                        new worktree on branch apex/<id>-<slug> under .apex/workers/
  adopt <worktree|branch> [--slug s] [--base b] [--skill a,b] [--item ref]
                                                        track an existing worktree or local branch as an external worker
  list [--state s,s|all]                                default state: active,merged; shows live git state
  status <id>                                           one worker
  merge <id> [--message m]                              merge a clean worker into its base, where base is checked out
  remove <id> [--force] [--purge]                       drop worktree and branch; --force drops unmerged work;
                                                        an adopted worker is only untracked unless --purge
  prune                                                 remove every merged worker with nothing unmerged
  audit [--active-threads-file f] [--active-branch b] [--active-path p] [--no-active-threads-confirmed]
        [--integration-ref r] [--stale-hours 72] [--full-sizes] [--worktrees-parent d]
                                                        read-only 6-gate audit of all repo worktrees and orphan dirs
  reap [--apply] [--remove-empty-orphans] [--fetch] [audit flags...]
                                                        dry-run (default) or safe 6-gate removal of stale worktrees

usage: apex skill <verb> [args] [--json]
  list [--kind k] [--tag t] [--source s]                every discovered skill, first of a name wins
  search <query...> [--kind k] [--tag t] [--limit n]    best matches, default limit 10
  show <name|domain/name> [--body]                      one skill's fields, and with --body its file
  check [<path|name>]                                   validate frontmatter; default: the repo's skills

usage: apex lease <verb> [args] [--json]
  run --pool <p> --owner <o> [--ttl 30m|s] [--wait 2h|s] [--max-runtime 1h|s] [--enforce-max-runtime] [--priority p] -- <cmd...>
                                                        acquire hardware lease, heartbeat-extend TTL, run, auto-release
  acquire --pool <p> --owner <o> [--ttl 30m|s] [--wait 2h|s]
                                                        acquire lease manually (auto-reaps via PID + TTL)
  release --id <lease-id>                               release a lease
  status                                                show RAM/GPU, pools, active holders, and FIFO waiters
  reap                                                  reap expired/dead leases, dead waiters, and stale .tmp files
  set-limit --pool <p> --max <n> [--min-free-vram mb] [--max-runtime 1h|s]
                                                        dynamically adjust pool slot cap in lease-overrides.json
  set-priority --level <idle|low|below_normal|normal>   set default child priority class
  pause --pool <p> [--reason msg] | resume --pool <p>   pause or resume new grants on a pool
  durations are integer seconds (1800) or Go durations (30m, 1h, 2m30s); --ttl and --max-runtime round fractions up

usage: apex precommit [--owned <prefix/glob>...] [--allow-protected] [--run-checks] [--merge-gate] [--json]
  validate staged Git index blobs for CR regressions, --owned scope, protected paths, and optional check routing

usage: apex doctor [--strict] [--json]
  inspect Git loose objects, MIDX/commit-graph, garbage refs, disk headroom, worktree count, leases, and Tier-3 anti-patterns

usage: apex repo maintain [--dry-run|--apply] [--repack] [--json]
  run quiet-window Git MIDX, commit-graph, and optional repack (refuses if active workers or leases exist)

usage: apex bench [--warmup 1] [--runs 3] [--timeout 120] [--json] -- <cmd...>
  run warmup-discarded command benchmark with direct child CPU time and wall/CPU wait_ratio

usage: apex config <verb> [args] [--json]
  show                                                  print static config (.apex/config.json or apex.config.json) and resolved paths
  init [--state-dir d] [--workers-dir d] [--skills-dir d] [--project-dir d] [--name n] [--workflow w]
       [--harness h] [--model m] [--effort e] [--env t] [--env-distro d] [--env-vm v] [--env-host h]
       [--env-user u] [--env-port p] [--env-workdir w] [--env-credential id] [--env-host-key-policy p]
       [--env-fingerprint fp] [--env-mount h:g[:ro|:rw]] [--env-auto-start] [--env-forward-mcp]
       [--root-file] [--force]
                                                        write static per-repo config
  check                                                 validate static per-repo config and resolved paths
  offload --state-dir d [--workers-dir d] [--copy-only] [--root-file]
                                                        copy or move state (and optional workers) to a new directory and save pointer

usage: apex board [--json] [--watch] [--interval 2s] [--coordinator <name>]
  multi-coordinator board: Needs-You attention items, coordinator cards, active items, path overlaps, and merge queue
  board need --coordinator <c> --kind <approval|blocker|question> [--item ref] <summary> [--json]
  board resolve <id> [--note msg] [--json]

usage: apex own --coordinator <c> [--item ref] [--ttl 4h] [--json] <path...>
  claim path ownership prefixes/globs and warn on overlaps with other coordinators

usage: apex unown --coordinator <c> [--json] [path...]
  release owned paths (all paths for coordinator when none are named)

usage: apex merge-queue <enqueue|list|next|complete|fail|cancel> [args] [--json]
  serialized branch integration queue across parallel coordinators

usage: apex state <path|init|status|sync> [args] [--json]
  manage the encapsulated machine-wide Global Apex Store (notes, offloaded project state, toolbox, Git sync)

usage: apex notes <path|show|append|set> [--file GLOBAL.md|RULES.md] [--stdin] [--json]
  read or persist cross-project Global Apex Notes inside the Global Apex Store

usage: apex tool <list|status|promote|pin|sync> [args] [--json]
  Central Toolbox store: list shared tools, promote a project tool with SKILL.md, pin version per repo, and sync

usage: apex mcp serve [--role coordinator|worker] [--root dir]
  run the built-in stdio MCP server backed by apex (worker role strictly omits ledger/state write tools)

usage: apex env <verb> [args] [--json]
  status                                                show target, mounts, host-key policy, and local tool availability
  check                                                 validate environment config and mount boundaries
  map <path> [--to-guest|--to-host]                     map a host or guest path via mounts, workDir, or WSL drive rules

usage: apex quota <verb> [args] [--json]
  status                                                show usage limits, headroom, windows, and cooldowns
  select --tier <t> [--prefer h] [--exclude h,h] [--require-healthy]
                                                        choose best available provider/model candidate for a tier
  set-limit --harness <h> [--account a] [--family f] [--max-tokens n] [--max-cost usd]
                                                        configure soft token/cost limits
  clear-cooldown --harness <h> [--account a] [--family f]
                                                        clear an active rate-limit cooldown

usage: apex reflect <verb> [args] [--json]
  write --role <r> --agent <a> [--swarm s] [--feature f] [--harness h] [--model m]
        [--summary s] [--right x]... [--wrong x]... [--inconsistency x]...
        [--proposal x]... [--evidence x]... [--notes-stdin]
                                                        write a structured sign-off reflection
  list [--status pending|consumed|all] [--swarm s] [--role r] [--feature f]
                                                        list stored reflections
  show <id>                                             show one reflection
  stats                                                 summarize pending/consumed reflection counts
  digest [--status s] [--swarm s] [--role r] [--feature f]
                                                        build a Markdown digest for an improvement cycle
  consume --cycle <note> (--all | <id>...)              mark reflections consumed

usage: apex swarm <verb> [args] [--json]
  status                                                show apex-swarmd status, swarms, and watchdog telemetry
  list                                                  list persistent cross-ACP swarms
  board <swarmId> [--since n] [--limit n]               read board posts for a swarm
  features <swarmId>                                    list feature tasks in a swarm
  merges <swarmId>                                      list merge queue entries in a swarm
  watchdog                                              show live hardware watchdog telemetry
  hitl <swarmId> [--all]                                list HITL messages for a swarm
  start --title <title> [--repo path] [--root-thread id]
                                                        create a persistent elastic swarm
  request <swarmId> <prompt...>                         submit a feature request to a swarm
  conclude <swarmId> [--reflection id]                  explicitly conclude a swarm

exit: 0 ok, 1 not found, 2 environment, 3 illegal transition, 4 corrupt state, 5 merge conflict, 64 usage
`

func main() {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "apex:", err)
		os.Exit(2)
	}
	os.Exit(run(dir, os.Args[1:], os.Stdout, os.Stderr))
}

func run(dir string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 64
	}
	verb, args := args[0], args[1:]
	if verb == "-h" || verb == "--help" || verb == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch verb {
	case "lease":
		rc, err := leaseCmd(dir, args, stdout, stderr)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex lease: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "precommit":
		rc, err := precommitCmd(dir, args, stdout, stderr)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex precommit: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "doctor":
		rc, err := doctorCmd(dir, args, stdout)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex doctor: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "bench":
		rc, err := benchCmd(dir, args, stdout)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex bench: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "quota":
		rc, err := quotaCmd(dir, args, stdout, stderr)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex quota: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "reflect":
		rc, err := reflectCmd(dir, args, stdout, stderr)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex reflect: %v\n", err)
			return exit.Code(err)
		}
		return rc
	case "swarm":
		rc, err := swarmCmd(dir, args, stdout, stderr)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		if err != nil {
			fmt.Fprintf(stderr, "apex swarm: %v\n", err)
			return exit.Code(err)
		}
		return rc
	}
	err := dispatch(dir, verb, args, stdout, stderr)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "apex %s: %v\n", verb, err)
	}
	return exit.Code(err)
}

func usageErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", exit.Usage, fmt.Sprintf(format, a...))
}

func printJSON(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

// dispatch validates every argument before reading the disk, so a usage error exits 64 whatever state the ledger is in.
func dispatch(dir, verb string, args []string, stdout, stderr io.Writer) error {
	switch verb {
	case "where":
		return where(dir, args, stdout)
	case "startup":
		return startupCmd(dir, args, stdout)
	case "worker":
		return workerCmd(dir, args, stdout)
	case "skill":
		return skillCmd(dir, args, stdout, stderr)
	case "config":
		return configCmd(dir, args, stdout)
	case "env":
		return envCmd(dir, args, stdout)
	case "ledger":
		return ledgerCmd(dir, args, stdout)
	case "repo":
		return repoCmd(dir, args, stdout)
	case "board":
		return boardCmd(dir, args, stdout)
	case "own":
		return ownCmd(dir, args, stdout)
	case "unown":
		return unownCmd(dir, args, stdout)
	case "merge-queue":
		return mergeQueueCmd(dir, args, stdout)
	case "state":
		return stateCmd(args, stdout)
	case "notes":
		return notesCmd(args, stdout)
	case "mcp":
		return mcpCmd(dir, args, stdout)
	case "tool":
		return toolCmd(dir, args, stdout)
	}
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := fs.String("agent", "", "")
	var status, kind, section, owner, ttlStr *string
	var asJSON, fromStdin, startIfOpen, force *bool
	var want int
	var maxWant int
	switch verb {
	case "add":
		want, maxWant = 2, 2
	case "list":
		status = fs.String("status", "in-progress,open", "")
		kind = fs.String("kind", "", "")
	case "show":
		asJSON = fs.Bool("json", false, "")
		want, maxWant = 1, 1
	case "log":
		want, maxWant = 2, 2
	case "set":
		section = fs.String("section", "", "")
		fromStdin = fs.Bool("stdin", false, "")
		want, maxWant = 1, 2
	case "start", "reopen":
		want, maxWant = 1, 1
	case "claim":
		owner = fs.String("owner", "", "")
		ttlStr = fs.String("ttl", "30m", "")
		startIfOpen = fs.Bool("start", false, "")
		asJSON = fs.Bool("json", false, "")
		want, maxWant = 1, 1
	case "release":
		owner = fs.String("owner", "", "")
		force = fs.Bool("force", false, "")
		asJSON = fs.Bool("json", false, "")
		want, maxWant = 1, 1
	case "close", "retitle":
		want, maxWant = 2, 2
	default:
		return usageErr("unknown verb %q", verb)
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) < want || len(pos) > maxWant {
		if want == maxWant {
			return usageErr("%s takes %d argument(s), got %d", verb, want, len(pos))
		}
		return usageErr("%s takes %d..%d argument(s), got %d", verb, want, maxWant, len(pos))
	}
	if *agent == "" {
		return usageErr("--agent is required")
	}
	if err := ledger.CheckAgent(*agent); err != nil {
		return err
	}

	var id int
	var show map[string]bool
	var setText string
	var claimTTL time.Duration
	switch verb {
	case "add":
		err = ledger.CheckNew(pos[0], pos[1])
	case "list":
		show, err = parseStatuses(*status)
		if err == nil && *kind != "" && !ledger.ValidKind(*kind) {
			err = usageErr("unknown kind %q", *kind)
		}
	case "show":
		id, err = ledger.ParseID(pos[0])
	case "log":
		id, err = ledger.ParseID(pos[0])
		if err == nil && strings.TrimSpace(pos[1]) == "" {
			err = usageErr("log line is empty")
		}
	case "claim":
		id, err = ledger.ParseID(pos[0])
		if err == nil {
			if strings.TrimSpace(*owner) == "" {
				err = usageErr("--owner is required")
			} else {
				err = ledger.CheckOwner(*owner)
			}
		}
		if err == nil && strings.TrimSpace(*ttlStr) != "" {
			d, pErr := time.ParseDuration(strings.TrimSpace(*ttlStr))
			if pErr != nil || d <= 0 {
				err = usageErr("invalid --ttl %q", *ttlStr)
			} else {
				claimTTL = d
			}
		}
	case "release":
		id, err = ledger.ParseID(pos[0])
	case "set":
		id, err = ledger.ParseID(pos[0])
		if err == nil && strings.TrimSpace(*section) == "" {
			err = usageErr("--section is required (goal, approach, log or outcome)")
		}
		if err == nil {
			if *fromStdin {
				if len(pos) > 1 {
					err = usageErr("set: pass text argument or --stdin, not both")
				} else {
					b, rErr := io.ReadAll(os.Stdin)
					if rErr != nil {
						err = rErr
					} else {
						setText = string(b)
					}
				}
			} else if len(pos) == 2 {
				setText = pos[1]
			} else {
				err = usageErr("set requires text argument or --stdin")
			}
		}
	default:
		id, err = ledger.ParseID(pos[0])
		if err == nil && verb == "close" {
			err = ledger.CheckReason(pos[1])
		}
		if err == nil && verb == "retitle" {
			err = ledger.CheckTitle(pos[1])
		}
	}
	if err != nil {
		return err
	}

	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	l, ticketed, err := openLedger(dir, root, *agent)
	if err != nil {
		return err
	}
	switch verb {
	case "add":
		_, path, err := l.Add(pos[0], pos[1])
		if err == nil {
			fmt.Fprintln(stdout, path)
		}
		return err
	case "list":
		if ticketed {
			fmt.Fprintf(stdout, "ledger: %s\n", l.Dir())
		}
		return list(l, show, *kind, stdout)
	case "show":
		it, err := l.Get(id)
		if err != nil {
			return err
		}
		if *asJSON {
			out := map[string]any{
				"id":           fmt.Sprintf("%03d", it.ID),
				"title":        it.Title,
				"kind":         it.Kind,
				"status":       it.Status,
				"created":      it.Created,
				"closed":       it.Closed,
				"reason":       it.Reason,
				"claimed_by":   it.ClaimedBy,
				"claimed_until": it.ClaimedUntil,
				"claim_active": it.IsClaimActive(time.Now().UTC()),
				"body":         it.Body,
				"path":         l.Path(id),
			}
			return printJSON(stdout, out)
		}
		raw, err := os.ReadFile(l.Path(id))
		if err != nil {
			return err
		}
		_, err = stdout.Write(raw)
		return err
	case "log":
		err = l.Log(id, pos[1])
	case "set":
		err = l.SetSection(id, *section, setText)
	case "start":
		err = l.Start(id)
	case "claim":
		it, cErr := l.Claim(id, *owner, claimTTL, *startIfOpen)
		if cErr != nil {
			return cErr
		}
		if *asJSON {
			return printJSON(stdout, map[string]any{
				"id":            fmt.Sprintf("%03d", it.ID),
				"status":        it.Status,
				"claimed_by":    it.ClaimedBy,
				"claimed_until": it.ClaimedUntil,
				"path":          l.Path(id),
			})
		}
		fmt.Fprintln(stdout, l.Path(id))
		return nil
	case "release":
		it, rErr := l.Release(id, *owner, *force)
		if rErr != nil {
			return rErr
		}
		if *asJSON {
			return printJSON(stdout, map[string]any{
				"id":     fmt.Sprintf("%03d", it.ID),
				"status": it.Status,
				"path":   l.Path(id),
			})
		}
		fmt.Fprintln(stdout, l.Path(id))
		return nil
	case "reopen":
		err = l.Reopen(id)
	case "close":
		err = l.Close(id, pos[1])
	case "retitle":
		err = l.Retitle(id, pos[1])
	}
	if err == nil {
		fmt.Fprintln(stdout, l.Path(id))
	}
	return err
}

func ledgerCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("ledger needs a verb: fix-eol")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	if sub != "fix-eol" {
		return usageErr("unknown ledger verb %q", sub)
	}
	fs := flag.NewFlagSet("ledger fix-eol", flag.ContinueOnError)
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
		return usageErr("ledger fix-eol takes no arguments, got %d", len(pos))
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
	l, _, err := openLedger(dir, root, *agent)
	if err != nil {
		return err
	}
	fixed, err := l.FixEOL()
	if err != nil {
		return err
	}
	if fixed == nil {
		fixed = []string{}
	}
	if *asJSON {
		return printJSON(stdout, map[string]any{"fixed": fixed, "count": len(fixed)})
	}
	for _, p := range fixed {
		fmt.Fprintf(stdout, "fixed %s\n", p)
	}
	fmt.Fprintf(stdout, "%d file(s) repaired\n", len(fixed))
	return nil
}

// openLedger opens the Agent's ledger, switching to the current ticket's ledger when the Agent keeps one per ticket.
func openLedger(dir, root, agent string) (*ledger.Ledger, bool, error) {
	l, err := ledger.Open(root, agent)
	if err != nil || !l.PerTicket() {
		return l, false, err
	}
	// Off a branch (detached, outside git) the Agent falls back to its mono ledger.
	ticket, err := repo.Ticket(dir)
	if err != nil || ticket == "" {
		return l, false, err
	}
	l, err = l.ForTicket(ticket)
	return l, err == nil, err
}

// where prints every path the protocol resolves, for the repo and optionally one Agent, so skills never hard-code a
// layout.
func where(dir string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("where", flag.ContinueOnError)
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
		return usageErr("where takes no arguments, got %d", len(pos))
	}
	if *agent != "" {
		if err := ledger.CheckAgent(*agent); err != nil {
			return err
		}
	}
	root, err := repo.Main(dir)
	if err != nil {
		return err
	}
	lay, cfg, cfgPath, err := layout.ForRepoChecked(root)
	if err != nil {
		return err
	}
	if *agent != "" {
		if lay, err = layout.ForAgent(root, *agent); err != nil {
			return err
		}
	}
	type kv struct {
		k string
		v any
	}
	out := []kv{
		{"root", root}, {"layout", lay.Name}, {"state", lay.StateDir(root)},
		{"skills", lay.SkillsDir(root)}, {"framing", lay.FramingFile(root)},
	}
	if cfgPath != "" {
		out = append(out, kv{"config", cfgPath})
		if lay.Offloaded {
			out = append(out, kv{"offloaded", true})
		}
		if cfg != nil && cfg.Environment.Target != "" {
			out = append(out, kv{"environment", cfg.Environment.Target})
		}
	}
	if layout.WorkersEnabled(root) {
		out = append(out, kv{"workers", layout.Workers(root)})
	}
	out = append(out,
		kv{"live", lay.Shared(root, "LIVE.md")}, kv{"git", lay.Shared(root, "git.md")},
		kv{"tiers", lay.Shared(root, "tiers.md")},
	)
	if gDir, err := globalstore.Dir(); err == nil && gDir != "" {
		out = append(out, kv{"global_store", gDir})
		if gNotes, err := globalstore.NotesPath(""); err == nil && gNotes != "" {
			out = append(out, kv{"global_notes", gNotes})
		}
	}
	if *agent != "" {
		l, _, err := openLedger(dir, root, *agent)
		if err != nil {
			return err
		}
		mono, err := ledger.Open(root, *agent)
		if err != nil {
			return err
		}
		out = append(out, kv{"skill", lay.Skill(root, *agent)}, kv{"ledger", l.Dir()},
			kv{"handoff", filepath.Join(l.Dir(), "handoff.md")}, kv{"private", lay.Private(root, *agent)},
			kv{"per_ticket", mono.PerTicket()}, kv{"concurrent", l.Concurrent()})
	}
	if *asJSON {
		m := map[string]any{}
		for _, p := range out {
			m[p.k] = p.v
		}
		return printJSON(stdout, m)
	}
	for _, p := range out {
		fmt.Fprintf(stdout, "%s: %v\n", p.k, p.v)
	}
	return nil
}

// parseInterleaved lets flags appear before, between, or after positionals. Everything after "--" is positional.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var tail []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, tail = args[:i], args[i+1:]
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return append(pos, tail...), nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

func parseStatuses(s string) (map[string]bool, error) {
	show := map[string]bool{}
	for _, st := range strings.Split(s, ",") {
		switch st = strings.TrimSpace(st); {
		case st == "all":
			show[ledger.StatusOpen], show[ledger.StatusInProgress], show[ledger.StatusClosed] = true, true, true
		case ledger.ValidStatus(st):
			show[st] = true
		default:
			return nil, usageErr("unknown status %q", st)
		}
	}
	return show, nil
}

func list(l *ledger.Ledger, show map[string]bool, kind string, stdout io.Writer) error {
	items, err := l.List()
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, it := range items {
		if kind != "" && it.Kind != kind {
			continue
		}
		counts[it.Status]++
		if show[it.Status] {
			fmt.Fprintf(stdout, "%03d  %-11s  %-8s  %s\n", it.ID, it.Status, it.Kind, it.Title)
		}
	}
	fmt.Fprintf(stdout, "%d open, %d in-progress, %d closed\n",
		counts[ledger.StatusOpen], counts[ledger.StatusInProgress], counts[ledger.StatusClosed])
	return nil
}
