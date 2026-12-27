<script lang="ts">
  import type { SecretRequestView } from './parity';

  interface Props {
    request: SecretRequestView;
    onSubmit: (id: string, value: string) => Promise<void> | void;
    onDeny: (id: string, reason: string) => Promise<void> | void;
  }

  let { request, onSubmit, onDeny }: Props = $props();

  let value = $state('');
  let showValue = $state(false);
  let busy = $state(false);
  let error = $state('');
  let lastRequestId = $state('');
  let inputEl = $state<HTMLInputElement | null>(null);

  const deliveryLabel = $derived(
    request.delivery === 'file' ? 'ephemeral file' : 'env',
  );

  // Reset local secret state whenever the active request changes.
  $effect(() => {
    const id = request.id;
    if (id === lastRequestId) return;
    lastRequestId = id;
    value = '';
    showValue = false;
    busy = false;
    error = '';
    inputEl?.focus();
  });

  // Never retain entered secret values after unmount.
  $effect(() => {
    return () => {
      value = '';
      showValue = false;
    };
  });

  async function handleSubmit(event?: SubmitEvent): Promise<void> {
    event?.preventDefault();
    if (busy) return;
    const secret = value;
    if (!secret) {
      error = 'Enter a secret value or deny this request.';
      inputEl?.focus();
      return;
    }

    // Clear local state immediately before invoking the callback so the blind secret
    // does not linger in DOM or reactive memory.
    value = '';
    showValue = false;
    error = '';
    busy = true;
    try {
      await onSubmit(request.id, secret);
    } catch (err) {
      error = err instanceof Error ? err.message : 'Failed to deliver secret.';
    } finally {
      busy = false;
    }
  }

  async function handleDeny(): Promise<void> {
    if (busy) return;
    value = '';
    showValue = false;
    error = '';
    busy = true;
    try {
      await onDeny(request.id, 'Denied by user');
    } catch (err) {
      error = err instanceof Error ? err.message : 'Failed to deny request.';
    } finally {
      busy = false;
    }
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      void handleDeny();
    }
  }
</script>

