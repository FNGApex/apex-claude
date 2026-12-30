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

type Listener = (hostId: string, finished: boolean, final?: HostHarnessLogin) => void;
const pending = new WeakMap<BackendClient, Set<Pending>>();
const listeners = new WeakMap<BackendClient, Set<Listener>>();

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
  const expiry = setTimeout(() => finish(), 15 * 60_000);
  const off = client.onSwarmHostsChanged((hosts) => {
    const online = hosts.some((h) => h.profile.id === hostId && h.connected);
    if (!online && !item.unconfirmed) {
      item.unconfirmed = true;
      notify();
    }
    if (online && !connected) {
      reconnected = true;
      void attempt(true);
    }
    connected = online;
  });

  function notify(final?: HostHarnessLogin) {
    listeners.get(client)?.forEach((listener) => listener(hostId, !set.has(item), final));
  }

  function finish(final?: HostHarnessLogin) {
    if (!set.delete(item)) return;
    clearTimeout(expiry);
    clearTimeout(retry);
    off();
    notify(final && { ...final, prompt: undefined, acceptsInput: false });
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
    notify();
    if (reconnected) void attempt(true);
    else retry = setTimeout(() => void attempt(true), 15_000);
  }

  notify();
  void attempt(false);
}
