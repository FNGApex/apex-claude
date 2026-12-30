package swarm

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apex/internal/exit"
)

func TestHardwareToolRequestScope(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "watchdog.json")
	newWatchdog := func() *Watchdog {
		return NewWatchdog(DefaultWatchdogPolicy(), WithStatePath(path), WithClock(func() time.Time { return now }))
	}
	wd := newWatchdog()
	for _, req := range []HardwareToolRequest{
		{ToolName: "build", CommitSHA: "HEAD"},
		{ToolName: "build", ExpiresAt: "tomorrow"},
		{ToolName: "build", ExpiresAt: now.Add(-time.Second).Format(time.RFC3339)},
		{ToolName: "build", ExpiresAt: now.Format(time.RFC3339)},
	} {
		if _, err := wd.RequestTool(req); err == nil {
			t.Fatalf("accepted invalid request %+v", req)
		}
	}

	scope := HardwareToolRequest{
		ToolName:  "build",
		CommitSHA: strings.Repeat("ab", 20),
		ExpiresAt: now.Add(time.Minute).Format(time.RFC3339),
	}
	req, err := wd.RequestTool(scope)
	if err != nil {
		t.Fatal(err)
	}
	wd = newWatchdog()
	pending, err := wd.ListToolRequests(ToolRequestPending)
	if err != nil || len(pending) != 1 || pending[0].CommitSHA != scope.CommitSHA || pending[0].ExpiresAt != scope.ExpiresAt {
		t.Fatalf("persisted requests = %+v, err = %v", pending, err)
	}

	now = now.Add(time.Minute)
	if _, err := wd.DecideTool(req.ID, RoleHardwareWatchdog, ToolRequestApproved, ""); !errors.Is(err, exit.Transition) {
		t.Fatalf("approval at expiry returned %v", err)
	}
	decided, err := wd.DecideTool(req.ID, RoleHardwareWatchdog, ToolRequestRejected, "expired")
	if err != nil || decided.Status != ToolRequestRejected {
		t.Fatalf("could not reject expired request: %+v, %v", decided, err)
	}
}
