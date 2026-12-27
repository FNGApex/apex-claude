// Package htmlpreview keeps agent-authored HTML in memory and renders it sandboxed and offline.
package htmlpreview

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// MaxHTMLBytes caps one preview's HTML.
	MaxHTMLBytes = 2 << 20
	// MaxPreviews is how many previews are kept; the oldest is evicted first.
	MaxPreviews = 100

	// Sandbox is the iframe sandbox. allow-same-origin must never join allow-scripts.
	Sandbox = "allow-scripts"
	// CSP blocks every external origin. frame-src 'none' also stops the sandboxed frame from navigating away.
	// It cannot block WebRTC or DNS prefetch.
	CSP = "default-src 'none'; script-src 'unsafe-inline' data: blob:; style-src 'unsafe-inline' data:; " +
		"img-src data: blob:; font-src data:; media-src data: blob:; connect-src 'none'; frame-src 'none'; " +
		"worker-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'"
	// NetworkNote describes the policy to callers.
	NetworkNote = "No network access: only inline content and data/blob URIs load."
)

// ErrNotFound reports an unknown or evicted preview ID.
var ErrNotFound = errors.New("preview not found")

// CreateRequest describes a preview. Exactly one of HTML and FilePath is set.
type CreateRequest struct {
	ThreadID string `json:"threadId"`
	Title    string `json:"title"`
	HTML     string `json:"html,omitempty"`
	FilePath string `json:"filePath,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// Preview is a stored preview's metadata. A zero Width or Height leaves the size to the viewer.
type Preview struct {
	ID          string    `json:"id"`
	ThreadID    string    `json:"threadId"`
	Title       string    `json:"title"`
	Width       int       `json:"width,omitempty"`
	Height      int       `json:"height,omitempty"`
	Bytes       int       `json:"bytes"`
	CreatedAt   time.Time `json:"createdAt"`
	Sandbox     string    `json:"sandbox"`
	CSP         string    `json:"csp"`
	NetworkNote string    `json:"networkNote"`
}

type entry struct {
	meta Preview
	html string
}

// Manager stores previews. The zero value is ready to use.
type Manager struct {
	mu      sync.Mutex
	entries []entry // oldest first
}

// Create snapshots the HTML, so later changes to a source file do not affect the preview.
func (m *Manager) Create(req CreateRequest) (Preview, error) {
	if (req.HTML == "") == (req.FilePath == "") {
		return Preview{}, errors.New("htmlpreview: set exactly one of html and filePath")
	}
	if req.Width < 0 || req.Height < 0 {
		return Preview{}, errors.New("htmlpreview: width and height must not be negative")
	}
	content := req.HTML
	if req.FilePath != "" {
		var err error
		if content, err = readHTMLFile(req.FilePath); err != nil {
			return Preview{}, fmt.Errorf("htmlpreview: %w", err)
		}
	}
	if len(content) > MaxHTMLBytes {
		return Preview{}, fmt.Errorf("htmlpreview: html is larger than %d bytes", MaxHTMLBytes)
	}

	var raw [8]byte
	_, _ = rand.Read(raw[:]) // crypto/rand.Read never fails.
	meta := Preview{
		ID:          "prev-" + hex.EncodeToString(raw[:]),
		ThreadID:    req.ThreadID,
		Title:       req.Title,
		Width:       req.Width,
		Height:      req.Height,
		Bytes:       len(content),
		CreatedAt:   time.Now(),
		Sandbox:     Sandbox,
		CSP:         CSP,
		NetworkNote: NetworkNote,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, entry{meta, content})
	if extra := len(m.entries) - MaxPreviews; extra > 0 {
		m.entries = slices.Delete(m.entries, 0, extra)
	}
	return meta, nil
}

// readHTMLFile reads an absolute, local, regular .html/.htm file. A symlink as the file itself is refused.
// It does not confine the path to a directory; the caller must if the path is untrusted.
func readHTMLFile(path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".html" && ext != ".htm" {
		return "", errors.New("filePath must end in .html or .htm")
	}
	// A UNC path would reach the network (and send Windows credentials).
	if !filepath.IsAbs(path) || strings.HasPrefix(filepath.VolumeName(path), `\\`) {
		return "", errors.New("filePath must be an absolute local path")
	}
	link, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !link.Mode().IsRegular() {
		return "", errors.New("filePath must be a regular file, not a symlink or directory")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(link, opened) {
		return "", errors.New("filePath changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxHTMLBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", errors.New("file is empty")
	}
	return string(data), nil
}

func (m *Manager) find(id string) (entry, int, error) {
	i := slices.IndexFunc(m.entries, func(e entry) bool { return e.meta.ID == id })
	if i < 0 {
		return entry{}, i, ErrNotFound
	}
	return m.entries[i], i, nil
}

// Get returns a preview's metadata.
func (m *Manager) Get(id string) (Preview, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, _, err := m.find(id)
	return e.meta, err
}

// List returns the previews of a thread, or all previews when threadID is empty, oldest first.
func (m *Manager) List(threadID string) []Preview {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Preview{}
	for _, e := range m.entries {
		if threadID == "" || e.meta.ThreadID == threadID {
			out = append(out, e.meta)
		}
	}
	return out
}

// Delete removes a preview.
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, i, err := m.find(id)
	if err == nil {
		m.entries = slices.Delete(m.entries, i, i+1)
	}
	return err
}

// RenderHTML returns a full document that runs the preview in a sandboxed iframe, so the sandbox holds even
// when the document is opened as a tab. The srcdoc frame inherits the CSP.
func (m *Manager) RenderHTML(id string) (string, error) {
	m.mu.Lock()
	e, _, err := m.find(id)
	m.mu.Unlock()
	if err != nil {
		return "", err
	}
	title := html.EscapeString(e.meta.Title)
	return `<!DOCTYPE html>
<html><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="` + CSP + `">
<title>` + title + `</title>
<style>html,body{margin:0;height:100%}iframe{display:block;border:0;width:100%;height:100%}</style>
</head><body>
<iframe sandbox="` + Sandbox + `" title="` + title + `" srcdoc="` + html.EscapeString(e.html) + `"></iframe>
</body></html>
`, nil
}
