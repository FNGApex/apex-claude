import {
  formatDisplayPath,
  isPathWithinRoot,
  matchHomeDir,
  normalizePathSlashes,
  splitLineSuffix,
  type PathFormatContext,
} from './paths';
import type { ToolCallBlock } from './stream';

export type SkillScope = 'repo' | 'user' | 'builtin' | 'external';

export interface SkillFrontmatter {
  name?: string;
  description?: string;
  body: string;
  hasFrontmatter: boolean;
}

export interface SkillReadInfo {
  name: string;
  folderName: string;
  scope: SkillScope;
  rawPath: string;
  displayPath: string;
  isEntrypoint: boolean;
  supportingFile?: string;
  description?: string;
  body: string;
  hasFrontmatter: boolean;
  rawTextOutput: string;
}

const NON_READ_KINDS = new Set([
  'edit',
  'write',
  'delete',
  'execute',
  'terminal',
  'search',
  'move',
  'fetch',
  'think',
]);
const READ_NAME =
  /^(?:read_text_file|read(?:ing)?(?:[ _]?file)?|view(?:ing)?(?:[ _]?file)?|fs_read(?:_file)?|open_?file)(?![\w-])/i;
const PATH_KEYS = [
  'Path',
  'file_path',
  'path',
  'filePath',
  'AbsolutePath',
  'absolute_path',
  'target_file',
  'targetFile',
] as const;

function asRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

export function isReadToolCall(
  block: Pick<ToolCallBlock, 'toolKind' | 'title' | 'rawInput'>,
): boolean {
  const kind = (block.toolKind || '').trim().toLowerCase();
  if (kind === 'read') return true;
  if (NON_READ_KINDS.has(kind)) return false;
  const input = asRecord(block.rawInput);
  return [block.title, input?.toolName, input?.tool_name, input?.name].some(
    (name) => typeof name === 'string' && READ_NAME.test(name.trim().replace(/^mcp__.+?__/, '')),
  );
}

