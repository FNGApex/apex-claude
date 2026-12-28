package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"apex/internal/layout"
	"apex/internal/reflection"
	"apex/internal/repo"
)

func reflectCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 64, usageErr("reflect needs a verb: write, list, show, stats, digest or consume")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return 0, flag.ErrHelp
	}

	fs := flag.NewFlagSet("reflect "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dirFlag := fs.String("dir", "", "")
	asJSON := fs.Bool("json", false, "")

	var (
		role, agent, swarmID, featureID, harness, model, summary *string
		status, cycle                                            *string
		notesStdin, allFlag                                      *bool
		right, wrong, inconsistencies, proposals, evidence       stringSliceFlag
	)

	switch sub {
	case "write":
		role = fs.String("role", "", "")
		agent = fs.String("agent", "", "")
		swarmID = fs.String("swarm", "", "")
		featureID = fs.String("feature", "", "")
		harness = fs.String("harness", "", "")
		model = fs.String("model", "", "")
		summary = fs.String("summary", "", "")
		notesStdin = fs.Bool("notes-stdin", false, "")
		fs.Var(&right, "right", "")
		fs.Var(&wrong, "wrong", "")
		fs.Var(&inconsistencies, "inconsistency", "")
		fs.Var(&proposals, "proposal", "")
		fs.Var(&evidence, "evidence", "")
	case "list":
		status = fs.String("status", reflection.StatusPending, "")
		swarmID = fs.String("swarm", "", "")
		role = fs.String("role", "", "")
		featureID = fs.String("feature", "", "")
	case "show":
	case "stats":
	case "digest":
		status = fs.String("status", reflection.StatusPending, "")
		swarmID = fs.String("swarm", "", "")
		role = fs.String("role", "", "")
		featureID = fs.String("feature", "", "")
	case "consume":
		allFlag = fs.Bool("all", false, "")
		cycle = fs.String("cycle", "", "")
	default:
		return 64, usageErr("unknown reflect verb %q", sub)
	}

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}

	targetDir := dir
	if strings.TrimSpace(*dirFlag) != "" {
		targetDir = *dirFlag
	}
	root := targetDir
	if r, err := repo.Main(targetDir); err == nil && r != "" {
		root = r
	}
	lay, _, _, err := layout.ForRepoChecked(root)
	if err != nil {
		return 0, err
	}
	store := reflection.NewStore(filepath.Join(lay.StateDir(root), "reflections"))

	switch sub {
	case "write":
		if len(pos) != 0 {
			return 64, usageErr("reflect write takes no positional arguments, got %d", len(pos))
		}
		var notes string
		if *notesStdin {
			raw, rErr := io.ReadAll(os.Stdin)
			if rErr != nil {
				return 0, rErr
			}
			notes = string(raw)
		}
		entry, err := store.Write(reflection.Reflection{
			SwarmID:          *swarmID,
			FeatureID:        *featureID,
			RepoPath:         root,
			Role:             *role,
			AgentName:        *agent,
			Harness:          *harness,
			Model:            *model,
			Summary:          *summary,
			WentRight:        right,
			WentWrong:        wrong,
			Inconsistencies:  inconsistencies,
			ToolingProposals: proposals,
			Evidence:         evidence,
			Notes:            notes,
		})
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, entry)
		}
		fmt.Fprintf(stdout, "%s  %s\n", entry.ID, entry.Path)
		return 0, nil

	case "list":
		if len(pos) != 0 {
			return 64, usageErr("reflect list takes no positional arguments, got %d", len(pos))
		}
		items, err := store.List(reflection.Filter{
			Status:    *status,
			SwarmID:   *swarmID,
			Role:      *role,
			FeatureID: *featureID,
		})
		if err != nil {
			return 0, err
		}
		if *asJSON {
			if items == nil {
				items = []reflection.Reflection{}
			}
			return 0, printJSON(stdout, items)
		}
		for _, r := range items {
			sum := strings.ReplaceAll(r.Summary, "\n", " ")
			if len(sum) > 80 {
				sum = sum[:77] + "..."
			}
			fmt.Fprintf(stdout, "%s  %-8s  %-20s  %-16s  %s\n", r.ID, r.Status, r.Role, r.AgentName, sum)
		}
		fmt.Fprintf(stdout, "%d reflection(s)\n", len(items))
		return 0, nil

	case "show":
		if len(pos) != 1 {
			return 64, usageErr("reflect show takes 1 argument (<id>), got %d", len(pos))
		}
		entry, err := store.Show(pos[0])
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, entry)
		}
		raw, err := os.ReadFile(entry.Path)
		if err != nil {
			return 0, err
		}
		_, err = stdout.Write(raw)
		return 0, err

	case "stats":
		if len(pos) != 0 {
			return 64, usageErr("reflect stats takes no positional arguments, got %d", len(pos))
		}
		st, err := store.Stats()
		if err != nil {
			return 0, err
		}
		if *asJSON {
			return 0, printJSON(stdout, st)
		}
		printReflectStats(stdout, st)
		return 0, nil

	case "digest":
		if len(pos) != 0 {
			return 64, usageErr("reflect digest takes no positional arguments, got %d", len(pos))
		}
		digest, err := store.BuildDigest(reflection.Filter{
			Status:    *status,
			SwarmID:   *swarmID,
			Role:      *role,
			FeatureID: *featureID,
		})
		if err != nil {
			return 0, err
		}
		_, err = io.WriteString(stdout, digest)
		return 0, err

	case "consume":
		if strings.TrimSpace(*cycle) == "" {
			return 64, usageErr("--cycle is required")
		}
		if *allFlag && len(pos) > 0 {
			return 64, usageErr("reflect consume: pass --all or explicit ids, not both")
		}
		if !*allFlag && len(pos) == 0 {
			return 64, usageErr("reflect consume requires --all or at least one reflection id")
		}
		var consumed []reflection.Reflection
		if *allFlag {
			consumed, err = store.ConsumeAll(*cycle)
		} else {
			consumed, err = store.Consume(pos, *cycle)
		}
		if err != nil {
			return 0, err
		}
		if consumed == nil {
			consumed = []reflection.Reflection{}
		}
		if *asJSON {
			return 0, printJSON(stdout, map[string]any{
				"cycle":    *cycle,
				"count":    len(consumed),
				"consumed": consumed,
			})
		}
		for _, r := range consumed {
			fmt.Fprintf(stdout, "consumed %s\n", r.ID)
		}
		fmt.Fprintf(stdout, "%d reflection(s) marked consumed\n", len(consumed))
		return 0, nil
	}

	return 0, nil
}

func printReflectStats(w io.Writer, st reflection.Stats) {
	fmt.Fprintf(w, "pending: %d, consumed: %d, total: %d\n", st.Pending, st.Consumed, st.Total)
	if st.OldestPending != "" {
		fmt.Fprintf(w, "oldest pending: %s\n", st.OldestPending)
	}
	if st.NewestPending != "" {
		fmt.Fprintf(w, "newest pending: %s\n", st.NewestPending)
	}
	if len(st.ByRole) > 0 {
		fmt.Fprintln(w, "by role:")
		keys := make([]string, 0, len(st.ByRole))
		for k := range st.ByRole {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %-22s %d\n", k, st.ByRole[k])
		}
	}
	if len(st.BySwarm) > 0 {
		fmt.Fprintln(w, "by swarm:")
		keys := make([]string, 0, len(st.BySwarm))
		for k := range st.BySwarm {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %-22s %d\n", k, st.BySwarm[k])
		}
	}
}
