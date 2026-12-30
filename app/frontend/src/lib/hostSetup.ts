import { formatError, safeHostInstallError, type BackendClient } from './backend';
import {
  emptyHostHarnessView, hostAccountLogin, hostLoginRunning, type HostHarnessView, type HostHarnessWatch,
} from './hostHarnesses';
import {
  cancelSetupLogin, cancellationWarning, hasUnknownStart, onSetupCancellation, warnUnknownStart,
} from './hostSetupCancellation';
import { isLocalSwarmHost } from './swarm';
import type { HostHarness, HostHarnessAccount, HostHarnessLogin } from './types';

export { pendingSetupCancellation } from './hostSetupCancellation';

export type SetupStep = {
  id: string;
  status: 'Pending' | 'Installing' | 'Waiting for sign-in' | 'Ready' | 'Failed' | 'Skipped';
  error?: string;
};

export type SetupState = {
  running: boolean;
  steps: SetupStep[];
  login?: HostHarnessLogin;
  error?: string;
  submitting?: boolean;
};

export function setupHarnesses(view: HostHarnessView): HostHarness[] {
  return ['codex', 'claude', 'agy'].flatMap((id) => view.harnesses.filter((h) => h.id === id));
}

export function setupReady(h: HostHarness): boolean {
  return h.installed && h.accounts.some((a) => a.authStatus === 'ready');
}

function eligible(a: HostHarnessAccount) {
  return !!a.id && !a.hasApiKey && a.authDetail !== 'check the permissions of this account directory on the host';
}

function sameLogin(a: HostHarnessLogin, b: HostHarnessLogin) {
  return a.loginId === b.loginId && a.harness === b.harness && a.accountId === b.accountId;
}

function unfinished(step: SetupStep) {
  return step.status === 'Pending' || step.status === 'Installing' || step.status === 'Waiting for sign-in';
}

function fail(step: SetupStep, error: string) {
  if (!unfinished(step)) return;
  step.status = 'Failed';
  step.error = error;
}

const conflict = 'a sign-in is already running for this account';
const unknownStart = 'Sign-in may be active on the host. It expires within 15 minutes.';
const submitError = 'Could not send the code. Check the sign-in and try again.';
const unavailable = 'Check the host connection and try setup again.';

