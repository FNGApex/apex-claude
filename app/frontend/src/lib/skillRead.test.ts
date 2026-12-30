import { describe, expect, it } from 'vitest';
import {
  extractReadTargetPath,
  extractSkillRead,
  isReadToolCall,
  parseSkillFrontmatter,
} from './skillRead';
import type { ToolCallBlock } from './stream';

const REPO = 'C:\\Users\\me\\repo';
const DOC = '---\nname: orchestrator\ndescription: Runs things.\n---\n\n# Body\ntext';

function tool(partial: Partial<ToolCallBlock>): ToolCallBlock {
  return {
    id: 'tool:1',
    kind: 'tool_call',
    toolCallId: '1',
    title: '',
    toolKind: 'read',
    status: 'completed',
    content: [],
    locations: [],
    collapsed: true,
    ...partial,
  };
}

describe('isReadToolCall', () => {
  it('detects reads across harness naming and rejects other kinds', () => {
    for (const title of [
      'read_file',
      'view_file',
      'Read x',
      'ReadFile',
      'readFile',
      'fs_read',
      'open_file',
      'Reading a.ts',
      'mcp__fs__read_file',
    ]) {
      expect(isReadToolCall(tool({ toolKind: '', title }))).toBe(true);
      expect(isReadToolCall(tool({ toolKind: 'other', title }))).toBe(true);
    }
    expect(isReadToolCall(tool({ toolKind: 'read', title: 'anything' }))).toBe(true);
    for (const toolKind of ['edit', 'write', 'delete', 'execute', 'terminal', 'search', 'move', 'fetch', 'think']) {
      expect(isReadToolCall(tool({ toolKind, title: 'Read x' }))).toBe(false);
    }
    expect(isReadToolCall(tool({ toolKind: '', title: 'read_mcp_resource' }))).toBe(false);
    expect(isReadToolCall(tool({ toolKind: '', title: 'Ready check' }))).toBe(false);
  });
});

describe('extractReadTargetPath', () => {
  it('prefers locations, then rawInput keys, then the title', () => {
    expect(
      extractReadTargetPath(tool({ locations: [{ path: '/a' }], rawInput: { path: '/b' } })),
    ).toBe('/a');
    for (const key of ['Path', 'file_path', 'path', 'filePath', 'AbsolutePath', 'absolute_path', 'target_file', 'targetFile']) {
      expect(extractReadTargetPath(tool({ rawInput: { [key]: '/b' } }))).toBe('/b');
    }
    expect(extractReadTargetPath(tool({ title: 'Read C:\\a b\\SKILL.md:12' }))).toBe('C:\\a b\\SKILL.md');
    expect(extractReadTargetPath(tool({ title: 'Read "x/y z.md"' }))).toBe('x/y z.md');
    expect(extractReadTargetPath(tool({ title: 'Read .agents/skills/m/SKILL.md#L1-L20' }))).toBe(
      '.agents/skills/m/SKILL.md',
    );
    expect(extractReadTargetPath(tool({ title: 'Read SKILL.md (1 - 40)' }))).toBe('SKILL.md');
    expect(extractReadTargetPath(tool({ title: 'Read' }))).toBe('');
  });
});