<div class="secret-backdrop" role="presentation" onkeydown={handleKeydown}>
  <div
    class="secret-modal"
    role="dialog"
    aria-modal="true"
    aria-labelledby="secret-modal-title-{request.id}"
    aria-describedby="secret-modal-prompt-{request.id}"
    tabindex="-1"
  >
    <header class="secret-head">
      <div class="secret-title-row">
        <span class="secret-badge">SECRET</span>
        <h2 id="secret-modal-title-{request.id}" class="secret-title">
          {request.label}
        </h2>
      </div>
      <div class="secret-meta-chips">
        <span
          class="delivery-badge"
          class:delivery-file={request.delivery === 'file'}
          title="How this secret is delivered to the requested command"
        >
          {deliveryLabel}
        </span>
        {#if request.envVar}
          <code class="env-chip">{request.envVar}</code>
        {/if}
      </div>
    </header>

    <p id="secret-modal-prompt-{request.id}" class="secret-prompt">
      {request.prompt}
    </p>

    {#if request.caller}
      <div class="secret-caller">
        <span class="muted">Requested by</span>
        <code class="caller-chip">{request.caller}</code>
      </div>
    {/if}

    {#if error}
      <div class="secret-error" role="alert">{error}</div>
    {/if}

    <form class="secret-form" onsubmit={handleSubmit}>
      <label class="secret-field">
        <span class="field-label">Secret value</span>
        <div class="input-row">
          <input
            bind:this={inputEl}
            type={showValue ? 'text' : 'password'}
            class="secret-input"
            bind:value
            placeholder="Paste or type secret…"
            disabled={busy}
            autocomplete="new-password"
            spellcheck="false"
            aria-label={request.label}
          />
          <button
            type="button"
            class="secret-btn toggle-btn"
            aria-pressed={showValue}
            disabled={busy}
            onclick={() => (showValue = !showValue)}
          >
            {showValue ? 'Hide' : 'Show'}
          </button>
        </div>
      </label>

      <footer class="secret-footer">
        <span class="blind-note">
          Blind handoff: value is cleared immediately on submit and never echoed to the agent.
        </span>
        <div class="secret-actions">
          <button
            type="button"
            class="secret-btn deny-btn"
            disabled={busy}
            onclick={() => void handleDeny()}
          >
            <span>Deny</span>
            <kbd class="key">Esc</kbd>
          </button>
          <button type="submit" class="secret-btn submit-btn" disabled={busy}>
            <span>{busy ? 'Submitting…' : 'Submit'}</span>
            <kbd class="key key-accent">↵</kbd>
          </button>
        </div>
      </footer>
    </form>
  </div>
</div>

<style>
  .secret-backdrop {
    position: fixed;
    inset: 0;
    z-index: 1000;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
    background: var(--backdrop, rgba(4, 5, 8, 0.68));
  }

  .secret-modal {
    width: min(100%, 480px);
    background: var(--surface, var(--bg-surface, #181b23));
    color: var(--text, var(--fg, #eceef2));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-lg, 12px);
    box-shadow: var(--shadow-lg, 0 24px 60px rgba(0, 0, 0, 0.62));
    padding: 16px;
    display: flex;
    flex-direction: column;
    gap: 12px;
    font-size: var(--text-sm, 12px);
  }

  .secret-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
  }

  .secret-title-row {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .secret-badge {
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.06em;
    padding: 2px 6px;
    border-radius: var(--radius-xs, 4px);
    background: var(--accent-soft, rgba(94, 158, 255, 0.14));
    color: var(--accent, #5e9eff);
    flex-shrink: 0;
  }

  .secret-title {
    margin: 0;
    font-size: var(--text-base, 13px);
    font-weight: 600;
    line-height: 1.35;
    word-break: break-word;
  }

  .secret-meta-chips {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }

  .delivery-badge {
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    padding: 2px 6px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .delivery-badge.delivery-file {
    color: var(--warn, #d29922);
    border-color: color-mix(in srgb, var(--warn, #d29922) 40%, transparent);
    background: var(--warn-soft, rgba(210, 153, 34, 0.15));
  }

  .env-chip,
  .caller-chip {
    font-family: var(--font-mono, monospace);
    font-size: 11px;
    padding: 1px 6px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    color: var(--text, var(--fg, #eceef2));
  }

  .secret-prompt {
    margin: 0;
    padding: 8px 10px;
    background: var(--bg, #0b0c0f);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    color: var(--text, var(--fg, #eceef2));
    line-height: 1.45;
    word-break: break-word;
  }

  .secret-caller {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
  }

  .muted {
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .secret-error {
    padding: 6px 10px;
    border-radius: var(--radius-sm, 6px);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
    border: 1px solid color-mix(in srgb, var(--err, #f85149) 38%, transparent);
    color: var(--err, #f85149);
    font-size: 11px;
  }

  .secret-form {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .secret-field {
    display: flex;
    flex-direction: column;
    gap: 5px;
  }

  .field-label {
    font-size: 11px;
    font-weight: 500;
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .input-row {
    display: flex;
    gap: 6px;
    align-items: stretch;
  }

  .secret-input {
    flex: 1;
    min-width: 0;
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    border-radius: var(--radius-sm, 6px);
    padding: 6px 9px;
    font-family: var(--font-mono, monospace);
    font-size: var(--text-sm, 12px);
  }

  .secret-btn {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 5px 10px;
    border-radius: var(--radius-sm, 6px);
    border: 1px solid var(--border, rgba(255, 255, 255, 0.095));
    background: var(--bg, #0b0c0f);
    color: var(--text, var(--fg, #eceef2));
    font-size: 11px;
    font-weight: 500;
    cursor: pointer;
    flex-shrink: 0;
  }

  .secret-btn:hover:not(:disabled) {
    border-color: var(--border-strong, rgba(255, 255, 255, 0.17));
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
  }

  .toggle-btn {
    color: var(--muted, var(--fg-muted, #939aa8));
    min-width: 52px;
    justify-content: center;
  }

  .secret-footer {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    padding-top: 8px;
    border-top: 1px solid var(--border, rgba(255, 255, 255, 0.095));
  }

  .blind-note {
    font-size: 11px;
    color: var(--muted, var(--fg-muted, #939aa8));
    flex: 1;
    min-width: 180px;
  }

  .secret-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .deny-btn {
    color: var(--muted, var(--fg-muted, #939aa8));
  }

  .deny-btn:hover:not(:disabled) {
    color: var(--err, #f85149);
    border-color: color-mix(in srgb, var(--err, #f85149) 40%, transparent);
    background: var(--err-soft, rgba(248, 81, 73, 0.14));
  }

  .submit-btn {
    background: var(--accent, #5e9eff);
    color: var(--accent-fg, #ffffff);
    border-color: transparent;
  }

  .submit-btn:hover:not(:disabled) {
    background: color-mix(in srgb, var(--accent, #5e9eff) 88%, var(--text, #eceef2));
    border-color: transparent;
  }

  .key {
    font-family: var(--font-mono, monospace);
    font-size: 10px;
    padding: 0 4px;
    border-radius: var(--radius-xs, 4px);
    background: var(--bg-hover, rgba(255, 255, 255, 0.06));
    color: var(--muted, var(--fg-muted, #939aa8));
    line-height: 1.4;
  }

  .key-accent {
    background: rgba(255, 255, 255, 0.18);
    color: inherit;
  }
</style>
