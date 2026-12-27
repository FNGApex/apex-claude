package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"apex/internal/globalstore"
)

func stateCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("state needs a verb: path, init, status, or sync")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("state "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	var remote, branch, project, message *string
	var noPull, noPush *bool
	switch sub {
	case "path":
		project = fs.String("project", "", "")
	case "init":
		remote = fs.String("remote", "", "")
		branch = fs.String("branch", globalstore.DefaultBranch, "")
	case "status":
	case "sync":
		message = fs.String("message", "", "")
		noPull = fs.Bool("no-pull", false, "")
		noPush = fs.Bool("no-push", false, "")
	default:
		return usageErr("unknown state verb %q", sub)
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != 0 {
		return usageErr("state %s takes no positional arguments, got %d", sub, len(pos))
	}

	switch sub {
	case "path":
		dir, err := globalstore.Dir()
		if err != nil {
			return err
		}
		projDir := ""
		if strings.TrimSpace(*project) != "" {
			projDir, err = globalstore.ProjectStateDir(*project)
			if err != nil {
				return err
			}
		}
		notesPath, _ := globalstore.NotesPath("")
		toolboxDir, _ := globalstore.ToolboxDir()
		if *asJSON {
			return printJSON(stdout, map[string]any{
				"dir":        dir,
				"notesPath":  notesPath,
				"toolboxDir": toolboxDir,
				"projectDir": projDir,
			})
		}
		if projDir != "" {
			fmt.Fprintln(stdout, projDir)
			return nil
		}
		fmt.Fprintln(stdout, dir)
		return nil
	case "init":
		res, err := globalstore.Init(*remote, *branch)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		fmt.Fprintf(stdout, "store:   %s\nbranch:  %s\nnotes:   %s\ntoolbox: %s\n", res.Dir, res.Branch, res.NotesPath, res.Toolbox)
		if res.Remote != "" {
			fmt.Fprintf(stdout, "remote:  %s\n", res.Remote)
		}
		return nil
	case "status":
		st, err := globalstore.Status()
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, st)
		}
		fmt.Fprintf(stdout, "store:    %s\nexists:   %v\ngit:      %v\n", st.Dir, st.Exists, st.GitRepo)
		if st.Branch != "" {
			fmt.Fprintf(stdout, "branch:   %s\n", st.Branch)
		}
		if st.Remote != "" {
			fmt.Fprintf(stdout, "remote:   %s\n", st.Remote)
		}
		fmt.Fprintf(stdout, "dirty:    %d\nahead:    %d\nbehind:   %d\nprojects: %s\n",
			len(st.DirtyFiles), st.Ahead, st.Behind, strings.Join(st.Projects, ", "))
		return nil
	case "sync":
		res, err := globalstore.Sync(globalstore.SyncOptions{
			Message: *message,
			NoPull:  *noPull,
			NoPush:  *noPush,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, res)
		}
		fmt.Fprintf(stdout, "store: %s (branch=%s committed=%v pulled=%v pushed=%v)\n",
			res.Dir, res.Branch, res.Committed, res.Pulled, res.Pushed)
		return nil
	}
	return nil
}

func notesCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("notes needs a verb: path, show, append, or set")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("notes "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", globalstore.DefaultNotesFile, "")
	asJSON := fs.Bool("json", false, "")
	var fromStdin *bool
	if sub == "set" {
		fromStdin = fs.Bool("stdin", false, "")
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}

	switch sub {
	case "path":
		if len(pos) != 0 {
			return usageErr("notes path takes no positional arguments")
		}
		p, err := globalstore.NotesPath(*file)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, map[string]string{"path": p})
		}
		fmt.Fprintln(stdout, p)
		return nil
	case "show":
		if len(pos) != 0 {
			return usageErr("notes show takes no positional arguments")
		}
		p, content, err := globalstore.ReadNotes(*file)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, map[string]string{"path": p, "content": content})
		}
		fmt.Fprint(stdout, content)
		return nil
	case "append":
		if len(pos) < 1 {
			return usageErr("notes append requires a note line")
		}
		p, err := globalstore.AppendNote(*file, strings.Join(pos, " "))
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, map[string]string{"path": p})
		}
		fmt.Fprintln(stdout, p)
		return nil
	case "set":
		var text string
		if *fromStdin {
			if len(pos) != 0 {
				return usageErr("notes set: pass text or --stdin, not both")
			}
			b, rErr := io.ReadAll(os.Stdin)
			if rErr != nil {
				return rErr
			}
			text = string(b)
		} else if len(pos) == 1 {
			text = pos[0]
		} else {
			return usageErr("notes set requires text or --stdin")
		}
		p, err := globalstore.SetNotes(*file, text)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(stdout, map[string]string{"path": p})
		}
		fmt.Fprintln(stdout, p)
		return nil
	default:
		return usageErr("unknown notes verb %q", sub)
	}
}
