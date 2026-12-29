import type { AccountUsage } from './types';

/** Providers without a usage source that always works, and what to say when there is nothing to show. */
const NO_USAGE_TEXT: Record<string, string> = {
  grok: 'Usage unavailable: xAI documents no way to read the limits of Grok Build',
  vibe: 'Usage unavailable: Mistral reports it only for accounts signed in with Mistral, once a thread has run',
};

/** What to show for an account whose provider has reported no limit window. */
export function missingUsageText(harness: string): string {
  return NO_USAGE_TEXT[harness.toLowerCase()] ?? 'No live 5h or weekly window reported yet';
}

/** True when an account counts as healthy only because its provider reports no limits. */
export function isUsageUnavailable(acc: Pick<AccountUsage, 'harness' | 'windows' | 'status'>): boolean {
  return acc.harness.toLowerCase() in NO_USAGE_TEXT && acc.status === 'healthy' && !acc.windows?.length;
}

/** True when a model used tokens but has no known price, so that its cost is not shown as zero. */
export function isCostUnknown(row: { harnessId: string; totalTokens: number; estimatedCostUsd: number }): boolean {
  return row.harnessId.toLowerCase() in NO_USAGE_TEXT && row.totalTokens > 0 && !(row.estimatedCostUsd > 0);
}
