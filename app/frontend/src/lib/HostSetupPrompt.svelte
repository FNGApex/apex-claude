<script lang="ts">
  import type { BackendClient } from './backend';
  import { copySetupCode, openSetupPage, setupPrompt } from './hostSetupUi';
  import type { HostHarnessLogin } from './types';

  interface Props {
    client: BackendClient;
    login: HostHarnessLogin;
    name: string;
    submitting: boolean;
    unencrypted: boolean;
    onSubmit: (loginId: string, input: string) => void;
  }

  let { client, login, name, submitting, unencrypted, onSubmit }: Props = $props();
  let expiresAt = $derived(login.expiresAt);
  let expired = $state(false);
  let prompt = $derived(expired ? undefined : setupPrompt(login));
  let page = $derived(prompt?.url);
  let deviceCode = $derived(prompt?.kind === 'device-code' ? prompt.userCode : undefined);
  let harness = $derived(login.harness);
  let input: HTMLInputElement | undefined = $state();
  let code = $state('');
  let error = $state('');
  let copied = $state('');
  let generation = 0;

  // A lost event must not leave an expired code visible while the host catches up.
  $effect(() => {
    expired = false;
    if (!expiresAt) return;
    const remaining = Date.parse(expiresAt) - Date.now();
    if (remaining > 0 && remaining <= 2_147_483_647) {
      const timer = setTimeout(() => (expired = true), remaining);
      return () => clearTimeout(timer);
    }
  });

  async function open(backend: BackendClient, id: string, url: string) {
    const current = generation;
    const message = await openSetupPage(backend, id, url);
    if (current === generation) error = message;
  }

  async function copy() {
    const text = deviceCode;
    if (!text) return;
    const current = generation;
    const message = await copySetupCode(text);
    if (current === generation && deviceCode === text) copied = message;
  }

  // A replacement code needs its own click, even if the sign-in page stays the same.
  $effect(() => {
    if (deviceCode) copied = '';
  });

  // Keyed by login ID. A new snapshot or sequence number alone must not reopen the page.
  $effect(() => {
    code = error = '';
    if (!page) return;
    void open(client, harness, page);
    return () => {
      generation++;
      code = '';
    };
  });

  $effect(() => {
    if (page && input && !submitting) input.focus();
  });

  function submit(event: SubmitEvent) {
    event.preventDefault();
    const value = code.trim();
    code = '';
    if (value && !submitting && setupPrompt(login)?.kind === 'paste-code') onSubmit(login.loginId, value);
  }
</script>

<div class="prompt" role="group" aria-label="Sign in to {name}">
  {#if login.state === 'starting'}
    <p role="status">Starting sign-in…</p>
  {:else if submitting || login.state === 'verifying'}
    <p role="status">Checking sign-in on the host…</p>
  {:else if page}
    <div class="row">
      <strong>Sign in to {name}</strong>
      <button type="button" class="primary" onclick={() => page && void open(client, harness, page)}>Open &amp; Sign In</button>
    </div>
    {#if unencrypted}
      <p class="warning">This host uses plain HTTP. Others on its network can read the sign-in link and code.</p>
    {/if}
    {#if error}<p class="error" role="alert">{error}</p>{/if}
    {#if deviceCode}
      <div class="row">
        Enter or confirm this code in your browser
        <code translate="no">{deviceCode}</code>
        <button type="button" onclick={copy}>Copy Code</button>
      </div>
      <p role="status">{copied}</p>
    {:else}
      <form class="row" onsubmit={submit} autocomplete="off">
        <label>Paste the code from the sign-in page
          <input type="password" autocomplete="off" spellcheck="false" bind:this={input} bind:value={code} />
        </label>
        <button type="submit" class="primary" disabled={!code.trim()}>Submit Code</button>
      </form>
    {/if}
  {:else if login.state === 'waiting'}
    <p class="error" role="alert">The sign-in prompt is missing, expired or invalid. Skip this step and retry.</p>
  {/if}
</div>

<style>
  .prompt, label { display: grid; gap: 8px; min-width: 0; }
  .prompt { border-top: 1px solid var(--border); padding-top: 10px; }
  .row { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  form.row { align-items: flex-end; }
  label { flex: 1 1 160px; font-size: 12px; }
  input { min-width: 0; width: 100%; }
  code { font-family: var(--font-mono); font-size: 14px; font-weight: 600; user-select: text; }
  p { margin: 0; color: var(--fg-muted); font-size: 12px; }
  .error { color: var(--err); }
  .warning { color: var(--warn); }
  .primary { color: var(--accent); background: var(--accent-soft); }
</style>
