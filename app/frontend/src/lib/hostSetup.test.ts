import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createMemoryClient, type BackendClient } from './backend';
import { emptyHostHarnessView, watchHostHarnesses } from './hostHarnesses';
import { createHostSetup, pendingSetupCancellation, setupHarnesses, setupReady, type SetupState } from './hostSetup';
import type { HostHarness, HostHarnessAccount, HostHarnessLogin, SwarmHostHarnessEvent, SwarmHostStatus } from './types';

const account: HostHarnessAccount = { id: 'work', label: 'Work', active: true, authStatus: 'auth-needed' };
const ready: HostHarnessAccount = { ...account, authStatus: 'ready', shared: true };
const row = (id: string, changes: Partial<HostHarness> = {}): HostHarness => ({
  id, name: id, installed: true, loginSupported: true, accounts: [account], ...changes,
});
const missing = (id: string) => row(id, { installed: false, loginSupported: false, accounts: [] });
const tick = () => vi.advanceTimersByTimeAsync(0);

function waiting(harness: string, accountId: string, seq: number): HostHarnessLogin {
  const url = 'https://example.invalid/private';
  const paste = harness !== 'codex';
  return {
    harness, loginId: 'login-' + seq, accountId, seq, state: 'waiting', acceptsInput: paste,
    prompt: paste ? { kind: 'paste-code', url } : { kind: 'device-code', url, userCode: 'MOCK-123' },
  };
}

function ended(login: HostHarnessLogin, state: 'succeeded' | 'failed' | 'cancelled'): HostHarnessLogin {
  return { ...login, state, prompt: undefined, acceptsInput: false, seq: login.seq + 1 };
}

async function fixture(...harnesses: HostHarness[]) {
  let seq = 0;
  let online = true;
  let view = emptyHostHarnessView();
  let emit!: (event: SwarmHostHarnessEvent) => void;
  let setup!: ReturnType<typeof createHostSetup>;
  const host = { hostId: 'h1', harnesses, logins: [] as HostHarnessLogin[], supported: true, installSupported: true };
  const list = vi.fn(async () => structuredClone(host));
  const install = vi.fn<BackendClient['installHostHarness']>(async (_host, id) => {
    replace(id, { installing: true });
  });
  const add = vi.fn<BackendClient['addHostHarnessAccount']>(async (_host, id, label) => {
    const added = { ...account, label, id: 'new-' + id };
    replace(id, { accounts: [added] });
    return added;
  });
  function replace(id: string, changes: Partial<HostHarness>) {
    host.harnesses = host.harnesses.map((h) => h.id === id ? { ...h, ...changes } : h);
  }
  function record(login: HostHarnessLogin) {
    host.logins = [...host.logins.filter((l) => l.harness !== login.harness), login];
    return login;
  }
  const start = vi.fn<BackendClient['startHostHarnessLogin']>(async (_host, id, accountId) =>
    record(waiting(id, accountId, seq += 10)));
  const submit = vi.fn<BackendClient['submitHostHarnessLogin']>(async (_host, id) =>
    record(ended(host.logins.find((l) => l.loginId === id)!, 'succeeded')));
  const cancel = vi.fn<BackendClient['cancelHostHarnessLogin']>(async (_host, id) =>
    record(ended(host.logins.find((l) => l.loginId === id)!, 'cancelled')));
  let hostsChanged!: (hosts: SwarmHostStatus[]) => void;
  const off = vi.fn();
  const client = {
    ...createMemoryClient(), listHostHarnesses: list, hostHarnessLogins: async () => structuredClone(host.logins),
    installHostHarness: install, addHostHarnessAccount: add, startNewHostHarnessLogin: start,
    submitHostHarnessLogin: submit, cancelHostHarnessLogin: cancel,
    onSwarmHostsChanged: (handler: (hosts: SwarmHostStatus[]) => void) => { hostsChanged = handler; return off; },
    onSwarmHostHarness: (handler: typeof emit) => { emit = handler; return () => {}; },
  };
  const watch = watchHostHarnesses(client, host.hostId, (next) => {
    view = next;
    setup?.update(next, online);
  });
  let state: SetupState = { running: false, steps: [] };
  const change = vi.fn((next: SetupState) => { state = next; });
  setup = createHostSetup(client, host.hostId, watch, change);
  await watch.reload();
  return {
    setup, watch, client, host, emit, record, replace, list, install, add, start, submit, cancel, change,
    view: () => view, state: () => state, status: () => state.steps.map((s) => s.status),
    off, connection(connected: boolean) {
      hostsChanged([{ profile: { id: 'h1', name: 'Host', mode: 'lan', url: '' }, connected, swarmCount: 0 }]);
    },
    connect(value: boolean) { online = value; setup.update(view, online); },
    finish(result: 'succeeded' | 'failed') { emit({ hostId: host.hostId, login: record(ended(state.login!, result)) }); },
  };
}

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.useRealTimers(); });

