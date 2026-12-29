package voice

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	configFileVersion = 1
	maxConfigFileSize = 64 << 10
	gpuPrimeTimeout   = 3 * time.Minute
)

var (
	// ErrVoiceDisabled is returned when transcription is attempted while voice mode is disabled.
	ErrVoiceDisabled = errors.New("voice: voice mode is disabled in settings")
	// ErrDownloadInProgress is returned when a second engine/model download is requested concurrently.
	ErrDownloadInProgress = errors.New("voice: another download is already in progress")
	// ErrManagerClosed is returned when operations are called after Shutdown.
	ErrManagerClosed = errors.New("voice: manager is shut down")
	// ErrPreviewSuperseded indicates a live-preview request was cancelled in favor of a newer preview or final request.
	ErrPreviewSuperseded = fmt.Errorf("voice: preview superseded: %w", context.Canceled)
)

type persistedConfigFile struct {
	Version int    `json:"version"`
	Config  Config `json:"config"`
}

// Manager owns local voice configuration, whisper.cpp binary/model downloads,
// warm whisper-server daemon management, and serialized transcription.
type Manager struct {
	stateDir string
	hostOS   string
	hostArch string

	engineBaseURL string
	modelURLMap   map[string]string // optional test overrides keyed by model ID
	downloadHTTP  *http.Client
	loopbackHTTP  *http.Client
	lookPath      func(string) (string, error)

	mu               sync.RWMutex
	emitter          Emitter
	cfg              Config
	downloading      bool
	downloadTarget   string
	downloadProgress int
	lastError        string
	closed           bool
	baseCtx          context.Context
	baseCancel       context.CancelFunc

	writeMu sync.Mutex // serializes atomic config.json writes
	server  *whisperServer

	gpuProbe func(goos, goarch string) GPUInfo
	gpuOnce  sync.Once
	gpu      GPUInfo // cached probe result; read through gpuInfo

	// Guarded by mu. gpuEpoch changes whenever the fallback state is reset, so
	// requests that started earlier cannot record a stale fallback.
	gpuEpoch           uint64
	gpuRuntimeFallback string
	gpuInstallFallback string
	primeWG            sync.WaitGroup // silent JIT priming requests

	// Preview cancellation + final-priority serialization:
	// Final transcriptions cancel any in-flight preview immediately so Spacebar release
	// is never blocked behind stale live-preview calls.
	inflightMu          sync.Mutex
	activePreviewCancel context.CancelFunc
	activePreviewSeq    uint64
	pendingFinals       int
	transcribeMu        sync.Mutex
}

// ManagerOption customizes a Manager (primarily for tests).
type ManagerOption func(*Manager)

// WithPlatform overrides host OS/arch detection (for testing).
func WithPlatform(goos, goarch string) ManagerOption {
	return func(m *Manager) {
		if goos != "" {
			m.hostOS = goos
		}
		if goarch != "" {
			m.hostArch = goarch
		}
	}
}

// WithEngineBaseURL overrides the whisper.cpp release archive download base URL (for testing).
func WithEngineBaseURL(baseURL string) ManagerOption {
	return func(m *Manager) {
		m.engineBaseURL = baseURL
	}
}

// WithModelURLOverride overrides the download URL for a specific model ID (for testing).
func WithModelURLOverride(modelID, rawURL string) ManagerOption {
	return func(m *Manager) {
		if m.modelURLMap == nil {
			m.modelURLMap = make(map[string]string)
		}
		m.modelURLMap[modelID] = rawURL
	}
}

// WithDownloadClient injects a custom HTTP client for engine/model downloads (for testing).
func WithDownloadClient(c *http.Client) ManagerOption {
	return func(m *Manager) {
		if c != nil {
			m.downloadHTTP = c
		}
	}
}

// WithLookPath overrides exec.LookPath for binary discovery (for testing).
func WithLookPath(fn func(string) (string, error)) ManagerOption {
	return func(m *Manager) {
		m.lookPath = fn
	}
}

// WithIdleTimeout overrides the warm whisper-server idle shutdown timeout.
func WithIdleTimeout(d time.Duration) ManagerOption {
	return func(m *Manager) {
		if m.server != nil && d > 0 {
			m.server.mu.Lock()
			m.server.idleTimeout = d
			m.server.mu.Unlock()
		}
	}
}

