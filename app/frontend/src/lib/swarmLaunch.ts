import type { BackendClient } from './backend';
import { formatSafeError } from './backend';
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
  PlacementDecision,
  PlacementRequest,
  QuickLaunchOptions,
  SwarmDaemonStatus,
  SwarmFeatureTask,
  SwarmHostPolicy,
  ThreadInfo,
  WorkloadClass,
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
  hostPolicy?: SwarmHostPolicy;
  workloadClass?: WorkloadClass | '';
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
      ...(options.hostPolicy ? { hostPolicy: options.hostPolicy } : {}),
      ...(options.workloadClass ? { workloadClass: options.workloadClass } : {}),
    });
    hooks.onSnapshot?.(swarm);
  }
  if (!goal) return { swarm, task: null };

  const isRemoteSwarm = Boolean(swarm.hostId && swarm.hostId !== 'local');
  const task = await client.submitSwarmRequest({
    swarmId: swarm.swarmId,
    prompt: goal,
    title,
    repoPath: isRemoteSwarm
      ? swarm.repoPaths[0] || ''
      : options.repoPath || swarm.repoPaths[0] || '',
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
      ...(opts.hostPolicy ? { hostPolicy: opts.hostPolicy } : {}),
      ...(opts.workloadClass ? { workloadClass: opts.workloadClass } : {}),
    },
    hooks,
  )
    .then(({ swarm }) => hooks.onSwarmStarted(swarm.rootThreadId || info.threadId))
    .catch((err) => {
      // The launcher is gone by now, so the message has to carry the task for a retry.
      const retry = opts.initialPrompt ? `/swarm ${opts.initialPrompt}` : '/swarm on';
      hooks.onSwarmError(
        `Swarm launch failed: ${formatSafeError(err)}. Retry in the thread with: ${retry}`,
      );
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

export const FLEET_WORKLOAD_OPTIONS: ReadonlyArray<{ value: WorkloadClass | ''; label: string }> = [
  { value: '', label: 'Auto / Linux Dev' },
  { value: 'cpu_heavy', label: 'CPU Heavy' },
  { value: 'ram_heavy', label: 'RAM Heavy' },
  { value: 'gpu_cuda', label: 'GPU / CUDA' },
  { value: 'general', label: 'General' },
  { value: 'windows_only', label: 'Windows Only' },
];

export const FLEET_HARNESS_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: 'Host default' },
  { value: 'codex', label: 'Codex' },
  { value: 'claude', label: 'Claude' },
  { value: 'agy', label: 'Antigravity' },
  { value: 'grok', label: 'Grok Build' },
  { value: 'vibe', label: 'Mistral Vibe' },
];

export const FLEET_PREVIEW_DISCLAIMER =
  'Preview only — final host selection runs again when the swarm is created.';

export function workloadClassLabel(value: string | undefined): string {
  if (!value) return 'Auto / Linux Dev';
  const labels: Record<string, string> = {
    linux_dev: 'Linux Dev',
    cpu_heavy: 'CPU Heavy',
    ram_heavy: 'RAM Heavy',
    gpu_cuda: 'GPU / CUDA',
    general: 'General',
    windows_only: 'Windows Only',
  };
  return labels[value] ?? value;
}

export function buildPlacementRequest(
  workloadClass: WorkloadClass | '',
  harness: string,
): PlacementRequest {
  const req: PlacementRequest = {};
  if (workloadClass) req.workloadClass = workloadClass;
  if (harness) req.requiredHarness = harness;
  return req;
}

export interface PlacementPreviewState {
  loading: boolean;
  decision: PlacementDecision | null;
  error: string;
}

export function createPlacementPreviewLoader(
  client: Pick<BackendClient, 'selectFleetHost'>,
  onUpdate: (state: PlacementPreviewState) => void,
) {
  let seq = 0;
  let stopped = false;
  let latestDecision: PlacementDecision | null = null;

  async function query(workloadClass: WorkloadClass | '', harness: string): Promise<void> {
    if (stopped) return;
    const mySeq = ++seq;
    onUpdate({ loading: true, decision: latestDecision, error: '' });
    try {
      const decision = await client.selectFleetHost(buildPlacementRequest(workloadClass, harness));
      if (stopped || mySeq !== seq) return;
      latestDecision = decision;
      onUpdate({ loading: false, decision, error: '' });
    } catch (err) {
      if (stopped || mySeq !== seq) return;
      latestDecision = null;
      onUpdate({
        loading: false,
        decision: null,
        error: `Could not preview placement. ${formatSafeError(err)}`,
      });
    }
  }

  function stop(): void {
    stopped = true;
    seq++;
  }

  return { query, stop };
}

export interface AutoFleetCreateInput {
  title: string;
  repoPath: string;
  workloadClass: WorkloadClass | '';
  harness: string;
}

export async function createAutoFleetSwarm(
  client: Pick<BackendClient, 'createSwarmOnHost'>,
  input: AutoFleetCreateInput,
  onCreated: (hostId: string, swarm: ApexSwarmSnapshot) => Promise<void> | void,
): Promise<ApexSwarmSnapshot> {
  const trimmedTitle = input.title.trim();
  const trimmedRepo = input.repoPath.trim();
  const sw = await client.createSwarmOnHost('auto', {
    title: trimmedTitle,
    repoPaths: trimmedRepo ? [trimmedRepo] : undefined,
    preferredHarness: input.harness || undefined,
    hostPolicy: 'auto',
    workloadClass: input.workloadClass || undefined,
  });
  await onCreated(sw.hostId || 'local', sw);
  return sw;
}
