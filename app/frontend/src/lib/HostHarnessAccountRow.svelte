<script lang="ts">
  import { hostAccountStatus, hostLoginRunning } from './hostHarnesses';
  import type { HostHarness, HostHarnessAccount, HostHarnessLogin } from './types';

  interface Props {
    harness: HostHarness;
    account: HostHarnessAccount;
    login?: HostHarnessLogin;
    hostName: string;
    /** Others on the host's network can read what is sent to it. */
    unencrypted: boolean;
    busy: boolean;
    onSignIn: () => void;
    onOpen: (page: string) => void;
    onSubmit: (loginId: string, input: string) => void;
    onCancel: (loginId: string) => void;
    onActivate: () => void;
    onRemove: () => void;
  }

  let {
    harness, account, login, hostName, unencrypted, busy, onSignIn, onOpen, onSubmit, onCancel, onActivate, onRemove,
  }: Props = $props();

  let code = $state('');
  let copied = $state('');
  let removing = $state(false);
  let active = $derived(hostLoginRunning(login) ? login : undefined);
  let loginId = $derived(active?.loginId);
  let ready = $derived(account.authStatus === 'ready');
  let prompt = $derived(active?.prompt);
  let expires = $derived(active?.expiresAt ? new Date(active.expiresAt) : undefined);

  $effect(() => {
    void loginId; // A code belongs to one sign-in.
    code = copied = '';
  });

  function submit(event: SubmitEvent) {
    event.preventDefault();
    const input = code.trim();
    if (!active || !input) return;
    code = '';
    onSubmit(active.loginId, input);
  }

  async function copy(text: string, what: string) {
    try {
      await navigator.clipboard.writeText(text);
      copied = `Copied the ${what}.`;
    } catch {
      copied = `Could not copy the ${what}.`;
    }
  }
</script>

<div class="account" data-account={account.id}>
  <div class="row">
    <strong><bdi>{account.label || account.id}</bdi></strong>
    <span class="muted"><bdi>{account.id}</bdi></span>
    {#if account.active}<span class="badge">Default</span>{/if}
    <span class="badge" class:ok={ready} class:warn={!ready}>{hostAccountStatus(account)}</span>
    <span class="muted grow"><bdi>{ready ? (account.authDetail ?? '') : ''}</bdi></span>
    {#if !active && harness.loginSupported && !account.hasApiKey}
      <button type="button" class:primary={!ready} disabled={busy} onclick={onSignIn}>
        {ready && !account.shared ? 'Sign In Again' : 'Sign In'}
      </button>
    {/if}
    {#if !account.active}
      <button type="button" disabled={busy} onclick={onActivate}>Make Default</button>
    {/if}
    {#if removing}
      <button type="button" class="danger" disabled={busy} onclick={() => { removing = false; onRemove(); }}>
        Confirm Remove
      </button>
      <button type="button" disabled={busy} onclick={() => (removing = false)}>Keep</button>
    {:else}
      <button type="button" disabled={busy} onclick={() => (removing = true)}>Remove</button>
    {/if}
  </div>
  {#if removing}
    <p class="muted">
      This deletes the {harness.name} account <bdi>{account.label || account.id}</bdi> (<bdi>{account.id}</bdi>) and its
      login from <bdi>{hostName}</bdi>.
    </p>
  {/if}

  {#if active}
    <div class="login" role="group" aria-label="Sign in to {harness.name}, {account.label}">
      {#if prompt && !prompt.url}
        <p class="error">The host sent a sign-in link that ApexCode will not open. Cancel, and update apex-swarmd on the host.</p>
      {:else if prompt}
        <ol>
          <li>
            <button type="button" class="primary" title={prompt.url} onclick={() => onOpen(prompt.url)}>
              Open {new URL(prompt.url).hostname} in Your Browser
            </button>
            <button type="button" onclick={() => void copy(prompt.url, 'link')}>Copy Link</button>
          </li>
          {#if prompt.kind === 'device-code'}
            {@const userCode = prompt.userCode ?? ''}
            <li>
              Enter or confirm this code there:
              <code translate="no">{userCode || 'missing'}</code>
              <button type="button" disabled={!userCode} onclick={() => void copy(userCode, 'code')}>Copy Code</button>
            </li>
          {:else}
            <li>
              <form onsubmit={submit} autocomplete="off">
                <label class="grow">Paste the code that the page shows
                  <input type="password" autocomplete="off" spellcheck="false" bind:value={code}
                    disabled={busy || !active.acceptsInput} />
                </label>
                <button type="submit" class="primary" disabled={busy || !active.acceptsInput || !code.trim()}>Submit Code</button>
              </form>
            </li>
          {/if}
        </ol>
        <p class="muted" role="status">{copied}</p>
        {#if active.message}<p class="muted">{active.message}</p>{/if}
        {#if unencrypted}
          <p class="muted">This host uses plain HTTP: others on its network can read this page link and code.</p>
        {/if}
      {/if}
      <div class="row">
        <span class="muted grow" role="status">
          {#if active.state === 'starting'}
            Starting the sign-in on the host…
          {:else if active.state === 'verifying'}
            Checking the login on the host…
          {:else}
            Waiting for you{expires && !Number.isNaN(expires.getTime())
              ? ` until ${expires.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}` : ''}.
          {/if}
        </span>
        <button type="button" onclick={() => onCancel(active.loginId)}>Cancel Sign-In</button>
      </div>
    </div>
  {:else if login?.message}
    <p class={login.state === 'succeeded' ? 'muted' : 'error'}>{login.message}</p>
  {/if}
</div>

<style>
  .account { display: grid; gap: 8px; }
  .row, form { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  form { align-items: flex-end; }
  .grow { flex: 1 1 120px; min-width: 0; }
  p, ol { margin: 0; }
  p:empty { display: none; }
  ol { padding-left: 18px; display: grid; gap: 8px; }
  .login {
    display: grid;
    gap: 10px;
    padding: 10px 12px;
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: var(--radius-sm);
  }

  .muted { color: var(--fg-muted); font-size: 12px; }
  .badge {
    font-size: 11px;
    font-weight: 600;
    color: var(--fg-muted);
    background: var(--bg-active);
    padding: 2px 8px;
    border-radius: 999px;
  }

  .ok { color: var(--ok); background: var(--ok-soft); }
  .warn { color: var(--warn); background: var(--warn-soft); }
  .error, .danger { color: var(--err); }
  .primary { color: var(--accent); background: var(--accent-soft); }
  code { font-family: var(--font-mono); font-size: 14px; font-weight: 600; user-select: text; }
  label { display: grid; gap: 4px; color: var(--fg-muted); font-size: 12px; }
  input { color: var(--fg); min-width: 0; width: 100%; font-size: 13px; }
</style>
