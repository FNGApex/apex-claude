package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"apex/app/internal/mcpbroker"
)

var _ mcpbroker.QuestionBackend = (*SessionManager)(nil)

var (
	ErrUnknownQuestion   = errors.New("unknown question")
	ErrCannotAskQuestion = errors.New("only top-level threads can ask the operator questions")
	ErrTooManyQuestions  = errors.New("too many unanswered questions in this thread")
)

const (
	maxPendingQuestions = 8    // ask_question cards open at once in one thread
	maxAnswerOtherChars = 8000 // one free-text answer
)

// QuestionRequest is one open ask_question card, as snapshot.pendingQuestions lists it.
type QuestionRequest struct {
	RequestID string               `json:"requestId"`
	Questions []mcpbroker.Question `json:"questions"`
	CreatedAt string               `json:"createdAt"`
}

// QuestionResponse resolves an open question. Outcome is "answered", with one answer per question in question order,
// or "dismissed".
type QuestionResponse struct {
	RequestID string                     `json:"requestId"`
	Outcome   string                     `json:"outcome"`
	Answers   []mcpbroker.QuestionAnswer `json:"answers,omitempty"`
}

// pendingQuestion is an open card. Until deferred is set, a blocked ask_question call reads ch; after that the
// outcome is delivered to the thread as a message.
type pendingQuestion struct {
	req       QuestionRequest
	ch        chan mcpbroker.AskQuestionResult // buffered; receives at most one result
	deferred  bool
	resolving bool // the operator's outcome is being delivered as a message
}

// questionWaitFor is how long an ask_question call may block before it returns "pending". It has to stay below the
// time after which the harness gives up on a tool call, measured on 2026-12-29 with a tool that never answers:
// agy 1.6.5 after 180s, codex-acp 2.17.0 (Codex 0.179.0) after 300s, both regardless of progress notifications;
// Claude Agent SDK 0.3.356 after 60s without response bytes, but not while the call streams (see mcpbroker's
// serveEventStream). Other harnesses get a value below the common 60s limit, which is also the default of Mistral Vibe
// 3.2.9 according to its source. Grok Build 1.0.122 waited out a call of 100s; its limit was not measured.
func questionWaitFor(harness string) time.Duration {
	switch harness {
	case "claude":
		return 10 * time.Minute
	case "codex":
		return 270 * time.Second
	case "agy":
		return 150 * time.Second
	default:
		return 45 * time.Second
	}
}

// CanAskQuestion implements mcpbroker.QuestionBackend: only local top-level threads may ask. A subagent's or worker's
// questions belong to the thread that spawned it.
func (m *SessionManager) CanAskQuestion(callerThreadID string) bool {
	t, err := m.get(callerThreadID)
	return err == nil && t.canAskQuestion()
}

// AskQuestion implements mcpbroker.QuestionBackend. It shows the card and blocks until the operator resolves it, the
// turn or session ends, or ctx is done. An operator who takes longer than the harness lets a tool call run gets a
// "pending" result instead: the card stays open and its outcome is delivered as a message.
func (m *SessionManager) AskQuestion(ctx context.Context, callerThreadID string, args mcpbroker.AskQuestionArgs) (mcpbroker.AskQuestionResult, error) {
	t, err := m.get(callerThreadID)
	if err != nil {
		return mcpbroker.AskQuestionResult{}, err
	}
	if !t.canAskQuestion() {
		return mcpbroker.AskQuestionResult{}, ErrCannotAskQuestion
	}
	wait := m.questionWait
	if wait <= 0 {
		wait = questionWaitFor(t.info().Harness)
	}
	return t.askQuestion(ctx, args.Questions, wait)
}

// RespondQuestion submits or dismisses one of a thread's open questions.
func (m *SessionManager) RespondQuestion(id string, resp QuestionResponse) error {
	t, err := m.get(id)
	if err != nil {
		return err
	}
	return t.respondQuestion(resp)
}

func (t *thread) canAskQuestion() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.remote == nil && !t.closed && t.parentThreadID == "" && t.role != RoleWorker && t.role != RoleSubagent
}

func (t *thread) askQuestion(ctx context.Context, questions []mcpbroker.Question, wait time.Duration) (mcpbroker.AskQuestionResult, error) {
	p := &pendingQuestion{
		req: QuestionRequest{
			RequestID: "ask-" + randomHex(8),
			Questions: questions,
			CreatedAt: t.now().UTC().Format(time.RFC3339),
		},
		ch: make(chan mcpbroker.AskQuestionResult, 1),
	}
	var err error
	t.update(func() []SessionEvent {
		switch {
		case t.closed:
			err = ErrThreadClosed
		case t.cancelling:
			err = errors.New("the turn was cancelled")
		case t.state != StateRunning && t.state != StateWaitingPermission && t.state != StateIdle:
			err = fmt.Errorf("%w (thread %s is %s)", ErrNoSession, t.id, t.state)
		case len(t.questions) >= maxPendingQuestions:
			err = fmt.Errorf("%w (limit %d): wait for the operator to answer", ErrTooManyQuestions, maxPendingQuestions)
		}
		if err != nil {
			return nil
		}
		t.questions = append(t.questions, p)
		return []SessionEvent{{Kind: EvQuestionRequest, RequestID: p.req.RequestID, Questions: questions}, t.stateEventLocked()}
	})
	if err != nil {
		return mcpbroker.AskQuestionResult{}, err
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case res := <-p.ch:
		return res, nil
	case <-ctx.Done():
		open := false
		t.update(func() []SessionEvent {
			evs := t.removeQuestionLocked(p, mcpbroker.QuestionCancelled)
			open = evs != nil
			return evs
		})
		if open {
			return mcpbroker.AskQuestionResult{}, ctx.Err()
		}
	case <-timer.C:
		t.mu.Lock()
		p.deferred = slices.Contains(t.questions, p)
		deferred := p.deferred
		t.mu.Unlock()
		if deferred {
			return mcpbroker.AskQuestionResult{
				Status: mcpbroker.QuestionPending, RequestID: p.req.RequestID,
				Message: "The operator has not answered yet and the card is still open. Do not ask again or assume an answer. " +
					"End your turn; the answer arrives as your next message.",
			}, nil
		}
	}
	// Whoever closed the card first has sent, or is about to send, the result.
	return <-p.ch, nil
}

