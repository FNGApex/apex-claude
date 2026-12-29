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

const MAX_ID_LENGTH = 200;
/** Far more sign-ins than an operator starts while the window is open. */
const MAX_KNOWN_LOGINS = 500;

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
  /** What arrived while the state was being read, and may be newer than it. */
  let arrived: HostHarnessLogin[] = [];
  /** The account of each sign-in. A host that names another one later is wrong: codes would reach the wrong account. */
  const accounts = new Map<string, string>();

  function fits(login: HostHarnessLogin): boolean {
    if ([login.loginId, login.harness, login.accountId].some((id) => id.length > MAX_ID_LENGTH)) return false;
    const account = JSON.stringify([login.harness, login.accountId]);
    const known = accounts.get(login.loginId);
    if (known !== undefined) return known === account;
    // Forgetting old ones would let the host use them for another account. Reopening the window starts over.
    if (accounts.size >= MAX_KNOWN_LOGINS) return false;
    accounts.set(login.loginId, account);
    return true;
  }

  function update(change: Partial<HostHarnessView>) {
    if (stopped) return;
    view = { ...view, ...change };
    onChange(view);
  }

  function received(login: HostHarnessLogin) {
    if (!fits(login)) return;
    if (running) arrived = mergeHostLogin(arrived, login);
    update({ logins: mergeHostLogin(view.logins, login) });
  }

  /** The host's own list replaces what is known, so a sign-in that the host forgot does not stay. */
  function snapshot(logins: HostHarnessLogin[]) {
    update({ logins: [...logins.filter(fits), ...arrived].reduce(mergeHostLogin, []) });
  }

  async function load() {
    do {
      again = false;
      arrived = [];
      update({ loading: true });
      // The list waits for the host's login checks. A running sign-in should show up before that.
      const logins = client.hostHarnessLogins(hostId)
        .then((list) => {
          snapshot(list);
          arrived = list.filter(fits).reduce(mergeHostLogin, arrived); // the list below can be older
        })
        .catch(() => {});
      try {
        const list = await client.listHostHarnesses(hostId);
        await logins;
        update({ loaded: true, supported: list.supported, harnesses: list.harnesses, error: '' });
        snapshot(list.logins);
      } catch (err) {
        update({ error: formatSafeError(err) });
        await logins; // an answer that comes later would undo newer changes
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
