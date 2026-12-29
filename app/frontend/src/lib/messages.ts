import { summarizeA2ABody, type A2AMessageBlock, type SystemBlock } from './stream';

export type A2ASubtype = 'worker' | 'subagent' | 'brief' | 'report' | 'peer';

export interface ParsedA2AMessage {
  from: string;
  fromThreadId?: string;
  to?: string;
  toThreadId?: string;
  direction: 'incoming' | 'outgoing';
  subtype: A2ASubtype;
  summary: string;
  body: string;
  timestamp?: string;
}

export interface ParsedSwarmMessage {
  swarmId?: string;
  from: string;
  kind?: string;
  featureId?: string;
  summary: string;
  body: string;
  direction: 'incoming' | 'outgoing';
  timestamp?: string;
}

const OUTGOING_SWARM_AGENTS = new Set(['hitl', 'operator', 'user', 'human']);

export function isOutgoingSwarmAgent(agent: string): boolean {
  const normalized = agent.trim().toLowerCase();
  return OUTGOING_SWARM_AGENTS.has(normalized);
}

export function inferA2ASubtype(summary: string, from: string, body: string): A2ASubtype {
  const header = `${from}\n${summary}`.toLowerCase();
  const leadBody = body.replace(/\r\n/g, '\n').trimStart().slice(0, 240).toLowerCase();

  if (/\bworker\b/.test(header) || /\bworker\s+(?:brief|completed|complete|failed|failure|report|done|\d+)\b/.test(leadBody)) {
    return 'worker';
  }
  if (/\bsubagent\b/.test(header) || /\bsubagent\b/.test(leadBody.slice(0, 80))) {
    return 'subagent';
  }
  if (/\b(?:brief|launched\s+thread)\b/.test(header) || /^(?:task\s+)?brief\b|\blaunched\s+thread\b/.test(leadBody)) {
    return 'brief';
  }
  if (/\b(?:completed|failed|report)\b/.test(header) || /^(?:status\s*:\s*)?(?:completed|failed|report)\b/.test(leadBody)) {
    return 'report';
  }
  return 'peer';
}

export function formatMessageTimestamp(timestamp?: string): string {
  if (!timestamp) return '';
  const trimmed = timestamp.trim();
  if (!trimmed) return '';
  // Keep already-compact times like "14:05" verbatim; format ISO dates as HH:MM.
  if (/^\d{1,2}:\d{2}(:\d{2})?$/.test(trimmed)) return trimmed;
  const parsed = new Date(trimmed);
  if (Number.isNaN(parsed.getTime())) return trimmed;
  return parsed.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
}

export function extractMessagePreview(text: string, maxLen = 120): string {
  if (!text) return '';
  const cleaned = text
    .replace(/\r\n/g, '\n')
    // Replace fenced code markers with a space
    .replace(/```[\w-]*\n?/g, ' ')
    // Strip markdown images -> alt text
    .replace(/!\[([^\]]*)\]\([^)]+\)/g, '$1')
    // Strip markdown links -> label
    .replace(/\[([^\]]+)\]\([^)]+\)/g, '$1')
    // Strip leading heading, blockquote, and list markers per line
    .replace(/^[ \t]*(?:#{1,6}\s+|>\s?|[-*+]\s+|\d+\.\s+)/gm, '')
    // Strip inline emphasis/code delimiters
    .replace(/(\*\*|__|~~|`)/g, '')
    .replace(/(^|\s)[*_]([^*_\n]+)[*_](?=\s|$|[.,;:!?])/g, '$1$2')
    // Collapse whitespace
    .replace(/\s+/g, ' ')
    .trim();

  if (!cleaned) return '';
  const limit = Math.max(1, Math.floor(maxLen));
  const chars = Array.from(cleaned);
  if (chars.length <= limit) {
    return cleaned;
  }
  if (limit === 1) {
    return '…';
  }
  return `${chars.slice(0, limit - 1).join('').trimEnd()}…`;
}

