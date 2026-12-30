import { describe, expect, it } from 'vitest';
import {
  formatUsageWindowLine,
  headroomToRemainingPct,
  isCostUnknown,
  isUsageUnavailable,
  missingUsageText,
  pickTightestUsageWindow,
  remainingToneClass,
  utilizationToRemainingPct,
} from './providerUsage';
import type { AccountUsage, UsageWindow } from './types';

function makeAccount(overrides: Partial<AccountUsage> = {}): AccountUsage {
  return {
    harness: 'claude',
    accountId: 'acc-1',
    modelFamily: '*',
    inputTokens: 0,
    outputTokens: 0,
    totalTokens: 0,
    costUsd: 0,
    turnCount: 0,
    headroom: 1,
    status: 'healthy',
    ...overrides,
  };
}

describe('providers without a usage endpoint', () => {
  it('says that usage is unavailable instead of showing a healthy account', () => {
    expect(missingUsageText('grok')).toMatch(/^Usage unavailable/);
    expect(missingUsageText('vibe')).toMatch(/^Usage unavailable/);
    expect(missingUsageText('claude')).toBe('No live 5h or weekly window reported yet');

    expect(isUsageUnavailable({ harness: 'grok', status: 'healthy' })).toBe(true);
    expect(isUsageUnavailable({ harness: 'vibe', status: 'healthy', windows: [] })).toBe(true);
    expect(isUsageUnavailable({ harness: 'grok', status: 'cooldown' })).toBe(false);
    expect(isUsageUnavailable({ harness: 'claude', status: 'healthy' })).toBe(false);
    const month = { name: 'month', utilization: 0.4, source: 'agent' };
    expect(isUsageUnavailable({ harness: 'vibe', status: 'healthy', windows: [month] })).toBe(false);
  });

  it('does not show a model without a published price as free', () => {
    const row = { harnessId: 'grok', totalTokens: 1200, estimatedCostUsd: 0 };
    expect(isCostUnknown(row)).toBe(true);
    expect(isCostUnknown({ ...row, estimatedCostUsd: 0.01 })).toBe(false);
    expect(isCostUnknown({ ...row, totalTokens: 0 })).toBe(false);
    expect(isCostUnknown({ ...row, harnessId: 'claude' })).toBe(false);
  });
});

describe('utilizationToRemainingPct', () => {
  const cases: Array<[number, number]> = [
    [0, 100],
    [0.004, 100],
    [0.005, 100],
    [0.01, 99],
    [0.445, 55],
    [0.5, 50],
    [0.555, 44],
    [0.99, 1],
    [0.995, 1],
    [1, 0],
    [-0.5, 100],
    [1.5, 0],
    [Number.NaN, 0],
    [Number.POSITIVE_INFINITY, 0],
    [Number.NEGATIVE_INFINITY, 0],
  ];

  it('clamps, rounds, handles non-finite inputs safely, and preserves left + used === 100', () => {
    for (const [input, expectedLeft] of cases) {
      const left = utilizationToRemainingPct(input);
      expect(left).toBe(expectedLeft);
      expect(Number.isInteger(left)).toBe(true);
      expect(left).toBeGreaterThanOrEqual(0);
      expect(left).toBeLessThanOrEqual(100);
      const used = 100 - left;
      expect(left + used).toBe(100);
    }
  });
});

describe('remainingToneClass', () => {
  it('enforces exact fuel-gauge tone boundaries and cooldown precedence', () => {
    expect(remainingToneClass(10, false)).toBe('tone-err');
    expect(remainingToneClass(11, false)).toBe('tone-warn');
    expect(remainingToneClass(30, false)).toBe('tone-warn');
    expect(remainingToneClass(31, false)).toBe('tone-ok');
    expect(remainingToneClass(0, false)).toBe('tone-err');
    expect(remainingToneClass(100, false)).toBe('tone-ok');
    expect(remainingToneClass(null, false)).toBe('tone-none');
    expect(remainingToneClass(null, true)).toBe('tone-err');
    expect(remainingToneClass(100, true)).toBe('tone-err');
    expect(remainingToneClass(Number.NaN, false)).toBe('tone-none');
    expect(remainingToneClass(Number.POSITIVE_INFINITY, false)).toBe('tone-none');
  });
});

