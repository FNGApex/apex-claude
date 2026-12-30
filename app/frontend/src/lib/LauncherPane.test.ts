import { readFileSync } from 'node:fs';
import { render } from 'svelte/server';
import { describe, expect, it } from 'vitest';
import LauncherPane from './LauncherPane.svelte';
import { createInitialThreadsState } from './threads';

const HARNESSES = ['agy', 'claude', 'codex', 'grok', 'vibe'];

function renderLauncher(harness: string): string {
  return render(LauncherPane, {
    props: {
      paneId: 'p-1',
      workspaces: [],
      activeWorkspaceId: '',
      threads: createInitialThreadsState(),
      agents: [{ id: harness, name: harness, available: true }],
      defaultHarness: harness,
      onQuickLaunchInPane: async () => {},
      onSelectWorkspace: () => {},
    } as never,
  }).body;
}

// The project has no DOM test environment, so the click and submit logic is covered in
// swarmLaunch.test.ts and the wiring is checked against the component source.
const launcher = readFileSync(new URL('./LauncherPane.svelte', import.meta.url), 'utf8');
const shell = readFileSync(new URL('./MainShell.svelte', import.meta.url), 'utf8');

describe('LauncherPane swarm', () => {
  it.each(HARNESSES)('offers the persistent swarm button on %s', (harness) => {
    const body = renderLauncher(harness);
    expect(body).toContain('Launch with a persistent cross-ACP swarm (apex-swarmd)');
    expect(body).not.toContain('Antigravity /swarm');
  });

  it('never switches harness or builds a native /swarm prompt', () => {
    expect(launcher).not.toMatch(/buildAgySwarmCommand|selectedHarness = 'agy';/);
    expect(launcher).toContain('swarm: swarmEnabled || undefined');
  });

  it('routes a swarm launch from the shell to apex-swarmd', () => {
    expect(shell).toContain('harnessInitialPrompt(opts)');
    expect(shell).toContain('if (opts.swarm) void launchThreadSwarm(paneId, info, opts);');
    expect(shell).not.toMatch(/AgySwarm|agySwarm/);
  });
});