export function parseA2AMessageBlock(block: A2AMessageBlock): ParsedA2AMessage {
  const body = block.body ?? '';
  const from = block.from?.trim() || block.fromThreadId?.trim() || 'unknown';
  const to = block.to?.trim() || block.toThreadId?.trim() || undefined;
  const summary = block.summary?.trim() || summarizeA2ABody(body);
  const direction: 'incoming' | 'outgoing' =
    block.direction === 'outgoing' ? 'outgoing' : 'incoming';

  const result: ParsedA2AMessage = {
    from,
    direction,
    subtype: inferA2ASubtype(summary, from, body),
    summary,
    body,
  };
  if (block.fromThreadId) result.fromThreadId = block.fromThreadId;
  if (to) result.to = to;
  if (block.toThreadId) result.toThreadId = block.toThreadId;
  if (block.timestamp) result.timestamp = block.timestamp;
  return result;
}

function splitSummaryAndBody(rest: string): { summary: string; body: string } {
  const normalized = rest.replace(/\r\n/g, '\n');
  const trimmedStart = normalized.replace(/^\n+/, '');
  const summaryMatch = /^Summary:[ \t]*([^\n]*)(?:\n|$)([\s\S]*)$/i.exec(trimmedStart);
  if (summaryMatch) {
    const summary = summaryMatch[1].trim();
    const body = summaryMatch[2].replace(/^\n+/, '').trimEnd();
    return { summary, body };
  }
  return { summary: '', body: trimmedStart.trimEnd() };
}

function extractTrailingThreadId(label: string): { label: string; threadId?: string } {
  const match = /^(.*?)\s*\(threadId:\s*([^)\n]+?)\)\s*$/i.exec(label.trim());
  if (!match) {
    return { label: label.trim() };
  }
  const cleanLabel = match[1].trim();
  const threadId = match[2].trim();
  return {
    label: cleanLabel || threadId,
    ...(threadId ? { threadId } : {}),
  };
}

const LEGACY_MESSAGE_RE =
  /^\[(A2A|ApexCode) message from ([^\]\n]+?)\](?::[ \t]*([^\n]*))?(?:\n|$)([\s\S]*)$/;

const LEGACY_SUBAGENT_RE =
  /^\[ApexCode subagent ([^\]\n]+?)\](?::[ \t]*([^\n]*))?(?:\n|$)([\s\S]*)$/i;

export function parseLegacyA2AEnvelope(text: string, timestamp?: string): ParsedA2AMessage | null {
  if (!text) return null;
  const normalized = text.replace(/\r\n/g, '\n').trimStart();
  if (!normalized.startsWith('[')) {
    return null;
  }

  const msgMatch = LEGACY_MESSAGE_RE.exec(normalized);
  if (msgMatch) {
    const rawSender = msgMatch[2].trim();
    const inlineTail = (msgMatch[3] ?? '').trim();
    const afterHeader = msgMatch[4] ?? '';
    const { label: from, threadId: fromThreadId } = extractTrailingThreadId(rawSender);

    let summary = '';
    let body = '';
    if (inlineTail) {
      const rest = afterHeader.replace(/^\n+/, '').trimEnd();
      if (rest) {
        summary = inlineTail;
        body = rest;
      } else {
        body = inlineTail;
      }
    } else {
      const parsed = splitSummaryAndBody(afterHeader);
      summary = parsed.summary;
      body = parsed.body;
    }

    const finalSummary = summary || summarizeA2ABody(body);
    const result: ParsedA2AMessage = {
      from: from || fromThreadId || 'unknown',
      direction: 'incoming',
      subtype: inferA2ASubtype(finalSummary, from, body),
      summary: finalSummary,
      body,
    };
    if (fromThreadId) result.fromThreadId = fromThreadId;
    if (timestamp) result.timestamp = timestamp;
    return result;
  }

  const subMatch = LEGACY_SUBAGENT_RE.exec(normalized);
  if (subMatch) {
    const rawLabel = subMatch[1].trim();
    const inlineTail = (subMatch[2] ?? '').trim();
    const afterHeader = subMatch[3] ?? '';
    const { label: parsedLabel, threadId: fromThreadId } = extractTrailingThreadId(rawLabel);

    let from = parsedLabel;
    let headerSummaryHint = '';
    const reportFromMatch = /^report\s+from\s+(.+)$/i.exec(parsedLabel);
    if (reportFromMatch) {
      from = reportFromMatch[1].trim();
      headerSummaryHint = 'subagent report';
    } else if (/^report$/i.test(parsedLabel)) {
      from = 'subagent';
      headerSummaryHint = 'subagent report';
    }

    let summary = '';
    let body = '';
    if (inlineTail) {
      const rest = afterHeader.replace(/^\n+/, '').trimEnd();
      if (rest) {
        summary = inlineTail;
        body = rest;
      } else {
        body = inlineTail;
      }
    } else {
      const parsed = splitSummaryAndBody(afterHeader);
      summary = parsed.summary;
      body = parsed.body;
    }

    const finalSummary = summary || summarizeA2ABody(body) || headerSummaryHint || 'subagent';
    const result: ParsedA2AMessage = {
      from: from || 'subagent',
      direction: 'incoming',
      subtype: 'subagent',
      summary: finalSummary,
      body,
    };
    if (fromThreadId) result.fromThreadId = fromThreadId;
    if (timestamp) result.timestamp = timestamp;
    return result;
  }

  return null;
}

