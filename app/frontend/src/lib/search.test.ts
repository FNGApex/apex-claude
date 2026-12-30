import { describe, expect, it } from 'vitest';
import { extractSkillRead } from './skillRead';
import {
  computeDiffSearchOffsets,
  computeSkillSearchOffsets,
  computeToolSearchOffsets,
  countMatchesInText,
  getBlockSearchTexts,
  searchStreamBlocks,
  splitHighlightSegments,
  stepMatchIndex,
} from './search';
import {
  computeLineDiff,
  groupToolBlocks,
  type DiffBlock,
  type StreamBlock,
  type ToolCallBlock,
} from './stream';

describe('splitHighlightSegments', () => {
  it('returns unhighlighted text when query is empty or absent', () => {
    expect(splitHighlightSegments('hello world', '')).toEqual([
      { text: 'hello world', match: false, matchIndex: -1, active: false },
    ]);
    expect(splitHighlightSegments('hello world', '   ')).toEqual([
      { text: 'hello world', match: false, matchIndex: -1, active: false },
    ]);
    expect(splitHighlightSegments('', 'hello')).toEqual([]);
  });

  it('splits case-insensitive plain-text matches with continuous match indices and active flag', () => {
    const spans = splitHighlightSegments('Foo bar FOO baz foo', 'foo', 10, 11);
    expect(spans).toEqual([
      { text: 'Foo', match: true, matchIndex: 10, active: false },
      { text: ' bar ', match: false, matchIndex: -1, active: false },
      { text: 'FOO', match: true, matchIndex: 11, active: true },
      { text: ' baz ', match: false, matchIndex: -1, active: false },
      { text: 'foo', match: true, matchIndex: 12, active: false },
    ]);
  });

  it('preserves HTML/script characters as literal plain text spans', () => {
    const spans = splitHighlightSegments('<img onerror=x> <IMG>', 'img', 0, 0);
    expect(spans).toEqual([
      { text: '<', match: false, matchIndex: -1, active: false },
      { text: 'img', match: true, matchIndex: 0, active: true },
      { text: ' onerror=x> <', match: false, matchIndex: -1, active: false },
      { text: 'IMG', match: true, matchIndex: 1, active: false },
      { text: '>', match: false, matchIndex: -1, active: false },
    ]);
  });
});

describe('searchStreamBlocks', () => {
  const blocks: StreamBlock[] = [
    { id: 'user:1', kind: 'user', text: 'Check OAuth token' },
    {
      id: 'thought:2',
      kind: 'thought',
      text: 'Inspecting oauth middleware',
      collapsed: true,
    },
    {
      id: 'assistant:3',
      kind: 'assistant',
      text: 'Updated oauth handler:\n```go\nfunc VerifyOAuth() {}\n```',
    },
    {
      id: 'tool:tc1',
      kind: 'tool_call',
      toolCallId: 'tc1',
      title: 'Run oauth tests',
      toolKind: 'execute',
      status: 'completed',
      content: [{ type: 'text', text: 'PASS TestOAuth' }],
      locations: [],
      collapsed: true,
    },
    {
      id: 'diff:tc1:0',
      kind: 'diff',
      toolCallId: 'tc1',
      path: 'auth/oauth.go',
      oldText: 'old oauth\n',
      newText: 'new oauth\n',
      collapsed: true,
    },
    {
      id: 'a2a:4',
      kind: 'a2a_message',
      from: 'worker-1',
      summary: 'oauth done',
      body: 'verified oauth flow',
      collapsed: true,
    },
    {
      id: 'sys:5',
      kind: 'system',
      message: 'session resumed: oauth-1',
      level: 'info',
    },
  ];

  it('counts matches across user, assistant prose+code, collapsible blocks, and system blocks', () => {
    const result = searchStreamBlocks(blocks, 'oauth');
    expect(result.query).toBe('oauth');
    // user(1) + thought(1) + assistant prose(1) + assistant code(1) + tool title(1) + tool output(1)
    // + diff path(1) + diff del line(1) + diff add line(1) + a2a summary(1) + a2a body(1) + sys(1) = 12
    expect(result.matches).toHaveLength(12);
    expect(result.blockOffsets).toEqual({
      'user:1': 0,
      'thought:2': 1,
      'assistant:3': 2,
      'tool:tc1': 4,
      'diff:tc1:0': 6,
      'a2a:4': 9,
      'sys:5': 11,
    });
    expect(result.blockMatchCounts).toEqual({
      'user:1': 1,
      'thought:2': 1,
      'assistant:3': 2,
      'tool:tc1': 2,
      'diff:tc1:0': 3,
      'a2a:4': 2,
      'sys:5': 1,
    });
    expect(result.matches[1].collapsible).toBe(true);
    expect(result.matches[2].collapsible).toBe(false);
  });

  it('returns empty results on blank query and wraps navigation cleanly', () => {
    expect(searchStreamBlocks(blocks, '   ').matches).toEqual([]);
    expect(countMatchesInText('aaa', 'aa')).toBe(1);
    expect(stepMatchIndex(-1, 0, 1)).toBe(-1);
    expect(stepMatchIndex(-1, 3, 1)).toBe(0);
    expect(stepMatchIndex(-1, 3, -1)).toBe(2);
    expect(stepMatchIndex(2, 3, 1)).toBe(0);
    expect(stepMatchIndex(0, 3, -1)).toBe(2);
  });

  it('searches inside condensed tool_group blocks and tags parentGroupId', () => {
    const grouped = groupToolBlocks([
      {
        id: 'tool:1',
        kind: 'tool_call',
        toolCallId: '1',
        title: 'read oauth config',
        toolKind: 'read',
        status: 'completed',
        content: [],
        locations: [],
        collapsed: true,
      },
      {
        id: 'tool:2',
        kind: 'tool_call',
        toolCallId: '2',
        title: 'verify token',
        toolKind: 'execute',
        status: 'failed',
        content: [{ type: 'text', text: 'oauth error' }],
        locations: [],
        collapsed: true,
      },
    ]);

    const result = searchStreamBlocks(grouped, 'oauth');
    expect(result.matches).toHaveLength(2);
    expect(result.matches[0]).toMatchObject({
      blockId: 'tool:1',
      parentGroupId: 'tool_group:tool:1',
      collapsible: true,
    });
    expect(result.matches[1]).toMatchObject({
      blockId: 'tool:2',
      parentGroupId: 'tool_group:tool:1',
      collapsible: true,
    });
    expect(result.blockOffsets['tool_group:tool:1']).toBe(0);
    expect(result.blockMatchCounts['tool_group:tool:1']).toBe(2);
    expect(result.blockOffsets['tool:1']).toBe(0);
    expect(result.blockOffsets['tool:2']).toBe(1);
  });
});

