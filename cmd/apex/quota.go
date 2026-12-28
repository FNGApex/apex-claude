package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"apex/internal/layout"
	"apex/internal/quota"
	"apex/internal/repo"
)

func quotaCmd(dir string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 64, usageErr("quota needs a verb: status, select, set-limit or clear-cooldown")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return 0, flag.ErrHelp
	}

	fs := flag.NewFlagSet("quota "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var asJSON, requireHealthy *bool
	var tier, prefer, exclude, harness, account, family *string
	var maxTokens *int64
	var maxCost *float64

	switch sub {
	case "status":
		asJSON = fs.Bool("json", false, "")
	case "select":
		tier = fs.String("tier", "", "")
		harness = fs.String("harness", "", "")
		prefer = fs.String("prefer", "", "")
		exclude = fs.String("exclude", "", "")
		requireHealthy = fs.Bool("require-healthy", false, "")
		asJSON = fs.Bool("json", false, "")
	case "set-limit":
		harness = fs.String("harness", "", "")
		account = fs.String("account", quota.DefaultAccountID, "")
		family = fs.String("family", quota.WildcardFamily, "")
		maxTokens = fs.Int64("max-tokens", 0, "")
		maxCost = fs.Float64("max-cost", 0, "")
	case "clear-cooldown":
		harness = fs.String("harness", "", "")
		account = fs.String("account", quota.DefaultAccountID, "")
		family = fs.String("family", quota.WildcardFamily, "")
	default:
		return 64, usageErr("unknown quota verb %q", sub)
	}

	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, err
	}
	if err != nil {
		return 64, usageErr("%v", err)
	}
	if len(pos) != 0 {
		return 64, usageErr("quota %s takes no positional arguments, got %d", sub, len(pos))
	}

	root, _ := repo.Main(dir)
	if root == "" {
		root = dir
	}
	stateDir := layout.ForRepo(root).StateDir(root)
	store := quota.NewStore(stateDir)

	switch sub {
	case "status":
		snap := store.Snapshot()
		if *asJSON {
			if err := printJSON(stdout, snap); err != nil {
				return 0, err
			}
			return 0, nil
		}
		printQuotaStatus(stdout, snap)
		return 0, nil

	case "select":
		if strings.TrimSpace(*tier) == "" {
			return 64, usageErr("quota select requires --tier <fast|standard|deep|audit|security>")
		}
		var excl []string
		for _, h := range strings.Split(*exclude, ",") {
			if h = strings.TrimSpace(h); h != "" {
				excl = append(excl, h)
			}
		}
		targetHarness := strings.TrimSpace(*harness)
		if targetHarness == "" {
			targetHarness = strings.TrimSpace(*prefer)
		}
		cands := candidatesForCLI(store, targetHarness, *tier)
		decision, err := store.SelectForTier(quota.RouteRequest{
			Tier:             *tier,
			Harness:          targetHarness,
			PreferredHarness: targetHarness,
			ExcludeHarnesses: excl,
			RequireHealthy:   *requireHealthy,
			Candidates:       cands,
		})
		if err != nil {
			return 1, err
		}
		if *asJSON {
			if err := printJSON(stdout, decision); err != nil {
				return 0, err
			}
			return 0, nil
		}
		fmt.Fprintf(stdout, "tier=%s selected=%s/%s/%s effort=%s headroom=%.2f status=%s fallback=%t\n",
			decision.Tier,
			decision.Selected.Harness,
			decision.Selected.AccountID,
			decision.Selected.Model,
			decision.Selected.Effort,
			decision.Headroom,
			decision.Status,
			decision.FallbackUsed,
		)
		if decision.Reason != "" {
			fmt.Fprintf(stdout, "reason: %s\n", decision.Reason)
		}
		return 0, nil

	case "set-limit":
		if strings.TrimSpace(*harness) == "" {
			return 64, usageErr("quota set-limit requires --harness <claude|agy|codex>")
		}
		var sawTok, sawCost bool
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "max-tokens" {
				sawTok = true
			}
			if f.Name == "max-cost" {
				sawCost = true
			}
		})
		if !sawTok && !sawCost {
			return 64, usageErr("quota set-limit requires --max-tokens and/or --max-cost")
		}
		if err := store.SetSoftLimit(*harness, *account, *family, *maxTokens, *maxCost); err != nil {
			return 64, err
		}
		fmt.Fprintf(stdout, "updated soft limit for %s/%s/%s (maxTokens=%d maxCost=%.2f)\n",
			quota.NormalizeHarness(*harness),
			quota.NormalizeAccountID(*account),
			*family,
			*maxTokens,
			*maxCost,
		)
		return 0, nil

	case "clear-cooldown":
		if strings.TrimSpace(*harness) == "" {
			return 64, usageErr("quota clear-cooldown requires --harness <claude|agy|codex>")
		}
		if err := store.ClearCooldown(*harness, *account, *family); err != nil {
			return 64, err
		}
		fmt.Fprintf(stdout, "cleared cooldown for %s/%s/%s\n",
			quota.NormalizeHarness(*harness),
			quota.NormalizeAccountID(*account),
			*family,
		)
		return 0, nil
	}
	return 0, nil
}

