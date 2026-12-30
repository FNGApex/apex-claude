import { render } from 'svelte/server';
import { describe, expect, it, vi } from 'vitest';
import type { BackendClient } from './backend';
import {
  FLEET_WATCHER_PROMPT,
  FLEET_WATCHER_ROLE,
  FLEET_WATCHER_TITLE,
  activateFleetWatcher,
  type FleetWatcherClient,
} from './fleetAlerts';
import FleetWatcherBar from './FleetWatcherBar.svelte';
import type {
  FleetTelemetrySnapshot,
  FleetWatcherSkillStatus,
  ModelRepositorySnapshot,
  ThreadInfo,
  ThreadRoster,
} from './types';

function makeThread(overrides: Partial<ThreadInfo> = {}): ThreadInfo {
  return {
    threadId: 'watcher-1',
    title: FLEET_WATCHER_TITLE,
    workspaceId: '',
    scratch: true,
    harness: 'agy',
    cwd: '',
    branch: '',
    state: 'running',
    sessionId: 'sess-1',
    model: 'gemini-4-neon',
    effort: 'medium',
    role: FLEET_WATCHER_ROLE,
    error: '',
    createdAt: '2026-01-01T00:00:00Z',
    ...overrides,
  };
}

function makeStubClient(overrides: Partial<FleetWatcherClient> = {}) {
  const defaultModels: ModelRepositorySnapshot = {
    version: 1,
    path: '/mock/models.json',
    providers: [
      {
        harnessId: 'agy',
        name: 'Antigravity',
        badge: 'AGY',
        models: [
          { id: 'gemini-4-neon', name: 'Gemini Neon', source: 'acp', enabled: true },
        ],
      },
    ],
  };

  const calls = {
    listThreads: vi.fn<() => Promise<ThreadRoster>>(async () => ({ version: 1, threads: [] })),
    resumeThread: vi.fn<(threadId: string) => Promise<ThreadInfo>>(async (threadId) =>
      makeThread({ threadId, state: 'idle' }),
    ),
    createThread: vi.fn(async () => makeThread({ threadId: 'watcher-new', state: 'starting' })),
    submitPrompt: vi.fn(async () => ({ delivery: 'sent' as const, depth: 0 })),
    checkFleetWatcherSkill: vi.fn<() => Promise<FleetWatcherSkillStatus>>(async () => ({
      installed: true,
      skillName: 'fleet-hardware-agent',
      installHint: 'Run scripts/install.ps1 -Integration apexcode, then refresh.',
    })),
    listModels: vi.fn<() => Promise<ModelRepositorySnapshot>>(async () => defaultModels),
    ...overrides,
  };

  return { calls, client: calls as unknown as BackendClient };
}

describe('FleetWatcherBar SSR rendering', () => {
  it('escapes untrusted advisory text and renders severity counts', () => {
    const { client } = makeStubClient();
    const telemetry: FleetTelemetrySnapshot = {
      hosts: [],
      advisories: [
        {
          key: 'crit:host-a',
          condition: 'ram_low',
          severity: 'critical',
          hostId: 'host-a',
          hostName: '<script>alert(1)</script>NodeA',
          targetHostId: 'host-b',
          targetHostName: '<b>NodeB</b>',
          summary: 'Free RAM low <img src=x onerror=alert(2)>',
          recommendation: 'Shift <b>heavy builds</b> away.',
          evidence: ['<svg onload=alert(3)>ram=2GB'],
        },
        {
          key: 'warn:host-b',
          condition: 'windows_busy_linux_idle',
          severity: 'warn',
          hostId: 'host-b',
          hostName: 'Workstation',
          summary: 'Busy workstation while Linux node is idle.',
          recommendation: 'Use Linux node.',
        },
        {
          key: 'info:host-c',
          condition: 'gpu_underutilized',
          severity: 'info',
          hostId: 'host-c',
          hostName: 'GPU Node',
          summary: 'GPU has free VRAM.',
          recommendation: 'Route CUDA jobs here.',
        },
      ],
    };

    const html = render(FleetWatcherBar, {
      props: { client, telemetry },
    }).body;

    expect(html).toContain('Not running');
    expect(html).toContain('Launch Fleet Hardware Agent');
    expect(html).toContain('1 critical');
    expect(html).toContain('1 warn');
    expect(html).toContain('1 info');
    expect(html).toContain('Low RAM');
    expect(html).toContain('Linux offload available');

    expect(html).not.toContain('<script>alert(1)</script>');
    expect(html).not.toContain('<b>NodeB</b>');
    expect(html).not.toContain('<img src=x onerror=alert(2)>');
    expect(html).not.toContain('<svg onload=alert(3)>');
    expect(html).toContain('&lt;script>alert(1)&lt;/script>NodeA');
    expect(html).toContain(' → &lt;b>NodeB&lt;/b>');
    expect(html).toContain('&lt;img src=x onerror=alert(2)>');
    expect(html).toContain('&lt;svg onload=alert(3)>ram=2GB');
  });

  it('renders live status indicator and focus/resume button labels', () => {
    const { client } = makeStubClient();
    const runningHtml = render(FleetWatcherBar, {
      props: {
        client,
        telemetry: { hosts: [], advisories: [] },
        initialThread: makeThread({ state: 'running' }),
      },
    }).body;
    expect(runningHtml).toContain('Running');
    expect(runningHtml).toContain('Focus Fleet Hardware Agent');
    expect(runningHtml).toContain('No advisories');

    const stoppedHtml = render(FleetWatcherBar, {
      props: {
        client,
        initialThread: makeThread({ state: 'stopped' }),
      },
    }).body;
    expect(stoppedHtml).toContain('Stopped');
    expect(stoppedHtml).toContain('Resume Fleet Hardware Agent');
  });

  it('shows install hint and disables launch when skill is missing', () => {
    const { client } = makeStubClient();
    const html = render(FleetWatcherBar, {
      props: {
        client,
        initialSkillStatus: {
          installed: false,
          skillName: 'fleet-hardware-agent',
          installHint: 'Run scripts/install.ps1 -Integration apexcode, then refresh.',
        },
      },
    }).body;

    expect(html).toContain('fleet-hardware-agent');
    expect(html).toContain('is not installed');
    expect(html).toContain('Run scripts/install.ps1 -Integration apexcode, then refresh.');
    expect(html).toMatch(/<button[^>]*disabled/);
  });
});

