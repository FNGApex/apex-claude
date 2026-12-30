import { describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import {
  harnessInitialPrompt,
  parseSwarmCommand,
  resolveLauncherSwarm,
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

describe('harnessInitialPrompt', () => {
  it('keeps a swarm task away from the harness', () => {
    expect(harnessInitialPrompt({ initialPrompt: 'fix auth', swarm: true })).toBeUndefined();
    expect(harnessInitialPrompt({ initialPrompt: 'fix auth' })).toBe('fix auth');
    expect(harnessInitialPrompt({ initialPrompt: '' })).toBeUndefined();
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
