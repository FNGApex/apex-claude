<script lang="ts">
  import type { Snippet } from 'svelte';
  import type { BackendClient } from './backend';
  import ChatMarkdown from './ChatMarkdown.svelte';
  import HighlightedText from './HighlightedText.svelte';
  import { parseMessageSegments } from './markdown';
  import { extractMessagePreview, formatMessageTimestamp } from './messages';
  import { resolveA2AThreadDisplay, type ThreadLookup } from './richRefs';
  import { countMatchesInText } from './search';

  interface Props {
    variant: 'a2a' | 'swarm';
    direction?: 'incoming' | 'outgoing';
    sender: string;
    target?: string;
    sourceId?: string;
    fromThreadId?: string;
    toThreadId?: string;
    badge?: string;
    featureId?: string;
    channel?: string;
    seq?: number;
    summary?: string;
    body?: string;
    mentions?: readonly string[];
    timestamp?: string;
    collapsible?: boolean;
    collapsed?: boolean;
    focused?: boolean;
    selected?: boolean;
    fullWidth?: boolean;
    searchQuery?: string;
    matchOffset?: number;
    matchCount?: number;
    activeMatchIndex?: number;
    client?: BackendClient | null;
    cwd?: string;
    repoPath?: string;
    threadLookup?: ThreadLookup | null;
    onOpenFileLink?: (path: string, line?: number) => void;
    onOpenLedgerItem?: (repoPath: string, agent: string, itemId: number) => void;
    onSelectThread?: (threadId: string) => void;
    onToggle?: () => void;
    onFocus?: () => void;
    onSelect?: () => void;
    headerAction?: Snippet;
  }

  let {
    variant,
    direction = 'incoming',
    sender,
    target,
    sourceId,
    fromThreadId,
    toThreadId,
    badge,
    featureId,
    channel,
    seq,
    summary = '',
    body = '',
    mentions,
    timestamp,
    collapsible = false,
    collapsed = false,
    focused = false,
    selected = false,
    fullWidth = false,
    searchQuery = '',
    matchOffset = 0,
    matchCount = 0,
    activeMatchIndex = -1,
    client = null,
    cwd = '',
    repoPath = '',
    threadLookup = null,
    onOpenFileLink,
    onOpenLedgerItem,
    onSelectThread,
    onToggle,
    onFocus,
    onSelect,
    headerAction,
  }: Props = $props();

  let isOutgoing = $derived(direction === 'outgoing');
  let hasSearch = $derived(searchQuery.trim().length > 0);
  let bodyMatchOffset = $derived(
    variant === 'a2a' ? matchOffset + countMatchesInText(summary, searchQuery) : matchOffset,
  );
  let displayBody = $derived(body || (!collapsible && !summary ? '' : body));
  let showCollapsedPreview = $derived.by(() => {
    if (!collapsible || !collapsed) return false;
    const trimmedBody = body.trim();
    const trimmedSummary = summary.trim();
    if (!trimmedBody || trimmedBody === trimmedSummary) return false;
    return true;
  });
  let collapsedPreview = $derived(showCollapsedPreview ? extractMessagePreview(body, 110) : '');
  let bodySegments = $derived(
    !hasSearch && displayBody ? parseMessageSegments(displayBody) : [],
  );
  let showExpandedSummary = $derived(
    Boolean(summary && displayBody && summary.trim() !== displayBody.trim() && !collapsible),
  );
  let formattedTime = $derived(formatMessageTimestamp(timestamp));
  let senderLabel = $derived(variant === 'swarm' ? `@${sender}` : sender);
  let senderDisplay = $derived(
    variant === 'a2a'
      ? resolveA2AThreadDisplay(sender, fromThreadId ?? sourceId, threadLookup)
      : null,
  );
  let targetDisplay = $derived(
    variant === 'a2a' && target
      ? resolveA2AThreadDisplay(target, toThreadId, threadLookup)
      : null,
  );
  let shownSenderRawId = $derived(
    Boolean(
      senderDisplay?.resolved &&
        senderDisplay.rawId &&
        senderDisplay.rawId !== senderDisplay.displayName,
    ),
  );
  let shownTargetRawId = $derived(
    Boolean(
      targetDisplay?.resolved &&
        targetDisplay.rawId &&
        targetDisplay.rawId !== targetDisplay.displayName,
    ),
  );
  let cleanSourceChip = $derived(
    sourceId &&
      sourceId !== sender &&
      sourceId !== target &&
      !(shownSenderRawId && sourceId === senderDisplay?.rawId) &&
      !(shownTargetRawId && sourceId === targetDisplay?.rawId)
      ? sourceId
      : '',
  );
  let showSummaryInHeader = $derived(Boolean(summary && (collapsible || !displayBody)));

  function handleBodyKeydown(e: KeyboardEvent): void {
    if (!onSelect) return;
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      onSelect();
    }
  }
