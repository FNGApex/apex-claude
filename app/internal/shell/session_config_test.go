package shell

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"apex/app/internal/acp"
)

func TestMergeConfigOptionModels(t *testing.T) {
	opts := []acp.ConfigOption{
		{
			ID:           "model",
			Category:     "model",
			Type:         "select",
			CurrentValue: "gpt-5-codex",
			Options: []acp.ConfigOptionValue{
				{Value: "gpt-5-codex", Name: "GPT-5 Codex"},
				{Value: "o3", Name: "o3"},
			},
		},
		{
			ID:           "thought_level",
			Category:     "thought_level",
			Type:         "select",
			CurrentValue: "medium",
			Options: []acp.ConfigOptionValue{
				{Value: "low", Name: "Low"},
				{Value: "medium", Name: "Medium"},
				{Value: "high", Name: "High"},
			},
		},
	}
	merged := mergeConfigOptionModels(nil, opts)
	if merged == nil {
		t.Fatal("expected non-nil merged model state")
	}
	if merged.CurrentModelID != "gpt-5-codex" {
		t.Fatalf("currentModelId = %q, want gpt-5-codex", merged.CurrentModelID)
	}
	scanned, current := scanACPModels(merged, "2026-12-15T00:00:00Z")
	if current != "gpt-5-codex" {
		t.Fatalf("scanned current = %q, want gpt-5-codex", current)
	}
	if len(scanned) != 2 {
		t.Fatalf("scanned models len = %d, want 2 (%+v)", len(scanned), scanned)
	}
	if len(scanned[0].Efforts) != 3 {
		t.Fatalf("expected 3 efforts folded on first model, got %+v", scanned[0].Efforts)
	}
}

func TestManagedHarnessPackagesUseAgentClientProtocolScope(t *testing.T) {
	claude, ok := specByID("claude")
	if !ok || claude.installKind != "claude-sdk" || claude.npmPackage != "@anthropic-ai/claude-agent-sdk" {
		t.Fatalf("claude spec = %+v", claude)
	}
	codex, ok := specByID("codex")
	if !ok || codex.npmPackage != "@agentclientprotocol/codex-acp" {
		t.Fatalf("codex spec = %+v", codex)
	}
}

func TestLegacyUltracodeJSONBackwardCompatibility(t *testing.T) {
	// Legacy ui_state.json and threads.json files containing "ultracode": true must still decode cleanly.
	rawPrefs := `{"theme":"dark","fontSize":13,"acpPrefs":{"claude":{"defaultModel":"claude-opus-4","ultracode":true}}}`
	var prefs UIPrefs
	if err := json.Unmarshal([]byte(rawPrefs), &prefs); err != nil {
		t.Fatalf("unmarshal legacy UIPrefs with ultracode: %v", err)
	}
	if prefs.ACPPrefs["claude"].DefaultModel != "claude-opus-4" {
		t.Fatalf("legacy UIPrefs defaultModel = %q, want claude-opus-4", prefs.ACPPrefs["claude"].DefaultModel)
	}

	rawThreads := `{"version":1,"nextId":2,"threads":[{"threadId":"t1","title":"Claude","workspaceId":"w1","harness":"claude","cwd":"/repo","ultracode":true,"createdAt":"2026-12-01T00:00:00Z","lastSeq":1}]}`
	var tf threadsFile
	if err := json.Unmarshal([]byte(rawThreads), &tf); err != nil {
		t.Fatalf("unmarshal legacy threads.json with ultracode: %v", err)
	}
	if len(tf.Threads) != 1 || tf.Threads[0].ThreadID != "t1" {
		t.Fatalf("unexpected decoded legacy threads: %+v", tf.Threads)
	}
}

