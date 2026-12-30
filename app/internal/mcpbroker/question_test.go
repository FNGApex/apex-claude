package mcpbroker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// questionBackend implements only what ask_question needs; "sub" stands for a thread that may not ask.
type questionBackend struct {
	Backend
	ask func(context.Context, string, AskQuestionArgs) (AskQuestionResult, error)
}

func (questionBackend) CanAskQuestion(caller string) bool { return caller != "sub" }

func (q questionBackend) AskQuestion(ctx context.Context, caller string, args AskQuestionArgs) (AskQuestionResult, error) {
	return q.ask(ctx, caller, args)
}

type plainBackend struct{ Backend }

func questionBroker(t *testing.T, backend Backend) *Broker {
	t.Helper()
	b, err := Start(backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func postAs(t *testing.T, ctx context.Context, b *Broker, caller, accept, body string) *http.Response {
	t.Helper()
	tok, err := b.IssueToken(caller)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func bodyAs(t *testing.T, b *Broker, caller, body string) string {
	t.Helper()
	raw, err := io.ReadAll(postAs(t, context.Background(), b, caller, "", body).Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func askCall(args string) string {
	return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"ask_question","arguments":` + args + `,"_meta":{"progressToken":"tok"}}}`
}

const listCall = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

func TestAskQuestionListedAndCallableOnlyForAllowedThreads(t *testing.T) {
	calls := 0
	b := questionBroker(t, questionBackend{ask: func(_ context.Context, caller string, a AskQuestionArgs) (AskQuestionResult, error) {
		calls++
		if caller != "top" || a.Questions[0].Question != "Ship?" || a.Questions[0].Options[0].Label != "Yes" {
			t.Errorf("caller %q args %+v", caller, a)
		}
		return AskQuestionResult{Status: QuestionAnswered, RequestID: "r1", Answers: []QuestionAnswer{{Question: "Ship?", Selected: []string{"Yes"}}}}, nil
	}})
	args := `{"questions":[{"question":" Ship? ","options":[{"label":" Yes "},{"label":"No"}]}]}`

	if got := bodyAs(t, b, "top", listCall); !strings.Contains(got, `"name":"ask_question"`) {
		t.Fatalf("not listed for a top-level thread: %s", got)
	}
	if got := bodyAs(t, b, "top", askCall(args)); !strings.Contains(got, `"structuredContent":{"status":"answered","requestId":"r1","answers":[{"question":"Ship?","selected":["Yes"]}]}`) {
		t.Fatalf("answer = %s", got)
	}
	if got := bodyAs(t, b, "sub", listCall); strings.Contains(got, "ask_question") {
		t.Fatalf("listed for a subagent: %s", got)
	}
	if got := bodyAs(t, b, "sub", askCall(args)); !strings.Contains(got, "only available to top-level threads") {
		t.Fatalf("subagent call = %s", got)
	}
	if calls != 1 {
		t.Fatalf("backend called %d times, want 1", calls)
	}

	plain := questionBroker(t, plainBackend{})
	if got := bodyAs(t, plain, "top", listCall); strings.Contains(got, "ask_question") {
		t.Fatalf("listed without backend support: %s", got)
	}
	if got := bodyAs(t, plain, "top", askCall(args)); !strings.Contains(got, "unknown tool") {
		t.Fatalf("call without backend support = %s", got)
	}
}

func TestAskQuestionSchema(t *testing.T) {
	raw, err := json.Marshal(questionToolDefinitions()[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string
		Properties struct {
			Questions struct {
				MinItems int
				Items    struct {
					Required   []string
					Properties map[string]struct{ Type string }
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	q := schema.Properties.Questions
	if !slices.Equal(schema.Required, []string{"questions"}) || q.MinItems != 1 || !slices.Equal(q.Items.Required, []string{"question"}) {
		t.Fatalf("schema = %s", raw)
	}
	for name, typ := range map[string]string{"question": "string", "options": "array", "isMultiSelect": "boolean", "allowOther": "boolean"} {
		if q.Items.Properties[name].Type != typ {
			t.Errorf("%s type = %q, want %q", name, q.Items.Properties[name].Type, typ)
		}
	}
}

func TestAskQuestionValidation(t *testing.T) {
	b := questionBroker(t, questionBackend{ask: func(context.Context, string, AskQuestionArgs) (AskQuestionResult, error) {
		t.Error("invalid arguments reached the backend")
		return AskQuestionResult{}, nil
	}})
	for name, tc := range map[string]struct{ args, want string }{
		"no questions":     {`{"questions":[]}`, "at least one question"},
		"missing":          {`{}`, "at least one question"},
		"blank question":   {`{"questions":[{"question":"  "}]}`, "questions[0]: question must not be empty"},
		"nothing to pick":  {`{"questions":[{"question":"q","allowOther":false}]}`, "set allowOther to true"},
		"duplicate option": {`{"questions":[{"question":"ok"},{"question":"q","options":[{"label":"A"},{"label":" a "}]}]}`, `questions[1]: options[1]: label \"a\" duplicates options[0]`},
		"blank label":      {`{"questions":[{"question":"q","options":[{"label":""}]}]}`, "label must not be empty"},
		"too many":         {`{"questions":[` + strings.TrimSuffix(strings.Repeat(`{"question":"q"},`, maxQuestions+1), ",") + `]}`, "the limit is 10"},
		"long question":    {`{"questions":[{"question":"` + strings.Repeat("x", maxQuestionChars+1) + `"}]}`, "longer than 4000"},
	} {
		if got := bodyAs(t, b, "top", askCall(tc.args)); !strings.Contains(got, tc.want) || !strings.Contains(got, `"isError":true`) {
			t.Errorf("%s: got %s, want tool error with %q", name, got, tc.want)
		}
	}
	if got := bodyAs(t, b, "top", askCall(`{"questions":[{"question":"q","bogus":1}]}`)); !strings.Contains(got, "-32602") {
		t.Errorf("unknown field: %s", got)
	}

	args := AskQuestionArgs{Questions: []Question{
		{Question: "free", IsMultiSelect: true},
		{Question: "pick", Options: []QuestionOption{{Label: "A"}}},
	}}
	if err := args.Normalize(); err != nil {
		t.Fatal(err)
	}
	if q := args.Questions[0]; !*q.AllowOther || q.IsMultiSelect {
		t.Errorf("free-text question normalized to %+v", q)
	}
	if *args.Questions[1].AllowOther {
		t.Error("allowOther defaulted to true for a question with options")
	}
}

// A client that accepts event streams gets response bytes at once and progress while the operator thinks.
func TestAskQuestionStreamsProgressUntilAnswered(t *testing.T) {
	release := make(chan struct{})
	b := questionBroker(t, questionBackend{ask: func(ctx context.Context, _ string, _ AskQuestionArgs) (AskQuestionResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return AskQuestionResult{Status: QuestionDismissed, RequestID: "r1"}, nil
	}})
	b.keepAlive = 5 * time.Millisecond
	resp := postAs(t, context.Background(), b, "top", "application/json, text/event-stream", askCall(`{"questions":[{"question":"q"}]}`))
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var messages []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		messages = append(messages, data)
		if len(messages) == 2 {
			close(release)
		}
	}
	if len(messages) < 3 {
		t.Fatalf("messages = %q", messages)
	}
	if !strings.Contains(messages[0], `"method":"notifications/progress"`) || !strings.Contains(messages[0], `"progressToken":"tok"`) {
		t.Fatalf("first message = %s", messages[0])
	}
	last := messages[len(messages)-1]
	if !strings.Contains(last, `"id":7`) || !strings.Contains(last, `"status":"dismissed"`) {
		t.Fatalf("last message = %s", last)
	}
}

func TestAskQuestionClientDisconnectCancelsTheCall(t *testing.T) {
	for _, accept := range []string{"", "text/event-stream"} {
		t.Run(fmt.Sprintf("accept=%s", accept), func(t *testing.T) {
			started, cancelled := make(chan struct{}), make(chan struct{})
			b := questionBroker(t, questionBackend{ask: func(ctx context.Context, _ string, _ AskQuestionArgs) (AskQuestionResult, error) {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return AskQuestionResult{}, ctx.Err()
			}})
			tok, err := b.IssueToken("top")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL(), strings.NewReader(askCall(`{"questions":[{"question":"q"}]}`)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Accept", accept)
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			<-started
			cancel()
			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("the backend call outlived its client")
			}
		})
	}
}

type secretStreamBackend struct {
	Backend
	requestSecret func(context.Context, string, RequestSecretArgs) (any, error)
}

func (s secretStreamBackend) LinkPullRequest(context.Context, string, LinkPRArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) WatchPullRequest(context.Context, string, WatchPRArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) CILogs(context.Context, string, CILogsArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) CIRerun(context.Context, string, CIRerunArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) ScheduleTask(context.Context, string, ScheduleTaskArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) HTMLPreview(context.Context, string, HTMLPreviewArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) HTMLRender(context.Context, string, HTMLRenderArgs) (any, error) {
	return nil, nil
}

func (s secretStreamBackend) RequestSecret(ctx context.Context, caller string, args RequestSecretArgs) (any, error) {
	return s.requestSecret(ctx, caller, args)
}

func assertNoSecretValueLeak(t *testing.T, label, wire, secret string) {
	t.Helper()
	for _, needle := range []string{
		secret,
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.RawStdEncoding.EncodeToString([]byte(secret)),
		base64.URLEncoding.EncodeToString([]byte(secret)),
		base64.RawURLEncoding.EncodeToString([]byte(secret)),
		url.QueryEscape(secret),
		url.PathEscape(secret),
	} {
		if needle != "" && strings.Contains(wire, needle) {
			t.Fatalf("%s leaked secret variant %q in wire payload:\n%s", label, needle, wire)
		}
	}
}

func TestRequestSecretStreamsProgressKeepAliveAndJSONFallbackWithoutLeakingSecret(t *testing.T) {
	const operatorSecret = "sk_live_Op3r4t0r_S3cr3t!+/=987654321"

	t.Run("progress_notifications_with_token", func(t *testing.T) {
		release := make(chan struct{})
		var storedOutOfBand string
		b := questionBroker(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, caller string, args RequestSecretArgs) (any, error) {
				if caller != "top" || args.Label != "Deploy Token" {
					t.Errorf("unexpected caller=%q args=%+v", caller, args)
				}
				select {
				case <-release:
					storedOutOfBand = operatorSecret
					return map[string]any{
						"approved": true,
						"delivery": "file",
						"filePath": "/tmp/ephemeral-secrets/secret-1.tmp",
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
		b.keepAlive = 5 * time.Millisecond

		call := `{"jsonrpc":"2.0","id":19,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"sec-tok-1"}}}`
		resp := postAs(t, context.Background(), b, "top", "application/json, text/event-stream", call)
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}

		var (
			raw      strings.Builder
			comments int
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				comments++
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			messages = append(messages, data)
			if !released && len(messages) == 2 {
				released = true
				close(release)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if comments < 1 {
			t.Fatalf("expected initial keepalive comment, got %d", comments)
		}
		if len(messages) < 3 {
			t.Fatalf("expected >= 2 progress notifications + final response, got %d: %q", len(messages), messages)
		}
		for i := range 2 {
			if !strings.Contains(messages[i], `"method":"notifications/progress"`) ||
				!strings.Contains(messages[i], `"progressToken":"sec-tok-1"`) ||
				!strings.Contains(messages[i], `"message":"Waiting for the operator"`) {
				t.Fatalf("progress[%d] = %s", i, messages[i])
			}
		}
		last := messages[len(messages)-1]
		if !strings.Contains(last, `"id":19`) || !strings.Contains(last, `"approved":true`) {
			t.Fatalf("final message = %s", last)
		}
		if storedOutOfBand != operatorSecret {
			t.Fatalf("expected operator secret handled out-of-band")
		}
		assertNoSecretValueLeak(t, "progress_with_token", raw.String(), operatorSecret)
	})

	t.Run("keepalive_comments_without_progress_token", func(t *testing.T) {
		release := make(chan struct{})
		b := questionBroker(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
				select {
				case <-release:
					return map[string]any{
						"approved": true,
						"delivery": "file",
						"filePath": "/tmp/ephemeral-secrets/secret-2.tmp",
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
		b.keepAlive = 5 * time.Millisecond

		call := `{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}}`
		resp := postAs(t, context.Background(), b, "top", "text/event-stream", call)
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}

		var (
			raw      strings.Builder
			comments int
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				comments++
				if !released && comments >= 3 {
					released = true
					close(release)
				}
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				messages = append(messages, data)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if comments < 3 {
			t.Fatalf("expected initial + >= 2 periodic SSE keepalive comments, got %d", comments)
		}
		if len(messages) != 1 {
			t.Fatalf("expected only final JSON-RPC message without progressToken, got %d: %q", len(messages), messages)
		}
		if strings.Contains(raw.String(), "notifications/progress") {
			t.Fatalf("unexpected progress notification without progressToken:\n%s", raw.String())
		}
		if !strings.Contains(messages[0], `"id":20`) || !strings.Contains(messages[0], `"approved":true`) {
			t.Fatalf("final message = %s", messages[0])
		}
		assertNoSecretValueLeak(t, "keepalive_without_token", raw.String(), operatorSecret)
	})

	t.Run("error_over_sse_never_leaks_secret", func(t *testing.T) {
		release := make(chan struct{})
		b := questionBroker(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
				select {
				case <-release:
					return nil, errors.New("secret request timed out waiting for operator")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
		b.keepAlive = 5 * time.Millisecond

		call := `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token"},"_meta":{"progressToken":99}}}`
		resp := postAs(t, context.Background(), b, "top", "text/event-stream", call)

		var (
			raw      strings.Builder
			messages []string
			released bool
		)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			raw.WriteString(line)
			raw.WriteByte('\n')
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				messages = append(messages, data)
				if !released && len(messages) == 2 {
					released = true
					close(release)
				}
			}
		}
		if len(messages) < 3 {
			t.Fatalf("messages = %q", messages)
		}
		last := messages[len(messages)-1]
		if !strings.Contains(last, `"id":21`) || !strings.Contains(last, `"isError":true`) {
			t.Fatalf("final error message = %s", last)
		}
		assertNoSecretValueLeak(t, "error_over_sse", raw.String(), operatorSecret)
	})

	t.Run("json_fallback_without_event_stream_accept", func(t *testing.T) {
		b := questionBroker(t, secretStreamBackend{
			requestSecret: func(_ context.Context, _ string, _ RequestSecretArgs) (any, error) {
				return map[string]any{
					"approved": true,
					"delivery": "file",
					"filePath": "/tmp/ephemeral-secrets/secret-json.tmp",
				}, nil
			},
		})
		call := `{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"tok"}}}`
		for _, accept := range []string{"", "application/json"} {
			resp := postAs(t, context.Background(), b, "top", accept, call)
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("accept=%q: Content-Type = %q, want application/json", accept, ct)
			}
			bodyBytes, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			body := string(bodyBytes)
			if !strings.Contains(body, `"id":22`) || !strings.Contains(body, `"approved":true`) || strings.Contains(body, "event: message") {
				t.Fatalf("accept=%q: unexpected body %s", accept, body)
			}
			assertNoSecretValueLeak(t, "json_fallback", body, operatorSecret)
		}
	})
}

func TestRequestSecretClientDisconnectCancelsTheCall(t *testing.T) {
	for _, accept := range []string{"", "text/event-stream"} {
		t.Run(fmt.Sprintf("accept=%s", accept), func(t *testing.T) {
			started, cancelled := make(chan struct{}), make(chan struct{})
			b := questionBroker(t, secretStreamBackend{
				requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
					close(started)
					<-ctx.Done()
					close(cancelled)
					return nil, ctx.Err()
				},
			})
			tok, err := b.IssueToken("top")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			call := `{"jsonrpc":"2.0","id":23,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Key"}}}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL(), strings.NewReader(call))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			if accept != "" {
				req.Header.Set("Accept", accept)
			}
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			<-started
			cancel()
			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("the backend call outlived its client")
			}
		})
	}
}

func TestRequestSecretFileDeliveryStreamingAndBackendErrorSanitization(t *testing.T) {
	const canarySecret = "fake_Canary_S3cr3t!+/=424242"
	var logs strings.Builder
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() {
		log.SetOutput(previous)
		assertNoSecretValueLeak(t, "logs", logs.String(), canarySecret)
	})

	fileResult := struct {
		Approved bool   `json:"approved"`
		Delivery string `json:"delivery"`
		FilePath string `json:"filePath"`
	}{
		Approved: true,
		Delivery: "file",
		FilePath: "/tmp/ephemeral-secrets/secret-101.tmp",
	}

	t.Run("file_delivery_returns_only_path_in_json_and_streams", func(t *testing.T) {
		jsonBroker := questionBroker(t, secretStreamBackend{
			requestSecret: func(_ context.Context, _ string, _ RequestSecretArgs) (any, error) {
				return fileResult, nil
			},
		})
		const fileCallWithToken = `{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"file-prog-1"}}}`
		jsonResp := postAs(t, context.Background(), jsonBroker, "top", "application/json", fileCallWithToken)
		if ct := jsonResp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("JSON Content-Type = %q, want application/json", ct)
		}
		baselineBytes, err := io.ReadAll(jsonResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		baselineJSON := string(baselineBytes)
		assertNoSecretValueLeak(t, "json", baselineJSON, canarySecret)
		wantResult, err := json.Marshal(fileResult)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(baselineJSON, `"structuredContent":`+string(wantResult)) {
			t.Fatalf("expected approved file result in JSON response: %s", baselineJSON)
		}

		// With a progress token, wait for two notifications before approving.
		releaseProg := make(chan struct{})
		progBroker := questionBroker(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, args RequestSecretArgs) (any, error) {
				if args.Delivery != "file" {
					t.Errorf("unexpected args: %+v", args)
				}
				select {
				case <-releaseProg:
					return fileResult, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
		progBroker.keepAlive = 5 * time.Millisecond

		sseResp := postAs(t, context.Background(), progBroker, "top", "application/json, text/event-stream", fileCallWithToken)
		if ct := sseResp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
		}
		var (
			fullWire          strings.Builder
			comments          []string
			progressFrames    []string
			terminalResponses []string
			released          bool
		)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			fullWire.WriteString(line)
			fullWire.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				assertNoSecretValueLeak(t, "sse_keepalive_comment", line, canarySecret)
				comments = append(comments, line)
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			if strings.Contains(data, `"method":"notifications/progress"`) {
				assertNoSecretValueLeak(t, "sse_progress_notification", data, canarySecret)
				progressFrames = append(progressFrames, data)
				if !released && len(progressFrames) == 2 {
					released = true
					close(releaseProg)
				}
			} else {
				terminalResponses = append(terminalResponses, data)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if len(comments) < 1 || len(progressFrames) < 2 {
			t.Fatalf("expected >=1 comment and >=2 progress frames, got comments=%d progress=%d", len(comments), len(progressFrames))
		}
		if len(terminalResponses) != 1 {
			t.Fatalf("expected exactly 1 terminal JSON-RPC response, got %d: %q", len(terminalResponses), terminalResponses)
		}
		assertNoSecretValueLeak(t, "sse_with_progress", fullWire.String(), canarySecret)
		if terminalResponses[0] != baselineJSON {
			t.Fatalf("terminal SSE response differs from baseline JSON:\ngot:  %s\nwant: %s", terminalResponses[0], baselineJSON)
		}

		// Without a progress token, wait for periodic comment keepalives.
		releaseComments := make(chan struct{})
		commentBroker := questionBroker(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
				select {
				case <-releaseComments:
					return fileResult, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		})
		commentBroker.keepAlive = 5 * time.Millisecond
		const fileCallNoToken = `{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}}`
		cResp := postAs(t, context.Background(), commentBroker, "top", "text/event-stream", fileCallNoToken)
		var (
			cWire     strings.Builder
			cComments int
			cTerminal []string
			cReleased bool
		)
		cScan := bufio.NewScanner(cResp.Body)
		for cScan.Scan() {
			line := cScan.Text()
			cWire.WriteString(line)
			cWire.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				assertNoSecretValueLeak(t, "periodic_keepalive_comment", line, canarySecret)
				cComments++
				if !cReleased && cComments >= 3 {
					cReleased = true
					close(releaseComments)
				}
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				cTerminal = append(cTerminal, data)
			}
		}
		if err := cScan.Err(); err != nil {
			t.Fatalf("scan comment SSE: %v", err)
		}
		if cComments < 3 || len(cTerminal) != 1 {
			t.Fatalf("expected >=3 comments and 1 terminal response, got comments=%d terminal=%d", cComments, len(cTerminal))
		}
		assertNoSecretValueLeak(t, "sse_with_comments", cWire.String(), canarySecret)
		if cTerminal[0] != baselineJSON {
			t.Fatalf("terminal comment SSE response differs from baseline JSON:\ngot:  %s\nwant: %s", cTerminal[0], baselineJSON)
		}
	})

	t.Run("backend_error_sanitization_never_leaks_canary", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want string
		}{
			{
				name: "unexpected_backend_error",
				err:  fmt.Errorf("keychain write failed for value=%s", canarySecret),
				want: "secret request failed",
			},
			{
				name: "wrapped_canceled_with_canary",
				err:  fmt.Errorf("aborted while holding %s: %w", canarySecret, context.Canceled),
				want: "secret request cancelled",
			},
			{
				name: "wrapped_deadline_exceeded_with_canary",
				err:  fmt.Errorf("expired while holding %s: %w", canarySecret, context.DeadlineExceeded),
				want: "secret request timed out",
			},
			{
				name: "invalid_delivery_mode_with_canary",
				err:  fmt.Errorf("parity: invalid secret delivery mode %q", canarySecret),
				want: SecretDeliveryError,
			},
			{
				name: "file_delivery_required",
				err:  errors.New(SecretDeliveryError),
				want: SecretDeliveryError,
			},
			{
				name: "delivery_error_with_untrusted_suffix",
				err:  errors.New(SecretDeliveryError + " " + canarySecret),
				want: "secret request failed",
			},
		}
		for _, tc := range cases {
			for _, accept := range []string{"application/json", "text/event-stream"} {
				t.Run(tc.name+"_"+accept, func(t *testing.T) {
					b := questionBroker(t, secretStreamBackend{
						requestSecret: func(_ context.Context, _ string, _ RequestSecretArgs) (any, error) {
							return nil, tc.err
						},
					})
					b.keepAlive = 5 * time.Millisecond
					call := `{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}}`
					resp := postAs(t, context.Background(), b, "top", accept, call)
					rawBytes, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					wire := string(rawBytes)
					assertNoSecretValueLeak(t, tc.name, wire, canarySecret)
					wantText, err := json.Marshal(tc.want)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(wire, `"isError":true`) || !strings.Contains(wire, `"text":`+string(wantText)) {
						t.Fatalf("expected sanitized error %q in response, got:\n%s", tc.want, wire)
					}
				})
			}
		}
	})
}

type failingSSEWriter struct {
	mu             sync.Mutex
	header         http.Header
	status         int
	writes         int
	failOnWrite    int
	writeErr       error
	flushErr       error
	deadlineSet    bool
	writesAfterErr int
}

func newFailingSSEWriter(failOnWrite int, writeErr, flushErr error) *failingSSEWriter {
	return &failingSSEWriter{
		header:      make(http.Header),
		failOnWrite: failOnWrite,
		writeErr:    writeErr,
		flushErr:    flushErr,
	}
}

func (w *failingSSEWriter) Header() http.Header { return w.header }

func (w *failingSSEWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	w.status = statusCode
	w.mu.Unlock()
}

func (w *failingSSEWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !deadline.IsZero() {
		w.deadlineSet = true
	}
	return nil
}

func (w *failingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.failOnWrite > 0 && w.writes >= w.failOnWrite && w.writeErr != nil {
		if w.writes > w.failOnWrite {
			w.writesAfterErr++
		}
		return 0, w.writeErr
	}
	return len(p), nil
}

func (w *failingSSEWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failOnWrite > 0 && w.writes >= w.failOnWrite && w.flushErr != nil {
		return w.flushErr
	}
	return nil
}

type nonFlusherWriter struct {
	header http.Header
	buf    strings.Builder
}

func (w *nonFlusherWriter) Header() http.Header         { return w.header }
func (w *nonFlusherWriter) WriteHeader(int)             {}
func (w *nonFlusherWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func TestEventStreamAcceptQWeightProgressTokenWriteErrorsAndPanicRecovery(t *testing.T) {
	t.Run("accept_header_numeric_q_parsing", func(t *testing.T) {
		b := questionBroker(t, secretStreamBackend{
			requestSecret: func(_ context.Context, _ string, _ RequestSecretArgs) (any, error) {
				return map[string]any{"approved": true, "delivery": "file", "filePath": "/tmp/s"}, nil
			},
		})
		call := `{"jsonrpc":"2.0","id":301,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"K","delivery":"file"}}}`

		for _, rejectAccept := range []string{
			"text/event-stream;q=0",
			"text/event-stream;q=0.0",
			"text/event-stream;q=0.000",
			"application/json, text/event-stream;q=0.0",
			"text/event-stream;q=-0.1",
			"text/event-stream;q=NaN",
			"text/event-stream;q=Inf",
			"text/event-stream;q=1.5",
			"text/event-stream;q=bogus",
		} {
			resp := postAs(t, context.Background(), b, "top", rejectAccept, call)
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Accept %q: Content-Type = %q, want application/json", rejectAccept, ct)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), "event: message") {
				t.Fatalf("Accept %q unexpectedly streamed SSE: %s", rejectAccept, string(body))
			}
		}

		for _, okAccept := range []string{
			"text/event-stream;q=0.5",
			"application/json;q=0.9, text/event-stream;q=0.1",
			"text/event-stream;q=0.0, text/event-stream;q=0.8",
			"text/event-stream;q=1.000",
		} {
			resp := postAs(t, context.Background(), b, "top", okAccept, call)
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Fatalf("Accept %q: Content-Type = %q, want text/event-stream", okAccept, ct)
			}
		}
	})

	t.Run("progress_token_rejects_non_primitives_without_reflection", func(t *testing.T) {
		const reflectCanary = "reflect_canary_token_98765"
		for _, badToken := range []string{
			`{"canary":"` + reflectCanary + `"}`,
			`["` + reflectCanary + `",1]`,
			`true`,
			`false`,
			`null`,
			`1e9999`,
		} {
			release := make(chan struct{})
			b := questionBroker(t, secretStreamBackend{
				requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
					select {
					case <-release:
						return map[string]any{"approved": true, "delivery": "file", "filePath": "/tmp/ok"}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			})
			b.keepAlive = 5 * time.Millisecond

			call := `{"jsonrpc":"2.0","id":302,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"K","delivery":"file"},"_meta":{"progressToken":` + badToken + `}}}`
			resp := postAs(t, context.Background(), b, "top", "text/event-stream", call)
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Fatalf("badToken=%s: Content-Type = %q, want text/event-stream", badToken, ct)
			}
			var (
				wire     strings.Builder
				comments int
				messages []string
				released bool
			)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				wire.WriteString(line)
				wire.WriteByte('\n')
				if strings.HasPrefix(line, ":") {
					comments++
					if !released && comments >= 3 {
						released = true
						close(release)
					}
					continue
				}
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					messages = append(messages, data)
				}
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("badToken=%s scan: %v", badToken, err)
			}
			if strings.Contains(wire.String(), "notifications/progress") || strings.Contains(wire.String(), reflectCanary) {
				t.Fatalf("badToken=%s was reflected in SSE stream:\n%s", badToken, wire.String())
			}
			if len(messages) != 1 || !strings.Contains(messages[0], `"id":302`) {
				t.Fatalf("badToken=%s unexpected messages: %q", badToken, messages)
			}
		}
	})

	t.Run("write_and_flush_errors_cancel_call_and_unsupported_deadlines_ignored", func(t *testing.T) {
		// 1. Initial comment write error prevents backend execution.
		called := false
		wInit := newFailingSSEWriter(1, errors.New("broken pipe"), nil)
		serveEventStream(context.Background(), wInit, json.RawMessage("1"), nil, 5*time.Millisecond, func(context.Context) rpcResponse {
			called = true
			return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("1"), Result: map[string]any{}}
		})
		if called {
			t.Fatal("backend call should not run when initial SSE write fails")
		}
		if !wInit.deadlineSet {
			t.Fatal("expected SetWriteDeadline to be set")
		}

		// 2. Keepalive/progress write failure cancels callCtx immediately.
		for _, mode := range []string{"write_err", "flush_err"} {
			var wFail *failingSSEWriter
			if mode == "write_err" {
				wFail = newFailingSSEWriter(2, errors.New("write reset"), nil)
			} else {
				wFail = newFailingSSEWriter(2, nil, errors.New("flush reset"))
			}
			cancelled := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				serveEventStream(context.Background(), wFail, json.RawMessage("2"), json.RawMessage(`"tok"`), 5*time.Millisecond, func(callCtx context.Context) rpcResponse {
					<-callCtx.Done()
					close(cancelled)
					return rpcErrResp(json.RawMessage("2"), codeInternalError, "cancelled")
				})
			}()
			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: callCtx was not cancelled after SSE failure", mode)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: serveEventStream did not return after SSE failure", mode)
			}
			wFail.mu.Lock()
			extra := wFail.writesAfterErr
			wFail.mu.Unlock()
			if extra != 0 {
				t.Fatalf("%s: unexpected %d writes after write failure", mode, extra)
			}
		}

		// 3. httptest.ResponseRecorder (SetWriteDeadline -> ErrUnsupported) and non-Flusher writers work cleanly.
		rec := httptest.NewRecorder()
		serveEventStream(context.Background(), rec, json.RawMessage("3"), nil, 5*time.Millisecond, func(context.Context) rpcResponse {
			return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("3"), Result: map[string]string{"ok": "yes"}}
		})
		if !strings.Contains(rec.Body.String(), `"ok":"yes"`) {
			t.Fatalf("ResponseRecorder body = %s", rec.Body.String())
		}

		nf := &nonFlusherWriter{header: make(http.Header)}
		serveEventStream(context.Background(), nf, json.RawMessage("4"), nil, 5*time.Millisecond, func(context.Context) rpcResponse {
			return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("4"), Result: map[string]string{"nf": "yes"}}
		})
		if !strings.Contains(nf.buf.String(), `"nf":"yes"`) {
			t.Fatalf("nonFlusherWriter body = %s", nf.buf.String())
		}
	})

	t.Run("panic_in_streamed_backend_returns_generic_32603_without_leaking_panic", func(t *testing.T) {
		const panicCanary = "panic_S3cr3t_Canary!+/=888"
		var (
			mu          sync.Mutex
			shouldPanic = true
		)
		b := questionBroker(t, questionBackend{
			ask: func(_ context.Context, _ string, _ AskQuestionArgs) (AskQuestionResult, error) {
				mu.Lock()
				p := shouldPanic
				mu.Unlock()
				if p {
					panic("fatal backend crash with secret " + panicCanary)
				}
				return AskQuestionResult{Status: QuestionDismissed, RequestID: "r-recovered"}, nil
			},
		})
		b.keepAlive = 5 * time.Millisecond

		call := `{"jsonrpc":"2.0","id":"req-panic-7","method":"tools/call","params":{"name":"ask_question","arguments":{"questions":[{"question":"Proceed?"}]}}}`
		resp := postAs(t, context.Background(), b, "top", "text/event-stream", call)
		rawBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		wire := string(rawBytes)
		assertNoSecretValueLeak(t, "sse_panic_recovery", wire, panicCanary)

		var lastData string
		for _, line := range strings.Split(wire, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				lastData = data
			}
		}
		var rpcResp struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(lastData), &rpcResp); err != nil {
			t.Fatalf("unmarshal panic SSE response %q: %v", lastData, err)
		}
		if string(rpcResp.ID) != `"req-panic-7"` || rpcResp.Error == nil || rpcResp.Error.Code != -32603 || rpcResp.Error.Message != "internal error" {
			t.Fatalf("unexpected panic JSON-RPC response: %s", lastData)
		}

		// Server remains healthy for subsequent calls.
		mu.Lock()
		shouldPanic = false
		mu.Unlock()
		okResp := postAs(t, context.Background(), b, "top", "text/event-stream", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"ask_question","arguments":{"questions":[{"question":"Proceed?"}]}}}`)
		okBytes, err := io.ReadAll(okResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(okBytes), `"r-recovered"`) {
			t.Fatalf("broker did not recover cleanly after panic: %s", string(okBytes))
		}
	})
}

