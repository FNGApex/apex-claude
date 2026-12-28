import { describe, expect, it } from 'vitest';
import {
  extractMessagePreview,
  formatMessageTimestamp,
  inferA2ASubtype,
  isOutgoingSwarmAgent,
  parseA2AMessageBlock,
  parseLegacyA2AEnvelope,
  parseSwarmSystemBlock,
} from './messages';
import type { A2AMessageBlock, SystemBlock } from './stream';

describe('isOutgoingSwarmAgent', () => {
  it('recognizes HITL/operator/user/human case-insensitively with whitespace', () => {
    expect(isOutgoingSwarmAgent('hitl')).toBe(true);
    expect(isOutgoingSwarmAgent(' HITL ')).toBe(true);
    expect(isOutgoingSwarmAgent('Operator')).toBe(true);
    expect(isOutgoingSwarmAgent('user')).toBe(true);
    expect(isOutgoingSwarmAgent('HUMAN')).toBe(true);
  });

  it('returns false for worker and orchestrator agent names', () => {
    expect(isOutgoingSwarmAgent('swarm-orch')).toBe(false);
    expect(isOutgoingSwarmAgent('w-bubbles-data')).toBe(false);
    expect(isOutgoingSwarmAgent('fo-feat-001')).toBe(false);
    expect(isOutgoingSwarmAgent('')).toBe(false);
  });
});

describe('inferA2ASubtype', () => {
  it('classifies worker, subagent, brief, report, and peer messages', () => {
    expect(inferA2ASubtype('Done', 'worker 001 (oauth)', 'All tests pass')).toBe('worker');
    expect(inferA2ASubtype('Brief', 'orchestrator', 'Worker brief: implement login')).toBe('worker');
    expect(inferA2ASubtype('Findings', 'subagent researcher', 'Found 3 callers')).toBe('subagent');
    expect(inferA2ASubtype('Launched thread t5', 'orchestrator', 'Please handle UI')).toBe('brief');
    expect(inferA2ASubtype('Task brief', 'orchestrator', 'Scope: events.go')).toBe('brief');
    expect(inferA2ASubtype('Completed phase 1', 'frontend', 'Checks green')).toBe('report');
    expect(inferA2ASubtype('Failed build', 'ci-check', 'exit 1')).toBe('report');
    expect(inferA2ASubtype('Report', 't2', 'Here is the status')).toBe('report');
    expect(inferA2ASubtype('API shape question', 'frontend', 'What does the worker endpoint return?')).toBe('peer');
  });
});

describe('parseA2AMessageBlock', () => {
  it('parses incoming block and infers subtype', () => {
    const block: A2AMessageBlock = {
      id: 'a2a:1',
      kind: 'a2a_message',
      from: 'worker 002 (ui)',
      fromThreadId: 't3',
      to: 'orchestrator',
      toThreadId: 't1',
      direction: 'incoming',
      summary: 'Completed header refactor',
      body: 'All checks passed.',
      collapsed: true,
      timestamp: '2026-12-28T14:00:00Z',
    };
    expect(parseA2AMessageBlock(block)).toEqual({
      from: 'worker 002 (ui)',
      fromThreadId: 't3',
      to: 'orchestrator',
      toThreadId: 't1',
      direction: 'incoming',
      subtype: 'worker',
      summary: 'Completed header refactor',
      body: 'All checks passed.',
      timestamp: '2026-12-28T14:00:00Z',
    });
  });

  it('parses outgoing block and falls back to derived summary when empty', () => {
    const block: A2AMessageBlock = {
      id: 'a2a:2',
      kind: 'a2a_message',
      from: '',
      fromThreadId: 't1',
      to: 'peer-backend',
      direction: 'outgoing',
      summary: '   ',
      body: 'First line summary\nSecond line details',
      collapsed: true,
    };
    const parsed = parseA2AMessageBlock(block);
    expect(parsed.direction).toBe('outgoing');
    expect(parsed.from).toBe('t1');
    expect(parsed.to).toBe('peer-backend');
    expect(parsed.summary).toBe('First line summary');
    expect(parsed.subtype).toBe('peer');
  });
});

