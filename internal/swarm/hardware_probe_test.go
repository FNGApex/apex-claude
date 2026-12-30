package swarm

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	slowNvidiaArg   = "--query-gpu="
	slowNvidiaDelay = 1400 * time.Millisecond
)

// The test binary doubles as a slow nvidia-smi. It is selected by arguments
// because Unix probes run with a scrubbed environment, and in init so the flag
// package never sees them.
func init() {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], slowNvidiaArg) {
		time.Sleep(slowNvidiaDelay)
		fmt.Println("0, Fake RTX, 11264, 11000, 3, 41, 550.54")
		os.Exit(0)
	}
}

func TestLiveHardwareKeepsSlowGPU(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	orig := nvidiaProbePath
	nvidiaProbePath = func() string { return exe }
	t.Cleanup(func() { nvidiaProbePath = orig })

	start := time.Now()
	gpus, _ := liveHardware()
	if len(gpus) != 1 || gpus[0].Name != "Fake RTX" || gpus[0].VRAMTotalMB != 11264 {
		t.Fatalf("slow GPU probe lost the GPU: %+v", gpus)
	}
	if elapsed := time.Since(start); elapsed < slowNvidiaDelay {
		t.Fatalf("fake probe did not run slowly: %v", elapsed)
	}
}