describe('activateFleetWatcher controller', () => {
  it('focuses an existing running watcher thread without creating a duplicate', async () => {
    const existing = makeThread({ threadId: 'watcher-live', state: 'running' });
    const { calls, client } = makeStubClient({
      listThreads: vi.fn(async () => ({ version: 2, threads: [existing] })),
    });
    const onFocusThread = vi.fn();

    const result = await activateFleetWatcher(client, { onFocusThread });

    expect(result).toEqual({ status: 'focused', thread: existing });
    expect(onFocusThread).toHaveBeenCalledWith('watcher-live');
    expect(calls.createThread).not.toHaveBeenCalled();
    expect(calls.resumeThread).not.toHaveBeenCalled();
    expect(calls.submitPrompt).not.toHaveBeenCalled();
  });

  it('resumes a stopped watcher thread after restart without creating a second thread', async () => {
    const stopped = makeThread({ threadId: 'watcher-stopped', state: 'stopped' });
    const resumed = makeThread({ threadId: 'watcher-stopped', state: 'idle' });
    const { calls, client } = makeStubClient({
      listThreads: vi.fn(async () => ({ version: 3, threads: [stopped] })),
      resumeThread: vi.fn(async () => resumed),
    });
    const onFocusThread = vi.fn();

    const result = await activateFleetWatcher(client, { onFocusThread });

    expect(result).toEqual({ status: 'resumed', thread: resumed });
    expect(calls.resumeThread).toHaveBeenCalledWith('watcher-stopped');
    expect(onFocusThread).toHaveBeenCalledWith('watcher-stopped');
    expect(calls.createThread).not.toHaveBeenCalled();
  });

  it('blocks launch with a clear skill-missing status when the skill is not installed', async () => {
    const missingSkill: FleetWatcherSkillStatus = {
      installed: false,
      skillName: 'fleet-hardware-agent',
      installHint: 'Run scripts/install.sh --integration apexcode, then refresh.',
    };
    const { calls, client } = makeStubClient({
      checkFleetWatcherSkill: vi.fn(async () => missingSkill),
    });
    const onFocusThread = vi.fn();
    const onSkillStatus = vi.fn();

    const result = await activateFleetWatcher(client, { onFocusThread, onSkillStatus });

    expect(result).toEqual({ status: 'skill-missing', skillStatus: missingSkill });
    expect(onSkillStatus).toHaveBeenCalledWith(missingSkill);
    expect(calls.createThread).not.toHaveBeenCalled();
    expect(calls.submitPrompt).not.toHaveBeenCalled();
    expect(onFocusThread).not.toHaveBeenCalled();
  });

  it('prevents duplicate createThread calls on concurrent double-clicks', async () => {
    let releaseList!: (roster: ThreadRoster) => void;
    const listPromise = new Promise<ThreadRoster>((resolve) => {
      releaseList = resolve;
    });
    const { calls, client } = makeStubClient({
      listThreads: vi.fn(() => listPromise),
    });

    const first = activateFleetWatcher(client);
    const second = activateFleetWatcher(client);

    expect(await second).toEqual({ status: 'busy' });

    releaseList({ version: 1, threads: [] });
    const firstResult = await first;
    expect(firstResult.status).toBe('created');
    expect(calls.createThread).toHaveBeenCalledTimes(1);
    expect(calls.submitPrompt).toHaveBeenCalledTimes(1);
  });

  it('creates a new scratch agy neon medium thread with role and submits initial prompt', async () => {
    const created = makeThread({ threadId: 'watcher-created', state: 'starting' });
    const { calls, client } = makeStubClient({
      createThread: vi.fn(async () => created),
    });
    const onFocusThread = vi.fn();

    const result = await activateFleetWatcher(client, { onFocusThread });

    expect(result).toEqual({ status: 'created', thread: created });
    expect(calls.createThread).toHaveBeenCalledWith({
      workspaceId: '',
      scratch: true,
      harness: 'agy',
      model: 'gemini-4-neon',
      effort: 'medium',
      title: FLEET_WATCHER_TITLE,
      role: FLEET_WATCHER_ROLE,
    });
    expect(calls.submitPrompt).toHaveBeenCalledWith(
      'watcher-created',
      FLEET_WATCHER_PROMPT,
      [],
      'soft',
    );
    expect(onFocusThread).toHaveBeenCalledWith('watcher-created');
  });

  it('still focuses the created thread when submitPrompt fails', async () => {
    const created = makeThread({ threadId: 'watcher-prompt-err', state: 'idle' });
    const err = new Error('temporary transport error');
    const { client } = makeStubClient({
      createThread: vi.fn(async () => created),
      submitPrompt: vi.fn(async () => {
        throw err;
      }),
    });
    const onFocusThread = vi.fn();

    const result = await activateFleetWatcher(client, { onFocusThread });

    expect(result).toEqual({ status: 'created', thread: created, promptError: err });
    expect(onFocusThread).toHaveBeenCalledWith('watcher-prompt-err');
  });
});
