package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"strings"

	"apex/internal/mcpserver"
)

func mcpCmd(dir string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageErr("mcp needs a verb: serve")
	}
	sub, args := args[0], args[1:]
	if sub == "-h" || sub == "--help" {
		return flag.ErrHelp
	}
	if sub != "serve" {
		return usageErr("unknown mcp verb %q", sub)
	}
	fs := flag.NewFlagSet("mcp serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	roleFlag := fs.String("role", mcpserver.RoleCoordinator, "")
	rootFlag := fs.String("root", "", "")
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil {
		return usageErr("%v", err)
	}
	if len(pos) != 0 {
		return usageErr("mcp serve takes no positional arguments, got %d", len(pos))
	}
	role, err := mcpserver.ValidateRole(*roleFlag)
	if err != nil {
		return usageErr("%v", err)
	}
	workDir := strings.TrimSpace(*rootFlag)
	if workDir == "" {
		workDir = dir
	}
	srv := &mcpserver.Server{
		WorkDir: workDir,
		Role:    role,
	}
	return srv.Serve(os.Stdin, stdout)
}
