import { render } from 'svelte/server';
import { describe, expect, it, vi } from 'vitest';
import { createMemoryClient, type BackendClient } from './backend';
import FleetBranchSync from './FleetBranchSync.svelte';
import SwarmFleetPlacementPanel from './SwarmFleetPlacementPanel.svelte';
import {
  FLEET_PREVIEW_DISCLAIMER,
  buildPlacementRequest,
  fleetLaunchRepo,
  fleetMismatchPush,
  createAutoFleetSwarm,
  createPlacementPreviewLoader,
  type PlacementPreviewState,
} from './swarmLaunch';
import type { ApexSwarmSnapshot, PlacementDecision } from './types';

function renderPanel(props: {
  initialDecision?: PlacementDecision | null;
  initialError?: string;
  initialCreated?: ApexSwarmSnapshot | null;
  initialRepoPath?: string;
  revision?: number;
  disabled?: boolean;
}) {
  return render(SwarmFleetPlacementPanel, {
    props: {
      client: createMemoryClient(),
      revision: props.revision ?? 0,
      disabled: props.disabled ?? false,
      onCreated: () => {},
      initialDecision: props.initialDecision,
      initialError: props.initialError,
      initialCreated: props.initialCreated,
      initialRepoPath: props.initialRepoPath,
    },
  }).body;
}

