package mcpbroker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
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
