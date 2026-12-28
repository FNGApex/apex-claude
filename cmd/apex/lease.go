package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"apex/internal/lease"
	"apex/internal/repo"
)

func leaseCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 64, usageErr("lease needs a verb: run, acquire, release, status, reap, set-limit, set-priority, pause or resume")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return 0, flag.ErrHelp
	}

	// For `run`, split command tail after `--` before parsing flags so flags belonging to the child command pass through untouched.
	var runTail []string
	if sub == "run" {
		if idx := slices.Index(args, "--"); idx >= 0 {
			runTail = args[idx+1:]
			args = args[:idx]
		}
	}

	fs := flag.NewFlagSet("lease "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")

	var pool, owner, id, priority, level, reason *string
	var ttl, waitSec, pid, maxSlots, maxRuntime, minFreeVRAM *int
	var enforceMaxRuntime *bool

	switch sub {
	case "run":
		pool = fs.String("pool", "", "")
		owner = fs.String("owner", "", "")
		ttl = fs.Int("ttl", 0, "")
		waitSec = fs.Int("wait", 7200, "")
		maxRuntime = fs.Int("max-runtime", 0, "")
		enforceMaxRuntime = fs.Bool("enforce-max-runtime", false, "")
		priority = fs.String("priority", "", "")
	case "acquire":
		pool = fs.String("pool", "", "")
		owner = fs.String("owner", "", "")
		ttl = fs.Int("ttl", 0, "")
		pid = fs.Int("pid", os.Getppid(), "")
		waitSec = fs.Int("wait", 7200, "")
	case "release":
		id = fs.String("id", "", "")
	case "status", "reap":
	case "set-limit":
		pool = fs.String("pool", "", "")
		maxSlots = fs.Int("max", 0, "")
		minFreeVRAM = fs.Int("min-free-vram", -1, "")
		maxRuntime = fs.Int("max-runtime", -1, "")
	case "set-priority":
		level = fs.String("level", "", "")
	case "pause":
		pool = fs.String("pool", "", "")
		reason = fs.String("reason", "watchdog throttle", "")
	case "resume":
		pool = fs.String("pool", "", "")
	default:
		return 64, usageErr("unknown lease verb %q", sub)
	}

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}
	if sub == "run" {
		if len(runTail) == 0 {
			runTail = pos
		} else if len(pos) > 0 {
			return 64, usageErr("lease run: place child command after --")
		}
		if len(runTail) == 0 {
			return 64, usageErr("lease run requires a command after --")
		}
	} else if len(pos) != 0 {
		return 64, usageErr("lease %s takes no positional arguments, got %d", sub, len(pos))
	}

	root, _ := repo.Main(dir)
	m, err := lease.Open(root)
	if err != nil {
		return 0, err
	}

	switch sub {
	case "run":
		rc, err := m.Run(lease.RunOpts{
			Pool:              *pool,
			Owner:             *owner,
			TTLSec:            *ttl,
			WaitTimeout:       time.Duration(*waitSec) * time.Second,
			MaxRuntimeSec:     *maxRuntime,
			EnforceMaxRuntime: *enforceMaxRuntime,
			Priority:          *priority,
			Dir:               dir,
			Cmd:               runTail,
			Stdin:             os.Stdin,
			Stdout:            stdout,
			Stderr:            stderr,
		})
		return rc, err
	case "acquire":
		l, err := m.Acquire(lease.AcquireOpts{
			Pool:        *pool,
			Owner:       *owner,
			TTLSec:      *ttl,
			PID:         *pid,
			Cmd:         "manual",
			Managed:     false,
			WaitTimeout: time.Duration(*waitSec) * time.Second,
		})
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, l)
		}
		fmt.Fprintln(stdout, l.ID)
		return 0, nil
	case "release":
		if strings.TrimSpace(*id) == "" {
			return 64, usageErr("--id is required")
		}
		ok, err := m.Release(*id)
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]any{"id": *id, "released": ok})
		}
		if ok {
			fmt.Fprintln(stdout, "released")
		} else {
			fmt.Fprintln(stdout, "not_found")
		}
		return 0, nil
	case "reap":
		reaped, tmpRemoved, err := m.Reap()
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]int{"reaped": reaped, "tmp_removed": tmpRemoved})
		}
		fmt.Fprintf(stdout, "reaped=%d tmp_removed=%d\n", reaped, tmpRemoved)
		return 0, nil
	case "status":
		st, err := m.Status()
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, st)
		}
		printLeaseStatus(stdout, st)
		return 0, nil
	case "set-limit":
		var vramPtr, rtPtr *int
		if *minFreeVRAM >= 0 {
			vramPtr = minFreeVRAM
		}
		if *maxRuntime >= 0 {
			rtPtr = maxRuntime
		}
		pc, err := m.SetLimit(*pool, *maxSlots, vramPtr, rtPtr)
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]any{"pool": *pool, "config": pc})
		}
		fmt.Fprintf(stdout, "%s max=%d min_free_vram_mb=%d max_runtime=%ds\n", *pool, pc.Max, pc.MinFreeVRAMMB, pc.MaxRuntimeSec)
		return 0, nil
	case "set-priority":
		if err := m.SetPriority(*level); err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]string{"priority": strings.ToLower(strings.TrimSpace(*level))})
		}
		fmt.Fprintf(stdout, "priority=%s\n", strings.ToLower(strings.TrimSpace(*level)))
		return 0, nil
	case "pause":
		if err := m.Pause(*pool, *reason); err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]string{"paused": *pool, "reason": *reason})
		}
		fmt.Fprintf(stdout, "paused %s\n", *pool)
		return 0, nil
	case "resume":
		if err := m.Resume(*pool); err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]string{"resumed": *pool})
		}
		fmt.Fprintf(stdout, "resumed %s\n", *pool)
		return 0, nil
	}
	return 0, nil
}

