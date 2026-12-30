import { describe, expect, it } from 'vitest';
import {
  collectWorkspaceRoots,
  formatDisplayPath,
  formatLocationDisplay,
  formatLocationRaw,
  formatLocationsDisplay,
  formatLocationsRaw,
  isPathWithinRoot,
  normalizePathSlashes,
  relativizeEmbeddedPaths,
  type PathFormatContext,
} from './paths';

const REPO = 'C:\\Users\\me\\GitHub\\apex-claude';
const ctx: PathFormatContext = {
  cwd: REPO,
  workspaceRoots: [
    REPO,
    { path: 'C:\\Users\\me\\GitHub\\other', name: 'Other' },
    'C:\\Users\\me\\GitHub\\other\\nested',
  ],
};

describe('collectWorkspaceRoots', () => {
  it('names single roots after the workspace, multi roots after the folder, and dedupes', () => {
    expect(
      collectWorkspaceRoots([
        {
          name: 'Solo',
          roots: ['C:\\w\\solo'],
          repos: [{ path: 'c:/w/solo/', name: 'dup', branch: 'main' }],
        },
        {
          name: 'Multi',
          roots: ['/w/a', '/w/b'],
          repos: [{ path: '/w/a/sub', name: 'sub', branch: 'main' }],
        },
      ]),
    ).toEqual([
      { path: 'C:\\w\\solo', name: 'Solo' },
      { path: '/w/a', name: 'a' },
      { path: '/w/b', name: 'b' },
      { path: '/w/a/sub', name: 'sub' },
    ]);
  });
});

describe('normalizePathSlashes', () => {
  it('normalizes separators, duplicates and trailing slashes', () => {
    expect(normalizePathSlashes('C:\\a\\\\b\\')).toBe('C:/a/b');
    expect(normalizePathSlashes('C:\\')).toBe('C:/');
    expect(normalizePathSlashes('/')).toBe('/');
    expect(normalizePathSlashes('\\\\server\\share\\x')).toBe('//server/share/x');
    expect(normalizePathSlashes('')).toBe('');
  });
});

describe('isPathWithinRoot', () => {
  it('enforces segment boundaries and platform case rules', () => {
    expect(isPathWithinRoot('C:\\Users\\me\\apex-claude-2\\a.ts', 'C:\\Users\\me\\apex-claude')).toBe(
      false,
    );
    expect(isPathWithinRoot('c:/users/ME/apex-claude/a.ts', 'C:\\Users\\me\\apex-claude\\')).toBe(true);
    expect(isPathWithinRoot('/home/me/Repo/a', '/home/me/repo')).toBe(false);
    expect(isPathWithinRoot('/home/me/repo', '/home/me/repo/')).toBe(true);
    expect(isPathWithinRoot('C:/x', 'C:\\')).toBe(true);
    expect(isPathWithinRoot('', '/')).toBe(false);
  });
});

