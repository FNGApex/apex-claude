package voice

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordingEmitter struct {
	mu     sync.Mutex
	events []Status
}

func (e *recordingEmitter) Emit(event string, payload any) {
	if event != EventVoiceStatus {
		return
	}
	if st, ok := payload.(Status); ok {
		e.mu.Lock()
		e.events = append(e.events, st)
		e.mu.Unlock()
	}
}

func (e *recordingEmitter) snapshot() []Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Status, len(e.events))
	copy(out, e.events)
	return out
}

func makeTestWAV(numSamples int) []byte {
	dataBytes := numSamples * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)     // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1)     // mono
	binary.LittleEndian.PutUint32(buf[24:28], 16000) // 16 kHz
	binary.LittleEndian.PutUint32(buf[28:32], 32000) // byte rate
	binary.LittleEndian.PutUint16(buf[32:34], 2)     // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16)    // bits per sample
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < numSamples; i++ {
		binary.LittleEndian.PutUint16(buf[44+i*2:44+i*2+2], uint16(i%1000))
	}
	return buf
}

func TestModelsCatalogAndDefaults(t *testing.T) {
	models := CatalogModels()
	if len(models) != 4 {
		t.Fatalf("CatalogModels() len = %d, want 4", len(models))
	}
	want := map[string]struct {
		file string
		url  string
	}{
		"tiny.en":              {"ggml-tiny.en.bin", "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-tiny.en.bin"},
		"base.en":              {"ggml-base.en.bin", "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.en.bin"},
		"small.en":             {"ggml-small.en.bin", "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.en.bin"},
		"large-v3-turbo-q5_0":  {"ggml-large-v3-turbo-q5_0.bin", "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3-turbo-q5_0.bin"},
	}
	for id, exp := range want {
		spec, ok := FindModel(id)
		if !ok {
			t.Fatalf("FindModel(%q) not found", id)
		}
		if spec.Filename != exp.file || spec.URL != exp.url {
			t.Errorf("model %s = (%q, %q), want (%q, %q)", id, spec.Filename, spec.URL, exp.file, exp.url)
		}
	}

	def := DefaultConfig()
	if !def.Enabled || def.ModelID != "base.en" || def.AutoSend || !def.LivePreview || def.HoldDelayMs != 300 || def.Language != "en" {
		t.Fatalf("unexpected DefaultConfig: %+v", def)
	}
}

func TestWAVValidation(t *testing.T) {
	if err := ValidateWAV(makeTestWAV(160)); err != nil {
		t.Fatalf("valid WAV rejected: %v", err)
	}
	if err := ValidateWAV([]byte("short")); err == nil {
		t.Fatal("expected short buffer error")
	}
	badHeader := make([]byte, 64)
	copy(badHeader, "NOT_A_WAV_FILE")
	if err := ValidateWAV(badHeader); err == nil {
		t.Fatal("expected invalid header error")
	}
	missingFmt := make([]byte, 64)
	copy(missingFmt[0:4], "RIFF")
	copy(missingFmt[8:12], "WAVE")
	copy(missingFmt[12:16], "JUNK")
	if err := ValidateWAV(missingFmt); err == nil {
		t.Fatal("expected missing fmt chunk error")
	}
	tooLarge := make([]byte, MaxWAVBytes+1)
	copy(tooLarge[0:4], "RIFF")
	copy(tooLarge[8:12], "WAVE")
	if err := ValidateWAV(tooLarge); err == nil {
		t.Fatal("expected oversized WAV rejection")
	}
}

func TestCleanTranscriptHallucinations(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[BLANK_AUDIO]", ""},
		{"  [blank_audio]  ", ""},
		{"(silence)", ""},
		{"[silence]", ""},
		{"[ Pause ]", ""},
		{"[Music]", ""},
		{"[BLANK_AUDIO] (silence) [ Pause ] [Music]", ""},
		{"  [Music]  run the unit tests  [BLANK_AUDIO] ", "run the unit tests"},
		{"hello   world\n\t(silence)  ", "hello world"},
		{"♪ ♫", ""},
		{"...", ""},
		{"fix auth bug in bridge.c", "fix auth bug in bridge.c"},
	}
	for _, tc := range cases {
		if got := CleanTranscript(tc.in); got != tc.want {
			t.Errorf("CleanTranscript(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoopbackOnlyURLEnforcement(t *testing.T) {
	allowed := []string{
		"http://127.0.0.1:8178",
		"http://127.0.0.1:8178/inference",
		"http://localhost:8000/v1/audio/transcriptions",
		"http://[::1]:8178/inference",
		"https://127.0.0.1:8443/inference",
	}
	for _, u := range allowed {
		if _, err := ValidateLocalServerURL(u); err != nil {
			t.Errorf("expected loopback URL %q to be allowed, got error: %v", u, err)
		}
	}

	rejected := []string{
		"",
		"https://api.openai.com/v1/audio/transcriptions",
		"http://speech.googleapis.com/v1/speech:recognize",
		"http://192.168.1.50:8000/inference",
		"http://10.0.0.5:8000/inference",
		"http://0.0.0.0:8000/inference",
		"http://[::]:8000/inference",
		"http://[::1%25lo0]:8000/inference",
		"http://user:pass@127.0.0.1:8000/inference",
		"ftp://127.0.0.1:8000/inference",
		"file:///etc/passwd",
		"http://127.0.0.1:99999/inference",
	}
	for _, u := range rejected {
		if _, err := ValidateLocalServerURL(u); err == nil {
			t.Errorf("expected non-loopback/invalid URL %q to be rejected", u)
		}
	}

	// Verify loopback client refuses redirects to external hosts.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://api.openai.com/v1/audio/transcriptions", http.StatusFound)
	}))
	defer redirSrv.Close()

	mgr := NewManager(t.TempDir(), nil, noGPUProbe)
	defer mgr.Shutdown()
	cfg := DefaultConfig()
	cfg.CustomServerURL = redirSrv.URL
	if _, err := mgr.UpdateConfig(cfg); err != nil {
		t.Fatalf("UpdateConfig with loopback test server: %v", err)
	}
	if _, err := mgr.TranscribeWAV(context.Background(), makeTestWAV(320), TranscribeOptions{}); err == nil {
		t.Fatal("expected redirect to external URL to be rejected")
	}
}

