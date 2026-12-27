package mcpserver

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apex/internal/globalstore"
)

func setupMCPRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	skillDir := filepath.Join(root, ".agents", "skills", "orchestrator")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: orchestrator\ndescription: main coordinator\nmetadata:\n  kind: agent\n---\n# Orch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func callRPC(t *testing.T, srv *Server, method string, params any) rpcResponse {
	t.Helper()
	var pRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		pRaw = b
	}
	resp := srv.Handle(rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  method,
		Params:  pRaw,
	})
	if resp == nil {
		t.Fatalf("nil response for %s", method)
	}
	return *resp
}

func TestWorkerRoleHidesAndDeniesWriteTools(t *testing.T) {
	root := setupMCPRepo(t)
	workerSrv := &Server{WorkDir: root, Role: RoleWorker}

	// Worker tools/list must contain ONLY the 5 read-only tools.
	tools := workerSrv.Tools()
	if len(tools) != 5 {
		t.Fatalf("worker tools count = %d, want 5", len(tools))
	}
	for _, td := range tools {
		switch td.Name {
		case "ledger_add", "ledger_update", "ledger_close", "state_sync":
			t.Fatalf("worker role exposed forbidden write tool %q", td.Name)
		}
	}

	// Calling a write tool directly as worker must return isError=true.
	resp := callRPC(t, workerSrv, "tools/call", map[string]any{
		"name":      "ledger_add",
		"arguments": map[string]any{"agent": "orchestrator", "kind": "task", "title": "illegal"},
	})
	res := resp.Result.(toolCallResult)
	if !res.IsError || !strings.Contains(res.Content[0].Text, "denied") {
		t.Fatalf("expected worker write denial, got %+v", res)
	}
}

func TestCoordinatorMCPStdioRoundTrip(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "store")
	t.Setenv(globalstore.EnvStoreDir, storeDir)
	root := setupMCPRepo(t)
	srv := &Server{WorkDir: root, Role: RoleCoordinator}

	if len(srv.Tools()) != 9 {
		t.Fatalf("coordinator tools count = %d, want 9", len(srv.Tools()))
	}

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ledger_add","arguments":{"agent":"orchestrator","kind":"task","title":"mcp test item"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ledger_update","arguments":{"agent":"orchestrator","id":1,"action":"claim","owner":"coord-a","start":true}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"board_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"toolbox_search","arguments":{"query":"coordinator"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"state_sync","arguments":{"action":"notes_append","line":"mcp global note"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"ledger_close","arguments":{"agent":"orchestrator","id":1,"reason":"done: verified via mcp"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("got %d responses, want 8:\n%s", len(lines), out.String())
	}
	for i, ln := range lines {
		if strings.Contains(ln, `"isError":true`) || strings.Contains(ln, `"error":`) {
			t.Fatalf("response %d failed: %s", i+1, ln)
		}
	}
	if !strings.Contains(lines[4], "mcp test item") {
		t.Fatalf("board_status missing added item: %s", lines[4])
	}
}
