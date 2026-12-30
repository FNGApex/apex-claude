import type { BackendClient } from './backend';
import { buildLedgerIndex, type LedgerIndex } from './richRefs';
import type { ApexChangedEvent, LedgerItem } from './types';

export const LEDGER_INDEX_TTL_MS = 30_000;
export const LEDGER_INDEX_NEGATIVE_TTL_MS = 60_000;

const MAX_CACHE_ENTRIES = 32;

interface CacheEntry {
  index: LedgerIndex | null;
  expiresAt: number;
  originalRepoPath: string;
  canonicalKey?: string;
}

interface InFlightEntry {
  gen: number;
  promise: Promise<LedgerIndex | null>;
}

const cache = new Map<string, CacheEntry>();
const inFlightByKey = new Map<string, InFlightEntry>();
const generationByKey = new Map<string, number>();
const aliasesByCanonicalKey = new Map<string, Set<string>>();
const canonicalKeyByKey = new Map<string, string>();
const subscribersByKey = new Map<string, Set<(index: LedgerIndex | null) => void>>();
const subscriberRepoPathByKey = new Map<string, string>();

/**
 * Normalizes a repository path into a stable cache key:
 * trims whitespace, converts `\\` to `/`, lowercases Windows drive letters,
 * and strips trailing slashes (preserving `/` and `<drive>:/`).
 */
export function normalizeLedgerRepoKey(repoPath: string): string {
  let key = repoPath.trim().replace(/\\/g, '/');
  if (!key) return '';

  // Lowercase Windows drive letter if present.
  if (/^[A-Za-z]:(?:\/|$)/.test(key)) {
    key = key[0].toLowerCase() + key.slice(1);
  }

  // Strip trailing slashes except for POSIX root "/" or Windows drive root "c:/".
  if (key.length > 1) {
    key = key.replace(/\/+$/, '');
    if (/^[a-z]:$/.test(key)) {
      key += '/';
    }
    if (!key) {
      key = '/';
    }
  }

  return key;
}

function removeAliasForKey(key: string): void {
  const prevCanonical = canonicalKeyByKey.get(key);
  if (!prevCanonical) return;
  canonicalKeyByKey.delete(key);
  const aliases = aliasesByCanonicalKey.get(prevCanonical);
  if (aliases) {
    aliases.delete(key);
    if (aliases.size === 0) {
      aliasesByCanonicalKey.delete(prevCanonical);
    }
  }
}

function recordAlias(requestedKey: string, canonicalKey: string): void {
  if (!requestedKey || !canonicalKey) return;
  const prev = canonicalKeyByKey.get(requestedKey);
  if (prev && prev !== canonicalKey) {
    removeAliasForKey(requestedKey);
  }
  canonicalKeyByKey.set(requestedKey, canonicalKey);
  let aliases = aliasesByCanonicalKey.get(canonicalKey);
  if (!aliases) {
    aliases = new Set();
    aliasesByCanonicalKey.set(canonicalKey, aliases);
  }
  aliases.add(requestedKey);
}

function touchCacheEntry(key: string, entry: CacheEntry): void {
  cache.delete(key);
  cache.set(key, entry);
}

function setCacheEntry(key: string, entry: CacheEntry): void {
  if (cache.has(key)) {
    cache.delete(key);
  }
  cache.set(key, entry);
  if (entry.canonicalKey) {
    recordAlias(key, entry.canonicalKey);
  }
  while (cache.size > MAX_CACHE_ENTRIES) {
    const oldestKey = cache.keys().next().value;
    if (oldestKey === undefined) break;
    cache.delete(oldestKey);
    if (!subscribersByKey.has(oldestKey)) {
      removeAliasForKey(oldestKey);
    }
  }
}

function notifySubscribers(key: string, index: LedgerIndex | null): void {
  const listeners = subscribersByKey.get(key);
  if (!listeners || listeners.size === 0) return;
  for (const listener of listeners) {
    listener(index);
  }
}

