package shell

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	agyTranscriptMaxEntries      = 80
	agyTranscriptMaxContentRunes = 1200
)

// SwarmLogEntry is a single parsed transcript step, used for native Antigravity subagent transcripts and
// apex-swarmd member logs.
type SwarmLogEntry struct {
	StepIndex int      `json:"stepIndex"`
	Type      string   `json:"type"`
	Status    string   `json:"status,omitempty"`
	CreatedAt string   `json:"createdAt,omitempty"`
	Model     string   `json:"model,omitempty"`
	Content   string   `json:"content,omitempty"`
	ToolNames []string `json:"toolNames,omitempty"`
}

type rawAgyTranscriptLine struct {
	StepIndex int             `json:"step_index"`
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	CreatedAt string          `json:"created_at"`
	Model     string          `json:"model"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

type agyThreadRef struct {
	harness   string
	accountID string
}

func (m *SessionManager) threadAgyRef(t *thread) agyThreadRef {
	t.mu.Lock()
	defer t.mu.Unlock()
	return agyThreadRef{
		harness:   strings.TrimSpace(t.harness),
		accountID: strings.TrimSpace(t.accountID),
	}
}

// agyAppDataDirs resolves candidate Antigravity app-data directories for the given accountID.
func (m *SessionManager) agyAppDataDirs(accountID string) []string {
	m.regMu.RLock()
	override := slices.Clone(m.agyAppDataDirsOverride)
	harnesses := m.harnesses
	m.regMu.RUnlock()

	if len(override) > 0 {
		out := make([]string, 0, len(override))
		seen := make(map[string]struct{}, len(override))
		for _, d := range override {
			clean := filepath.Clean(strings.TrimSpace(d))
			if clean == "" || clean == "." {
				continue
			}
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
		return out
	}

	var out []string
	seen := make(map[string]struct{}, 3)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	if harnesses != nil {
		if accDir := harnesses.resolveAccountDir("agy", accountID); accDir != "" {
			add(filepath.Join(accDir, "antigravity-cli"))
		}
		if accountID != "" {
			if activeDir := harnesses.resolveAccountDir("agy", ""); activeDir != "" {
				add(filepath.Join(activeDir, "antigravity-cli"))
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".gemini", "antigravity-cli"))
	}
	return out
}

func isSafePathSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\")
}

// GetAgyConversationLog reads the recent steps from an Antigravity native subagent's on-disk transcript.jsonl
// by conversationId (validated to prevent path traversal). Non-agy threads return an empty slice.
func (m *SessionManager) GetAgyConversationLog(threadID, conversationID string) ([]SwarmLogEntry, error) {
	t, err := m.get(threadID)
	if err != nil {
		return []SwarmLogEntry{}, err
	}
	ref := m.threadAgyRef(t)
	if !strings.EqualFold(ref.harness, "agy") {
		return []SwarmLogEntry{}, nil
	}
	cid := strings.TrimSpace(conversationID)
	if !isSafePathSegment(cid) {
		return []SwarmLogEntry{}, fmt.Errorf("invalid conversation id: %q", conversationID)
	}
	for _, appDataDir := range m.agyAppDataDirs(ref.accountID) {
		logPath := filepath.Join(appDataDir, "brain", cid, ".system_generated", "logs", "transcript.jsonl")
		if info, statErr := os.Stat(logPath); statErr == nil && !info.IsDir() {
			return readAgyTranscript(logPath, agyTranscriptMaxEntries)
		}
	}
	return []SwarmLogEntry{}, nil
}

func readAgyTranscript(path string, maxEntries int) ([]SwarmLogEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SwarmLogEntry{}, nil
		}
		return []SwarmLogEntry{}, err
	}
	defer f.Close()

	entries := make([]SwarmLogEntry, 0)
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var raw rawAgyTranscriptLine
			if json.Unmarshal(trimmed, &raw) == nil {
				entry := SwarmLogEntry{
					StepIndex: raw.StepIndex,
					Type:      raw.Type,
					Status:    raw.Status,
					CreatedAt: raw.CreatedAt,
					Model:     raw.Model,
					Content:   decodeTranscriptContent(raw.Content, agyTranscriptMaxContentRunes),
				}
				if len(raw.ToolCalls) > 0 {
					names := make([]string, 0, len(raw.ToolCalls))
					for _, tc := range raw.ToolCalls {
						if n := strings.TrimSpace(tc.Name); n != "" {
							names = append(names, n)
						}
					}
					if len(names) > 0 {
						entry.ToolNames = names
					}
				}
				entries = append(entries, entry)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			break
		}
	}

	if maxEntries > 0 && len(entries) > maxEntries {
		entries = entries[len(entries)-maxEntries:]
	}
	return entries, nil
}

func decodeTranscriptContent(raw json.RawMessage, maxRunes int) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		s = string(trimmed)
	}
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}