const LEGACY_SWARM_PLAIN_RE = /^Swarm\s+(\S+)\s+\[([^\s\]]+)\s+from\s+([^\]\n]+?)\]:[ \t]*(.*)$/;
const LEGACY_SWARM_BRACKET_RE = /^\[Swarm(?:\s+([^\]\n]+?))?\]:[ \t]*(.*)$/;

export function parseSwarmSystemBlock(block: SystemBlock): ParsedSwarmMessage | null {
  if (block.swarm) {
    const s = block.swarm;
    const from = s.from?.trim() || 'swarm';
    const body = s.body ?? '';
    const summary =
      s.summary?.trim() ||
      (body ? extractMessagePreview(body) : '') ||
      s.kind?.trim() ||
      block.message;
    const result: ParsedSwarmMessage = {
      from,
      summary,
      body,
      direction: isOutgoingSwarmAgent(from) ? 'outgoing' : 'incoming',
    };
    if (s.swarmId) result.swarmId = s.swarmId;
    if (s.kind) result.kind = s.kind;
    if (s.featureId) result.featureId = s.featureId;
    if (block.timestamp) result.timestamp = block.timestamp;
    return result;
  }

  const message = block.message;
  if (!message) return null;
  const normalized = message.replace(/\r\n/g, '\n');
  const newlineIdx = normalized.indexOf('\n');
  const firstLine = (newlineIdx === -1 ? normalized : normalized.slice(0, newlineIdx)).trimEnd();
  const restBody = newlineIdx === -1 ? '' : normalized.slice(newlineIdx + 1).replace(/^\n+/, '').trimEnd();

  const plainMatch = LEGACY_SWARM_PLAIN_RE.exec(firstLine);
  if (plainMatch) {
    const swarmId = plainMatch[1].trim();
    const kind = plainMatch[2].trim();
    const from = plainMatch[3].trim();
    const label = plainMatch[4].trim();
    const summary = label || (restBody ? extractMessagePreview(restBody) : kind);
    const result: ParsedSwarmMessage = {
      swarmId,
      from,
      kind,
      summary,
      body: restBody,
      direction: isOutgoingSwarmAgent(from) ? 'outgoing' : 'incoming',
    };
    if (block.timestamp) result.timestamp = block.timestamp;
    return result;
  }

  const bracketMatch = LEGACY_SWARM_BRACKET_RE.exec(firstLine);
  if (bracketMatch) {
    const meta = (bracketMatch[1] ?? '').trim();
    const label = bracketMatch[2].trim();

    let swarmId: string | undefined;
    let kind: string | undefined;
    let from = 'swarm';

    const threePart = /^(\S+)\s+(\S+)\s+from\s+(.+)$/i.exec(meta);
    const twoPart = /^(\S+)\s+from\s+(.+)$/i.exec(meta);
    const fromOnly = /^from\s+(.+)$/i.exec(meta);

    if (threePart) {
      swarmId = threePart[1].trim();
      kind = threePart[2].trim();
      from = threePart[3].trim();
    } else if (twoPart) {
      kind = twoPart[1].trim();
      from = twoPart[2].trim();
    } else if (fromOnly) {
      from = fromOnly[1].trim();
    } else if (meta) {
      from = meta;
    }

    const summary = label || (restBody ? extractMessagePreview(restBody) : kind || 'swarm notice');
    const result: ParsedSwarmMessage = {
      from: from || 'swarm',
      summary,
      body: restBody,
      direction: isOutgoingSwarmAgent(from || 'swarm') ? 'outgoing' : 'incoming',
    };
    if (swarmId) result.swarmId = swarmId;
    if (kind) result.kind = kind;
    if (block.timestamp) result.timestamp = block.timestamp;
    return result;
  }

  return null;
}
