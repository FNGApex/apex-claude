<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import {
    buildQuestionResponse,
    loadDrafts,
    saveDrafts,
    setOther,
    toggleOption,
    type QuestionDraft,
  } from './questions';
  import type { QuestionRequest, QuestionResponse } from './types';

  interface Props {
    /** Keyed by requestId in the parent: a new request mounts a new card. */
    request: QuestionRequest;
    queueCount: number;
    busy: boolean;
    /** Whether the card may take the keyboard focus when it appears and nothing else has it. */
    focused: boolean;
    onRespond: (response: QuestionResponse) => void;
  }

  let { request, queueCount, busy, focused, onRespond }: Props = $props();

  const uid = $props.id();
  let drafts = $state<QuestionDraft[]>(untrack(() => loadDrafts(request)));
  let missing = $state<number | null>(null);
  let formEl = $state<HTMLFormElement | null>(null);

  // Never take the focus from someone who is typing: Enter would then submit this card.
  onMount(() => {
    const active = document.activeElement;
    if (focused && (!active || active === document.body)) focusQuestion(0);
  });

  function focusQuestion(index: number): void {
    formEl
      ?.querySelector<HTMLElement>(`[data-question="${index}"] :is(input, textarea)`)
      ?.focus({ preventScroll: false });
  }

  function update(index: number, draft: QuestionDraft): void {
    drafts[index] = draft;
    if (missing === index) missing = null;
    saveDrafts(request.requestId, $state.snapshot(drafts));
  }

  function submit(event?: Event): void {
    event?.preventDefault();
    if (busy) return;
    const result = buildQuestionResponse(request, $state.snapshot(drafts));
    if ('missing' in result) {
      missing = result.missing;
      focusQuestion(result.missing);
      return;
    }
    onRespond(result.response);
  }

  function dismiss(): void {
    if (!busy) onRespond({ requestId: request.requestId, outcome: 'dismissed' });
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key !== 'Escape' || event.isComposing) return;
    event.preventDefault();
    event.stopPropagation();
    dismiss();
  }

  function handleTextKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) submit(event);
  }
</script>