func printLeaseStatus(w io.Writer, st lease.StatusReport) {
	gpuStr := "N/A"
	if st.GPU != nil {
		gpuStr = fmt.Sprintf("util=%d%% vram=%d/%dMiB (free %dMiB) temp=%dC",
			st.GPU.UtilPct, st.GPU.VRAMUsedMB, st.GPU.VRAMTotalMB, st.GPU.VRAMFreeMB, st.GPU.TempC)
	}
	fmt.Fprintf(w, "RAM: %.1f/%.1f GB used (%.1f GB free) | GPU: %s | Priority: %s\n",
		st.RAMTotalGB-st.RAMFreeGB, st.RAMTotalGB, st.RAMFreeGB, gpuStr, st.Priority)
	names := make([]string, 0, len(st.Pools))
	for k := range st.Pools {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		pc := st.Pools[name]
		var act []lease.Lease
		for _, l := range st.Active {
			if l.Pool == name {
				act = append(act, l)
			}
		}
		queued := 0
		for _, wt := range st.Waiters {
			if wt.Pool == name {
				queued++
			}
		}
		extra := ""
		if r, ok := st.Paused[name]; ok {
			extra += fmt.Sprintf(" [PAUSED: %s]", r)
		}
		if queued > 0 {
			extra += fmt.Sprintf(" (queued: %d)", queued)
		}
		fmt.Fprintf(w, "  %-18s: %d/%d%s\n", name, len(act), pc.Max, extra)
		for _, l := range act {
			age := math.Max(0, st.Time-l.AcquiredAt)
			rem := math.Max(0, l.ExpiresAt-st.Time)
			cmd := l.Cmd
			if len(cmd) > 80 {
				cmd = cmd[:80]
			}
			fmt.Fprintf(w, "    - %s owner=%s pid=%d age=%.0fs rem=%.0fs cmd=%s\n", l.ID, l.Owner, l.PID, age, rem, cmd)
		}
	}
	if st.ReapedNow > 0 {
		fmt.Fprintf(w, "reaped %d stale/dead lease(s)\n", st.ReapedNow)
	}
}
