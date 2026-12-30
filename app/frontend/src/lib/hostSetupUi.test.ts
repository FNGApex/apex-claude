import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { compileFunction } from 'node:vm';
import { compile } from 'svelte/compiler';
import { render } from 'svelte/server';
import { ModuleKind, ScriptTarget, transpileModule } from 'typescript';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { createMemoryClient } from './backend';
import * as hostHarnesses from './hostHarnesses';
import type { SetupState } from './hostSetup';
import HostSetup from './HostSetup.svelte';
import SwarmHostHarnesses from './SwarmHostHarnesses.svelte';
import * as promptUi from './hostSetupUi';
import type { HostHarness, HostHarnessLogin } from './types';

vi.mock('./hostSetup', () => ({
  pendingSetupCancellation: (_client: unknown, _id: string, loginId: string) => loginId === 'cancelling',
  setupHarnesses: (view: hostHarnesses.HostHarnessView) =>
    view.harnesses.filter((h) => ['codex', 'claude', 'agy'].includes(h.id)),
  setupReady: (h: HostHarness) => h.installed && h.accounts.some((a) => a.authStatus === 'ready'),
}));

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const device: HostHarnessLogin = {
  loginId: 'one', harness: 'codex', accountId: 'first', state: 'waiting', seq: 2, acceptsInput: false,
  prompt: { kind: 'device-code', url: 'https://auth.openai.com/codex/device', userCode: 'MOCK-1234' },
};
const paste: HostHarnessLogin = {
  ...device, loginId: 'two', harness: 'claude', acceptsInput: true,
  prompt: { kind: 'paste-code', url: 'https://claude.ai/oauth/authorize?state=private' },
};
const clean = (html: string) => html.replace(/<!--.*?-->/g, '').replace(/\s+/g, ' ');

function panel(installSupported: boolean, login?: HostHarnessLogin) {
  const missing = (id: string, name: string): HostHarness =>
    ({ id, name, accounts: [], installed: false, loginSupported: false });
  vi.spyOn(hostHarnesses, 'emptyHostHarnessView').mockReturnValueOnce({
    ...hostHarnesses.emptyHostHarnessView(), loaded: true, installSupported, logins: login ? [login] : [], harnesses: [
      login ? {
        id: 'codex', name: 'Codex', installed: true, loginSupported: true,
        accounts: [{ id: login.accountId, label: 'Default', active: true, authStatus: 'auth-needed' }],
      } : missing('codex', 'Codex'),
      missing('claude', 'Claude Code'), missing('agy', 'Antigravity'),
      missing('grok', 'Grok Build'), missing('vibe', 'Mistral Vibe'),
    ],
  });
  return clean(render(SwarmHostHarnesses, {
    props: {
      client: createMemoryClient(), connected: true,
      host: { id: 'h1', name: 'Studio', url: 'https://studio', mode: 'lan' },
    },
  }).body);
}

function wizard(setup: SetupState, connected = true) {
  return clean(render(HostSetup, {
    props: {
      client: createMemoryClient(), setup, connected, busy: false, signingIn: false, unencrypted: true,
      choices: ['codex', 'claude', 'agy'].map((id) => ({ id, ready: id === 'agy', installed: true })),
    },
  }).body);
}

