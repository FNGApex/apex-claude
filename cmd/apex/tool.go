package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"apex/internal/repo"
	"apex/internal/toolbox"
)

func toolCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("tool needs a verb: list, status, promote, pin, or sync")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("tool "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	var name, desc, tagsCSV *string
	var force, clearPin *bool
	switch sub {
	case "list", "status", "sync":
	case "promote":
		name = fs.String("name", "", "")
		desc = fs.String("description", "", "")
		tagsCSV = fs.String("tag", "", "")
		force = fs.Bool("force", false, "")
	case "pin":
		clearPin = fs.Bool("clear", false, "")
	default:
		return usageErr("unknown tool verb %q", sub)
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	root, _ := repo.Main(dir)
	if root == "" {
		root = dir
	}

	switch sub {
	case "list":
		if len(pos) != 0 {
			return usageErr("tool list takes no arguments")
		}
		list, err := toolbox.List(root)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, list)
		}
		for _, sk := range list {
			fmt.Fprintf(stdout, "%-24s  %-12s  %s\n", sk.Ref(), sk.Kind, sk.Description)
		}
		fmt.Fprintf(stdout, "%d toolbox skill(s)\n", len(list))
		return nil

	case "status":
		if len(pos) != 0 {
			return usageErr("tool status takes no arguments")
		}
		st, err := toolbox.Status(root)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, st)
		}
		fmt.Fprintf(stdout, "toolbox: %s\nexists:  %v\n", st.Dir, st.Exists)
		if st.HeadSHA != "" {
			fmt.Fprintf(stdout, "head:    %s\n", st.HeadSHA)
		}
		if st.Pinned != "" {
			fmt.Fprintf(stdout, "pinned:  %s (drifted=%v)\n", st.Pinned, st.Drifted)
		}
		fmt.Fprintf(stdout, "tools:   %s\n", strings.Join(st.Tools, ", "))
		return nil

	case "promote":
		if len(pos) != 1 {
			return usageErr("tool promote requires <path>")
		}
		var tags []string
		for _, t := range strings.Split(*tagsCSV, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
		res, err := toolbox.Promote(root, toolbox.PromoteOptions{
			SrcPath:     pos[0],
			Name:        *name,
			Description: *desc,
			Tags:        tags,
			Force:       *force,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		fmt.Fprintf(stdout, "promoted %s -> %s (%d files, skill=%s)\n", res.Name, res.DestDir, res.CopiedFiles, res.SkillPath)
		return nil

	case "pin":
		if len(pos) > 1 {
			return usageErr("tool pin takes at most 1 ref argument")
		}
		ref := ""
		if len(pos) == 1 {
			ref = pos[0]
		}
		res, err := toolbox.Pin(root, ref, *clearPin)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		if res.Pinned == "" {
			fmt.Fprintf(stdout, "cleared toolbox pin in %s\n", res.ConfigPath)
		} else {
			fmt.Fprintf(stdout, "pinned toolbox to %s in %s\n", res.Pinned, res.ConfigPath)
		}
		return nil

	case "sync":
		if len(pos) != 0 {
			return usageErr("tool sync takes no arguments")
		}
		res, err := toolbox.Sync(root)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		fmt.Fprintf(stdout, "toolbox: %s (pulled=%v head=%s drifted=%v)\n", res.Dir, res.Pulled, res.HeadSHA, res.Drifted)
		return nil
	}
	return nil
}