describe('host setup', () => {
  it('orders only selected core harnesses, skips ready accounts and guards local, offline and outdated hosts', async () => {
    const f = await fixture(row('grok'), row('agy'), missing('claude'), row('vibe'), row('codex', { accounts: [account, ready] }));
    expect(setupHarnesses(f.view()).map((h) => h.id)).toEqual(['codex', 'claude', 'agy']);
    expect(setupReady({ ...missing('agy'), accounts: [ready] })).toBe(false);
    for (const id of ['', 'local']) {
      const setup = createHostSetup(f.client, id, f.watch, f.change);
      setup.update(f.view(), true);
      setup.start(['agy']);
    }
    f.connect(false);
    f.setup.start(['agy']);
    f.setup.update({ ...f.view(), supported: false }, true);
    f.setup.start(['agy']);
    f.connect(true);
    f.host.installSupported = false;
    f.setup.start(['claude', 'codex', 'codex', 'grok', 'vibe', 'other']);
    await tick();
    expect(f.status()).toEqual(['Ready', 'Failed']);
    expect(f.install).not.toHaveBeenCalled();
    expect(f.start).not.toHaveBeenCalled();
    expect(f.add).not.toHaveBeenCalled();
  });

  it('waits for confirmed installs, continues after failure and creates Defaults before signing in', async () => {
    const f = await fixture(missing('agy'), missing('claude'), missing('codex'));
    f.setup.start(['agy', 'claude', 'codex']);
    f.setup.start(['codex']);
    await tick();
    expect(f.install.mock.calls).toEqual([['h1', 'codex'], ['h1', 'claude'], ['h1', 'agy']]);
    expect(f.status()).toEqual(['Installing', 'Installing', 'Installing']);
    expect(f.add).not.toHaveBeenCalled();
    f.replace('codex', { installing: false, installError: 'MOCK-123 https://example.invalid/private' });
    f.replace('claude', row('claude', { accounts: [], installing: false }));
    await vi.advanceTimersByTimeAsync(2000);
    expect(f.status()).toEqual(['Failed', 'Pending', 'Installing']);
    expect(f.add).not.toHaveBeenCalled();
    f.replace('agy', row('agy', { accounts: [], installing: false }));
    f.emit({ hostId: 'h1', resync: true });
    await tick();
    expect(f.add.mock.calls).toEqual([['h1', 'claude', 'Default'], ['h1', 'agy', 'Default']]);
    expect(f.start.mock.calls).toEqual([['h1', 'claude', 'new-claude']]);
    expect(f.add.mock.invocationCallOrder[1]).toBeLessThan(f.start.mock.invocationCallOrder[0]);
    f.finish('failed');
    await tick();
    expect(f.start).toHaveBeenLastCalledWith('h1', 'agy', 'new-agy');
    f.finish('succeeded');
    await tick();
    expect(f.status()).toEqual(['Failed', 'Failed', 'Ready']);
    expect(JSON.stringify(f.state())).not.toMatch(/MOCK-123|https/);
  });

  it('never signs in API keys, permission failures, unsupported harnesses or an existing manual login', async () => {
    const f = await fixture(row('codex', { accounts: [
      { ...account, hasApiKey: true },
      { ...account, id: 'denied', authDetail: 'check the permissions of this account directory on the host' },
    ] }), row('claude', { loginSupported: false }), row('agy'));
    f.record(waiting('agy', account.id, 1)); // event missed
    f.setup.start(['codex', 'claude', 'agy']);
    await tick();
    f.setup.cancel();
    expect(f.status()).toEqual(['Failed', 'Failed', 'Failed']);
    expect(f.state().steps[2].error).toBe('a sign-in is already running for this account');
    expect(f.add).not.toHaveBeenCalled();
    expect(f.start).not.toHaveBeenCalled();
    expect(f.cancel).not.toHaveBeenCalled();
  });

  it('prefers eligible active accounts, polls for lost device completion and accepts paste only for the current login', async () => {
    const f = await fixture(row('codex', { accounts: [{ ...account, id: 'other', active: false }, account] }), row('claude'));
    f.setup.start(['claude', 'codex']);
    await tick();
    expect(f.start.mock.calls).toEqual([['h1', 'codex', account.id]]);
    const device = f.state().login!;
    expect(device.prompt?.kind).toBe('device-code');
    void f.setup.submit(device.loginId, 'ignored');
    f.record(ended(device, 'succeeded'));
    await vi.advanceTimersByTimeAsync(3000);
    expect(f.status()).toEqual(['Ready', 'Waiting for sign-in']);
    const paste = f.state().login!;
    expect(paste.prompt?.kind).toBe('paste-code');
    void f.setup.submit(device.loginId, 'ignored');
    f.submit.mockRejectedValueOnce(new Error('secret https://example.invalid/private'));
    void f.setup.submit(paste.loginId, 'secret');
    void f.setup.submit(paste.loginId, 'duplicate');
    await tick();
    expect(f.submit).toHaveBeenCalledOnce();
    expect(f.state().error).toBeTruthy();
    expect(f.state().error).not.toMatch(/secret|https/);
    void f.setup.submit(paste.loginId, ' secret ');
    await tick();
    expect(f.submit).toHaveBeenLastCalledWith('h1', paste.loginId, 'secret');
    expect(f.status()).toEqual(['Ready', 'Ready']);
    expect(f.state().running).toBe(false);
    expect(f.state().login).toBeUndefined();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('skips an install and an active sign-in, then retries just the selected step', async () => {
    const f = await fixture(missing('codex'), row('claude'), row('agy'));
    f.setup.start(['codex', 'claude', 'agy']);
    await tick();
    f.setup.skip('codex');
    await tick();
    const first = f.state().login!;
    f.setup.skip('claude');
    await tick();
    expect(f.cancel.mock.calls).toEqual([['h1', first.loginId]]);
    expect(f.status()).toEqual(['Skipped', 'Skipped', 'Waiting for sign-in']);
    f.finish('failed');
    await tick();
    f.setup.retry('agy');
    await tick();
    expect(f.start).toHaveBeenCalledTimes(3);
    f.finish('succeeded');
    await tick();
    expect(f.status()).toEqual(['Skipped', 'Skipped', 'Ready']);
    expect(f.add).not.toHaveBeenCalled();
    f.watch.stop();
  });

  it.each(['cancel', 'stop', 'disconnect'])('cancels a start reply after %s without showing its prompt', async (action) => {
    const f = await fixture(row('codex'), row('agy'));
    let reply!: (l: HostHarnessLogin) => void;
    f.start.mockReturnValueOnce(new Promise((resolve) => { reply = resolve; }));
    f.setup.start(['codex', 'agy']);
    await tick();
    expect(f.start).toHaveBeenCalledOnce();
    if (action === 'disconnect') f.connect(false);
    else f.setup[action as 'cancel' | 'stop']();
    const count = f.change.mock.calls.length;
    reply(f.record(waiting('codex', account.id, 42)));
    await tick();
    expect(f.cancel.mock.calls).toEqual([['h1', 'login-42']]);
    expect(f.start).toHaveBeenCalledOnce();
    expect(f.change.mock.calls.every(([s]) => !s.login)).toBe(true);
    if (action === 'stop') expect(f.change).toHaveBeenCalledTimes(count);
    else expect(f.state().running).toBe(false);
  });

  it('cancels during submit and ignores a stale successful answer', async () => {
    const f = await fixture(row('claude'), row('agy'));
    f.setup.start(['claude', 'agy']);
    await tick();
    const login = f.state().login!;
    let reply!: (l: HostHarnessLogin) => void;
    f.submit.mockReturnValueOnce(new Promise((resolve) => { reply = resolve; }));
    void f.setup.submit(login.loginId, 'secret');
    f.setup.cancel();
    await tick();
    reply(ended(login, 'succeeded'));
    await tick();
    expect(f.cancel.mock.calls).toEqual([['h1', login.loginId]]);
    expect(f.status()).toEqual(['Skipped', 'Skipped']);
    expect(f.view().logins[0].state).toBe('cancelled');
    expect(f.start).toHaveBeenCalledOnce();
    expect(f.state().login).toBeUndefined();
  });

  it('warns and retries a failed cancellation while continuing to the next harness', async () => {
    const f = await fixture(row('codex'), row('agy'));
    f.cancel.mockRejectedValueOnce(new Error('MOCK-123 https://example.invalid/private'));
    f.setup.start(['codex', 'agy']);
    await tick();
    f.setup.skip('codex');
    await tick();
    expect(f.status()).toEqual(['Skipped', 'Waiting for sign-in']);
    expect(f.state().error).toMatch(/cancellation.*15 minutes/);
    expect(f.state().error).not.toMatch(/MOCK-123|https/);
    f.finish('succeeded');
    await tick();
    expect(f.status()).toEqual(['Skipped', 'Ready']);
    await vi.advanceTimersByTimeAsync(15_000);
    expect(f.cancel.mock.calls).toEqual([['h1', 'login-10'], ['h1', 'login-10']]);
    expect(f.state().error).toBeUndefined();
    expect(f.off).toHaveBeenCalledOnce();
  });

  it.each(['active', 'expired', 'missing', 'foreign'])('rechecks a disconnected login after modal teardown (%s)', async (kind) => {
    const f = await fixture(row('codex'), row('agy'));
    f.setup.start(['codex', 'agy']);
    await tick();
    const login = f.state().login!;
    f.cancel.mockRejectedValueOnce(new Error('offline'));
    f.connect(false);
    await tick();
    expect(f.state().error).toMatch(/may still be active/);
    expect(f.state().login).toBeUndefined();
    expect(f.state().running).toBe(false);
    expect(pendingSetupCancellation(f.client, 'h1', login.loginId)).toBe(true);
    expect(pendingSetupCancellation(f.client, 'h2', login.loginId)).toBe(false);
    f.setup.stop();
    f.watch.stop();
    if (kind === 'expired') f.record({ ...ended(login, 'failed'), state: 'timed-out' });
    if (kind === 'missing') f.record({ ...login, loginId: 'manual' });
    if (kind === 'foreign') f.record({ ...login, accountId: 'other' });
    const changed = vi.fn();
    const reopened = createHostSetup(f.client, 'h1', f.watch, changed);
    reopened.update(emptyHostHarnessView(), false);
    expect(changed).toHaveBeenLastCalledWith(expect.objectContaining({ error: expect.stringContaining('15 minutes') }));
    f.connection(true);
    await tick();
    expect(f.cancel).toHaveBeenCalledTimes(kind === 'active' ? 2 : 1);
    expect(f.cancel).toHaveBeenLastCalledWith('h1', login.loginId);
    expect(f.start).toHaveBeenCalledOnce();
    expect(pendingSetupCancellation(f.client, 'h1')).toBe(false);
    expect(f.off).toHaveBeenCalledOnce();
    expect(vi.getTimerCount()).toBe(0);
    reopened.stop();
  });

  it.each(['missing', 'expired'])('retires the prompt before releasing suppression if refresh fails (%s)', async (kind) => {
    const f = await fixture(row('codex'));
    f.setup.start(['codex']);
    await tick();
    const login = f.state().login!;
    f.cancel.mockRejectedValue(new Error('offline'));
    f.setup.cancel();
    await tick();
    const reads = vi.spyOn(f.client, 'hostHarnessLogins').mockRejectedValue(new Error('offline'));
    if (kind === 'missing') reads.mockResolvedValueOnce([]);
    f.list.mockRejectedValue(new Error('offline'));
    const exposed: boolean[] = [];
    f.change.mockImplementation(() => {
      if (!pendingSetupCancellation(f.client, 'h1')) exposed.push(f.view().logins.some((l) => !!l.prompt));
    });
    await vi.advanceTimersByTimeAsync(kind === 'missing' ? 15_000 : 15 * 60_000);
    expect(pendingSetupCancellation(f.client, 'h1')).toBe(false);
    expect(exposed).toContain(false);
    expect(exposed).not.toContain(true);
    expect(f.view().logins).toEqual([]);
    reads.mockResolvedValue([login]);
    f.list.mockResolvedValue(f.host);
    await f.watch.reload();
    f.emit({ hostId: 'h1', login: { ...login, seq: 99 } });
    expect(f.view().logins).toEqual([]);
    f.emit({ hostId: 'h1', login: waiting('codex', account.id, 100) });
    expect(f.view().logins[0].loginId).toBe('login-100');
    f.watch.stop();
  });

  it('discards buffered prompts and late snapshots after a confirmed cancellation', async () => {
    const f = await fixture(row('codex'));
    f.setup.start(['codex']);
    await tick();
    const login = f.state().login!;
    const stale = structuredClone(f.host);
    let resolve!: (list: typeof stale) => void;
    f.list.mockReturnValueOnce(new Promise((done) => { resolve = done; }));
    const reload = f.watch.reload();
    await tick();
    f.emit({ hostId: 'h1', login: { ...login, seq: 101 } });
    f.setup.cancel();
    await tick();
    expect(f.view().logins[0]).toMatchObject({ state: 'cancelled', prompt: undefined });
    resolve(stale);
    await reload;
    f.emit({ hostId: 'h1', login });
    expect(f.view().logins[0]).toMatchObject({ state: 'cancelled', prompt: undefined });
  });

  it('cancels on close, releasing disconnected retry state after 15 minutes', async () => {
    const f = await fixture(row('codex'));
    f.setup.start(['codex']);
    await tick();
    f.cancel.mockRejectedValue(new Error('offline'));
    f.setup.stop();
    f.watch.stop();
    f.connection(false);
    await tick();
    expect(f.cancel).toHaveBeenCalledOnce();
    expect(pendingSetupCancellation(f.client, 'h1')).toBe(true);
    await vi.advanceTimersByTimeAsync(15 * 60_000);
    expect(f.off).toHaveBeenCalledOnce();
    expect(pendingSetupCancellation(f.client, 'h1')).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it.each(['a sign-in is already running for this account', 'MOCK-123 https://example.invalid/private'])(
    'does not adopt an event after a conflict or lost start reply (%#)', async (message) => {
      const f = await fixture(row('codex'), row('claude'));
      f.start.mockImplementationOnce(async () => {
        f.emit({ hostId: 'h1', login: f.record(waiting('codex', 'work', 2)) });
        throw new Error(message);
      });
      f.setup.start(['codex', 'claude']);
      await tick();
      expect(f.status()).toEqual(['Failed', 'Waiting for sign-in']);
      expect(f.state().steps[0].error).toMatch(message.startsWith('a ') ? /already running/ : /15 minutes/);
      expect(f.state().steps[0].error).not.toMatch(/https|MOCK-123/);
      f.finish('succeeded');
      await tick();
      expect(f.cancel).not.toHaveBeenCalled();
      expect(f.change.mock.calls.some(([s]) => s.login?.harness === 'codex')).toBe(false);
    });

  it.each(['before', 'after'])('warns offline when reopened %s a lost start reply following close', async (when) => {
    const f = await fixture(row('codex'));
    let reject!: () => void;
    f.start.mockReturnValueOnce(new Promise((_resolve, fail) => { reject = fail; }));
    f.setup.start(['codex']);
    await tick();
    f.setup.stop();
    f.watch.stop();
    if (when === 'after') {
      reject();
      await tick();
    }
    const changed = vi.fn();
    const reopened = createHostSetup(f.client, 'h1', f.watch, changed);
    reopened.update(emptyHostHarnessView(), false);
    if (when === 'before') {
      reject();
      await tick();
    }
    expect(changed).toHaveBeenLastCalledWith(expect.objectContaining({ error: expect.stringMatching(/may be active.*15 minutes/) }));
    for (const [client, id] of [[f.client, 'h2'], [createMemoryClient(), 'h1']] as const) {
      const other = vi.fn();
      const setup = createHostSetup(client, id, f.watch, other);
      setup.update(f.view(), true);
      expect(other).toHaveBeenLastCalledWith(expect.objectContaining({ error: undefined }));
      setup.stop();
    }
    await vi.advanceTimersByTimeAsync(15 * 60_000);
    expect(changed).toHaveBeenLastCalledWith(expect.objectContaining({ error: undefined }));
    expect(f.cancel).not.toHaveBeenCalled();
    reopened.stop();
  });

  it('bounds repeated unknown starts to one warning timer from the last lost reply', async () => {
    const f = await fixture(row('codex'));
    f.start.mockRejectedValue(new Error('lost'));
    f.setup.start(['codex']);
    await tick();
    await vi.advanceTimersByTimeAsync(60_000);
    f.setup.retry('codex');
    await tick();
    expect(vi.getTimerCount()).toBe(1);
    await vi.advanceTimersByTimeAsync(14 * 60_000);
    expect(f.state().steps[0].error).toMatch(/15 minutes/);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(JSON.stringify(f.state())).not.toMatch(/15 minutes/);
    expect(f.cancel).not.toHaveBeenCalled();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('keeps the lost start warning through a late skip and the next submit', async () => {
    const f = await fixture(row('codex'), row('agy'));
    let reject!: () => void;
    f.start.mockReturnValueOnce(new Promise((_resolve, fail) => { reject = fail; }));
    f.setup.start(['codex', 'agy']);
    await tick();
    f.setup.skip('codex');
    f.emit({ hostId: 'h1', login: f.record(waiting('codex', account.id, 1)) });
    reject();
    await tick();
    expect(f.state().error).toMatch(/may be active.*15 minutes/);
    await f.setup.submit(f.state().login!.loginId, 'mock');
    await tick();
    expect(f.status()).toEqual(['Skipped', 'Ready']);
    expect(f.state().error).toMatch(/may be active.*15 minutes/);
    await vi.advanceTimersByTimeAsync(15 * 60_000);
    expect(f.state().error).toBeUndefined();
    expect(f.cancel).not.toHaveBeenCalled();
  });

  it('does not regress from an event to a late start reply or take over a replacement login', async () => {
    const f = await fixture(row('claude'));
    const first = waiting('claude', 'work', 3);
    f.start.mockImplementationOnce(async () => {
      f.emit({ hostId: 'h1', login: f.record(first) });
      return { ...first, state: 'starting', seq: 1, prompt: undefined };
    });
    f.setup.start(['claude']);
    await tick();
    expect(f.state().login).toEqual(first);
    f.emit({ hostId: 'h1', login: f.record(waiting('claude', 'work', 4)) });
    void f.setup.submit(first.loginId, 'ignored');
    await tick();
    expect(f.status()).toEqual(['Failed']);
    expect(f.submit).not.toHaveBeenCalled();
    expect(f.cancel).not.toHaveBeenCalled();
  });

  it('does not submit after the active account gains an API key', async () => {
    const f = await fixture(row('claude'));
    f.setup.start(['claude']);
    await tick();
    const login = f.state().login!;
    f.emit({ hostId: 'h1', harness: row('claude', { accounts: [{ ...account, hasApiKey: true }] }) });
    void f.setup.submit(login.loginId, 'ignored');
    await tick();
    expect(f.submit).not.toHaveBeenCalled();
    expect(f.cancel.mock.calls).toEqual([['h1', login.loginId]]);
    expect(f.status()).toEqual(['Failed']);
  });

  it('respects the watcher binding even after another account’s login has left the list', async () => {
    const f = await fixture(row('claude'));
    f.emit({ hostId: 'h1', login: waiting('claude', 'other', 10) });
    await f.watch.reload();
    f.setup.start(['claude']);
    await tick();
    expect(f.start).toHaveBeenCalledOnce();
    expect(f.status()).toEqual(['Failed']);
    expect(f.state().login).toBeUndefined();
    expect(f.cancel).not.toHaveBeenCalled();
  });

  it.each(['skip', 'cancel', 'close'])('rejects a historically rebound ID on a successful start after %s', async (action) => {
    const f = await fixture(row('codex'));
    f.emit({ hostId: 'h1', login: waiting('codex', 'other', 10) });
    await f.watch.reload();
    expect(f.view().logins).toEqual([]);
    let reply!: (login: HostHarnessLogin) => void;
    f.start.mockReturnValueOnce(new Promise((resolve) => { reply = resolve; }));
    f.setup.start(['codex']);
    await tick();
    if (action === 'skip') f.setup.skip('codex');
    else if (action === 'cancel') f.setup.cancel();
    else {
      f.setup.stop();
      f.watch.stop();
    }
    reply(waiting('codex', account.id, 10));
    await tick();
    expect(f.cancel).not.toHaveBeenCalled();
    expect(f.change.mock.calls.every(([s]) => !s.login)).toBe(true);
    expect(pendingSetupCancellation(f.client, 'h1')).toBe(false);
  });

  it('rechecks when the host reconnects before cancellation returns', async () => {
    const f = await fixture(row('codex'), row('agy'));
    f.setup.start(['codex', 'agy']);
    await tick();
    let reject!: () => void;
    f.cancel.mockReturnValueOnce(new Promise((_resolve, fail) => { reject = fail; }));
    f.connect(false);
    f.connection(true);
    f.connect(true);
    reject();
    await tick();
    expect(f.cancel.mock.calls).toEqual([['h1', 'login-10'], ['h1', 'login-10']]);
    expect(f.off).toHaveBeenCalledOnce();
    expect(f.start).toHaveBeenCalledOnce();
    expect(f.state().running).toBe(false);
  });

  it('skips a pending start, cancels only its late login and signs in the next harness', async () => {
    const f = await fixture(row('codex'), row('agy'));
    let reply!: (l: HostHarnessLogin) => void;
    f.start.mockReturnValueOnce(new Promise((resolve) => { reply = resolve; }));
    f.setup.start(['codex', 'agy']);
    await tick();
    f.setup.skip('codex');
    reply(f.record(waiting('codex', account.id, 2)));
    await tick();
    expect(f.cancel.mock.calls).toEqual([['h1', 'login-2']]);
    expect(f.state().login?.harness).toBe('agy');
    f.finish('succeeded');
    await tick();
    expect(f.status()).toEqual(['Skipped', 'Ready']);
  });
});
