package shell

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"apex/app/internal/acp/acptest"
	"apex/app/internal/mcpbroker"
)

// newQuestionTest makes a manager with a running MCP broker whose ask_question calls block for wait.
func newQuestionTest(t *testing.T, wait time.Duration) (*SessionManager, *recorder) {
	t.Helper()
	m, _, rec := newTestSessions(t)
	m.questionWait = wait
	if err := m.StartMCPBroker(); err != nil {
		t.Fatal(err)
	}
	return m, rec
}

func idleThread(t *testing.T, m *SessionManager) string {
	t.Helper()
	id := createThread(t, m, CreateThreadRequest{Harness: "fake"}).ThreadID
	waitThreadState(t, m, id, StateIdle)
	return id
}

func askArgs(questions ...string) mcpbroker.AskQuestionArgs {
	var args mcpbroker.AskQuestionArgs
	for _, q := range questions {
		args.Questions = append(args.Questions, mcpbroker.Question{
			Question: q, Options: []mcpbroker.QuestionOption{{Label: "Yes"}, {Label: "No"}},
		})
	}
	if err := args.Normalize(); err != nil {
		panic(err)
	}
	return args
}

func waitQuestions(t *testing.T, m *SessionManager, id string, n int) []QuestionRequest {
	t.Helper()
	var got []QuestionRequest
	waitUntil(t, "open questions", func() bool {
		snap, err := m.Snapshot(id)
		got = snap.PendingQuestions
		return err == nil && len(got) == n
	})
	return got
}

type askOutcome struct {
	res mcpbroker.AskQuestionResult
	err error
}

// ask calls AskQuestion in the background, as a tool call does.
func ask(ctx context.Context, m *SessionManager, id string, args mcpbroker.AskQuestionArgs) <-chan askOutcome {
	out := make(chan askOutcome, 1)
	go func() {
		res, err := m.AskQuestion(ctx, id, args)
		out <- askOutcome{res, err}
	}()
	return out
}

func waitOutcome(t *testing.T, ch <-chan askOutcome) askOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(10 * time.Second):
		t.Fatal("ask_question call was not released")
		return askOutcome{}
	}
}

func answer(requestID string, labels ...string) QuestionResponse {
	resp := QuestionResponse{RequestID: requestID, Outcome: mcpbroker.QuestionAnswered}
	for _, l := range labels {
		resp.Answers = append(resp.Answers, mcpbroker.QuestionAnswer{Selected: []string{l}})
	}
	return resp
}

func pendingCount(t *testing.T, m *SessionManager, id string) int {
	t.Helper()
	for _, info := range m.Roster().Threads {
		if info.ThreadID == id {
			return info.PendingQuestionCount
		}
	}
	t.Fatalf("thread %s not in roster", id)
	return 0
}