// WithGPUProbe overrides GPU detection (for testing).
func WithGPUProbe(fn func(goos, goarch string) GPUInfo) ManagerOption {
	return func(m *Manager) {
		if fn != nil {
			m.gpuProbe = fn
		}
	}
}

// NewManager creates a local voice Manager rooted at <stateDir>/voice/.
func NewManager(stateDir string, emitter Emitter, opts ...ManagerOption) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	loopbackHTTP := newLoopbackHTTPClient()
	m := &Manager{
		stateDir:      strings.TrimSpace(stateDir),
		hostOS:        runtime.GOOS,
		hostArch:      runtime.GOARCH,
		engineBaseURL: DefaultEngineBaseURL,
		downloadHTTP:  &http.Client{},
		loopbackHTTP:  loopbackHTTP,
		emitter:       emitter,
		cfg:           DefaultConfig(),
		gpuProbe:      ProbeGPU,
		baseCtx:       ctx,
		baseCancel:    cancel,
	}
	m.server = newWhisperServer(loopbackHTTP, defaultIdleTimeout, func() {
		m.emitStatus()
	})
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	m.loadConfigLocked()
	return m
}

// SetEmitter replaces the status event emitter.
func (m *Manager) SetEmitter(emitter Emitter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.emitter = emitter
	m.mu.Unlock()
}

func (m *Manager) voiceDir() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "voice")
}

func (m *Manager) binDir() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "voice", "bin")
}

func (m *Manager) modelsDir() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "voice", "models")
}

func (m *Manager) configPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "voice", "config.json")
}

func (m *Manager) modelPath(spec ModelSpec) string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.modelsDir(), spec.Filename)
}

func (m *Manager) loadConfigLocked() {
	path := m.configPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("apexcode: ignoring unreadable voice config %s: %v", path, err)
		}
		return
	}
	if len(data) > maxConfigFileSize {
		log.Printf("apexcode: ignoring oversized voice config %s (%d bytes)", path, len(data))
		return
	}
	var pf persistedConfigFile
	if err := json.Unmarshal(data, &pf); err != nil {
		log.Printf("apexcode: ignoring corrupt voice config %s: %v", path, err)
		return
	}
	if pf.Version != configFileVersion {
		log.Printf("apexcode: ignoring voice config %s with unknown version %d", path, pf.Version)
		return
	}
	clean, err := NormalizeConfig(pf.Config)
	if err != nil {
		log.Printf("apexcode: invalid voice config %s, using defaults: %v", path, err)
		return
	}
	m.cfg = clean
}

func (m *Manager) persistConfig(cfg Config) error {
	path := m.configPath()
	if path == "" {
		return nil
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("voice: create config dir: %w", err)
	}
	raw, err := json.MarshalIndent(persistedConfigFile{
		Version: configFileVersion,
		Config:  cfg,
	}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("voice: create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	if runtime.GOOS != "windows" {
		_ = tmp.Chmod(0o600)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("voice: persist config: %w", err)
	}
	return nil
}

func (m *Manager) emitStatus() {
	if m == nil {
		return
	}
	m.mu.RLock()
	em := m.emitter
	m.mu.RUnlock()
	if em != nil {
		em.Emit(EventVoiceStatus, m.Status())
	}
}

// Status returns the full live status of the voice engine, downloaded models, and configuration.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{
			Config:        DefaultConfig(),
			ActiveModelID: DefaultModelID,
			Models:        []ModelInfo{},
		}
	}
	m.mu.RLock()
	cfg := m.cfg
	downloading := m.downloading
	dlTarget := m.downloadTarget
	dlProgress := m.downloadProgress
	lastErr := m.lastError
	hostOS := m.hostOS
	lookPath := m.lookPath
	hostArch := m.hostArch
	fallbackReason := m.gpuRuntimeFallback
	if fallbackReason == "" {
		fallbackReason = m.gpuInstallFallback
	}
	m.mu.RUnlock()

	gpu := m.gpuInfo()
	eng := discoverEngine(cfg, m.binDir(), hostOS, lookPath)
	bundle := ""
	if eng.Installed && eng.Kind != EngineKindCustomURL {
		bundle = EngineGPUBackend(hostOS, hostArch, eng.Binary)
	}
	gpuAvailable, gpuBackend := gpu.Available, gpu.Backend
	if bundle == GPUBackendVulkan && gpu.VulkanLoader {
		gpuAvailable, gpuBackend = true, GPUBackendVulkan
	}
	models := make([]ModelInfo, 0, len(modelCatalog))
	activeReady := false
	for _, spec := range modelCatalog {
		mi := ModelInfo{
			ID:           spec.ID,
			Name:         spec.Name,
			Filename:     spec.Filename,
			SizeBytes:    spec.SizeBytes,
			SizeLabel:    spec.SizeLabel,
			Description:  spec.Description,
			Multilingual: spec.Multilingual,
		}
		if p := m.modelPath(spec); p != "" {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
				mi.Installed = true
				mi.Path = p
				mi.ActualBytes = st.Size()
			}
		}
		if spec.ID == cfg.ModelID && mi.Installed {
			activeReady = true
		}
		models = append(models, mi)
	}
	if eng.Kind == EngineKindCustomURL {
		// Custom local server manages its own model weights.
		activeReady = true
	}

	serverRunning := false
	if m.server != nil {
		serverRunning = m.server.Running()
	}

	return Status{
		Config:           cfg,
		EngineInstalled:  eng.Installed,
		EngineBinary:     eng.Binary,
		EngineKind:       eng.Kind,
		ServerRunning:    serverRunning,
		ActiveModelID:    cfg.ModelID,
		ActiveModelReady: activeReady,
		Downloading:      downloading,
		DownloadTarget:   dlTarget,
		DownloadProgress: dlProgress,
		Models:           models,
		LastError:        lastErr,
		PlatformHint:     platformHintFor(hostOS, eng.Installed),

		GPUAvailable:      gpuAvailable,
		GPUBackend:        gpuBackend,
		GPUDeviceName:     gpu.DeviceName,
		EngineAccelerated: bundle != "" && gpuAvailable && bundle == gpuBackend,
		GPUFallbackReason: fallbackReason,
	}
}

