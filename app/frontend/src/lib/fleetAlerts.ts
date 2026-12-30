import type { BackendClient } from './backend';
import type {
  FleetAdvisory,
  FleetAdvisorySeverity,
  FleetWatcherSkillStatus,
  ModelRepositorySnapshot,
  RunState,
  ThreadInfo,
} from './types';

export const FLEET_WATCHER_ROLE = 'fleet-hardware-agent';
export const FLEET_WATCHER_TITLE = 'Fleet Hardware Agent';
export const FLEET_WATCHER_SKILL = 'fleet-hardware-agent';
export const FLEET_WATCHER_PROMPT =
  '/fleet-hardware-agent Begin fleet hardware advisory monitoring: verify single-instance state via `list_sessions`, check existing timers via `schedule_task(action:"list")`, inspect `fleet_telemetry`, and monitor connected hosts for resource imbalances and health alerts.';

export interface FleetAdvisoryCounts {
  critical: number;
  warn: number;
  info: number;
  total: number;
}

export interface FleetAdvisoryGroup {
  severity: FleetAdvisorySeverity;
  label: string;
  items: FleetAdvisory[];
}

export interface GroupedFleetAdvisories {
  counts: FleetAdvisoryCounts;
  sorted: FleetAdvisory[];
  groups: FleetAdvisoryGroup[];
}

export type FleetWatcherState = RunState | 'not-running';

export interface FleetWatcherStatusView {
  state: FleetWatcherState;
  active: boolean;
  statusLabel: string;
  actionLabel: string;
}

export interface FleetWatcherModelSelection {
  harness: 'agy';
  model: string | undefined;
  effort: 'medium';
}

export type FleetWatcherClient = Pick<
  BackendClient,
  'listThreads' | 'resumeThread' | 'createThread' | 'submitPrompt' | 'checkFleetWatcherSkill' | 'listModels'
>;

export interface ActivateFleetWatcherOptions {
  skillStatus?: FleetWatcherSkillStatus | null;
  onFocusThread?: (threadId: string) => void;
  onThreadResolved?: (thread: ThreadInfo) => void;
  onSkillStatus?: (status: FleetWatcherSkillStatus) => void;
}

export type FleetWatcherActivationResult =
  | { status: 'focused'; thread: ThreadInfo }
  | { status: 'resumed'; thread: ThreadInfo }
  | { status: 'created'; thread: ThreadInfo; promptError?: unknown }
  | { status: 'skill-missing'; skillStatus: FleetWatcherSkillStatus }
  | { status: 'busy' };

const SEVERITY_ORDER: Record<FleetAdvisorySeverity, number> = {
  critical: 0,
  warn: 1,
  info: 2,
};

const SEVERITY_LABELS: Record<FleetAdvisorySeverity, string> = {
  critical: 'Critical',
  warn: 'Warning',
  info: 'Info',
};

const CONDITION_LABELS: Record<string, string> = {
  windows_busy_linux_idle: 'Linux offload available',
  prefer_linux_offload: 'Linux offload available',
  gpu_work_on_cpu: 'Idle GPU during CPU load',
  gpu_idle_cpu_heavy: 'Idle GPU during CPU load',
  gpu_saturated_secondary_idle: 'Secondary GPU idle',
  gpu_underutilized: 'GPU underutilized',
  gpu_imbalance: 'GPU load imbalance',
  gpu_saturated: 'GPU saturated',
  cpu_imbalance: 'CPU imbalance across hosts',
  weak_cpu_overloaded: 'Faster host CPU idle',
  cpu_overloaded: 'CPU overloaded',
  cpu_saturated: 'CPU saturated',
  gpu_thermal: 'High GPU temperature',
  gpu_temp_high: 'High GPU temperature',
  high_gpu_temp: 'High GPU temperature',
  thermal_high: 'High temperature',
  ram_low: 'Low RAM',
  low_ram: 'Low RAM',
  ram_critical: 'Critical RAM pressure',
  ram_pressure: 'RAM pressure',
  vram_low: 'Low GPU VRAM',
  low_vram: 'Low GPU VRAM',
  vram_pressure: 'GPU VRAM pressure',
  disk_low: 'Low disk space',
  low_disk: 'Low disk space',
  disk_critical: 'Critical disk space',
  disk_pressure: 'Disk pressure',
  host_throttled: 'Host throttled',
  throttled: 'Host throttled',
  watchdog_throttled: 'Watchdog throttled',
  host_unreachable: 'Host unreachable',
  unreachable: 'Host unreachable',
  lease_queue_backed_up: 'Lease queue backed up',
  lease_contention: 'Lease contention',
  lease_starvation: 'Lease starvation',
};

