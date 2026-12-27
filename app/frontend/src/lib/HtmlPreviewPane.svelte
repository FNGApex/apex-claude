<script lang="ts">
  import { formatByteSize } from './parity';

  interface Props {
    title?: string;
    previewId: string;
    srcdoc: string;
    bytes?: number;
    onRefresh?: () => void;
    onClose?: () => void;
  }

  let {
    title = 'HTML Preview',
    previewId,
    srcdoc,
    bytes,
    onRefresh,
    onClose,
  }: Props = $props();

  const resolvedTitle = $derived(title.trim() || 'HTML Preview');
  const resolvedBytes = $derived(
    typeof bytes === 'number' && Number.isFinite(bytes) && bytes >= 0
      ? bytes
      : new TextEncoder().encode(srcdoc).byteLength,
  );
</script>

<div class="preview-pane">
  <header class="preview-header">
    <div class="preview-title-group">
      <span class="sandbox-badge" role="status">SANDBOXED</span>
      <span class="preview-title truncate" title={resolvedTitle}>{resolvedTitle}</span>
      <code class="preview-id truncate" title={previewId}>{previewId}</code>
      <span class="preview-meta tabular-nums">{formatByteSize(resolvedBytes)}</span>
    </div>
    <div class="preview-controls">
      {#if onRefresh}
        <button
          type="button"
          class="preview-btn"
          aria-label="Refresh HTML preview"
          onclick={onRefresh}
        >
          Refresh
        </button>
      {/if}
      {#if onClose}
        <button
          type="button"
          class="preview-btn"
          aria-label="Close HTML preview"
          onclick={onClose}
        >
          Close
        </button>
      {/if}
    </div>
  </header>

  <div class="preview-body">
    <iframe
      title={resolvedTitle}
      class="preview-frame"
      sandbox="allow-scripts"
      referrerpolicy="no-referrer"
      {srcdoc}
    ></iframe>
  </div>
</div>

<style>
  .preview-pane {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    font-size: var(--text-sm, 12px);
  }

  .preview-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    min-height: 40px;
    border-bottom: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    background: var(--surface, var(--bg-surface, #181b23));
    flex-shrink: 0;
  }

  .preview-title-group {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .sandbox-badge {
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.06em;
    padding: 2px 6px;
    border-radius: var(--radius-xs, 4px);
    background: var(--accent-soft, rgba(94, 158, 255, 0.14));
    color: var(--accent, #5e9eff);
    flex-shrink: 0;
  }

  .preview-title {
    font-weight: 600;
    min-width: 0;
  }

  .preview-id {
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    color: var(--muted, var(--fg-muted, #939aa8));
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 1px 5px;
    max-width: 140px;
  }

  .preview-meta {
    font-size: 11px;
    color: var(--muted, var(--fg-muted, #939aa8));
    flex-shrink: 0;
  }

  .preview-controls {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .preview-btn {
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-xs, 4px);
    padding: 4px 8px;
    font-size: 11px;
    cursor: pointer;
  }

  .preview-btn:hover:not(:disabled) {
    border-color: var(--accent, #5e9eff);
  }

  .preview-body {
    flex: 1;
    min-height: 0;
    width: 100%;
    position: relative;
    background: var(--bg, #0b0c0f);
  }

  .preview-frame {
    display: block;
    width: 100%;
    height: 100%;
    border: 0;
    background: #ffffff;
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .tabular-nums {
    font-variant-numeric: tabular-nums;
  }
</style>
