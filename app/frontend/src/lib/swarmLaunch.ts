import type { BackendClient } from './backend';
import { cleanSwarmGoal, isSwarmBoardCommand } from './swarm';
import type { ApexSwarmSnapshot, SwarmDaemonStatus, SwarmFeatureTask } from './types';

export type SwarmCommand =
  | { action: 'toggle' | 'on' | 'off' | 'board' }
  | { action: 'task'; task: string };

/**
 * Parses the argument of `/swarm`. `--apex` is accepted and stripped as a legacy alias.
 * A bare `/swarm` is `toggle`; the launcher and the chat composer each decide what that means.
 */
export function parseSwarmCommand(arg: string): SwarmCommand {
  const raw = arg.trim();
  if (!raw) return { action: 'toggle' };
  const goal = cleanSwarmGoal(raw).trim();
  const lower = goal.toLowerCase();
  if (!goal || lower === 'on' || lower === 'true') return { action: 'on' };
  if (lower === 'off' || lower === 'false') return { action: 'off' };
  if (isSwarmBoardCommand(goal)) return { action: 'board' };
  return { action: 'task', task: goal };
}

export interface StartSwarmOptions {
  rootThreadId: string;
  repoPath?: string;
  harness: string;
  /** Plain task text. Empty creates or attaches the swarm without queueing a feature. */
  goal?: string;
  /** A live swarm already attached to the thread, reused instead of creating one. */
  existing?: ApexSwarmSnapshot | null;
}

export interface StartSwarmHooks {
  onDaemonStatus?: (status: SwarmDaemonStatus) => void;
  onSnapshot?: (snapshot: ApexSwarmSnapshot) => void;
}

/**
 * Creates (or reuses) the persistent cross-ACP `apex-swarmd` swarm of a thread and submits the
 * task to it. The task only ever goes to the swarm daemon, never to the thread's harness.
 */
export async function startPersistentSwarm(
  client: BackendClient,
  options: StartSwarmOptions,
  hooks: StartSwarmHooks = {},
): Promise<{ swarm: ApexSwarmSnapshot; task: SwarmFeatureTask | null }> {
  const goal = options.goal?.trim() ?? '';
  const title = goal.slice(0, 64) || 'Swarm';
  const daemon = await client.ensureSwarmDaemon();
  hooks.onDaemonStatus?.(daemon);

  let swarm = options.existing ?? null;
  if (!swarm) {
    swarm = await client.createApexSwarm({
      title,
      rootThreadId: options.rootThreadId,
      repoPaths: options.repoPath ? [options.repoPath] : [],
      preferredHarness: options.harness,
    });
    hooks.onSnapshot?.(swarm);
  }
  if (!goal) return { swarm, task: null };

  const task = await client.submitSwarmRequest({
    swarmId: swarm.swarmId,
    prompt: goal,
    title,
    repoPath: options.repoPath || swarm.repoPaths[0] || '',
    preferredHarness: options.harness,
  });
  void client
    .getApexSwarm(swarm.swarmId)
    .then((updated) => hooks.onSnapshot?.(updated))
    .catch(() => {});
  return { swarm, task };
}

export interface LauncherSwarmState {
  /** Whether the next launch starts a persistent swarm. */
  enabled: boolean;
  /** Set when `/swarm <task>` should launch right away with this task. */
  task?: string;
  openBoard?: boolean;
}

/** Applies `/swarm <arg>` to the launcher. It never changes the selected harness. */
export function resolveLauncherSwarm(enabled: boolean, arg: string): LauncherSwarmState {
  const command = parseSwarmCommand(arg);
  switch (command.action) {
    case 'task':
      return { enabled: true, task: command.task };
    case 'board':
      return { enabled, openBoard: true };
    case 'toggle':
      return { enabled: !enabled };
    default:
      return { enabled: command.action === 'on' };
  }
}

/** The text a quick launch may send to the thread's harness. A swarm task is never one. */
export function harnessInitialPrompt(opts: {
  initialPrompt?: string;
  swarm?: boolean;
}): string | undefined {
  return opts.swarm ? undefined : opts.initialPrompt || undefined;
}