/**
 * Returns the cached `LedgerIndex` for `repoPath` if present, non-null, and unexpired.
 */
export function getCachedLedgerIndex(repoPath: string, now: number = Date.now()): LedgerIndex | null {
  const key = normalizeLedgerRepoKey(repoPath);
  if (!key) return null;

  const entry = cache.get(key);
  if (!entry) return null;
  if (now >= entry.expiresAt) return null;

  touchCacheEntry(key, entry);
  return entry.index;
}

/**
 * Lazily fetches, caches, and deduplicates the `LedgerIndex` for `repoPath`.
 * Missing `.apex` repos and failed fetches are negative-cached and fail quietly.
 */
export async function ensureLedgerIndex(
  client: BackendClient,
  repoPath: string,
  opts?: { force?: boolean; now?: number },
): Promise<LedgerIndex | null> {
  const trimmedRepo = repoPath.trim();
  if (!trimmedRepo) return null;

  if (
    !client ||
    typeof client.getRepoOverview !== 'function' ||
    typeof client.listLedgerItems !== 'function'
  ) {
    return null;
  }

  const key = normalizeLedgerRepoKey(trimmedRepo);
  if (!key) return null;

  const now = opts?.now ?? Date.now();
  const force = Boolean(opts?.force);

  if (!force) {
    const cached = cache.get(key);
    if (cached && now < cached.expiresAt) {
      touchCacheEntry(key, cached);
      return cached.index;
    }

    const existing = inFlightByKey.get(key);
    if (existing) {
      return existing.promise;
    }
  }

  const gen = (generationByKey.get(key) ?? 0) + 1;
  generationByKey.set(key, gen);

  const fetchPromise = (async (): Promise<LedgerIndex | null> => {
    const prevIndex = cache.get(key)?.index ?? null;
    try {
      const overview = await client.getRepoOverview(trimmedRepo);
      if (generationByKey.get(key) !== gen) {
        return cache.get(key)?.index ?? null;
      }

      const canonicalRoot = (overview?.root || trimmedRepo).trim();
      const canonicalKey = normalizeLedgerRepoKey(canonicalRoot) || key;

      if (!overview?.hasApex) {
        setCacheEntry(key, {
          index: null,
          expiresAt: now + LEDGER_INDEX_NEGATIVE_TTL_MS,
          originalRepoPath: trimmedRepo,
          canonicalKey,
        });
        if (prevIndex !== null) {
          notifySubscribers(key, null);
        }
        return null;
      }

      const healthyAgents = (overview.agents ?? []).filter((a) => !a.error && Boolean(a.agent));
      if (healthyAgents.length === 0) {
        setCacheEntry(key, {
          index: null,
          expiresAt: now + LEDGER_INDEX_NEGATIVE_TTL_MS,
          originalRepoPath: trimmedRepo,
          canonicalKey,
        });
        if (prevIndex !== null) {
          notifySubscribers(key, null);
        }
        return null;
      }

      const settled = await Promise.allSettled(
        healthyAgents.map((a) => client.listLedgerItems(canonicalRoot, a.agent)),
      );
      if (generationByKey.get(key) !== gen) {
        return cache.get(key)?.index ?? null;
      }

      const agentLists: { agent: string; items: readonly LedgerItem[] }[] = [];
      let fulfilledCount = 0;

      for (let i = 0; i < settled.length; i++) {
        const res = settled[i];
        if (res.status === 'fulfilled') {
          fulfilledCount++;
          const list = res.value;
          agentLists.push({
            agent: list?.agent || healthyAgents[i].agent,
            items: list?.items ?? [],
          });
        }
      }

      if (fulfilledCount === 0) {
        setCacheEntry(key, {
          index: null,
          expiresAt: now + LEDGER_INDEX_NEGATIVE_TTL_MS,
          originalRepoPath: trimmedRepo,
          canonicalKey,
        });
        if (prevIndex !== null) {
          notifySubscribers(key, null);
        }
        return null;
      }

      const index = buildLedgerIndex(canonicalRoot, agentLists, now);
      setCacheEntry(key, {
        index,
        expiresAt: now + LEDGER_INDEX_TTL_MS,
        originalRepoPath: trimmedRepo,
        canonicalKey,
      });
      notifySubscribers(key, index);
      return index;
    } catch {
      if (generationByKey.get(key) !== gen) {
        return cache.get(key)?.index ?? null;
      }
      setCacheEntry(key, {
        index: null,
        expiresAt: now + LEDGER_INDEX_NEGATIVE_TTL_MS,
        originalRepoPath: trimmedRepo,
      });
      if (prevIndex !== null) {
        notifySubscribers(key, null);
      }
      return null;
    } finally {
      const current = inFlightByKey.get(key);
      if (current && current.gen === gen) {
        inFlightByKey.delete(key);
      }
    }
  })();

  inFlightByKey.set(key, { gen, promise: fetchPromise });
  return fetchPromise;
}

