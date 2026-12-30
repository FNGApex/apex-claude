import type { BackendClient } from './backend';
import { hostLoginRunning } from './hostHarnesses';
import type { HostHarnessLogin } from './types';

interface Pending {
  hostId: string;
  harness: string;
  accountId: string;
  loginId: string;
  unconfirmed: boolean;
}

const loginLifetime = 15 * 60_000;
type Listener = (hostId: string, retiring?: Pending, final?: HostHarnessLogin) => void;
const pending = new WeakMap<BackendClient, Set<Pending>>();
const listeners = new WeakMap<BackendClient, Set<Listener>>();
const unknownStarts = new WeakMap<BackendClient, Map<string, ReturnType<typeof setTimeout>>>();

function notify(client: BackendClient, hostId: string) {
  listeners.get(client)?.forEach((listener) => listener(hostId));
}

export function hasUnknownStart(client: BackendClient, hostId: string) {
  return unknownStarts.get(client)?.has(hostId) ?? false;
}

// A lost reply gives us no ID to check or cancel. Keep one warning timer per host.
export function warnUnknownStart(client: BackendClient, hostId: string) {
  const hosts = unknownStarts.get(client) ?? new Map<string, ReturnType<typeof setTimeout>>();
  unknownStarts.set(client, hosts);
  clearTimeout(hosts.get(hostId));
  hosts.set(hostId, setTimeout(() => {
    hosts.delete(hostId);
    notify(client, hostId);
  }, loginLifetime));
  notify(client, hostId);
}

export function pendingSetupCancellation(client: BackendClient, hostId: string, loginId?: string): boolean {
  return [...pending.get(client) ?? []].some((p) => p.hostId === hostId && (!loginId || loginId === p.loginId));
}

export function cancellationWarning(client: BackendClient, hostId: string): string {
  return [...pending.get(client) ?? []].some((p) => p.hostId === hostId && p.unconfirmed)
    ? 'Could not confirm cancellation. Sign-in may still be active on the host. It expires within 15 minutes.'
    : '';
}

export function onSetupCancellation(client: BackendClient, listener: Listener) {
  const set = listeners.get(client) ?? new Set<Listener>();
  listeners.set(client, set);
  set.add(listener);
  return () => set.delete(listener);
}

// Only identifiers survive modal teardown. Do not capture a controller, prompt or host view in the retry callbacks.
export function cancelSetupLogin(
  client: BackendClient, hostId: string, harness: string, accountId: string, loginId: string, connected: boolean,
) {
  const set = pending.get(client) ?? new Set<Pending>();
  if (pendingSetupCancellation(client, hostId, loginId)) return;
  pending.set(client, set);
  const item = { hostId, harness, accountId, loginId, unconfirmed: !connected };
  set.add(item);
  let busy = false;
  let reconnected = false;
  let retry: ReturnType<typeof setTimeout> | undefined;
  const expiry = setTimeout(() => finish(), loginLifetime);
  const off = client.onSwarmHostsChanged((hosts) => {
    const online = hosts.some((h) => h.profile.id === hostId && h.connected);
    if (!online && !item.unconfirmed) {
      item.unconfirmed = true;
      notify(client, hostId);
    }
    if (online && !connected) {
      reconnected = true;
      void attempt(true);
    }
    connected = online;
  });

  function finish(final?: HostHarnessLogin) {
    if (!set.has(item)) return;
    clearTimeout(expiry);
    clearTimeout(retry);
    off();
    // Drop stale prompts in every open watcher before releasing UI suppression.
    const result = final && { ...final, prompt: undefined, acceptsInput: false };
    listeners.get(client)?.forEach((listener) => listener(hostId, item, result));
    set.delete(item);
    notify(client, hostId);
  }

  function matches(login: HostHarnessLogin) {
    return login.loginId === loginId && login.harness === harness && login.accountId === accountId;
  }

  async function attempt(check: boolean) {
    if (busy || !set.has(item)) return;
    busy = true;
    reconnected = false;
    clearTimeout(retry);
    try {
      if (check) {
        const current = (await client.hostHarnessLogins(hostId)).find(matches);
        if (!set.has(item) || !current) return finish();
        if (!hostLoginRunning(current)) return finish(current);
      }
      const result = await client.cancelHostHarnessLogin(hostId, loginId);
      if (matches(result) && !hostLoginRunning(result)) return finish(result);
    } catch {
      // Connection errors can contain request data. Only the fixed warning is displayed.
    } finally {
      busy = false;
    }
    if (!set.has(item)) return;
    item.unconfirmed = true;
    notify(client, hostId);
    if (reconnected) void attempt(true);
    else retry = setTimeout(() => void attempt(true), 15_000);
  }

  notify(client, hostId);
  void attempt(false);
}
