package shell

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"apex/app/internal/htmlpreview"
	"apex/app/internal/mcpbroker"
	"apex/app/internal/prwatch"
	"apex/app/internal/scheduler"
)

var _ mcpbroker.ToolsParityBackend = (*SessionManager)(nil)

// SetParityService attaches the unified ParityService (PR watch, scheduler, htmlpreview, request_secret) to
// SessionManager and connects reactive PR-change and schedule-trigger callbacks back to threads.
func (m *SessionManager) SetParityService(p *ParityService) {
	m.regMu.Lock()
	m.parity = p
	m.regMu.Unlock()
	if p == nil {
		return
	}
	p.SetOnPRChange(func(ev prwatch.ChangeEvent) {
		if ev.ThreadID == "" {
			return
		}
		reasons := make([]string, 0, len(ev.Reasons))
		for _, r := range ev.Reasons {
			reasons = append(reasons, string(r))
		}
		summary := fmt.Sprintf("[PR Update] %s (%s): %s | head=%s | checks=%s | review=%s",
			ev.Link.URL,
			ev.Current.State,
			strings.Join(reasons, ", "),
			ev.Current.HeadSHA,
			ev.Current.Checks.Status,
			ev.Current.ReviewDecision,
		)
		_ = m.SendPrompt(ev.ThreadID, summary)
	})
	p.SetOnScheduleTrigger(func(task scheduler.Task) error {
		if task.ThreadID == "" {
			return nil
		}
		msg := fmt.Sprintf("[Scheduled Task %s: %s]\n%s", task.ID, task.Title, task.Prompt)
		return m.SendPrompt(task.ThreadID, msg)
	})
}

func (m *SessionManager) parityService() (*ParityService, error) {
	m.regMu.RLock()
	p := m.parity
	m.regMu.RUnlock()
	if p == nil {
		return nil, errors.New("parity service is not enabled")
	}
	return p, nil
}

func (m *SessionManager) LinkPullRequest(_ context.Context, callerThreadID string, args mcpbroker.LinkPRArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	if len(args.URLs) > 0 {
		return p.LinkPRs(callerThreadID, args.URLs)
	}
	return p.LinkPR(callerThreadID, args.URL)
}

func (m *SessionManager) WatchPullRequest(_ context.Context, callerThreadID string, args mcpbroker.WatchPRArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	watch := true
	if args.Watch != nil {
		watch = *args.Watch
	}
	return p.WatchPR(callerThreadID, args.URL, watch)
}

func (m *SessionManager) CILogs(ctx context.Context, _ string, args mcpbroker.CILogsArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	logs, err := p.CILogs(ctx, args.Repo, args.RunID, args.MaxBytes)
	if err != nil {
		return nil, err
	}
	return map[string]any{"repo": args.Repo, "runId": args.RunID, "logs": logs}, nil
}

func (m *SessionManager) CIRerun(ctx context.Context, _ string, args mcpbroker.CIRerunArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	if err := p.CIRerun(ctx, args.Repo, args.RunID, args.FailedOnly); err != nil {
		return nil, err
	}
	return map[string]any{"repo": args.Repo, "runId": args.RunID, "failedOnly": args.FailedOnly, "triggered": true}, nil
}

func (m *SessionManager) ScheduleTask(_ context.Context, callerThreadID string, args mcpbroker.ScheduleTaskArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "", "create":
		return p.CreateSchedule(scheduler.CreateRequest{
			ThreadID:        callerThreadID,
			Title:           args.Title,
			Prompt:          args.Prompt,
			CronExpression:  args.CronExpression,
			RunAt:           args.RunAt,
			DurationSeconds: args.DurationSeconds,
			MaxIterations:   args.MaxIterations,
			ExactTiming:     args.ExactTiming,
		})
	case "list":
		return map[string]any{"tasks": p.ListSchedules(callerThreadID)}, nil
	case "pause":
		if err := p.PauseSchedule(args.ID); err != nil {
			return nil, err
		}
		return map[string]any{"id": args.ID, "paused": true}, nil
	case "resume":
		if err := p.ResumeSchedule(args.ID); err != nil {
			return nil, err
		}
		return map[string]any{"id": args.ID, "paused": false}, nil
	case "delete":
		if err := p.DeleteSchedule(args.ID); err != nil {
			return nil, err
		}
		return map[string]any{"id": args.ID, "deleted": true}, nil
	default:
		return nil, fmt.Errorf("unknown schedule_task action %q", args.Action)
	}
}

func (m *SessionManager) HTMLPreview(_ context.Context, callerThreadID string, args mcpbroker.HTMLPreviewArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	return p.CreateHTMLPreview(htmlpreview.CreateRequest{
		ThreadID: callerThreadID,
		Title:    args.Title,
		HTML:     args.HTML,
		FilePath: args.FilePath,
		Width:    args.Width,
		Height:   args.Height,
	})
}

func (m *SessionManager) HTMLRender(_ context.Context, _ string, args mcpbroker.HTMLRenderArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	prev, err := p.GetHTMLPreview(args.PreviewID)
	if err != nil {
		return nil, err
	}
	doc, err := p.RenderHTMLPreview(args.PreviewID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"previewId": prev.ID,
		"title":     prev.Title,
		"bytes":     prev.Bytes,
		"rendered":  len(doc) > 0,
	}, nil
}

func (m *SessionManager) RequestSecret(ctx context.Context, callerThreadID string, args mcpbroker.RequestSecretArgs) (any, error) {
	p, err := m.parityService()
	if err != nil {
		return nil, err
	}
	if args.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(args.TimeoutSec)*time.Second)
		defer cancel()
	}
	return p.RequestSecret(ctx, SecretRequest{
		ThreadID: callerThreadID,
		Label:    args.Label,
		Prompt:   args.Prompt,
		Delivery: args.Delivery,
		EnvVar:   args.EnvVar,
	})
}
