import { render } from 'svelte/server';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { createMemoryClient } from './backend';
import * as hostHarnesses from './hostHarnesses';
import type { SetupState } from './hostSetup';
import HostSetup from './HostSetup.svelte';
import SwarmHostHarnesses from './SwarmHostHarnesses.svelte';
import { copySetupCode, openSetupPage, setupPrompt } from './hostSetupUi';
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

describe('setup prompt actions', () => {
  it('requires a current prompt of the right kind for the provider', () => {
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

  it('uses only the client and clipboard and never echoes a failure containing secrets', async () => {
    const client = createMemoryClient();
    const open = vi.spyOn(client, 'openHostHarnessLogin').mockResolvedValueOnce(undefined);
    const writeText = vi.fn().mockResolvedValueOnce(undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    const { url, userCode } = device.prompt!;
    expect(await openSetupPage(client, 'codex', url)).toBe('');
    expect(open).toHaveBeenCalledWith('codex', url);
    expect(await copySetupCode(userCode!)).toContain('copied');
    expect(writeText).toHaveBeenCalledWith(userCode);
    open.mockRejectedValueOnce(new Error(url));
    writeText.mockRejectedValueOnce(new Error(userCode));
    expect(await openSetupPage(client, 'codex', url)).not.toContain(url);
    expect(await copySetupCode(userCode!)).not.toContain(userCode);
  });
});
