import { describe, expect, it, vi } from 'vitest';
import {
  createMockEnvAdapter,
  createWailsBackend,
  normalizeThreadInfo,
  SWARM_METHODS,
} from './backend';
import {
  FLEET_WATCHER_PROMPT,
  FLEET_WATCHER_ROLE,
  FLEET_WATCHER_SKILL,
  FLEET_WATCHER_TITLE,
  advisoryConditionLabel,
  findFleetWatcherThread,
  fleetWatcherStatus,
  groupFleetAdvisories,
  selectFleetWatcherModel,
} from './fleetAlerts';
import type {
  FleetAdvisory,
  ModelRepositorySnapshot,
  RunState,
  ThreadInfo,
} from './types';

function makeThread(overrides: Partial<ThreadInfo> = {}): ThreadInfo {
  return {
    threadId: 'thread-1',
    title: 'Thread',
    workspaceId: '',
    harness: 'agy',
    cwd: '',
    branch: '',
    state: 'idle',
    sessionId: 'sess-1',
    model: 'gemini-4-neon',
    error: '',
    createdAt: '2026-01-01T00:00:00Z',
    ...overrides,
  };
}

function makeAdvisory(overrides: Partial<FleetAdvisory> = {}): FleetAdvisory {
  return {
    key: 'adv-1',
    condition: 'cpu_overloaded',
    severity: 'warn',
    hostId: 'host-a',
    hostName: 'Host A',
    summary: 'CPU usage is elevated.',
    recommendation: 'Offload work to an idle host.',
    ...overrides,
  };
}

