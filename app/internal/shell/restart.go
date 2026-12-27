package shell

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// EventAppRestartQueued is emitted when a clean app restart has been scheduled so the UI can show a brief notice.
const EventAppRestartQueued = "app:restart-queued"

const (
	defaultRestartDelayMs      = 1200
	maxRestartDelayMs          = 30000
	defaultRelaunchSettleDelay = 350 * time.Millisecond

	// Windows process creation flags for a detached, windowless relaunch helper.
	winCreateNoWindow          uint32 = 0x08000000
	winCreateNewProcessGroup   uint32 = 0x00000200
	winCreateBreakawayFromJob  uint32 = 0x01000000
)

// RestartQueuedEvent is the payload emitted on EventAppRestartQueued.
type RestartQueuedEvent struct {
	Reason  string `json:"reason,omitempty"`
	DelayMs int    `json:"delayMs"`
	ExePath string `json:"exePath"`
}

// RestartResult reports the outcome of AppService.RequestRestart.
type RestartResult struct {
	Scheduled        bool   `json:"scheduled"`
	AlreadyScheduled bool   `json:"alreadyScheduled,omitempty"`
	Reason           string `json:"reason,omitempty"`
	DelayMs          int    `json:"delayMs"`
	ExePath          string `json:"exePath"`
}

// RestartLauncher schedules the detached OS relaunch helper process. Injectable for unit tests.
type RestartLauncher func(exePath string, args []string, parentPID int, delay time.Duration) error

// RestartCoordinator coordinates idempotent, delayed clean restarts for an AppService.
type RestartCoordinator struct {
	mu         sync.Mutex
	scheduled  bool
	lastResult RestartResult
	quitFn     func()
	launcher   RestartLauncher
	exePathFn  func() (string, error)
	argsFn     func() []string
	pidFn      func() int
	timer      *time.Timer
}

// NewRestartCoordinator creates a RestartCoordinator using default OS process helpers.
func NewRestartCoordinator() *RestartCoordinator {
	return &RestartCoordinator{
		launcher:  ScheduleAppRestart,
		exePathFn: os.Executable,
		argsFn: func() []string {
			if len(os.Args) <= 1 {
				return nil
			}
			out := make([]string, len(os.Args)-1)
			copy(out, os.Args[1:])
			return out
		},
		pidFn: os.Getpid,
	}
}

var (
	restartCoordsMu sync.Mutex
	restartCoords   = map[*AppService]*RestartCoordinator{}
)

func (s *AppService) restartCoordinator() *RestartCoordinator {
	restartCoordsMu.Lock()
	defer restartCoordsMu.Unlock()
	if c, ok := restartCoords[s]; ok {
		return c
	}
	c := NewRestartCoordinator()
	restartCoords[s] = c
	return c
}

// SetQuitFunc registers an explicit host Quit callback used by RequestRestart after the delay elapses.
// When unset, RequestRestart falls back to AppService.QuitApp() (which invokes WindowController.Quit on emitter).
func (s *AppService) SetQuitFunc(fn func()) {
	if s == nil {
		return
	}
	c := s.restartCoordinator()
	c.mu.Lock()
	c.quitFn = fn
	c.mu.Unlock()
}

// SetRestartLauncher overrides the OS relauncher function on this AppService (primarily for unit tests).
func (s *AppService) SetRestartLauncher(fn RestartLauncher) {
	if s == nil {
		return
	}
	c := s.restartCoordinator()
	c.mu.Lock()
	if fn == nil {
		c.launcher = ScheduleAppRestart
	} else {
		c.launcher = fn
	}
	c.mu.Unlock()
}

// RequestRestart queues a clean hot-swap restart of ApexCode:
//  1. Emits EventAppRestartQueued so the UI can show a brief notice.
//  2. Spawns a detached OS relauncher that waits for the current process to exit and relaunches the binary.
//  3. Schedules the host Quit() callback after delayMs (default 1200ms) so in-flight RPC/MCP responses finish cleanly.
//
// Subsequent calls while a restart is already queued are idempotent and return AlreadyScheduled: true.
func (s *AppService) RequestRestart(reason string, delayMs int) (RestartResult, error) {
	if s == nil {
		return RestartResult{}, errors.New("app service is not available")
	}

	reason = strings.TrimSpace(reason)
	if delayMs <= 0 {
		delayMs = defaultRestartDelayMs
	}
	if delayMs > maxRestartDelayMs {
		delayMs = maxRestartDelayMs
	}

	c := s.restartCoordinator()
	c.mu.Lock()
	if c.scheduled {
		res := c.lastResult
		res.AlreadyScheduled = true
		c.mu.Unlock()
		return res, nil
	}

	exePath, err := c.exePathFn()
	if err != nil {
		c.mu.Unlock()
		return RestartResult{}, fmt.Errorf("resolve executable path: %w", err)
	}
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		c.mu.Unlock()
		return RestartResult{}, errors.New("resolved executable path is empty")
	}

	args := c.argsFn()
	pid := c.pidFn()
	launcher := c.launcher
	if launcher == nil {
		launcher = ScheduleAppRestart
	}

	if err := launcher(exePath, args, pid, defaultRelaunchSettleDelay); err != nil {
		c.mu.Unlock()
		return RestartResult{}, fmt.Errorf("schedule app relaunch: %w", err)
	}

	res := RestartResult{
		Scheduled: true,
		Reason:    reason,
		DelayMs:   delayMs,
		ExePath:   exePath,
	}
	c.scheduled = true
	c.lastResult = res

	quitFn := c.quitFn
	if quitFn == nil {
		quitFn = s.QuitApp
	}
	c.timer = time.AfterFunc(time.Duration(delayMs)*time.Millisecond, quitFn)
	c.mu.Unlock()

	if s.emitter != nil {
		s.emitter.Emit(EventAppRestartQueued, RestartQueuedEvent{
			Reason:  reason,
			DelayMs: delayMs,
			ExePath: exePath,
		})
	}

	return res, nil
}