describe('Setup Host', () => {
  it('preselects missing core harnesses on a fresh host and keeps experimental controls collapsed', () => {
    const html = panel(true);
    expect(html).toContain('Setup Host');
    expect(html.indexOf('Setup Host')).toBeLessThan(html.indexOf('Harnesses &amp; Accounts'));
    expect(html.match(/<input[^>]*checked/g)).toHaveLength(3);
    expect(html).toMatch(/<details[^>]*><summary[^>]*>Experimental \/ Untested Harnesses .*?>2<\/span>/);
    expect(html).not.toMatch(/<details[^>]*open/);
    expect(html.split('<details')[1]).toMatch(/Install Grok Build on Studio.*Install Mistral Vibe on Studio/);
    expect(panel(false)).not.toContain('Setup Host');
  });

  it('keeps a pending cancellation out of the manual account row when reopened', () => {
    expect(panel(true, device)).toContain('MOCK-1234');
    const pending = panel(true, { ...device, loginId: 'cancelling' });
    expect(pending).not.toMatch(/MOCK-1234|auth\.openai\.com|Cancel Sign-In/);
    expect(pending).toMatch(/<button[^>]*disabled[^>]*>\s*Sign In</);
  });

  it('marks ready harnesses, shows per-step errors and allows retry after the run', () => {
    const html = wizard({ running: false, steps: [
      { id: 'codex', status: 'Failed', error: 'Sign-in failed.' }, { id: 'claude', status: 'Skipped' },
    ] });
    expect(html.match(/<input[^>]*checked/g)).toHaveLength(2);
    expect(html).toMatch(/<input[^>]*disabled[^>]*> Antigravity .*?>Ready</);
    expect(html).toContain('Sign-in failed.');
    expect(html).toMatch(/hint[^>]*>You may need to enable device code/);
    expect(html.match(/aria-label="Retry /g)).toHaveLength(2);
    expect(html).toContain('Install &amp; Sign In Selected');
  });

  it('shows the current device code and HTTP warning only during a matching active step', () => {
    const state: SetupState = {
      running: true, steps: [{ id: 'codex', status: 'Waiting for sign-in' }], login: device,
    };
    const html = wizard(state);
    for (const text of ['Cancel Setup', 'Skip Codex', 'plain HTTP', 'MOCK-1234', 'Copy Code',
      'Open &amp; Sign In', 'ChatGPT security settings', 'can finish after']) expect(html).toContain(text);
    expect(html).not.toMatch(/href=|https:|type="password"/);
    expect(wizard(state, false)).not.toContain('MOCK-1234');
    expect(wizard({ ...state, running: false })).not.toContain('MOCK-1234');
    expect(wizard({ ...state, steps: [{ id: 'codex', status: 'Ready' }] })).not.toContain('MOCK-1234');
  });

  it('hides the URL and drops the paste field during submission or verification', () => {
    const state: SetupState = {
      running: true, steps: [{ id: 'claude', status: 'Waiting for sign-in' }], login: paste,
    };
    const html = wizard(state);
    expect(html).toContain('type="password"');
    expect(html).toContain('Submit Code');
    expect(html).not.toMatch(/https:|private|Copy Code/);
    expect(wizard({ ...state, submitting: true })).not.toContain('type="password"');
    expect(wizard({ ...state, login: { ...paste, state: 'verifying' } })).not.toContain('Submit Code');
  });
});

// SSR skips $effect. Compile just the client script for Node and expose the button
// handler and status to the test in place of the DOM.
function mountPromptScript(client: ReturnType<typeof createMemoryClient>) {
  const source = readFileSync(new URL('./HostSetupPrompt.svelte', import.meta.url), 'utf8');
  const script = source.split('</script>')[0] + `
    export { copy };
    export function feedback() { return copied; }
  </script>`;
  const { js } = compile(script, { generate: 'client', discloseVersion: false });
  const { outputText } = transpileModule(js.code, {
    compilerOptions: { module: ModuleKind.CommonJS, target: ScriptTarget.ES2022 },
  });
  const load = createRequire(import.meta.url);
  const runtime = load('svelte/internal/client');
  const component = compileFunction(outputText + '\nreturn exports.default;', ['require', 'exports'])(
    (id: string) => id === './hostSetupUi' ? promptUi : load(id), {},
  );
  const props = runtime.proxy({ client, login: { ...device, state: 'starting', prompt: undefined } });
  let prompt!: { copy(): Promise<void>; feedback(): string };
  const destroy = runtime.effect_root(() => { prompt = component(null, props); });
  runtime.flush();
  return {
    ...prompt, destroy,
    update(login: HostHarnessLogin) {
      props.login = login;
      runtime.flush();
    },
  };
}

describe('setup prompt actions', () => {
  it('opens the provider on arrival and only accesses the clipboard for Copy Code', async () => {
    const client = createMemoryClient();
    const open = vi.spyOn(client, 'openHostHarnessLogin').mockResolvedValue(undefined);
    const writeText = vi.fn().mockResolvedValueOnce(undefined);
    const clipboard = vi.fn(() => ({ writeText }));
    vi.stubGlobal('navigator', { get clipboard() { return clipboard(); } });
    const prompt = mountPromptScript(client);
    try {
      expect(open).not.toHaveBeenCalled();
      prompt.update(device);
      expect(open).toHaveBeenCalledWith('codex', device.prompt!.url);
      prompt.update({ ...device, seq: 3, prompt: { ...device.prompt!, userCode: 'MOCK-5678' } });
      await Promise.resolve();
      expect(writeText).not.toHaveBeenCalled();
      expect(clipboard).not.toHaveBeenCalled();
      expect(open).toHaveBeenCalledTimes(1);

      await prompt.copy();
      expect(writeText).toHaveBeenCalledExactlyOnceWith('MOCK-5678');
      expect(prompt.feedback()).toBe('Code copied.');
      prompt.update({ ...device, seq: 4 });
      expect(prompt.feedback()).toBe('');
      expect(writeText).toHaveBeenCalledTimes(1);

      writeText.mockRejectedValueOnce(new Error(device.prompt!.userCode));
      await prompt.copy();
      expect(prompt.feedback()).toBe('Could not copy the code. Select and copy it manually.');
    } finally {
      prompt.destroy();
    }
  });

  it('requires a current prompt of the right kind for the provider', () => {
    const { setupPrompt } = promptUi;
    for (const login of [device, paste, {
      ...paste, harness: 'agy', prompt: { kind: 'paste-code' as const, url: 'https://accounts.google.com/o/oauth2/v2/auth' },
    }]) expect(setupPrompt(login)).toEqual(login.prompt);
    expect(setupPrompt({ ...device, state: 'succeeded' })).toBeUndefined();
    expect(setupPrompt({ ...device, expiresAt: '2020-01-01T00:00:00Z' })).toBeUndefined();
    expect(setupPrompt({ ...device, expiresAt: 'invalid' })).toBeUndefined();
    expect(setupPrompt({ ...device, harness: 'grok' })).toBeUndefined();
    expect(setupPrompt({ ...paste, acceptsInput: false })).toBeUndefined();
    expect(setupPrompt({ ...paste, prompt: device.prompt })).toBeUndefined();
    expect(setupPrompt({ ...device, prompt: { ...device.prompt!, userCode: 'invalid code' } })).toBeUndefined();
    for (const url of ['', 'http://claude.ai/oauth/authorize', 'https://claude.ai.evil.example/oauth/authorize']) {
      expect(setupPrompt({ ...paste, prompt: { kind: 'paste-code', url } })).toBeUndefined();
    }
  });

  it('opens through the client and never echoes a failure containing the URL', async () => {
    const client = createMemoryClient();
    const open = vi.spyOn(client, 'openHostHarnessLogin').mockResolvedValueOnce(undefined);
    const { url } = device.prompt!;
    expect(await promptUi.openSetupPage(client, 'codex', url)).toBe('');
    expect(open).toHaveBeenCalledWith('codex', url);
    open.mockRejectedValueOnce(new Error(url));
    expect(await promptUi.openSetupPage(client, 'codex', url)).not.toContain(url);
  });
});