// gpuInfo probes the GPU once per Manager. It must not be called with m.mu held.
func (m *Manager) gpuInfo() GPUInfo {
	m.gpuOnce.Do(func() {
		m.mu.RLock()
		goos, goarch := m.hostOS, m.hostArch
		m.mu.RUnlock()
		m.gpu = m.gpuProbe(goos, goarch)
	})
	return m.gpu
}

// UpdateConfig validates and atomically persists cfg, restarting/stopping the warm daemon if needed.
func (m *Manager) UpdateConfig(cfg Config) (Status, error) {
	if m == nil {
		return Status{}, ErrManagerClosed
	}
	clean, err := NormalizeConfig(cfg)
	if err != nil {
		return Status{}, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Status{}, ErrManagerClosed
	}
	prev := m.cfg
	m.cfg = clean
	m.lastError = ""
	gpuModeChanged := clean.GPUAcceleration != prev.GPUAcceleration
	if gpuModeChanged {
		m.gpuEpoch++
		m.gpuRuntimeFallback = ""
	}
	m.mu.Unlock()

	if err := m.persistConfig(clean); err != nil {
		return m.Status(), err
	}

	// Stop warm daemon if disabled, switched to custom URL, model changed, binary changed,
	// or the GPU mode changed.
	if !clean.Enabled ||
		gpuModeChanged ||
		clean.ModelID != prev.ModelID ||
		clean.CustomBinaryPath != prev.CustomBinaryPath ||
		clean.CustomServerURL != prev.CustomServerURL {
		if m.server != nil {
			m.server.Stop()
		}
	}

	st := m.Status()
	m.emitStatus()
	return st, nil
}

