import type { AccountUsage, UsageWindow } from './types';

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

/** Convert a 0..1 utilization fraction (fraction used) to an integer 0..100 remaining percentage. */
export function utilizationToRemainingPct(utilization: number): number {
  if (!Number.isFinite(utilization)) return 0;
  const clamped = Math.max(0, Math.min(1, utilization));
  return Math.round((1 - clamped) * 100);
}

/** Convert a 0..1 headroom fraction (fraction remaining) to an integer 0..100 remaining percentage. */
export function headroomToRemainingPct(headroom: number): number {
  if (!Number.isFinite(headroom)) return 0;
  const clamped = Math.max(0, Math.min(1, headroom));
  return Math.round(clamped * 100);
}

/** Fuel-gauge tone class from remaining percentage (0..100) and cooldown state. */
export function remainingToneClass(
  pctLeft: number | null,
  cooldown: boolean,
): 'tone-err' | 'tone-warn' | 'tone-ok' | 'tone-none' {
  if (cooldown) return 'tone-err';
  if (pctLeft === null || !Number.isFinite(pctLeft)) return 'tone-none';
  if (pctLeft <= 10) return 'tone-err';
  if (pctLeft <= 30) return 'tone-warn';
  return 'tone-ok';
}

/**
 * Pick the tightest matching usage window (highest utilization = least remaining).
 * Prefers wildcard (`modelFamily === '*'`) accounts over family-specific buckets.
 */
export function pickTightestUsageWindow(
  accounts: AccountUsage[],
  matchNames: string[],
): UsageWindow | null {
  const names = new Set(matchNames.map((n) => n.toLowerCase()));
  let wildcardMatch: UsageWindow | null = null;
  let maxFamilyMatch: UsageWindow | null = null;
  for (const acc of accounts) {
    for (const w of acc.windows ?? []) {
      if (!names.has(w.name.toLowerCase())) continue;
      if (acc.modelFamily === '*') {
        if (!wildcardMatch || w.utilization > wildcardMatch.utilization) {
          wildcardMatch = w;
        }
      } else if (!maxFamilyMatch || w.utilization > maxFamilyMatch.utilization) {
        maxFamilyMatch = w;
      }
    }
  }
  return wildcardMatch ?? maxFamilyMatch;
}

/** Format a usage window line leading with remaining percentage so left + used === 100 always. */
export function formatUsageWindowLine(label: string, win: UsageWindow, reset?: string): string {
  const left = utilizationToRemainingPct(win.utilization);
  const used = 100 - left;
  return `${label}: ${left}% left (${used}% used)${reset ? ' · ' + reset : ''}`;
}
