// Command apex-swarmd is ApexCode's standalone, persistent, TUI-agnostic helper
// daemon that hosts cross-ACP swarms across TUI disconnects and restarts.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"apex/app/internal/acp"
	"apex/app/internal/shell"
	"apex/app/internal/swarmd"
	"apex/internal/store"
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

	opts, err := parseOptions(os.Args[1:], defaultState)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "apex-swarmd: %v\n", err)
		os.Exit(2)
	}
	if opts.showVersion {
		fmt.Println(version)
		return
	}

	harnesses := shell.NewHarnessManager(opts.cfg.StateDir, nil)
	opts.cfg.SessionFactory = swarmd.ACPSessionFactory{ResolveLaunch: harnesses.ResolveAccountLaunch}
	opts.cfg.HarnessHost = shell.NewHarnessLogins(harnesses)
	opts.cfg.HarnessesProvider = func() []map[string]any {
		return installedHarnesses(harnesses.ListHarnesses())
	}

	d, err := swarmd.New(opts.cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "apex-swarmd: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var pairing io.Writer
	if opts.printPairing {
		pairing = os.Stdout
	}
	if err := serve(ctx, d, opts.cfg.StateDir, pairing); err != nil {
		fmt.Fprintf(os.Stderr, "apex-swarmd: %v\n", err)
		os.Exit(1)
	}
}

// daemon is the part of *swarmd.Daemon that serve drives.
type daemon interface {
	Start(context.Context) error
	Info() swarm.DaemonInfo
	Close() error
}

// serve runs d until ctx ends, advertising it in swarmd.json meanwhile. When pairing is not nil, the pairing secret is
// printed to it. A daemon that fails to start, such as a second one on stateDir, leaves swarmd.json alone.
func serve(ctx context.Context, d daemon, stateDir string, pairing io.Writer) error {
	if err := d.Start(ctx); err != nil {
		return fmt.Errorf("start with state directory %s: %w", stateDir, err)
	}
	info := d.Info()
	if err := swarm.WriteDaemonInfo(stateDir, info); err != nil {
		return errors.Join(fmt.Errorf("write swarmd.json: %w", err), d.Close())
	}
	if pairing != nil {
		if err := writePairing(pairing, info); err != nil {
			fmt.Fprintf(os.Stderr, "apex-swarmd: print pairing: %v\n", err)
		}
	}

	<-ctx.Done()
	// Close releases the state directory, after which a successor may start, and it can be slow: withdraw first.
	err := swarm.RemoveDaemonInfoIf(stateDir, info.PID, info.Token)
	if err != nil {
		err = fmt.Errorf("remove swarmd.json: %w", err)
	}
	return errors.Join(err, d.Close())
}

type options struct {
	cfg                       swarmd.Config
	showVersion, printPairing bool
}

