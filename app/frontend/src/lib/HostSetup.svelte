<script lang="ts">
  import type { BackendClient } from './backend';
  import type { createHostSetup, SetupState } from './hostSetup';
  import HostSetupPrompt from './HostSetupPrompt.svelte';

  interface Props {
    client: BackendClient;
    controller?: ReturnType<typeof createHostSetup>;
    setup: SetupState;
    connected: boolean;
    busy: boolean;
    signingIn: boolean;
    unencrypted: boolean;
    choices: { id: string; installed: boolean; ready: boolean }[];
  }

  let { client, controller, setup, connected, busy, signingIn, unencrypted, choices }: Props = $props();
  const names: Record<string, string> = { codex: 'Codex', claude: 'Claude Code', agy: 'Antigravity' };
  let excluded = $state<string[]>([]);
  let selected = $derived(choices.filter((h) => !h.ready && !excluded.includes(h.id)).map((h) => h.id));
  let blocked = $derived(!connected || busy || signingIn || !controller);
  let login = $derived(connected && setup.running ? setup.login : undefined);
</script>

<section aria-label="Setup Host">
  <div class="row">
    <h3>Setup Host</h3>
    {#if setup.running}
      <button type="button" onclick={() => controller?.cancel()}>Cancel Setup</button>
    {/if}
  </div>
  {#if !setup.running}
    <p>Install missing harnesses and sign in one at a time. Setup adds a Default account when needed.</p>
    <div class="row">
      {#each choices as choice (choice.id)}
        <label>
          <input type="checkbox" checked={selected.includes(choice.id)} disabled={choice.ready}
            onchange={(event) => {
              excluded = event.currentTarget.checked
                ? excluded.filter((id) => id !== choice.id)
                : [...excluded, choice.id];
            }} />
          {names[choice.id]}
          {#if choice.ready}<span class="ready">Ready</span>{/if}
        </label>
      {/each}
    </div>
    <div class="row">
      <button type="button" class="primary" disabled={blocked || !selected.length}
        onclick={() => controller?.start(selected)}>Install &amp; Sign In Selected</button>
      {#if !connected}
        <p>Reconnect to start setup.</p>
      {:else if signingIn}
        <p>Finish or cancel the current sign-in first.</p>
      {/if}
    </div>
  {:else}
    <p>Installs the host has already accepted can finish after you skip a step or cancel setup.</p>
  {/if}
  {#if setup.error}<p class="error" role="alert">{setup.error}</p>{/if}
  {#if setup.steps.length}
    <ul aria-label="Setup progress" aria-live="polite">
      {#each setup.steps as step (step.id)}
        {@const failed = step.status === 'Failed'}
        {@const retryable = failed || step.status === 'Skipped'}
        <li>
          <div class="row">
            <strong>{names[step.id]}</strong>
            <span class="status" class:ready={step.status === 'Ready'} class:error={failed}>{step.status}</span>
            {#if setup.running && !retryable && step.status !== 'Ready'}
              <button type="button" aria-label="Skip {names[step.id]}" onclick={() => controller?.skip(step.id)}>Skip</button>
            {:else if !setup.running && retryable}
              <button type="button" aria-label="Retry {names[step.id]}" disabled={blocked}
                onclick={() => controller?.retry(step.id)}>Retry</button>
            {/if}
          </div>
          {#if step.error}<p class="error">{step.error}</p>{/if}
          {#if step.id === 'codex' && (step.status === 'Waiting for sign-in' || (failed && choices.some((h) => h.id === 'codex' && h.installed)))}
            <p class:hint={failed}>You may need to enable device code sign-in in ChatGPT security settings or ask your workspace admin.</p>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
  {#if login && setup.steps.some((step) => step.id === login?.harness && step.status === 'Waiting for sign-in')}
    {#key login.loginId}
      <HostSetupPrompt {client} {login} name={names[login.harness]} {unencrypted} submitting={!!setup.submitting}
        onSubmit={(id, input) => controller?.submit(id, input)} />
    {/key}
  {/if}
</section>

<style>
  section, ul, li { display: grid; gap: 10px; min-width: 0; }
  section {
    background: var(--bg-elevated);
    border: 1px solid var(--accent);
    border-radius: var(--radius-sm);
    padding: 12px;
    overflow-wrap: anywhere;
  }
  h3, ul, p { margin: 0; }
  h3 { font-size: 14px; flex: 1; }
  p { color: var(--fg-muted); font-size: 12px; }
  .row, label { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
  label { gap: 5px; margin-right: 6px; }
  input { accent-color: var(--accent); }
  ul { padding: 0; list-style: none; }
  li { gap: 4px; padding-top: 8px; border-top: 1px solid var(--border); }
  .status { flex: 1 1 100px; color: var(--fg-muted); }
  .ready { color: var(--ok); font-size: 12px; }
  .error { color: var(--err); }
  .hint { color: var(--warn); font-weight: 600; }
  .primary { color: var(--accent); background: var(--accent-soft); white-space: normal; }
</style>