describe('search offsets with workspace-relative paths and skill reads', () => {
  const pathCtx = { cwd: '/home/me/repo' };
  const skillBlock: ToolCallBlock = {
    id: 'tool:skill',
    kind: 'tool_call',
    toolCallId: 's',
    title: 'Read /home/me/repo/.agents/skills/needle/SKILL.md',
    toolKind: 'read',
    status: 'completed',
    rawInput: { path: '/home/me/repo/.agents/skills/needle/SKILL.md' },
    rawOutput: { output: 'needle raw' },
    content: [
      { type: 'text', text: '---\nname: needle\ndescription: a needle\n---\nneedle body needle' },
    ],
    locations: [],
    collapsed: true,
  };
  const plain: ToolCallBlock = {
    id: 'tool:plain',
    kind: 'tool_call',
    toolCallId: 'p',
    title: 'Edit /home/me/repo/needle.ts',
    toolKind: 'edit',
    status: 'completed',
    rawInput: { q: 'needle' },
    rawOutput: 'needle',
    content: [{ type: 'diff' }, { type: 'text', text: 'needle needle' }],
    locations: [],
    collapsed: true,
  };
  const diff: DiffBlock = {
    id: 'diff:p:0',
    kind: 'diff',
    toolCallId: 'p',
    path: '/home/me/repo/needle.ts',
    oldText: 'needle\n',
    newText: 'needle needle\n',
    collapsed: true,
  };

  it('aligns every offset helper with searchStreamBlocks, inside a tool_group', () => {
    const grouped = groupToolBlocks([skillBlock, plain, diff], undefined, true, pathCtx);
    const result = searchStreamBlocks(grouped, 'needle', pathCtx);
    const start = (id: string) => result.blockOffsets[id];
    const end = (id: string) => start(id) + result.blockMatchCounts[id];

    const skill = extractSkillRead(skillBlock, pathCtx)!;
    const s = computeSkillSearchOffsets(skillBlock, skill, start(skillBlock.id), 'needle');
    // name(1) path(1) description(1) body(2) rawInput(1) rawOutput(1)
    expect([s.name, s.path, s.description, s.body, s.input, s.output]).toEqual([0, 1, 2, 3, 5, 6]);
    expect(s.rawMatchCount).toBe(2);
    expect(end(skillBlock.id)).toBe(s.output + 1);

    const t = computeToolSearchOffsets(plain, start(plain.id), 'needle', pathCtx);
    expect(t).toEqual({ title: 7, input: 8, content: [9, 9], output: 11 });
    expect(end(plain.id)).toBe(t.output + 1);

    const lines = computeLineDiff(diff.oldText, diff.newText).lines;
    const d = computeDiffSearchOffsets(diff, lines, start(diff.id), 'needle', pathCtx);
    expect(d).toEqual({ path: 12, lines: [13, 14] });
    expect(end(diff.id)).toBe(16);
    expect(result.matches).toHaveLength(16);
    expect(result.blockMatchCounts['tool_group:tool:skill']).toBe(16);
  });

  it('searches the displayed path, not the absolute one, and leaves prose untouched', () => {
    expect(searchStreamBlocks([diff], '/home/me', pathCtx).matches).toHaveLength(0);
    expect(getBlockSearchTexts(diff, pathCtx)[0]).toBe('needle.ts');
    expect(getBlockSearchTexts(plain, pathCtx)[0]).toBe('Edit needle.ts');
    for (const kind of ['user', 'thought', 'assistant'] as const) {
      const text = 'see /home/me/repo/a.ts';
      expect(
        getBlockSearchTexts({ id: 'x', kind, text, collapsed: true } as StreamBlock, pathCtx),
      ).toEqual([text]);
    }
  });
});
