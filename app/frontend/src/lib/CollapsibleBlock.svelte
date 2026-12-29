<script lang="ts">
  import { copyTextToClipboard } from './clipboard';
  import CollapsibleBlock from './CollapsibleBlock.svelte';
  import HighlightedText from './HighlightedText.svelte';
  import { countMatchesInText, formatToolJsonForSearch } from './search';
  import {
    computeLineDiff,
    toolDisplayTitle,
    toolStatusLabel,
    type DisplayCollapsibleBlock,
    type ToolCallBlock,
  } from './stream';

  interface Props {
    block: DisplayCollapsibleBlock;
    focused: boolean;
    focusedBlockId?: string | null;
    searchQuery?: string;
    blockMatchOffset?: number;
    blockMatchCount?: number;
    blockMatchOffsets?: Readonly<Record<string, number>>;
    blockMatchCounts?: Readonly<Record<string, number>>;
    activeMatchIndex?: number;
    onToggle: (id: string) => void;
    onFocus: (id: string) => void;
  }

  let {
    block,
    focused,
    focusedBlockId = null,
    searchQuery = '',
    blockMatchOffset = 0,
    blockMatchCount = 0,
    blockMatchOffsets = {},
    blockMatchCounts = {},
    activeMatchIndex = -1,
    onToggle,
    onFocus,
  }: Props = $props();

  let copiedKey = $state<string | null>(null);
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  $effect(() => {
    return () => {
      if (copyTimer) {
        clearTimeout(copyTimer);
        copyTimer = null;
      }
    };
  });

  async function handleCopy(key: string, text: string): Promise<void> {
    const ok = await copyTextToClipboard(text);
    if (!ok) return;
    copiedKey = key;
    if (copyTimer) clearTimeout(copyTimer);
    copyTimer = setTimeout(() => {
      if (copiedKey === key) copiedKey = null;
      copyTimer = null;
    }, 1500);
  }

  function singleLinePreview(text: string, maxLen = 72): string {
    const first = text.replace(/\s+/g, ' ').trim();
    if (first.length <= maxLen) return first;
    return `${first.slice(0, maxLen - 1)}…`;
  }

  function formatLocations(tool: ToolCallBlock): string {
    return tool.locations
      .map((loc) => (loc.line !== undefined ? `${loc.path}:${loc.line}` : loc.path))
      .join(', ');
  }

  let diffData = $derived(
    block.kind === 'diff' ? computeLineDiff(block.oldText, block.newText) : null,
  );

  // Precompute sub-field match offsets matching `getBlockSearchTexts(block)` in `search.ts`.
  let toolOffsets = $derived.by(() => {
    if (block.kind !== 'tool_call') {
      return { title: 0, input: 0, content: [] as number[], output: 0 };
    }
    let cursor = blockMatchOffset;
    const title = cursor;
    cursor += countMatchesInText(toolDisplayTitle(block), searchQuery);

    const input = cursor;
    if (block.rawInput !== undefined && block.rawInput !== null) {
      cursor += countMatchesInText(formatToolJsonForSearch(block.rawInput), searchQuery);
    }

    const content: number[] = [];
    for (const item of block.content) {
      content.push(cursor);
      if (item.type === 'text' && item.text) {
        cursor += countMatchesInText(item.text, searchQuery);
      }
    }

    const output = cursor;
    return { title, input, content, output };
  });

  let diffOffsets = $derived.by(() => {
    if (block.kind !== 'diff' || !diffData) {
      return { path: 0, lines: [] as number[] };
    }
    let cursor = blockMatchOffset;
    const path = cursor;
    cursor += countMatchesInText(block.path, searchQuery);
    const lines: number[] = [];
    for (const line of diffData.lines) {
      lines.push(cursor);
      cursor += countMatchesInText(line.text, searchQuery);
    }
    return { path, lines };
  });

  let a2aBodyOffset = $derived(
    block.kind === 'a2a_message'
      ? blockMatchOffset + countMatchesInText(block.summary, searchQuery)
      : 0,
  );

  let toolTextOutputsCombined = $derived.by(() => {
    if (block.kind !== 'tool_call') return '';
    return block.content
      .filter((item) => item.type === 'text' && item.text)
      .map((item) => item.text as string)
      .join('\n');
  });
</script>

