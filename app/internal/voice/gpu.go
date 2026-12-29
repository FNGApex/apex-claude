package voice

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// GPU backend constants reported in Status.GPUBackend.
const (
	GPUBackendCPU    = "cpu"
	GPUBackendCUDA   = "cuda"
	GPUBackendVulkan = "vulkan"
	GPUBackendMetal  = "metal"
)

// Config.GPUAcceleration values.
const (
	GPUModeAuto = "auto"
	GPUModeGPU  = "gpu"
	GPUModeCPU  = "cpu"
)

const (
	// The NVIDIA Windows driver floor for CUDA 12.4 Update 1 is 551.78.
	minCUDADriverMajor = 551
	minCUDADriverMinor = 78

	nvidiaSMITimeout = 3 * time.Second
)

// GPUInfo describes the GPU support detected on this machine.
type GPUInfo struct {
	Available    bool
	Backend      string
	DeviceName   string
	VulkanLoader bool
}

// ProbeGPU is the default GPU probe. It only reports a GPU as available when
// a GPU engine can actually be used on goos/goarch.
func ProbeGPU(goos, goarch string) GPUInfo {
	info := GPUInfo{Backend: GPUBackendCPU}
	if goos == "darwin" && goarch == "arm64" {
		info.Available = true
		info.Backend = GPUBackendMetal
		return info
	}
	if goos != "windows" || goarch != "amd64" {
		return info
	}

	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	system32 := filepath.Join(root, "System32")
	info.VulkanLoader = isRegularFile(filepath.Join(system32, "vulkan-1.dll"))
	if !isRegularFile(filepath.Join(system32, "nvcuda.dll")) {
		return info
	}
	smi := filepath.Join(system32, "nvidia-smi.exe")
	if !isRegularFile(smi) {
		found, err := exec.LookPath("nvidia-smi")
		if err != nil {
			return info
		}
		smi = found
	}

	ctx, cancel := context.WithTimeout(context.Background(), nvidiaSMITimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, smi, "--query-gpu=name,driver_version", "--format=csv,noheader")
	configureProc(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return info
	}
	if name, ok := parseNvidiaSMI(string(out)); ok {
		info.Available = true
		info.Backend = GPUBackendCUDA
		info.DeviceName = name
	}
	return info
}

// parseNvidiaSMI returns the first device in "name, driver_version" CSV output
// whose driver is new enough for the CUDA engine.
func parseNvidiaSMI(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		idx := strings.LastIndex(line, ",")
		if idx < 0 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		if name != "" && cudaDriverSupported(strings.TrimSpace(line[idx+1:])) {
			return name, true
		}
	}
	return "", false
}

func cudaDriverSupported(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	return major > minCUDADriverMajor || (major == minCUDADriverMajor && minor >= minCUDADriverMinor)
}

// EngineGPUBackend reports which GPU backend the engine bundle holding
// binaryPath contains, or "" for a CPU-only bundle.
func EngineGPUBackend(goos, goarch, binaryPath string) string {
	if strings.TrimSpace(binaryPath) == "" {
		return ""
	}
	if goos == "darwin" && goarch == "arm64" {
		return GPUBackendMetal
	}
	dir := filepath.Dir(binaryPath)
	has := func(names ...string) bool {
		for _, name := range names {
			if isRegularFile(filepath.Join(dir, name)) {
				return true
			}
		}
		return false
	}
	switch {
	case has("ggml-cuda.dll", "libggml-cuda.so"):
		return GPUBackendCUDA
	case has("ggml-vulkan.dll", "libggml-vulkan.so"):
		return GPUBackendVulkan
	}
	return ""
}