const THREAD_STATE_RANK: Record<RunState, number> = {
  running: 0,
  'waiting-permission': 1,
  starting: 2,
  idle: 3,
  stopped: 4,
  error: 5,
};

function severityRank(severity: FleetAdvisorySeverity): number {
  return SEVERITY_ORDER[severity] ?? 3;
}

export function groupFleetAdvisories(
  advisories: readonly FleetAdvisory[] | undefined,
): GroupedFleetAdvisories {
  const counts: FleetAdvisoryCounts = { critical: 0, warn: 0, info: 0, total: 0 };
  if (!advisories || advisories.length === 0) {
    return { counts, sorted: [], groups: [] };
  }

  const sorted = [...advisories].sort((a, b) => {
    const sevDiff = severityRank(a.severity) - severityRank(b.severity);
    if (sevDiff !== 0) return sevDiff;
    const hostDiff = a.hostId.localeCompare(b.hostId);
    if (hostDiff !== 0) return hostDiff;
    const condDiff = a.condition.localeCompare(b.condition);
    if (condDiff !== 0) return condDiff;
    return a.key.localeCompare(b.key);
  });

  const bySeverity: Record<FleetAdvisorySeverity, FleetAdvisory[]> = {
    critical: [],
    warn: [],
    info: [],
  };

  for (const item of sorted) {
    const bucket: FleetAdvisorySeverity =
      item.severity === 'critical' || item.severity === 'warn' || item.severity === 'info'
        ? item.severity
        : 'info';
    bySeverity[bucket].push(item);
    counts[bucket]++;
    counts.total++;
  }

  const groups: FleetAdvisoryGroup[] = (['critical', 'warn', 'info'] as const)
    .filter((sev) => bySeverity[sev].length > 0)
    .map((severity) => ({
      severity,
      label: SEVERITY_LABELS[severity],
      items: bySeverity[severity],
    }));

  return { counts, sorted, groups };
}

export function advisoryConditionLabel(condition: string): string {
  if (!condition) return 'Advisory';
  return CONDITION_LABELS[condition] ?? condition;
}

function threadRecency(thread: ThreadInfo): number {
  const raw = thread.lastActiveAt || thread.createdAt;
  if (!raw) return 0;
  const parsed = Date.parse(raw);
  return Number.isFinite(parsed) ? parsed : 0;
}

export function findFleetWatcherThread(
  threads: readonly ThreadInfo[] | undefined,
): ThreadInfo | undefined {
  if (!threads || threads.length === 0) return undefined;
  const candidates = threads.filter((t) => !t.archived && t.role === FLEET_WATCHER_ROLE);
  if (candidates.length === 0) return undefined;
  candidates.sort((a, b) => {
    const rankDiff = (THREAD_STATE_RANK[a.state] ?? 99) - (THREAD_STATE_RANK[b.state] ?? 99);
    if (rankDiff !== 0) return rankDiff;
    return threadRecency(b) - threadRecency(a);
  });
  return candidates[0];
}