func TestClaudeSDKACPBridgeConfigOptions(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	bridgeSrc, err := os.ReadFile("claude_sdk_acp.mjs")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	sdkDir := filepath.Join(tmp, "node_modules", "@anthropic-ai", "claude-agent-sdk")
	if err := os.MkdirAll(sdkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "package.json"), []byte(`{"name":"@anthropic-ai/claude-agent-sdk","type":"module","exports":"./index.mjs"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stubSDK := `
export function query({ prompt, options }) {
  if (options?.strictMcpConfig) {
    return {
      async supportedModels() {
        return [
          { value: 'default', resolvedModel: 'claude-sonnet-4-5', displayName: 'Sonnet', description: 'Sonnet 4.5 · Default' },
          { value: 'sonnet', resolvedModel: 'claude-sonnet-4-5', displayName: 'Sonnet', description: 'Sonnet 4.5 · Fast' },
          { value: 'opus', resolvedModel: 'claude-opus-4-5', displayName: 'Opus', description: 'Opus 4.5 · Deep' },
        ];
      },
      close() {},
    };
  }
  async function* run() {
    if (prompt && typeof prompt[Symbol.asyncIterator] === 'function') {
      await prompt[Symbol.asyncIterator]().next();
    }
    yield { type: 'system', subtype: 'init', session_id: 'sdk-sess-1' };
    yield {
      type: 'assistant',
      message: {
        content: [{ type: 'text', text: JSON.stringify({ model: options.model || '', effort: options.effort || '', permissionMode: options.permissionMode || '', settings: options.settings || null, disallowedTools: options.disallowedTools || null }) }],
      },
    };
    yield { type: 'result', session_id: 'sdk-sess-1', is_error: false };
  }
  return run();
}
`
	if err := os.WriteFile(filepath.Join(sdkDir, "index.mjs"), []byte(stubSDK), 0o644); err != nil {
		t.Fatal(err)
	}
	bridgePath := filepath.Join(tmp, "claude_sdk_acp.mjs")
	if err := os.WriteFile(bridgePath, bridgeSrc, 0o644); err != nil {
		t.Fatal(err)
	}

	handler := &noopCaptureHandler{}
	client, err := acp.Start(acp.AgentConfig{
		ID:      "claude",
		Command: nodePath,
		Args:    []string{bridgePath},
	}, tmp, handler)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()
	if _, err := client.Initialize(ctx, ClientInfo); err != nil {
		t.Fatal(err)
	}
	sess, err := client.NewSession(ctx, tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.ConfigOptions) != 3 {
		t.Fatalf("session/new configOptions len = %d, want 3 (%+v)", len(sess.ConfigOptions), sess.ConfigOptions)
	}
	if ucOpt := findConfigOption(sess.ConfigOptions, "ultracode"); ucOpt != nil {
		t.Fatalf("unexpected ultracode configOption still present: %+v", ucOpt)
	}

	// session/set_model updates model.
	if err := client.SetModel(ctx, sess.SessionID, "claude-opus-4-5"); err != nil {
		t.Fatal(err)
	}
	// session/set_config_option updates effort & returns configOptions.
	opts, err := client.SetConfigOption(ctx, sess.SessionID, "thought_level", "high")
	if err != nil {
		t.Fatal(err)
	}
	if m := findConfigOption(opts, "model"); m == nil || m.CurrentValue != "claude-opus-4-5" {
		t.Fatalf("model after set_model = %+v, want claude-opus-4-5", m)
	}
	if e := findConfigOption(opts, "thought_level"); e == nil || e.CurrentValue != "high" {
		t.Fatalf("thought_level = %+v, want high", e)
	}

	// Prompt passes model and effort without any ultracode settings.
	handler.reset()
	if _, err := client.Prompt(ctx, sess.SessionID, []acp.ContentBlock{acp.TextBlock("hi")}); err != nil {
		t.Fatal(err)
	}
	var got1 struct {
		Model    string         `json:"model"`
		Effort   string         `json:"effort"`
		Settings map[string]any `json:"settings"`
	}
	text1 := handler.text()
	if err := json.Unmarshal([]byte(text1), &got1); err != nil {
		t.Fatalf("unmarshal prompt 1 output %q: %v", text1, err)
	}
	if got1.Model != "claude-opus-4-5" || got1.Effort != "high" || got1.Settings != nil {
		t.Fatalf("prompt 1 options = %+v", got1)
	}

	// Claude's question tool and session-scoped timers are disallowed exactly when ApexCode's MCP server is attached.
	disallowed := func(sessionID string) []string {
		t.Helper()
		handler.reset()
		if _, err := client.Prompt(ctx, sessionID, []acp.ContentBlock{acp.TextBlock("hi")}); err != nil {
			t.Fatal(err)
		}
		var got struct {
			DisallowedTools []string `json:"disallowedTools"`
		}
		if err := json.Unmarshal([]byte(handler.text()), &got); err != nil {
			t.Fatal(err)
		}
		return got.DisallowedTools
	}
	replaced := []string{"AskUserQuestion", "CronCreate", "CronDelete", "CronList", "ScheduleWakeup"}
	server := func(name string) acp.McpServer {
		return acp.McpServer{Type: "http", Name: name, URL: "http://127.0.0.1:9/mcp"}
	}
	if got := disallowed(sess.SessionID); got != nil {
		t.Fatalf("no MCP servers: disallowedTools = %v", got)
	}
	for name, want := range map[string][]string{"apexcode": replaced, "other": nil} {
		s, err := client.NewSession(ctx, tmp, server(name))
		if err != nil {
			t.Fatal(err)
		}
		if got := disallowed(s.SessionID); !slices.Equal(got, want) {
			t.Fatalf("server %q: disallowedTools = %v, want %v", name, got, want)
		}
	}
	if _, err := client.LoadSession(ctx, "sdk-sess-2", tmp, server("apexcode")); err != nil {
		t.Fatal(err)
	}
	if got := disallowed("sdk-sess-2"); !slices.Equal(got, replaced) {
		t.Fatalf("loaded session: disallowedTools = %v", got)
	}

	// session/load returns configOptions too.
	loaded, err := client.LoadSession(ctx, "sdk-sess-1", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.ConfigOptions) != 3 {
		t.Fatalf("session/load configOptions len = %d, want 3 (%+v)", len(loaded.ConfigOptions), loaded.ConfigOptions)
	}
}

type noopCaptureHandler struct {
	mu     sync.Mutex
	chunks []string
}

func (h *noopCaptureHandler) reset() {
	h.mu.Lock()
	h.chunks = nil
	h.mu.Unlock()
}

func (h *noopCaptureHandler) text() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.chunks, "")
}

func (h *noopCaptureHandler) SessionUpdate(n acp.SessionNotification) {
	if n.Update.Kind == acp.UpdateAgentMessageChunk {
		if s := n.Update.Chunk.Display(); s != "" {
			h.mu.Lock()
			h.chunks = append(h.chunks, s)
			h.mu.Unlock()
		}
	}
}

func (h *noopCaptureHandler) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeCancelled}}, nil
}