describe('fleetAlerts helpers', () => {
  it('defines canonical watcher constants and prompt', () => {
    expect(FLEET_WATCHER_ROLE).toBe('fleet-hardware-agent');
    expect(FLEET_WATCHER_TITLE).toBe('Fleet Hardware Agent');
    expect(FLEET_WATCHER_SKILL).toBe('fleet-hardware-agent');
    expect(FLEET_WATCHER_PROMPT.startsWith('/fleet-hardware-agent')).toBe(true);
    expect(FLEET_WATCHER_PROMPT).toContain('fleet_telemetry');
    expect(FLEET_WATCHER_PROMPT).toContain('list_sessions');
    expect(FLEET_WATCHER_PROMPT).toContain('schedule_task(action:"list")');
  });

  it('sorts, counts, and groups advisories by severity, hostId, and condition', () => {
    expect(groupFleetAdvisories(undefined)).toEqual({
      counts: { critical: 0, warn: 0, info: 0, total: 0 },
      sorted: [],
      groups: [],
    });

    const advisories: FleetAdvisory[] = [
      makeAdvisory({ key: 'k-info', severity: 'info', hostId: 'host-b', condition: 'windows_busy_linux_idle' }),
      makeAdvisory({ key: 'k-warn-b', severity: 'warn', hostId: 'host-b', condition: 'disk_low' }),
      makeAdvisory({ key: 'k-crit-b', severity: 'critical', hostId: 'host-b', condition: 'ram_low' }),
      makeAdvisory({ key: 'k-warn-a-2', severity: 'warn', hostId: 'host-a', condition: 'gpu_thermal' }),
      makeAdvisory({ key: 'k-warn-a-1', severity: 'warn', hostId: 'host-a', condition: 'cpu_imbalance' }),
      makeAdvisory({ key: 'k-crit-a', severity: 'critical', hostId: 'host-a', condition: 'host_throttled' }),
    ];

    const grouped = groupFleetAdvisories(advisories);
    expect(grouped.counts).toEqual({ critical: 2, warn: 3, info: 1, total: 6 });
    expect(grouped.sorted.map((a) => a.key)).toEqual([
      'k-crit-a',
      'k-crit-b',
      'k-warn-a-1',
      'k-warn-a-2',
      'k-warn-b',
      'k-info',
    ]);
    expect(grouped.groups.map((g) => ({ severity: g.severity, count: g.items.length }))).toEqual([
      { severity: 'critical', count: 2 },
      { severity: 'warn', count: 3 },
      { severity: 'info', count: 1 },
    ]);
  });

  it('returns human-readable labels for all Go conditions and falls back safely', () => {
    expect(advisoryConditionLabel('windows_busy_linux_idle')).toBe('Linux offload available');
    expect(advisoryConditionLabel('gpu_work_on_cpu')).toBe('Idle GPU during CPU load');
    expect(advisoryConditionLabel('gpu_saturated_secondary_idle')).toBe('Secondary GPU idle');
    expect(advisoryConditionLabel('weak_cpu_overloaded')).toBe('Faster host CPU idle');
    expect(advisoryConditionLabel('host_throttled')).toBe('Host throttled');
    expect(advisoryConditionLabel('ram_pressure')).toBe('RAM pressure');
    expect(advisoryConditionLabel('gpu_thermal')).toBe('High GPU temperature');
    expect(advisoryConditionLabel('disk_pressure')).toBe('Disk pressure');
    expect(advisoryConditionLabel('host_unreachable')).toBe('Host unreachable');
    expect(advisoryConditionLabel('gpu_idle_cpu_heavy')).toBe('Idle GPU during CPU load');
    expect(advisoryConditionLabel('ram_low')).toBe('Low RAM');
    expect(advisoryConditionLabel('disk_low')).toBe('Low disk space');
    expect(advisoryConditionLabel('custom_future_condition')).toBe('custom_future_condition');
    expect(advisoryConditionLabel('')).toBe('Advisory');
  });

  it('finds watcher thread strictly by role even when renamed, ignoring archived and title-only threads', () => {
    const titleOnly = makeThread({
      threadId: 'title-only',
      title: FLEET_WATCHER_TITLE,
      state: 'running',
    });
    const archived = makeThread({
      threadId: 'archived-watcher',
      role: FLEET_WATCHER_ROLE,
      state: 'running',
      archived: true,
    });
    const stopped = makeThread({
      threadId: 'stopped-watcher',
      title: 'Renamed Monitor',
      role: FLEET_WATCHER_ROLE,
      state: 'stopped',
      lastActiveAt: '2026-01-03T00:00:00Z',
    });
    const running = makeThread({
      threadId: 'live-watcher',
      title: 'Custom Fleet Name',
      role: FLEET_WATCHER_ROLE,
      state: 'running',
      lastActiveAt: '2026-01-02T00:00:00Z',
    });

    expect(findFleetWatcherThread([titleOnly, archived])).toBeUndefined();
    expect(findFleetWatcherThread([titleOnly, archived, stopped])?.threadId).toBe('stopped-watcher');
    expect(findFleetWatcherThread([stopped, running, titleOnly, archived])?.threadId).toBe('live-watcher');
  });

  it('maps every watcher state to accurate labels and action text', () => {
    expect(fleetWatcherStatus(undefined)).toEqual({
      state: 'not-running',
      active: false,
      statusLabel: 'Not running',
      actionLabel: 'Launch Fleet Hardware Agent',
    });

    const cases: Array<[RunState, boolean, string, string]> = [
      ['running', true, 'Running', 'Focus Fleet Hardware Agent'],
      ['idle', true, 'Idle', 'Focus Fleet Hardware Agent'],
      ['starting', true, 'Starting', 'Focus Fleet Hardware Agent'],
      ['waiting-permission', true, 'Needs Permission', 'Focus Fleet Hardware Agent'],
      ['stopped', false, 'Stopped', 'Resume Fleet Hardware Agent'],
      ['error', false, 'Error', 'Resume Fleet Hardware Agent'],
    ];

    for (const [state, active, statusLabel, actionLabel] of cases) {
      expect(fleetWatcherStatus(makeThread({ state }))).toEqual({
        state,
        active,
        statusLabel,
        actionLabel,
      });
    }
  });

  it('selects an enabled agy neon model or falls back cleanly', () => {
    const repo: ModelRepositorySnapshot = {
      version: 1,
      path: '/mock/models.json',
      providers: [
        {
          harnessId: 'codex',
          name: 'Codex',
          badge: 'CDX',
          models: [{ id: 'codex-neon-fake', name: 'Neon', source: 'acp', enabled: true }],
        },
        {
          harnessId: 'agy',
          name: 'Antigravity',
          badge: 'AGY',
          models: [
            { id: 'gemini-3-neon-old', name: 'Gemini Neon Old', source: 'acp', enabled: false },
            { id: 'gemini-4-neon', name: 'Gemini Neon', source: 'acp', enabled: true },
          ],
        },
      ],
    };

    expect(selectFleetWatcherModel(repo)).toEqual({
      harness: 'agy',
      model: 'gemini-4-neon',
      effort: 'medium',
    });

    expect(selectFleetWatcherModel(null)).toEqual({
      harness: 'agy',
      model: undefined,
      effort: 'medium',
    });

    expect(
      selectFleetWatcherModel({
        ...repo,
        providers: [
          {
            harnessId: 'agy',
            name: 'Antigravity',
            badge: 'AGY',
            models: [{ id: 'gemini-4-helium', name: 'Gemini Helium', source: 'acp', enabled: true }],
          },
        ],
      }),
    ).toEqual({
      harness: 'agy',
      model: undefined,
      effort: 'medium',
    });
  });
});

