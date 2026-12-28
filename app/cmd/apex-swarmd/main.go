// Command apex-swarmd is ApexCode's standalone, persistent, TUI-agnostic helper
// daemon that hosts cross-ACP swarms across TUI disconnects and restarts.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"apex/app/internal/acp"
	"apex/app/internal/shell"
	"apex/app/internal/swarmd"
	"apex/internal/swarm"
)

var version = "0.1.0-dev"

func main() {
	acp.ScrubAmbientAPIKeyEnv()

	defaultState := strings.TrimSpace(os.Getenv("APEX_STATE_DIR"))
	if defaultState == "" {
		defaultState = strings.TrimSpace(os.Getenv("APEXCODE_STATE_DIR"))
	}
	if defaultState == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			defaultState = filepath.Join(home, ".apex")
		} else {
			defaultState = ".apex"
		}
	}

	stateDir := flag.String("state-dir", defaultState, "state directory for swarm data and swarmd.json")
	listen := flag.String("listen", "127.0.0.1:0", "loopback listen address")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	harnesses := shell.NewHarnessManager(*stateDir, nil)
	factory := swarmd.ACPSessionFactory{
		ResolveLaunch: harnesses.ResolveLaunch,
	}

	d, err := swarmd.New(swarmd.Config{
		StateDir:       *stateDir,
		ListenAddr:     *listen,
		Version:        version,
		SessionFactory: factory,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "apex-swarmd: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := d.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "apex-swarmd: start: %v\n", err)
		os.Exit(1)
	}

	if err := swarm.WriteDaemonInfo(*stateDir, d.Info()); err != nil {
		_ = d.Close()
		fmt.Fprintf(os.Stderr, "apex-swarmd: write swarmd.json: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = swarm.RemoveDaemonInfo(*stateDir)
	}()

	<-ctx.Done()
	_ = d.Close()
}
