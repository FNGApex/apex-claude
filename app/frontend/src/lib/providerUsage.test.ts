import { describe, expect, it } from 'vitest';
import { isCostUnknown, isUsageUnavailable, missingUsageText } from './providerUsage';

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
