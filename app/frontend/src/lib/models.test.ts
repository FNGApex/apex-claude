import { describe, expect, it } from 'vitest';
import {
  defaultEffortForHarness,
  defaultEffortOptions,
  defaultModelForHarness,
  effortsForAccountModel,
  effortsForHarness,
  effortsForModel,
  formatReportedModel,
  formatStatuslineModel,
  modelsForAccount,
  modelsForHarness,
  normalizeDefaultEffort,
  providerAccountOptions,
  splitModelAndEffort,
} from './models';
import type { ModelRepositorySnapshot } from './types';

describe('splitModelAndEffort', () => {
  it('splits combined model and effort formats into separate fields', () => {
    expect(splitModelAndEffort('claude-sonnet-4-6:high')).toEqual({
      model: 'claude-sonnet-4-6',
      effort: 'high',
    });
    expect(splitModelAndEffort('Gemini 4 Neon (Medium)')).toEqual({
      model: 'Gemini 4 Neon',
      effort: 'medium',
    });
    expect(splitModelAndEffort('o3-xhigh')).toEqual({
      model: 'o3',
      effort: 'xhigh',
    });
    expect(splitModelAndEffort('claude-opus-4-6:low', 'max')).toEqual({
      model: 'claude-opus-4-6',
      effort: 'max',
    });
    expect(splitModelAndEffort('mistral-medium')).toEqual({ model: 'mistral-medium', effort: '' });
    expect(splitModelAndEffort('mistral-medium-high')).toEqual({ model: 'mistral-medium', effort: 'high' });
    expect(splitModelAndEffort('grok-4.6:xhigh')).toEqual({ model: 'grok-4.6', effort: 'xhigh' });
  });

  it('returns no curated models before discovery and resolves live discovered models & efforts', () => {
    for (const id of ['agy', 'claude', 'codex', 'grok', 'vibe']) {
      expect(modelsForHarness(id, null)).toEqual([]);
      expect(effortsForHarness(id).every((e) => e.value !== '')).toBe(true);
    }

    const repo: ModelRepositorySnapshot = {
      version: 1,
      path: '/tmp/models.json',
      providers: [
        {
          harnessId: 'agy',
          name: 'Antigravity',
          badge: 'AGY',
          currentModelId: 'gemini-4-neon',
          models: [
            {
              id: 'gemini-4-neon',
              name: 'Gemini 4 Neon',
              source: 'acp',
              enabled: true,
              efforts: ['low', 'medium', 'high', 'xhigh'],
            },
            {
              id: 'gemini-disabled',
              name: 'Disabled Model',
              source: 'acp',
              enabled: false,
            },
          ],
        },
      ],
    };

    expect(modelsForHarness('agy', repo)).toEqual([
      { value: 'gemini-4-neon', label: 'Gemini 4 Neon' },
    ]);
    expect(effortsForModel('agy', 'gemini-4-neon', repo).map((e) => e.value)).toEqual([
      'low',
      'medium',
      'high',
      'xhigh',
    ]);
    expect(defaultModelForHarness('agy', undefined, repo)).toBe('gemini-4-neon');
    expect(defaultEffortForHarness('agy', { agy: { defaultEffort: 'xhigh' } }, 'gemini-4-neon', repo)).toBe('xhigh');
  });

  it('defaults Codex to high and never defaults to persistent', () => {
    expect(defaultEffortForHarness('codex')).toBe('high');
    expect(defaultEffortForHarness('codex', { codex: { defaultEffort: 'xhigh' } })).toBe('xhigh');
    expect(defaultEffortForHarness('codex', { codex: { defaultEffort: 'persistent' } })).toBe('high');
    const repo: ModelRepositorySnapshot = {
      version: 1,
      path: '/tmp/models.json',
      providers: [
        {
          harnessId: 'codex',
          name: 'Codex',
          badge: 'CDX',
          models: [
            { id: 'only-persistent', name: 'P', source: 'acp', enabled: true, efforts: ['persistent'] },
            { id: 'no-efforts', name: 'No efforts', source: 'acp', enabled: true },
            { id: 'empty-efforts', name: 'Empty efforts', source: 'acp', enabled: true, efforts: [] },
            {
              id: 'explicit-persistent',
              name: 'Explicit persistent',
              source: 'acp',
              enabled: true,
              efforts: ['high', 'xhigh', 'persistent'],
            },
          ],
        },
      ],
      accounts: [
        {
          harnessId: 'codex',
          accountId: 'acc-1',
          accountLabel: 'Primary',
          name: 'Codex',
          badge: 'CDX',
          models: [
            { id: 'no-efforts', name: 'No efforts', source: 'acp', enabled: true },
            { id: 'empty-efforts', name: 'Empty efforts', source: 'acp', enabled: true, efforts: [] },
            {
              id: 'explicit-persistent',
              name: 'Explicit persistent',
              source: 'acp',
              enabled: true,
              efforts: ['high', 'xhigh', 'persistent'],
            },
          ],
        },
      ],
    };
    expect(defaultEffortForHarness('codex', {}, 'only-persistent', repo)).toBe('high');
    expect(defaultEffortOptions('codex', '').map((o) => o.value)).not.toContain('persistent');
    expect(normalizeDefaultEffort('Persistent')).toBe('');
    expect(normalizeDefaultEffort('xhigh')).toBe('xhigh');
    // Fallback never assumes persistent until the backend explicitly reports it for the model.
    expect(effortsForHarness('codex').map((o) => o.value)).not.toContain('persistent');
    expect(effortsForModel('codex', 'gpt-6.3-astra').map((o) => o.value)).not.toContain('persistent');
    expect(effortsForModel('codex', 'no-efforts', repo).map((o) => o.value)).not.toContain('persistent');
    expect(effortsForModel('codex', 'empty-efforts', repo).map((o) => o.value)).not.toContain('persistent');
    expect(effortsForAccountModel('codex', 'acc-1', 'no-efforts', repo).map((o) => o.value)).not.toContain('persistent');
    expect(effortsForAccountModel('codex', 'acc-1', 'empty-efforts', repo).map((o) => o.value)).not.toContain('persistent');
    // Explicitly reported persistent stays available to pick by hand, never as a default.
    expect(effortsForModel('codex', 'explicit-persistent', repo).map((o) => o.value)).toEqual([
      'high',
      'xhigh',
      'persistent',
    ]);
    expect(effortsForAccountModel('codex', 'acc-1', 'explicit-persistent', repo).map((o) => o.value)).toEqual([
      'high',
      'xhigh',
      'persistent',
    ]);
    expect(defaultEffortOptions('codex', 'explicit-persistent', repo).map((o) => o.value)).toEqual([
      'high',
      'xhigh',
    ]);
    expect(
      defaultEffortForHarness('codex', { codex: { defaultEffort: 'persistent' } }, 'explicit-persistent', repo),
    ).toBe('high');
  });

  it('expands multi-account providers and isolates models per account', () => {
    const repo: ModelRepositorySnapshot = {
      version: 1,
      path: '/tmp/models.json',
      providers: [],
      accounts: [
        {
          harnessId: 'claude',
          accountId: 'acc-1',
          accountLabel: 'Personal',
          name: 'Claude Code',
          badge: 'CLD',
          currentModelId: 'claude-opus-5-5',
          models: [{ id: 'claude-opus-5-5', name: 'Opus 5.5', source: 'acp', enabled: true }],
        },
        {
          harnessId: 'claude',
          accountId: 'acc-2',
          accountLabel: 'Work',
          name: 'Claude Code',
          badge: 'CLD',
          currentModelId: 'claude-fable-5-2',
          models: [{ id: 'claude-fable-5-2', name: 'Fable 5.2', source: 'acp', enabled: true }],
        },
      ],
    };

    const opts = providerAccountOptions(
      [{ id: 'claude', name: 'Claude Code', badge: 'CLD', available: true }],
      repo,
    );
    expect(opts).toHaveLength(2);
    expect(opts[0]).toMatchObject({ harnessId: 'claude', accountId: 'acc-1', accountLabel: 'Personal', showLabel: true });
    expect(opts[1]).toMatchObject({ harnessId: 'claude', accountId: 'acc-2', accountLabel: 'Work', showLabel: true });

    expect(modelsForAccount('claude', 'acc-1', repo)).toEqual([{ value: 'claude-opus-5-5', label: 'Opus 5.5' }]);
    expect(modelsForAccount('claude', 'acc-2', repo)).toEqual([{ value: 'claude-fable-5-2', label: 'Fable 5.2' }]);
  });
});