func parseOptions(args []string, defaultState string) (options, error) {
	var opts options
	cfg := &opts.cfg
	cfg.Version = version
	fs := flag.NewFlagSet("apex-swarmd", flag.ContinueOnError)
	fs.StringVar(&cfg.StateDir, "state-dir", defaultState, "state directory for swarm data and swarmd.json")
	fs.Func("repo", "absolute repository path approved for bundle transfers (repeatable, first is default)", func(path string) error {
		if len(cfg.ApprovedRepoPaths) == 0 {
			cfg.DefaultRepoPath = path
		}
		cfg.ApprovedRepoPaths = append(cfg.ApprovedRepoPaths, path)
		return nil
	})
	fs.StringVar(&cfg.ListenAddr, "listen", "127.0.0.1:0", "listen address (overrides --lan default)")
	lan := fs.Bool("lan", false, "listen on all interfaces and persist a pairing token")
	port := fs.Int("port", 48910, "LAN port unless --listen is set")
	fs.StringVar(&cfg.AdvertiseURL, "advertise-url", "", "advertised HTTP(S) base URL")
	token := fs.String("token", "", "bearer token (prefer --token-file)")
	tokenFile := fs.String("token-file", "", "read bearer token from file")
	fs.BoolVar(&cfg.AllowPublic, "allow-public", false, "allow public peers on /rpc and /events")
	fs.DurationVar(&cfg.DefaultAutoSleep, "auto-sleep", 0, "default idle time before sleep (e.g. 30m)")
	fs.BoolVar(&opts.printPairing, "print-pairing", false, "print pairing URL and secret token to stdout")
	fs.BoolVar(&opts.showVersion, "version", false, "print version and exit")
	if err := fs.Parse(args); err != nil || opts.showVersion {
		return opts, err
	}
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if fs.NArg() != 0 || strings.TrimSpace(cfg.StateDir) == "" || strings.TrimSpace(cfg.ListenAddr) == "" {
		return opts, errors.New("expected flags only and nonempty --state-dir and --listen")
	}
	if cfg.DefaultAutoSleep < 0 {
		return opts, errors.New("--auto-sleep cannot be negative")
	}
	if *lan {
		cfg.NetworkMode = "lan"
		if !set["listen"] {
			if *port < 0 || *port > 65535 {
				return opts, errors.New("--port must be between 0 and 65535")
			}
			cfg.ListenAddr = fmt.Sprintf("0.0.0.0:%d", *port)
		}
	}
	if cfg.AdvertiseURL != "" {
		base, err := swarm.ValidateHostURL(cfg.AdvertiseURL)
		if err != nil {
			return opts, err
		}
		cfg.AdvertiseURL = base
	}
	switch {
	case set["token"] && set["token-file"]:
		return opts, errors.New("choose only one of --token and --token-file")
	case set["token-file"]:
		data, err := os.ReadFile(*tokenFile)
		if err != nil {
			return opts, err
		}
		cfg.Token = strings.TrimSpace(string(data))
	case set["token"]:
		cfg.Token = strings.TrimSpace(*token)
	case *lan:
		var err error
		cfg.Token, err = lanToken(cfg.StateDir)
		if err != nil {
			return opts, err
		}
	default:
		return opts, nil // The daemon creates an ephemeral token.
	}
	if cfg.Token == "" || strings.ContainsFunc(cfg.Token, unicode.IsSpace) || strings.ContainsFunc(cfg.Token, unicode.IsControl) {
		return opts, errors.New("expected a nonempty bearer token without whitespace or control characters")
	}
	return opts, nil
}

// lanToken returns the pairing token kept in <dir>/swarmd.token, creating it on first use. Concurrent starts get the same
// token.
func lanToken(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Without this, two starts could each find no token and write their own.
	lock, err := store.Lock(store.LockPath(dir, "swarmd-token"), 10*time.Second)
	if err != nil {
		return "", err
	}
	defer lock.Release()

	path := filepath.Join(dir, "swarmd.token")
	switch info, err := os.Lstat(path); {
	case err == nil:
		if !info.Mode().IsRegular() {
			return "", errors.New("swarmd.token must be a regular file")
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return "", err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		// An empty file is what an older daemon left if it crashed while creating the token.
		if len(data) == 0 {
			break
		}
		token := strings.TrimSpace(string(data))
		if b, err := hex.DecodeString(token); err != nil || len(b) != 32 {
			return "", errors.New("invalid swarmd.token: expected a 256-bit hex token")
		}
		return token, nil
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	var entropy [32]byte
	rand.Read(entropy[:])
	token := hex.EncodeToString(entropy[:])
	// A synced 0600 temporary file is renamed into place, so a crash cannot leave a partial token.
	if err := swarm.WriteFileAtomic(path, []byte(token+"\n")); err != nil {
		return "", err
	}
	return token, nil
}

func writePairing(w io.Writer, info swarm.DaemonInfo) error {
	base := info.AdvertiseURL
	if base == "" {
		base = info.URL
	}
	return json.NewEncoder(w).Encode(map[string]string{"url": base, "token": info.Token})
}

func installedHarnesses(statuses []shell.ManagedHarnessStatus) []map[string]any {
	out := make([]map[string]any, 0)
	for _, h := range statuses {
		if !h.Installed {
			continue
		}
		accounts := make([]map[string]any, 0, len(h.Accounts))
		for _, a := range h.Accounts {
			accounts = append(accounts, map[string]any{
				"id": a.ID, "label": a.Label, "active": a.Active, "authStatus": a.AuthStatus,
			})
		}
		out = append(out, map[string]any{
			"id": h.ID, "name": h.Name, "installed": h.Installed, "version": h.Version,
			"activeAccountId": h.ActiveAccountID, "accounts": accounts,
		})
	}
	return out
}