describe('formatDisplayPath', () => {
  it('relativizes against cwd and preserves line suffixes', () => {
    expect(formatDisplayPath(`${REPO}\\.agents\\skills\\main\\SKILL.md`, ctx)).toBe(
      '.agents/skills/main/SKILL.md',
    );
    expect(formatDisplayPath(REPO, ctx)).toBe('.');
    expect(formatDisplayPath(`${REPO}\\a.ts:12:4`, ctx)).toBe('a.ts:12:4');
    expect(formatDisplayPath(`${REPO}\\a.ts#L1-L20`, ctx)).toBe('a.ts#L1-L20');
    expect(formatDisplayPath('C:\\', ctx)).toBe('C:/');
    expect(formatDisplayPath('C:', ctx)).toBe('C:');
    expect(formatDisplayPath('', ctx)).toBe('');
  });

  it('uses the most specific other root, then home, then normalized input', () => {
    expect(formatDisplayPath('C:\\Users\\me\\GitHub\\other\\src\\x.go:3', ctx)).toBe(
      'Other/src/x.go:3',
    );
    expect(formatDisplayPath('C:\\Users\\me\\GitHub\\other', ctx)).toBe('Other');
    expect(formatDisplayPath('C:\\Users\\me\\GitHub\\other\\nested\\y', ctx)).toBe('nested/y');
    expect(formatDisplayPath('C:\\Users\\me\\GitHub\\apex-claude-2\\a.ts', ctx)).toBe(
      '~/GitHub/apex-claude-2/a.ts',
    );
    expect(formatDisplayPath('/Users/alice')).toBe('~');
    expect(formatDisplayPath('/home/bob/x')).toBe('~/x');
    expect(formatDisplayPath('/srv/me/x', { homeDir: '/srv/me' })).toBe('~/x');
    expect(formatDisplayPath('/home/bob/x', { homeDir: '/srv/me' })).toBe('/home/bob/x');
    expect(formatDisplayPath('D:\\data\\x', ctx)).toBe('D:/data/x');
    expect(formatDisplayPath('src\\lib\\a.ts', ctx)).toBe('src/lib/a.ts');
    expect(formatDisplayPath('https://example.com//a', ctx)).toBe('https://example.com//a');
  });
});

describe('location helpers', () => {
  it('formats display and raw forms', () => {
    const locs = [{ path: `${REPO}\\a.ts`, line: 7 }, { path: `${REPO}\\b.ts` }];
    expect(formatLocationDisplay(locs[0], ctx)).toBe('a.ts:7');
    expect(formatLocationRaw(locs[0])).toBe(`${REPO}\\a.ts:7`);
    expect(formatLocationsDisplay(locs, ctx)).toBe('a.ts:7, b.ts');
    expect(formatLocationsRaw(locs)).toBe(`${REPO}\\a.ts:7, ${REPO}\\b.ts`);
  });
});

describe('relativizeEmbeddedPaths', () => {
  const rel = (text: string) => relativizeEmbeddedPaths(text, ctx);

  it('rewrites known paths while preserving quotes, suffixes and punctuation', () => {
    expect(rel(`Read ${REPO}\\.agents\\skills\\main\\SKILL.md`)).toBe(
      'Read .agents/skills/main/SKILL.md',
    );
    expect(rel(`Edit "${REPO}\\my file.ts"`)).toBe('Edit "my file.ts"');
    expect(rel(`Write ${REPO}\\app\\foo.ts:10`)).toBe('Write app/foo.ts:10');
    expect(rel(`Search ${REPO}\\app\\foo.ts#L1-L20`)).toBe('Search app/foo.ts#L1-L20');
    expect(rel(`Compare (${REPO}\\a.ts), ${REPO}\\b.ts.`)).toBe('Compare (a.ts), b.ts.');
    expect(rel(`Search ${REPO}\\**\\*.ts`)).toBe('Search **/*.ts');
    expect(rel(`List ${REPO}\\app\\`)).toBe('List app/');
    expect(relativizeEmbeddedPaths('Read /Users/alice/repo/src/a.ts', { cwd: '/Users/alice/repo' })).toBe(
      'Read src/a.ts',
    );
  });

  it('handles roots containing spaces', () => {
    const spaced = { cwd: 'C:\\My Work\\repo' };
    expect(relativizeEmbeddedPaths('Read C:\\My Work\\repo\\a.ts now', spaced)).toBe('Read a.ts now');
  });

  it('leaves non-paths, URLs, slash commands, unknown paths and shell commands alone', () => {
    for (const text of [
      'Read /etc/hosts',
      'GET /api/v1/users',
      'Run /swarm now',
      'Fetch https://example.com/home/me/x?p=/home/me/y',
      `cd ${REPO}`,
      `git -C ${REPO} status`,
      `dir ${REPO} && echo`,
      `type ${REPO}\\a | more`,
      `$ ls ${REPO}`,
      'and/or the rest',
    ]) {
      expect(rel(text)).toBe(text);
    }
  });
});