func makeZipArchive(t *testing.T, files map[string][]byte, symlinks map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range symlinks {
		hdr := &zip.FileHeader{Name: name}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(target))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func makeTarGzArchive(t *testing.T, files map[string][]byte, symlinks map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range symlinks {
		hdr := &tar.Header{
			Name:     name,
			Linkname: target,
			Mode:     0o777,
			Typeflag: tar.TypeSymlink,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestZipSlipAndTarSlipRejection(t *testing.T) {
	badPaths := []string{
		"../escape.txt",
		"Release/../../escape.txt",
		"..\\escape.txt",
		"/etc/passwd",
		"C:/Windows/evil.dll",
	}
	for _, bad := range badPaths {
		zipPath := makeZipArchive(t, map[string][]byte{bad: []byte("pwn")}, nil)
		dest := filepath.Join(t.TempDir(), "out")
		if err := ExtractZipSafe(zipPath, dest); err == nil {
			t.Errorf("ExtractZipSafe accepted malicious path %q", bad)
		}

		tarPath := makeTarGzArchive(t, map[string][]byte{bad: []byte("pwn")}, nil)
		dest2 := filepath.Join(t.TempDir(), "out2")
		if err := ExtractTarGzSafe(tarPath, dest2); err == nil {
			t.Errorf("ExtractTarGzSafe accepted malicious path %q", bad)
		}
	}

	// Symlinks must be rejected in both zip and tar.gz.
	symZip := makeZipArchive(t, nil, map[string]string{"link": "/etc/passwd"})
	if err := ExtractZipSafe(symZip, t.TempDir()); err == nil {
		t.Fatal("ExtractZipSafe accepted symlink")
	}
	symTar := makeTarGzArchive(t, nil, map[string]string{"link": "/etc/passwd"})
	if err := ExtractTarGzSafe(symTar, t.TempDir()); err == nil {
		t.Fatal("ExtractTarGzSafe accepted symlink")
	}

	// Valid archives succeed.
	goodZip := makeZipArchive(t, map[string][]byte{"Release/whisper-server.exe": []byte("bin")}, nil)
	zDest := t.TempDir()
	if err := ExtractZipSafe(goodZip, zDest); err != nil {
		t.Fatalf("ExtractZipSafe valid failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(zDest, "Release", "whisper-server.exe")); err != nil {
		t.Fatalf("expected extracted file: %v", err)
	}

	goodTar := makeTarGzArchive(t, map[string][]byte{"bin/whisper-server": []byte("elf")}, nil)
	tDest := t.TempDir()
	if err := ExtractTarGzSafe(goodTar, tDest); err != nil {
		t.Fatalf("ExtractTarGzSafe valid failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tDest, "bin", "whisper-server")); err != nil {
		t.Fatalf("expected extracted tar file: %v", err)
	}
}

func TestConfigPersistenceAndValidation(t *testing.T) {
	dir := t.TempDir()
	em := &recordingEmitter{}
	m := NewManager(dir, em, noGPUProbe, WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound }))
	defer m.Shutdown()

	// Reject remote server URL.
	bad := DefaultConfig()
	bad.CustomServerURL = "https://api.openai.com/v1/audio/transcriptions"
	if _, err := m.UpdateConfig(bad); err == nil {
		t.Fatal("expected error for remote customServerUrl")
	}

	// Reject unknown model ID and out-of-range hold delay.
	badModel := DefaultConfig()
	badModel.ModelID = "nonexistent"
	if _, err := m.UpdateConfig(badModel); err == nil {
		t.Fatal("expected error for unknown model")
	}
	badHold := DefaultConfig()
	badHold.HoldDelayMs = 50
	if _, err := m.UpdateConfig(badHold); err == nil {
		t.Fatal("expected error for holdDelayMs < 100")
	}

	// Valid config persists atomically and reloads across restarts.
	want := Config{
		Enabled:         true,
		ModelID:         "small.en",
		AutoSend:        true,
		LivePreview:     false,
		HoldDelayMs:     450,
		Language:        "en",
		CustomServerURL: "http://127.0.0.1:8178/inference",
		GPUAcceleration: GPUModeAuto,
	}
	st, err := m.UpdateConfig(want)
	if err != nil {
		t.Fatalf("UpdateConfig valid: %v", err)
	}
	if st.Config != want || st.EngineKind != EngineKindCustomURL || !st.EngineInstalled || !st.ActiveModelReady {
		t.Fatalf("unexpected status after UpdateConfig: %+v", st)
	}

	cfgFile := filepath.Join(dir, "voice", "config.json")
	if _, err := os.Stat(cfgFile); err != nil {
		t.Fatalf("expected persisted config.json: %v", err)
	}

	// Fresh manager reloads persisted config.
	m2 := NewManager(dir, nil, noGPUProbe, WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound }))
	defer m2.Shutdown()
	if got := m2.Status().Config; got != want {
		t.Fatalf("reloaded config = %+v, want %+v", got, want)
	}

	// Corrupt config falls back safely to defaults.
	if err := os.WriteFile(cfgFile, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	m3 := NewManager(dir, nil, noGPUProbe, WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound }))
	defer m3.Shutdown()
	if got := m3.Status().Config; got != DefaultConfig() {
		t.Fatalf("corrupt config fallback = %+v, want %+v", got, DefaultConfig())
	}
}

func TestInstallEngineAndDownloadModelWithProgress(t *testing.T) {
	zipFile := makeZipArchive(t, map[string][]byte{
		"Release/whisper-server.exe": []byte("fake-win-server"),
		"Release/whisper-cli.exe":    []byte("fake-win-cli"),
		"Release/ggml.dll":           []byte("fake-dll"),
	}, nil)
	zipBytes, err := os.ReadFile(zipFile)
	if err != nil {
		t.Fatal(err)
	}
	modelBytes := bytes.Repeat([]byte("GGML"), 1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/whisper-bin-x64.zip":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
		case "/ggml-base.en.bin":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(modelBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	em := &recordingEmitter{}
	m := NewManager(
		t.TempDir(),
		em,
		noGPUProbe,
		WithPlatform("windows", "amd64"),
		WithEngineBaseURL(srv.URL),
		WithModelURLOverride("base.en", srv.URL+"/ggml-base.en.bin"),
		WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound }),
	)
	defer m.Shutdown()

	st, err := m.InstallEngine(context.Background())
	if err != nil {
		t.Fatalf("InstallEngine: %v", err)
	}
	if !st.EngineInstalled || st.EngineKind != EngineKindServer || st.Downloading {
		t.Fatalf("unexpected status after InstallEngine: %+v", st)
	}

	st, err = m.DownloadModel(context.Background(), "base.en")
	if err != nil {
		t.Fatalf("DownloadModel: %v", err)
	}
	if !st.ActiveModelReady || st.Downloading || st.DownloadProgress != 100 {
		t.Fatalf("unexpected status after DownloadModel: %+v", st)
	}
	if len(em.snapshot()) < 2 {
		t.Fatalf("expected voice:status progress events, got %d", len(em.snapshot()))
	}

	// macOS without Homebrew binary returns clear guidance.
	macMgr := NewManager(
		t.TempDir(),
		nil,
		noGPUProbe,
		WithPlatform("darwin", "arm64"),
		WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound }),
	)
	defer macMgr.Shutdown()
	if _, err := macMgr.InstallEngine(context.Background()); err == nil || !strings.Contains(err.Error(), "brew install whisper-cpp") {
		t.Fatalf("expected brew install whisper-cpp guidance on darwin, got %v", err)
	}
}