describe('SwarmFleetPlacementPanel', () => {
  const sampleDecision: PlacementDecision = {
    selectedHostId: 'linux-node',
    selectedHostName: 'Linux Build Node',
    workloadClass: 'cpu_heavy',
    score: 88.4,
    reason: 'highest idle CPU slots and Linux preference',
    fallbackUsed: true,
    candidates: [
      {
        hostId: 'linux-node',
        name: 'Linux Build Node',
        eligible: true,
        score: 88.4,
        availableSlots: 4,
      },
      {
        hostId: 'local',
        name: 'Local Machine',
        eligible: false,
        score: 0,
        availableSlots: 0,
        rejectReason: 'auto-routing disabled in host preferences',
      },
    ],
  };

  it('calls client.selectFleetHost on mount and when workload class, harness, or revision changes', async () => {
    const decisions: PlacementDecision[] = [
      { ...sampleDecision, workloadClass: 'linux_dev', score: 90 },
      { ...sampleDecision, workloadClass: 'gpu_cuda', score: 95 },
      { ...sampleDecision, workloadClass: 'gpu_cuda', score: 82 },
      { ...sampleDecision, workloadClass: 'windows_only', score: 70 },
    ];
    let idx = 0;
    const selectFleetHost = vi.fn(async () => decisions[idx++]);
    const states: PlacementPreviewState[] = [];

    // Simulates the component $effect lifecycle on mount + input/revision updates
    const runEffect = async (
      workloadClass: '' | 'gpu_cuda' | 'windows_only',
      harness: string,
      _revision: number,
    ) => {
      const loader = createPlacementPreviewLoader(
        { selectFleetHost },
        (state) => states.push(state),
      );
      await loader.query(workloadClass, harness);
      loader.stop();
    };

    // Initial mount (Auto / Linux Dev, Host default, revision 0)
    await runEffect('', '', 0);
    // Workload class change -> gpu_cuda
    await runEffect('gpu_cuda', '', 0);
    // Harness change -> codex
    await runEffect('gpu_cuda', 'codex', 0);
    // Revision bump (hosts/preferences refreshed) + windows_only
    await runEffect('windows_only', 'codex', 1);

    expect(selectFleetHost.mock.calls).toEqual([
      [{}],
      [{ workloadClass: 'gpu_cuda' }],
      [{ workloadClass: 'gpu_cuda', requiredHarness: 'codex' }],
      [{ workloadClass: 'windows_only', requiredHarness: 'codex' }],
    ]);
    const settled = states.filter((s) => !s.loading).map((s) => s.decision?.score);
    expect(settled).toEqual([90, 95, 82, 70]);
  });

  it('ignores stale selectFleetHost responses after stop or newer query', async () => {
    let resolveFirst!: (decision: PlacementDecision) => void;
    const firstPromise = new Promise<PlacementDecision>((resolve) => {
      resolveFirst = resolve;
    });
    const secondDecision: PlacementDecision = {
      ...sampleDecision,
      selectedHostId: 'fast-node',
      selectedHostName: 'Fast Node',
      score: 99,
    };
    const selectFleetHost = vi
      .fn<BackendClient['selectFleetHost']>()
      .mockReturnValueOnce(firstPromise)
      .mockResolvedValueOnce(secondDecision);

    let latest: PlacementPreviewState | null = null;
    const loader = createPlacementPreviewLoader({ selectFleetHost }, (state) => {
      latest = state;
    });

    const first = loader.query('cpu_heavy', '');
    await loader.query('gpu_cuda', 'codex');
    resolveFirst({ ...sampleDecision, selectedHostId: 'stale-node', score: 12 });
    await first;

    expect(latest).toEqual({
      loading: false,
      decision: secondDecision,
      error: '',
    });
    loader.stop();
  });

  it('renders selected host, score, fallback badge, candidate reject reasons, and preview disclaimer', () => {
    const html = renderPanel({ initialDecision: sampleDecision });

    expect(html).toContain('Auto (Fleet) Placement');
    expect(html).toContain('Auto / Linux Dev');
    expect(html).toContain('CPU Heavy');
    expect(html).toContain('RAM Heavy');
    expect(html).toContain('GPU / CUDA');
    expect(html).toContain('General');
    expect(html).toContain('Windows Only');
    expect(html).toContain('Linux Build Node');
    expect(html).toContain('Score 88.4');
    expect(html).toContain('Fallback');
    expect(html).toContain('highest idle CPU slots and Linux preference');
    expect(html).toContain('Local Machine');
    expect(html).toContain('Rejected');
    expect(html).toContain('auto-routing disabled in host preferences');
    expect(html).toContain(FLEET_PREVIEW_DISCLAIMER);
    expect(html).toContain('Create &amp; Attach (Auto Fleet)');
  });

  it('distinguishes Linux Dev fallback from strict Linux placement', () => {
    const html = renderPanel({});
    expect(html).toContain('Linux Dev (local Windows fallback)');
    expect(html).toContain('Linux Only (no Windows fallback)');
    expect(buildPlacementRequest('linux_dev', '')).toEqual({ workloadClass: 'linux_dev', allowLocalFallback: true });
    expect(buildPlacementRequest('linux_only', '')).toEqual({ workloadClass: 'linux_only', allowLocalFallback: false });
  });

  it('keeps ordinary host launches unchanged and requires a local path to opt in', () => {
    expect(fleetLaunchRepo(' /host/repo ', false)).toStrictEqual({ repoPaths: ['/host/repo'] });
    expect(fleetLaunchRepo('')).toStrictEqual({ repoPaths: undefined });
    expect(fleetLaunchRepo(' /local/repo ', true)).toStrictEqual({ repoPaths: ['/local/repo'], syncBranch: true });
    expect(() => fleetLaunchRepo(' ', true)).toThrow('local repository');
    expect(renderPanel({})).toContain('Push the current branch to quarantine before remote launch');
  });

  it('offers explicit push and fetch for a paired host, with no implicit branch', () => {
    const html = render(FleetBranchSync, {
      props: { client: createMemoryClient(), hostId: 'node' },
    }).body;
    expect(html).toContain('Local repo path');
    expect(html).toContain('Branch');
    expect(html).toContain('Push Branch to Host');
    expect(html).toContain('Fetch Branch from Host');
    expect(html).toContain('quarantine ref');
    expect(html).toContain('restart apex-swarmd on the host');
    expect(html).toContain('--repo');
    expect(html.match(/<button[^>]*disabled/g)).toHaveLength(2);
  });

  const mismatch = {
    swarmId: 'created', hostId: 'node', repoPaths: ['/remote/repo'],
    placement: {
      hostPolicy: 'auto', selectedHostId: 'node', commitsMatch: false,
      localHeadCommit: 'a'.repeat(40), remoteHeadCommit: 'b'.repeat(40), remoteBranch: 'other',
    },
  } as ApexSwarmSnapshot;
  const launch = { title: 'Test', repoPath: ' /local/repo ', workloadClass: 'linux_dev' as const, harness: '' };

  it('keeps a mismatch visible before attaching and pins the local launch path and HEAD', async () => {
    const createSwarmOnHost = vi.fn<BackendClient['createSwarmOnHost']>().mockResolvedValue(mismatch);
    const attach = vi.fn();
    const created = await createAutoFleetSwarm({ createSwarmOnHost }, launch, attach);
    expect(createSwarmOnHost.mock.calls[0][1]).not.toHaveProperty('syncBranch');
    expect(attach).not.toHaveBeenCalled();
    expect(fleetMismatchPush(created, launch)).toStrictEqual({
      direction: 'push', hostId: 'node', repoPath: '/local/repo', expectedCommit: 'a'.repeat(40), expectedSwarmId: 'created',
    });
    expect(fleetMismatchPush({ ...created, swarmId: '' }, launch)).toBeNull();
    const html = renderPanel({ initialCreated: created, initialRepoPath: launch.repoPath });
    expect(html).toContain('Sync Branch to Host');
    expect(html).toContain('Attach to Created Swarm');
    expect(html).toContain('Sync leaves its starting commit unchanged');
    expect(html).toContain('/local/repo');
    expect(html).not.toContain('/remote/repo');
    expect(html).not.toContain('Fetch Branch');
    expect(renderPanel({ initialCreated: created })).not.toContain('Sync Branch to Host');
    for (const invalid of [{ commitsMatch: true }, { commitsMatch: undefined }, { selectedHostId: 'local' },
      { selectedHostId: 'different' }, { localHeadCommit: '' }, { hostPolicy: 'local' }]) {
      expect(fleetMismatchPush({ ...created, placement: { ...created.placement, ...invalid } }, launch)).toBeNull();
    }
  });

  it('opts in only with a local repository and avoids a redundant push after pre-launch sync', async () => {
    const createSwarmOnHost = vi.fn<BackendClient['createSwarmOnHost']>().mockResolvedValue(mismatch);
    const attach = vi.fn();
    const input = { ...launch, syncBranch: true };
    await expect(createAutoFleetSwarm({ createSwarmOnHost }, { ...input, repoPath: ' ' }, attach))
      .rejects.toThrow('local repository');
    expect(createSwarmOnHost).not.toHaveBeenCalled();
    await createAutoFleetSwarm({ createSwarmOnHost }, input, attach);
    expect(createSwarmOnHost).toHaveBeenCalledWith('auto', expect.objectContaining({
      syncBranch: true, repoPaths: ['/local/repo'], workloadClass: 'linux_dev',
    }));
    expect(attach).toHaveBeenCalledWith('node', mismatch);
    expect(fleetMismatchPush(mismatch, input)).toBeNull();
  });

  it('renders No eligible host when decision has no selectedHostId', () => {
    const html = renderPanel({
      initialDecision: {
        selectedHostId: '',
        selectedHostName: '',
        workloadClass: 'gpu_cuda',
        score: 0,
        reason: 'no hosts satisfy GPU requirements',
        fallbackUsed: false,
        candidates: [],
      },
    });

    expect(html).toContain('No eligible host');
    expect(html).toContain('no hosts satisfy GPU requirements');
    expect(html).toContain(FLEET_PREVIEW_DISCLAIMER);
  });

  it('escapes hostile HTML strings in host names, reasons, and repoSyncNote as plain text', () => {
    const hostile = '<img src=x onerror="alert(1)"><script>evil()</script>';
    const html = renderPanel({
      initialDecision: {
        selectedHostId: 'host-x',
        selectedHostName: hostile,
        workloadClass: 'linux_dev',
        score: 77,
        reason: `Reason ${hostile}`,
        fallbackUsed: false,
        candidates: [
          {
            hostId: 'host-x',
            name: hostile,
            eligible: false,
            score: 0,
            availableSlots: 0,
            rejectReason: `Rejected ${hostile}`,
          },
        ],
      },
      initialCreated: {
        swarmId: 'sw-1',
        title: 'Test',
        backend: 'apex-swarmd',
        hostId: 'host-x',
        hostName: hostile,
        repoPaths: [],
        live: true,
        elastic: true,
        workingCount: 0,
        waitingCount: 0,
        stoppedCount: 0,
        killedCount: 0,
        postCount: 0,
        members: [],
        posts: [],
        features: [],
        mergeQueue: [],
        pendingHitlCount: 0,
        reflectionCount: 0,
        placement: {
          hostPolicy: 'auto',
          selectedHostId: 'host-x',
          selectedHostName: hostile,
          reason: `Placed ${hostile}`,
          repoSyncNote: `Sync ${hostile}`,
        },
      },
    });

    expect(html).not.toContain('<img src=x');
    expect(html).not.toContain('<script>evil()');
    expect(html).toContain('&lt;img src=x onerror="alert(1)">');
    expect(html).toContain('&lt;script>evil()&lt;/script>');
  });

  it('submits auto placement request and calls onCreated with the winning hostId', async () => {
    const createdSnapshot = {
      swarmId: 'sw-auto-9',
      title: 'Fleet Build',
      hostId: 'linux-node',
      hostName: 'Linux Build Node',
      placement: {
        hostPolicy: 'auto',
        selectedHostId: 'linux-node',
        selectedHostName: 'Linux Build Node',
        workloadClass: 'cpu_heavy',
        reason: 'selected Linux Build Node',
        repoSyncNote: 'Remote branch matches local HEAD',
      },
    } as ApexSwarmSnapshot;

    const createSwarmOnHost = vi.fn(async () => createdSnapshot);
    const onCreated = vi.fn(async () => {});

    const result = await createAutoFleetSwarm(
      { createSwarmOnHost },
      {
        title: '  Fleet Build  ',
        repoPath: '  /work/repo  ',
        workloadClass: 'cpu_heavy',
        harness: 'codex',
      },
      onCreated,
    );

    expect(createSwarmOnHost).toHaveBeenCalledWith('auto', {
      title: 'Fleet Build',
      repoPaths: ['/work/repo'],
      preferredHarness: 'codex',
      hostPolicy: 'auto',
      workloadClass: 'cpu_heavy',
    });
    expect(onCreated).toHaveBeenCalledWith('linux-node', createdSnapshot);
    expect(result).toBe(createdSnapshot);

    // Falls back to 'local' when snapshot omits hostId
    const fallbackSnap = { ...createdSnapshot, hostId: '' };
    createSwarmOnHost.mockResolvedValueOnce(fallbackSnap);
    await createAutoFleetSwarm(
      { createSwarmOnHost },
      {
        title: 'Default Repo',
        repoPath: '',
        workloadClass: '',
        harness: '',
      },
      onCreated,
    );
    expect(createSwarmOnHost).toHaveBeenLastCalledWith('auto', {
      title: 'Default Repo',
      repoPaths: undefined,
      preferredHarness: undefined,
      hostPolicy: 'auto',
      workloadClass: undefined,
    });
    expect(onCreated).toHaveBeenLastCalledWith('local', fallbackSnap);
  });
});