// InstallEngine downloads and safely extracts the pinned MIT-licensed whisper.cpp release
// for the current OS/architecture into <stateDir>/voice/bin/. A GPU bundle is tried first
// where one applies, falling back to the CPU bundle if it cannot be installed.
func (m *Manager) InstallEngine(ctx context.Context) (st Status, installErr error) {
	if m == nil {
		return Status{}, ErrManagerClosed
	}
	if m.stateDir == "" {
		return m.Status(), errors.New("voice: stateDir is not configured")
	}
	gpu := m.gpuInfo()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Status{}, ErrManagerClosed
	}
	hostOS, hostArch := m.hostOS, m.hostArch
	baseURL := m.engineBaseURL
	if m.downloading {
		m.mu.Unlock()
		return m.Status(), ErrDownloadInProgress
	}
	candidates, err := engineAssetCandidates(hostOS, hostArch, m.cfg.GPUAcceleration, gpu)
	if err != nil {
		m.lastError = err.Error()
		m.mu.Unlock()
		m.emitStatus()
		return m.Status(), err
	}
	m.downloading = true
	m.downloadTarget = "engine"
	m.downloadProgress = 0
	m.lastError = ""
	baseCtx := m.baseCtx
	m.mu.Unlock()

	m.emitStatus()

	dlCtx, cancel := mergeCancel(ctx, baseCtx)
	defer cancel()

	defer func() {
		m.mu.Lock()
		m.downloading = false
		m.downloadTarget = ""
		if installErr != nil {
			m.lastError = installErr.Error()
			m.downloadProgress = 0
		} else {
			m.downloadProgress = 100
			m.lastError = ""
		}
		m.mu.Unlock()
		st = m.Status()
		m.emitStatus()
	}()

	binDir := m.binDir()
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		installErr = err
		return Status{}, installErr
	}

	var stagingDir, fallbackReason string
	for i, asset := range candidates {
		if i > 0 {
			m.mu.Lock()
			m.downloadProgress = 0
			m.mu.Unlock()
			m.emitStatus()
		}
		stagingDir, installErr = m.stageEngine(dlCtx, baseURL, asset, hostOS, hostArch)
		if installErr == nil {
			break
		}
		if ctxErr := dlCtx.Err(); ctxErr != nil {
			installErr = fmt.Errorf("voice: install whisper.cpp engine: %w", ctxErr)
			break
		}
		if asset.Backend != "" {
			if m.managedEngineBackend(hostOS, hostArch) == asset.Backend {
				break // keep the working GPU engine rather than downgrade it to CPU
			}
			fallbackReason = shortReason("GPU engine install failed, installed CPU engine", installErr)
		}
	}
	if installErr != nil {
		return Status{}, installErr
	}
	defer os.RemoveAll(stagingDir)

	// Hold off transcriptions and server starts (WarmUp) so none can restart the daemon
	// while binaries are replaced.
	m.transcribeMu.Lock()
	defer m.transcribeMu.Unlock()
	m.server.startSem <- struct{}{}
	defer func() { <-m.server.startSem }()

	// Stop any running managed daemon before replacing binaries (required on Windows file locks).
	m.server.Stop()

	if err := promoteDirectoryContents(stagingDir, binDir); err != nil {
		installErr = fmt.Errorf("voice: install extracted binaries: %w", err)
		return Status{}, installErr
	}

	m.mu.Lock()
	m.gpuEpoch++
	m.gpuRuntimeFallback = ""
	m.gpuInstallFallback = fallbackReason
	m.mu.Unlock()

	return Status{}, nil
}

// stageEngine downloads, extracts and verifies one release asset into a new staging
// directory under binDir. Nothing is left behind on failure.
func (m *Manager) stageEngine(ctx context.Context, baseURL string, asset engineAsset, hostOS, hostArch string) (string, error) {
	tmpArchive := filepath.Join(m.voiceDir(), fmt.Sprintf(".engine-%s.part", randomHex(6)))
	defer os.Remove(tmpArchive)

	downloadURL := strings.TrimRight(baseURL, "/") + "/" + asset.Filename
	if err := m.downloadFileWithProgress(ctx, downloadURL, tmpArchive, 0); err != nil {
		return "", fmt.Errorf("voice: download whisper.cpp engine: %w", err)
	}

	stagingDir := filepath.Join(m.binDir(), ".staging-"+randomHex(6))
	err := extractEngine(tmpArchive, stagingDir, asset, hostOS, hostArch)
	if err != nil {
		_ = os.RemoveAll(stagingDir)
		return "", err
	}
	return stagingDir, nil
}

// managedEngineBackend returns the GPU backend of the engine installed in binDir, or "".
func (m *Manager) managedEngineBackend(goos, goarch string) string {
	return EngineGPUBackend(goos, goarch, findBinaryInTree(m.binDir(), engineBinaryNames(goos)))
}

func engineBinaryNames(goos string) []string {
	if goos == "windows" {
		return []string{"whisper-server.exe", "whisper-cli.exe", "whisper-server", "whisper-cli"}
	}
	return []string{"whisper-server", "whisper-cli"}
}