/**
 * Subscribes to updates for a repository's cached `LedgerIndex`.
 */
export function subscribeLedgerIndex(
  repoPath: string,
  listener: (index: LedgerIndex | null) => void,
): () => void {
  const trimmedRepo = repoPath.trim();
  const key = normalizeLedgerRepoKey(trimmedRepo);
  if (!key) {
    return () => {};
  }

  let listeners = subscribersByKey.get(key);
  if (!listeners) {
    listeners = new Set();
    subscribersByKey.set(key, listeners);
  }
  listeners.add(listener);
  subscriberRepoPathByKey.set(key, trimmedRepo);

  return () => {
    const active = subscribersByKey.get(key);
    if (!active) return;
    active.delete(listener);
    if (active.size === 0) {
      subscribersByKey.delete(key);
      subscriberRepoPathByKey.delete(key);
      if (!cache.has(key)) {
        removeAliasForKey(key);
      }
    }
  };
}

/**
 * Invalidates cached ledger indexes matching an `apex:changed` event (for `'ledger'` or `'all'` scope),
 * matching directly or via canonical-root alias mappings, and refreshes any active subscribers when `client` is given.
 */
export function invalidateLedgerIndexForEvent(
  event: ApexChangedEvent | null,
  client?: BackendClient,
): void {
  if (!event || (event.scope !== 'ledger' && event.scope !== 'all')) {
    return;
  }

  const eventKey = normalizeLedgerRepoKey(event.repoPath ?? '');
  if (!eventKey) return;

  const rootKeys = new Set<string>([eventKey]);
  const mappedCanonical = canonicalKeyByKey.get(eventKey);
  if (mappedCanonical) {
    rootKeys.add(mappedCanonical);
  }

  const matchedKeys = new Set<string>(rootKeys);
  for (const rootKey of rootKeys) {
    const aliases = aliasesByCanonicalKey.get(rootKey);
    if (!aliases) continue;
    for (const alias of aliases) {
      matchedKeys.add(alias);
    }
  }

  for (const key of matchedKeys) {
    const cached = cache.get(key);
    const originalRepoPath = cached?.originalRepoPath ?? subscriberRepoPathByKey.get(key) ?? event.repoPath;
    const hadPositiveIndex = Boolean(cached?.index);

    generationByKey.set(key, (generationByKey.get(key) ?? 0) + 1);
    cache.delete(key);
    inFlightByKey.delete(key);

    const hasSubscribers = (subscribersByKey.get(key)?.size ?? 0) > 0;
    if (hasSubscribers && client) {
      void ensureLedgerIndex(client, originalRepoPath, { force: true });
    } else if (hasSubscribers && hadPositiveIndex) {
      notifySubscribers(key, null);
    }
  }
}

/**
 * Clears all cached ledger indexes, in-flight requests, aliases, and subscribers.
 */
export function clearLedgerIndexCache(): void {
  cache.clear();
  inFlightByKey.clear();
  generationByKey.clear();
  aliasesByCanonicalKey.clear();
  canonicalKeyByKey.clear();
  subscribersByKey.clear();
  subscriberRepoPathByKey.clear();
}