</script>

{#snippet metaHeader()}
  <span class="kind-pill" class:kind-a2a={variant === 'a2a'} class:kind-swarm={variant === 'swarm'}>
    {#if variant === 'a2a'}
      <svg class="kind-icon" width="11" height="11" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <path d="M2.5 5.5h9.5l-2.2-2.2"></path>
        <path d="M13.5 10.5H4l2.2 2.2"></path>
      </svg>
      <span>A2A</span>
    {:else}
      <svg class="kind-icon" width="11" height="11" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round" aria-hidden="true">
        <path d="M8 1.7L13.3 4.8v6.4L8 14.3 2.7 11.2V4.8L8 1.7z"></path>
        <circle cx="8" cy="8" r="1.4" fill="currentColor" stroke="none"></circle>
      </svg>
      <span>SWARM</span>
    {/if}
  </span>

  {#if variant === 'a2a'}
    <span class="dir-arrow" aria-hidden="true">{isOutgoing ? '→' : '←'}</span>
    {#if senderDisplay?.resolved}
      {#if !collapsible && onSelectThread && senderDisplay.threadId}
        <button
          type="button"
          class="thread-name-btn"
          data-slot="a2a-thread-link"
          data-thread-id={senderDisplay.threadId}
          title={senderDisplay.tooltip}
          onclick={(e) => {
            e.stopPropagation();
            onSelectThread?.(senderDisplay.threadId!);
          }}
        >{senderDisplay.displayName}</button>
      {:else}
        <span class="sender" title={senderDisplay.tooltip}>{senderDisplay.displayName}</span>
      {/if}
      {#if shownSenderRawId}
        <span class="chip mono" data-slot="a2a-raw-id">{senderDisplay.rawId}</span>
      {/if}
    {:else}
      <span class="sender mono">{senderLabel}</span>
    {/if}
    {#if target}
      <span class="target-sep" aria-hidden="true">→</span>
      {#if targetDisplay?.resolved}
        {#if !collapsible && onSelectThread && targetDisplay.threadId}
          <button
            type="button"
            class="thread-name-btn"
            data-slot="a2a-thread-link"
            data-thread-id={targetDisplay.threadId}
            title={targetDisplay.tooltip}
            onclick={(e) => {
              e.stopPropagation();
              onSelectThread?.(targetDisplay.threadId!);
            }}
          >{targetDisplay.displayName}</button>
        {:else}
          <span class="target" title={targetDisplay.tooltip}>{targetDisplay.displayName}</span>
        {/if}
        {#if shownTargetRawId}
          <span class="chip mono" data-slot="a2a-raw-id">{targetDisplay.rawId}</span>
        {/if}
      {:else}
        <span class="target mono">{target}</span>
      {/if}
    {/if}
    {#if cleanSourceChip}
      <span class="chip mono">{cleanSourceChip}</span>
    {/if}
    {#if badge}
      <span class="badge-pill">{badge}</span>
    {/if}
  {:else}
    {#if seq !== undefined && seq > 0}
      <span class="chip seq-chip tabular-nums">#{seq}</span>
    {/if}
    {#if badge}
      <span class="badge-pill badge-swarm">{badge}</span>
    {/if}
    <span class="sender mono">{senderLabel}</span>
    {#if featureId}
      <span class="chip mono">{featureId}</span>
    {/if}
    {#if channel}
      <span class="chip mono">#{channel}</span>
    {/if}
    {#if cleanSourceChip}
      <span class="chip mono">{cleanSourceChip}</span>
    {/if}
  {/if}
{/snippet}

{#snippet renderedBody()}
  {#if displayBody}
    {#if hasSearch}
      <pre class="bubble-plain"><HighlightedText
          text={displayBody}
          query={searchQuery}
          baseMatchIndex={bodyMatchOffset}
          {activeMatchIndex}
        /></pre>
    {:else}
      {#each bodySegments as seg, sIdx (sIdx)}
        {#if seg.kind === 'code'}
          <div class="bubble-code-wrap">
            {#if seg.lang}
              <div class="bubble-code-lang mono">{seg.lang}</div>
            {/if}
            <pre class="bubble-code"><code>{seg.code}</code></pre>
          </div>
        {:else if client}
          <ChatMarkdown
            text={seg.text}
            {client}
            {cwd}
            repoPath={repoPath || cwd}
            {threadLookup}
            mode="prose"
            onOpenFileLink={onOpenFileLink ? (p, line) => onOpenFileLink(p, line) : undefined}
            {onOpenLedgerItem}
            {onSelectThread}
          />
        {:else}
          <pre class="bubble-plain">{seg.text}</pre>
        {/if}
      {/each}
    {/if}
  {/if}
{/snippet}

<div
  class="bubble-wrap"
  class:outgoing={isOutgoing}
  class:incoming={!isOutgoing}
  class:full-width={fullWidth}
>
  <article
    class="bubble"
    class:variant-a2a={variant === 'a2a'}
    class:variant-swarm={variant === 'swarm'}
    class:outgoing={isOutgoing}
    class:incoming={!isOutgoing}
    class:full-width={fullWidth}
    class:focused
    class:selected
    class:is-collapsible={collapsible}
    class:is-collapsed={collapsible && collapsed}
    data-slot={collapsible ? 'collapsible-block' : 'message-bubble'}
    data-state={collapsible ? (collapsed ? 'closed' : 'open') : undefined}
    data-variant={variant}
    data-direction={direction}
  >
    {#if collapsible}
      <div class="bubble-head">
        <button
          type="button"
          class="bubble-trigger"
          data-slot="collapsible-trigger"
          aria-expanded={!collapsed}
          onclick={() => onToggle?.()}
          onfocus={() => onFocus?.()}
        >
          <span class="caret" class:open={!collapsed} aria-hidden="true">
            <svg width="11" height="11" viewBox="0 0 12 12" fill="none">
              <path
                d="M4.5 3L7.5 6L4.5 9"
                stroke="currentColor"
                stroke-width="1.5"
                stroke-linecap="round"
                stroke-linejoin="round"
              />
            </svg>
          </span>
          <span class="head-meta">
            {@render metaHeader()}
          </span>
          {#if showSummaryInHeader}
            <span class="head-summary">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </span>
          {/if}
          {#if collapsed && matchCount > 0}
            <span class="match-pill tabular-nums">
              {matchCount} {matchCount === 1 ? 'hit' : 'hits'}
            </span>
          {/if}
          {#if formattedTime}
            <span class="timestamp tabular-nums" title={timestamp}>{formattedTime}</span>
          {/if}
        </button>
        {#if headerAction}
          <div class="head-action">
            {@render headerAction()}
          </div>
        {/if}
      </div>

      {#if collapsed && collapsedPreview}
        <div class="collapsed-preview">{collapsedPreview}</div>
      {/if}

      {#if !collapsed}
        <div class="bubble-body" data-slot="collapsible-content">
          {#if displayBody}
            {@render renderedBody()}
          {:else if summary}
            <div class="bubble-summary-text">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </div>
          {/if}
          {#if mentions && mentions.length > 0}
            <div class="mentions-row">
              {#each mentions as mention, mIdx (`${mention}:${mIdx}`)}
                <span class="mention-chip mono">@{mention.replace(/^@/, '')}</span>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    {:else}
      <div class="bubble-head static-head">
        <div class="head-meta">
          {@render metaHeader()}
        </div>
        <div class="head-right">
          {#if matchCount > 0}
            <span class="match-pill tabular-nums">
              {matchCount} {matchCount === 1 ? 'hit' : 'hits'}
            </span>
          {/if}
          {#if formattedTime}
            <span class="timestamp tabular-nums" title={timestamp}>{formattedTime}</span>
          {/if}
          {#if headerAction}
            <div class="head-action">
              {@render headerAction()}
            </div>
          {/if}
        </div>
      </div>

      {#if onSelect}
        <div
          class="bubble-body selectable"
          role="button"
          tabindex="0"
          onclick={() => onSelect?.()}
          onkeydown={handleBodyKeydown}
        >
          {#if showExpandedSummary}
            <div class="bubble-summary-text">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </div>
          {/if}
          {#if displayBody}
            {@render renderedBody()}
          {:else if summary}
            <div class="bubble-summary-text">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </div>
          {/if}
          {#if mentions && mentions.length > 0}
            <div class="mentions-row">
              {#each mentions as mention, mIdx (`${mention}:${mIdx}`)}
                <span class="mention-chip mono">@{mention.replace(/^@/, '')}</span>
              {/each}
            </div>
          {/if}
        </div>
      {:else}
        <div class="bubble-body">
          {#if showExpandedSummary}
            <div class="bubble-summary-text">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </div>
          {/if}
          {#if displayBody}
            {@render renderedBody()}
          {:else if summary}
            <div class="bubble-summary-text">
              <HighlightedText
                text={summary}
                query={searchQuery}
                baseMatchIndex={matchOffset}
                {activeMatchIndex}
              />
            </div>
          {/if}
          {#if mentions && mentions.length > 0}
            <div class="mentions-row">
              {#each mentions as mention, mIdx (`${mention}:${mIdx}`)}
                <span class="mention-chip mono">@{mention.replace(/^@/, '')}</span>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    {/if}
  </article>
</div>

<style>
  .bubble-wrap {
    display: flex;
    width: 100%;
    min-width: 0;
  }

  .bubble-wrap.incoming {
    justify-content: flex-start;
  }

  .bubble-wrap.outgoing {
    justify-content: flex-end;
  }

  .bubble-wrap.full-width {
    justify-content: stretch;
  }

  .bubble {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
    overflow-wrap: anywhere;
    display: flex;
    flex-direction: column;
    gap: 5px;
    padding: 7px 10px;
    border: 1px solid var(--border);
    color: var(--fg);
    font-size: var(--tui-font-size, 13px);
    transition:
      border-color var(--dur-fast) var(--ease-out),
      background-color var(--dur-fast) var(--ease-out);
  }

  .bubble.incoming {
    border-radius: 12px 12px 12px 3px;
  }

  .bubble.outgoing {
    border-radius: 12px 12px 3px 12px;
  }

  .bubble.full-width {
    width: 100%;
    max-width: 100%;
    border-radius: 10px;
  }

  /* Distinct A2A cool emerald/teal accent */
  .bubble.variant-a2a.incoming {
    background: color-mix(in srgb, var(--ok) 11%, var(--bg-elevated));
    border-color: color-mix(in srgb, var(--ok) 30%, var(--border));
  }

  .bubble.variant-a2a.outgoing {
    background: color-mix(in srgb, var(--accent) 11%, var(--bg-elevated));
    border-color: color-mix(in srgb, var(--ok) 36%, var(--border));
  }

  /* Distinct Swarm warm amber accent */
  .bubble.variant-swarm.incoming {
    background: color-mix(in srgb, var(--warn) 11%, var(--bg-elevated));
    border-color: color-mix(in srgb, var(--warn) 30%, var(--border));
  }

  .bubble.variant-swarm.outgoing {
    background: color-mix(in srgb, var(--accent) 13%, var(--bg-surface));
    border-color: color-mix(in srgb, var(--warn) 38%, var(--border));
    border-left: 2px solid color-mix(in srgb, var(--warn) 72%, transparent);
  }

  .bubble.focused {
    border-color: var(--accent);
    box-shadow: 0 0 0 1px color-mix(in srgb, var(--accent) 45%, transparent);
  }

  .bubble.selected {
    border-color: var(--accent);
  }

  .bubble-head {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  .bubble-head.static-head {
    justify-content: space-between;
    flex-wrap: wrap;
    row-gap: 4px;
  }

  .bubble-trigger {
    flex: 1 1 auto;
    min-width: 0;
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 5px 6px;
    padding: 0;
    border: 0;
    border-radius: var(--radius-xs);
    background: transparent;
    color: var(--fg-muted);
    font-weight: 400;
    text-align: left;
    cursor: pointer;
  }

  .bubble-trigger:hover:not(:disabled) {
    background: transparent;
    border-color: transparent;
    color: var(--fg);
  }

  .caret {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 12px;
    height: 12px;
    flex-shrink: 0;
    color: var(--fg-dim);
    transition: transform var(--dur-fast) var(--ease-out);
  }

  .caret.open {
    transform: rotate(90deg);
  }

  .head-meta {
    display: inline-flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 4px 5px;
    min-width: 0;
  }

  .head-right {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    margin-left: auto;
    flex-shrink: 0;
  }

  .head-action {
    display: inline-flex;
    align-items: center;
    flex-shrink: 0;
  }

  .kind-pill {
    display: inline-flex;
    align-items: center;
    gap: 3px;
    padding: 1px 6px;
    border-radius: var(--radius-pill);
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.04em;
    line-height: 1.45;
    flex-shrink: 0;
  }

  .kind-pill.kind-a2a {
    color: var(--ok);
    background: color-mix(in srgb, var(--ok) 15%, transparent);
    border: 1px solid color-mix(in srgb, var(--ok) 32%, transparent);
  }

  .kind-pill.kind-swarm {
    color: var(--warn);
    background: color-mix(in srgb, var(--warn) 16%, transparent);
    border: 1px solid color-mix(in srgb, var(--warn) 34%, transparent);
  }

  .kind-icon {
    flex-shrink: 0;
  }

  .dir-arrow,
  .target-sep {
    color: var(--fg-dim);
    font-size: 11px;
    line-height: 1;
  }

  .sender,
  .target {
    font-size: 11.5px;
    font-weight: 600;
    color: var(--fg);
  }

  .thread-name-btn {
    padding: 0 2px;
    border: 0;
    border-radius: var(--radius-xs);
    background: transparent;
    color: var(--fg);
    font-family: var(--font-sans);
    font-size: 11.5px;
    font-weight: 600;
    line-height: 1.3;
    cursor: pointer;
    text-decoration: underline;
    text-decoration-color: color-mix(in srgb, var(--accent) 35%, transparent);
    text-underline-offset: 2px;
  }

  .thread-name-btn:hover {
    color: var(--accent);
    text-decoration-color: var(--accent);
    background: transparent;
  }

  .thread-name-btn:focus-visible {
    outline: none;
    box-shadow: var(--ring);
  }

  .mono {
    font-family: var(--font-mono);
  }

  .chip {
    display: inline-flex;
    align-items: center;
    padding: 0 5px;
    border-radius: var(--radius-xs);
    font-size: 10.5px;
    line-height: 1.5;
    color: var(--fg-muted);
    background: color-mix(in srgb, var(--fg) 6%, transparent);
    border: 1px solid var(--border-subtle);
  }

  .seq-chip {
    color: var(--fg-dim);
  }

  .badge-pill {
    display: inline-flex;
    align-items: center;
    padding: 0 6px;
    border-radius: var(--radius-pill);
    font-size: 10px;
    font-weight: 600;
    line-height: 1.5;
    letter-spacing: 0.02em;
    color: var(--ok);
    background: color-mix(in srgb, var(--ok) 11%, transparent);
    border: 1px solid color-mix(in srgb, var(--ok) 26%, transparent);
  }

  .badge-pill.badge-swarm {
    color: var(--warn);
    background: color-mix(in srgb, var(--warn) 12%, transparent);
    border-color: color-mix(in srgb, var(--warn) 28%, transparent);
  }

  .head-summary {
    flex: 1 1 120px;
    min-width: 0;
    color: var(--fg);
    font-size: 12px;
    line-height: 1.35;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .match-pill {
    display: inline-flex;
    align-items: center;
    padding: 0 5px;
    border-radius: var(--radius-pill);
    font-size: 10px;
    font-weight: 600;
    line-height: 1.5;
    color: var(--match-active-fg);
    background: var(--match-active-bg);
    flex-shrink: 0;
  }

  .timestamp {
    margin-left: auto;
    font-size: 10.5px;
    line-height: 1;
    color: var(--fg-dim);
    white-space: nowrap;
    flex-shrink: 0;
  }

  .collapsed-preview {
    padding-left: 18px;
    font-size: 11.5px;
    line-height: 1.35;
    color: var(--fg-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    min-width: 0;
  }

  .bubble-body {
    display: flex;
    flex-direction: column;
    gap: 5px;
    min-width: 0;
    max-width: 100%;
    overflow-wrap: anywhere;
  }

  .bubble-body.selectable {
    cursor: pointer;
    border-radius: var(--radius-xs);
  }

  .bubble-summary-text {
    font-size: 12.5px;
    font-weight: 600;
    line-height: 1.4;
    color: var(--fg);
    overflow-wrap: anywhere;
  }

  .bubble-plain {
    margin: 0;
    max-width: 100%;
    min-width: 0;
    overflow-x: auto;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    font-family: var(--font-sans);
    font-size: calc(var(--tui-font-size, 13px) * 0.98);
    line-height: 1.5;
    color: var(--fg);
  }

  .bubble-code-wrap {
    max-width: 100%;
    min-width: 0;
    border: 1px solid var(--border-subtle);
    border-radius: var(--radius-sm);
    background: var(--bg-code);
    overflow: hidden;
  }

  .bubble-code-lang {
    padding: 3px 8px;
    font-size: 10px;
    color: var(--fg-dim);
    border-bottom: 1px solid var(--border-subtle);
    background: color-mix(in srgb, var(--fg) 3%, transparent);
  }

  .bubble-code {
    margin: 0;
    padding: 8px 10px;
    max-width: 100%;
    min-width: 0;
    overflow-x: auto;
    font-family: var(--font-mono);
    font-size: 11.5px;
    line-height: 1.45;
    color: var(--fg);
  }

  .bubble-body :global(.prose-block) {
    max-width: 100%;
    min-width: 0;
    font-size: calc(var(--tui-font-size, 13px) * 0.98);
    line-height: 1.5;
  }

  .bubble-body :global(.prose-table-wrap),
  .bubble-body :global(pre),
  .bubble-body :global(table) {
    max-width: 100%;
    min-width: 0;
    overflow-x: auto;
  }

  .mentions-row {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
    margin-top: 2px;
  }

  .mention-chip {
    display: inline-flex;
    align-items: center;
    padding: 0 5px;
    border-radius: var(--radius-pill);
    font-size: 10.5px;
    line-height: 1.5;
    color: var(--accent);
    background: var(--accent-subtle);
    border: 1px solid color-mix(in srgb, var(--accent) 24%, transparent);
  }
</style>
