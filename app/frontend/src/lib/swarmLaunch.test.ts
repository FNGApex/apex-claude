import { describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import { createInitialLayout, findLeaf } from './layout';
import {
  addWorkspaceTab,
  createInitialTabStrip,
  findTabWithThread,
  getActiveWorkspaceTab,
} from './tabs';
import {
  parseComposerCommand,
  parseSwarmCommand,
  placeLaunchedThread,
  pickSwarmBoardRoot,
  quickLaunch,
  resolveLauncherSwarm,
  skillsAfterSwarm,
  startPersistentSwarm,
} from './swarmLaunch';
import type { ApexSwarmSnapshot } from './types';

const HARNESSES = ['agy', 'claude', 'codex', 'grok', 'vibe'];

function fakeClient() {
  const swarm = { swarmId: 'sw-1', rootThreadId: 't-1', repoPaths: ['/repo'] } as ApexSwarmSnapshot;
  const calls = {
    ensureSwarmDaemon: vi.fn(async () => ({})),
    createApexSwarm: vi.fn(async () => swarm),
    submitSwarmRequest: vi.fn(async () => ({ id: 'feat-1' })),
    getApexSwarm: vi.fn(async () => swarm),
    sendPrompt: vi.fn(),
    submitPrompt: vi.fn(),
  };
  return { swarm, calls, client: calls as unknown as BackendClient };
}

describe('parseSwarmCommand', () => {
  it('parses flags, switches, board aliases and tasks', () => {
    expect(parseSwarmCommand('')).toEqual({ action: 'toggle' });
    expect(parseSwarmCommand('on')).toEqual({ action: 'on' });
    expect(parseSwarmCommand('--apex')).toEqual({ action: 'on' });
    expect(parseSwarmCommand('off')).toEqual({ action: 'off' });
    expect(parseSwarmCommand('board')).toEqual({ action: 'board' });
    expect(parseSwarmCommand('--apex board')).toEqual({ action: 'board' });
    expect(parseSwarmCommand('fix auth')).toEqual({ action: 'task', task: 'fix auth' });
    expect(parseSwarmCommand('--apex fix auth')).toEqual({ action: 'task', task: 'fix auth' });
  });
});

describe('resolveLauncherSwarm', () => {
  it('toggles, enables and disables without launching', () => {
    expect(resolveLauncherSwarm(false, '')).toEqual({ enabled: true });
    expect(resolveLauncherSwarm(true, '')).toEqual({ enabled: false });
    expect(resolveLauncherSwarm(false, 'on')).toEqual({ enabled: true });
    expect(resolveLauncherSwarm(false, '--apex')).toEqual({ enabled: true });
    expect(resolveLauncherSwarm(true, 'off')).toEqual({ enabled: false });
    expect(resolveLauncherSwarm(false, 'board')).toEqual({ enabled: false, openBoard: true });
    expect(resolveLauncherSwarm(false, '--apex fix auth')).toEqual({ enabled: true, task: 'fix auth' });
  });
});

describe.each(HARNESSES)('startPersistentSwarm on %s', (harness) => {
  const options = { rootThreadId: 't-1', repoPath: '/repo', harness };

  it('creates the swarm and submits the task to the daemon only', async () => {
    const { client, calls, swarm } = fakeClient();
    const onSnapshot = vi.fn();
    const result = await startPersistentSwarm(client, { ...options, goal: ' fix auth ' }, { onSnapshot });

    expect(calls.ensureSwarmDaemon).toHaveBeenCalledOnce();
    expect(calls.createApexSwarm).toHaveBeenCalledWith({
      title: 'fix auth',
      rootThreadId: 't-1',
      repoPaths: ['/repo'],
      preferredHarness: harness,
    });
    expect(calls.submitSwarmRequest).toHaveBeenCalledWith({
      swarmId: 'sw-1',
      prompt: 'fix auth',
      title: 'fix auth',
      repoPath: '/repo',
      preferredHarness: harness,
    });
    expect(calls.sendPrompt).not.toHaveBeenCalled();
    expect(calls.submitPrompt).not.toHaveBeenCalled();
    expect(onSnapshot).toHaveBeenCalledWith(swarm);
    expect(result.task).toEqual({ id: 'feat-1' });
  });

  it('creates a swarm without queueing a feature when there is no task', async () => {
    const { client, calls } = fakeClient();
    const result = await startPersistentSwarm(client, options);

    expect(calls.ensureSwarmDaemon).toHaveBeenCalledOnce();
    expect(calls.createApexSwarm).toHaveBeenCalledWith(expect.objectContaining({ title: 'Swarm' }));
    expect(calls.submitSwarmRequest).not.toHaveBeenCalled();
    expect(result.task).toBeNull();
  });

  it('reuses the live swarm of the thread', async () => {
    const { client, calls, swarm } = fakeClient();
    await startPersistentSwarm(client, { ...options, goal: 'fix auth', existing: swarm });

    expect(calls.createApexSwarm).not.toHaveBeenCalled();
    expect(calls.submitSwarmRequest).toHaveBeenCalledOnce();
  });
});

describe('pickSwarmBoardRoot', () => {
  const swarm = (rootThreadId: string, createdAt: string, live = true) =>
    ({ swarmId: `sw-${rootThreadId}`, rootThreadId, createdAt, live }) as ApexSwarmSnapshot;
  const open = (...ids: string[]) => (id: string) => ids.includes(id);

  it('picks the live swarm of another screen when the first screen has none', () => {
    const swarms = [swarm('t-1', '2026-01-02', false), swarm('t-2', '2026-01-01')];
    expect(pickSwarmBoardRoot(swarms, '', open('t-1', 't-2'))).toBe('t-2');
    expect(pickSwarmBoardRoot(swarms, 't-1', open('t-1', 't-2'))).toBe('t-2');
  });

  it('prefers the active screen, then the newest open swarm', () => {
    const swarms = [swarm('t-1', '2026-01-01'), swarm('t-2', '2026-01-02'), swarm('t-3', '2026-01-03')];
    expect(pickSwarmBoardRoot(swarms, 't-1', open('t-1', 't-2'))).toBe('t-1');
    expect(pickSwarmBoardRoot(swarms, '', open('t-1', 't-2'))).toBe('t-2');
  });

  it('is empty when no live swarm is open', () => {
    expect(pickSwarmBoardRoot([swarm('t-9', '2026-01-01')], 't-1', open('t-1'))).toBe('');
  });
});

describe('composer /swarm with skill chips', () => {
  const skills = ['main', 'review'];

  it('puts the chips into the daemon task only', async () => {
    const command = parseComposerCommand('/swarm --apex fix auth', skills);
    expect(command).toEqual({ kind: 'swarm', goal: '/main /review\nfix auth' });

    const { client, calls } = fakeClient();
    const swarm = parseSwarmCommand(command?.kind === 'swarm' ? command.goal : '');
    expect(swarm.action).toBe('task');
    await startPersistentSwarm(client, {
      rootThreadId: 't-1',
      harness: 'claude',
      goal: swarm.action === 'task' ? swarm.task : '',
    });

    expect(calls.submitSwarmRequest).toHaveBeenCalledWith(
      expect.objectContaining({ prompt: '/main /review\nfix auth' }),
    );
    expect(calls.sendPrompt).not.toHaveBeenCalled();
    expect(calls.submitPrompt).not.toHaveBeenCalled();
  });

  it('keeps the task and its chips in a saved draft', () => {
    expect(parseComposerCommand('/swarm /main /review\nfix auth', [])).toEqual({
      kind: 'swarm',
      goal: '/main /review\nfix auth',
    });
  });

  it('still opens the board', () => {
    expect(parseComposerCommand('/swarm board', skills)).toEqual({ kind: 'swarm', goal: 'board' });
    expect(parseComposerCommand('/swarm', skills)).toEqual({ kind: 'swarm', goal: '' });
  });

  it('leaves other text with chips as a prompt', () => {
    expect(parseComposerCommand('/clear', skills)).toBeNull();
    expect(parseComposerCommand('fix auth', skills)).toBeNull();
  });

  it('uses up the sent chips only when a task was queued', () => {
    expect(skillsAfterSwarm(['main', 'later'], ['main'], true)).toEqual(['later']);
    expect(skillsAfterSwarm(['main'], ['main'], false)).toEqual(['main']);
  });
});

describe('placeLaunchedThread', () => {
  it('uses the launcher pane while its screen is still active', () => {
    const strip = createInitialTabStrip();
    const paneId = getActiveWorkspaceTab(strip).layout.activePaneId;
    const placed = placeLaunchedThread(strip, paneId, 't-1');

    expect(findTabWithThread(placed, 't-1')?.id).toBe(strip.activeTabId);
  });

  it('still places the thread after a switch to another screen', () => {
    const first = createInitialTabStrip();
    const paneId = getActiveWorkspaceTab(first).layout.activePaneId;
    // A second empty screen whose only pane is not the launcher's.
    const layout = createInitialLayout();
    const switched = addWorkspaceTab(first, {
      ...layout,
      root: { kind: 'leaf', id: 'p7', tabs: [], activeTabId: null },
      activePaneId: 'p7',
      nextId: 8,
    });
    const other = getActiveWorkspaceTab(switched);
    expect(findLeaf(other.layout.root, paneId)).toBeNull();

    const placed = placeLaunchedThread(switched, paneId, 't-1');
    const host = findTabWithThread(placed, 't-1');
    expect(host).not.toBeNull();
    expect(findLeaf(host!.layout.root, host!.layout.activePaneId)).not.toBeNull();
  });
});

describe('fleet placement forwarding', () => {
  it('forwards hostPolicy and workloadClass through startPersistentSwarm and quickLaunch', async () => {
    const { client, calls } = fakeClient();
    await startPersistentSwarm(client, {
      rootThreadId: 't-1',
      repoPath: '/repo',
      harness: 'codex',
      goal: 'heavy build',
      hostPolicy: 'auto',
      workloadClass: 'cpu_heavy',
    });

    expect(calls.createApexSwarm).toHaveBeenCalledWith({
      title: 'heavy build',
      rootThreadId: 't-1',
      repoPaths: ['/repo'],
      preferredHarness: 'codex',
      hostPolicy: 'auto',
      workloadClass: 'cpu_heavy',
    });

    const quickCalls = {
      ...fakeClient().calls,
      createThread: vi.fn(async () => ({ threadId: 't-2', cwd: '/repo' })),
    };
    const hooks = {
      onThread: vi.fn(),
      onSwarmStarted: vi.fn(),
      onSwarmError: vi.fn(),
    };
    const launched = await quickLaunch(
      quickCalls as unknown as BackendClient,
      {
        harness: 'claude',
        workspaceId: 'ws-1',
        swarm: true,
        initialPrompt: 'cuda run',
        hostPolicy: 'auto',
        workloadClass: 'gpu_cuda',
      },
      hooks,
    );
    await launched.swarmStarted;

    expect(quickCalls.createApexSwarm).toHaveBeenCalledWith({
      title: 'cuda run',
      rootThreadId: 't-2',
      repoPaths: ['/repo'],
      preferredHarness: 'claude',
      hostPolicy: 'auto',
      workloadClass: 'gpu_cuda',
    });
    expect(hooks.onSwarmError).not.toHaveBeenCalled();
  });

  it('omits hostPolicy and workloadClass when not specified', async () => {
    const quickCalls = {
      ...fakeClient().calls,
      createThread: vi.fn(async () => ({ threadId: 't-3', cwd: '/repo' })),
    };
    const hooks = {
      onThread: vi.fn(),
      onSwarmStarted: vi.fn(),
      onSwarmError: vi.fn(),
    };
    const launched = await quickLaunch(
      quickCalls as unknown as BackendClient,
      {
        harness: 'agy',
        workspaceId: 'ws-1',
        swarm: true,
        initialPrompt: 'default launch',
      },
      hooks,
    );
    await launched.swarmStarted;

    const createArg = (quickCalls.createApexSwarm.mock.calls as unknown[][])[0]?.[0] as Record<
      string,
      unknown
    >;
    expect(createArg).toEqual({
      title: 'default launch',
      rootThreadId: 't-3',
      repoPaths: ['/repo'],
      preferredHarness: 'agy',
    });
    expect('hostPolicy' in createArg).toBe(false);
    expect('workloadClass' in createArg).toBe(false);
  });

  it('never sends local Windows repoPath to a remotely placed swarm', async () => {
    const remoteSwarm = {
      swarmId: 'sw-remote',
      hostId: 'host-linux',
      rootThreadId: '',
      repoPaths: ['/srv/remote-repo'],
    } as ApexSwarmSnapshot;
    const calls = {
      ensureSwarmDaemon: vi.fn(async () => ({})),
      createApexSwarm: vi.fn(async () => remoteSwarm),
      submitSwarmRequest: vi.fn(async () => ({ id: 'feat-1' })),
      getApexSwarm: vi.fn(async () => remoteSwarm),
    };

    await startPersistentSwarm(calls as unknown as BackendClient, {
      rootThreadId: 't-1',
      repoPath: 'C:\\Users\\dev\\local-repo',
      harness: 'claude',
      goal: 'run on linux',
      hostPolicy: 'auto',
      workloadClass: 'linux_dev',
    });

    expect(calls.submitSwarmRequest).toHaveBeenCalledWith({
      swarmId: 'sw-remote',
      prompt: 'run on linux',
      title: 'run on linux',
      repoPath: '/srv/remote-repo',
      preferredHarness: 'claude',
    });

    // When remote swarm has no repoPaths, send empty repoPath rather than local Windows cwd.
    const emptyRepoRemote = { ...remoteSwarm, repoPaths: [] } as ApexSwarmSnapshot;
    calls.createApexSwarm.mockResolvedValueOnce(emptyRepoRemote);
    await startPersistentSwarm(calls as unknown as BackendClient, {
      rootThreadId: 't-1',
      repoPath: 'C:\\Users\\dev\\local-repo',
      harness: 'claude',
      goal: 'run without repo',
      hostPolicy: 'auto',
    });

    expect(calls.submitSwarmRequest).toHaveBeenLastCalledWith({
      swarmId: 'sw-remote',
      prompt: 'run without repo',
      title: 'run without repo',
      repoPath: '',
      preferredHarness: 'claude',
    });
  });

  it('redacts bearer tokens and URL credentials in quickLaunch swarm errors', async () => {
    const quickCalls = {
      ...fakeClient().calls,
      createThread: vi.fn(async () => ({ threadId: 't-err', cwd: '/repo' })),
      createApexSwarm: vi.fn(async () => {
        throw new Error(
          'dial https://user:supersecret@host.invalid:9999/rpc?token=queryleak123 failed: Authorization: Bearer bearerleak456',
        );
      }),
    };
    const hooks = {
      onThread: vi.fn(),
      onSwarmStarted: vi.fn(),
      onSwarmError: vi.fn(),
    };
    const launched = await quickLaunch(
      quickCalls as unknown as BackendClient,
      {
        harness: 'claude',
        workspaceId: 'ws-1',
        swarm: true,
        initialPrompt: 'build release',
        hostPolicy: 'auto',
      },
      hooks,
    );
    await launched.swarmStarted;

    expect(hooks.onSwarmError).toHaveBeenCalledOnce();
    const errMsg = hooks.onSwarmError.mock.calls[0]?.[0] as string;
    expect(errMsg).toContain('[redacted]');
    expect(errMsg).not.toContain('supersecret');
    expect(errMsg).not.toContain('queryleak123');
    expect(errMsg).not.toContain('bearerleak456');
  });
});