func candidatesForCLI(store *quota.Store, harness, tier string) []quota.TierCandidate {
	var defaults []quota.TierCandidate
	if strings.TrimSpace(harness) != "" {
		defaults = quota.DefaultCandidatesForHarnessTier(harness, tier)
	} else {
		defaults = quota.DefaultCandidatesForTier(tier)
	}
	if len(defaults) == 0 {
		return nil
	}
	type key struct{ h, a, f string }
	seen := make(map[key]bool, len(defaults))
	templateByHF := make(map[string]quota.TierCandidate, len(defaults))
	for _, c := range defaults {
		seen[key{c.Harness, c.AccountID, c.ModelFamily}] = true
		templateByHF[c.Harness+"/"+c.ModelFamily] = c
	}
	out := make([]quota.TierCandidate, len(defaults))
	copy(out, defaults)
	for _, u := range store.Snapshot().Accounts {
		tmpl, ok := templateByHF[u.Harness+"/"+u.ModelFamily]
		if !ok {
			continue
		}
		k := key{u.Harness, u.AccountID, u.ModelFamily}
		if seen[k] {
			continue
		}
		seen[k] = true
		c := tmpl
		c.AccountID = u.AccountID
		out = append(out, c)
	}
	return out
}

func printQuotaStatus(w io.Writer, snap quota.UsageSnapshot) {
	if len(snap.Accounts) == 0 {
		fmt.Fprintln(w, "no usage limits recorded")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "HARNESS\tACCOUNT\tFAMILY\tSTATUS\tHEADROOM\tTOKENS\tCOST\tWINDOWS/COOLDOWN")
	for _, u := range snap.Accounts {
		var notes []string
		if !u.CooldownUntil.IsZero() {
			rem := time.Until(u.CooldownUntil).Truncate(time.Second)
			if rem < 0 {
				rem = 0
			}
			note := fmt.Sprintf("cooldown=%s", rem)
			if u.CooldownReason != "" {
				note += "(" + u.CooldownReason + ")"
			}
			notes = append(notes, note)
		}
		for _, win := range u.Windows {
			notes = append(notes, fmt.Sprintf("%s=%.0f%%", win.Name, win.Utilization*100))
		}
		if u.SoftTokenLimit > 0 {
			notes = append(notes, fmt.Sprintf("tokLimit=%d", u.SoftTokenLimit))
		}
		if u.SoftCostLimitUSD > 0 {
			notes = append(notes, fmt.Sprintf("costLimit=$%.2f", u.SoftCostLimitUSD))
		}
		detail := "-"
		if len(notes) > 0 {
			detail = strings.Join(notes, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.2f\t%d\t$%.4f\t%s\n",
			u.Harness, u.AccountID, u.ModelFamily, u.Status, u.Headroom, u.TotalTokens, u.CostUSD, detail)
	}
	_ = tw.Flush()
}
