import { render } from 'svelte/server';
import { describe, expect, it, vi } from 'vitest';
import { createMemoryClient, normalizeSwarmHostHarnesses, type BackendClient } from './backend';
import HostHarnessAccountRow from './HostHarnessAccountRow.svelte';
import SwarmHostHarnessesPanel from './SwarmHostHarnesses.svelte';
import * as hostHarnesses from './hostHarnesses';
import {
  hostAccountLogin,
  isUnencryptedHost,
  mergeHostLogin,
  watchHostHarnesses,
  type HostHarnessView,
} from './hostHarnesses';
import type { HostHarness, HostHarnessAccount, HostHarnessLogin, SwarmHostHarnessEvent, SwarmHostHarnesses } from './types';

const account: HostHarnessAccount = { id: 'acc-1', label: 'Work', active: true, authStatus: 'auth-needed' };
const ready: HostHarnessAccount = { ...account, authStatus: 'ready', authDetail: 'op@example.com' };
const harness: HostHarness = { id: 'codex', name: 'Codex', installed: true, loginSupported: true, accounts: [account] };
const login: HostHarnessLogin = {
  loginId: 'login-1', harness: 'codex', accountId: 'acc-1', state: 'waiting', seq: 5, acceptsInput: false,
  prompt: { kind: 'device-code', url: 'https://auth.openai.com/codex/device', userCode: 'TOG8-E1N33' },
};

describe('mergeHostLogin', () => {
  it('keeps the newest change of each account', () => {
    const other = { ...login, loginId: 'login-9', accountId: 'acc-2', seq: 1 };
    const list = mergeHostLogin([login], other);
    expect(list).toEqual([login, other]);
    expect(mergeHostLogin(list, { ...login, state: 'starting', seq: 4 })).toBe(list);
    expect(mergeHostLogin(list, { ...login })).toBe(list);
    const next = { ...login, loginId: 'login-2', state: 'starting' as const, seq: 6 };
    expect(mergeHostLogin(list, next)).toEqual([other, next]);
    // A late change of the replaced sign-in does not bring it back.
    expect(mergeHostLogin([other, next], { ...login, state: 'cancelled', seq: 5 })).toEqual([other, next]);
  });
});

describe('a host that is wrong about its sign-ins', () => {
  it('cannot use one sign-in for two accounts', async () => {
    const h = fakeHost({ logins: [login, { ...login, accountId: 'acc-2' }] });
    await h.watch.reload();
    expect(h.view().logins).toEqual([login]);
    h.emit({ hostId: 'h1', login: { ...login, harness: 'grok', seq: 9 } });
    h.watch.received({ ...login, accountId: 'acc-2', seq: 9 });
    expect(h.view().logins).toEqual([login]);
    const moved = [{ ...login, accountId: 'acc-2', seq: 9 }];
    h.logins.mockResolvedValue(moved);
    h.list.mockResolvedValue({ hostId: 'h1', supported: true, harnesses: [harness], logins: moved });
    await h.watch.reload();
    expect(h.view().logins).toEqual([]);
  });

  it('cannot show two rows for one account', () => {
    const view = normalizeSwarmHostHarnesses({
      hostId: 'h1', supported: true, logins: [],
      harnesses: [{ ...harness, accounts: [account, { ...account, label: 'Copy' }, { ...account, id: 'acc-2' }] }, harness],
    });
    expect(view.harnesses).toHaveLength(1);
    expect(view.harnesses[0].accounts.map((a) => a.id)).toEqual(['acc-1', 'acc-2']);
  });
});

describe('isUnencryptedHost', () => {
  it.each([
    ['http://192.168.1.5:48910', true], ['http://studio.local', true],
    ['https://swarm.example.com', false], ['http://127.0.0.1:1', false], ['http://localhost:1', false],
    ['http://[::1]:1', false], ['nonsense', false],
  ])('%s: %s', (url, want) => expect(isUnencryptedHost(url)).toBe(want));
});

function fakeHost(first: Partial<SwarmHostHarnesses> = {}) {
  let handler: (event: SwarmHostHarnessEvent) => void = () => {};
  const off = vi.fn();
  const list = vi.fn<BackendClient['listHostHarnesses']>().mockResolvedValue({
    hostId: 'h1', supported: true, harnesses: [harness], logins: [], ...first,
  });
  const logins = vi.fn<BackendClient['hostHarnessLogins']>().mockResolvedValue([]);
  const install = vi.fn<BackendClient['installHostHarness']>().mockResolvedValue(undefined);
  const client = {
    ...createMemoryClient(), listHostHarnesses: list, hostHarnessLogins: logins, installHostHarness: install,
    onSwarmHostHarness: (h: typeof handler) => { handler = h; return off; },
  };
  let view!: HostHarnessView;
  const watch = watchHostHarnesses(client, 'h1', (next) => (view = next));
  return { watch, list, logins, install, off, emit: (event: SwarmHostHarnessEvent) => handler(event), view: () => view };
}

