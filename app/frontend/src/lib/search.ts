import { parseMessageSegments } from './markdown';
import { formatDisplayPath, type PathFormatContext } from './paths';
import { extractSkillRead, type SkillReadInfo } from './skillRead';
import {
  computeLineDiff,
  isCollapsibleBlock,
  toolDisplayTitle,
  type DiffBlock,
  type DiffLine,
  type DisplayBlock,
  type StreamBlock,
  type ToolCallBlock,
} from './stream';

export interface HighlightSpan {
  text: string;
  match: boolean;
  matchIndex: number;
  active: boolean;
}

export interface ScrollbackMatch {
  index: number;
  blockId: string;
  blockKind: StreamBlock['kind'];
  collapsible: boolean;
  /** Set when `blockId` resides inside a condensed `ToolGroupBlock`. */
  parentGroupId?: string;
}

export interface ScrollbackSearchResult {
  query: string;
  matches: ScrollbackMatch[];
  blockOffsets: Record<string, number>;
  blockMatchCounts: Record<string, number>;
}

/**
 * Counts non-overlapping case-insensitive occurrences of `query` inside `text`.
 */
export function countMatchesInText(text: string, query: string): number {
  const needle = query.trim().toLowerCase();
  if (!needle || !text) {
    return 0;
  }
  const haystack = text.toLowerCase();
  let count = 0;
  let pos = 0;
  while (pos <= haystack.length - needle.length) {
    const idx = haystack.indexOf(needle, pos);
    if (idx === -1) break;
    count++;
    pos = idx + needle.length;
  }
  return count;
}

/**
 * Splits `text` into structured plain-text spans with match/active flags.
 * Produces zero HTML — intended for direct Svelte `{#each}` rendering.
 */
export function splitHighlightSegments(
  text: string,
  query: string,
  baseMatchIndex = 0,
  activeMatchIndex = -1,
): HighlightSpan[] {
  if (!text) {
    return [];
  }
  const needle = query.trim().toLowerCase();
  if (!needle) {
    return [{ text, match: false, matchIndex: -1, active: false }];
  }

  const haystack = text.toLowerCase();
  const spans: HighlightSpan[] = [];
  let cursor = 0;
  let nextMatchIndex = baseMatchIndex;

  while (cursor < text.length) {
    const idx = haystack.indexOf(needle, cursor);
    if (idx === -1) {
      spans.push({
        text: text.slice(cursor),
        match: false,
        matchIndex: -1,
        active: false,
      });
      break;
    }
    if (idx > cursor) {
      spans.push({
        text: text.slice(cursor, idx),
        match: false,
        matchIndex: -1,
        active: false,
      });
    }
    const end = idx + needle.length;
    spans.push({
      text: text.slice(idx, end),
      match: true,
      matchIndex: nextMatchIndex,
      active: nextMatchIndex === activeMatchIndex,
    });
    nextMatchIndex++;
    cursor = end;
  }

  return spans;
}

