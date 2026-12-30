import { render } from 'svelte/server';
import { describe, expect, it, vi } from 'vitest';
import { createMockEnvAdapter, createWailsBackend, SWARM_METHODS } from './backend';
import { pollFleetTelemetry } from './swarm';
import SwarmHostHardwareCard from './SwarmHostHardwareCard.svelte';
import type { FleetHostTelemetry, FleetTelemetrySnapshot } from './types';

function card(host: FleetHostTelemetry) {
  return render(SwarmHostHardwareCard, {
    props: { host, name: host.name, disabled: false, loading: false, save: async () => {} },
  }).body;
}

describe('fleet hardware', () => {
  const local = { hostId: 'local', name: 'Local', reachable: true };

  it('keeps missing metrics distinct from measured zeros across the bridge and card', async () => {
    const adapter = createMockEnvAdapter();
    const call = vi.spyOn(adapter, 'callByName').mockResolvedValue({ hosts: [{
      ...local,
      hardware: { os: 'linux', shell: 'bash', cpuCores: 8, cpuScore: 84, ramTotalGb: 32 },
      watchdog: {
        cpuPercent: null, diskFreeGb: 0,
        gpus: [{ index: 0, name: 'GPU', vramFreeMb: 2048, vramTotalMb: 4096, utilPct: 0, tempC: null }],
        slots: [{ class: 'cpu_heavy', available: 0, max: 2, pressure: 'busy' }],
        topProcesses: [{ pid: 8, name: 'compile', gpuMemMb: 24 }],
      },
    }] });
    const { hosts } = await createWailsBackend(adapter).getFleetTelemetry();
    expect(call).toHaveBeenCalledWith(SWARM_METHODS.getFleetTelemetry);
    expect(hosts[0].watchdog?.topProcesses?.[0].gpuMemMb).toBe(24);
    const html = card(hosts[0]);
    for (const part of ['Linux · bash', '8 cores', 'CPU —', 'score 84', 'RAM —/32',
      'Disk 0 GB', '2/4 GB VRAM free · 0% · —', 'cpu_heavy', '0/2']) {
      expect(html).toContain(part);
    }
    expect(html).not.toContain('0°C');
  });

  it('does not reuse profile utilization when a live GPU sample is missing', () => {
    const html = card({
      ...local, hardware: { gpus: [{ index: 0, name: 'GPU', vramTotalMb: 4096, utilPct: 88, tempC: 91 }] },
      watchdog: { gpus: [] },
    });
    expect(html).toContain('4 GB VRAM · Live readings unavailable');
    expect(html).not.toContain('88%');
    expect(html).not.toContain('91°C');
  });

  it('distinguishes legacy hosts from cached unreachable hosts', () => {
    expect(card(local)).toContain('Update this host');
    const html = card({ ...local, reachable: false, lastSeenAt: '2026-01-01T00:00:00Z' });
    expect(html).toContain('Unreachable · Last data');
    expect(html).not.toContain('Last data unknown');
    expect(html).not.toContain('Update this host');
  });

  it('round trips global and per-host preferences through the mock bridge', async () => {
    const adapter = createMockEnvAdapter();
    const call = vi.spyOn(adapter, 'callByName');
    const client = createWailsBackend(adapter);
    expect(await client.getFleetPreferences()).toEqual({ preferLinux: true, hosts: {} });
    const prefs = { tags: ['dev'], maxCpuHeavySlots: 1, maxAgentSlots: 3, cpuWeight: 0.8, autoRouteDisabled: true };
    const updated = await client.updateSwarmHostHardwarePrefs('local', prefs);
    expect(call).toHaveBeenCalledWith(SWARM_METHODS.updateSwarmHostHardwarePrefs, 'local', prefs);
    await client.setFleetPreferences({ ...updated, preferLinux: false });
    expect(await client.getFleetPreferences()).toEqual({ preferLinux: false, hosts: { local: prefs } });
  });

  it('retries failures without overlapping polls and ignores results after cleanup', async () => {
    vi.useFakeTimers();
    try {
      let resolve!: (data: FleetTelemetrySnapshot) => void;
      const pending = new Promise<FleetTelemetrySnapshot>(done => { resolve = done; });
      const getFleetTelemetry = vi.fn().mockRejectedValueOnce(new Error()).mockReturnValue(pending);
      const receive = vi.fn();
      const failed = vi.fn();
      const stop = pollFleetTelemetry({ getFleetTelemetry }, receive, failed);
      await vi.advanceTimersByTimeAsync(20000);
      expect(failed).toHaveBeenCalledOnce();
      expect(getFleetTelemetry).toHaveBeenCalledTimes(2);
      stop();
      resolve({ hosts: [] });
      await vi.advanceTimersByTimeAsync(10000);
      expect(receive).not.toHaveBeenCalled();
      expect(getFleetTelemetry).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });
});