func extractEngine(archivePath, stagingDir string, asset engineAsset, hostOS, hostArch string) error {
	var err error
	switch asset.Format {
	case "zip":
		err = ExtractZipSafe(archivePath, stagingDir)
	case "tar.gz":
		err = ExtractTarGzSafe(archivePath, stagingDir)
	default:
		err = fmt.Errorf("voice: unsupported archive format %q", asset.Format)
	}
	if err != nil {
		return err
	}

	// Verify archive actually contains whisper-server or whisper-cli before replacing live binDir.
	binary := findBinaryInTree(stagingDir, engineBinaryNames(hostOS))
	if binary == "" {
		return errors.New("voice: downloaded archive did not contain whisper-server or whisper-cli")
	}
	if asset.Backend != "" && EngineGPUBackend(hostOS, hostArch, binary) != asset.Backend {
		return fmt.Errorf("voice: downloaded archive did not contain the %s backend", asset.Backend)
	}
	return nil
}

// DownloadModel downloads a Whisper GGML model from Hugging Face into <stateDir>/voice/models/.
func (m *Manager) DownloadModel(ctx context.Context, modelID string) (st Status, dlErr error) {
	if m == nil {
		return Status{}, ErrManagerClosed
	}
	if m.stateDir == "" {
		return m.Status(), errors.New("voice: stateDir is not configured")
	}
	spec, ok := FindModel(modelID)
	if !ok {
		return m.Status(), fmt.Errorf("voice: unknown model %q", modelID)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Status{}, ErrManagerClosed
	}
	if m.downloading {
		m.mu.Unlock()
		return m.Status(), ErrDownloadInProgress
	}
	downloadURL := spec.URL
	if override, hasOverride := m.modelURLMap[spec.ID]; hasOverride && override != "" {
		downloadURL = override
	}
	m.downloading = true
	m.downloadTarget = spec.ID
	m.downloadProgress = 0
	m.lastError = ""
	baseCtx := m.baseCtx
	m.mu.Unlock()

	m.emitStatus()

	dlCtx, cancel := mergeCancel(ctx, baseCtx)
	defer cancel()

	defer func() {
		m.mu.Lock()
		m.downloading = false
		m.downloadTarget = ""
		if dlErr != nil {
			m.lastError = dlErr.Error()
			m.downloadProgress = 0
		} else {
			m.downloadProgress = 100
			m.lastError = ""
		}
		m.mu.Unlock()
		st = m.Status()
		m.emitStatus()
	}()

	if err := os.MkdirAll(m.modelsDir(), 0o755); err != nil {
		dlErr = err
		return Status{}, dlErr
	}

	finalPath := m.modelPath(spec)
	tmpPath := finalPath + "." + randomHex(6) + ".part"
	defer os.Remove(tmpPath)

	if err := m.downloadFileWithProgress(dlCtx, downloadURL, tmpPath, spec.SizeBytes); err != nil {
		dlErr = fmt.Errorf("voice: download model %s: %w", spec.ID, err)
		return Status{}, dlErr
	}

	// Stop server if overwriting currently active model.
	m.mu.RLock()
	activeModel := m.cfg.ModelID
	m.mu.RUnlock()
	if activeModel == spec.ID && m.server != nil {
		m.server.Stop()
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		dlErr = fmt.Errorf("voice: finalize model %s: %w", spec.ID, err)
		return Status{}, dlErr
	}

	return Status{}, nil
}

// WarmUp starts the local whisper-server daemon eagerly so subsequent push-to-talk
// live previews respond with minimal latency.
func (m *Manager) WarmUp(ctx context.Context) (Status, error) {
	if m == nil {
		return Status{}, ErrManagerClosed
	}
	m.mu.RLock()
	closed := m.closed
	cfg := m.cfg
	hostOS := m.hostOS
	lookPath := m.lookPath
	m.mu.RUnlock()

	if closed {
		return Status{}, ErrManagerClosed
	}
	if !cfg.Enabled {
		return m.Status(), ErrVoiceDisabled
	}

	eng := discoverEngine(cfg, m.binDir(), hostOS, lookPath)
	if !eng.Installed {
		return m.Status(), errors.New("voice: whisper.cpp engine is not installed")
	}
	if eng.Kind == EngineKindCustomURL {
		// Nothing to spawn for a user-managed local server; verify URL is valid loopback.
		if _, err := ValidateLocalServerURL(eng.Binary); err != nil {
			return m.Status(), err
		}
		return m.Status(), nil
	}

	spec, ok := FindModel(cfg.ModelID)
	if !ok {
		return m.Status(), fmt.Errorf("voice: unknown model %q", cfg.ModelID)
	}
	mPath := m.modelPath(spec)
	if !isRegularFile(mPath) {
		return m.Status(), fmt.Errorf("voice: model %q is not downloaded yet", spec.ID)
	}
	if eng.Kind != EngineKindServer {
		// whisper-cli runs per invocation; nothing to pre-warm.
		return m.Status(), nil
	}

	run := m.gpuRunFor(eng)
	baseURL, proc, err := m.startServer(ctx, &run, eng.Binary, mPath)
	if err != nil {
		m.setLastError(err.Error())
		return m.Status(), err
	}
	m.setLastError("")
	if !run.noGPU && run.bundle == GPUBackendCUDA {
		m.primeGPU(proc, baseURL, spec.ID, cfg.Language)
	}
	return m.Status(), nil
}

