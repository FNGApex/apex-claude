import { formatSafeError, type BackendClient } from './backend';
import type {
  HostHarness,
  HostHarnessAccount,
  HostHarnessLogin,
  SwarmHostHarnessEvent,
} from './types';

/** What the Swarm Hosts window knows about the harnesses of one paired host. */
export interface HostHarnessView {
  loading: boolean;
  /** The state was read at least once. */
  loaded: boolean;
  supported: boolean;
  harnesses: HostHarness[];
  /** The latest sign-in of each account. */
  logins: HostHarnessLogin[];
  error: string;
}

export function emptyHostHarnessView(): HostHarnessView {
  return { loading: false, loaded: false, supported: true, harnesses: [], logins: [], error: '' };
}

export function hostLoginRunning(login: HostHarnessLogin | undefined): login is HostHarnessLogin {
  return !!login && (login.state === 'starting' || login.state === 'waiting' || login.state === 'verifying');
}

/** Adds a change of a sign-in. Changes can arrive twice and out of order; the highest `seq` of an account wins. */
export function mergeHostLogin(logins: HostHarnessLogin[], next: HostHarnessLogin): HostHarnessLogin[] {
  const known = logins.find((l) => l.harness === next.harness && l.accountId === next.accountId);
  if (known && known.seq >= next.seq) return logins;
  return [...logins.filter((l) => l !== known), next];
}

export function hostAccountLogin(view: HostHarnessView, harness: string, accountId: string): HostHarnessLogin | undefined {
  return view.logins.find((l) => l.harness === harness && l.accountId === accountId);
}

export function hostAccountStatus(account: HostHarnessAccount): string {
  if (account.authStatus !== 'ready') return 'Sign in needed';
  return account.shared ? 'Ready through the host’s shared login' : 'Ready';
}

/** True for a host whose traffic others on its network can read. */
export function isUnencryptedHost(url: string): boolean {
  if (!URL.canParse(url)) return false;
  const { protocol, hostname } = new URL(url);
  return protocol === 'http:' && hostname !== 'localhost' && hostname !== '[::1]' && !/^127\./.test(hostname);
}

export interface HostHarnessWatch {
  reload(): Promise<void>;
  /** Adds the answer of a sign-in call. */
  received(login: HostHarnessLogin): void;
  stop(): void;
}

/** Reads the harnesses of a paired host and follows their changes until stopped. */
export function watchHostHarnesses(
  client: BackendClient,
  hostId: string,
  onChange: (view: HostHarnessView) => void,
): HostHarnessWatch {
  let view = emptyHostHarnessView();
  let stopped = false;
  let running: Promise<void> | null = null;
  let again = false;

  function update(change: Partial<HostHarnessView>) {
    if (stopped) return;
    view = { ...view, ...change };
    onChange(view);
  }

  function received(login: HostHarnessLogin) {
    update({ logins: mergeHostLogin(view.logins, login) });
  }

  async function load() {
    do {
      again = false;
      update({ loading: true });
      // The list waits for the host's login checks. A running sign-in should show up before that.
      const logins = client.hostHarnessLogins(hostId).then((list) => list.forEach(received)).catch(() => {});
      try {
        const list = await client.listHostHarnesses(hostId);
        await logins;
        update({ loaded: true, supported: list.supported, harnesses: list.harnesses, error: '' });
        list.logins.forEach(received);
      } catch (err) {
        update({ error: formatSafeError(err) });
      }
    } while (again && !stopped); // the list can be older than a change that arrived meanwhile
    update({ loading: false });
  }

  function reload(): Promise<void> {
    if (running) {
      again = true;
      return running;
    }
    running = load().finally(() => (running = null));
    return running;
  }

  function handle(event: SwarmHostHarnessEvent) {
    if (event.hostId !== hostId) return;
    if (event.login) received(event.login);
    if (event.harness) {
      const changed = event.harness;
      if (running) again = true;
      update({ harnesses: view.harnesses.map((h) => (h.id === changed.id ? changed : h)) });
    }
    if (event.resync) void reload();
  }

  const off = client.onSwarmHostHarness(handle);
  void reload();
  return {
    reload,
    received,
    stop() {
      stopped = true;
      off();
    },
  };
}
