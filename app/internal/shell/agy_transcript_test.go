package shell

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func attachTestThread(m *SessionManager, id, harness, sessionID string, archived bool) *thread {
	t := m.newThread(id, "", id)
	t.harness = harness
	t.sessionID = sessionID
	t.archived = archived
	m.regMu.Lock()
	m.threads[id] = t
	m.order = append(m.order, t)
	m.regMu.Unlock()
	return t
}

func writeTestFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestGetAgyConversationLog(t *testing.T) {
	appData := t.TempDir()
	var buf bytes.Buffer
	for i := 1; i <= 95; i++ {
		content := fmt.Sprintf("step %d", i)
		if i == 95 {
			content = strings.Repeat("x", 200_000)
		}
		line, err := json.Marshal(map[string]any{
			"step_index": i,
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": "2026-12-17T20:00:00Z",
			"model":      "gemini-4-helium",
			"content":    content,
			"tool_calls": []map[string]string{{"name": "read_file"}, {"name": "edit_file"}},
		})
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		buf.Write(line)
		buf.WriteString("\n")
	}
	buf.WriteString(`{"step_index":`) // malformed partial line must be skipped
	writeTestFile(t, filepath.Join(appData, "brain", "conv-log-1", ".system_generated", "logs"), "transcript.jsonl", buf.Bytes())

	m := NewSessionManager(&recorder{}, NewWorkspaceRegistry(&recorder{}))
	m.agyAppDataDirsOverride = []string{appData}
	attachTestThread(m, "t1", "agy", "sess-log", false)
	attachTestThread(m, "t2", "claude", "sess-c", false)

	entries, err := m.GetAgyConversationLog("t1", "conv-log-1")
	if err != nil {
		t.Fatalf("GetAgyConversationLog: %v", err)
	}
	if len(entries) != 80 || entries[0].StepIndex != 16 || entries[79].StepIndex != 95 {
		t.Fatalf("unexpected window: len=%d %+v", len(entries), entries)
	}
	last := entries[79]
	if n := utf8.RuneCountInString(last.Content); n != 1200 {
		t.Fatalf("expected truncated content of 1200 runes, got %d", n)
	}
	if !reflect.DeepEqual(last.ToolNames, []string{"read_file", "edit_file"}) {
		t.Fatalf("unexpected tool names: %v", last.ToolNames)
	}
	if _, err := m.GetAgyConversationLog("t1", "../escape"); err == nil {
		t.Fatal("expected error for path-traversal conversationId")
	}
	for _, c := range []struct{ thread, conversation string }{{"t1", "missing"}, {"t2", "conv-log-1"}} {
		got, err := m.GetAgyConversationLog(c.thread, c.conversation)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("GetAgyConversationLog(%s, %s) = %v, %v; want empty slice", c.thread, c.conversation, got, err)
		}
	}
}

// The frontend reads these keys from both GetAgyConversationLog and SwarmService.GetMemberLog.
func TestSwarmLogEntryJSONKeys(t *testing.T) {
	raw, err := json.Marshal(SwarmLogEntry{
		StepIndex: 1, Type: "t", Status: "s", CreatedAt: "c", Model: "m", Content: "x", ToolNames: []string{"n"},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	want := []string{"content", "createdAt", "model", "status", "stepIndex", "toolNames", "type"}
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, want) {
		t.Fatalf("SwarmLogEntry JSON keys = %v, want %v", keys, want)
	}
	zero, err := json.Marshal(SwarmLogEntry{})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if got, want := string(zero), `{"stepIndex":0,"type":""}`; got != want {
		t.Fatalf("zero SwarmLogEntry JSON = %s, want %s", got, want)
	}
}

func TestAgyAppDataDirsUsesHarnessManagerAccount(t *testing.T) {
	root := t.TempDir()
	em := &recorder{}
	hm := NewHarnessManager(root, em)
	accDir := filepath.Join(root, "harnesses", "accounts", "agy", "acc-1")
	hm.mu.Lock()
	hm.accounts = []persistedAccount{{ID: "acc-1", Harness: "agy", Label: "Work"}}
	hm.activeAccounts["agy"] = "acc-1"
	hm.mu.Unlock()

	m := NewSessionManager(em, NewWorkspaceRegistry(em))
	m.SetHarnessManager(hm)

	dirs := m.agyAppDataDirs("")
	wantFirst := filepath.Join(accDir, "antigravity-cli")
	if len(dirs) == 0 || dirs[0] != wantFirst {
		t.Fatalf("expected first dir %q, got %v", wantFirst, dirs)
	}
}
