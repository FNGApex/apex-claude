import { describe, expect, it, vi } from 'vitest';
import {
  BROWSER_METHODS,
  BROWSER_SERVICE_FQN,
  EVENT_BROWSER_DIAGNOSTICS_CHANGED,
  EVENTS,
  createWailsBackend,
  normalizeBrowserDiagnosticsExport,
  normalizeBrowserErrorLogList,
  normalizeBrowserTelemetrySnapshot,
  type WailsAdapter,
} from './backend';
import type { BrowserTelemetrySnapshot } from './types';

function makeAdapter(): {
  adapter: WailsAdapter;
  callByName: ReturnType<typeof vi.fn>;
  emit: (eventName: string, data: unknown) => void;
  listenerCount: (eventName: string) => number;
} {
  const listeners = new Map<string, Set<(event: { data: unknown }) => void>>();
  const callByName = vi.fn();

  const adapter: WailsAdapter = {
    callByName: (...args) => callByName(...args),
    onEvent(eventName, callback) {
      let set = listeners.get(eventName);
      if (!set) {
        set = new Set();
        listeners.set(eventName, set);
      }
      set.add(callback);
      return () => {
        set.delete(callback);
      };
    },
  };

  return {
    adapter,
    callByName,
    emit(eventName, data) {
      for (const cb of listeners.get(eventName) ?? []) {
        cb({ data });
      }
    },
    listenerCount(eventName) {
      return listeners.get(eventName)?.size ?? 0;
    },
  };
}

describe('browser diagnostics RPC bindings & events', () => {
  it('exposes exact BrowserService diagnostics RPC FQNs and event names', () => {
    expect(BROWSER_METHODS.getBrowserTelemetry).toBe(
      `${BROWSER_SERVICE_FQN}.GetBrowserTelemetry`,
    );
    expect(BROWSER_METHODS.getBrowserErrorLogs).toBe(
      `${BROWSER_SERVICE_FQN}.GetBrowserErrorLogs`,
    );
    expect(BROWSER_METHODS.resetBrowserTelemetry).toBe(
      `${BROWSER_SERVICE_FQN}.ResetBrowserTelemetry`,
    );
    expect(BROWSER_METHODS.clearBrowserErrorLogs).toBe(
      `${BROWSER_SERVICE_FQN}.ClearBrowserErrorLogs`,
    );
    expect(BROWSER_METHODS.exportBrowserDiagnostics).toBe(
      `${BROWSER_SERVICE_FQN}.ExportBrowserDiagnostics`,
    );
    expect(EVENT_BROWSER_DIAGNOSTICS_CHANGED).toBe('browser:diagnostics-changed');
    expect(EVENTS.browserDiagnosticsChanged).toBe('browser:diagnostics-changed');
  });

  it('invokes all diagnostics RPCs and subscribes/unsubscribes on browser:diagnostics-changed', async () => {
    const { adapter, callByName, emit, listenerCount } = makeAdapter();
    const client = createWailsBackend(adapter);

    const rawSnapshot = {
      version: 2,
      updatedAt: '2026-12-28T22:10:00Z',
      aggregate: {
        totalActions: 7,
        successCount: 6,
        failureCount: 1,
        byMode: {
          agentic: {
            actions: { navigations: 2, clicks: 3, total: 5 },
            successCount: 4,
            failureCount: 1,
            turns: 2,
            durationMs: 1200,
          },
          human: {
            actions: { scrolls: 2, total: 2 },
            successCount: 2,
            failureCount: 0,
            turns: 1,
            durationMs: 800,
          },
        },
        modeSwitches: 1,
        awaitingHumanCount: 1,
        errorsByCategory: { cdp: 1 },
        latency: { count: 7, lastMs: 110, avgMs: 95, p50Ms: 90, maxMs: 240 },
        navigationLatency: { count: 2, lastMs: 320, avgMs: 300, p50Ms: 300, maxMs: 320 },
      },
      tabs: {
        'tab-1': {
          tabId: 'tab-1',
          currentMode: 'agentic',
          createdAt: '2026-12-28T22:00:00Z',
          updatedAt: '2026-12-28T22:10:00Z',
          closed: false,
          stats: {
            totalActions: 7,
            successCount: 6,
            failureCount: 1,
            byMode: {},
            modeSwitches: 1,
            awaitingHumanCount: 1,
            errorsByCategory: { cdp: 1 },
            latency: { count: 7, lastMs: 110, avgMs: 95, p50Ms: 90, maxMs: 240 },
            navigationLatency: { count: 2, lastMs: 320, avgMs: 300, p50Ms: 300, maxMs: 320 },
          },
        },
      },
    };

    const rawErrors = [
      {
        id: 1,
        timestamp: '2026-12-28T22:09:59Z',
        category: 'cdp',
        severity: 'error',
        source: 'cef',
        tabId: 'tab-1',
        action: 'click',
        code: 'TARGET_DETACHED',
        url: 'https://example.com',
        message: 'CDP node detached',
      },
    ];

    callByName
      .mockResolvedValueOnce(rawSnapshot)
      .mockResolvedValueOnce(rawErrors)
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce({
        exportedAt: '2026-12-28T22:11:00Z',
        telemetry: rawSnapshot,
        errors: rawErrors,
      });

    const snap = await client.getBrowserTelemetry();
    expect(snap.version).toBe(2);
    expect(snap.aggregate.totalActions).toBe(7);
    expect(snap.tabs['tab-1']?.currentMode).toBe('agentic');

    const errs = await client.getBrowserErrorLogs('tab-1', 50);
    expect(errs).toHaveLength(1);
    expect(errs[0].code).toBe('TARGET_DETACHED');

    await expect(client.resetBrowserTelemetry()).resolves.toBeUndefined();
    await expect(client.clearBrowserErrorLogs()).resolves.toBeUndefined();

    const exported = await client.exportBrowserDiagnostics();
    expect(exported.exportedAt).toBe('2026-12-28T22:11:00Z');
    expect(exported.errors).toHaveLength(1);

    expect(callByName).toHaveBeenNthCalledWith(1, BROWSER_METHODS.getBrowserTelemetry);
    expect(callByName).toHaveBeenNthCalledWith(
      2,
      BROWSER_METHODS.getBrowserErrorLogs,
      'tab-1',
      50,
    );
    expect(callByName).toHaveBeenNthCalledWith(3, BROWSER_METHODS.resetBrowserTelemetry);
    expect(callByName).toHaveBeenNthCalledWith(4, BROWSER_METHODS.clearBrowserErrorLogs);
    expect(callByName).toHaveBeenNthCalledWith(5, BROWSER_METHODS.exportBrowserDiagnostics);

    const received: BrowserTelemetrySnapshot[] = [];
    const off = client.onBrowserDiagnosticsChanged((s) => received.push(s));
    emit(EVENT_BROWSER_DIAGNOSTICS_CHANGED, [rawSnapshot]);
    expect(received).toHaveLength(1);
    expect(received[0].aggregate.modeSwitches).toBe(1);

    off();
    expect(listenerCount(EVENT_BROWSER_DIAGNOSTICS_CHANGED)).toBe(0);
  });
});

