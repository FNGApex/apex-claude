package mcpbroker

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestRequestSecretSchema(t *testing.T) {
	b := questionBroker(t, secretStreamBackend{})
	var list struct {
		Result struct {
			Tools []toolDefinition
		}
	}
	if err := json.Unmarshal([]byte(bodyAs(t, b, "top", listCall)), &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Result.Tools {
		if tool.Name != ToolRequestSecret {
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"enum":["file"]`, `"default":"file"`, `"required":["label"]`, `"additionalProperties":false`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("missing %q in %s", want, raw)
			}
		}
		if strings.Contains(string(raw), "env") || strings.Contains(string(raw), "saveToVault") {
			t.Errorf("obsolete option advertised in %s", raw)
		}
		for _, want := range []string{
			"path to a temporary file", "never the secret value", "POSIX mode 0600", "protected permissions on Windows",
			"expires 15 minutes from creation, or earlier on session end or app shutdown",
			"Pass the path", "Never read, print or copy", "bypass restrictions", "expose the secret in model context",
			"Codex Windows sandbox commands running as separate sandbox accounts cannot read the file",
			"Commands running as the operator may still have access",
			"ask the operator to perform the step", "separately configured named vault credential", "permitted vault tools",
		} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("request_secret description missing %q", want)
			}
		}
		return
	}
	t.Fatal("request_secret missing from tools/list")
}

func TestRequestSecretValidatesDeliveryBeforeDispatch(t *testing.T) {
	var calls int
	b := questionBroker(t, secretStreamBackend{
		requestSecret: func(_ context.Context, _ string, args RequestSecretArgs) (any, error) {
			calls++
			if args.Delivery != "file" {
				t.Errorf("backend received delivery %q", args.Delivery)
			}
			return nil, nil
		},
	})
	for _, fields := range []string{"", `,"delivery":""`, `,"delivery":"file"`} {
		args := json.RawMessage(`{"label":"Token"` + fields + `}`)
		if _, err := b.callTool(t.Context(), "top", ToolRequestSecret, args); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Fatalf("expected 3 file requests, got %d", calls)
	}
	for _, fields := range []string{
		`"delivery":"env"`, `"envVar":"FAKE_PRIVATE","delivery":"env"`, `"delivery":"file","envVar":"FAKE_PRIVATE"`,
		`"delivery":"FAKE_PRIVATE"`, `"delivery":"FILE"`, `"delivery":" file"`, `"delivery":"file "`, `"delivery":" "`,
		`"delivery":null`, `"delivery":false`, `"delivery":1`, `"delivery":["file"]`, `"delivery":{"FAKE_PRIVATE":true}`,
		`"delivery":"env","delivery":"file"`, `"FAKE_PRIVATE":true`,
		`"saveToVault":true`, `"delivery":"file","saveToVault":false`,
	} {
		args := json.RawMessage(`{"label":"Token",` + fields + `}`)
		out, err := b.callTool(t.Context(), "top", ToolRequestSecret, args)
		if out != nil || err == nil || err.Code != codeInvalidParams || strings.Contains(err.Message, "FAKE_PRIVATE") ||
			!strings.Contains(err.Message, `Plaintext "env" delivery is disabled for security`) || !strings.Contains(err.Message, `delivery: "file"`) {
			t.Errorf("expected actionable invalid-params error for %s, got %+v", fields, err)
		}
	}
	if calls != 3 {
		t.Fatal("invalid arguments reached the backend")
	}
}

func TestRequestSecretRejectsEnvOverHTTP(t *testing.T) {
	b := questionBroker(t, secretStreamBackend{
		requestSecret: func(context.Context, string, RequestSecretArgs) (any, error) {
			t.Error("invalid delivery reached the backend")
			return nil, nil
		},
	})
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"FAKE_PRIVATE","delivery":"env"}}}`
	for _, tc := range []struct{ accept, body string }{
		{"application/json", call}, {"text/event-stream", call}, {"application/json", "[" + call + "]"},
	} {
		resp := postAs(t, t.Context(), b, "top", tc.accept, tc.body)
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"code":-32602`) || strings.Contains(string(raw), "FAKE_PRIVATE") || strings.Contains(string(raw), `"result"`) {
			t.Errorf("unexpected error response: %s", raw)
		}
	}
}