// TranscribeWAV transcribes a local RIFF/WAVE audio buffer using whisper-server,
// whisper-cli fallback, or a validated loopback-only custom local transcription URL.
//
// Final transcriptions immediately cancel any in-flight preview so Spacebar release
// is never blocked behind stale live-preview requests.
func (m *Manager) TranscribeWAV(ctx context.Context, wavBytes []byte, opts TranscribeOptions) (TranscriptResult, error) {
	if m == nil {
		return TranscriptResult{}, ErrManagerClosed
	}
	if err := ValidateWAV(wavBytes); err != nil {
		return TranscriptResult{}, err
	}

	m.mu.RLock()
	closed := m.closed
	cfg := m.cfg
	hostOS := m.hostOS
	lookPath := m.lookPath
	baseCtx := m.baseCtx
	m.mu.RUnlock()

	if closed {
		return TranscriptResult{}, ErrManagerClosed
	}
	if !cfg.Enabled {
		return TranscriptResult{}, ErrVoiceDisabled
	}

	eng := discoverEngine(cfg, m.binDir(), hostOS, lookPath)
	if !eng.Installed {
		return TranscriptResult{}, errors.New("voice: whisper.cpp engine is not installed; install it in Voice settings")
	}

	modelID := cfg.ModelID
	var mPath string
	if eng.Kind != EngineKindCustomURL {
		spec, ok := FindModel(modelID)
		if !ok {
			return TranscriptResult{}, fmt.Errorf("voice: unknown model %q", modelID)
		}
		mPath = m.modelPath(spec)
		if !isRegularFile(mPath) {
			return TranscriptResult{}, fmt.Errorf("voice: model %q is not downloaded yet; download it in Voice settings", modelID)
		}
	}

	lang := strings.TrimSpace(opts.Language)
	if lang == "" {
		lang = cfg.Language
	}
	runOpts := TranscribeOptions{
		IsPreview: opts.IsPreview,
		Language:  lang,
		Prompt:    opts.Prompt,
	}

	reqCtx, reqCancel := mergeCancel(ctx, baseCtx)
	defer reqCancel()

	var myPreviewSeq uint64
	if runOpts.IsPreview {
		m.inflightMu.Lock()
		if m.pendingFinals > 0 {
			m.inflightMu.Unlock()
			return TranscriptResult{}, ErrPreviewSuperseded
		}
		if m.activePreviewCancel != nil {
			m.activePreviewCancel()
		}
		m.activePreviewSeq++
		myPreviewSeq = m.activePreviewSeq
		m.activePreviewCancel = reqCancel
		m.inflightMu.Unlock()

		defer func() {
			m.inflightMu.Lock()
			if m.activePreviewSeq == myPreviewSeq {
				m.activePreviewCancel = nil
			}
			m.inflightMu.Unlock()
		}()
	} else {
		m.inflightMu.Lock()
		m.pendingFinals++
		if m.activePreviewCancel != nil {
			m.activePreviewCancel()
			m.activePreviewCancel = nil
		}
		m.inflightMu.Unlock()

		defer func() {
			m.inflightMu.Lock()
			m.pendingFinals--
			m.inflightMu.Unlock()
		}()
	}

	m.transcribeMu.Lock()
	defer m.transcribeMu.Unlock()

	if runOpts.IsPreview {
		m.inflightMu.Lock()
		superseded := m.pendingFinals > 0 || m.activePreviewSeq != myPreviewSeq
		m.inflightMu.Unlock()
		if superseded || reqCtx.Err() != nil {
			return TranscriptResult{}, ErrPreviewSuperseded
		}
	} else if err := reqCtx.Err(); err != nil {
		return TranscriptResult{}, err
	}

	start := time.Now()
	var (
		rawText string
		err     error
	)

	switch eng.Kind {
	case EngineKindCustomURL:
		rawText, err = transcribeHTTP(reqCtx, m.loopbackHTTP, eng.Binary, wavBytes, modelID, runOpts, true)
	case EngineKindServer:
		rawText, err = m.transcribeServer(reqCtx, m.gpuRunFor(eng), eng.Binary, mPath, wavBytes, modelID, runOpts)
	case EngineKindCLI:
		rawText, err = m.transcribeWithCLI(reqCtx, m.gpuRunFor(eng), eng.Binary, mPath, wavBytes, runOpts)
	default:
		err = errors.New("voice: no transcription engine available")
	}

	if err != nil {
		if runOpts.IsPreview && (errors.Is(err, context.Canceled) || reqCtx.Err() != nil) {
			return TranscriptResult{}, ErrPreviewSuperseded
		}
		m.setLastError(err.Error())
		return TranscriptResult{}, err
	}

	m.setLastError("")
	cleaned := CleanTranscript(rawText)
	return TranscriptResult{
		Text:       cleaned,
		RawText:    strings.TrimSpace(rawText),
		DurationMs: time.Since(start).Milliseconds(),
		ModelID:    modelID,
		EngineKind: eng.Kind,
		IsPreview:  runOpts.IsPreview,
	}, nil
}

