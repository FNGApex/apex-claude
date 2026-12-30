package shell

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"apex/app/internal/mcpbroker"
)

func TestParityRequestSecretRejectsInvalidDeliveryBeforePrompt(t *testing.T) {
	em := &fakeEmitter{}
	svc := NewParityService(t.TempDir(), em, nil)
	t.Cleanup(svc.Shutdown)
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // A regression that queues a prompt must not hang the test.
	for _, mode := range []mcpbroker.SecretDelivery{"env", "ENV", "FILE", " file", "file ", " ", "FAKE_PRIVATE"} {
		got, err := svc.RequestSecret(ctx, SecretRequest{Label: "Token", Delivery: mode})
		if got != (SecretDeliveryResult{}) || err == nil || err.Error() != mcpbroker.SecretDeliveryError {
			t.Errorf("expected safe delivery error for %q, got %+v, %v", mode, got, err)
		}
	}
	for _, mode := range []string{"null", "true", "0", "[]", "{}"} {
		var req SecretRequest
		if err := json.Unmarshal([]byte(`{"delivery":`+mode+`}`), &req); err == nil {
			t.Errorf("decoded non-string delivery %s", mode)
		}
	}
	if em.count(EventSecretRequestChanged) != 0 || len(svc.ListPendingSecrets()) != 0 {
		t.Fatal("invalid delivery prompted the operator")
	}
}

func TestRequestSecretThroughMCP(t *testing.T) {
	const secret = "FAKE_OPERATOR_SECRET_124_OnlyInFile"
	for _, tc := range []struct{ name, fields string }{
		{"json", ""}, {"batch", `,"delivery":""`}, {"stream", `,"delivery":"file"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			em := &fakeEmitter{}
			svc := NewParityService(t.TempDir(), em, nil)
			t.Cleanup(svc.Shutdown)
			manager := &SessionManager{}
			manager.SetParityService(svc)
			b, err := mcpbroker.Start(manager)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })
			token, err := b.IssueToken("caller")
			if err != nil {
				t.Fatal(err)
			}
			body := `{"jsonrpc":"2.0","id":124,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Token"` + tc.fields + `},"_meta":{"progressToken":"wait"}}}`
			if tc.name == "batch" {
				body = "[" + body + "]"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL(), strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			accept := "application/json"
			if tc.name == "stream" {
				accept = "text/event-stream"
			}
			req.Header.Set("Accept", accept)
			done := make(chan struct{})
			var resp *http.Response
			go func() {
				defer close(done)
				resp, err = http.DefaultClient.Do(req)
			}()

			pending := waitForPendingSecret(t, svc, 1)
			if pending[0].ThreadID != "caller" || pending[0].Delivery != "file" {
				t.Fatal("expected file prompt for authenticated caller")
			}
			if submitErr := svc.SubmitSecret(pending[0].ID, secret); submitErr != nil {
				t.Fatal("failed to submit test secret")
			}
			<-done
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), accept) {
				t.Fatalf("unexpected MCP response: %s %s", resp.Status, resp.Header.Get("Content-Type"))
			}
			list, err := json.Marshal(pending)
			if err != nil {
				t.Fatal(err)
			}
			events := em.secretEventsJSON(t)
			if !strings.Contains(events, pending[0].ID) || em.count(EventSecretRequestChanged) != 2 || len(svc.ListPendingSecrets()) != 0 {
				t.Fatal("expected one prompt and one resolution")
			}
			for _, data := range []string{string(raw), string(list), events} {
				if strings.Contains(data, secret) || strings.Contains(data, `"value"`) || strings.Contains(data, "envVar") {
					t.Fatal("secret or obsolete field in response, pending list, or event")
				}
			}
			checkSecretFileResponse(t, tc.name, raw, secret)
		})
	}
}

func checkSecretFileResponse(t *testing.T, transport string, raw []byte, secret string) {
	t.Helper()
	switch transport {
	case "batch":
		var batch []json.RawMessage
		if err := json.Unmarshal(raw, &batch); err != nil || len(batch) != 1 {
			t.Fatal("expected a single batch result")
		}
		raw = batch[0]
	case "stream":
		var final string
		for line := range strings.SplitSeq(string(raw), "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				final = data
			}
		}
		raw = []byte(final)
	}
	var reply struct {
		ID     int
		Result struct {
			Content           []struct{ Type, Text string }
			StructuredContent map[string]any
			IsError           bool
		}
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	result := reply.Result
	if reply.ID != 124 || result.IsError || len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatal("expected a successful tool response with one text block")
	}
	var text map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &text); err != nil {
		t.Fatal(err)
	}
	path, _ := result.StructuredContent["filePath"].(string)
	want := map[string]any{"approved": true, "delivery": "file", "filePath": path}
	if path == "" || !reflect.DeepEqual(result.StructuredContent, want) || !reflect.DeepEqual(text, want) {
		t.Fatal("expected only approval, file delivery, and path in both content formats")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != secret {
		t.Fatal("returned path does not contain the test secret")
	}
}
