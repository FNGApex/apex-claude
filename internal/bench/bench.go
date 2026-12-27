// Package bench runs warmup-discarded command benchmarks and captures direct child user+kernel CPU time
// (GetProcessTimes on Windows, getrusage on Unix via os.ProcessState) so antivirus/Defender cold-read or I/O wait
// (wall >> cpu) is never misdiagnosed as a code regression.
package bench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// Options configures a benchmark run.
type Options struct {
	Dir     string
	Warmup  int
	Runs    int
	Timeout time.Duration
	Cmd     []string
}

// Sample is one timed execution (warmup or recorded run).
type Sample struct {
	Run        int      `json:"run"`
	Warmup     bool     `json:"warmup,omitempty"`
	ExitCode   int      `json:"exit_code"`
	TimedOut   bool     `json:"timed_out,omitempty"`
	WallMS     float64  `json:"wall_ms"`
	CPUMS      *float64 `json:"cpu_ms"`
	UserMS     *float64 `json:"user_ms"`
	KernelMS   *float64 `json:"kernel_ms"`
	WaitRatio  *float64 `json:"wait_ratio"`
	StderrLine string   `json:"stderr_preview,omitempty"`
}

// Report summarizes warmup-discarded benchmark medians and wait ratio.
type Report struct {
	Command           []string `json:"command"`
	Dir               string   `json:"dir"`
	WarmupRuns        int      `json:"warmup_runs"`
	Runs              int      `json:"runs"`
	OK                bool     `json:"ok"`
	ExitCodes         []int    `json:"exit_codes"`
	MinMS             float64  `json:"min_ms"`
	MedianMS          float64  `json:"median_ms"`
	MeanMS            float64  `json:"mean_ms"`
	MaxMS             float64  `json:"max_ms"`
	MedianCPUMS       *float64 `json:"median_cpu_ms"`
	WaitRatio         *float64 `json:"wait_ratio"`
	HighWaitWarning   bool     `json:"high_wait_warning,omitempty"`
	WarmupSamples     []Sample `json:"warmup_samples,omitempty"`
	Samples           []Sample `json:"samples"`
	Notice            string   `json:"notice"`
}

// Run executes opts.Warmup discarded runs followed by opts.Runs recorded runs and computes wall/CPU medians.
func Run(opts Options) (*Report, error) {
	if len(opts.Cmd) == 0 {
		return nil, errors.New("bench requires a command after --")
	}
	if opts.Runs < 1 {
		return nil, errors.New("--runs must be >= 1")
	}
	if opts.Warmup < 0 {
		return nil, errors.New("--warmup must be >= 0")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	rep := &Report{
		Command:    opts.Cmd,
		Dir:        opts.Dir,
		WarmupRuns: opts.Warmup,
		Runs:       opts.Runs,
		OK:         true,
		Notice:     "CPU time is direct child user+kernel CPU; wait_ratio > 2.0 flags AV/Defender scanning, I/O contention, or child subprocesses. Never automate antivirus exclusions.",
	}
	for i := 1; i <= opts.Warmup; i++ {
		rep.WarmupSamples = append(rep.WarmupSamples, runOnce(opts.Dir, opts.Cmd, timeout, i, true))
	}

	walls := make([]float64, 0, opts.Runs)
	cpus := make([]float64, 0, opts.Runs)
	var wallSum float64
	for i := 1; i <= opts.Runs; i++ {
		s := runOnce(opts.Dir, opts.Cmd, timeout, i, false)
		rep.Samples = append(rep.Samples, s)
		rep.ExitCodes = append(rep.ExitCodes, s.ExitCode)
		if s.ExitCode != 0 || s.TimedOut {
			rep.OK = false
		}
		walls = append(walls, s.WallMS)
		wallSum += s.WallMS
		if s.CPUMS != nil {
			cpus = append(cpus, *s.CPUMS)
		}
	}

	sortedWalls := append([]float64(nil), walls...)
	sort.Float64s(sortedWalls)
	rep.MinMS = round2(sortedWalls[0])
	rep.MaxMS = round2(sortedWalls[len(sortedWalls)-1])
	rep.MeanMS = round2(wallSum / float64(len(walls)))
	rep.MedianMS = round2(median(sortedWalls))

	if len(cpus) > 0 {
		sort.Float64s(cpus)
		mc := round2(median(cpus))
		rep.MedianCPUMS = &mc
		if mc > 0 {
			wr := round2(rep.MedianMS / mc)
			rep.WaitRatio = &wr
			if wr > 2.0 {
				rep.HighWaitWarning = true
			}
		}
	}
	return rep, nil
}

func runOnce(dir string, argv []string, timeout time.Duration, idx int, warmup bool) Sample {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	t0 := time.Now()
	err := cmd.Run()
	wallMS := round2(float64(time.Since(t0).Microseconds()) / 1000.0)

	s := Sample{
		Run:    idx,
		Warmup: warmup,
		WallMS: wallMS,
	}
	if ctx.Err() == context.DeadlineExceeded {
		s.TimedOut = true
		s.ExitCode = -1
		s.StderrLine = fmt.Sprintf("timed out after %s", timeout)
	} else if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			s.ExitCode = ee.ExitCode()
		} else {
			s.ExitCode = -1
		}
	}
	if s.StderrLine == "" {
		if first, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); first != "" {
			s.StderrLine = first
		}
	}
	if ps := cmd.ProcessState; ps != nil {
		u := round2(float64(ps.UserTime().Microseconds()) / 1000.0)
		k := round2(float64(ps.SystemTime().Microseconds()) / 1000.0)
		c := round2(u + k)
		s.UserMS = &u
		s.KernelMS = &k
		s.CPUMS = &c
		if c > 0 {
			wr := round2(wallMS / c)
			s.WaitRatio = &wr
		}
	}
	return s
}

func median(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2.0
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
