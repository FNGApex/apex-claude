package mcpbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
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

// sseKeepAlive is how often a waiting ask_question or request_secret call writes to its event stream.
const (
	sseKeepAlive    = 15 * time.Second
	sseWriteTimeout = 10 * time.Second
)

var sseKeepAliveComment = []byte(": waiting for the operator\n\n")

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

// SecretDeliveryError is safe to return without disclosing the requested mode.
const SecretDeliveryError = `Plaintext "env" delivery is disabled for security. Use delivery: "file" to receive only a private temporary file path.`

func sanitizeRequestSecretError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return errors.New("secret request cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("secret request timed out")
	case errors.Is(err, ErrBrokerClosed):
		return ErrBrokerClosed
	}
	switch err.Error() {
	case "parity service is closed":
		return errors.New("parity service is closed")
	case "parity service is unavailable":
		return errors.New("parity service is unavailable")
	case "parity: stateDir is required for file secret delivery":
		return errors.New("parity: stateDir is required for file secret delivery")
	case "parity: too many pending secret requests":
		return errors.New("parity: too many pending secret requests")
	}
	if err.Error() == SecretDeliveryError || strings.HasPrefix(err.Error(), "parity: invalid secret delivery mode ") {
		return errors.New(SecretDeliveryError)
	}
	return errors.New("secret request failed")
}

func acceptsEventStream(h http.Header) bool {
	for _, line := range h.Values("Accept") {
		for _, part := range strings.Split(line, ",") {
			mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err != nil || mediaType != "text/event-stream" {
				continue
			}
			if rawQ, hasQ := params["q"]; hasQ {
				q, err := strconv.ParseFloat(strings.TrimSpace(rawQ), 64)
				if err != nil || math.IsNaN(q) || math.IsInf(q, 0) || q <= 0 || q > 1 {
					continue
				}
			}
			return true
		}
	}
	return false
}

// validProgressToken accepts only MCP-compliant JSON string or finite JSON number tokens.
// Objects, arrays, booleans, null, and non-finite numbers return nil so they are never reflected.
func validProgressToken(raw json.RawMessage) json.RawMessage {
	tok := bytes.TrimSpace(raw)
	if len(tok) == 0 {
		return nil
	}
	switch tok[0] {
	case '"':
		var s string
		dec := json.NewDecoder(bytes.NewReader(tok))
		if err := dec.Decode(&s); err != nil {
			return nil
		}
		var trailing any
		if !errors.Is(dec.Decode(&trailing), io.EOF) {
			return nil
		}
		return tok
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		dec := json.NewDecoder(bytes.NewReader(tok))
		dec.UseNumber()
		var num json.Number
		if err := dec.Decode(&num); err != nil {
			return nil
		}
		var trailing any
		if !errors.Is(dec.Decode(&trailing), io.EOF) {
			return nil
		}
		f, err := strconv.ParseFloat(num.String(), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return json.RawMessage(num.String())
	default:
		return nil
	}
}

// streamedToolCall reports whether raw is an operator-wait tool call (ask_question or request_secret) whose client
// accepts an event stream, returning the request ID and validated progress token (if any). Claude Code drops a tool
// call that has sent no response bytes for 60s, so waits for the operator have to be streamed.
func streamedToolCall(r *http.Request, raw json.RawMessage) (reqID, progressToken json.RawMessage, ok bool) {
	if !acceptsEventStream(r.Header) {
		return nil, nil, false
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
		return nil, nil, false
	}
	switch env.Params.Name {
	case ToolAskQuestion, ToolRequestSecret:
	default:
		return nil, nil, false
	}
	id := bytes.TrimSpace(env.ID)
	if len(id) == 0 || string(id) == "null" {
		return nil, nil, false
	}
	return id, validProgressToken(env.Params.Meta.ProgressToken), true
}

// serveEventStream runs call with a cancellable child context and writes its response as one SSE message, sending
// progress notifications (or comments when the client gave no valid token) every interval until then. Any write/flush
// failure or client disconnect cancels callCtx immediately, and panics in call are converted into a generic -32603
// JSON-RPC error without leaking panic values.
func serveEventStream(
	ctx context.Context,
	w http.ResponseWriter,
	reqID json.RawMessage,
	progressToken json.RawMessage,
	interval time.Duration,
	call func(context.Context) rpcResponse,
) {
	if interval <= 0 {
		interval = sseKeepAlive
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	rc := http.NewResponseController(w)
	writeFrame := func(data []byte) error {
		if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return nil
	}
	writeEvent := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		frame := make([]byte, 0, len("event: message\ndata: \n\n")+len(data))
		frame = append(frame, "event: message\ndata: "...)
		frame = append(frame, data...)
		frame = append(frame, "\n\n"...)
		return writeFrame(frame)
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if err := writeFrame(sseKeepAliveComment); err != nil {
		cancel()
		return
	}

	normID := normalizeID(bytes.TrimSpace(reqID))
	done := make(chan rpcResponse, 1)
	go func() {
		panicked := true
		defer func() {
			if r := recover(); r != nil || panicked {
				done <- rpcErrResp(normID, codeInternalError, "internal error")
			}
		}()
		resp := call(callCtx)
		panicked = false
		done <- resp
	}()

	tick := time.NewTicker(interval)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case resp := <-done:
			if err := writeEvent(resp); err != nil {
				cancel()
				return
			}
			return
		case <-callCtx.Done():
			cancel()
			return
		case <-tick.C:
			select {
			case resp := <-done:
				if err := writeEvent(resp); err != nil {
					cancel()
					return
				}
				return
			case <-callCtx.Done():
				cancel()
				return
			default:
			}
			if progressToken == nil {
				if err := writeFrame(sseKeepAliveComment); err != nil {
					cancel()
					return
				}
				continue
			}
			if err := writeEvent(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/progress",
				"params": map[string]any{
					"progressToken": progressToken, "progress": n, "message": "Waiting for the operator",
				},
			}); err != nil {
				cancel()
				return
			}
		}
	}
}
