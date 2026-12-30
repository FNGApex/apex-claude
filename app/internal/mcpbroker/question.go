package mcpbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// ToolAskQuestion is the QuestionBackend tool.
const ToolAskQuestion = "ask_question"

// Statuses reported by AskQuestionResult.Status.
const (
	QuestionAnswered  = "answered"  // the operator submitted Answers
	QuestionDismissed = "dismissed" // the operator closed the card without answering
	QuestionPending   = "pending"   // still open; the outcome arrives later as a message to the thread
	QuestionCancelled = "cancelled" // the turn or the session ended first
)

// Input limits of ask_question.
const (
	maxQuestions           = 10
	maxQuestionOptions     = 20
	maxQuestionChars       = 4000
	maxOptionLabelChars    = 300
	maxOptionDescribeChars = 1000
)

// sseKeepAlive is how often a waiting ask_question call writes to its event stream.
const sseKeepAlive = 15 * time.Second

// QuestionOption is one choice of a Question.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Question is one question of an ask_question call. AllowOther omitted means true for a question without options
// (free text) and false otherwise; Normalize fills it in.
type Question struct {
	Question      string           `json:"question"`
	Options       []QuestionOption `json:"options,omitempty"`
	IsMultiSelect bool             `json:"isMultiSelect,omitempty"`
	AllowOther    *bool            `json:"allowOther,omitempty"`
}

// AskQuestionArgs are the arguments to ask_question.
type AskQuestionArgs struct {
	Questions []Question `json:"questions"`
}

// QuestionAnswer answers the question at the same index. Selected holds option labels; Other is free text.
type QuestionAnswer struct {
	Question string   `json:"question"`
	Selected []string `json:"selected"`
	Other    string   `json:"other,omitempty"`
}

// AskQuestionResult is the structured output of ask_question. Answers is set only when Status is "answered".
type AskQuestionResult struct {
	Status    string           `json:"status"`
	RequestID string           `json:"requestId"`
	Answers   []QuestionAnswer `json:"answers,omitempty"`
	Message   string           `json:"message,omitempty"`
}

// QuestionBackend is an optional Backend extension. ask_question is listed for, and callable by, only the threads
// CanAskQuestion accepts. AskQuestion receives normalized arguments and blocks until there is a result.
type QuestionBackend interface {
	CanAskQuestion(callerThreadID string) bool
	AskQuestion(ctx context.Context, callerThreadID string, args AskQuestionArgs) (AskQuestionResult, error)
}

// Normalize trims every text, fills in AllowOther, and reports the first problem in words an agent can act on.
func (a *AskQuestionArgs) Normalize() error {
	if len(a.Questions) == 0 {
		return errors.New("ask_question: questions must contain at least one question")
	}
	if len(a.Questions) > maxQuestions {
		return fmt.Errorf("ask_question: %d questions given, the limit is %d per call", len(a.Questions), maxQuestions)
	}
	for i := range a.Questions {
		if err := a.Questions[i].normalize(); err != nil {
			return fmt.Errorf("ask_question: questions[%d]: %w", i, err)
		}
	}
	return nil
}

func (q *Question) normalize() error {
	q.Question = strings.TrimSpace(q.Question)
	switch {
	case q.Question == "":
		return errors.New("question must not be empty")
	case utf8.RuneCountInString(q.Question) > maxQuestionChars:
		return fmt.Errorf("question is longer than %d characters", maxQuestionChars)
	case len(q.Options) > maxQuestionOptions:
		return fmt.Errorf("%d options given, the limit is %d", len(q.Options), maxQuestionOptions)
	}
	if q.AllowOther == nil {
		free := len(q.Options) == 0
		q.AllowOther = &free
	}
	if len(q.Options) == 0 {
		if !*q.AllowOther {
			return errors.New("there is nothing to answer with: give options, or set allowOther to true for a free-text answer")
		}
		q.IsMultiSelect = false
	}
	seen := make(map[string]int, len(q.Options))
	for j := range q.Options {
		o := &q.Options[j]
		o.Label, o.Description = strings.TrimSpace(o.Label), strings.TrimSpace(o.Description)
		switch {
		case o.Label == "":
			return fmt.Errorf("options[%d]: label must not be empty", j)
		case utf8.RuneCountInString(o.Label) > maxOptionLabelChars:
			return fmt.Errorf("options[%d]: label is longer than %d characters; put details in description", j, maxOptionLabelChars)
		case utf8.RuneCountInString(o.Description) > maxOptionDescribeChars:
			return fmt.Errorf("options[%d]: description is longer than %d characters", j, maxOptionDescribeChars)
		}
		key := strings.ToLower(o.Label)
		if first, dup := seen[key]; dup {
			return fmt.Errorf("options[%d]: label %q duplicates options[%d]; labels must be unique", j, o.Label, first)
		}
		seen[key] = j
	}
	return nil
}