describe('browser diagnostics normalizers', () => {
  it('normalizes partial and malformed telemetry snapshots safely', () => {
    const empty = normalizeBrowserTelemetrySnapshot(null);
    expect(empty.version).toBe(0);
    expect(empty.aggregate.totalActions).toBe(0);
    expect(empty.aggregate.byMode).toEqual({});
    expect(empty.aggregate.errorsByCategory).toEqual({});
    expect(empty.tabs).toEqual({});

    const partial = normalizeBrowserTelemetrySnapshot({
      version: -3,
      aggregate: {
        totalActions: 4.9,
        successCount: Number.NaN,
        errorsByCategory: { load: 2, bad: -5, nan: Number.NaN, str: 'x' },
        byMode: {
          agentic: { actions: { navigations: 2, clicks: 1, snapshots: 1 }, durationMs: -10 },
          ignored: 'not-a-record',
        },
        latency: { count: 2.7, lastMs: -1, avgMs: 42.5, p50Ms: 40, maxMs: 60 },
      },
      tabs: {
        't-fallback': { currentMode: 'human', closed: true },
        bad: null,
      },
    });

    expect(partial.version).toBe(0);
    expect(partial.aggregate.totalActions).toBe(4);
    expect(partial.aggregate.successCount).toBe(0);
    expect(partial.aggregate.errorsByCategory).toEqual({ load: 2 });
    expect(partial.aggregate.byMode.agentic.actions.total).toBe(4);
    expect(partial.aggregate.byMode.agentic.durationMs).toBe(0);
    expect(partial.aggregate.byMode.ignored).toBeUndefined();
    expect(partial.aggregate.latency).toEqual({
      count: 2,
      lastMs: 0,
      avgMs: 42.5,
      p50Ms: 40,
      maxMs: 60,
    });
    expect(partial.tabs['t-fallback']?.tabId).toBe('t-fallback');
    expect(partial.tabs['t-fallback']?.closed).toBe(true);
    expect(partial.tabs.bad).toBeUndefined();
  });

  it('normalizes error logs and drops malformed entries while handling Wails tuples', () => {
    expect(normalizeBrowserErrorLogList(null)).toEqual([]);
    expect(normalizeBrowserErrorLogList('bad')).toEqual([]);

    const list = normalizeBrowserErrorLogList([
      [
        {},
        null,
        { id: 12, message: 'Navigation timed out', category: 'load', severity: 'warn', url: 'https://a.test' },
        { id: -2, code: 'POLICY_DENY' },
      ],
    ]);

    expect(list).toEqual([
      {
        id: 12,
        timestamp: '',
        category: 'load',
        severity: 'warn',
        source: '',
        url: 'https://a.test',
        message: 'Navigation timed out',
      },
      {
        id: 0,
        timestamp: '',
        category: 'tool_error',
        severity: 'error',
        source: '',
        code: 'POLICY_DENY',
        message: '',
      },
    ]);
  });

  it('normalizes valid and malformed diagnostics exports safely', () => {
    const fallback = normalizeBrowserDiagnosticsExport(undefined);
    expect(fallback.exportedAt).toBe('');
    expect(fallback.errors).toEqual([]);
    expect(fallback.telemetry.aggregate.totalActions).toBe(0);

    const parsed = normalizeBrowserDiagnosticsExport([
      {
        exportedAt: '2026-12-28T22:15:00Z',
        telemetry: { version: 1, aggregate: { totalActions: 3 } },
        errors: [{ id: 1, category: 'console', message: 'Uncaught ReferenceError' }],
      },
    ]);

    expect(parsed.exportedAt).toBe('2026-12-28T22:15:00Z');
    expect(parsed.telemetry.version).toBe(1);
    expect(parsed.telemetry.aggregate.totalActions).toBe(3);
    expect(parsed.errors).toHaveLength(1);
    expect(parsed.errors[0].category).toBe('console');
  });
});