// ScheduleAppRestart spawns a completely detached helper process that waits for parentPID to exit
// (up to 15 seconds), waits delay (default 350ms) for file locks/CEF shutdown to clear, and then
// launches exePath with args.
func ScheduleAppRestart(exePath string, args []string, parentPID int, delay time.Duration) error {
	exePath = strings.TrimSpace(exePath)
	if exePath == "" {
		return errors.New("exePath is required")
	}
	if delay <= 0 {
		delay = defaultRelaunchSettleDelay
	}

	if runtime.GOOS == "windows" {
		shellPath := findWindowsPowerShell()
		cmd := buildWindowsRestartCommand(shellPath, exePath, args, parentPID, delay)
		configureDetachedRestartProc(cmd, true)
		if err := cmd.Start(); err != nil {
			// Fallback without CREATE_BREAKAWAY_FROM_JOB when the current process runs inside a restricted Job Object.
			cmd = buildWindowsRestartCommand(shellPath, exePath, args, parentPID, delay)
			configureDetachedRestartProc(cmd, false)
			if err2 := cmd.Start(); err2 != nil {
				return fmt.Errorf("start windows restart helper: %w (initial attempt: %v)", err2, err)
			}
		}
		if cmd.Process != nil {
			_ = cmd.Process.Release()
		}
		return nil
	}

	cmd := buildUnixRestartCommand(exePath, args, parentPID, delay)
	configureDetachedRestartProc(cmd, false)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start unix restart helper: %w", err)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return nil
}

func findWindowsPowerShell() string {
	if p, err := exec.LookPath("pwsh"); err == nil && p != "" {
		return p
	}
	if p, err := exec.LookPath("powershell"); err == nil && p != "" {
		return p
	}
	return "powershell.exe"
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func buildWindowsRestartCommand(shellPath, exePath string, args []string, parentPID int, settleDelay time.Duration) *exec.Cmd {
	if settleDelay <= 0 {
		settleDelay = defaultRelaunchSettleDelay
	}
	settleMs := int(settleDelay / time.Millisecond)
	if settleMs < 1 {
		settleMs = 1
	}

	var startCmd strings.Builder
	startCmd.WriteString("Start-Process -FilePath ")
	startCmd.WriteString(psSingleQuote(exePath))
	if len(args) > 0 {
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = psSingleQuote(a)
		}
		startCmd.WriteString(" -ArgumentList @(")
		startCmd.WriteString(strings.Join(quoted, ", "))
		startCmd.WriteString(")")
	}

	script := fmt.Sprintf(
		"$ErrorActionPreference = 'SilentlyContinue'; "+
			"$pidToWait = %d; "+
			"$deadline = [DateTime]::UtcNow.AddSeconds(15); "+
			"while ($pidToWait -gt 0 -and [DateTime]::UtcNow -lt $deadline) { "+
			"if (-not (Get-Process -Id $pidToWait -ErrorAction SilentlyContinue)) { break }; "+
			"Start-Sleep -Milliseconds 150 "+
			"}; "+
			"Start-Sleep -Milliseconds %d; "+
			"%s",
		parentPID,
		settleMs,
		startCmd.String(),
	)

	cmd := exec.Command(shellPath, "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd
}

func buildUnixRestartCommand(exePath string, args []string, parentPID int, settleDelay time.Duration) *exec.Cmd {
	if settleDelay <= 0 {
		settleDelay = defaultRelaunchSettleDelay
	}
	delaySec := strconv.FormatFloat(settleDelay.Seconds(), 'f', 3, 64)
	script := fmt.Sprintf(
		"pid=%d; "+
			"if [ \"$pid\" -gt 0 ]; then "+
			"i=0; while [ \"$i\" -lt 100 ] && kill -0 \"$pid\" 2>/dev/null; do sleep 0.15; i=$((i + 1)); done; "+
			"fi; "+
			"sleep %s; "+
			"exec \"$@\" >/dev/null 2>&1",
		parentPID,
		delaySec,
	)

	cmdArgs := make([]string, 0, 3+len(args))
	cmdArgs = append(cmdArgs, "-c", script, "_", exePath)
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.Command("/bin/sh", cmdArgs...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd
}

// configureDetachedRestartProc sets OS-appropriate detachment fields on syscall.SysProcAttr
// without requiring separate per-OS files.
func configureDetachedRestartProc(cmd *exec.Cmd, breakaway bool) {
	attr := &syscall.SysProcAttr{}
	v := reflect.ValueOf(attr).Elem()
	if runtime.GOOS == "windows" {
		if f := v.FieldByName("HideWindow"); f.IsValid() && f.CanSet() && f.Kind() == reflect.Bool {
			f.SetBool(true)
		}
		if f := v.FieldByName("CreationFlags"); f.IsValid() && f.CanSet() && f.Kind() == reflect.Uint32 {
			flags := winCreateNoWindow | winCreateNewProcessGroup
			if breakaway {
				flags |= winCreateBreakawayFromJob
			}
			f.SetUint(uint64(flags))
		}
	} else {
		if f := v.FieldByName("Setsid"); f.IsValid() && f.CanSet() && f.Kind() == reflect.Bool {
			f.SetBool(true)
		}
	}
	cmd.SysProcAttr = attr
}