describe('formatReportedModel and formatStatuslineModel', () => {
  it('formats reported models and optional effort', () => {
    expect(formatReportedModel('claude-opus-4-6')).toBe('claude-opus-4-6');
    expect(formatReportedModel('claude-opus-4-6', 'high')).toBe('claude-opus-4-6 (high)');
    expect(formatReportedModel('  gpt-5  ', '  xhigh  ')).toBe('gpt-5 (xhigh)');
    expect(formatReportedModel('gpt-5', '   ')).toBe('gpt-5');
  });

  it('shows "not reported" when the session model is empty or blank', () => {
    expect(formatReportedModel('')).toBe('not reported');
    expect(formatReportedModel('   ')).toBe('not reported');
    expect(formatReportedModel(null)).toBe('not reported');
    expect(formatReportedModel(undefined)).toBe('not reported');
    expect(formatReportedModel('', 'high')).toBe('not reported (high)');
  });

  it('shows "not reported" in the statusline for active sessions and omits when stopped/starting with no model or effort', () => {
    expect(formatStatuslineModel('gpt-5', '', 'running')).toBe('gpt-5');
    expect(formatStatuslineModel('gpt-5', 'high', 'idle')).toBe('gpt-5 (high)');
    expect(formatStatuslineModel('', '', 'idle')).toBe('not reported');
    expect(formatStatuslineModel('', '', 'running')).toBe('not reported');
    expect(formatStatuslineModel('', '', 'waiting-permission')).toBe('not reported');
    expect(formatStatuslineModel('', '', 'error')).toBe('not reported');
    expect(formatStatuslineModel('   ', '   ', 'running')).toBe('not reported');
    expect(formatStatuslineModel('', 'high', 'running')).toBe('not reported (high)');
    expect(formatStatuslineModel('', 'high', 'starting')).toBe('not reported (high)');
    expect(formatStatuslineModel('', '', 'stopped')).toBe('');
    expect(formatStatuslineModel('', '', 'starting')).toBe('');
    expect(formatStatuslineModel('claude-opus-4-6', '', 'stopped')).toBe('claude-opus-4-6');
  });
});