export function formatToolJsonForSearch(value: unknown): string {
  if (value === undefined || value === null) return '';
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

/**
 * Extracts searchable text fragments from a stream block in the exact order they render.
 * Assistant blocks use `parseMessageSegments` so offsets match rendered prose + code segments.
 */
export function getBlockSearchTexts(block: StreamBlock, pathCtx?: PathFormatContext): string[] {
  switch (block.kind) {
    case 'user':
      return [block.text];
    case 'assistant':
      return parseMessageSegments(block.text).map((seg) =>
        seg.kind === 'code' ? seg.code : seg.text,
      );
    case 'thought':
      return [block.text];
    case 'tool_call': {
      const skill = extractSkillRead(block, pathCtx);
      if (skill) {
        const parts = [skill.name, skill.displayPath];
        if (skill.description) parts.push(skill.description);
        if (skill.body) parts.push(skill.body);
        for (const raw of [block.rawInput, block.rawOutput]) {
          if (raw !== undefined && raw !== null) parts.push(formatToolJsonForSearch(raw));
        }
        return parts;
      }
      const parts: string[] = [toolDisplayTitle(block, pathCtx)];
      if (block.rawInput !== undefined && block.rawInput !== null) {
        parts.push(formatToolJsonForSearch(block.rawInput));
      }
      for (const item of block.content) {
        if (item.type === 'text' && item.text) {
          parts.push(item.text);
        }
      }
      if (block.rawOutput !== undefined && block.rawOutput !== null) {
        parts.push(formatToolJsonForSearch(block.rawOutput));
      }
      return parts;
    }
    case 'diff': {
      const diff = computeLineDiff(block.oldText, block.newText);
      return [formatDisplayPath(block.path, pathCtx), ...diff.lines.map((line) => line.text)];
    }
    case 'a2a_message':
      return [block.summary, block.body];
    case 'plan':
      return block.entries.map((entry) => entry.content);
    case 'system':
      return [block.message];
  }
}

/**
 * Searches all display blocks (including inner blocks of `ToolGroupBlock`) for `query`
 * (case-insensitive plain substring) and returns ordered match descriptors plus per-block
 * start offsets and match counts.
 */
export function searchStreamBlocks(
  blocks: readonly DisplayBlock[],
  query: string,
  pathCtx?: PathFormatContext,
): ScrollbackSearchResult {
  const trimmed = query.trim();
  if (!trimmed) {
    return {
      query: '',
      matches: [],
      blockOffsets: {},
      blockMatchCounts: {},
    };
  }

  const matches: ScrollbackMatch[] = [];
  const blockOffsets: Record<string, number> = {};
  const blockMatchCounts: Record<string, number> = {};

  function scanStreamBlock(block: StreamBlock, parentGroupId?: string): number {
    const startOffset = matches.length;
    let blockCount = 0;
    const collapsible = isCollapsibleBlock(block);
    for (const fragment of getBlockSearchTexts(block, pathCtx)) {
      const count = countMatchesInText(fragment, trimmed);
      for (let i = 0; i < count; i++) {
        const entry: ScrollbackMatch = {
          index: matches.length,
          blockId: block.id,
          blockKind: block.kind,
          collapsible,
        };
        if (parentGroupId) {
          entry.parentGroupId = parentGroupId;
        }
        matches.push(entry);
      }
      blockCount += count;
    }
    if (blockCount > 0) {
      blockOffsets[block.id] = startOffset;
      blockMatchCounts[block.id] = blockCount;
    }
    return blockCount;
  }

  for (const block of blocks) {
    if (block.kind === 'tool_group') {
      const groupStartOffset = matches.length;
      let groupCount = 0;
      for (const child of block.blocks) {
        groupCount += scanStreamBlock(child, block.id);
      }
      if (groupCount > 0) {
        blockOffsets[block.id] = groupStartOffset;
        blockMatchCounts[block.id] = groupCount;
      }
      continue;
    }
    scanStreamBlock(block);
  }

  return {
    query: trimmed,
    matches,
    blockOffsets,
    blockMatchCounts,
  };
}

/** Returns each fragment's global match offset, walking `fragments` in render order. */
function fragmentOffsets(fragments: readonly string[], start: number, query: string): number[] {
  let cursor = start;
  return fragments.map((fragment) => {
    const offset = cursor;
    cursor += countMatchesInText(fragment, query);
    return offset;
  });
}

/** Match offsets for the fields of a normal (non-skill) tool call card. */
export function computeToolSearchOffsets(
  block: ToolCallBlock,
  blockMatchOffset: number,
  query: string,
  pathCtx?: PathFormatContext,
): { title: number; input: number; content: number[]; output: number } {
  const [title, input, ...rest] = fragmentOffsets(
    [
      toolDisplayTitle(block, pathCtx),
      formatToolJsonForSearch(block.rawInput),
      // One slot per content item so `content` stays index-aligned with `block.content`.
      ...block.content.map((item) => (item.type === 'text' ? (item.text ?? '') : '')),
      '',
    ],
    blockMatchOffset,
    query,
  );
  const output = rest.pop() as number;
  return { title, input, content: rest, output };
}

/** Match offsets for a skill-read card; `rawMatchCount` counts hits in raw input + output. */
export function computeSkillSearchOffsets(
  block: ToolCallBlock,
  skill: SkillReadInfo,
  blockMatchOffset: number,
  query: string,
): {
  name: number;
  path: number;
  description: number;
  body: number;
  input: number;
  output: number;
  rawMatchCount: number;
} {
  const rawInput = formatToolJsonForSearch(block.rawInput);
  const rawOutput = formatToolJsonForSearch(block.rawOutput);
  const [name, path, description, body, input, output] = fragmentOffsets(
    [skill.name, skill.displayPath, skill.description ?? '', skill.body, rawInput, rawOutput],
    blockMatchOffset,
    query,
  );
  const rawMatchCount = countMatchesInText(rawInput, query) + countMatchesInText(rawOutput, query);
  return { name, path, description, body, input, output, rawMatchCount };
}

export function computeDiffSearchOffsets(
  block: DiffBlock,
  diffLines: readonly DiffLine[],
  blockMatchOffset: number,
  query: string,
  pathCtx?: PathFormatContext,
): { path: number; lines: number[] } {
  const [path, ...lines] = fragmentOffsets(
    [formatDisplayPath(block.path, pathCtx), ...diffLines.map((line) => line.text)],
    blockMatchOffset,
    query,
  );
  return { path, lines };
}

export function stepMatchIndex(current: number, total: number, delta: 1 | -1): number {
  if (total <= 0) {
    return -1;
  }
  if (current < 0 || current >= total) {
    return delta === 1 ? 0 : total - 1;
  }
  return (current + delta + total) % total;
}
