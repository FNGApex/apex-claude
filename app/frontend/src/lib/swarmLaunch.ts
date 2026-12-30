import type { BackendClient } from './backend';
import { formatError } from './backend';
import { parseSlashCommand, type SlashCommand } from './commands';
import { findLeaf, openThreadInPane } from './layout';
import { cleanSwarmGoal, isSwarmBoardCommand } from './swarm';
import {
  focusOrOpenThreadScreen,
  getActiveWorkspaceTab,
  isScreenEmpty,
  type TabStripState,
} from './tabs';
import type {
  ApexSwarmSnapshot,
  QuickLaunchOptions,
  SwarmDaemonStatus,
  SwarmFeatureTask,
  ThreadInfo,
} from './types';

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

export interface QuickLaunchHooks extends StartSwarmHooks {
  /** The thread exists. `initialPrompt` is what its harness should be sent, if anything. */
  onThread: (info: ThreadInfo, initialPrompt: string | undefined) => void;
  onSwarmStarted: (rootThreadId: string) => void;
  onSwarmError: (message: string) => void;
}

/**
 * Creates the thread of a launcher launch and, for a swarm launch, starts its persistent swarm.
 * A swarm task is never sent to the harness. Thread creation errors reject; the swarm step runs
 * after the thread is shown, so `swarmStarted` reports its errors through `onSwarmError`.
 */
export async function quickLaunch(
  client: BackendClient,
  opts: QuickLaunchOptions,
  hooks: QuickLaunchHooks,
): Promise<{ swarmStarted: Promise<void> }> {
  const info = await client.createThread({
    workspaceId: opts.workspaceId,
    scratch: opts.scratch,
    harness: opts.harness,
    accountId: opts.accountId,
    model: opts.model,
    effort: opts.effort,
  });
  hooks.onThread(info, opts.swarm ? undefined : opts.initialPrompt || undefined);
  if (!opts.swarm) return { swarmStarted: Promise.resolve() };

  const swarmStarted = startPersistentSwarm(
    client,
    {
      rootThreadId: info.threadId,
      repoPath: info.cwd,
      harness: opts.harness,
      goal: opts.initialPrompt,
    },
    hooks,
  )
    .then(({ swarm }) => hooks.onSwarmStarted(swarm.rootThreadId || info.threadId))
    .catch((err) => {
      // The launcher is gone by now, so the message has to carry the task for a retry.
      const retry = opts.initialPrompt ? `/swarm ${opts.initialPrompt}` : '/swarm on';
      hooks.onSwarmError(`Swarm launch failed: ${formatError(err)}. Retry in the thread with: ${retry}`);
    });
  return { swarmStarted };
}

/**
 * The root thread whose board to open when the caller names none (`/swarm board` in an empty
 * pane): the active screen's owner if its swarm is live, otherwise the newest live swarm whose
 * root thread is open on some screen. Empty when there is no such swarm.
 */
export function pickSwarmBoardRoot(
  swarms: Iterable<ApexSwarmSnapshot>,
  activeRootId: string,
  isOpenOnScreen: (threadId: string) => boolean,
): string {
  const live = [...swarms].filter((s) => s.live && s.rootThreadId);
  if (activeRootId && live.some((s) => s.rootThreadId === activeRootId)) return activeRootId;
  live.sort((a, b) => (b.createdAt ?? '').localeCompare(a.createdAt ?? ''));
  return live.find((s) => isOpenOnScreen(s.rootThreadId!))?.rootThreadId ?? '';
}

/**
 * The slash command of a composer submit, or null for a prompt. Selected skill chips turn slash
 * text into a prompt, except `/swarm`, which must never reach the harness: its chips become part
 * of the daemon task.
 */
export function parseComposerCommand(text: string, skills: readonly string[]): SlashCommand | null {
  const command = parseSlashCommand(text);
  if (skills.length === 0) return command;
  if (command?.kind !== 'swarm') return null;
  const swarm = parseSwarmCommand(command.goal);
  if (swarm.action !== 'task') return command;
  const prefix = skills.map((s) => `/${s}`).join(' ');
  return { kind: 'swarm', goal: `${prefix}\n${swarm.task}` };
}

/** Chips left after a `/swarm` submit: the sent ones are used up only by a queued task. */
export function skillsAfterSwarm(
  selected: readonly string[],
  sent: readonly string[],
  queued: boolean,
): string[] {
  return queued ? selected.filter((s) => !sent.includes(s)) : [...selected];
}

/**
 * Puts a launched thread into the launcher's pane while that pane is still on an empty active
 * screen. The user may have switched screens during the launch; the thread then gets a screen.
 */
export function placeLaunchedThread(
  strip: TabStripState,
  paneId: string,
  threadId: string,
): TabStripState {
  const active = getActiveWorkspaceTab(strip);
  if (!isScreenEmpty(active) || !findLeaf(active.layout.root, paneId)) {
    return focusOrOpenThreadScreen(strip, threadId);
  }
  return {
    ...strip,
    tabs: strip.tabs.map((t) =>
      t.id === active.id
        ? { ...t, ownerThreadId: threadId, layout: openThreadInPane(t.layout, paneId, threadId) }
        : t,
    ),
  };
}