type deadlineRecordingSSEWriter struct {
	mu                     sync.Mutex
	header                 http.Header
	status                 int
	buf                    strings.Builder
	activeDeadline         time.Time
	deadlines              []time.Time
	flushes                int
	wroteWithoutDeadline   bool
	flushedWithoutDeadline bool
	uncleanedBetweenFrames bool
	frameClearedCh         chan int
}

func newDeadlineRecordingSSEWriter() *deadlineRecordingSSEWriter {
	return &deadlineRecordingSSEWriter{
		header:         make(http.Header),
		frameClearedCh: make(chan int, 32),
	}
}

func (w *deadlineRecordingSSEWriter) Header() http.Header { return w.header }

func (w *deadlineRecordingSSEWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	w.status = statusCode
	w.mu.Unlock()
}

func (w *deadlineRecordingSSEWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	if !deadline.IsZero() && !w.activeDeadline.IsZero() {
		w.uncleanedBetweenFrames = true
	}
	w.activeDeadline = deadline
	w.deadlines = append(w.deadlines, deadline)
	clearedCount := 0
	if deadline.IsZero() && w.flushes > 0 {
		clearedCount = w.flushes
	}
	w.mu.Unlock()

	if clearedCount > 0 {
		select {
		case w.frameClearedCh <- clearedCount:
		default:
		}
	}
	return nil
}

