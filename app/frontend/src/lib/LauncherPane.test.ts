import { render } from 'svelte/server';
import { describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import LauncherPane from './LauncherPane.svelte';
import { quickLaunch, resolveLauncherSwarm } from './swarmLaunch';
import { createInitialThreadsState } from './threads';
import type { QuickLaunchOptions } from './types';

const HARNESSES = ['agy', 'claude', 'codex', 'grok', 'vibe'];

function renderLauncher(harness: string): string {
  return render(LauncherPane, {
    props: {
      paneId: 'p-1',
      workspaces: [],
      activeWorkspaceId: '',
      threads: createInitialThreadsState(),
      agents: [{ id: harness, name: harness, available: true }],
      defaultHarness: harness,
      onQuickLaunchInPane: async () => {},
      onSelectWorkspace: () => {},
    } as never,
  }).body;
}

function stubs() {
  const swarm = { swarmId: 'sw-1', rootThreadId: 't-1', repoPaths: ['/repo'] };
  const calls = {
    createThread: vi.fn(async () => ({ threadId: 't-1', cwd: '/repo' })),
    ensureSwarmDaemon: vi.fn(async () => ({})),
    createApexSwarm: vi.fn(async () => swarm),
    submitSwarmRequest: vi.fn(async () => ({ id: 'feat-1' })),
    getApexSwarm: vi.fn(async () => swarm),
  };
  const hooks = { onThread: vi.fn(), onSwarmStarted: vi.fn(), onSwarmError: vi.fn() };
  return { calls, hooks, client: calls as unknown as BackendClient };
}

describe('LauncherPane swarm', () => {
  it.each(HARNESSES)('offers the persistent swarm button on %s', (harness) => {
    expect(renderLauncher(harness)).toContain('Launch with a persistent cross-ACP swarm (apex-swarmd)');
  });
});

describe.each(HARNESSES)('quick launch on %s', (harness) => {
  const base: QuickLaunchOptions = { harness, workspaceId: 'ws-1' };

  // `null` is the Swarm button; the strings are `/swarm` arguments typed into the launcher.
  it.each([null, '', 'on', '--apex', 'fix auth', '--apex fix auth'])(
    'starts a persistent swarm for %j',
    async (arg) => {
      const state = arg === null ? { enabled: true, task: undefined } : resolveLauncherSwarm(false, arg);
      const { client, calls, hooks } = stubs();
      const launch = await quickLaunch(
        client,
        { ...base, swarm: state.enabled, initialPrompt: state.task },
        hooks,
      );
      await launch.swarmStarted;

      expect(calls.createThread).toHaveBeenCalledWith(expect.objectContaining({ harness }));
      expect(hooks.onThread).toHaveBeenCalledWith(expect.anything(), undefined);
      expect(calls.ensureSwarmDaemon).toHaveBeenCalledOnce();
      expect(calls.createApexSwarm).toHaveBeenCalledWith(
        expect.objectContaining({ rootThreadId: 't-1', preferredHarness: harness }),
      );
      expect(calls.submitSwarmRequest).toHaveBeenCalledTimes(state.task ? 1 : 0);
      expect(hooks.onSwarmStarted).toHaveBeenCalledWith('t-1');
      expect(hooks.onSwarmError).not.toHaveBeenCalled();
    },
  );

  it('does not launch a swarm for the board command', () => {
    expect(resolveLauncherSwarm(false, 'board')).toEqual({ enabled: false, openBoard: true });
  });

  it('sends a plain task to the harness and starts no swarm', async () => {
    const { client, calls, hooks } = stubs();
    await quickLaunch(client, { ...base, initialPrompt: 'fix auth' }, hooks);

    expect(hooks.onThread).toHaveBeenCalledWith(expect.anything(), 'fix auth');
    expect(calls.ensureSwarmDaemon).not.toHaveBeenCalled();
  });

  it('reports a swarm failure with the task to retry', async () => {
    const { client, calls, hooks } = stubs();
    calls.ensureSwarmDaemon.mockRejectedValueOnce(new Error('daemon down'));
    const launch = await quickLaunch(client, { ...base, swarm: true, initialPrompt: 'fix auth' }, hooks);
    await launch.swarmStarted;

    expect(hooks.onSwarmError).toHaveBeenCalledWith(expect.stringContaining('/swarm fix auth'));
    expect(hooks.onThread).toHaveBeenCalledWith(expect.anything(), undefined);
  });
});