<!-- Every text in this card is written by the agent: plain interpolation only, never HTML or Markdown. -->
<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<section class="ask" data-slot="question-card" aria-label="Question from the agent" onkeydown={handleKeydown}>
  <div class="ask-head">
    <div class="ask-title-row">
      <span class="ask-badge">Question</span>
      <span class="ask-title">The agent is waiting for your answer</span>
      {#if queueCount > 1}
        <span class="ask-queue tabular-nums">+{queueCount - 1} queued</span>
      {/if}
    </div>
    <span class="ask-hint"><kbd>↵</kbd> submit · <kbd>Esc</kbd> dismiss</span>
  </div>

  <form bind:this={formEl} onsubmit={submit} novalidate>
    <div class="ask-body">
      {#each request.questions as q, i (i)}
        {@const draft = drafts[i]}
        {@const group = `${uid}-q${i}`}
        <fieldset
          class="ask-question"
          data-question={i}
          data-tui-arrow-scope={q.isMultiSelect ? undefined : 'trap'}
          disabled={busy}
          aria-describedby={missing === i ? `${group}-err` : undefined}
        >
          <legend>
            {#if request.questions.length > 1}<span class="ask-num tabular-nums">{i + 1}.</span>{/if}
            {q.question}
            {#if q.isMultiSelect}<span class="ask-note">Select all that apply</span>{/if}
          </legend>

          {#each q.options as option (option.label)}
            <label class="ask-option">
              <input
                type={q.isMultiSelect ? 'checkbox' : 'radio'}
                name={group}
                checked={draft.selected.includes(option.label)}
                onchange={() => update(i, toggleOption(q, draft, option.label))}
              />
              <span class="ask-option-text">
                <span>{option.label}</span>
                {#if option.description}<span class="ask-desc">{option.description}</span>{/if}
              </span>
            </label>
          {/each}

          {#if q.options.length === 0}
            <textarea
              rows="2"
              aria-label={q.question}
              placeholder="Your answer (Shift+Enter for a new line)"
              value={draft.other}
              oninput={(e) => update(i, { ...draft, other: e.currentTarget.value })}
              onkeydown={handleTextKeydown}
            ></textarea>
          {:else if q.allowOther}
            <div class="ask-option">
              <input
                type={q.isMultiSelect ? 'checkbox' : 'radio'}
                name={group}
                id={`${group}-other`}
                checked={draft.otherOn}
                onchange={(e) => update(i, setOther(q, draft, e.currentTarget.checked))}
              />
              <label for={`${group}-other`}>Other</label>
              <input
                type="text"
                class="ask-other"
                aria-label="Other answer"
                placeholder="Type another answer"
                value={draft.other}
                oninput={(e) => {
                  const other = e.currentTarget.value;
                  update(i, { ...(other ? setOther(q, draft, true) : draft), other });
                }}
              />
            </div>
          {/if}

          {#if missing === i}
            <div class="ask-err" id={`${group}-err`} role="alert">
              {draft.otherOn ? 'Type an answer.' : 'Choose an answer.'}
            </div>
          {/if}
        </fieldset>
      {/each}
    </div>

    <div class="ask-actions">
      <button type="submit" class="ask-btn primary" disabled={busy}>{busy ? 'Sending…' : 'Submit'}</button>
      <button type="button" class="ask-btn" disabled={busy} onclick={dismiss}>Dismiss</button>
    </div>
  </form>
</section>

<style>
  .ask {
    width: min(calc(100% - 24px), 820px);
    align-self: center;
    margin: 8px 12px 4px;
    border: 1px solid color-mix(in srgb, var(--accent) 30%, var(--border));
    border-radius: var(--radius-lg);
    background: var(--bg-surface);
    box-shadow: var(--shadow-sm);
    padding: 12px 14px;
    display: flex;
    flex-direction: column;
    gap: 9px;
    flex-shrink: 0;
    font-family: var(--font-sans);
  }

  .ask-head,
  .ask-title-row {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 7px;
    min-width: 0;
  }

  .ask-head {
    justify-content: space-between;
  }

  .ask-badge {
    font-size: var(--text-xs);
    font-weight: 600;
    color: var(--accent);
    background: var(--accent-soft);
    border-radius: var(--radius-pill);
    padding: 2px 8px;
    line-height: 1.35;
  }

  .ask-title {
    color: var(--fg);
    font-size: var(--text-base);
    font-weight: 600;
  }

  .ask-queue {
    color: var(--warn);
    background: var(--warn-soft);
    border-radius: var(--radius-pill);
    font-family: var(--font-mono);
    font-size: 10.5px;
    padding: 1px 7px;
  }

  .ask-hint {
    color: var(--fg-dim);
    font-size: var(--text-xs);
  }

  .ask-hint kbd {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-muted);
    background: var(--bg-subtle);
    border: 1px solid var(--border);
    border-radius: var(--radius-xs);
    padding: 0 4px;
  }

  form {
    display: flex;
    flex-direction: column;
    gap: 10px;
    min-width: 0;
  }

  .ask-body {
    display: flex;
    flex-direction: column;
    gap: 14px;
    max-height: min(46vh, 420px);
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  .ask-question {
    border: 0;
    margin: 0;
    padding: 2px;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  legend {
    padding: 0;
    margin-bottom: 4px;
    color: var(--fg);
    font-size: var(--text-sm);
    font-weight: 500;
    line-height: 1.45;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .ask-num {
    color: var(--fg-dim);
  }

  .ask-note {
    color: var(--fg-dim);
    font-size: var(--text-xs);
    font-weight: 400;
    margin-left: 6px;
  }

  .ask-option {
    display: flex;
    align-items: baseline;
    gap: 8px;
    padding: 5px 8px;
    border-radius: var(--radius-sm);
    color: var(--fg);
    font-size: var(--text-sm);
    cursor: pointer;
  }

  .ask-option:hover {
    background: var(--bg-hover);
  }

  .ask-option input:not(.ask-other) {
    accent-color: var(--accent);
    flex-shrink: 0;
    margin: 0;
  }

  .ask-option-text {
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .ask-desc {
    color: var(--fg-muted);
    font-size: var(--text-xs);
    line-height: 1.45;
    white-space: pre-wrap;
  }

  .ask-other,
  textarea {
    flex: 1;
    min-width: 0;
    background: var(--bg-subtle);
    border: 1px solid var(--border);
    border-radius: var(--radius-sm);
    color: var(--fg);
    padding: 6px 9px;
    font: inherit;
    font-size: var(--text-sm);
  }

  textarea {
    resize: vertical;
  }

  .ask-err {
    color: var(--err);
    font-size: var(--text-xs);
  }

  .ask-actions {
    display: flex;
    gap: 8px;
  }

  .ask-btn {
    padding: 6px 12px;
    border: 1px solid var(--border);
    border-radius: var(--radius-sm);
    background: transparent;
    color: var(--fg);
    font-size: var(--text-sm);
    font-weight: 500;
  }

  .ask-btn:hover:not(:disabled) {
    background: var(--bg-hover);
  }

  .ask-btn.primary {
    background: var(--accent);
    border-color: transparent;
    color: var(--accent-fg);
  }

  .ask-btn.primary:hover:not(:disabled) {
    background: color-mix(in srgb, var(--accent) 88%, var(--fg));
  }
</style>