// removeQuestionLocked closes p's card, returning the events that say so, or nil when p is no longer open.
func (t *thread) removeQuestionLocked(p *pendingQuestion, outcome string) []SessionEvent {
	i := slices.Index(t.questions, p)
	if i < 0 {
		return nil
	}
	t.questions = slices.Delete(slices.Clone(t.questions), i, i+1)
	return []SessionEvent{{Kind: EvQuestionResolved, RequestID: p.req.RequestID, Outcome: outcome}, t.stateEventLocked()}
}

func (t *thread) respondQuestion(resp QuestionResponse) error {
	var (
		err    error
		p      *pendingQuestion
		result mcpbroker.AskQuestionResult
		asMsg  bool // the call returned "pending", so the outcome goes out as a message
	)
	t.update(func() []SessionEvent {
		i := slices.IndexFunc(t.questions, func(q *pendingQuestion) bool { return q.req.RequestID == resp.RequestID })
		if i < 0 || t.questions[i].resolving {
			err = fmt.Errorf("%w: %q", ErrUnknownQuestion, resp.RequestID)
			return nil
		}
		q := t.questions[i]
		if result, err = questionResult(q.req, resp); err != nil {
			return nil
		}
		p, asMsg = q, q.deferred
		if asMsg {
			p.resolving = true // the card closes once the message is accepted
			return nil
		}
		return t.removeQuestionLocked(p, result.Status)
	})
	if err != nil {
		return err
	}
	if !asMsg {
		p.ch <- result
		return nil
	}
	notice, prompt, err := questionMessage(result)
	if err == nil {
		_, _, err = t.deliverIncoming(SessionEvent{Kind: EvSystem, Message: notice}, queuedTurn{prompt: prompt, autoReport: false})
	}
	t.update(func() []SessionEvent {
		p.resolving = false
		if err != nil {
			return nil
		}
		return t.removeQuestionLocked(p, result.Status)
	})
	if err != nil {
		return fmt.Errorf("the answer could not be delivered: %w", err)
	}
	return nil
}

// questionResult checks resp against the card it answers and builds what the agent receives.
func questionResult(req QuestionRequest, resp QuestionResponse) (mcpbroker.AskQuestionResult, error) {
	out := mcpbroker.AskQuestionResult{Status: resp.Outcome, RequestID: req.RequestID}
	switch resp.Outcome {
	case mcpbroker.QuestionDismissed:
		out.Message = "The operator dismissed the question without answering. Do not assume a choice."
		return out, nil
	case mcpbroker.QuestionAnswered:
	default:
		return out, fmt.Errorf("unknown question outcome %q", resp.Outcome)
	}
	if len(resp.Answers) != len(req.Questions) {
		return out, fmt.Errorf("got %d answers for %d questions", len(resp.Answers), len(req.Questions))
	}
	for i, q := range req.Questions {
		a := mcpbroker.QuestionAnswer{Question: q.Question, Selected: []string{}, Other: strings.TrimSpace(resp.Answers[i].Other)}
		for _, label := range resp.Answers[i].Selected {
			if !slices.ContainsFunc(q.Options, func(o mcpbroker.QuestionOption) bool { return o.Label == label }) {
				return out, fmt.Errorf("answer %d: %w: %q", i+1, ErrUnknownOption, label)
			}
			if !slices.Contains(a.Selected, label) {
				a.Selected = append(a.Selected, label)
			}
		}
		count := len(a.Selected)
		if a.Other != "" {
			count++
		}
		switch {
		case a.Other != "" && (q.AllowOther == nil || !*q.AllowOther):
			return out, fmt.Errorf("answer %d: this question does not accept free text", i+1)
		case utf8.RuneCountInString(a.Other) > maxAnswerOtherChars:
			return out, fmt.Errorf("answer %d: free text is longer than %d characters", i+1, maxAnswerOtherChars)
		case count == 0:
			return out, fmt.Errorf("answer %d is empty", i+1)
		case count > 1 && !q.IsMultiSelect:
			return out, fmt.Errorf("answer %d: this question takes one answer", i+1)
		}
		out.Answers = append(out.Answers, a)
	}
	return out, nil
}

// questionMessage composes the message that carries a deferred question's outcome to the agent.
func questionMessage(res mcpbroker.AskQuestionResult) (notice, prompt string, err error) {
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return "", "", err
	}
	notice = "Question dismissed; the agent was told"
	if res.Status == mcpbroker.QuestionAnswered {
		parts := make([]string, 0, len(res.Answers))
		for _, a := range res.Answers {
			picks := a.Selected
			if a.Other != "" {
				picks = append(slices.Clone(picks), a.Other)
			}
			parts = append(parts, strings.Join(picks, ", "))
		}
		notice = "Answer sent to the agent: " + truncateRunes(collapseWhitespace(strings.Join(parts, "; ")), 300)
	}
	return notice, fmt.Sprintf("[Operator's reply to your ask_question call %s]\n%s", res.RequestID, data), nil
}