func (w *deadlineRecordingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeDeadline.IsZero() {
		w.wroteWithoutDeadline = true
	}
	return w.buf.Write(p)
}

func (w *deadlineRecordingSSEWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeDeadline.IsZero() {
		w.flushedWithoutDeadline = true
	}
	w.flushes++
}

func TestServeEventStreamClearsWriteDeadlineAfterEachFrameFlush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token json.RawMessage
	}{
		{name: "keepalive_comments", token: nil},
		{name: "progress_notifications", token: json.RawMessage(`"prog-dl-1"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newDeadlineRecordingSSEWriter()
			release := make(chan struct{})
			done := make(chan struct{})

			go func() {
				defer close(done)
				serveEventStream(context.Background(), w, json.RawMessage("55"), tc.token, 15*time.Millisecond, func(callCtx context.Context) rpcResponse {
					select {
					case <-release:
					case <-callCtx.Done():
					}
					return rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("55"), Result: map[string]any{"ok": true}}
				})
			}()

			// Wait for initial comment (frame 1) + at least 2 keepalive/progress ticks (frames 2 and 3)
			// to flush and clear their write deadlines back to time.Time{}.
			for wantFrame := 1; wantFrame <= 3; wantFrame++ {
				for {
					select {
					case got := <-w.frameClearedCh:
						if got >= wantFrame {
							goto nextFrame
						}
					case <-time.After(2 * time.Second):
						t.Fatalf("timed out waiting for frame %d write deadline clear", wantFrame)
					}
				}
			nextFrame:
			}

			close(release)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("serveEventStream did not finish")
			}

			w.mu.Lock()
			defer w.mu.Unlock()

			if w.wroteWithoutDeadline {
				t.Fatal("Write occurred while write deadline was zero")
			}
			if w.flushedWithoutDeadline {
				t.Fatal("Flush occurred while write deadline was zero")
			}
			if w.uncleanedBetweenFrames {
				t.Fatalf("write deadline was not cleared to zero between frames: %v", w.deadlines)
			}
			if !w.activeDeadline.IsZero() {
				t.Fatalf("final active write deadline = %v, want zero time.Time{}", w.activeDeadline)
			}
			if w.flushes < 4 {
				t.Fatalf("flushes = %d, want >= 4 (initial comment + >=2 ticks + terminal event)", w.flushes)
			}
			if len(w.deadlines) != 2*w.flushes {
				t.Fatalf("recorded %d SetWriteDeadline calls for %d flushes, want 2 per frame: %v", len(w.deadlines), w.flushes, w.deadlines)
			}
			for i := 0; i < w.flushes; i++ {
				armed, cleared := w.deadlines[2*i], w.deadlines[2*i+1]
				if armed.IsZero() {
					t.Fatalf("frame %d armed deadline was zero", i)
				}
				if !cleared.IsZero() {
					t.Fatalf("frame %d post-flush deadline = %v, want zero time.Time{}", i, cleared)
				}
			}
		})
	}
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func questionBrokerWithErrorLog(t *testing.T, backend Backend) (*Broker, *lockedLogBuffer) {
	t.Helper()
	b, err := Start(backend)
	if err != nil {
		t.Fatal(err)
	}
	logBuf := &lockedLogBuffer{}
	b.srv.ErrorLog = log.New(logBuf, "", 0)
	t.Cleanup(func() { _ = b.Close() })
	return b, logBuf
}

func TestRequestSecretFileDeliveryTransportsPanicRecoveryAndLogIsolation(t *testing.T) {
	const canarySecret = "sk_file_Canary_S3cr3t!+/=909090"

	type fileSecretResult struct {
		ID       string `json:"id"`
		Label    string `json:"label"`
		Approved bool   `json:"approved"`
		Status   string `json:"status"`
		Delivery string `json:"delivery"`
		FilePath string `json:"filePath"`
	}

	t.Run("file_delivery_success_never_leaks_canary_across_sse_json_batch_or_error_log", func(t *testing.T) {
		secretDir := t.TempDir()
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
			seq       int
		)
		b, logBuf := questionBrokerWithErrorLog(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, caller string, args RequestSecretArgs) (any, error) {
				if caller != "top" || args.Delivery != "file" {
					t.Errorf("unexpected caller=%q args=%+v", caller, args)
				}
				mu.Lock()
				rel := releaseCh
				seq++
				n := seq
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				// Write the secret out-of-band to an ephemeral 0600 file and return file metadata only.
				p := filepath.Join(secretDir, fmt.Sprintf("secret-%d.tmp", n))
				if err := os.WriteFile(p, []byte(canarySecret), 0o600); err != nil {
					return nil, err
				}
				return fileSecretResult{
					ID:       fmt.Sprintf("sreq-file-%d", n),
					Label:    args.Label,
					Approved: true,
					Status:   "approved",
					Delivery: "file",
					FilePath: p,
				}, nil
			},
		})
		b.keepAlive = 5 * time.Millisecond

		// 1. SSE with progressToken: comments, progress frames, terminal response, and ErrorLog must have zero canary.
		relProg := make(chan struct{})
		mu.Lock()
		releaseCh = relProg
		mu.Unlock()

		const fileCallWithToken = `{"jsonrpc":"2.0","id":401,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"file-prog-1"}}}`
		sseResp := postAs(t, context.Background(), b, "top", "application/json, text/event-stream", fileCallWithToken)
		if ct := sseResp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
		}
		var (
			sseWire  strings.Builder
			comments int
			progress int
			terminal []string
			released bool
		)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			sseWire.WriteString(line)
			sseWire.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				assertNoSecretValueLeak(t, "file_sse_comment", line, canarySecret)
				comments++
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			if strings.Contains(data, `"method":"notifications/progress"`) {
				assertNoSecretValueLeak(t, "file_sse_progress", data, canarySecret)
				progress++
				if !released && progress >= 2 {
					released = true
					close(relProg)
				}
			} else {
				terminal = append(terminal, data)
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE: %v", err)
		}
		if comments < 1 || progress < 2 || len(terminal) != 1 {
			t.Fatalf("expected >=1 comment, >=2 progress, 1 terminal; got comments=%d progress=%d terminal=%d", comments, progress, len(terminal))
		}
		if !strings.Contains(terminal[0], `"status":"approved"`) || !strings.Contains(terminal[0], `"delivery":"file"`) || !strings.Contains(terminal[0], `"filePath":`) {
			t.Fatalf("unexpected terminal file response: %s", terminal[0])
		}
		assertNoSecretValueLeak(t, "file_sse_full_wire", sseWire.String(), canarySecret)

		// 2. SSE without progressToken (keepalive comments).
		relComments := make(chan struct{})
		mu.Lock()
		releaseCh = relComments
		mu.Unlock()

		const fileCallNoToken = `{"jsonrpc":"2.0","id":402,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}}`
		cResp := postAs(t, context.Background(), b, "top", "text/event-stream", fileCallNoToken)
		var (
			cWire     strings.Builder
			cComments int
			cTerminal []string
			cReleased bool
		)
		cScan := bufio.NewScanner(cResp.Body)
		for cScan.Scan() {
			line := cScan.Text()
			cWire.WriteString(line)
			cWire.WriteByte('\n')
			if strings.HasPrefix(line, ":") {
				assertNoSecretValueLeak(t, "file_keepalive_comment", line, canarySecret)
				cComments++
				if !cReleased && cComments >= 3 {
					cReleased = true
					close(relComments)
				}
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				cTerminal = append(cTerminal, data)
			}
		}
		if err := cScan.Err(); err != nil {
			t.Fatalf("scan comment SSE: %v", err)
		}
		if cComments < 3 || len(cTerminal) != 1 || !strings.Contains(cTerminal[0], `"status":"approved"`) {
			t.Fatalf("unexpected comment SSE outcome: comments=%d terminal=%q", cComments, cTerminal)
		}
		assertNoSecretValueLeak(t, "file_comment_sse_wire", cWire.String(), canarySecret)

		// 3. Single JSON request.
		mu.Lock()
		releaseCh = nil
		mu.Unlock()

		jsonResp := postAs(t, context.Background(), b, "top", "application/json", fileCallWithToken)
		if ct := jsonResp.Header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("JSON Content-Type = %q, want application/json", ct)
		}
		jsonBytes, err := io.ReadAll(jsonResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		jsonWire := string(jsonBytes)
		if !strings.Contains(jsonWire, `"status":"approved"`) || !strings.Contains(jsonWire, `"delivery":"file"`) {
			t.Fatalf("unexpected JSON file response: %s", jsonWire)
		}
		assertNoSecretValueLeak(t, "file_json_wire", jsonWire, canarySecret)

		// 4. Batch JSON-RPC request.
		const batchFileCall = `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":403,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}}]`
		batchResp := postAs(t, context.Background(), b, "top", "application/json", batchFileCall)
		batchBytes, err := io.ReadAll(batchResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		batchWire := string(batchBytes)
		var batchItems []rpcResponse
		if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 2 {
			t.Fatalf("unmarshal batch (%v): %s", err, batchWire)
		}
		if !strings.Contains(batchWire, `"status":"approved"`) || !strings.Contains(batchWire, `"delivery":"file"`) {
			t.Fatalf("unexpected batch file response: %s", batchWire)
		}
		assertNoSecretValueLeak(t, "file_batch_wire", batchWire, canarySecret)
		assertNoSecretValueLeak(t, "file_success_server_error_log", logBuf.String(), canarySecret)
	})

	t.Run("backend_error_with_canary_never_leaks_across_sse_json_batch_or_error_log", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
		)
		b, logBuf := questionBrokerWithErrorLog(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
				mu.Lock()
				rel := releaseCh
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return nil, fmt.Errorf("ephemeral file write failed for secret=%s", canarySecret)
			},
		})
		b.keepAlive = 5 * time.Millisecond

		// 1. SSE with progressToken.
		rel := make(chan struct{})
		mu.Lock()
		releaseCh = rel
		mu.Unlock()

		const singleCall = `{"jsonrpc":"2.0","id":410,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"err-prog-1"}}}`
		sseResp := postAs(t, context.Background(), b, "top", "application/json, text/event-stream", singleCall)
		var (
			sseWire  strings.Builder
			progress int
			released bool
		)
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			sseWire.WriteString(line)
			sseWire.WriteByte('\n')
			if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"method":"notifications/progress"`) {
				progress++
				if !released && progress >= 2 {
					released = true
					close(rel)
				}
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan SSE error stream: %v", err)
		}
		if !strings.Contains(sseWire.String(), `"isError":true`) || !strings.Contains(sseWire.String(), "secret request failed") {
			t.Fatalf("expected sanitized SSE error, got:\n%s", sseWire.String())
		}
		assertNoSecretValueLeak(t, "error_sse_wire", sseWire.String(), canarySecret)

		// 2. JSON transport.
		mu.Lock()
		releaseCh = nil
		mu.Unlock()

		jsonResp := postAs(t, context.Background(), b, "top", "application/json", singleCall)
		jsonBytes, err := io.ReadAll(jsonResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		jsonWire := string(jsonBytes)
		if jsonResp.StatusCode != http.StatusOK || !strings.Contains(jsonWire, `"isError":true`) || !strings.Contains(jsonWire, "secret request failed") {
			t.Fatalf("expected HTTP 200 sanitized JSON error, status=%d body=%s", jsonResp.StatusCode, jsonWire)
		}
		assertNoSecretValueLeak(t, "error_json_wire", jsonWire, canarySecret)

		// 3. Batch transport.
		const batchCall = `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":411,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}},{"jsonrpc":"2.0","id":2,"method":"ping"}]`
		batchResp := postAs(t, context.Background(), b, "top", "application/json", batchCall)
		batchBytes, err := io.ReadAll(batchResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		batchWire := string(batchBytes)
		var batchItems []rpcResponse
		if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 3 {
			t.Fatalf("expected 3 batch responses (%v): %s", err, batchWire)
		}
		if !strings.Contains(batchWire, `"isError":true`) || !strings.Contains(batchWire, "secret request failed") {
			t.Fatalf("expected sanitized batch error, got: %s", batchWire)
		}
		assertNoSecretValueLeak(t, "error_batch_wire", batchWire, canarySecret)
		assertNoSecretValueLeak(t, "error_server_error_log", logBuf.String(), canarySecret)
		if gotLog := logBuf.String(); gotLog != "" {
			t.Fatalf("unexpected server ErrorLog output: %s", gotLog)
		}
	})

	t.Run("backend_panic_with_canary_caught_across_sse_json_and_batch_with_clean_error_log", func(t *testing.T) {
		var (
			mu        sync.Mutex
			releaseCh chan struct{}
			panicMode = "string" // "string" | "error" | "off"
		)
		b, logBuf := questionBrokerWithErrorLog(t, secretStreamBackend{
			requestSecret: func(ctx context.Context, _ string, _ RequestSecretArgs) (any, error) {
				mu.Lock()
				rel := releaseCh
				mode := panicMode
				mu.Unlock()
				if rel != nil {
					select {
					case <-rel:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				switch mode {
				case "string":
					panic("secret backend crash holding " + canarySecret)
				case "error":
					panic(fmt.Errorf("secret backend error panic holding %s", canarySecret))
				default:
					return fileSecretResult{
						ID:       "sreq-file-recovered",
						Label:    "Deploy Token",
						Approved: true,
						Status:   "approved",
						Delivery: "file",
						FilePath: "/tmp/ephemeral-secrets/recovered.tmp",
					}, nil
				}
			},
		})
		b.keepAlive = 5 * time.Millisecond

		const singleCall = `{"jsonrpc":"2.0","id":420,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"},"_meta":{"progressToken":"panic-prog-1"}}}`
		const batchCall = `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":421,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"Deploy Token","delivery":"file"}}},{"jsonrpc":"2.0","id":2,"method":"ping"}]`

		for _, mode := range []string{"string", "error"} {
			// 1. SSE transport.
			rel := make(chan struct{})
			mu.Lock()
			panicMode = mode
			releaseCh = rel
			mu.Unlock()

			sseResp := postAs(t, context.Background(), b, "top", "application/json, text/event-stream", singleCall)
			if sseResp.StatusCode != http.StatusOK {
				t.Fatalf("mode=%s SSE status = %d, want 200", mode, sseResp.StatusCode)
			}
			var (
				sseWire  strings.Builder
				progress int
				released bool
			)
			sc := bufio.NewScanner(sseResp.Body)
			for sc.Scan() {
				line := sc.Text()
				sseWire.WriteString(line)
				sseWire.WriteByte('\n')
				if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"method":"notifications/progress"`) {
					progress++
					if !released && progress >= 2 {
						released = true
						close(rel)
					}
				}
			}
			if err := sc.Err(); err != nil {
				t.Fatalf("mode=%s scan SSE panic stream: %v", mode, err)
			}
			if !strings.Contains(sseWire.String(), `"isError":true`) || !strings.Contains(sseWire.String(), "secret request failed") {
				t.Fatalf("mode=%s expected safe generic SSE error, got:\n%s", mode, sseWire.String())
			}
			assertNoSecretValueLeak(t, "panic_sse_"+mode, sseWire.String(), canarySecret)

			// 2. Non-SSE single JSON transport.
			mu.Lock()
			releaseCh = nil
			mu.Unlock()

			jsonResp := postAs(t, context.Background(), b, "top", "application/json", singleCall)
			if jsonResp.StatusCode != http.StatusOK {
				t.Fatalf("mode=%s JSON status = %d, want 200", mode, jsonResp.StatusCode)
			}
			jsonBytes, err := io.ReadAll(jsonResp.Body)
			if err != nil {
				t.Fatalf("mode=%s read JSON body: %v", mode, err)
			}
			jsonWire := string(jsonBytes)
			if !strings.Contains(jsonWire, `"isError":true`) || !strings.Contains(jsonWire, "secret request failed") {
				t.Fatalf("mode=%s expected safe generic JSON error, got: %s", mode, jsonWire)
			}
			assertNoSecretValueLeak(t, "panic_json_"+mode, jsonWire, canarySecret)

			// 3. Batch JSON-RPC transport (both with application/json and text/event-stream Accept).
			for _, accept := range []string{"application/json", "application/json, text/event-stream"} {
				batchResp := postAs(t, context.Background(), b, "top", accept, batchCall)
				if batchResp.StatusCode != http.StatusOK {
					t.Fatalf("mode=%s accept=%q batch status = %d, want 200", mode, accept, batchResp.StatusCode)
				}
				batchBytes, err := io.ReadAll(batchResp.Body)
				if err != nil {
					t.Fatalf("mode=%s accept=%q read batch body: %v", mode, accept, err)
				}
				batchWire := string(batchBytes)
				var batchItems []rpcResponse
				if err := json.Unmarshal(batchBytes, &batchItems); err != nil || len(batchItems) != 3 {
					t.Fatalf("mode=%s accept=%q expected 3 batch responses (%v): %s", mode, accept, err, batchWire)
				}
				if batchItems[0].Error != nil || batchItems[2].Error != nil {
					t.Fatalf("mode=%s accept=%q sibling batch items failed: %+v", mode, accept, batchItems)
				}
				if !strings.Contains(batchWire, `"isError":true`) || !strings.Contains(batchWire, "secret request failed") {
					t.Fatalf("mode=%s accept=%q expected safe generic batch error, got: %s", mode, accept, batchWire)
				}
				assertNoSecretValueLeak(t, "panic_batch_"+mode, batchWire, canarySecret)
			}
		}

		assertNoSecretValueLeak(t, "panic_server_error_log", logBuf.String(), canarySecret)
		if gotLog := logBuf.String(); gotLog != "" {
			t.Fatalf("expected empty http.Server.ErrorLog (no escaped net/http panic), got:\n%s", gotLog)
		}

		// Broker remains healthy after panics across all transports.
		mu.Lock()
		panicMode = "off"
		releaseCh = nil
		mu.Unlock()
		okResp := postAs(t, context.Background(), b, "top", "application/json", singleCall)
		okBytes, err := io.ReadAll(okResp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(okBytes), `"sreq-file-recovered"`) {
			t.Fatalf("broker did not recover cleanly after panics: %s", string(okBytes))
		}
	})
}