// Shutdown cancels in-flight downloads/transcriptions and terminates any running whisper-server daemon.
func (m *Manager) Shutdown() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancel := m.baseCancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	m.inflightMu.Lock()
	if m.activePreviewCancel != nil {
		m.activePreviewCancel()
		m.activePreviewCancel = nil
	}
	m.inflightMu.Unlock()

	if m.server != nil {
		m.server.Stop()
	}
	m.primeWG.Wait()
}

// gpuRun is the GPU decision for one launch of a managed engine.
type gpuRun struct {
	noGPU       bool   // pass --no-gpu
	canFallBack bool   // "auto" mode with an accelerated engine
	bundle      string // GPU backend of the engine bundle
	epoch       uint64
}

func (m *Manager) gpuRunFor(eng discoveredEngine) gpuRun {
	m.mu.RLock()
	mode, goos, goarch := m.cfg.GPUAcceleration, m.hostOS, m.hostArch
	fellBack := m.gpuRuntimeFallback != ""
	epoch := m.gpuEpoch
	m.mu.RUnlock()

	run := gpuRun{bundle: EngineGPUBackend(goos, goarch, eng.Binary), epoch: epoch}
	run.noGPU = mode == GPUModeCPU || (mode == GPUModeAuto && fellBack)
	run.canFallBack = mode == GPUModeAuto && !run.noGPU && run.bundle != ""
	return run
}

func (m *Manager) recordGPUFallback(epoch uint64, prefix string, cause error) {
	m.mu.Lock()
	if m.gpuEpoch != epoch {
		m.mu.Unlock()
		return
	}
	m.gpuRuntimeFallback = shortReason(prefix, cause)
	m.mu.Unlock()
	m.emitStatus()
}

// shortReason renders prefix and the last line of cause as one bounded line.
func shortReason(prefix string, cause error) string {
	lines := strings.Split(strings.TrimSpace(cause.Error()), "\n")
	detail := []rune(strings.TrimSpace(lines[len(lines)-1]))
	if len(detail) > 160 {
		detail = detail[:160]
	}
	return prefix + ": " + string(detail)
}

// startServer ensures a warm whisper-server, retrying once without the GPU when
// run allows it. run is updated to describe the server actually started.
func (m *Manager) startServer(ctx context.Context, run *gpuRun, binary, model string) (string, *serverProc, error) {
	baseURL, proc, err := m.server.EnsureStarted(ctx, binary, model, run.noGPU)
	if err == nil || !run.canFallBack || ctx.Err() != nil || errors.Is(err, errServerStopped) {
		return baseURL, proc, err
	}
	gpuErr := err
	baseURL, proc, err = m.server.EnsureStarted(ctx, binary, model, true)
	if err != nil {
		return "", nil, err
	}
	run.noGPU, run.canFallBack = true, false
	m.recordGPUFallback(run.epoch, "GPU start failed, using CPU", gpuErr)
	return baseURL, proc, nil
}

