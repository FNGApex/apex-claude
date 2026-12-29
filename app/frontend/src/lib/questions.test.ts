import { render } from 'svelte/server';
import { describe, expect, it } from 'vitest';
import QuestionCard from './QuestionCard.svelte';
import {
  buildQuestionResponse,
  emptyDrafts,
  loadDrafts,
  normalizeQuestionRequest,
  saveDrafts,
  setOther,
  toggleOption,
} from './questions';
import type { AgentQuestion, QuestionRequest } from './types';

const single: AgentQuestion = {
  question: 'Which database?',
  options: [{ label: 'Postgres', description: 'Shared' }, { label: 'SQLite' }],
  isMultiSelect: false,
  allowOther: true,
};
const multi: AgentQuestion = {
  question: 'Which targets?',
  options: [{ label: 'Windows' }, { label: 'Linux' }],
  isMultiSelect: true,
  allowOther: false,
};
const text: AgentQuestion = { question: 'What name?', options: [], isMultiSelect: false, allowOther: true };

function request(...questions: AgentQuestion[]): QuestionRequest {
  return { requestId: 'q1', questions };
}

describe('normalizeQuestionRequest', () => {
  it('fills in the fields that Go omits', () => {
    expect(
      normalizeQuestionRequest({
        requestId: 'q1',
        createdAt: '2026-12-29T00:00:00Z',
        questions: [
          { question: 'What name?' },
          { question: 'Which?', options: [{ label: 'A', description: '' }, { label: 'B' }], allowOther: false },
        ],
      }),
    ).toEqual({
      requestId: 'q1',
      createdAt: '2026-12-29T00:00:00Z',
      questions: [
        { question: 'What name?', options: [], isMultiSelect: false, allowOther: true },
        {
          question: 'Which?',
          options: [{ label: 'A' }, { label: 'B' }],
          isMultiSelect: false,
          allowOther: false,
        },
      ],
    });
  });

  it.each([
    null,
    {},
    { requestId: '', questions: [{ question: 'x' }] },
    { requestId: 'q1' },
    { requestId: 'q1', questions: [] },
    // Answers are matched by index, so one unreadable question invalidates the card.
    { requestId: 'q1', questions: [{ question: 'x' }, { options: [] }] },
  ])('rejects %j', (raw) => {
    expect(normalizeQuestionRequest(raw)).toBeNull();
  });
});

describe('question drafts', () => {
  it('keeps one choice in a single-select question, with Other as an alternative', () => {
    let draft = emptyDrafts(request(single))[0];
    draft = toggleOption(single, draft, 'Postgres');
    draft = toggleOption(single, draft, 'SQLite');
    expect(draft.selected).toEqual(['SQLite']);

    draft = { ...setOther(single, draft, true), other: ' DuckDB ' };
    expect(buildQuestionResponse(request(single), [draft])).toEqual({
      response: { requestId: 'q1', outcome: 'answered', answers: [{ selected: [], other: 'DuckDB' }] },
    });

    draft = toggleOption(single, draft, 'Postgres');
    expect(buildQuestionResponse(request(single), [draft])).toEqual({
      response: { requestId: 'q1', outcome: 'answered', answers: [{ selected: ['Postgres'] }] },
    });
  });

  it('toggles choices in a multi-select question and submits them in option order', () => {
    let draft = emptyDrafts(request(multi))[0];
    draft = toggleOption(multi, draft, 'Linux');
    draft = toggleOption(multi, draft, 'Windows');
    expect(buildQuestionResponse(request(multi), [draft])).toMatchObject({
      response: { answers: [{ selected: ['Windows', 'Linux'] }] },
    });
    draft = toggleOption(multi, draft, 'Linux');
    expect(draft.selected).toEqual(['Windows']);

    const both = { ...setOther({ ...multi, allowOther: true }, draft, true), other: 'BSD' };
    expect(buildQuestionResponse(request({ ...multi, allowOther: true }), [both])).toMatchObject({
      response: { answers: [{ selected: ['Windows'], other: 'BSD' }] },
    });
  });

  it('reports the first unanswered question', () => {
    const req = request(single, multi, text);
    const drafts = emptyDrafts(req);
    expect(buildQuestionResponse(req, drafts)).toEqual({ missing: 0 });
    drafts[0] = toggleOption(single, drafts[0], 'SQLite');
    drafts[1] = toggleOption(multi, drafts[1], 'Linux');
    expect(buildQuestionResponse(req, drafts)).toEqual({ missing: 2 });
    drafts[2] = { ...drafts[2], other: '   ' };
    expect(buildQuestionResponse(req, drafts)).toEqual({ missing: 2 });
    drafts[2] = { ...drafts[2], other: 'apex' };
    expect(buildQuestionResponse(req, drafts)).toHaveProperty('response');
    // "Other" switched on without text is unfinished, not an empty answer.
    drafts[0] = setOther(single, drafts[0], true);
    expect(buildQuestionResponse(req, drafts)).toEqual({ missing: 0 });
  });

  it('keeps unsent input per request', () => {
    const req = { ...request(text), requestId: 'kept' };
    saveDrafts('kept', [{ selected: [], otherOn: true, other: 'half' }]);
    expect(loadDrafts(req)[0].other).toBe('half');
    expect(loadDrafts({ ...req, requestId: 'new' })[0].other).toBe('');
  });
});

describe('QuestionCard', () => {
  function html(req: QuestionRequest, queueCount = 1): string {
    return render(QuestionCard, {
      props: { request: req, queueCount, busy: false, focused: false, onRespond: () => {} },
    }).body;
  }

  it('uses radios, checkboxes and text fields according to the question', () => {
    const one = html(request(single));
    expect(one.match(/type="radio"/g)).toHaveLength(3); // two options and "Other"
    expect(one).not.toContain('type="checkbox"');
    // Without this the shell's spatial navigation swallows the arrow keys that pick a radio.
    expect(one).toContain('data-tui-arrow-scope="trap"');

    const many = html(request(multi), 3);
    expect(many.match(/type="checkbox"/g)).toHaveLength(2);
    expect(many).not.toContain('Other answer');
    expect(many).toContain('+2 queued');

    expect(html(request(text))).toContain('<textarea');
  });

  it('shows the agent text as plain text', () => {
    const evil = '<img src=x onerror=alert(1)> **bold**';
    const out = html(
      request({ ...single, question: evil, options: [{ label: evil, description: evil }] }),
    );
    expect(out).not.toContain('<img');
    expect(out).not.toContain('<strong>');
    expect(out.match(/&lt;img src=x onerror=alert\(1\)(>|&gt;) \*\*bold\*\*/g)).toHaveLength(3);
  });
});