export function fleetWatcherStatus(thread: ThreadInfo | undefined): FleetWatcherStatusView {
  if (!thread) {
    return {
      state: 'not-running',
      active: false,
      statusLabel: 'Not running',
      actionLabel: 'Launch Fleet Hardware Agent',
    };
  }
  switch (thread.state) {
    case 'running':
      return {
        state: 'running',
        active: true,
        statusLabel: 'Running',
        actionLabel: 'Focus Fleet Hardware Agent',
      };
    case 'idle':
      return {
        state: 'idle',
        active: true,
        statusLabel: 'Idle',
        actionLabel: 'Focus Fleet Hardware Agent',
      };
    case 'starting':
      return {
        state: 'starting',
        active: true,
        statusLabel: 'Starting',
        actionLabel: 'Focus Fleet Hardware Agent',
      };
    case 'waiting-permission':
      return {
        state: 'waiting-permission',
        active: true,
        statusLabel: 'Needs Permission',
        actionLabel: 'Focus Fleet Hardware Agent',
      };
    case 'stopped':
      return {
        state: 'stopped',
        active: false,
        statusLabel: 'Stopped',
        actionLabel: 'Resume Fleet Hardware Agent',
      };
    case 'error':
      return {
        state: 'error',
        active: false,
        statusLabel: 'Error',
        actionLabel: 'Resume Fleet Hardware Agent',
      };
  }
}

export function selectFleetWatcherModel(
  modelRepo: ModelRepositorySnapshot | null | undefined,
): FleetWatcherModelSelection {
  const catalogs = [
    ...(modelRepo?.providers ?? []),
    ...(modelRepo?.accounts ?? []),
  ].filter((p) => p.harnessId === 'agy');

  for (const catalog of catalogs) {
    const match = catalog.models.find(
      (m) =>
        m.enabled &&
        (m.id.toLowerCase().includes('neon') || m.name.toLowerCase().includes('neon')),
    );
    if (match) {
      return { harness: 'agy', model: match.id, effort: 'medium' };
    }
  }

  return { harness: 'agy', model: undefined, effort: 'medium' };
}

const inFlightActivations = new WeakMap<object, Promise<FleetWatcherActivationResult>>();

export async function activateFleetWatcher(
  client: FleetWatcherClient,
  options: ActivateFleetWatcherOptions = {},
): Promise<FleetWatcherActivationResult> {
  if (inFlightActivations.has(client)) {
    return { status: 'busy' };
  }

  const work = (async (): Promise<FleetWatcherActivationResult> => {
    const roster = await client.listThreads();
    const existing = findFleetWatcherThread(roster.threads);

    if (existing) {
      if (existing.state === 'stopped' || existing.state === 'error') {
        const resumed = await client.resumeThread(existing.threadId);
        options.onThreadResolved?.(resumed);
        options.onFocusThread?.(resumed.threadId);
        return { status: 'resumed', thread: resumed };
      }
      options.onThreadResolved?.(existing);
      options.onFocusThread?.(existing.threadId);
      return { status: 'focused', thread: existing };
    }

    let skillStatus = options.skillStatus ?? null;
    if (!skillStatus) {
      skillStatus = await client.checkFleetWatcherSkill();
      options.onSkillStatus?.(skillStatus);
    }
    if (!skillStatus.installed) {
      return { status: 'skill-missing', skillStatus };
    }

    const modelRepo = await client.listModels().catch(() => null);
    const { harness, model, effort } = selectFleetWatcherModel(modelRepo);
    const created = await client.createThread({
      workspaceId: '',
      scratch: true,
      harness,
      model,
      effort,
      title: FLEET_WATCHER_TITLE,
      role: FLEET_WATCHER_ROLE,
    });
    options.onThreadResolved?.(created);

    let promptError: unknown;
    try {
      await client.submitPrompt(created.threadId, FLEET_WATCHER_PROMPT, [], 'soft');
    } catch (err) {
      promptError = err;
    }

    options.onFocusThread?.(created.threadId);
    return promptError !== undefined
      ? { status: 'created', thread: created, promptError }
      : { status: 'created', thread: created };
  })();

  inFlightActivations.set(client, work);
  try {
    return await work;
  } finally {
    if (inFlightActivations.get(client) === work) {
      inFlightActivations.delete(client);
    }
  }
}