func (m *Manager) transcribeServer(ctx context.Context, run gpuRun, binary, model string, wav []byte, modelID string, opts TranscribeOptions) (string, error) {
	post := func(baseURL string) (string, error) {
		m.server.Touch()
		defer m.server.Touch()
		return transcribeHTTP(ctx, m.loopbackHTTP, baseURL, wav, modelID, opts, false)
	}

	baseURL, proc, err := m.startServer(ctx, &run, binary, model)
	if err != nil {
		return "", err
	}
	text, gpuErr := post(baseURL)
	if gpuErr == nil || !run.canFallBack || ctx.Err() != nil || !proc.crashed(ctx) {
		return text, gpuErr
	}

	baseURL, _, err = m.server.EnsureStarted(ctx, binary, model, true)
	if err != nil {
		return "", err
	}
	text, err = post(baseURL)
	if err != nil {
		return "", err
	}
	m.recordGPUFallback(run.epoch, "GPU server died, using CPU", gpuErr)
	return text, nil
}

func (m *Manager) transcribeWithCLI(ctx context.Context, run gpuRun, binary, model string, wav []byte, opts TranscribeOptions) (string, error) {
	text, gpuErr := transcribeCLI(ctx, binary, model, wav, opts, run.noGPU)
	if gpuErr == nil || !run.canFallBack || ctx.Err() != nil {
		return text, gpuErr
	}
	text, err := transcribeCLI(ctx, binary, model, wav, opts, true)
	if err != nil {
		return "", err
	}
	m.recordGPUFallback(run.epoch, "GPU transcription failed, using CPU", gpuErr)
	return text, nil
}

// primeGPU sends one second of silence to a freshly started CUDA server so the
// driver's first-run JIT compile does not delay the first real request.
func (m *Manager) primeGPU(proc *serverProc, baseURL, modelID, language string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !proc.primed.CompareAndSwap(false, true) {
		return
	}
	baseCtx := m.baseCtx
	m.primeWG.Add(1)
	go func() {
		defer m.primeWG.Done()
		ctx, cancel := context.WithTimeout(baseCtx, gpuPrimeTimeout)
		defer cancel()
		m.server.Touch()
		// Best effort: the result and any error are discarded.
		_, _ = transcribeHTTP(ctx, m.loopbackHTTP, baseURL, silentWAV(16000), modelID, TranscribeOptions{Language: language}, false)
		m.server.Touch()
	}()
}

// silentWAV returns a 16 kHz mono 16-bit PCM WAV holding samples of silence.
func silentWAV(samples int) []byte {
	dataBytes := samples * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], 16000)
	binary.LittleEndian.PutUint32(buf[28:32], 32000)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	return buf
}

func (m *Manager) setLastError(msg string) {
	m.mu.Lock()
	changed := m.lastError != msg
	m.lastError = msg
	m.mu.Unlock()
	if changed {
		m.emitStatus()
	}
}

func (m *Manager) downloadFileWithProgress(ctx context.Context, rawURL, destPath string, expectedBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "ApexCode-Voice/1.0")

	resp, err := m.downloadHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d downloading %s", resp.StatusCode, rawURL)
	}

	total := resp.ContentLength
	if total <= 0 {
		total = expectedBytes
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()

	buf := make([]byte, 64*1024)
	var written int64
	lastPct := -1
	lastEmit := time.Now()

	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				return wErr
			}
			written += int64(n)
			if total > 0 {
				pct := int((written * 100) / total)
				if pct > 99 {
					pct = 99
				}
				if pct >= lastPct+2 || (pct != lastPct && time.Since(lastEmit) >= 150*time.Millisecond) {
					lastPct = pct
					lastEmit = time.Now()
					m.mu.Lock()
					m.downloadProgress = pct
					m.mu.Unlock()
					m.emitStatus()
				}
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return rErr
		}
	}
	if written == 0 {
		return errors.New("downloaded file is empty")
	}
	return out.Sync()
}

func promoteDirectoryContents(stagingDir, destDir string) error {
	// Remove previous files in destDir except staging directories.
	entries, err := os.ReadDir(destDir)
	if err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".staging-") {
				continue
			}
			_ = os.RemoveAll(filepath.Join(destDir, e.Name()))
		}
	}

	staged, err := os.ReadDir(stagingDir)
	if err != nil {
		return err
	}
	for _, e := range staged {
		src := filepath.Join(stagingDir, e.Name())
		dst := filepath.Join(destDir, e.Name())
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func mergeCancel(ctx, parent context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	merged, cancel := context.WithCancel(ctx)
	if parent != nil {
		stop := context.AfterFunc(parent, cancel)
		return merged, func() {
			stop()
			cancel()
		}
	}
	return merged, cancel
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
