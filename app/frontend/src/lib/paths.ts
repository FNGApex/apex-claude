import type { ToolLocation, Workspace } from './types';

export interface WorkspaceRootEntry {
  path: string;
  name?: string;
}

export interface PathFormatContext {
  cwd?: string;
  workspaceRoots?: readonly (string | WorkspaceRootEntry)[];
  homeDir?: string;
}

const DRIVE_OR_UNC = /^(?:[A-Za-z]:(?:\/|$)|\/\/)/;
const AUTO_HOME = /^(?:[A-Za-z]:\/[Uu][Ss][Ee][Rr][Ss]\/[^/]+|\/Users\/[^/]+|\/home\/[^/]+)(?=\/|$)/;
const LINE_SUFFIX = /(?:#L\d+(?:C\d+)?(?:-L?\d+(?:C\d+)?)?|:\d+(?::\d+)?(?:-\d+)?)$/;
const URL_SCHEME = /^[A-Za-z][A-Za-z0-9+.-]+:\/\//;

export function normalizePathSlashes(path: string): string {
  if (!path) return '';
  const slashed = path.replace(/\\/g, '/');
  const unc = slashed.startsWith('//');
  let out = slashed.replace(/\/{2,}/g, '/');
  if (unc) out = `/${out}`;
  if (out.length > 1 && out.endsWith('/') && !/^[A-Za-z]:\/$/.test(out)) {
    out = out.slice(0, -1);
  }
  return out;
}

function isWindowsStyle(raw: string, normalized: string): boolean {
  return raw.includes('\\') || DRIVE_OR_UNC.test(normalized);
}

export function isPathWithinRoot(filePath: string, rootPath: string): boolean {
  let file = normalizePathSlashes(filePath);
  let root = normalizePathSlashes(rootPath);
  if (!file || !root) return false;
  if (isWindowsStyle(filePath, file) || isWindowsStyle(rootPath, root)) {
    file = file.toLowerCase();
    root = root.toLowerCase();
  }
  if (file === root) return true;
  return file.startsWith(root.endsWith('/') ? root : `${root}/`);
}

/** Splits an optional trailing `:line[:col]` / `#Lx[-Ly]` suffix without eating drive letters. */
export function splitLineSuffix(path: string): { base: string; suffix: string } {
  const match = LINE_SUFFIX.exec(path);
  // A one-character base would be a drive letter (`C:12`), not a file.
  if (!match || match.index <= 1) return { base: path, suffix: '' };
  return { base: path.slice(0, match.index), suffix: match[0] };
}

function baseName(path: string): string {
  const normalized = normalizePathSlashes(path);
  const name = normalized.slice(normalized.lastIndexOf('/') + 1);
  return /^[A-Za-z]:$/.test(name) ? '' : name;
}

/** Path of `file` below `root`; both normalized and `file` already known to be within `root`. */
function relativeTo(file: string, root: string): string {
  return file.slice(root.length).replace(/^\//, '');
}

export function collectWorkspaceRoots(
  workspaces: readonly Pick<Workspace, 'name' | 'roots' | 'repos'>[],
): WorkspaceRootEntry[] {
  const out: WorkspaceRootEntry[] = [];
  const seen = new Set<string>();
  const add = (path: string, name: string): void => {
    const normalized = normalizePathSlashes(path);
    if (!normalized) return;
    const key = isWindowsStyle(path, normalized) ? normalized.toLowerCase() : normalized;
    if (seen.has(key)) return;
    seen.add(key);
    out.push({ path, name: name || baseName(path) });
  };
  for (const ws of workspaces) {
    const roots = ws.roots ?? [];
    for (const root of roots) {
      add(root, roots.length === 1 ? ws.name : baseName(root));
    }
    for (const repo of ws.repos ?? []) {
      add(repo.path, repo.name);
    }
  }
  return out;
}

/** The home directory prefix of a normalized path, or `''` when it is not under one. */
export function matchHomeDir(normalized: string, homeDir?: string): string {
  if (homeDir) {
    const home = normalizePathSlashes(homeDir);
    return isPathWithinRoot(normalized, home) ? normalized.slice(0, home.length) : '';
  }
  return AUTO_HOME.exec(normalized)?.[0] ?? '';
}

export function formatDisplayPath(rawPath: string, ctx?: PathFormatContext): string {
  const trimmed = (rawPath ?? '').trim();
  if (!trimmed) return '';
  if (URL_SCHEME.test(trimmed)) return trimmed;

  const { base, suffix } = splitLineSuffix(trimmed);
  const file = normalizePathSlashes(base);

  const cwd = normalizePathSlashes(ctx?.cwd ?? '');
  if (cwd && isPathWithinRoot(file, cwd)) {
    return `${relativeTo(file, cwd) || '.'}${suffix}`;
  }

  const roots = (ctx?.workspaceRoots ?? [])
    .map((entry) => (typeof entry === 'string' ? { path: entry, name: '' } : entry))
    .map((entry) => {
      const path = normalizePathSlashes(entry.path);
      return { path, name: entry.name || baseName(path) };
    })
    .filter((entry) => entry.path && entry.name)
    .sort((a, b) => b.path.length - a.path.length);
  for (const root of roots) {
    if (!isPathWithinRoot(file, root.path)) continue;
    const rel = relativeTo(file, root.path);
    return `${rel ? `${root.name}/${rel}` : root.name}${suffix}`;
  }

  const home = matchHomeDir(file, ctx?.homeDir);
  if (home) {
    const rel = relativeTo(file, home);
    return `${rel ? `~/${rel}` : '~'}${suffix}`;
  }
  return `${file}${suffix}`;
}

export function formatLocationDisplay(loc: ToolLocation, ctx?: PathFormatContext): string {
  const path = formatDisplayPath(loc.path, ctx);
  return loc.line !== undefined ? `${path}:${loc.line}` : path;
}

export function formatLocationRaw(loc: ToolLocation): string {
  return loc.line !== undefined ? `${loc.path}:${loc.line}` : loc.path;
}

export function formatLocationsDisplay(
  locations: readonly ToolLocation[],
  ctx?: PathFormatContext,
): string {
  return locations.map((loc) => formatLocationDisplay(loc, ctx)).join(', ');
}

export function formatLocationsRaw(locations: readonly ToolLocation[]): string {
  return locations.map(formatLocationRaw).join(', ');
}

const SHELL_OPERATOR = /&&|\||;|\$\(|`/;
const SHELL_COMMAND =
  /^\s*(?:\$ |(?:cd|git|npm|npx|pnpm|yarn|go|pwsh|powershell|bash|sh|cmd|node|python3?)\s)/;
const PATH_START = /[A-Za-z]:[\\/]|\\\\|\//g;

function escapeRegExp(text: string): string {
  return text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/** Matchers for known roots containing spaces, which plain whitespace tokenizing would split. */
function spacedRootMatchers(ctx?: PathFormatContext): RegExp[] {
  const roots = [
    ctx?.cwd,
    ctx?.homeDir,
    ...(ctx?.workspaceRoots ?? []).map((r) => (typeof r === 'string' ? r : r.path)),
  ];
  return roots
    .map((root) => normalizePathSlashes(root ?? ''))
    .filter((root) => /\s/.test(root))
    .sort((a, b) => b.length - a.length)
    .map(
      (root) =>
        new RegExp(
          `${root.split('/').map(escapeRegExp).join('[\\\\/]+')}(?![\\w-]|\\.\\w)`,
          DRIVE_OR_UNC.test(root) ? 'iy' : 'y',
        ),
    );
}

/** Drops sentence punctuation and unbalanced closing brackets from an unquoted path token. */
function trimTrailingPunctuation(token: string): string {
  const openers: Record<string, string> = { ')': '(', ']': '[', '}': '{' };
  let out = token;
  while (out) {
    const last = out[out.length - 1];
    const opener = openers[last];
    if (opener) {
      if (out.split(opener).length >= out.split(last).length) break;
    } else if (!'.,:!?…'.includes(last)) {
      break;
    }
    out = out.slice(0, -1);
  }
  return out;
}

function shouldRewrite(token: string, ctx?: PathFormatContext): boolean {
  const file = normalizePathSlashes(splitLineSuffix(token).base);
  const roots = [ctx?.cwd, ...(ctx?.workspaceRoots ?? [])];
  return (
    roots.some((root) => {
      const path = typeof root === 'string' ? root : root?.path;
      return !!path && isPathWithinRoot(file, path);
    }) ||
    !!(ctx?.homeDir && isPathWithinRoot(file, ctx.homeDir)) ||
    AUTO_HOME.test(file)
  );
}

export function relativizeEmbeddedPaths(text: string, ctx?: PathFormatContext): string {
  if (!text || SHELL_OPERATOR.test(text) || SHELL_COMMAND.test(text)) return text;

  const spaced = spacedRootMatchers(ctx);
  let out = '';
  let copied = 0;
  for (const match of text.matchAll(PATH_START)) {
    const start = match.index;
    if (start < copied) continue;
    const prev = start > 0 ? text[start - 1] : '';
    if (prev && !/[\s([{=,<"']/.test(prev)) continue;
    // Never touch anything inside a URL.
    if (/\S*:\/\/\S*$/.test(text.slice(0, start))) continue;

    let end = -1;
    if (prev === '"' || prev === "'") {
      const close = new RegExp(`${prev}(?!\\w)`, 'g');
      close.lastIndex = start;
      const found = close.exec(text);
      if (found && !text.slice(start, found.index).includes('\n')) end = found.index;
    }
    const quoted = end !== -1;
    if (!quoted) {
      let from = start;
      for (const matcher of spaced) {
        matcher.lastIndex = start;
        if (matcher.test(text)) {
          from = matcher.lastIndex;
          break;
        }
      }
      const rest = /[^\s"<>|]*/y;
      rest.lastIndex = from;
      end = from + (rest.exec(text)?.[0].length ?? 0);
    }

    let token = text.slice(start, end);
    if (!quoted) token = trimTrailingPunctuation(token);
    if (!token || !shouldRewrite(token, ctx)) continue;

    let display = formatDisplayPath(token, ctx);
    if (/[\\/]$/.test(token) && display !== '.') display += '/';
    out += text.slice(copied, start) + display;
    copied = start + token.length;
  }
  return out + text.slice(copied);
}