<div
  class="block"
  class:focused
  class:expanded={!block.collapsed}
  class:thought-block={block.kind === 'thought'}
  class:tool-group={block.kind === 'tool_group'}
  class:tool-group-err={block.kind === 'tool_group' && block.counts.err > 0}
  class:tool-group-running={block.kind === 'tool_group' && block.counts.err === 0 && block.counts.running > 0}
  class:a2a-incoming={block.kind === 'a2a_message' && block.direction !== 'outgoing'}
  class:a2a-outgoing={block.kind === 'a2a_message' && block.direction === 'outgoing'}
  data-slot="collapsible-block"
  data-state={block.collapsed ? 'closed' : 'open'}
>
  <button
    type="button"
    class="summary"
    data-slot="collapsible-trigger"
    data-block-id={block.id}
    aria-expanded={!block.collapsed}
    onclick={() => onToggle(block.id)}
    onfocus={() => onFocus(block.id)}
  >
    <span class="caret" class:open={!block.collapsed} aria-hidden="true">
      <svg width="12" height="12" viewBox="0 0 12 12" fill="none">
        <path
          d="M4.5 3L7.5 6L4.5 9"
          stroke="currentColor"
          stroke-width="1.4"
          stroke-linecap="round"
          stroke-linejoin="round"
        />
      </svg>
    </span>

    {#if block.kind === 'tool_group'}
      <span class="pill pill-tool">Tools</span>
      <span class="meta tabular-nums">{block.counts.total}</span>
      <span class="group-counts">
        {#if block.counts.running > 0}
          <span class="status-pill status-in_progress tabular-nums">
            <span class="dot" aria-hidden="true"></span>
            {block.counts.running} running
          </span>
        {/if}
        {#if block.counts.pending > 0}
          <span class="status-pill status-pending tabular-nums">{block.counts.pending} pending</span>
        {/if}
        {#if block.counts.ok > 0}
          <span class="status-pill status-completed tabular-nums">{block.counts.ok} ok</span>
        {/if}
        {#if block.counts.err > 0}
          <span class="status-pill status-failed tabular-nums">{block.counts.err} err</span>
        {/if}
        {#if block.counts.diffs > 0}
          <span class="kind-pill tabular-nums">
            {block.counts.diffs} {block.counts.diffs === 1 ? 'diff' : 'diffs'}
          </span>
        {/if}
      </span>
      {#if block.previewTitle}
        <span class="summary-text muted">{block.previewTitle}</span>
      {/if}
      {#if block.collapsed && blockMatchCount > 0}
        <span class="match-pill tabular-nums">
          {blockMatchCount} {blockMatchCount === 1 ? 'hit' : 'hits'}
        </span>
      {/if}
    {:else if block.kind === 'thought'}
      <span class="tag thought">Thought</span>
      <span class="summary-text thought-preview">
        {singleLinePreview(block.text) || '(empty)'}
      </span>
      {#if block.collapsed && blockMatchCount > 0}
        <span class="match-pill tabular-nums">
          {blockMatchCount} {blockMatchCount === 1 ? 'hit' : 'hits'}
        </span>
      {/if}
      <span class="meta tabular-nums">{block.text.length}c</span>
    {:else if block.kind === 'tool_call'}
      <span class="status-pill status-{block.status}">
        <span class="dot" aria-hidden="true"></span>
        {toolStatusLabel(block.status)}
      </span>
      {#if block.toolKind}
        <span class="kind-pill">{block.toolKind}</span>
      {/if}
      {@const displayTitle = toolDisplayTitle(block)}
      <span class="summary-text" title={displayTitle !== block.title ? block.title : undefined}>
        <HighlightedText
          text={displayTitle}
          query={searchQuery}
          baseMatchIndex={toolOffsets.title}
          {activeMatchIndex}
        />
      </span>
      {#if block.collapsed && blockMatchCount > 0}
        <span class="match-pill tabular-nums">
          {blockMatchCount} {blockMatchCount === 1 ? 'hit' : 'hits'}
        </span>
      {/if}
      {#if block.locations.length > 0}
        <span class="meta mono truncate-meta">{formatLocations(block)}</span>
      {/if}
    {:else if block.kind === 'diff'}
      <span class="pill pill-diff">Diff</span>
      <span class="summary-text mono">
        <HighlightedText
          text={block.path}
          query={searchQuery}
          baseMatchIndex={diffOffsets.path}
          {activeMatchIndex}
        />
      </span>
      {#if block.collapsed && blockMatchCount > 0}
        <span class="match-pill tabular-nums">
          {blockMatchCount} {blockMatchCount === 1 ? 'hit' : 'hits'}
        </span>
      {/if}
      {#if diffData}
        <span class="diff-stat tabular-nums">
          <span class="add">+{diffData.added}</span>
          <span class="del">-{diffData.removed}</span>
        </span>
      {/if}
    {:else if block.kind === 'a2a_message'}
      {@const isOutgoing = block.direction === 'outgoing'}
      <span class="pill pill-a2a" class:a2a-out={isOutgoing}>
        A2A {isOutgoing ? '→' : '←'} {isOutgoing ? (block.to || 'target') : block.from}
      </span>
      <span class="summary-text muted">
        <HighlightedText
          text={block.summary}
          query={searchQuery}
          baseMatchIndex={blockMatchOffset}
          {activeMatchIndex}
        />
      </span>
      {#if block.collapsed && blockMatchCount > 0}
        <span class="match-pill tabular-nums">
          {blockMatchCount} {blockMatchCount === 1 ? 'hit' : 'hits'}
        </span>
      {/if}
    {/if}
  </button>

  {#if !block.collapsed}
    <div
      class="detail"
      class:group-detail={block.kind === 'tool_group'}
      data-slot="collapsible-content"
    >
      {#if block.kind === 'tool_group'}
        {#each block.blocks as child (child.id)}
          <CollapsibleBlock
            block={child}
            focused={focusedBlockId === child.id}
            {focusedBlockId}
            {searchQuery}
            blockMatchOffset={blockMatchOffsets[child.id] ?? 0}
            blockMatchCount={blockMatchCounts[child.id] ?? 0}
            {blockMatchOffsets}
            {blockMatchCounts}
            {activeMatchIndex}
            {onToggle}
            {onFocus}
          />
        {/each}
      {:else if block.kind === 'thought'}
        <div class="thought-body"><HighlightedText
            text={block.text}
            query={searchQuery}
            baseMatchIndex={blockMatchOffset}
            {activeMatchIndex}
          /></div>
      {:else if block.kind === 'tool_call'}
        {#if block.locations.length > 0}
          <div class="detail-row">
            <span class="label">Files</span>
            <span class="value mono">{formatLocations(block)}</span>
          </div>
        {/if}

        {#if block.rawInput !== undefined && block.rawInput !== null}
          {@const inputText = formatToolJsonForSearch(block.rawInput)}
          <div class="detail-section">
            <div class="section-bar">
              <span class="label">Input</span>
              <button
                type="button"
                class="copy-btn"
                class:copied={copiedKey === 'input'}
                aria-label="Copy tool input"
                onclick={() => void handleCopy('input', inputText)}
              >
                {copiedKey === 'input' ? 'Copied' : 'Copy'}
              </button>
            </div>
            <pre class="pre"><HighlightedText
                text={inputText}
                query={searchQuery}
                baseMatchIndex={toolOffsets.input}
                {activeMatchIndex}
              /></pre>
          </div>
        {/if}

        {#if block.content.length > 0}
          <div class="detail-section">
            <div class="section-bar">
              <span class="label">Output</span>
              {#if toolTextOutputsCombined.length > 0}
                <button
                  type="button"
                  class="copy-btn"
                  class:copied={copiedKey === 'output'}
                  aria-label="Copy tool output"
                  onclick={() => void handleCopy('output', toolTextOutputsCombined)}
                >
                  {copiedKey === 'output' ? 'Copied' : 'Copy'}
                </button>
              {/if}
            </div>
            {#each block.content as item, idx (idx)}
              {#if item.type === 'text' && item.text}
                <pre class="pre"><HighlightedText
                    text={item.text}
                    query={searchQuery}
                    baseMatchIndex={toolOffsets.content[idx] ?? 0}
                    {activeMatchIndex}
                  /></pre>
              {:else if item.type === 'diff'}
                <div class="muted note">Diff: {item.path ?? '(file)'} — see diff block below</div>
              {:else if item.type === 'terminal'}
                <div class="muted note">Terminal: {item.terminalId ?? 'attached'}</div>
              {/if}
            {/each}
          </div>
        {/if}

        {#if block.rawOutput !== undefined && block.rawOutput !== null}
          {@const resultText = formatToolJsonForSearch(block.rawOutput)}
          <div class="detail-section">
            <div class="section-bar">
              <span class="label">Result</span>
              <button
                type="button"
                class="copy-btn"
                class:copied={copiedKey === 'result'}
                aria-label="Copy tool result"
                onclick={() => void handleCopy('result', resultText)}
              >
                {copiedKey === 'result' ? 'Copied' : 'Copy'}
              </button>
            </div>
            <pre class="pre"><HighlightedText
                text={resultText}
                query={searchQuery}
                baseMatchIndex={toolOffsets.output}
                {activeMatchIndex}
              /></pre>
          </div>
        {/if}

        {#if block.locations.length === 0 && block.rawInput === undefined && block.content.length === 0 && block.rawOutput === undefined}
          <div class="muted note">(no details)</div>
        {/if}
      {:else if block.kind === 'diff' && diffData}
        {#if diffData.lines.length === 0}
          <div class="muted note">(no changes)</div>
        {:else}
          <div class="diff-view">
            {#each diffData.lines as line, idx (idx)}
              <div class="diff-line diff-{line.kind}">
                <span class="diff-prefix" aria-hidden="true">
                  {line.kind === 'add' ? '+' : line.kind === 'del' ? '-' : ' '}
                </span>
                <span class="diff-text">
                  <HighlightedText
                    text={line.text}
                    query={searchQuery}
                    baseMatchIndex={diffOffsets.lines[idx] ?? 0}
                    {activeMatchIndex}
                  />
                </span>
              </div>
            {/each}
          </div>
        {/if}
      {:else if block.kind === 'a2a_message'}
        <div class="detail-row">
          <span class="label">Direction</span>
          <span class="value">{block.direction === 'outgoing' ? 'Outgoing' : 'Incoming'}</span>
          <span class="label">From</span>
          <span class="value mono">
            {block.from}{#if block.fromThreadId && block.fromThreadId !== block.from}{' '}({block.fromThreadId}){/if}
          </span>
          {#if block.to}
            <span class="label">To</span>
            <span class="value mono">
              {block.to}{#if block.toThreadId && block.toThreadId !== block.to}{' '}({block.toThreadId}){/if}
            </span>
          {/if}
          {#if block.timestamp}
            <span class="label">At</span>
            <span class="value mono tabular-nums">{block.timestamp}</span>
          {/if}
        </div>
        <pre class="pre"><HighlightedText
            text={block.body}
            query={searchQuery}
            baseMatchIndex={a2aBodyOffset}
            {activeMatchIndex}
          /></pre>
      {/if}
    </div>
  {/if}
</div>

<style>
  .block {
    box-sizing: border-box;
    max-width: 100%;
    min-width: 0;
    border: none;
    border-radius: 0;
    background: transparent;
    overflow: visible;
  }

  .summary {
    box-sizing: border-box;
    width: 100%;
    max-width: 100%;
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 2px 2px;
    border: 0;
    border-radius: 0;
    background: transparent;
    color: var(--fg-muted);
    text-align: left;
    min-width: 0;
    font-family: var(--font-sans);
    font-size: var(--text-sm);
    font-weight: 450;
    line-height: 1.35;
    transition: color var(--dur-fast) var(--ease-out);
  }

  .summary:hover {
    background: transparent;
    color: var(--fg);
  }

  .summary:focus-visible {
    outline: none;
    box-shadow: none;
  }

  .caret {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--fg-dim);
    flex-shrink: 0;
    width: 12px;
    height: 12px;
    transition:
      transform var(--dur-fast) var(--ease-out),
      color var(--dur-fast) var(--ease-out);
  }

  .summary:hover .caret {
    color: var(--fg);
  }

  .block.focused > .summary .caret {
    color: var(--accent);
  }

  .block.focused > .summary .summary-text {
    color: var(--fg);
  }

  .caret.open {
    transform: rotate(90deg);
  }

  .tag {
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    font-weight: 500;
    flex-shrink: 0;
  }

  .tag.thought {
    color: var(--fg-dim);
  }

  .pill {
    display: inline-flex;
    align-items: center;
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 500;
    padding: 0;
    border: none;
    border-radius: 0;
    background: transparent;
    line-height: 1.4;
    flex-shrink: 0;
  }

  .pill-tool {
    color: var(--accent);
  }

  .pill-diff {
    color: var(--warn);
  }

  .pill-a2a {
    color: var(--ok);
  }

  .pill-a2a.a2a-out {
    color: var(--accent);
  }

  .group-counts {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .status-pill {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 500;
    padding: 0;
    border: none;
    border-radius: 0;
    background: transparent;
    line-height: 1.4;
    flex-shrink: 0;
  }

  .dot {
    width: 5px;
    height: 5px;
    border-radius: var(--radius-pill);
    background: currentColor;
    flex-shrink: 0;
  }

  .status-pending {
    color: var(--fg-dim);
  }

  .status-in_progress {
    color: var(--accent);
  }

  .status-completed {
    color: var(--ok);
  }

  .status-failed {
    color: var(--err);
  }

  .kind-pill {
    font-family: var(--font-mono);
    color: var(--fg-dim);
    background: transparent;
    border: none;
    border-radius: 0;
    padding: 0;
    font-size: 10.5px;
    font-weight: 500;
    line-height: 1.4;
    flex-shrink: 0;
  }

  .match-pill {
    font-family: var(--font-mono);
    font-size: 10px;
    padding: 0 5px;
    border-radius: var(--radius-xs);
    background: var(--match-bg);
    color: var(--fg);
    flex-shrink: 0;
  }

  .summary-text {
    flex: 1;
    min-width: 0;
    color: var(--fg-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    transition: color var(--dur-fast) var(--ease-out);
  }

  .summary:hover .summary-text {
    color: var(--fg);
  }

  .thought-preview {
    color: var(--fg-dim);
    font-style: italic;
  }

  .meta {
    color: var(--fg-dim);
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    flex-shrink: 0;
  }

  .mono {
    font-family: var(--font-mono);
  }

  .truncate-meta {
    max-width: 240px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .diff-stat {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-family: var(--font-mono);
    font-size: var(--text-xs);
    font-weight: 500;
    flex-shrink: 0;
  }

  .add {
    color: var(--ok);
  }

  .del {
    color: var(--err);
  }

  .detail {
    box-sizing: border-box;
    max-width: calc(100% - 6px);
    min-width: 0;
    margin: 2px 0 4px 6px;
    padding: 4px 0 4px 10px;
    border: none;
    border-left: 1px solid var(--border-subtle);
    background: transparent;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .detail.group-detail {
    margin: 2px 0 4px 6px;
    padding: 2px 0 2px 10px;
    gap: 2px;
    background: transparent;
  }

  .detail-row {
    display: flex;
    align-items: baseline;
    gap: 8px;
    flex-wrap: wrap;
    min-width: 0;
    max-width: 100%;
    font-size: var(--text-sm);
  }

  .detail-section {
    max-width: 100%;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .section-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .copy-btn {
    font-family: var(--font-sans);
    font-size: var(--text-xs);
    font-weight: 500;
    padding: 2px 7px;
    border-radius: var(--radius-xs);
    color: var(--fg-muted);
    background: transparent;
    border: 1px solid var(--border-subtle);
    line-height: 1.35;
    transition:
      background-color var(--dur-fast) var(--ease-out),
      border-color var(--dur-fast) var(--ease-out),
      color var(--dur-fast) var(--ease-out);
  }

  .copy-btn:hover {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: var(--border);
  }

  .copy-btn.copied {
    color: var(--ok);
    border-color: color-mix(in srgb, var(--ok) 35%, transparent);
    background: var(--ok-soft);
  }

  .label {
    color: var(--fg-dim);
    font-size: var(--text-xs);
    font-weight: 500;
  }

  .value {
    color: var(--fg-muted);
    word-break: break-all;
  }

  .pre {
    box-sizing: border-box;
    max-width: 100%;
    min-width: 0;
    margin: 0;
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    background: var(--bg-code);
    border: 1px solid var(--border-subtle);
    white-space: pre-wrap;
    word-break: break-word;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    line-height: 1.48;
    max-height: 360px;
    overflow: auto;
    overscroll-behavior: contain;
  }

  .thought-body {
    max-width: 100%;
    min-width: 0;
    margin: 0;
    white-space: pre-wrap;
    word-break: break-word;
    font-family: var(--font-sans);
    font-size: var(--text-base);
    line-height: 1.58;
    color: var(--fg-muted);
    max-height: 360px;
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  .diff-view {
    box-sizing: border-box;
    max-width: 100%;
    min-width: 0;
    font-family: var(--font-mono);
    font-size: var(--text-sm);
    line-height: 1.45;
    max-height: 360px;
    overflow: auto;
    overscroll-behavior: contain;
    background: var(--bg-code);
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    padding: 4px 0;
  }

  .diff-line {
    display: flex;
    gap: 6px;
    padding: 0 8px;
    white-space: pre-wrap;
    word-break: break-word;
  }

  .diff-prefix {
    user-select: none;
    flex-shrink: 0;
    width: 10px;
  }

  .diff-text {
    flex: 1;
    min-width: 0;
  }

  .diff-context {
    color: var(--fg-muted);
  }

  .diff-add {
    color: var(--ok);
    background: color-mix(in srgb, var(--syn-add) 11%, transparent);
  }

  .diff-del {
    color: var(--err);
    background: color-mix(in srgb, var(--syn-del) 11%, transparent);
  }

  .note {
    font-size: var(--text-sm);
  }

  .muted {
    color: var(--fg-muted);
  }
</style>