describe('parseLegacyA2AEnvelope', () => {
  it('parses [A2A message from ... (threadId: ...)] with Summary and body', () => {
    const raw =
      '[A2A message from worker 001 (oauth) (threadId: t42)]\nSummary: OAuth complete\n\nAll tests pass.\nCommit abc123.';
    expect(parseLegacyA2AEnvelope(raw, '2026-12-28T12:00:00Z')).toEqual({
      from: 'worker 001 (oauth)',
      fromThreadId: 't42',
      direction: 'incoming',
      subtype: 'worker',
      summary: 'OAuth complete',
      body: 'All tests pass.\nCommit abc123.',
      timestamp: '2026-12-28T12:00:00Z',
    });
  });

  it('parses [A2A message from <label>] without threadId or Summary', () => {
    const raw = '[A2A message from peer-a]\n\nCan you check the API schema?';
    const parsed = parseLegacyA2AEnvelope(raw);
    expect(parsed).toMatchObject({
      from: 'peer-a',
      direction: 'incoming',
      subtype: 'peer',
      summary: 'Can you check the API schema?',
      body: 'Can you check the API schema?',
    });
    expect(parsed?.fromThreadId).toBeUndefined();
  });

  it('parses [ApexCode message from ...] in both multiline and inline colon forms', () => {
    const multi =
      '[ApexCode message from orchestrator (threadId: t1)]\nSummary: Task brief\n\nBuild messages.ts';
    expect(parseLegacyA2AEnvelope(multi)).toMatchObject({
      from: 'orchestrator',
      fromThreadId: 't1',
      direction: 'incoming',
      subtype: 'brief',
      summary: 'Task brief',
      body: 'Build messages.ts',
    });

    const inline = '[ApexCode message from frontend]: Ready for review';
    expect(parseLegacyA2AEnvelope(inline)).toMatchObject({
      from: 'frontend',
      direction: 'incoming',
      subtype: 'peer',
      summary: 'Ready for review',
      body: 'Ready for review',
    });
  });

  it('parses [ApexCode subagent ...] and [ApexCode subagent report ...]', () => {
    const report = '[ApexCode subagent report from researcher]: Found root cause\nLine 42 has a race.';
    expect(parseLegacyA2AEnvelope(report)).toMatchObject({
      from: 'researcher',
      direction: 'incoming',
      subtype: 'subagent',
      summary: 'Found root cause',
      body: 'Line 42 has a race.',
    });

    const bareReport = '[ApexCode subagent report]\nSummary: Finished audit\n\nNo issues found.';
    expect(parseLegacyA2AEnvelope(bareReport)).toMatchObject({
      from: 'subagent',
      direction: 'incoming',
      subtype: 'subagent',
      summary: 'Finished audit',
      body: 'No issues found.',
    });

    const named = '[ApexCode subagent tester (threadId: sub-9)]\nRan 120 specs.';
    expect(parseLegacyA2AEnvelope(named)).toMatchObject({
      from: 'tester',
      fromThreadId: 'sub-9',
      direction: 'incoming',
      subtype: 'subagent',
      summary: 'Ran 120 specs.',
      body: 'Ran 120 specs.',
    });
  });

  it('returns null for ordinary user prompts that start with brackets', () => {
    expect(parseLegacyA2AEnvelope('[BUG] Login button is broken')).toBeNull();
    expect(parseLegacyA2AEnvelope('[WIP] refactor sidebar')).toBeNull();
    expect(parseLegacyA2AEnvelope('[A2A] just mentioning A2A')).toBeNull();
    expect(parseLegacyA2AEnvelope('[ApexCode] settings question')).toBeNull();
    expect(parseLegacyA2AEnvelope('Plain message mentioning [A2A message from foo]')).toBeNull();
  });
});

