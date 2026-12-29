import type { AgentQuestion, QuestionAnswer, QuestionRequest, QuestionResponse } from './types';

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function normalizeQuestion(raw: unknown): AgentQuestion | null {
  if (!isRecord(raw) || typeof raw.question !== 'string' || !raw.question) return null;
  const options = (Array.isArray(raw.options) ? raw.options : []).flatMap((o: unknown) => {
    if (!isRecord(o) || typeof o.label !== 'string' || !o.label) return [];
    return typeof o.description === 'string' && o.description
      ? [{ label: o.label, description: o.description }]
      : [{ label: o.label }];
  });
  return {
    question: raw.question,
    options,
    isMultiSelect: raw.isMultiSelect === true,
    // A question without options can only be answered with text.
    allowOther: raw.allowOther === true || options.length === 0,
  };
}

/**
 * Validates an open card from a snapshot or a `question_request` event. Answers are matched to questions by index, so
 * a card with any unreadable question is dropped as a whole.
 */
export function normalizeQuestionRequest(raw: unknown): QuestionRequest | null {
  if (!isRecord(raw) || typeof raw.requestId !== 'string' || !raw.requestId) return null;
  if (!Array.isArray(raw.questions) || raw.questions.length === 0) return null;
  const questions: AgentQuestion[] = [];
  for (const item of raw.questions) {
    const question = normalizeQuestion(item);
    if (!question) return null;
    questions.push(question);
  }
  const req: QuestionRequest = { requestId: raw.requestId, questions };
  if (typeof raw.createdAt === 'string' && raw.createdAt) req.createdAt = raw.createdAt;
  return req;
}

/** The operator's unsent input for one question. `otherOn` is the state of the "Other" choice. */
export interface QuestionDraft {
  selected: string[];
  otherOn: boolean;
  other: string;
}

export function emptyDrafts(req: QuestionRequest): QuestionDraft[] {
  return req.questions.map((q) => ({ selected: [], otherOn: q.options.length === 0, other: '' }));
}

/** Picks or unpicks an option; a single-select question keeps only the latest pick. */
export function toggleOption(q: AgentQuestion, draft: QuestionDraft, label: string): QuestionDraft {
  if (!q.isMultiSelect) return { ...draft, selected: [label], otherOn: false };
  const selected = draft.selected.includes(label)
    ? draft.selected.filter((l) => l !== label)
    : [...draft.selected, label];
  return { ...draft, selected };
}

/** Switches "Other" on or off; in a single-select question it replaces the picked option. */
export function setOther(q: AgentQuestion, draft: QuestionDraft, on: boolean): QuestionDraft {
  return { ...draft, otherOn: on, selected: on && !q.isMultiSelect ? [] : draft.selected };
}

/** Builds the answer to one question, or null while it is incomplete (including "Other" without text). */
export function draftAnswer(q: AgentQuestion, draft: QuestionDraft): QuestionAnswer | null {
  // Keep the agent's option order, whatever order the operator clicked in.
  const selected = q.options.map((o) => o.label).filter((l) => draft.selected.includes(l));
  const other = draft.otherOn ? draft.other.trim() : '';
  if (draft.otherOn && !other) return null;
  if (selected.length === 0 && !other) return null;
  return other ? { selected, other } : { selected };
}

/** Builds the submission, or returns the index of the first question that still needs an answer. */
export function buildQuestionResponse(
  req: QuestionRequest,
  drafts: QuestionDraft[],
): { response: QuestionResponse } | { missing: number } {
  const answers: QuestionAnswer[] = [];
  for (const [i, q] of req.questions.entries()) {
    const draft = drafts[i];
    const answer = draft ? draftAnswer(q, draft) : null;
    if (!answer) return { missing: i };
    answers.push(answer);
  }
  return { response: { requestId: req.requestId, outcome: 'answered', answers } };
}

/** Unsent input by requestId, so that switching tabs does not lose a half-filled card. */
const savedDrafts = new Map<string, QuestionDraft[]>();
const MAX_SAVED_DRAFTS = 50;

export function loadDrafts(req: QuestionRequest): QuestionDraft[] {
  return savedDrafts.get(req.requestId) ?? emptyDrafts(req);
}

export function saveDrafts(requestId: string, drafts: QuestionDraft[]): void {
  savedDrafts.delete(requestId);
  savedDrafts.set(requestId, drafts);
  if (savedDrafts.size > MAX_SAVED_DRAFTS) {
    const oldest = savedDrafts.keys().next().value;
    if (oldest !== undefined) savedDrafts.delete(oldest);
  }
}