/** One controller per watched host. Forward watch changes synchronously, including received RPC answers. */
export function createHostSetup(
  client: BackendClient,
  hostId: string,
  watch: HostHarnessWatch,
  onChange: (state: SetupState) => void,
) {
  let view = emptyHostHarnessView();
  let connected = false;
  let stopped = false;
  let state: SetupState = { running: false, steps: [] };
  // Keep a cancelled run exclusive until any late start has been cleaned up.
  let executing = false;
  let wake: (() => void) | undefined;

  const unsubscribe = onSetupCancellation(client, (id, retiring, final) => {
    if (id !== hostId) return;
    if (retiring) {
      watch.retire(retiring);
      if (final) watch.received(final);
      else if (connected) void watch.reload();
      return;
    }
    if (!hasUnknownStart(client, hostId)) {
      for (const step of state.steps) {
        if (step.error === unknownStart) step.error = 'Could not confirm sign-in.';
      }
    }
    publish();
  });
  publish(); // A cold, offline mount may never receive a successful list.

  function publish() {
    if (stopped) return;
    const warning = hasUnknownStart(client, hostId) && !state.steps.some((s) => s.error === unknownStart)
      ? unknownStart : '';
    const error = [state.error, cancellationWarning(client, hostId), warning].filter(Boolean).join(' ') || undefined;
    onChange({ ...state, error, steps: state.steps.map((s) => ({ ...s })) });
  }

  function cancelLogin({ harness, accountId, loginId }: HostHarnessLogin) {
    cancelSetupLogin(client, hostId, harness, accountId, loginId, connected);
  }

  function changed() {
    return new Promise<void>((resolve) => { wake = resolve; });
  }

  function cancel(error?: string) {
    if (!state.running) return;
    for (const step of state.steps) if (unfinished(step)) step.status = 'Skipped';
    const login = state.login;
    state = { running: false, steps: state.steps, error };
    if (login) cancelLogin(login);
    publish();
    wake?.();
  }

  function update(next: HostHarnessView, online: boolean) {
    if (stopped) return;
    const first = !view.loaded && next.loaded;
    view = next;
    connected = online;
    if (!connected || !view.loaded || !view.supported) cancel(unavailable);
    if (first) publish();
    wake?.();
  }

  function harness(id: string) {
    return view.harnesses.find((h) => h.id === id);
  }

  async function install(step: SetupStep) {
    const h = harness(step.id);
    if (!h || h.installed || !unfinished(step)) return;
    if (!view.installSupported) return fail(step, 'Update apex-swarmd on this host to install harnesses.');
    step.status = 'Installing';
    publish();
    if (!h.installing) {
      try {
        await watch.install(step.id);
      } catch {
        fail(step, 'Could not confirm installation on the host.');
      }
    }
  }

  async function prepare() {
    await watch.reload();
    if (!state.running) return;
    if (view.error) return cancel(unavailable);
    await Promise.all(state.steps.map(install));
    // The acknowledgement only starts the install. The watch reconciles it with host lists and polls.
    while (state.running) {
      if (!view.loading && !view.error) {
        for (const step of state.steps) {
          if (step.status !== 'Installing') continue;
          const h = harness(step.id);
          if (h?.installed) step.status = 'Pending';
          else if (!h?.installing) fail(step, safeHostInstallError(h?.installError));
        }
      }
      if (!state.steps.some((s) => s.status === 'Installing')) break;
      publish();
      await changed();
    }

    for (const step of state.steps) {
      if (step.status !== 'Pending') continue;
      const h = check(step);
      if (!h || h.accounts.length) continue;
      try {
        await client.addHostHarnessAccount(hostId, h.id, 'Default');
      } catch {
        fail(step, 'Could not confirm the Default account. Check the host before retrying.');
      }
      if (state.running) await watch.reload();
    }
  }

  function check(step: SetupStep) {
    const h = harness(step.id);
    if (view.error || !h?.installed || h.installing) return fail(step, unavailable);
    if (setupReady(h)) {
      step.status = 'Ready';
      return;
    }
    if (!h.loginSupported) return fail(step, 'Sign-in is unavailable for this harness on this host.');
    if (view.logins.some((l) => l.harness === h.id && hostLoginRunning(l))) {
      return fail(step, conflict);
    }
    return h;
  }

  function stillEligible(login: HostHarnessLogin) {
    const h = harness(login.harness);
    return h?.installed && !h.installing && h.loginSupported &&
      h.accounts.some((a) => a.id === login.accountId && eligible(a));
  }

  async function follow(step: SetupStep, login: HostHarnessLogin) {
    // Sign-in events are best effort. Unlike installs, the watch doesn't poll them on its own.
    let timer: ReturnType<typeof setTimeout> | undefined;
    function poll() {
      timer = setTimeout(async () => {
        await watch.reload();
        if (state.login?.loginId === login.loginId) poll();
      }, 3000);
    }
    poll();
    try {
      while (unfinished(step)) {
        const latest = hostAccountLogin(view, login.harness, login.accountId);
        if (latest && !sameLogin(login, latest)) return fail(step, 'The host replaced this sign-in.');
        if (!latest && !view.loading && !view.error) return fail(step, 'The host no longer reports this sign-in.');
        if (latest && latest.seq > login.seq) login = latest;
        if (login.state === 'succeeded') {
          step.status = 'Ready';
          return;
        }
        if (!hostLoginRunning(login)) return fail(step, 'Sign-in did not complete. Try again.');
        if (!stillEligible(login)) {
          state.login = undefined;
          cancelLogin(login);
          return fail(step, 'The sign-in account is no longer available.');
        }
        if (state.login !== login) {
          state.submitting = false;
          state.login = login;
          publish();
        }
        await changed();
      }
    } finally {
      clearTimeout(timer);
      if (state.error === submitError) state.error = undefined;
      state.login = undefined;
      state.submitting = false;
      publish();
    }
  }

  async function signIn(step: SetupStep) {
    // Recheck accounts and manual sign-ins after any time spent on previous harnesses.
    await watch.reload();
    if (!unfinished(step)) return;
    const h = check(step);
    if (!h) return;
    const accounts = h.accounts.filter(eligible);
    const account = accounts.find((a) => a.active) ?? accounts[0];
    if (!account) return fail(step, 'Check the accounts, API keys and directory permissions on the host.');
    step.status = 'Waiting for sign-in';
    publish();
    let login: HostHarnessLogin;
    try {
      login = await client.startNewHostHarnessLogin(hostId, h.id, account.id);
    } catch (err) {
      // A lost start reply gives us no ID to cancel. Never adopt an event as proof of ownership.
      if (formatError(err) === conflict) fail(step, conflict);
      else {
        fail(step, unknownStart);
        warnUnknownStart(client, hostId);
      }
      return;
    }
    if (!login.loginId || login.harness !== h.id || login.accountId !== account.id ||
        !watch.bindStart(hostId, login)) {
      return fail(step, 'The host returned an unexpected sign-in.');
    }
    if (!unfinished(step)) {
      if (hostLoginRunning(login)) cancelLogin(login);
      return;
    }
    watch.received(login);
    // An event may already have replaced the sign-in while we waited for the start reply.
    const accepted = hostAccountLogin(view, h.id, account.id);
    if (!accepted || !sameLogin(login, accepted)) return fail(step, 'The host returned an unexpected sign-in.');
    await follow(step, accepted);
  }

  async function execute(steps: SetupStep[]) {
    if (executing || stopped || !connected || isLocalSwarmHost(hostId.trim()) ||
        !view.loaded || !view.supported || view.error || !steps.length) return;
    executing = true;
    state = { running: true, steps };
    publish();
    try {
      await prepare();
      for (const step of steps) {
        if (step.status === 'Pending') await signIn(step);
        publish();
      }
    } catch {
      cancel(unavailable);
    } finally {
      executing = false;
      state.running = false;
      wake = undefined;
      publish();
    }
  }

  function start(ids: string[]) {
    void execute(setupHarnesses(view).filter((h) => ids.includes(h.id)).map(({ id }) => ({ id, status: 'Pending' })));
  }

  function skip(id: string) {
    const step = state.steps.find((s) => s.id === id);
    if (!state.running || !step || !unfinished(step)) return;
    if (state.login?.harness === id) {
      const login = state.login;
      state.login = undefined;
      state.submitting = false;
      cancelLogin(login);
    }
    step.status = 'Skipped';
    publish();
    wake?.();
  }

  function retry(id: string) {
    const step = state.steps.find((s) => s.id === id);
    if (!step || (step.status !== 'Failed' && step.status !== 'Skipped')) return;
    void execute(state.steps.map((s) => s === step ? { id, status: 'Pending' } : s));
  }

  async function submit(loginId: string, input: string) {
    const login = state.login;
    const current = login && hostAccountLogin(view, login.harness, login.accountId);
    if (!login || !current || !sameLogin(current, login) || current.seq !== login.seq ||
        login.loginId !== loginId || state.submitting || !input.trim() || view.error || !stillEligible(login) ||
        login.state !== 'waiting' || !login.acceptsInput || login.prompt?.kind !== 'paste-code') return;
    state.submitting = true;
    state.error = undefined;
    publish();
    try {
      const result = await client.submitHostHarnessLogin(hostId, loginId, input.trim());
      if (state.login !== login) return;
      if (sameLogin(login, result)) watch.received(result);
      else state.error = 'The host returned an unexpected sign-in.';
    } catch {
      if (state.login === login) state.error = submitError;
    } finally {
      if (state.login === login) {
        state.submitting = false;
        publish();
      }
    }
  }

  return {
    update, start, skip, retry, cancel: () => cancel(), submit,
    stop() {
      stopped = true;
      unsubscribe();
      cancel();
      view = emptyHostHarnessView();
    },
  };
}