describe('backend fleet advisory and watcher skill bridge', () => {
  it('normalizes fleet telemetry advisories and preserves absence when omitted', async () => {
    const adapter = createMockEnvAdapter();
    vi.spyOn(adapter, 'callByName')
      .mockResolvedValueOnce({
        hosts: [{ hostId: 'local', name: 'Workstation', reachable: true }],
        advisories: [
          {
            key: 'win-busy:local',
            condition: 'windows_busy_linux_idle',
            severity: 'warn',
            hostId: 'local',
            hostName: 'Workstation',
            targetHostId: 'host-linux',
            targetHostName: 'Linux Node',
            summary: 'Local CPU busy while Linux host has idle slots.',
            recommendation: 'Route builds to Linux Node.',
            evidence: ['cpu=94%', 'linux_slots=4/4'],
          },
          {
            key: 'unknown-sev:local',
            condition: 'gpu_idle_cpu_heavy',
            severity: 'unexpected',
            hostId: 'local',
            summary: 'GPU idle while CPU is saturated.',
          },
          {},
        ],
      })
      .mockResolvedValueOnce({
        hosts: [{ hostId: 'local', name: 'Workstation', reachable: true }],
      });

    const client = createWailsBackend(adapter);
    const withAdvisories = await client.getFleetTelemetry();
    expect(withAdvisories.advisories).toEqual([
      {
        key: 'win-busy:local',
        condition: 'windows_busy_linux_idle',
        severity: 'warn',
        hostId: 'local',
        hostName: 'Workstation',
        targetHostId: 'host-linux',
        targetHostName: 'Linux Node',
        summary: 'Local CPU busy while Linux host has idle slots.',
        recommendation: 'Route builds to Linux Node.',
        evidence: ['cpu=94%', 'linux_slots=4/4'],
      },
      {
        key: 'unknown-sev:local',
        condition: 'gpu_idle_cpu_heavy',
        severity: 'info',
        hostId: 'local',
        hostName: 'local',
        summary: 'GPU idle while CPU is saturated.',
        recommendation: '',
      },
    ]);

    const withoutAdvisories = await client.getFleetTelemetry();
    expect(withoutAdvisories.advisories).toBeUndefined();
  });

  it('calls CheckFleetWatcherSkill and returns mock install metadata', async () => {
    const adapter = createMockEnvAdapter();
    const call = vi.spyOn(adapter, 'callByName');
    const client = createWailsBackend(adapter);

    const status = await client.checkFleetWatcherSkill();
    expect(call).toHaveBeenCalledWith(SWARM_METHODS.checkFleetWatcherSkill);
    expect(status).toEqual({
      installed: true,
      skillName: 'fleet-hardware-agent',
      installHint:
        'Run scripts/install.ps1 -Integration apexcode (Windows) or scripts/install.sh --integration apexcode (macOS/Linux), then refresh.',
    });
  });

  it('preserves role during normalizeThreadInfo', () => {
    const info = normalizeThreadInfo({
      threadId: 'watcher-1',
      title: 'Fleet Hardware Agent',
      workspaceId: '',
      harness: 'agy',
      state: 'running',
      role: FLEET_WATCHER_ROLE,
    });
    expect(info?.role).toBe(FLEET_WATCHER_ROLE);
  });
});
