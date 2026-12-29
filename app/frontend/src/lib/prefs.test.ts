import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import {
  applyUIPrefsToDocument,
  clampUIScale,
  DEFAULT_UI_SCALE,
  defaultUIPrefs,
  MAX_UI_SCALE,
  MIN_UI_SCALE,
  normalizeThreadsUsagePrefs,
  resolveThreadsUsagePrefs,
  stepUIScale,
  UI_SCALE_STEPS,
} from './prefs';

function appliedVars(uiScale: number): Map<string, string> {
  const vars = new Map<string, string>();
  const root = {
    dataset: {},
    style: { setProperty: (name: string, value: string) => vars.set(name, value) },
  } as unknown as HTMLElement;
  applyUIPrefsToDocument({ ...defaultUIPrefs(), uiScale }, root);
  return vars;
}

describe('clampUIScale', () => {
  it('falls back to the default for non-numeric and non-positive input', () => {
    for (const value of [undefined, null, '1.5', NaN, Infinity, 0, -1]) {
      expect(clampUIScale(value)).toBe(DEFAULT_UI_SCALE);
    }
  });

  it('clamps to the supported range and rounds to two decimals', () => {
    expect(clampUIScale(0.1)).toBe(MIN_UI_SCALE);
    expect(clampUIScale(9)).toBe(MAX_UI_SCALE);
    expect(clampUIScale(1.23456)).toBe(1.23);
  });
});

describe('stepUIScale', () => {
  it('walks every step in both directions and stops at the ends', () => {
    for (let i = 1; i < UI_SCALE_STEPS.length; i++) {
      expect(stepUIScale(UI_SCALE_STEPS[i - 1], 1)).toBe(UI_SCALE_STEPS[i]);
      expect(stepUIScale(UI_SCALE_STEPS[i], -1)).toBe(UI_SCALE_STEPS[i - 1]);
    }
    expect(stepUIScale(MAX_UI_SCALE, 1)).toBe(MAX_UI_SCALE);
    expect(stepUIScale(MIN_UI_SCALE, -1)).toBe(MIN_UI_SCALE);
  });

  it('moves to the neighbouring step from an off-step value', () => {
    expect(stepUIScale(1.1, 1)).toBe(1.15);
    expect(stepUIScale(1.1, -1)).toBe(1);
  });
});

describe('applyUIPrefsToDocument topbar geometry', () => {
  // Native-DIP sizes shared with the host's window hit test.
  const contract: Record<string, number> = {
    '--mac-traffic-inset': 82,
    '--topbar-min-height': 48,
    '--topbar-pill-height': 36,
    '--topbar-font-size': 13.5,
    '--topbar-gap': 8,
    '--topbar-pad-x': 12,
    '--topbar-icon-size': 18,
    '--topbar-radius': 7,
  };

  it.each([0.75, 1, 1.25, 1.5, 2, 2.5])('keeps value * scale constant at %s', (scale) => {
    const vars = appliedVars(scale);
    for (const [name, dips] of Object.entries(contract)) {
      const px = vars.get(name) ?? '';
      expect(px, name).toMatch(/^\d+\.\d{2}px$/);
      // Values are rounded to 0.01 CSS px before the zoom is applied.
      expect(Math.abs(parseFloat(px) * scale - dips), name).toBeLessThanOrEqual(0.005 * scale + 1e-9);
    }
  });
});

describe('Settings sidebar layout', () => {
  const source = readFileSync(new URL('./SettingsModal.svelte', import.meta.url), 'utf8');
  const style = source.slice(source.indexOf('<style>') + '<style>'.length, source.indexOf('</style>'));
  // Innermost blocks only, so rules nested in @container / @media are included.
  const rules = [...style.replace(/\/\*[\s\S]*?\*\//g, '').matchAll(/([^{}]+)\{([^{}]*)\}/g)].map(
    ([, selector, body]) => ({ selector: selector.trim(), body }),
  );
  const rulesFor = (className: string) =>
    rules.filter((rule) =>
      rule.selector.split(',').some((part) => new RegExp(`\\.${className}(?![\\w-])[^\\s>+~]*$`).test(part.trim())),
    );

  it('never stacks the settings shell into a column', () => {
    const shell = rulesFor('settings-shell');
    expect(shell.length).toBeGreaterThan(0);
    for (const rule of shell) {
      expect(rule.body).not.toMatch(/flex-direction:\s*column|flex-flow:[^;]*column/);
    }
  });

  it('keeps the sidebar a 208px column that does not shrink', () => {
    const [base, ...overrides] = rulesFor('settings-sidebar');
    expect(base.body).toMatch(/(?<![\w-])width:\s*208px;/);
    expect(base.body).toMatch(/flex-shrink:\s*0;/);
    for (const rule of overrides) {
      expect(rule.body).not.toMatch(/(?<![\w-])(width|max-width|flex|flex-shrink|flex-basis):/);
    }
  });
});

describe('threads usage prefs', () => {
  it('keeps the shown providers as they were and lets the user add Grok and Vibe', () => {
    expect(resolveThreadsUsagePrefs(undefined).harnesses).toEqual(['agy', 'claude', 'codex']);
    expect(normalizeThreadsUsagePrefs({ harnesses: ['Claude', 'grok', 'vibe', 'other', 'grok'] })).toEqual({
      harnesses: ['claude', 'grok', 'vibe'],
    });
  });
});
