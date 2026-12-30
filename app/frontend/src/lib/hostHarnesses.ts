import { formatSafeError, safeHostInstallError, validInstallHarness, type BackendClient } from './backend';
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
  installSupported: boolean;
  harnesses: HostHarness[];
  /** The latest sign-in of each account. */
  logins: HostHarnessLogin[];
  error: string;
}

export function emptyHostHarnessView(): HostHarnessView {
  return { loading: false, loaded: false, supported: true, installSupported: false, harnesses: [], logins: [], error: '' };
}

export function hostInstallNote(harness: HostHarness): string {
  if (!validInstallHarness(harness.id)) return 'Remote setup is unavailable for this harness.';
  if (harness.id === 'claude') return 'Claude requires the managed SDK.';
  return harness.onPath ? 'CLI found on PATH. Accounts require a managed install.' : '';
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
type LoginIdentity = Pick<HostHarnessLogin, 'loginId' | 'accountId' | 'harness'>;

export interface HostHarnessWatch {
  reload(): Promise<void>;
  install(harness: string): Promise<void>;
  /** Check and bind the ID without publishing a prompt, even after teardown. */
  bindStart(hostId: string, login: LoginIdentity): boolean;
  retire(login: LoginIdentity): void;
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
  let recheck: ReturnType<typeof setTimeout> | undefined;
  const starting = new Map<string, 'requesting' | 'checking'>();
  const failures = new Map<string, string>();
  /** What arrived while the state was being read, and may be newer than it. */
  let arrived: HostHarnessLogin[] = [];
  /** The account of each sign-in. A host that names another one later is wrong: codes would reach the wrong account. */
  const accounts = new Map<string, string>();
  const retired = new Set<string>();

  function bind(login: LoginIdentity): boolean {
    if ([login.loginId, login.harness, login.accountId].some((id) => id.length > MAX_ID_LENGTH)) return false;
    const account = JSON.stringify([login.harness, login.accountId]);
    const known = accounts.get(login.loginId);
    if (known !== undefined) return known === account;
    // Forgetting old ones would let the host use them for another account. Reopening the window starts over.
    if (accounts.size >= MAX_KNOWN_LOGINS) return false;
    accounts.set(login.loginId, account);
    return true;
  }

  function fits(login: HostHarnessLogin): boolean {
    if (retired.has(login.loginId) && (login.prompt || login.acceptsInput || hostLoginRunning(login))) return false;
    return bind(login);
  }

  function retire(login: LoginIdentity) {
    if (stopped || !bind(login)) return;
    // Both snapshots and events can predate cancellation. Keep only the ID in the bounded history.
    retired.add(login.loginId);
    arrived = arrived.filter(fits);
    update({ logins: view.logins.filter(fits) });
  }

  function update(change: Partial<HostHarnessView>) {
    if (stopped) return;
    view = { ...view, ...change };
    // Keep local requests separate from host snapshots. A list may predate the acknowledgement.
    const harnesses = view.harnesses.map((h) => {
      if (h.installed || h.installing) return h;
      if (starting.has(h.id)) return { ...h, installing: true, installError: undefined };
      const failure = failures.get(h.id);
      return failure ? { ...h, installError: failure } : h;
    });
    onChange({ ...view, harnesses });
  }

  async function install(id: string) {
    const harness = view.harnesses.find((h) => h.id === id);
    if (stopped || !view.supported || !view.installSupported || !validInstallHarness(id) ||
        !harness || harness.installed || harness.installing || starting.has(id)) return;
    starting.set(id, 'requesting');
    failures.delete(id);
    update({});
    try {
      await client.installHostHarness(hostId, id);
      starting.set(id, 'checking');
    } catch (err) {
      starting.delete(id);
      failures.set(id, safeHostInstallError(err));
    }
    // Even if the reply was lost, the host may have started or finished the install.
    await reload();
  }

  function received(login: HostHarnessLogin) {
    if (stopped || !fits(login)) return;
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
      // Only a successful read started after acceptance can unlock the row, even across a disconnect.
      const checking = [...starting].filter(([, state]) => state === 'checking');
      // The list waits for the host's login checks. A running sign-in should show up before that.
      const logins = client.hostHarnessLogins(hostId)
        .then((list) => {
          if (stopped) return;
          snapshot(list);
          if (!stopped) arrived = list.filter(fits).reduce(mergeHostLogin, arrived); // the list below can be older
        })
        .catch(() => {});
      try {
        const list = await client.listHostHarnesses(hostId);
        await logins;
        if (stopped) return;
        for (const [id] of checking) starting.delete(id);
        for (const h of list.harnesses) {
          if (h.installed || h.installing || h.installError) failures.delete(h.id);
        }
        update({
          loaded: true, supported: list.supported, installSupported: list.installSupported === true,
          harnesses: list.harnesses, error: '',
        });
        snapshot(list.logins);
      } catch (err) {
        update({ error: formatSafeError(err) });
        await logins; // an answer that comes later would undo newer changes
      }
      arrived = [];
    } while (again && !stopped); // the list can be older than a change that arrived meanwhile
    update({ loading: false });
  }

  function reload(): Promise<void> {
    if (stopped) return Promise.resolve();
    if (running) {
      again = true;
      return running;
    }
    clearTimeout(recheck);
    running = load().finally(() => {
      running = null;
      if (again && !stopped) return reload();
      // Events are best effort. Poll only while installing or recovering a failed read.
      if (!stopped && (view.error || (view.installSupported && view.harnesses.some((h) => h.installing)))) {
        recheck = setTimeout(() => void reload(), view.error ? 5000 : 2000);
      }
    });
    return running;
  }

  function handle(event: SwarmHostHarnessEvent) {
    if (stopped || event.hostId !== hostId) return;
    if (event.login) received(event.login);
    if (event.resync) return void reload();
    if (event.harness) {
      const changed = event.harness;
      const known = view.harnesses.find((h) => h.id === changed.id);
      // Install events have no sequence number. Confirm transitions against the authoritative list.
      if (!known || known.installed !== changed.installed || known.installing !== changed.installing ||
          known.installError !== changed.installError) return void reload();
      if (running) again = true;
      update({ harnesses: view.harnesses.map((h) => (h.id === changed.id ? changed : h)) });
    }
  }

  const off = client.onSwarmHostHarness(handle);
  void reload();
  return {
    reload,
    install,
    bindStart: (id, login) => id === hostId && !retired.has(login.loginId) && bind(login),
    retire,
    received,
    stop() {
      stopped = true;
      view = emptyHostHarnessView();
      arrived = [];
      clearTimeout(recheck);
      off();
    },
  };
}
