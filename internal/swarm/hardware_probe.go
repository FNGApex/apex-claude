package swarm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LiveHardwareProbeTimeout bounds one GPU and process sample. A cold nvidia-smi
// without persistence mode can take over 1.5s. Callers that time out a remote
// hardware read must allow more than this.
const LiveHardwareProbeTimeout = 4 * time.Second

// nvidiaProbePath lets tests substitute a fake nvidia-smi.
var nvidiaProbePath = nvidiaPath

// Hide bytes.Buffer.ReadFrom so exec cannot bypass the limit.
type boundedWriter struct{ buf bytes.Buffer }

func (w *boundedWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > 512<<10 {
		return 0, io.ErrShortWrite
	}
	return w.buf.Write(p)
}

func probeCommand(ctx context.Context, path string, args ...string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = filepath.Dir(path)
	cmd.WaitDelay = 50 * time.Millisecond
	prepareProbe(cmd)
	var out boundedWriter
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return ""
	}
	return out.buf.String()
}

func liveHardware() ([]GPUInfo, []ProcessTelemetry) {
	ctx, cancel := context.WithTimeout(context.Background(), LiveHardwareProbeTimeout)
	defer cancel()
	var processes []ProcessTelemetry
	done := make(chan struct{})
	go func() { defer close(done); processes = hostProcesses(ctx) }()
	path := nvidiaProbePath()
	gpus := parseGPUs(probeCommand(ctx, path, "--query-gpu=index,name,memory.total,memory.free,utilization.gpu,temperature.gpu,driver_version", "--format=csv,noheader,nounits"))
	var apps string
	if len(gpus) > 0 {
		apps = probeCommand(ctx, path, "--query-compute-apps=pid,used_gpu_memory", "--format=csv,noheader,nounits")
	}
	<-done
	processes = topProcesses(mergeGPUApps(processes, apps))
	addProcessCommands(ctx, processes)
	return gpus, processes
}

func csvRows(data string, n int) [][]string {
	r := csv.NewReader(strings.NewReader(data))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = n
	var rows [][]string
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err == nil {
			rows = append(rows, row)
		}
	}
	return rows
}

func reading(s string, limit float64) *float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !(v >= 0 && v <= limit) {
		return nil
	}
	return &v
}

func parseGPUs(data string) []GPUInfo {
	var out []GPUInfo
	for _, r := range csvRows(data, 7) {
		idx, err := strconv.Atoi(r[0])
		if err != nil || idx < 0 || r[1] == "" {
			continue
		}
		g := GPUInfo{Index: idx, Name: r[1], UtilPct: reading(r[4], 100), TempC: reading(r[5], 150), DriverVersion: r[6]}
		if n, err := strconv.Atoi(r[2]); err == nil && n > 0 {
			g.VRAMTotalMB = n
		}
		if n, err := strconv.Atoi(r[3]); err == nil && n >= 0 && n <= g.VRAMTotalMB {
			g.VRAMFreeMB = &n
		}
		out = append(out, g)
	}
	return out
}

func mergeGPUApps(ps []ProcessTelemetry, data string) []ProcessTelemetry {
	byPID := map[int]int{}
	for i, p := range ps {
		byPID[p.PID] = i
	}
	for _, r := range csvRows(data, 2) {
		pid, e := strconv.Atoi(r[0])
		mb, err := strconv.Atoi(r[1])
		if e != nil || err != nil || pid <= 0 || mb <= 0 {
			continue
		}
		i, ok := byPID[pid]
		if !ok {
			i = len(ps)
			byPID[pid] = i
			ps = append(ps, ProcessTelemetry{PID: pid})
		}
		ps[i].GPUMemMB += mb
	}
	return ps
}

// Reject ambiguous names in full before bounding output.
var executableName = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,79}$")

const maxTopProcesses = 5

func safeProcessName(name string) string {
	if !executableName.MatchString(name) {
		return "process"
	}
	return name
}

// ProjectProcesses keeps only displayable measurements from a host's ranked
// list. Never forward command lines, even from hosts claiming to scrub them.
func ProjectProcesses(ps []ProcessTelemetry) []ProcessTelemetry {
	var out []ProcessTelemetry
	for _, p := range ps[:min(maxTopProcesses, len(ps))] {
		out = append(out, ProcessTelemetry{
			PID: p.PID, Name: safeProcessName(p.Name), CPUPct: p.CPUPct,
			MemMB: p.MemMB, GPUMemMB: p.GPUMemMB,
		})
	}
	return out
}

func topProcesses(ps []ProcessTelemetry) []ProcessTelemetry {
	for i := range ps {
		p := &ps[i]
		p.Name = safeProcessName(p.Name)
		p.Command = p.Name
	}
	weight := func(p ProcessTelemetry) float64 {
		v := float64(p.GPUMemMB) / 64
		if p.CPUPct != nil {
			v += *p.CPUPct
		}
		return v
	}
	slices.SortFunc(ps, func(a, b ProcessTelemetry) int {
		return cmp.Or(cmp.Compare(weight(b), weight(a)), cmp.Compare(b.MemMB, a.MemMB), cmp.Compare(a.PID, b.PID))
	})
	return slices.Clone(ps[:min(maxTopProcesses, len(ps))])
}