describe('parseSwarmSystemBlock', () => {
  it('prefers structured block.swarm metadata when present', () => {
    const block: SystemBlock = {
      id: 'sys:1',
      kind: 'system',
      level: 'info',
      message: 'Swarm swarm-1 [update from swarm-orch]: Phase 1 done',
      timestamp: '2026-12-28T14:10:00Z',
      swarm: {
        swarmId: 'swarm-1',
        from: 'swarm-orch',
        kind: 'update',
        featureId: 'feat-001',
        summary: 'Phase 1 done',
        body: 'Full **markdown** details here.',
      },
    };
    expect(parseSwarmSystemBlock(block)).toEqual({
      swarmId: 'swarm-1',
      from: 'swarm-orch',
      kind: 'update',
      featureId: 'feat-001',
      summary: 'Phase 1 done',
      body: 'Full **markdown** details here.',
      direction: 'incoming',
      timestamp: '2026-12-28T14:10:00Z',
    });
  });

  it('marks outgoing direction for HITL/operator senders in structured metadata', () => {
    const block: SystemBlock = {
      id: 'sys:2',
      kind: 'system',
      level: 'info',
      message: 'Swarm swarm-1 [reply from hitl]: Approved',
      swarm: {
        swarmId: 'swarm-1',
        from: 'hitl',
        kind: 'reply',
        summary: 'Approved',
      },
    };
    expect(parseSwarmSystemBlock(block)).toMatchObject({
      direction: 'outgoing',
      from: 'hitl',
      summary: 'Approved',
      body: '',
    });
  });

  it('parses legacy Swarm <id> [<kind> from <from>]: <label> format including multiline body', () => {
    const single: SystemBlock = {
      id: 'sys:3',
      kind: 'system',
      level: 'info',
      message: 'Swarm swarm-mock-1 [update from swarm-orch]: Checkpoint ready',
      timestamp: '2026-12-28T14:11:00Z',
    };
    expect(parseSwarmSystemBlock(single)).toEqual({
      swarmId: 'swarm-mock-1',
      from: 'swarm-orch',
      kind: 'update',
      summary: 'Checkpoint ready',
      body: '',
      direction: 'incoming',
      timestamp: '2026-12-28T14:11:00Z',
    });

    const multi: SystemBlock = {
      id: 'sys:4',
      kind: 'system',
      level: 'info',
      message: 'Swarm swarm-2 [blocked from w-ui]: Need decision\n\nOption A or Option B?',
    };
    expect(parseSwarmSystemBlock(multi)).toEqual({
      swarmId: 'swarm-2',
      from: 'w-ui',
      kind: 'blocked',
      summary: 'Need decision',
      body: 'Option A or Option B?',
      direction: 'incoming',
    });
  });

  it('parses legacy [Swarm ...]: <label> variants', () => {
    expect(
      parseSwarmSystemBlock({
        id: 'sys:5',
        kind: 'system',
        level: 'info',
        message: '[Swarm swarm-9 update from operator]: Resume work',
      }),
    ).toEqual({
      swarmId: 'swarm-9',
      kind: 'update',
      from: 'operator',
      summary: 'Resume work',
      body: '',
      direction: 'outgoing',
    });

    expect(
      parseSwarmSystemBlock({
        id: 'sys:6',
        kind: 'system',
        level: 'info',
        message: '[Swarm blocked from fo-feat-001]: Waiting on review\nPR ready.',
      }),
    ).toEqual({
      kind: 'blocked',
      from: 'fo-feat-001',
      summary: 'Waiting on review',
      body: 'PR ready.',
      direction: 'incoming',
    });

    expect(
      parseSwarmSystemBlock({
        id: 'sys:7',
        kind: 'system',
        level: 'info',
        message: '[Swarm]: Generic notice',
      }),
    ).toEqual({
      from: 'swarm',
      summary: 'Generic notice',
      body: '',
      direction: 'incoming',
    });
  });

  it('does not match ordinary system logs', () => {
    const logs = [
      'sandbox active: seatbelt',
      'recovering session (attempt 1/3)',
      'turn cancelled',
      '[info] swarm started',
      'Swarm status: idle',
      '[SwarmNote] unrelated tag',
    ];
    for (const [i, message] of logs.entries()) {
      expect(
        parseSwarmSystemBlock({
          id: `sys:log:${i}`,
          kind: 'system',
          level: 'info',
          message,
        }),
      ).toBeNull();
    }
  });
});

describe('extractMessagePreview', () => {
  it('strips basic markdown and collapses whitespace', () => {
    const md = '## Header\n- Check **bold** and `code` with [docs](https://example.com)\n> quote';
    expect(extractMessagePreview(md)).toBe('Header Check bold and code with docs quote');
  });

  it('truncates long strings to maxLen with ellipsis', () => {
    const long = 'a'.repeat(150);
    const preview = extractMessagePreview(long);
    expect(Array.from(preview).length).toBe(120);
    expect(preview.endsWith('…')).toBe(true);

    const short = extractMessagePreview('hello world from preview', 10);
    expect(short).toBe('hello wor…');
  });

  it('handles empty or whitespace-only text', () => {
    expect(extractMessagePreview('')).toBe('');
    expect(extractMessagePreview('   \n\t  ')).toBe('');
  });
});

describe('formatMessageTimestamp', () => {
  it('returns empty string for undefined, empty, or whitespace inputs', () => {
    expect(formatMessageTimestamp(undefined)).toBe('');
    expect(formatMessageTimestamp('')).toBe('');
    expect(formatMessageTimestamp('   \n\t  ')).toBe('');
  });

  it('keeps compact HH:MM and H:MM:SS times verbatim after trimming', () => {
    expect(formatMessageTimestamp('14:05')).toBe('14:05');
    expect(formatMessageTimestamp('9:05:12')).toBe('9:05:12');
    expect(formatMessageTimestamp('  08:30  ')).toBe('08:30');
  });

  it('formats ISO timestamps as 24-hour HH:MM matching toLocaleTimeString', () => {
    const iso = '2026-12-28T14:05:00Z';
    const expected = new Date(iso).toLocaleTimeString([], {
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    });
    expect(formatMessageTimestamp(iso)).toBe(expected);
  });

  it('returns invalid or unparseable strings verbatim after trimming', () => {
    expect(formatMessageTimestamp('not-a-time')).toBe('not-a-time');
    expect(formatMessageTimestamp('  2026-99-99  ')).toBe('2026-99-99');
  });
});