function pathFromTitle(title: string): string {
  let rest = (title || '').trim();
  const verb = READ_NAME.exec(rest);
  if (verb) rest = rest.slice(verb[0].length);
  rest = rest.replace(/^[\s:]+/, '').replace(/\s+\([^()]*\d[^()]*\)$/, '');

  const strip = (value: string): string =>
    splitLineSuffix(value.replace(/^[("'`[]+|[)"'`\],;.]+$/g, '')).base;
  const looksLikePath = (value: string): boolean => /[\\/]|\.[A-Za-z0-9]+$/.test(value);

  // An absolute file path that is the whole remainder may contain spaces.
  const whole = strip(rest);
  if (/^(?:[A-Za-z]:[\\/]|\\\\|\/|~[\\/])/.test(whole) && /\.[A-Za-z0-9]+$/.test(whole)) {
    return whole;
  }
  const quoted = /(["'`])(.+?)\1(?!\w)/.exec(rest);
  if (quoted && looksLikePath(strip(quoted[2]))) return strip(quoted[2]);
  return rest.split(/\s+/).map(strip).find(looksLikePath) ?? '';
}

export function extractReadTargetPath(
  block: Pick<ToolCallBlock, 'title' | 'locations' | 'rawInput'>,
): string {
  const location = block.locations?.[0]?.path;
  if (location) return location;
  const input = asRecord(block.rawInput);
  for (const key of PATH_KEYS) {
    const value = input?.[key];
    if (typeof value === 'string' && value.trim()) return value;
  }
  return pathFromTitle(block.title);
}

function unquote(value: string): string {
  if (value.length >= 2 && value.startsWith('"') && value.endsWith('"')) {
    return value
      .slice(1, -1)
      .replace(/\\(["\\nt])/g, (_, c: string) => (c === 'n' ? '\n' : c === 't' ? '\t' : c));
  }
  if (value.length >= 2 && value.startsWith("'") && value.endsWith("'")) {
    return value.slice(1, -1).replace(/''/g, "'");
  }
  return value;
}

function parseField(lines: string[], key: string): string | undefined {
  const start = lines.findIndex((line) => line.startsWith(`${key}:`));
  if (start === -1) return undefined;
  const first = lines[start].slice(key.length + 1).trim();
  const rest: string[] = [];
  for (let i = start + 1; i < lines.length; i++) {
    if (lines[i].trim() && !/^\s/.test(lines[i])) break;
    rest.push(lines[i]);
  }

  const block = /^([>|])[+-]?\d*$/.exec(first);
  let value: string;
  if (block) {
    const indents = rest.filter((l) => l.trim()).map((l) => l.length - l.trimStart().length);
    const indent = indents.length ? Math.min(...indents) : 0;
    const dedented = rest.map((l) => l.slice(indent).trimEnd()).join('\n');
    value = block[1] === '>' ? dedented.replace(/(?<!\n)\n(?!\n)/g, ' ') : dedented;
  } else {
    value = unquote([first, ...rest.map((l) => l.trim())].filter(Boolean).join(' '));
  }
  return value.trim() || undefined;
}

export function parseSkillFrontmatter(text: string): SkillFrontmatter {
  const unparsed: SkillFrontmatter = { body: text, hasFrontmatter: false };
  let lines = text.replace(/^\uFEFF/, '').split(/\r?\n/);
  if (/^Showing lines \d+-\d+ of \d+:?\s*$/.test(lines[0])) lines = lines.slice(1);

  const numbered = /^\s*\d+(?:→|\t)/;
  const firstLine = lines.find((line) => line.trim()) ?? '';
  if (numbered.test(firstLine)) lines = lines.map((line) => line.replace(numbered, ''));

  const open = lines.findIndex((line) => line.trim());
  if (open === -1 || lines[open].trimEnd() !== '---') return unparsed;
  const close = lines.findIndex((line, i) => i > open && /^(?:---|\.\.\.)\s*$/.test(line));
  if (close === -1) return unparsed;

  const header = lines.slice(open + 1, close);
  let bodyStart = close + 1;
  while (bodyStart < lines.length && !lines[bodyStart].trim()) bodyStart++;
  return {
    name: parseField(header, 'name'),
    description: parseField(header, 'description'),
    body: lines.slice(bodyStart).join('\n'),
    hasFrontmatter: true,
  };
}

function textFrom(value: unknown): string {
  if (typeof value === 'string') return value;
  if (!Array.isArray(value)) return '';
  return value
    .map((item) => asRecord(item)?.text)
    .filter((text): text is string => typeof text === 'string')
    .join('\n');
}

function extractTextOutput(block: Pick<ToolCallBlock, 'content' | 'rawOutput'>): string {
  const fromContent = (block.content ?? [])
    .filter((item) => item.type === 'text' && item.text)
    .map((item) => item.text as string)
    .join('\n');
  if (fromContent) return fromContent;
  const output = asRecord(block.rawOutput);
  return (
    textFrom(block.rawOutput) || textFrom(output?.output) || textFrom(output?.content)
  );
}

function resolveScope(path: string, ctx?: PathFormatContext): SkillScope {
  const anchored = `/${path}`.toLowerCase();
  if (anchored.includes('/builtin/skills/')) return 'builtin';

  const isAbsolute = /^(?:[A-Za-z]:\/|\/|~)/.test(path);
  if (!isAbsolute && /^(?:\.\/)?(?:(?:\.agents|\.claude|\.codex|\.gemini)\/)?skills\//i.test(path)) {
    return 'repo';
  }
  const roots = [ctx?.cwd, ...(ctx?.workspaceRoots ?? [])];
  for (const root of roots) {
    const rootPath = typeof root === 'string' ? root : root?.path;
    if (rootPath && isPathWithinRoot(path, rootPath)) return 'repo';
  }
  if (
    path.startsWith('~/') ||
    matchHomeDir(path) ||
    (ctx?.homeDir && matchHomeDir(path, ctx.homeDir)) ||
    /\/(?:config|\.claude|\.codex|\.gemini)\/skills\//.test(anchored)
  ) {
    return 'user';
  }
  return 'external';
}

export function extractSkillRead(
  block: Pick<
    ToolCallBlock,
    'toolKind' | 'title' | 'locations' | 'rawInput' | 'content' | 'rawOutput'
  >,
  ctx?: PathFormatContext,
): SkillReadInfo | null {
  if (!isReadToolCall(block)) return null;
  const rawPath = extractReadTargetPath(block);
  if (!rawPath) return null;

  const path = normalizePathSlashes(splitLineSuffix(rawPath.trim()).base);
  const segments = path.split('/');
  const isEntrypoint = segments[segments.length - 1].toLowerCase() === 'skill.md';
  let folderName = '';
  let supportingFile: string | undefined;
  if (isEntrypoint) {
    folderName = segments[segments.length - 2] ?? '';
  } else {
    const match = /^.*\/skills\/(?:\.system\/)?([^/]+)\/(.+)$/i.exec(`/${path}`);
    if (!match) return null;
    [, folderName, supportingFile] = match;
  }

  let displayPath = formatDisplayPath(rawPath, ctx);
  if (/\/apexcode\/harnesses\//i.test(path)) {
    const deep = /\/((?:builtin|config)\/skills\/.*)$/i.exec(normalizePathSlashes(displayPath));
    if (deep) displayPath = deep[1];
  }

  const rawTextOutput = extractTextOutput(block);
  const frontmatter = parseSkillFrontmatter(rawTextOutput);
  return {
    name: frontmatter.name || folderName || 'skill',
    folderName,
    scope: resolveScope(path, ctx),
    rawPath,
    displayPath,
    isEntrypoint,
    supportingFile,
    description: frontmatter.description,
    body: frontmatter.body,
    hasFrontmatter: frontmatter.hasFrontmatter,
    rawTextOutput,
  };
}