describe('parseSkillFrontmatter', () => {
  it('parses plain frontmatter and strips it from the body', () => {
    expect(parseSkillFrontmatter(DOC)).toEqual({
      name: 'orchestrator',
      description: 'Runs things.',
      body: '# Body\ntext',
      hasFrontmatter: true,
    });
  });

  it('handles AGY headers, Claude line numbers, quotes and multiline values', () => {
    expect(parseSkillFrontmatter(`Showing lines 1-7 of 7\n${DOC}`).name).toBe('orchestrator');
    const numbered = DOC.split('\n')
      .map((line, i) => `     ${i + 1}→${line}`)
      .join('\n');
    expect(parseSkillFrontmatter(numbered)).toMatchObject({ name: 'orchestrator', body: '# Body\ntext' });
    expect(
      parseSkillFrontmatter('---\nname: "a \\"b\\""\ndescription: >\n  one\n  two\n...\nx'),
    ).toMatchObject({ name: 'a "b"', description: 'one two', body: 'x' });
    expect(parseSkillFrontmatter("---\nname: 'it''s'\ndescription: |\n  one\n  two\n---\n").description).toBe(
      'one\ntwo',
    );
    expect(parseSkillFrontmatter('---\ndescription: one\n  two\n---\n').description).toBe('one two');
  });

  it('returns the full text when there is no closed frontmatter', () => {
    for (const text of ['# Title', '---\nname: x', '']) {
      expect(parseSkillFrontmatter(text)).toEqual({ body: text, hasFrontmatter: false });
    }
  });
});

describe('extractSkillRead', () => {
  const ctx = { cwd: REPO };

  it('describes a repo SKILL.md read', () => {
    const rawPath = `${REPO}\\.agents\\skills\\main\\SKILL.md`;
    expect(
      extractSkillRead(tool({ locations: [{ path: rawPath }], content: [{ type: 'text', text: DOC }] }), ctx),
    ).toMatchObject({
      name: 'orchestrator',
      folderName: 'main',
      scope: 'repo',
      rawPath,
      displayPath: '.agents/skills/main/SKILL.md',
      isEntrypoint: true,
      supportingFile: undefined,
      description: 'Runs things.',
      body: '# Body\ntext',
      hasFrontmatter: true,
      rawTextOutput: DOC,
    });
  });

  it('recognizes supporting files and falls back to the folder name', () => {
    expect(
      extractSkillRead(
        tool({ rawInput: { path: '/home/me/.claude/skills/pr/references/a.md' }, rawOutput: { output: 'hi' } }),
      ),
    ).toMatchObject({
      name: 'pr',
      scope: 'user',
      isEntrypoint: false,
      supportingFile: 'references/a.md',
      body: 'hi',
    });
    expect(extractSkillRead(tool({ rawInput: { path: '/x/skills/readme.md' } }))).toBeNull();
  });

  it('assigns scopes in priority order', () => {
    const scope = (path: string) => extractSkillRead(tool({ rawInput: { path } }), ctx)?.scope;
    expect(scope(`${REPO}\\builtin\\skills\\a\\SKILL.md`)).toBe('builtin');
    expect(scope(`${REPO}\\skills\\a\\SKILL.md`)).toBe('repo');
    expect(scope('.agents/skills/a/SKILL.md')).toBe('repo');
    expect(scope('skills/a/SKILL.md')).toBe('repo');
    expect(scope('~/.codex/skills/a/SKILL.md')).toBe('user');
    expect(scope('D:\\cfg\\config\\skills\\a\\SKILL.md')).toBe('user');
    expect(scope('/opt/skills/a/SKILL.md')).toBe('external');
  });

  it('compacts deep ApexCode harness paths but keeps rawPath', () => {
    const path =
      'C:\\Users\\me\\AppData\\Roaming\\ApexCode\\harnesses\\accounts\\claude\\acc-1\\builtin\\skills\\dv\\SKILL.md';
    expect(extractSkillRead(tool({ rawInput: { file_path: path } }), ctx)).toMatchObject({
      rawPath: path,
      displayPath: 'builtin/skills/dv/SKILL.md',
      scope: 'builtin',
    });
  });

  it('ignores non-reads, pathless calls and ordinary files', () => {
    expect(extractSkillRead(tool({ toolKind: 'edit', rawInput: { path: 'a/SKILL.md' } }))).toBeNull();
    expect(extractSkillRead(tool({ title: 'Read' }))).toBeNull();
    expect(extractSkillRead(tool({ rawInput: { path: 'src/a.ts' } }))).toBeNull();
  });
});