func TestTranscribeHTTPMockServerAndOpenAIFallback(t *testing.T) {
	// 1. Standard whisper.cpp /inference server.
	var gotLang, gotTemp, gotFormat, gotPrompt, gotFilename string
	whisperSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inference" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotLang = r.FormValue("language")
		gotTemp = r.FormValue("temperature")
		gotFormat = r.FormValue("response_format")
		gotPrompt = r.FormValue("prompt")
		file, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotFilename = hdr.Filename
		_, _ = io.ReadAll(file)
		_ = file.Close()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "  [Music] deploy the fix [BLANK_AUDIO] ",
		})
	}))
	defer whisperSrv.Close()

	m := NewManager(t.TempDir(), nil, noGPUProbe)
	defer m.Shutdown()
	cfg := DefaultConfig()
	cfg.CustomServerURL = whisperSrv.URL
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	res, err := m.TranscribeWAV(context.Background(), makeTestWAV(400), TranscribeOptions{
		Language: "en",
		Prompt:   "ApexCode",
	})
	if err != nil {
		t.Fatalf("TranscribeWAV /inference: %v", err)
	}
	if res.Text != "deploy the fix" {
		t.Fatalf("cleaned text = %q, want %q", res.Text, "deploy the fix")
	}
	if gotFilename != "audio.wav" || gotTemp != "0.0" || gotFormat != "json" || gotLang != "en" || gotPrompt != "ApexCode" {
		t.Fatalf("unexpected multipart fields: file=%q temp=%q fmt=%q lang=%q prompt=%q", gotFilename, gotTemp, gotFormat, gotLang, gotPrompt)
	}

	// 2. OpenAI-compatible local server (/v1/audio/transcriptions) with automatic fallback from 404 /inference.
	var openAIModel string
	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(4 << 20)
		openAIModel = r.FormValue("model")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "open source whisper"})
	}))
	defer openAISrv.Close()

	cfg.CustomServerURL = openAISrv.URL
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	res, err = m.TranscribeWAV(context.Background(), makeTestWAV(400), TranscribeOptions{})
	if err != nil {
		t.Fatalf("TranscribeWAV OpenAI fallback: %v", err)
	}
	if res.Text != "open source whisper" || openAIModel != "base.en" {
		t.Fatalf("OpenAI fallback result = %+v model=%q", res, openAIModel)
	}
}