func questionToolDefinitions() []toolDefinition {
	question := objectSchema(map[string]any{
		"question": prop("string", "The question, as plain text (Markdown is not rendered)."),
		"options": map[string]any{
			"type":        "array",
			"description": "Choices with unique labels. Omit for a free-text question.",
			"maxItems":    maxQuestionOptions,
			"items": objectSchema(map[string]any{
				"label":       prop("string", "Short choice text; returned verbatim in the answer."),
				"description": prop("string", "Optional explanation shown under the label."),
			}, "label"),
		},
		"isMultiSelect": prop("boolean", "Let the operator pick several options (default false)."),
		"allowOther":    prop("boolean", "Also accept a free-text answer (default false; always true without options)."),
	}, "question")
	return []toolDefinition{{
		Name: ToolAskQuestion,
		Description: "Ask the human operator one or more questions in an interactive card in your ApexCode thread and wait for the answers. " +
			"Use this instead of your harness's own question tool. Group related questions into one call. " +
			"Result status: \"answered\" has answers in question order, each with selected option labels and optional other text; " +
			"\"dismissed\" means the operator declined to answer, so do not assume a choice; " +
			"\"pending\" means the card is still open: do not ask again, end your turn, and the answer arrives as your next message.",
		InputSchema: objectSchema(map[string]any{
			"questions": map[string]any{
				"type":        "array",
				"description": "Questions to show together.",
				"minItems":    1,
				"maxItems":    maxQuestions,
				"items":       question,
			},
		}, "questions"),
	}}
}

func (b *Broker) callAskQuestion(ctx context.Context, callerID string, rawArgs json.RawMessage) (any, *rpcError) {
	qb, ok := b.backend.(QuestionBackend)
	if !ok {
		return nil, &rpcError{Code: codeInvalidParams, Message: fmt.Sprintf("unknown tool %q", ToolAskQuestion)}
	}
	if !qb.CanAskQuestion(callerID) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "ask_question is only available to top-level threads; report the question to your parent thread instead"}
	}
	return invoke(ctx, callerID, ToolAskQuestion, rawArgs, func(ctx context.Context, caller string, args AskQuestionArgs) (AskQuestionResult, error) {
		if err := args.Normalize(); err != nil {
			return AskQuestionResult{}, err
		}
		return qb.AskQuestion(ctx, caller, args)
	})
}

func acceptsEventStream(h http.Header) bool {
	for _, line := range h.Values("Accept") {
		for _, part := range strings.Split(line, ",") {
			mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err == nil && mediaType == "text/event-stream" {
				if strings.TrimSpace(params["q"]) == "0" {
					continue
				}
				return true
			}
		}
	}
	return false
}

// streamedToolCall reports whether raw is an operator-wait tool call (ask_question or request_secret) whose client
// accepts an event stream, and the client's progress token if it sent one. Claude Code drops a tool call that has sent
// no response bytes for 60s, so waits for the operator have to be streamed.
func streamedToolCall(r *http.Request, raw json.RawMessage) (progressToken json.RawMessage, ok bool) {
	if !acceptsEventStream(r.Header) {
		return nil, false
	}
	var env struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			Name string `json:"name"`
			Meta struct {
				ProgressToken json.RawMessage `json:"progressToken"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &env) != nil || env.JSONRPC != "2.0" || env.Method != "tools/call" {
		return nil, false
	}
	switch env.Params.Name {
	case ToolAskQuestion, ToolRequestSecret:
	default:
		return nil, false
	}
	id := bytes.TrimSpace(env.ID)
	if len(id) == 0 || string(id) == "null" {
		return nil, false
	}
	if tok := bytes.TrimSpace(env.Params.Meta.ProgressToken); len(tok) > 0 && string(tok) != "null" {
		progressToken = tok
	}
	return progressToken, true
}

// serveEventStream runs call and writes its response as one SSE message, sending progress notifications (or comments
// when the client gave no token) every interval until then.
func serveEventStream(w http.ResponseWriter, progressToken json.RawMessage, interval time.Duration, call func() rpcResponse) {
	if interval <= 0 {
		interval = sseKeepAlive
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(": waiting for the operator\n\n"))
	_ = rc.Flush()

	event := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
		_ = rc.Flush()
	}
	done := make(chan rpcResponse, 1)
	go func() { done <- call() }()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case resp := <-done:
			event(resp)
			return
		case <-tick.C:
			select {
			case resp := <-done:
				event(resp)
				return
			default:
			}
			if progressToken == nil {
				_, _ = w.Write([]byte(": waiting for the operator\n\n"))
				_ = rc.Flush()
				continue
			}
			event(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/progress",
				"params": map[string]any{
					"progressToken": progressToken, "progress": n, "message": "Waiting for the operator",
				},
			})
		}
	}
}