// The whole path: the agent calls the tool over HTTP MCP mid-turn, the operator answers, the agent reads the result.
func TestAskQuestionRoundTripOverMCP(t *testing.T) {
	m, rec := newQuestionTest(t, time.Minute)
	id := idleThread(t, m)
	prompt := mcpPrompt("ask_question", map[string]any{"questions": []any{
		map[string]any{"question": "Which?", "isMultiSelect": true, "allowOther": true,
			"options": []any{map[string]any{"label": "A", "description": "first"}, map[string]any{"label": "B"}}},
		map[string]any{"question": "Name?"},
	}})
	if err := m.SendPrompt(id, prompt); err != nil {
		t.Fatal(err)
	}
	q := waitQuestions(t, m, id, 1)[0]
	if len(q.Questions) != 2 || q.Questions[0].Options[0].Description != "first" || !*q.Questions[1].AllowOther {
		t.Fatalf("card = %+v", q)
	}
	if n := pendingCount(t, m, id); n != 1 {
		t.Fatalf("roster count = %d, want 1", n)
	}
	err := m.RespondQuestion(id, QuestionResponse{RequestID: q.RequestID, Outcome: "answered", Answers: []mcpbroker.QuestionAnswer{
		{Selected: []string{"B", "A"}, Other: " and C "}, {Other: "apex"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 1)
	snap, _ := m.Snapshot(id)
	res, isErr := decodeMCPToolText[mcpbroker.AskQuestionResult](t, lastAgentChunk(snap))
	want := []mcpbroker.QuestionAnswer{
		{Question: "Which?", Selected: []string{"B", "A"}, Other: "and C"},
		{Question: "Name?", Selected: []string{}, Other: "apex"},
	}
	gotJSON, _ := json.Marshal(res.Answers)
	wantJSON, _ := json.Marshal(want)
	if isErr || res.Status != "answered" || res.RequestID != q.RequestID || string(gotJSON) != string(wantJSON) {
		t.Fatalf("result = %+v (error %v)", res, isErr)
	}
	if len(snap.PendingQuestions) != 0 || pendingCount(t, m, id) != 0 {
		t.Fatal("card still open after the answer")
	}
	var kinds []string
	for _, ev := range rec.threadEvents(id) {
		if ev.Kind == EvQuestionRequest || ev.Kind == EvQuestionResolved {
			kinds = append(kinds, string(ev.Kind)+":"+ev.Outcome)
		}
	}
	if !slices.Equal(kinds, []string{"question_request:", "question_resolved:answered"}) {
		t.Fatalf("events = %v", kinds)
	}
	if err := m.RespondQuestion(id, answer(q.RequestID, "A", "x")); !errors.Is(err, ErrUnknownQuestion) {
		t.Fatalf("second answer = %v, want ErrUnknownQuestion", err)
	}
}

func TestAskQuestionAnswersReachOnlyTheirCall(t *testing.T) {
	m, _ := newQuestionTest(t, time.Minute)
	t1, t2 := idleThread(t, m), idleThread(t, m)
	ctx := context.Background()
	first := ask(ctx, m, t1, askArgs("one"))
	waitQuestions(t, m, t1, 1)
	second := ask(ctx, m, t1, askArgs("two"))
	open := waitQuestions(t, m, t1, 2)
	other := ask(ctx, m, t2, askArgs("three"))
	q3 := waitQuestions(t, m, t2, 1)[0]

	if err := m.RespondQuestion(t2, answer(open[0].RequestID, "Yes")); !errors.Is(err, ErrUnknownQuestion) {
		t.Fatalf("answer through another thread = %v", err)
	}
	if err := m.RespondQuestion(t1, answer(open[1].RequestID, "No")); err != nil {
		t.Fatal(err)
	}
	if o := waitOutcome(t, second); o.err != nil || o.res.Answers[0].Question != "two" || o.res.Answers[0].Selected[0] != "No" {
		t.Fatalf("second call = %+v", o)
	}
	if err := m.RespondQuestion(t1, QuestionResponse{RequestID: open[0].RequestID, Outcome: "dismissed"}); err != nil {
		t.Fatal(err)
	}
	if o := waitOutcome(t, first); o.err != nil || o.res.Status != "dismissed" || o.res.Answers != nil {
		t.Fatalf("first call = %+v", o)
	}
	if len(waitQuestions(t, m, t2, 1)) != 1 {
		t.Fatal("the other thread's card was closed")
	}
	if err := m.RespondQuestion(t2, answer(q3.RequestID, "Yes")); err != nil {
		t.Fatal(err)
	}
	if o := waitOutcome(t, other); o.err != nil || o.res.RequestID != q3.RequestID {
		t.Fatalf("third call = %+v", o)
	}
}

func TestAskQuestionRejectsInvalidAnswers(t *testing.T) {
	m, _ := newQuestionTest(t, time.Minute)
	id := idleThread(t, m)
	call := ask(context.Background(), m, id, askArgs("one"))
	rid := waitQuestions(t, m, id, 1)[0].RequestID
	pick := func(a mcpbroker.QuestionAnswer) QuestionResponse {
		return QuestionResponse{RequestID: rid, Outcome: "answered", Answers: []mcpbroker.QuestionAnswer{a}}
	}
	for name, resp := range map[string]QuestionResponse{
		"unknown outcome": {RequestID: rid, Outcome: "cancelled"},
		"missing answers": {RequestID: rid, Outcome: "answered"},
		"empty answer":    pick(mcpbroker.QuestionAnswer{Other: "  "}),
		"unknown option":  answer(rid, "Maybe"),
		"two answers":     pick(mcpbroker.QuestionAnswer{Selected: []string{"Yes", "No"}}),
		"free text":       pick(mcpbroker.QuestionAnswer{Other: "x"}),
	} {
		if err := m.RespondQuestion(id, resp); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	waitQuestions(t, m, id, 1) // still open
	if err := m.RespondQuestion(id, answer(rid, "Yes")); err != nil {
		t.Fatal(err)
	}
	waitOutcome(t, call)
}

func TestAskQuestionEveryExitReleasesTheCallAndClosesTheCard(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, m *SessionManager, id string, cancel context.CancelFunc){
		"client gone": func(_ *testing.T, _ *SessionManager, _ string, cancel context.CancelFunc) { cancel() },
		"turn cancelled": func(t *testing.T, m *SessionManager, id string, _ context.CancelFunc) {
			if err := m.CancelTurn(id); err != nil {
				t.Error(err)
			}
		},
		"stopped": func(t *testing.T, m *SessionManager, id string, _ context.CancelFunc) {
			if err := m.StopThread(id); err != nil {
				t.Error(err)
			}
		},
		"closed": func(t *testing.T, m *SessionManager, id string, _ context.CancelFunc) {
			if err := m.CloseThread(id); err != nil {
				t.Error(err)
			}
		},
		"agent process ended": func(t *testing.T, m *SessionManager, id string, _ context.CancelFunc) {
			if err := m.SendPrompt(id, acptest.PromptCrash); err != nil {
				t.Error(err)
			}
		},
		"app shutdown": func(_ *testing.T, m *SessionManager, _ string, _ context.CancelFunc) { m.Shutdown() },
	} {
		t.Run(name, func(t *testing.T) {
			m, rec := newQuestionTest(t, time.Minute)
			id := idleThread(t, m)
			if name != "agent process ended" { // the fake agent crashes on a prompt, so it must be idle
				if err := m.SendPrompt(id, acptest.PromptHang); err != nil {
					t.Fatal(err)
				}
				waitThreadState(t, m, id, StateRunning)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			call := ask(ctx, m, id, askArgs("one"))
			waitQuestions(t, m, id, 1)
			end(t, m, id, cancel)
			o := waitOutcome(t, call)
			if o.err == nil && o.res.Status != mcpbroker.QuestionCancelled {
				t.Fatalf("released with %+v", o.res)
			}
			waitUntil(t, "question_resolved", func() bool {
				return slices.ContainsFunc(rec.threadEvents(id), func(ev SessionEvent) bool {
					return ev.Kind == EvQuestionResolved && ev.Outcome == mcpbroker.QuestionCancelled
				})
			})
			if snap, err := m.Snapshot(id); err == nil && len(snap.PendingQuestions) != 0 {
				t.Fatalf("card still open: %+v", snap.PendingQuestions)
			}
		})
	}
}

// After the harness's limit the call returns "pending". The card outlives the turn, and the outcome is a message.
func TestAskQuestionDeferredAnswerArrivesAsMessage(t *testing.T) {
	m, rec := newQuestionTest(t, 20*time.Millisecond)
	id := idleThread(t, m)
	if err := m.SendPrompt(id, mcpPrompt("ask_question", askArgs("one"))); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 1)
	snap, _ := m.Snapshot(id)
	res, _ := decodeMCPToolText[mcpbroker.AskQuestionResult](t, lastAgentChunk(snap))
	if res.Status != mcpbroker.QuestionPending || len(snap.PendingQuestions) != 1 || res.RequestID != snap.PendingQuestions[0].RequestID {
		t.Fatalf("result %+v, open %+v", res, snap.PendingQuestions)
	}
	m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n := m.ReapIdle(time.Minute); n != 0 {
		t.Fatal("the idle reaper stopped a thread that waits for an answer")
	}
	if err := m.RespondQuestion(id, answer(res.RequestID, "Maybe")); !errors.Is(err, ErrUnknownOption) {
		t.Fatalf("invalid deferred answer = %v", err)
	}
	if err := m.RespondQuestion(id, answer(res.RequestID, "Yes")); err != nil {
		t.Fatal(err)
	}
	waitThreadTurns(t, m, rec, id, 2)
	snap, _ = m.Snapshot(id)
	if text := lastAgentChunk(snap); !strings.Contains(text, "ask_question call "+res.RequestID) || !strings.Contains(text, `"Yes"`) {
		t.Fatalf("the agent received %q", text)
	}
	if len(snap.PendingQuestions) != 0 {
		t.Fatal("card still open after the deferred answer")
	}
}

func TestAskQuestionDeferredCardClosesWithTheSession(t *testing.T) {
	m, _ := newQuestionTest(t, time.Millisecond)
	id := idleThread(t, m)
	if o := waitOutcome(t, ask(context.Background(), m, id, askArgs("one"))); o.res.Status != mcpbroker.QuestionPending {
		t.Fatalf("outcome = %+v", o)
	}
	rid := waitQuestions(t, m, id, 1)[0].RequestID
	if err := m.StopThread(id); err != nil {
		t.Fatal(err)
	}
	waitQuestions(t, m, id, 0)
	if err := m.RespondQuestion(id, answer(rid, "Yes")); !errors.Is(err, ErrUnknownQuestion) {
		t.Fatalf("answer after stop = %v", err)
	}
}

func TestAskQuestionLimitsOpenCards(t *testing.T) {
	m, _ := newQuestionTest(t, time.Millisecond)
	id := idleThread(t, m)
	for range maxPendingQuestions {
		waitOutcome(t, ask(context.Background(), m, id, askArgs("q")))
	}
	if o := waitOutcome(t, ask(context.Background(), m, id, askArgs("q"))); !errors.Is(o.err, ErrTooManyQuestions) {
		t.Fatalf("outcome = %+v", o)
	}
}

// Children neither see the tool nor can call it.
func TestAskQuestionUnavailableToSubagentsAndWorkers(t *testing.T) {
	m, rec := newQuestionTest(t, time.Minute)
	parent := idleThread(t, m)
	sub, err := m.SpawnSubagent(context.Background(), parent, mcpbroker.SpawnSubagentArgs{Brief: acptest.PromptMCPHandshake})
	if err != nil {
		t.Fatal(err)
	}
	// refused checks the tool list of the handshake that ends turn n, then a call made anyway.
	refused := func(n int) {
		t.Helper()
		waitThreadTurns(t, m, rec, sub.ThreadID, n)
		snap, _ := m.Snapshot(sub.ThreadID)
		if tools := lastAgentChunk(snap); !strings.Contains(tools, "list_sessions") || strings.Contains(tools, "ask_question") {
			t.Fatalf("turn %d: tools = %q", n, tools)
		}
		if err := m.SendPrompt(sub.ThreadID, mcpPrompt("ask_question", askArgs("one"))); err != nil {
			t.Fatal(err)
		}
		waitThreadTurns(t, m, rec, sub.ThreadID, n+1)
		snap, _ = m.Snapshot(sub.ThreadID)
		if text := lastAgentChunk(snap); !strings.Contains(text, "only available to top-level threads") {
			t.Fatalf("turn %d: call = %q", n+1, text)
		}
	}
	refused(1)
	if !m.CanAskQuestion(parent) || m.CanAskQuestion(sub.ThreadID) || m.CanAskQuestion("nope") {
		t.Fatal("CanAskQuestion is wrong")
	}
	if _, err := m.AskQuestion(context.Background(), sub.ThreadID, askArgs("one")); !errors.Is(err, ErrCannotAskQuestion) {
		t.Fatalf("direct subagent call = %v", err)
	}

	// The same over MCP for a worker, here without a parent so that only its role can refuse it.
	worker, err := m.get(sub.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	worker.mu.Lock()
	worker.role, worker.parentThreadID = RoleWorker, ""
	worker.mu.Unlock()
	if err := m.SendPrompt(sub.ThreadID, acptest.PromptMCPHandshake); err != nil {
		t.Fatal(err)
	}
	refused(3)
	if _, err := m.AskQuestion(context.Background(), sub.ThreadID, askArgs("one")); !errors.Is(err, ErrCannotAskQuestion) {
		t.Fatalf("direct worker call = %v", err)
	}
}