func TestPreviewCancelledByFinalTranscription(t *testing.T) {
	previewStarted := make(chan struct{})
	var previewCancelled atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(4 << 20)
		if r.FormValue("prompt") == "slow-preview" {
			close(previewStarted)
			<-r.Context().Done()
			previewCancelled.Store(true)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "final transcript wins"})
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil, noGPUProbe)
	defer m.Shutdown()
	cfg := DefaultConfig()
	cfg.CustomServerURL = srv.URL
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	wav := makeTestWAV(320)
	previewErrCh := make(chan error, 1)
	go func() {
		_, err := m.TranscribeWAV(context.Background(), wav, TranscribeOptions{
			IsPreview: true,
			Prompt:    "slow-preview",
		})
		previewErrCh <- err
	}()

	select {
	case <-previewStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for preview request to start")
	}

	start := time.Now()
	finalRes, err := m.TranscribeWAV(context.Background(), wav, TranscribeOptions{IsPreview: false})
	if err != nil {
		t.Fatalf("final TranscribeWAV failed: %v", err)
	}
	if finalRes.Text != "final transcript wins" {
		t.Fatalf("final text = %q, want %q", finalRes.Text, "final transcript wins")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("final transcription took too long (%v), appears blocked by preview", time.Since(start))
	}

	select {
	case pErr := <-previewErrCh:
		if !errors.Is(pErr, context.Canceled) {
			t.Fatalf("expected cancelled preview error, got %v", pErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("preview goroutine did not exit after cancellation")
	}
}

func buildMockBinary(t *testing.T, dir, name, src string) string {
	t.Helper()
	goFile := filepath.Join(dir, name+".go")
	if err := os.WriteFile(goFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	outName := name
	if runtime.GOOS == "windows" {
		outName += ".exe"
	}
	outPath := filepath.Join(dir, outName)
	cmd := exec.Command("go", "build", "-o", outPath, goFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build mock %s failed: %v\n%s", name, err, string(out))
	}
	return outPath
}

func TestManagedWhisperServerLifecycleAndCLIFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in -short mode")
	}

	buildDir := t.TempDir()

	// 1. Build a lightweight mock whisper-server binary that speaks /health and /inference.
	serverSrc := `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
)

func main() {
	host := flag.String("host", "127.0.0.1", "")
	port := flag.Int("port", 0, "")
	model := flag.String("m", "", "")
	noTS := flag.Bool("no-timestamps", false, "")
	flag.Parse()
	if *port <= 0 || *model == "" || !*noTS {
		fmt.Fprintln(os.Stderr, "invalid args")
		os.Exit(2)
	}
	var calls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"ok\"}"))
	})
	mux.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": fmt.Sprintf("warm call %d [BLANK_AUDIO]", n),
		})
	})
	_ = http.ListenAndServe(fmt.Sprintf("%s:%d", *host, *port), mux)
}
`
	serverBin := buildMockBinary(t, buildDir, "whisper-server", serverSrc)

	// 2. Build a lightweight mock whisper-cli binary.
	cliSrc := `package main

import (
	"fmt"
	"os"
)

func main() {
	var wavPath, modelPath string
	for i := 1; i < len(os.Args); i++ {
		switch os.Args[i] {
		case "-f":
			if i+1 < len(os.Args) { wavPath = os.Args[i+1]; i++ }
		case "-m":
			if i+1 < len(os.Args) { modelPath = os.Args[i+1]; i++ }
		}
	}
	if wavPath == "" || modelPath == "" {
		fmt.Fprintln(os.Stderr, "missing -m or -f")
		os.Exit(2)
	}
	if _, err := os.Stat(wavPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	fmt.Println("  cli fallback hello [silence]  ")
}
`
	cliBin := buildMockBinary(t, buildDir, "whisper-cli", cliSrc)

	// Create state dir with dummy downloaded base.en model.
	stateDir := t.TempDir()
	modelFile := filepath.Join(stateDir, "voice", "models", "ggml-base.en.bin")
	if err := os.MkdirAll(filepath.Dir(modelFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelFile, []byte("mock-ggml-weights"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewManager(stateDir, nil, noGPUProbe, WithIdleTimeout(300*time.Millisecond), WithLookPath(func(string) (string, error) {
		return "", exec.ErrNotFound
	}))
	defer m.Shutdown()

	// Point to mock whisper-server binary.
	cfg := DefaultConfig()
	cfg.CustomBinaryPath = serverBin
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	st, err := m.WarmUp(context.Background())
	if err != nil {
		t.Fatalf("WarmUp failed: %v", err)
	}
	if !st.ServerRunning || st.EngineKind != EngineKindServer {
		t.Fatalf("expected warm server running, got %+v", st)
	}

	wav := makeTestWAV(320)
	r1, err := m.TranscribeWAV(context.Background(), wav, TranscribeOptions{IsPreview: true})
	if err != nil || r1.Text != "warm call 1" {
		t.Fatalf("first warm call = (%+v, %v), want 'warm call 1'", r1, err)
	}
	r2, err := m.TranscribeWAV(context.Background(), wav, TranscribeOptions{IsPreview: false})
	if err != nil || r2.Text != "warm call 2" {
		t.Fatalf("second warm call = (%+v, %v), want 'warm call 2' (same warm daemon)", r2, err)
	}

	// Verify idle timeout stops the daemon cleanly without orphans.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && m.Status().ServerRunning {
		time.Sleep(50 * time.Millisecond)
	}
	if m.Status().ServerRunning {
		t.Fatal("expected idle timeout to stop whisper-server")
	}

	// Switch to mock whisper-cli binary and verify CLI fallback.
	cfg.CustomBinaryPath = cliBin
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cliRes, err := m.TranscribeWAV(context.Background(), wav, TranscribeOptions{})
	if err != nil {
		t.Fatalf("CLI fallback TranscribeWAV failed: %v", err)
	}
	if cliRes.Text != "cli fallback hello" || cliRes.EngineKind != EngineKindCLI {
		t.Fatalf("CLI fallback result = %+v", cliRes)
	}

	// Re-start server and verify explicit Shutdown terminates it immediately.
	cfg.CustomBinaryPath = serverBin
	if _, err := m.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.WarmUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.Status().ServerRunning {
		t.Fatal("expected server running before Shutdown")
	}
	m.Shutdown()
	if m.Status().ServerRunning {
		t.Fatal("expected server stopped immediately after Shutdown")
	}
}

func fakeGPU(info GPUInfo) ManagerOption {
	return WithGPUProbe(func(string, string) GPUInfo { return info })
}

var (
	noGPUProbe = fakeGPU(GPUInfo{Backend: GPUBackendCPU})
	cudaInfo   = GPUInfo{Available: true, Backend: GPUBackendCUDA, DeviceName: "Test RTX"}
	noLookPath = WithLookPath(func(string) (string, error) { return "", exec.ErrNotFound })
)

func TestGPUConfigNormalizationAndLegacyLoad(t *testing.T) {
	for in, want := range map[string]string{"": "auto", " AUTO ": "auto", "Gpu": "gpu", "cpu": "cpu"} {
		cfg := DefaultConfig()
		cfg.GPUAcceleration = in
		got, err := NormalizeConfig(cfg)
		if err != nil || got.GPUAcceleration != want {
			t.Errorf("NormalizeConfig(%q) = (%q, %v), want %q", in, got.GPUAcceleration, err, want)
		}
	}
	bad := DefaultConfig()
	bad.GPUAcceleration = "cuda"
	if _, err := NormalizeConfig(bad); err == nil {
		t.Error("expected invalid gpuAcceleration to be rejected")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "voice", "config.json"),
		`{"version":1,"config":{"enabled":true,"modelId":"small.en","holdDelayMs":300,"language":"en"}}`)
	m := NewManager(dir, nil, noGPUProbe, noLookPath)
	defer m.Shutdown()
	if cfg := m.Status().Config; cfg.ModelID != "small.en" || cfg.GPUAcceleration != "auto" {
		t.Fatalf("legacy config loaded as %+v", cfg)
	}
}

func TestParseNvidiaSMI(t *testing.T) {
	cases := []struct {
		out  string
		name string
		ok   bool
	}{
		{"NVIDIA GeForce RTX 5080, 621.40\r\n", "NVIDIA GeForce RTX 5080", true},
		{"GPU A, 551.78\n", "GPU A", true},
		{"GPU A, 551.61\n", "", false},
		{"GPU A, 472.12\nGPU B, 560.94\n", "GPU B", true},
		{"GPU A, 560.94\nGPU B, 560.94\n", "GPU A", true},
		{"", "", false},
		{"NVIDIA-SMI has failed because it couldn't communicate with the driver.", "", false},
		{"Failed, to, parse", "", false},
		{", 621.40", "", false},
		{"GPU A, [N/A]", "", false},
	}
	for _, tc := range cases {
		name, ok := parseNvidiaSMI(tc.out)
		if name != tc.name || ok != tc.ok {
			t.Errorf("parseNvidiaSMI(%q) = (%q, %v), want (%q, %v)", tc.out, name, ok, tc.name, tc.ok)
		}
	}
}

func TestEngineAssetCandidates(t *testing.T) {
	const cuda, cpu = "whisper-bin-win-cuda-12.4.0-x64.zip", "whisper-bin-x64.zip"
	none := GPUInfo{Backend: GPUBackendCPU}
	cases := []struct {
		goos, goarch, mode string
		gpu                GPUInfo
		want               []string
	}{
		{"windows", "amd64", "auto", cudaInfo, []string{cuda, cpu}},
		{"windows", "amd64", "gpu", cudaInfo, []string{cuda, cpu}},
		{"windows", "amd64", "cpu", cudaInfo, []string{cpu}},
		{"windows", "amd64", "auto", none, []string{cpu}},
		{"windows", "arm64", "auto", cudaInfo, []string{"whisper-bin-win-cpu-arm64.zip"}},
		{"linux", "amd64", "auto", cudaInfo, []string{"whisper-bin-ubuntu-x64.tar.gz"}},
		{"linux", "arm64", "auto", none, []string{"whisper-bin-ubuntu-arm64.tar.gz"}},
	}
	for _, tc := range cases {
		assets, err := engineAssetCandidates(tc.goos, tc.goarch, tc.mode, tc.gpu)
		if err != nil {
			t.Fatalf("%s/%s: %v", tc.goos, tc.goarch, err)
		}
		var got []string
		for _, a := range assets {
			got = append(got, a.Filename)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("candidates(%s/%s, %s) = %v, want %v", tc.goos, tc.goarch, tc.mode, got, tc.want)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestGPUStatusFields(t *testing.T) {
	var probes atomic.Int32
	dir := t.TempDir()
	engine := filepath.Join(dir, "whisper-server.exe")
	writeTestFile(t, engine, "bin")
	info := cudaInfo
	m := NewManager(t.TempDir(), nil, WithPlatform("windows", "amd64"), noLookPath,
		WithGPUProbe(func(goos, goarch string) GPUInfo {
			probes.Add(1)
			return info
		}))
	defer m.Shutdown()
	cfg := DefaultConfig()
	cfg.CustomBinaryPath = engine
	st, err := m.UpdateConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !st.GPUAvailable || st.GPUBackend != "cuda" || st.GPUDeviceName != "Test RTX" || st.EngineAccelerated {
		t.Fatalf("CPU bundle status = %+v", st)
	}
	writeTestFile(t, filepath.Join(dir, "ggml-cuda.dll"), "dll")
	if st = m.Status(); !st.EngineAccelerated {
		t.Fatalf("CUDA bundle status = %+v", st)
	}
	cfg.CustomServerURL = "http://127.0.0.1:8178"
	if st, err = m.UpdateConfig(cfg); err != nil || st.EngineAccelerated {
		t.Fatalf("custom URL status = (%+v, %v), want not accelerated", st, err)
	}
	if n := probes.Load(); n != 1 {
		t.Fatalf("probe ran %d times, want 1", n)
	}

	// Without an NVIDIA GPU, only a Vulkan bundle plus loader counts as available.
	vkDir := t.TempDir()
	vkEngine := filepath.Join(vkDir, "whisper-server.exe")
	writeTestFile(t, vkEngine, "bin")
	writeTestFile(t, filepath.Join(vkDir, "ggml-vulkan.dll"), "dll")
	for _, loader := range []bool{true, false} {
		vk := NewManager(t.TempDir(), nil, WithPlatform("windows", "amd64"), noLookPath,
			fakeGPU(GPUInfo{Backend: GPUBackendCPU, VulkanLoader: loader}))
		defer vk.Shutdown()
		c := DefaultConfig()
		c.CustomBinaryPath = vkEngine
		st, err := vk.UpdateConfig(c)
		if err != nil {
			t.Fatal(err)
		}
		if st.GPUAvailable != loader || st.EngineAccelerated != loader || (st.GPUBackend == "vulkan") != loader {
			t.Fatalf("vulkan loader=%v status = %+v", loader, st)
		}
	}
}

type engineServer struct {
	URL       string
	mu        sync.Mutex
	requested []string
}

func (s *engineServer) paths() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.requested, ",")
}

// newEngineServer serves the archives by file name; a nil entry blocks until cancelled.
func newEngineServer(t *testing.T, archives map[string]map[string][]byte, blocked chan<- struct{}) *engineServer {
	t.Helper()
	data := map[string][]byte{}
	for name, files := range archives {
		if files == nil {
			data[name] = nil
			continue
		}
		b, err := os.ReadFile(makeZipArchive(t, files, nil))
		if err != nil {
			t.Fatal(err)
		}
		data[name] = b
	}
	es := &engineServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		es.mu.Lock()
		es.requested = append(es.requested, name)
		es.mu.Unlock()
		b, ok := data[name]
		switch {
		case !ok:
			http.NotFound(w, r)
		case b == nil:
			blocked <- struct{}{}
			<-r.Context().Done()
		default:
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	es.URL = srv.URL
	return es
}

func TestInstallEngineGPUBundleAndFallback(t *testing.T) {
	const cuda, cpu = "whisper-bin-win-cuda-12.4.0-x64.zip", "whisper-bin-x64.zip"
	cpuFiles := map[string][]byte{"Release/whisper-server.exe": []byte("cpu"), "Release/ggml.dll": []byte("d")}
	cudaFiles := map[string][]byte{"Release/whisper-server.exe": []byte("gpu"), "Release/ggml-cuda.dll": []byte("d")}

	newMgr := func(stateDir, url string) *Manager {
		m := NewManager(stateDir, nil, fakeGPU(cudaInfo), WithPlatform("windows", "amd64"), WithEngineBaseURL(url), noLookPath)
		t.Cleanup(m.Shutdown)
		return m
	}
	assertClean := func(t *testing.T, stateDir string) {
		t.Helper()
		for _, pattern := range []string{"voice/.engine-*", "voice/bin/.staging-*"} {
			if left, _ := filepath.Glob(filepath.Join(stateDir, filepath.FromSlash(pattern))); len(left) != 0 {
				t.Fatalf("leftover install files: %v", left)
			}
		}
	}

	t.Run("upgrade from CPU bundle", func(t *testing.T) {
		srv := newEngineServer(t, map[string]map[string][]byte{cuda: cudaFiles, cpu: cpuFiles}, nil)
		state := t.TempDir()
		stale := filepath.Join(state, "voice", "bin", "Release", "stale.dll")
		writeTestFile(t, stale, "old")
		writeTestFile(t, filepath.Join(state, "voice", "bin", "Release", "whisper-server.exe"), "old")
		st, err := newMgr(state, srv.URL).InstallEngine(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !st.EngineAccelerated || st.GPUFallbackReason != "" || srv.paths() != cuda {
			t.Fatalf("status = %+v, requested %s", st, srv.paths())
		}
		if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale file survived: %v", err)
		}
		assertClean(t, state)
	})

	for name, archives := range map[string]map[string]map[string][]byte{
		"GPU asset 404":       {cpu: cpuFiles},
		"GPU backend missing": {cuda: cpuFiles, cpu: cpuFiles},
		"GPU engine missing":  {cuda: {"Release/ggml-cuda.dll": []byte("d")}, cpu: cpuFiles},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newEngineServer(t, archives, nil)
			state := t.TempDir()
			st, err := newMgr(state, srv.URL).InstallEngine(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !st.EngineInstalled || st.EngineAccelerated || st.GPUFallbackReason == "" || st.LastError != "" ||
				strings.ContainsAny(st.GPUFallbackReason, "\r\n") || srv.paths() != cuda+","+cpu {
				t.Fatalf("status = %+v, requested %s", st, srv.paths())
			}
			assertClean(t, state)
		})
	}

	t.Run("both fail keeps live bundle", func(t *testing.T) {
		srv := newEngineServer(t, nil, nil)
		state := t.TempDir()
		live := filepath.Join(state, "voice", "bin", "Release", "whisper-server.exe")
		writeTestFile(t, live, "old")
		if _, err := newMgr(state, srv.URL).InstallEngine(context.Background()); err == nil {
			t.Fatal("expected install error")
		}
		if b, err := os.ReadFile(live); err != nil || string(b) != "old" {
			t.Fatalf("live bundle changed: (%q, %v)", b, err)
		}
		assertClean(t, state)
	})

	t.Run("failed GPU reinstall keeps live GPU bundle", func(t *testing.T) {
		srv := newEngineServer(t, map[string]map[string][]byte{cpu: cpuFiles}, nil)
		state := t.TempDir()
		release := filepath.Join(state, "voice", "bin", "Release")
		writeTestFile(t, filepath.Join(release, "whisper-server.exe"), "gpu")
		writeTestFile(t, filepath.Join(release, "ggml-cuda.dll"), "d")
		st, err := newMgr(state, srv.URL).InstallEngine(context.Background())
		if err == nil || !st.EngineAccelerated || st.LastError == "" || srv.paths() != cuda {
			t.Fatalf("err = %v, status = %+v, requested %s", err, st, srv.paths())
		}
		assertClean(t, state)
	})

	t.Run("cancelled context does not fall back", func(t *testing.T) {
		blocked := make(chan struct{}, 1)
		srv := newEngineServer(t, map[string]map[string][]byte{cuda: nil, cpu: cpuFiles}, blocked)
		state := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-blocked
			cancel()
		}()
		st, err := newMgr(state, srv.URL).InstallEngine(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if st.EngineInstalled || st.GPUFallbackReason != "" || srv.paths() != cuda {
			t.Fatalf("status = %+v, requested %s", st, srv.paths())
		}
		assertClean(t, state)
	})
}

// The mock engines log their launches next to the binary and misbehave when a
// marker file is present there.
const mockGPUServerSrc = `package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var dir string

func has(name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func record(name, line string) {
	f, _ := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, line)
	f.Close()
}

func main() {
	exe, _ := os.Executable()
	dir = filepath.Dir(exe)
	port, mode := "", "gpu"
	for i, a := range os.Args {
		if a == "--port" {
			port = os.Args[i+1]
		}
		if a == "--no-gpu" {
			mode = "cpu"
		}
	}
	record("launches.log", mode)
	gpu := mode == "gpu"
	if has("fail-all") || (gpu && has("fail-gpu-start")) {
		fmt.Fprintln(os.Stderr, "loading\nggml_cuda_init: out of memory")
		os.Exit(1)
	}
	if gpu && has("hang-gpu-start") {
		time.Sleep(time.Minute)
		os.Exit(1)
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {})
	http.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("file")
		if err != nil {
			return
		}
		b, _ := io.ReadAll(f)
		record("inference.log", fmt.Sprintf("%s %d %d", mode, len(b), len(strings.Trim(string(b[44:]), "\x00"))))
		if gpu && has("die-gpu") {
			os.Exit(1)
		}
		if gpu && has("error-gpu") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if has("hang-inference") {
			time.Sleep(time.Minute)
		}
		fmt.Fprintf(w, "{\"text\":\"%s ok\"}", mode)
	})
	_ = http.ListenAndServe("127.0.0.1:"+port, nil)
}
`

const mockGPUCLISrc = `package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	mode := "gpu"
	for _, a := range os.Args {
		if a == "--no-gpu" {
			mode = "cpu"
		}
	}
	f, _ := os.OpenFile(filepath.Join(dir, "launches.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, mode)
	f.Close()
	_, failAll := os.Stat(filepath.Join(dir, "fail-all"))
	_, failGPU := os.Stat(filepath.Join(dir, "fail-gpu-start"))
	if failAll == nil || (mode == "gpu" && failGPU == nil) {
		fmt.Fprintln(os.Stderr, "failed to create context")
		os.Exit(1)
	}
	fmt.Println(mode + " ok")
}
`

type gpuRig struct {
	t   *testing.T
	dir string
	m   *Manager
}

// newGPURig returns a Manager using a copy of engine inside a CUDA bundle.
func newGPURig(t *testing.T, engine, mode string, markers ...string) *gpuRig {
	t.Helper()
	dir := t.TempDir()
	data, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, filepath.Base(engine))
	writeTestFile(t, bin, string(data))
	writeTestFile(t, filepath.Join(dir, "ggml-cuda.dll"), "dll")
	for _, marker := range markers {
		writeTestFile(t, filepath.Join(dir, marker), "")
	}
	state := t.TempDir()
	writeTestFile(t, filepath.Join(state, "voice", "models", "ggml-base.en.bin"), "weights")
	m := NewManager(state, nil, fakeGPU(cudaInfo), WithPlatform("windows", "amd64"), noLookPath)
	t.Cleanup(m.Shutdown)
	r := &gpuRig{t: t, dir: dir, m: m}
	r.setMode(mode, bin)
	return r
}

func (r *gpuRig) setMode(mode, bin string) {
	r.t.Helper()
	cfg := r.m.Status().Config
	cfg.GPUAcceleration = mode
	if bin != "" {
		cfg.CustomBinaryPath = bin
	}
	if _, err := r.m.UpdateConfig(cfg); err != nil {
		r.t.Fatal(err)
	}
}

func (r *gpuRig) log(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.dir, name))
	return strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", ",")
}

