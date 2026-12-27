package bench

import (
	"runtime"
	"testing"
	"time"
)

func TestBenchWarmupAndMedians(t *testing.T) {
	var cmd []string
	if runtime.GOOS == "windows" {
		cmd = []string{"git", "--version"}
	} else {
		cmd = []string{"git", "--version"}
	}
	rep, err := Run(Options{
		Dir:     t.TempDir(),
		Warmup:  1,
		Runs:    3,
		Timeout: 15 * time.Second,
		Cmd:     cmd,
	})
	if err != nil {
		t.Fatalf("bench.Run: %v", err)
	}
	if !rep.OK || len(rep.WarmupSamples) != 1 || len(rep.Samples) != 3 || rep.MedianMS <= 0 {
		t.Fatalf("unexpected bench report: %+v", rep)
	}
	if rep.MedianCPUMS == nil {
		t.Fatalf("expected non-nil MedianCPUMS from ProcessState")
	}
}