describe('paired host installs', () => {
  const missing = { ...harness, installed: false, onPath: true, loginSupported: false, accounts: [] };
  const sdk = { ...missing, id: 'claude', name: 'Claude' };
  const active = { ...missing, installing: true };
  const node = 'install Node.js and npm on this host and retry';
  const list = (...harnesses: HostHarness[]): SwarmHostHarnesses => ({
    hostId: 'h1', supported: true, installSupported: true, harnesses, logins: [],
  });

  function panel(snapshot: SwarmHostHarnesses) {
    const initial = vi.spyOn(hostHarnesses, 'emptyHostHarnessView').mockReturnValueOnce({
      ...hostHarnesses.emptyHostHarnessView(), ...snapshot, loaded: true,
    });
    try {
      return render(SwarmHostHarnessesPanel, {
        props: {
          client: createMemoryClient(), connected: true,
          host: { id: 'h1', name: 'Studio', url: 'https://studio', mode: 'lan' },
        },
      }).body.replace(/<!--.*?-->/g, '').replace(/\s+/g, ' ');
    } finally {
      initial.mockRestore();
    }
  }

  it('guides setup, distinguishes PATH from the managed SDK and preserves existing accounts', () => {
    const html = panel(list(missing, sdk));
    expect(html).toContain('Install Codex on Studio');
    expect(html).toContain('Install Claude on Studio');
    expect(html.match(/CLI found on PATH/g)).toHaveLength(1);
    expect(html).toContain('managed SDK');
    expect(html).not.toContain('Add Account');
    const mixed = panel(list(active, { ...sdk, installError: node }));
    expect(mixed).toContain('Installing…');
    expect(mixed).toContain(node);
    expect(mixed).toContain('Retry installing Claude');
    const old = panel({ ...list(harness, sdk), installSupported: undefined });
    expect(old).toContain('Update apex-swarmd on this host');
    expect(old).not.toContain('Install Claude');
    expect(old).toContain('Add Account');
    expect(old).toContain('Sign In');
  });

  it('shows only the fixed permission guidance and disables actions for the affected account', () => {
    const hint = 'check the permissions of this account directory on the host';
    const html = panel(list({ ...harness, accounts: [
      { ...account, authDetail: hint },
      { ...account, id: 'acc-2', label: 'Other', authDetail: hint + ' /private/path' },
    ] }));
    const [work, other] = html.split('data-account="acc-2"');
    expect(work).toContain('For <bdi>Work</bdi>, ' + hint);
    expect(work).toMatch(/<button[^>]*disabled[^>]*>\s*Sign In/);
    expect(work).toMatch(/<button[^>]*disabled[^>]*>Remove/);
    expect(other).not.toContain(hint);
    expect(other).not.toContain('disabled');
    expect(html).not.toContain('/private/path');
  });

  it('refuses unsupported hosts and IDs, absent rows and installed harnesses', async () => {
    const old = fakeHost({ harnesses: [missing] });
    await old.watch.reload();
    await old.watch.install('codex');
    expect(old.install).not.toHaveBeenCalled();
    const h = fakeHost(list(harness, { ...sdk, id: ' claude' }));
    await h.watch.reload();
    for (const id of ['codex', ' claude', 'grok']) await h.watch.install(id);
    expect(h.install).not.toHaveBeenCalled();
  });

  it('starts independently, ignores duplicates and reconciles a lost reply with the list', async () => {
    const h = fakeHost(list(missing, sdk));
    await h.watch.reload();
    let reject!: (err: Error) => void;
    h.install.mockReturnValueOnce(new Promise((_, fail) => (reject = fail)));
    const first = h.watch.install('codex');
    await h.watch.install('codex');
    h.list.mockResolvedValue(list(missing, { ...sdk, installError: node }));
    await h.watch.install('claude');
    expect(h.install.mock.calls).toEqual([['h1', 'codex'], ['h1', 'claude']]);
    expect(h.view().harnesses).toMatchObject([active, { installError: node }]);
    h.list.mockResolvedValue(list(harness, { ...sdk, installError: node }));
    reject(new Error('secret'));
    await first;
    expect(h.view().harnesses[0]).toEqual(harness);
    h.list.mockResolvedValue(list(harness, { ...sdk, installed: true }));
    await h.watch.install('claude');
    expect(h.view().harnesses[1].installed).toBe(true);
    expect(h.view().harnesses[1].installError).toBeUndefined();
  });

  it('hides raw failures, supports retry and confirms delayed install events with a fresh list', async () => {
    const h = fakeHost(list(missing));
    await h.watch.reload();
    h.install.mockRejectedValueOnce(new Error('token=secret /home/private'));
    await h.watch.install('codex');
    expect(h.view().harnesses[0].installError).toBe('could not install harness on this host');
    h.list.mockResolvedValue(list(active));
    await h.watch.install('codex');
    expect(h.view().harnesses).toEqual([active]);
    await h.watch.install('codex');
    expect(h.install).toHaveBeenCalledTimes(2);
    h.list.mockResolvedValue(list(harness));
    h.emit({ hostId: 'h1', harness });
    await vi.waitFor(() => expect(h.view().harnesses).toEqual([harness]));
    h.emit({ hostId: 'h1', harness: active });
    await vi.waitFor(() => expect(h.view().loading).toBe(false));
    expect(h.view().harnesses).toEqual([harness]);
    h.watch.stop();
  });

  it('keeps a row locked when a read started before the install was accepted', async () => {
    const h = fakeHost(list(missing));
    await h.watch.reload();
    let finishOld!: (snapshot: SwarmHostHarnesses) => void;
    h.list.mockReturnValueOnce(new Promise((resolve) => (finishOld = resolve)));
    const stale = h.watch.reload();
    const installing = h.watch.install('codex');
    h.list.mockRejectedValueOnce(new Error('offline'));
    finishOld(list(missing));
    await Promise.all([stale, installing]);
    expect(h.view().error).toBe('offline');
    expect(h.view().harnesses[0].installing).toBe(true);
    h.list.mockResolvedValue(list(harness));
    h.emit({ hostId: 'h1', resync: true });
    await vi.waitFor(() => expect(h.view().harnesses).toEqual([harness]));
    h.watch.stop();
  });

  it('recovers from missed events and failed reads without polling after completion or stop', async () => {
    vi.useFakeTimers();
    const h = fakeHost(list(missing));
    try {
      await h.watch.reload();
      h.list.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(list(active)).mockResolvedValue(list(harness));
      await h.watch.install('codex');
      expect(h.view().error).toBe('offline');
      expect(h.view().harnesses[0].installing).toBe(true);
      await h.watch.install('codex');
      expect(h.install).toHaveBeenCalledOnce();
      await vi.advanceTimersToNextTimerAsync();
      expect(h.view().error).toBe('');
      expect(h.view().harnesses).toEqual([active]);
      await vi.advanceTimersToNextTimerAsync();
      expect(h.view().harnesses).toEqual([harness]);
      expect(vi.getTimerCount()).toBe(0);
      h.list.mockResolvedValue(list(active));
      await h.watch.reload();
      expect(vi.getTimerCount()).toBe(1);
      h.watch.stop();
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it('installs on the in-memory host and unlocks account creation', async () => {
    const client = createMemoryClient();
    const { profile: { id } } = await client.addHost({ name: 'Studio', url: 'https://studio', token: 't' });
    let view!: HostHarnessView;
    const watch = watchHostHarnesses(client, id, (next) => (view = next));
    await watch.reload();
    await watch.install('vibe');
    expect(view.harnesses.find((h) => h.id === 'vibe')).toMatchObject({ installed: true, loginSupported: true });
    const added = await client.addHostHarnessAccount(id, 'vibe', 'Work');
    expect(view.harnesses.find((h) => h.id === 'vibe')?.accounts).toEqual([added]);
    watch.stop();
  });
});

describe('watchHostHarnesses', () => {
  it('recovers a running sign-in on open and after a resync', async () => {
    const h = fakeHost();
    h.logins.mockResolvedValue([login]);
    let slow!: (list: SwarmHostHarnesses) => void;
    h.list.mockReturnValueOnce(new Promise((resolve) => (slow = resolve)));
    await vi.waitFor(() => expect(h.view().loading).toBe(false));
    expect(hostAccountLogin(h.view(), 'codex', 'acc-1')).toBeUndefined();

    h.emit({ hostId: 'h1', resync: true });
    await vi.waitFor(() => expect(hostAccountLogin(h.view(), 'codex', 'acc-1')).toEqual(login)); // before the slow list
    expect(h.view().loading).toBe(true);
    slow({ hostId: 'h1', supported: true, harnesses: [harness], logins: [{ ...login, state: 'starting', seq: 2 }] });
    await vi.waitFor(() => expect(h.view().loading).toBe(false));
    expect(hostAccountLogin(h.view(), 'codex', 'acc-1')).toEqual(login);
  });

  it('drops a sign-in that the host no longer has, but not one that started meanwhile', async () => {
    const h = fakeHost({ logins: [login] });
    h.logins.mockResolvedValueOnce([login]);
    await h.watch.reload();
    expect(h.view().logins).toEqual([login]);
    h.list.mockResolvedValue({ hostId: 'h1', supported: true, harnesses: [harness], logins: [] });
    const reload = h.watch.reload();
    const other = { ...login, loginId: 'login-2', accountId: 'acc-2', seq: 1 };
    h.emit({ hostId: 'h1', login: other });
    await reload;
    expect(h.view().logins).toEqual([other]);

    // The host's list also wins over a change with a higher number that came before it.
    const ended = { ...other, state: 'failed' as const, seq: 0, prompt: undefined };
    h.list.mockResolvedValue({ hostId: 'h1', supported: true, harnesses: [harness], logins: [ended] });
    await h.watch.reload();
    expect(h.view().logins).toEqual([ended]);
  });

  it('does not go back to an answer that a failed read left behind', async () => {
    const h = fakeHost();
    await h.watch.reload();
    let late!: (list: HostHarnessLogin[]) => void;
    h.logins.mockReturnValueOnce(new Promise((resolve) => (late = resolve)));
    h.list.mockRejectedValueOnce(new Error('connection refused'));
    const reload = h.watch.reload();
    await vi.waitFor(() => expect(h.view().error).toBe('connection refused'));
    const ended = { ...login, state: 'failed' as const, seq: 6 };
    h.emit({ hostId: 'h1', login: ended });
    late([login]);
    await reload;
    expect(h.view().logins).toEqual([ended]);
  });

  it('applies events of its host only and reads a list again that a change overtook', async () => {
    const h = fakeHost();
    await h.watch.reload();
    h.emit({ hostId: 'h2', login });
    h.emit({ hostId: 'h2', harness: { ...harness, accounts: [ready] } });
    expect(h.view()).toMatchObject({ loaded: true, logins: [], harnesses: [harness] });
    h.emit({ hostId: 'h1', login });
    expect(h.view().logins).toEqual([login]);

    const calls = h.list.mock.calls.length;
    const reload = h.watch.reload();
    h.emit({ hostId: 'h1', harness: { ...harness, accounts: [ready] } });
    h.list.mockResolvedValue({ hostId: 'h1', supported: true, harnesses: [{ ...harness, accounts: [ready] }], logins: [] });
    await reload;
    expect(h.list.mock.calls.length).toBe(calls + 2);
    expect(h.view().harnesses[0].accounts).toEqual([ready]);
  });

  it('reports an outdated host, a failure and nothing after stop', async () => {
    const old = fakeHost({ supported: false, harnesses: [] });
    old.logins.mockRejectedValue(new Error('the host needs a newer apex-swarmd'));
    await old.watch.reload();
    expect(old.view()).toMatchObject({ loaded: true, supported: false, error: '' });

    const down = fakeHost();
    await down.watch.reload();
    down.list.mockRejectedValueOnce(new Error('connection refused'));
    await down.watch.reload();
    expect(down.view()).toMatchObject({ loaded: true, loading: false, error: 'connection refused', harnesses: [harness] });
    await down.watch.reload();
    expect(down.view().error).toBe('');

    const last = down.view();
    down.watch.stop();
    down.emit({ hostId: 'h1', login });
    expect(down.view()).toBe(last);
    expect(down.off).toHaveBeenCalledOnce();
  });

  it('stops learning sign-in ids from a host that sends too many', async () => {
    const host = fakeHost();
    await host.watch.reload();
    const send = (loginId: string, seq: number, accountId = 'acc-1') =>
      host.emit({ hostId: 'h1', login: { ...login, loginId, accountId, seq } });
    const shown = () => host.view().logins.map((l) => l.loginId);
    send('x'.repeat(201), 1000);
    expect(shown()).not.toContain('x'.repeat(201));
    for (let i = 0; i < 600; i++) send(`many-${i}`, 1001 + i);
    expect(shown()).toEqual([expect.stringMatching(/^many-4\d\d$/)]);
    const last = shown()[0];
    send(last, 5000, 'acc-2'); // still bound to its account
    expect(host.view().logins).toMatchObject([{ loginId: last, accountId: 'acc-1' }]);
    send(last, 5001);
    expect(host.view().logins).toMatchObject([{ loginId: last, seq: 5001 }]);
    host.watch.stop();
  });

  it('signs in an account on the in-memory host', async () => {
    const client = createMemoryClient();
    const { profile: { id } } = await client.addHost({ name: 'Studio', url: 'http://studio:48910', token: 't' });
    let view!: HostHarnessView;
    const watch = watchHostHarnesses(client, id, (next) => (view = next));
    await watch.reload();
    const added = await client.addHostHarnessAccount(id, 'claude', 'Work');
    expect(view.harnesses[0].accounts).toMatchObject([{ id: added.id, active: true, authStatus: 'auth-needed' }]);
    const started = await client.startHostHarnessLogin(id, 'claude', added.id);
    expect(hostAccountLogin(view, 'claude', added.id)).toMatchObject({ state: 'waiting', acceptsInput: true });
    expect(await client.startHostHarnessLogin(id, 'claude', added.id)).toEqual(started);
    await client.submitHostHarnessLogin(id, started.loginId, 'code');
    expect(hostAccountLogin(view, 'claude', added.id)).toMatchObject({ state: 'succeeded', acceptsInput: false });
    expect(view.harnesses[0].accounts[0].authStatus).toBe('ready');
    await expect(client.listHostHarnesses('local')).rejects.toThrow(/settings/i);
    watch.stop();
  });
});

describe('HostHarnessAccountRow', () => {
  const noop = () => {};
  const row = (props: { account?: HostHarnessAccount; login?: HostHarnessLogin; harness?: HostHarness; unencrypted?: boolean }) =>
    render(HostHarnessAccountRow, {
      props: {
        harness, account, hostName: 'Studio', unencrypted: false, busy: false,
        onSignIn: noop, onOpen: noop, onSubmit: noop, onCancel: noop, onActivate: noop, onRemove: noop, ...props,
      },
    }).body.replace(/<!--.*?-->/g, '').replace(/\s+/g, ' ');

  it('tells ready accounts from those that need a sign-in', () => {
    expect(row({})).toContain('Sign in needed');
    expect(row({})).toContain('acc-1'); // two accounts can have the same name
    expect(row({})).toMatch(/> ?Sign In ?</);
    const html = row({ account: ready });
    expect(html).toMatch(/>Ready</);
    expect(html).toContain('op@example.com');
    expect(html).toContain('Sign In Again');
    expect(row({ account: { ...ready, shared: true } })).toContain('shared login');
    expect(row({ account: { ...ready, hasApiKey: true } })).not.toContain('Sign In');
    expect(row({ harness: { ...harness, loginSupported: false } })).not.toMatch(/> ?Sign In ?</);
  });

  it('shows the page and the code of a device sign-in', () => {
    const html = row({ login });
    expect(html).not.toContain('href='); // the desktop shell opens no links; the page is opened by a call
    expect(html).toContain('Open auth.openai.com in Your Browser');
    expect(html).toContain('TOG8-E1N33');
    expect(html).toContain('Copy Code');
    expect(html).toContain('Cancel Sign-In');
    expect(html).not.toContain('<input');
    expect(html).not.toContain('plain HTTP');
    expect(row({ login: { ...login, message: 'Allow device codes first.' } })).toMatch(/class="muted[^>]*>Allow device codes first/);
    expect(row({ login, unencrypted: true })).toContain('plain HTTP');
  });

  it('asks for a code only when the host expects one', () => {
    const paste: HostHarnessLogin = { ...login, acceptsInput: true, prompt: { kind: 'paste-code', url: 'https://claude.com/x' } };
    expect(row({ login: paste })).toMatch(/<input[^>]*type="password"/);
    expect(row({ login: paste })).not.toMatch(/<input[^>]*disabled/);
    const sent = row({ login: { ...paste, state: 'verifying', acceptsInput: false } });
    expect(sent).toMatch(/<input[^>]*disabled/);
    expect(sent).toContain('Checking the login');
  });

  it('does not link to a refused page, and escapes what a host sends', () => {
    const html = row({ login: { ...login, prompt: { kind: 'device-code', url: '' } } });
    expect(html).not.toContain('in Your Browser');
    expect(html).toContain('will not open');
    const failed = row({ login: { ...login, state: 'failed', prompt: undefined, message: '<img src=x onerror=alert(1)>' } });
    expect(failed).not.toContain('<img');
    expect(failed).not.toContain('Cancel Sign-In');
  });
});