func (r *gpuRig) transcribe() (string, error) {
	res, err := r.m.TranscribeWAV(context.Background(), makeTestWAV(320), TranscribeOptions{})
	return res.Text, err
}

func (r *gpuRig) expect(text, launches string, fellBack bool) {
	r.t.Helper()
	got, err := r.transcribe()
	if err != nil || got != text {
		r.t.Fatalf("transcribe = (%q, %v), want %q", got, err, text)
	}
	st := r.m.Status()
	if r.log("launches.log") != launches || (st.GPUFallbackReason != "") != fellBack || st.LastError != "" {
		r.t.Fatalf("launches = %q, want %q; status = %+v", r.log("launches.log"), launches, st)
	}
}

func (r *gpuRig) expectFailure(launches string) {
	r.t.Helper()
	if got, err := r.transcribe(); err == nil {
		r.t.Fatalf("expected failure, got %q", got)
	}
	if st := r.m.Status(); r.log("launches.log") != launches || st.GPUFallbackReason != "" {
		r.t.Fatalf("launches = %q, want %q; status = %+v", r.log("launches.log"), launches, st)
	}
}

func TestGPULaunchFlagsAndRuntimeFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in -short mode")
	}
	buildDir := t.TempDir()
	server := buildMockBinary(t, buildDir, "whisper-server", mockGPUServerSrc)
	cli := buildMockBinary(t, buildDir, "whisper-cli", mockGPUCLISrc)

	for _, engine := range []struct{ name, path string }{{"server", server}, {"cli", cli}} {
		t.Run(engine.name+" mode flags", func(t *testing.T) {
			for mode, want := range map[string]string{"auto": "gpu", "gpu": "gpu", "cpu": "cpu"} {
				newGPURig(t, engine.path, mode).expect(want+" ok", want, false)
			}
		})
		t.Run(engine.name+" auto falls back and stays on CPU", func(t *testing.T) {
			r := newGPURig(t, engine.path, "auto", "fail-gpu-start")
			r.expect("cpu ok", "gpu,cpu", true)
			if engine.name == "server" {
				r.m.server.Stop()
			}
			r.expect("cpu ok", "gpu,cpu,cpu", true)
			// Changing the mode clears the fallback.
			r.setMode("gpu", "")
			r.expectFailure("gpu,cpu,cpu,gpu")
			r.setMode("auto", "")
			r.expect("cpu ok", "gpu,cpu,cpu,gpu,gpu,cpu", true)
		})
		t.Run(engine.name+" no fallback in gpu mode", func(t *testing.T) {
			newGPURig(t, engine.path, "gpu", "fail-gpu-start").expectFailure("gpu")
		})
		t.Run(engine.name+" failed CPU retry records nothing", func(t *testing.T) {
			newGPURig(t, engine.path, "auto", "fail-all").expectFailure("gpu,cpu")
		})
	}

	t.Run("mode change restarts warm server", func(t *testing.T) {
		r := newGPURig(t, server, "auto")
		r.expect("gpu ok", "gpu", false)
		r.expect("gpu ok", "gpu", false)
		// Bypass UpdateConfig so only the reuse condition can restart the server.
		r.m.mu.Lock()
		r.m.cfg.GPUAcceleration = "cpu"
		r.m.mu.Unlock()
		r.expect("cpu ok", "gpu,cpu", false)
	})

	t.Run("server dies mid-transcription", func(t *testing.T) {
		r := newGPURig(t, server, "auto", "die-gpu")
		r.expect("cpu ok", "gpu,cpu", true)
		r.expect("cpu ok", "gpu,cpu", true)
		g := newGPURig(t, server, "gpu", "die-gpu")
		g.expectFailure("gpu")
	})

	t.Run("live server error is not a GPU failure", func(t *testing.T) {
		newGPURig(t, server, "auto", "error-gpu").expectFailure("gpu")
	})

	t.Run("cancelled start is not a GPU failure", func(t *testing.T) {
		r := newGPURig(t, server, "auto", "hang-gpu-start")
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		if _, err := r.m.TranscribeWAV(ctx, makeTestWAV(320), TranscribeOptions{}); err == nil {
			t.Fatal("expected timeout")
		}
		if st := r.m.Status(); st.GPUFallbackReason != "" || strings.Contains(r.log("launches.log"), "cpu") {
			t.Fatalf("fell back on cancellation: %q %+v", r.log("launches.log"), st)
		}
	})

	t.Run("stopping a starting server is not a GPU failure", func(t *testing.T) {
		r := newGPURig(t, server, "auto", "hang-gpu-start")
		errCh := make(chan error, 1)
		go func() {
			_, err := r.transcribe()
			errCh <- err
		}()
		deadline := time.Now().Add(10 * time.Second)
		for r.log("launches.log") == "" && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		r.m.server.Stop()
		if err := <-errCh; !errors.Is(err, errServerStopped) {
			t.Fatalf("err = %v, want errServerStopped", err)
		}
		if st := r.m.Status(); st.GPUFallbackReason != "" || r.log("launches.log") != "gpu" {
			t.Fatalf("fell back on stop: %q %+v", r.log("launches.log"), st)
		}
	})

	t.Run("warm up primes once per server start", func(t *testing.T) {
		r := newGPURig(t, server, "auto")
		for range 2 {
			if _, err := r.m.WarmUp(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		r.m.primeWG.Wait()
		// One second of 16 kHz mono 16-bit silence: 32000 data bytes, none non-zero.
		if got := r.log("inference.log"); got != "gpu 32044 0" {
			t.Fatalf("priming requests = %q", got)
		}
		cpu := newGPURig(t, server, "cpu")
		if _, err := cpu.m.WarmUp(context.Background()); err != nil {
			t.Fatal(err)
		}
		cpu.m.primeWG.Wait()
		if got := cpu.log("inference.log"); got != "" {
			t.Fatalf("CPU server was primed: %q", got)
		}
	})

	t.Run("warm up does not wait for priming and shutdown ends it", func(t *testing.T) {
		r := newGPURig(t, server, "auto", "hang-inference")
		start := time.Now()
		if _, err := r.m.WarmUp(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.m.Shutdown()
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Fatalf("WarmUp and Shutdown took %v", elapsed)
		}
		if st := r.m.Status(); st.LastError != "" {
			t.Fatalf("priming touched LastError: %q", st.LastError)
		}
	})
}
