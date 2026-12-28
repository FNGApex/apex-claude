package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"apex/internal/exit"
	"apex/internal/store"
)

// MachineConfig holds host-local (non-tracked) Apex settings such as dual-drive scratch directories and
// machine-wide hardware lease pool overrides. Stored at os.UserConfigDir()/apex/machine.json (or $APEX_MACHINE_CONFIG).
type MachineConfig struct {
	Version              int                        `json:"version"`
	ScratchDir           string                     `json:"scratchDir,omitempty"`
	ScratchEnv           map[string]string          `json:"scratchEnv,omitempty"`
	EnableUVCacheScratch bool                       `json:"enableUvCacheScratch,omitempty"`
	LeaseStateDir        string                     `json:"leaseStateDir,omitempty"`
	EnforceMaxRuntime    *bool                      `json:"enforceMaxRuntime,omitempty"`
	Pools                map[string]LeasePoolConfig `json:"pools,omitempty"`
}

// MachineConfigPath resolves the host-local machine config path.
func MachineConfigPath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("APEX_MACHINE_CONFIG")); env != "" {
		return ResolvePath("", env)
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "apex", "machine.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("cannot resolve machine config dir: %w", err)
	}
	return filepath.Join(home, ".config", "apex", "machine.json"), nil
}

// DefaultLeaseDir returns the non-roaming host directory for live lease lock/state files.
// Precedence: $APEX_LEASE_DIR, else Windows %LOCALAPPDATA%\apex\leases (os.UserCacheDir),
// Linux $XDG_STATE_HOME/apex/leases (fallback ~/.local/state/apex/leases), macOS Application Support.
func DefaultLeaseDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("APEX_LEASE_DIR")); env != "" {
		return ResolvePath("", env)
	}
	switch runtime.GOOS {
	case "windows":
		if dir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(dir) != "" {
			return filepath.Join(dir, "apex", "leases"), nil
		}
	case "linux":
		if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
			return filepath.Join(xdg, "apex", "leases"), nil
		}
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			return filepath.Join(home, ".local", "state", "apex", "leases"), nil
		}
	default:
		if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
			return filepath.Join(dir, "apex", "leases"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("cannot resolve lease state dir: %w", err)
	}
	return filepath.Join(home, ".apex", "leases"), nil
}

// ResolvedLeaseDir resolves the effective lease state directory with precedence:
// $APEX_LEASE_DIR > repo leases.stateDir > machine leaseStateDir > DefaultLeaseDir.
func ResolvedLeaseDir(root string, repoCfg *Config, machineCfg *MachineConfig) (string, error) {
	if env := strings.TrimSpace(os.Getenv("APEX_LEASE_DIR")); env != "" {
		return ResolvePath(root, env)
	}
	if repoCfg != nil && repoCfg.Leases != nil && strings.TrimSpace(repoCfg.Leases.StateDir) != "" {
		return ResolvePath(root, repoCfg.Leases.StateDir)
	}
	if machineCfg != nil && strings.TrimSpace(machineCfg.LeaseStateDir) != "" {
		return ResolvePath(root, machineCfg.LeaseStateDir)
	}
	return DefaultLeaseDir()
}

// ParseMachine strictly decodes and validates a MachineConfig JSON document.
func ParseMachine(data []byte) (*MachineConfig, error) {
	if len(data) > MaxConfigBytes {
		return nil, fmt.Errorf("%w: machine config exceeds %d bytes", exit.Corrupt, MaxConfigBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: machine config must be a JSON object", exit.Corrupt)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg MachineConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%w: invalid machine config JSON: %v", exit.Corrupt, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: machine config must contain a single JSON object", exit.Corrupt)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks version, directory fields, scratch env variable names, and pool definitions.
func (m *MachineConfig) Validate() error {
	if m == nil {
		return fmt.Errorf("%w: machine config is nil", exit.Corrupt)
	}
	if m.Version != CurrentVersion {
		return fmt.Errorf("%w: unsupported machine config version %d (want %d)", exit.Corrupt, m.Version, CurrentVersion)
	}
	if m.ScratchDir != "" {
		if err := validateDirField("scratchDir", m.ScratchDir); err != nil {
			return err
		}
	}
	if m.LeaseStateDir != "" {
		if err := validateDirField("leaseStateDir", m.LeaseStateDir); err != nil {
			return err
		}
	}
	for k, v := range m.ScratchEnv {
		if err := ValidateEnvVarAllowlistEntry(k); err != nil {
			return fmt.Errorf("scratchEnv.%s: %w", k, err)
		}
		if err := validateRelPattern("scratchEnv."+k, v); err != nil {
			return err
		}
	}
	return validateLeasePools("pools", m.Pools)
}

// LoadMachine loads and validates the host-local machine config. Missing files return (nil, path, nil).
func LoadMachine() (*MachineConfig, string, error) {
	p, err := MachineConfigPath()
	if err != nil {
		return nil, "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, p, nil
		}
		return nil, p, err
	}
	if !info.Mode().IsRegular() {
		return nil, p, fmt.Errorf("%w: machine config %s is not a regular file", exit.Corrupt, p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, p, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil {
		return nil, p, err
	}
	if len(data) > MaxConfigBytes {
		return nil, p, fmt.Errorf("%w: machine config %s exceeds %d bytes", exit.Corrupt, p, MaxConfigBytes)
	}
	cfg, err := ParseMachine(data)
	if err != nil {
		return nil, p, fmt.Errorf("%s: %w", p, err)
	}
	return cfg, p, nil
}

// SaveMachine validates and atomically writes cfg to MachineConfigPath().
func SaveMachine(cfg *MachineConfig) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("%w: machine config is nil", exit.Corrupt)
	}
	copyCfg := *cfg
	if copyCfg.Version == 0 {
		copyCfg.Version = CurrentVersion
	}
	if err := copyCfg.Validate(); err != nil {
		return "", err
	}
	cfg.Version = copyCfg.Version
	data, err := json.MarshalIndent(&copyCfg, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	p, err := MachineConfigPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := store.Write(dir, filepath.Base(p), data, os.Rename); err != nil {
		return "", err
	}
	return p, nil
}