describe('pickTightestUsageWindow', () => {
  it('picks the highest utilization (least remaining) window and prefers wildcard over family buckets', () => {
    const familyTight: UsageWindow = { name: '5h', utilization: 0.92, source: 'oauth' };
    const familyLoose: UsageWindow = { name: '5h', utilization: 0.25, source: 'oauth' };
    const wildcardLoose: UsageWindow = { name: '5h', utilization: 0.3, source: 'oauth' };
    const wildcardTight: UsageWindow = { name: 'five_hour', utilization: 0.65, source: 'oauth' };

    const onlyFamily = [
      makeAccount({ modelFamily: 'sonnet', windows: [familyLoose] }),
      makeAccount({ modelFamily: 'opus', windows: [familyTight] }),
    ];
    expect(pickTightestUsageWindow(onlyFamily, ['5h', 'five_hour'])).toBe(familyTight);

    const withWildcard = [
      ...onlyFamily,
      makeAccount({ modelFamily: '*', windows: [wildcardLoose] }),
      makeAccount({ modelFamily: '*', windows: [wildcardTight] }),
    ];
    expect(pickTightestUsageWindow(withWildcard, ['5h', 'five_hour'])).toBe(wildcardTight);
  });

  it('returns null when no matching window exists', () => {
    expect(pickTightestUsageWindow([], ['5h'])).toBeNull();
    expect(
      pickTightestUsageWindow([makeAccount({ windows: [{ name: '7d', utilization: 0.4, source: 'oauth' }] })], ['5h']),
    ).toBeNull();
  });
});

describe('formatUsageWindowLine', () => {
  it('leads with % left, pairs (% used) summing to 100, and appends optional reset suffix', () => {
    const win1: UsageWindow = { name: '5h', utilization: 0.01, source: 'oauth' };
    expect(formatUsageWindowLine('5-hour limit', win1)).toBe('5-hour limit: 99% left (1% used)');
    expect(formatUsageWindowLine('5-hour limit', win1, 'resets in 2h 15m')).toBe(
      '5-hour limit: 99% left (1% used) · resets in 2h 15m',
    );

    const winMid: UsageWindow = { name: '7d', utilization: 0.445, source: 'oauth' };
    expect(formatUsageWindowLine('Weekly limit', winMid, '')).toBe('Weekly limit: 55% left (45% used)');

    const winHalfUp: UsageWindow = { name: '7d', utilization: 0.555, source: 'oauth' };
    expect(formatUsageWindowLine('Weekly limit', winHalfUp)).toBe('Weekly limit: 44% left (56% used)');

    const winEdge: UsageWindow = { name: '5h', utilization: 0.005, source: 'oauth' };
    expect(formatUsageWindowLine('5-hour limit', winEdge)).toBe('5-hour limit: 100% left (0% used)');
  });
});

describe('headroomToRemainingPct', () => {
  it('clamps to [0, 1] and handles non-finite inputs safely', () => {
    expect(headroomToRemainingPct(0)).toBe(0);
    expect(headroomToRemainingPct(0.01)).toBe(1);
    expect(headroomToRemainingPct(0.5)).toBe(50);
    expect(headroomToRemainingPct(0.99)).toBe(99);
    expect(headroomToRemainingPct(1)).toBe(100);
    expect(headroomToRemainingPct(-0.25)).toBe(0);
    expect(headroomToRemainingPct(1.75)).toBe(100);
    expect(headroomToRemainingPct(Number.NaN)).toBe(0);
    expect(headroomToRemainingPct(Number.POSITIVE_INFINITY)).toBe(0);
    expect(headroomToRemainingPct(Number.NEGATIVE_INFINITY)).toBe(0);
  });
});
