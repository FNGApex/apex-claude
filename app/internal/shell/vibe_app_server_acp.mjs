#!/usr/bin/env node
// ApexCode ACP v1 stdio bridge over Mistral Vibe's app server (`vibe-app-server`, JSON-RPC over stdio), the interface
// that Vibe's own CLI uses. Vibe's `vibe-acp` has no mid-turn steering. Checked with Vibe 3.2.9.
// Managed by ApexCode — refreshed automatically when ApexCode launches a Vibe session.
//
// Usage: node vibe-app-server-acp.mjs <path to vibe-app-server>

import { spawn } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { existsSync, readFileSync } from 'node:fs';
import path from 'node:path';
import readline from 'node:readline';

const BRIDGE_VERSION = '0.1.0';
if (process.argv.includes('--version') || process.argv.includes('-v')) {
  process.stdout.write(`vibe-app-server-acp ${BRIDGE_VERSION}\n`);
  process.exit(0);
}

const serverPath = process.argv[2];
if (!serverPath) {
  process.stderr.write('usage: vibe-app-server-acp.mjs <path to vibe-app-server>\n');
  process.exit(2);
}

const ACP_PROTOCOL_VERSION = 1;
const APP_SERVER_PROTOCOL_VERSION = 1;
const CHECKED_VIBE_VERSION = '3.2.9';
const CODE_AUTH_REQUIRED = -32000;
const CODE_INVALID_PARAMS = -32602;
const CODE_METHOD_NOT_FOUND = -32601;
const CODE_INTERNAL_ERROR = -32603;

// How long a cancelled turn may take to end before its prompt is answered anyway.
const CANCEL_TIMEOUT_MS = 10000;
const SERVER_EXIT_TIMEOUT_MS = 3000;
// Running command output is resent whole on every change, so it is sent at most this often and only its tail.
const OUTPUT_INTERVAL_MS = 250;
const MAX_OUTPUT_CHARS = 64 * 1024;
const MAX_AGENTS_MD_CHARS = 64 * 1024;

const AUTH_ERROR_CODES = new Set(['unauthorized', 'invalid_api_key', 'sign_in_expired']);

function writeMsg(msg) {
  process.stdout.write(JSON.stringify({ jsonrpc: '2.0', ...msg }) + '\n');
}

function sendUpdate(sessionId, update) {
  writeMsg({ method: 'session/update', params: { sessionId, update } });
}

/** An error with the JSON-RPC code to answer the client with. */
class AcpError extends Error {
  constructor(code, message) {
    super(message);
    this.code = code;
  }
}

/** @type {Map<number, (msg: any) => void>} */
const clientCalls = new Map();
let nextClientCall = 0;

function callClient(method, params) {
  return new Promise((resolve, reject) => {
    const id = ++nextClientCall;
    clientCalls.set(id, (msg) => (msg.error ? reject(new Error(msg.error.message)) : resolve(msg.result)));
    writeMsg({ id, method, params });
  });
}

/** Every spawned `AppServer`, from `spawn()` until its `close`/`error` handler runs. @type {Set<AppServer>} */
const activeServers = new Set();
let closing = false;

function safeVersion(value) {
  return typeof value === 'string' && /^[0-9A-Za-z._-]{1,32}$/.test(value) ? value : 'unknown';
}

function safeProtocol(value) {
  if (typeof value === 'number' && Number.isInteger(value) && value >= 0) return String(value);
  if (typeof value === 'string' && /^\d{1,10}$/.test(value)) return value;
  return 'unknown';
}

/** Terminates a child process and all of its descendants. */
function killTree(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return Promise.resolve();
  const pid = child.pid;
  if (!pid) return Promise.resolve();
  if (process.platform === 'win32') {
    return new Promise((resolve) => {
      let settled = false;
      const done = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve();
      };
      const timer = setTimeout(done, 2000);
      timer.unref?.();
      try {
        const killer = spawn('taskkill', ['/PID', String(pid), '/T', '/F'], {
          stdio: 'ignore',
          windowsHide: true,
        });
        killer.on('error', () => {
          try {
            child.kill();
          } catch {
            // already exited
          }
          done();
        });
        killer.on('close', done);
      } catch {
        try {
          child.kill();
        } catch {
          // already exited
        }
        done();
      }
    });
  }
  try {
    process.kill(-pid, 'SIGKILL');
  } catch {
    try {
      child.kill('SIGKILL');
    } catch {
      // already exited
    }
  }
  return Promise.resolve();
}

/** One `vibe-app-server` process. It serves one session. */
class AppServer {
  constructor() {
    this.nextId = 0;
    /** @type {Map<number, { resolve: (v: any) => void, reject: (e: Error) => void }>} */
    this.calls = new Map();
    this.exited = false;
    this.version = '';
    /** @type {(method: string, params: any) => void} */
    this.onNotification = () => {};
    /** @type {(method: string, params: any) => Promise<any>} */
    this.onRequest = () => Promise.reject(new Error('not supported'));
    this.onExit = () => {};

    const isScript = /\.[cm]?js$/.test(serverPath);
    this.child = spawn(isScript ? process.execPath : serverPath, isScript ? [serverPath] : [], {
      stdio: ['pipe', 'pipe', 'pipe'],
      windowsHide: true,
      detached: process.platform !== 'win32',
    });
    activeServers.add(this);
    this.done = new Promise((resolve) => {
      const finish = (reason) => {
        if (this.exited) return;
        this.exited = true;
        activeServers.delete(this);
        const err = new Error(`vibe-app-server ${reason}`);
        for (const call of this.calls.values()) call.reject(err);
        this.calls.clear();
        this.onExit(err);
        resolve(undefined);
      };
      this.child.on('error', () => finish('could not be started'));
      this.child.on('close', (code, signal) => finish(`exited with ${signal || `code ${code}`}`));
    });
    this.child.stdin.on('error', () => {}); // a closed pipe is reported by 'close'
    // Drain stderr without buffering or forwarding it so provider secrets cannot leak.
    this.child.stderr.resume();
    readline.createInterface({ input: this.child.stdout }).on('line', (line) => this.handleLine(line));
  }

  handleLine(line) {
    let msg;
    try {
      msg = JSON.parse(line);
    } catch {
      return;
    }
    if (msg.method === undefined) {
      const call = this.calls.get(msg.id);
      this.calls.delete(msg.id);
      if (!call) return;
      if (msg.error) {
        const err = new Error(String(msg.error.message || msg.error.code || 'vibe-app-server error'));
        // Error codes are strings here, such as "conflict".
        Object.assign(err, { code: msg.error.code, data: msg.error.data, fromServer: true });
        call.reject(err);
      } else {
        call.resolve(msg.result ?? {});
      }
      return;
    }
    if (msg.id === undefined || msg.id === null) {
      this.onNotification(msg.method, msg.params ?? {});
      return;
    }
    this.onRequest(msg.method, msg.params ?? {}).then(
      (result) => this.write({ id: msg.id, result }),
      (err) => this.write({ id: msg.id, error: { code: 'method_not_found', message: String(err?.message ?? err) } }),
    );
  }

  write(msg) {
    if (!this.exited && !this.child.stdin.writableEnded) this.child.stdin.write(JSON.stringify({ jsonrpc: '2.0', ...msg }) + '\n');
  }

  request(method, params) {
    if (this.exited) return Promise.reject(new Error('vibe-app-server is not running'));
    return new Promise((resolve, reject) => {
      const id = ++this.nextId;
      this.calls.set(id, { resolve, reject });
      this.write({ id, method, params });
    });
  }

  async handshake() {
    const init = await this.request('initialize', {
      clientInfo: { name: 'apexcode', version: BRIDGE_VERSION, entrypoint: 'acp' },
      capabilities: { callbackKinds: ['approval'] },
    });
    this.version = safeVersion(init.serverInfo?.version);
    if (init.protocolVersion !== APP_SERVER_PROTOCOL_VERSION) {
      const proto = safeProtocol(init.protocolVersion);
      const err = new Error(
        `The installed Mistral Vibe ${this.version} uses app-server protocol ${proto}, but this ApexCode ` +
          `supports only protocol ${APP_SERVER_PROTOCOL_VERSION} (checked with Vibe ${CHECKED_VIBE_VERSION}). ` +
          'Update ApexCode, or install that version of Vibe.',
      );
      throw Object.assign(err, { safeBridgeError: true });
    }
    this.write({ method: 'initialized', params: {} });
    return this;
  }

  /** Closing stdin ends the server; its process tree is killed if that takes too long. */
  async close() {
    if (this.exited) return;
    try {
      this.child.stdin.end();
    } catch {
      // already closed
    }
    let timer;
    const timedOut = await Promise.race([
      this.done.then(() => false),
      new Promise((resolve) => {
        timer = setTimeout(() => resolve(true), SERVER_EXIT_TIMEOUT_MS);
      }),
    ]);
    clearTimeout(timer);
    if (timedOut && !this.exited) {
      await killTree(this.child);
      let killTimer;
      await Promise.race([
        this.done,
        new Promise((resolve) => {
          killTimer = setTimeout(resolve, SERVER_EXIT_TIMEOUT_MS);
        }),
      ]);
      clearTimeout(killTimer);
    }
  }

  /** Immediately kills the server and all descendants without waiting for graceful exit. */
  async forceClose() {
    if (this.exited) return;
    const deadline = Date.now() + SERVER_EXIT_TIMEOUT_MS;
    await killTree(this.child);
    try {
      this.child.stdin.end();
    } catch {
      // already closed
    }
    const remaining = Math.max(0, deadline - Date.now());
    let timer;
    await Promise.race([
      this.done,
      new Promise((resolve) => {
        timer = setTimeout(resolve, remaining);
      }),
    ]);
    clearTimeout(timer);
  }
}

async function startServer() {
  if (closing) throw new Error('vibe-app-server bridge is shutting down');
  const server = new AppServer();
  if (closing) {
    await server.forceClose();
    throw new Error('vibe-app-server bridge is shutting down');
  }
  try {
    const ready = await server.handshake();
    if (closing) {
      await server.forceClose();
      throw new Error('vibe-app-server bridge is shutting down');
    }
    return ready;
  } catch (err) {
    await server.forceClose();
    throw err;
  }
}

/** The server that `initialize` started; the first session takes it. @type {AppServer | null} */
let spareServer = null;

async function takeServer() {
  const server = spareServer;
  spareServer = null;
  if (closing) {
    if (server) await server.forceClose();
    throw new Error('vibe-app-server bridge is shutting down');
  }
  return server && !server.exited ? server : startServer();
}

/** @type {Map<string, VibeSession>} */
const sessions = new Map();

// ---- App server data to ACP ----

function pointerParts(pointer) {
  return pointer
    .split('/')
    .slice(1)
    .map((p) => p.replace(/~1/g, '/').replace(/~0/g, '~'));
}

/** Applies the app server's JSON patch, which also has "append" for strings and arrays, to doc in place. */
function applyPatch(doc, ops) {
  for (const { op, path: pointer, value } of Array.isArray(ops) ? ops : []) {
    const parts = pointerParts(String(pointer));
    const key = parts.pop();
    if (key === undefined) continue;
    let target = doc;
    for (const part of parts) target = target?.[part];
    if (target === null || typeof target !== 'object') continue;
    if (op === 'append') {
      if (Array.isArray(target[key])) target[key].push(...[].concat(value));
      else target[key] = String(target[key] ?? '') + String(value ?? '');
    } else if (op === 'remove') {
      if (Array.isArray(target)) target.splice(Number(key), 1);
      else delete target[key];
    } else if (op === 'add' && Array.isArray(target)) {
      target.splice(key === '-' ? target.length : Number(key), 0, value);
    } else if (op === 'add' || op === 'replace') {
      target[key] = value;
    }
  }
}

function entryText(entry) {
  if (entry.type === 'reasoning') return String(entry.text ?? '');
  return (Array.isArray(entry.content) ? entry.content : [])
    .filter((b) => b?.type === 'text')
    .map((b) => String(b.text ?? ''))
    .join('\n\n');
}

const TOOL_KINDS = {
  shell: 'execute',
  process: 'execute',
  file_edit: 'edit',
  file_write: 'edit',
  file_read: 'read',
  file_search: 'search',
  web_fetch: 'fetch',
  web_search: 'fetch',
};

const TOOL_STATUSES = {
  pending: 'pending',
  running: 'in_progress',
  blocked: 'in_progress',
  completed: 'completed',
  failed: 'failed',
  cancelled: 'failed',
  skipped: 'failed',
};

function toolTitle(entry) {
  const detail = entry.detail ?? {};
  const input = detail.input && typeof detail.input === 'object' ? detail.input : {};
  const agentSummary = [input.toolSummary, input.tool_summary, input.description].find((s) => typeof s === 'string');
  const summary = String(agentSummary || detail.display?.summary || entry.title || detail.toolName || 'tool')
    .replace(/\s+/g, ' ')
    .trim();
  const title = detail.kind === 'subagent' ? `[subagent] ${input.task || summary}` : summary;
  return title.length > 140 ? `${title.slice(0, 139)}…` : title;
}

function textContent(text) {
  return { type: 'content', content: { type: 'text', text } };
}

function outputText(state) {
  if (state.outputText) return String(state.outputText);
  const out = state.output;
  if (out === null || out === undefined) return '';
  if (typeof out === 'string') return out;
  if (Array.isArray(out.content)) {
    return out.content
      .map((c) => c?.text ?? '')
      .filter(Boolean)
      .join('\n');
  }
  for (const key of ['content', 'answer', 'response', 'matches', 'output']) {
    if (typeof out[key] === 'string' && out[key]) return out[key];
  }
  return JSON.stringify(out, null, 2);
}

/** The file changes of an edit: from its result once there is one, before that from what the model asked for. */
function toolDiffs(detail, state) {
  const input = detail.input ?? {};
  const out = state?.status === 'completed' ? state.output : null;
  if (detail.kind === 'file_write') {
    const file = String(out?.filePath ?? input.filePath ?? '');
    if (!file) return [];
    const newText = String(out?.content ?? input.content ?? '');
    return [{ type: 'diff', path: file, oldText: out?.previousContent ?? null, newText }];
  }
  if (detail.kind === 'file_edit') {
    const file = String(out?.file ?? input.filePath ?? '');
    if (!file) return [];
    if (out?.occurrences?.length) {
      return out.occurrences.map((o) => ({ type: 'diff', path: file, oldText: o.oldText, newText: o.newText }));
    }
    const changes = Array.isArray(input.changes) ? input.changes : [input];
    return changes
      .filter((c) => typeof c.newString === 'string')
      .map((c) => ({ type: 'diff', path: file, oldText: String(c.oldString ?? ''), newText: c.newString }));
  }
  return [];
}

function toolContent(detail, state) {
  const content = toolDiffs(detail, state);
  const failure = state?.error?.message || (state?.status === 'cancelled' || state?.status === 'skipped' ? state.reason : '');
  if (failure) content.push(textContent(String(failure)));
  else if (content.length === 0 && state) {
    const text = outputText(state);
    if (text) content.push(textContent(text.length > MAX_OUTPUT_CHARS ? `…${text.slice(-MAX_OUTPUT_CHARS)}` : text));
  }
  return content;
}

function toolCallFields(entry) {
  const detail = entry.detail ?? {};
  const file = detail.input?.filePath;
  const content = toolContent(detail, entry.state);
  return {
    title: toolTitle(entry),
    kind: TOOL_KINDS[detail.kind] ?? 'other',
    status: TOOL_STATUSES[entry.state?.status] ?? 'in_progress',
    rawInput: detail.input ?? {},
    ...(typeof file === 'string' && file ? { locations: [{ path: file }] } : {}),
    ...(content.length > 0 ? { content } : {}),
  };
}

const TODO_STATUSES = { pending: 'pending', in_progress: 'in_progress', completed: 'completed' };

function planEntries(entry) {
  const todos = entry.state?.output?.todos ?? entry.detail?.input?.todos;
  if (!Array.isArray(todos)) return null;
  return todos
    .filter((t) => TODO_STATUSES[t?.status])
    .map((t) => ({ content: String(t.content ?? ''), priority: String(t.priority ?? 'medium'), status: t.status }));
}

// ---- ACP to app server data ----

/** ACP prompt blocks as app server content blocks. */
function convertPrompt(blocks) {
  const out = [];
  for (const b of Array.isArray(blocks) ? blocks : []) {
    if (b?.type === 'text' && typeof b.text === 'string' && b.text) {
      out.push({ type: 'text', text: b.text });
    } else if (b?.type === 'resource' && typeof b.resource?.text === 'string') {
      out.push({ type: 'text', text: `<resource uri=${JSON.stringify(String(b.resource.uri ?? ''))}>\n${b.resource.text}\n</resource>` });
    } else if (b?.type === 'resource_link' && b.uri) {
      out.push({ type: 'text', text: `[${b.name || b.uri}](${b.uri})` });
    } else if (b?.type === 'image' && b.data) {
      out.push({
        type: 'image',
        attachment: {
          source: { kind: 'inline', data: b.data },
          alias: b.name || 'image',
          mimeType: b.mimeType || 'image/png',
        },
      });
    }
  }
  return out;
}

function pairs(list) {
  return Object.fromEntries((Array.isArray(list) ? list : []).filter((p) => p?.name).map((p) => [p.name, String(p.value ?? '')]));
}

function convertMcpServers(list, cwd) {
  const out = [];
  for (const s of Array.isArray(list) ? list : []) {
    if (!s?.name) continue;
    if (s.type === 'http') {
      out.push({ transport: 'streamable-http', name: s.name, url: String(s.url ?? ''), headers: pairs(s.headers) });
    } else if (s.command) {
      out.push({
        transport: 'stdio',
        name: s.name,
        command: String(s.command),
        args: Array.isArray(s.args) ? s.args.map(String) : [],
        env: pairs(s.env),
        cwd,
      });
    }
  }
  return out;
}

/** The AGENTS.md files from the repository root (or cwd, outside a repository) down to cwd. */
function projectInstructions(cwd) {
  const dirs = [];
  for (let dir = path.resolve(cwd); ; dir = path.dirname(dir)) {
    dirs.unshift(dir);
    if (existsSync(path.join(dir, '.git'))) break;
    if (path.dirname(dir) === dir) {
      dirs.splice(0, dirs.length, path.resolve(cwd));
      break;
    }
  }
  const parts = [];
  for (const dir of dirs) {
    const file = path.join(dir, 'AGENTS.md');
    try {
      const text = readFileSync(file, 'utf8').trim();
      if (text) parts.push(`# ${file}\n\n${text}`);
    } catch {
      // no AGENTS.md here
    }
  }
  return parts.join('\n\n').slice(0, MAX_AGENTS_MD_CHARS);
}

function asAcpError(err) {
  if (err instanceof AcpError) return err;
  if (AUTH_ERROR_CODES.has(err?.code)) return new AcpError(CODE_AUTH_REQUIRED, 'Mistral Vibe authentication required');
  if (err?.safeBridgeError === true) return new AcpError(CODE_INTERNAL_ERROR, String(err.message));
  if (err?.fromServer === true) return new AcpError(CODE_INTERNAL_ERROR, 'vibe-app-server request failed');
  return new AcpError(CODE_INTERNAL_ERROR, 'vibe-app-server request failed');
}

const PERMISSION_OPTIONS = {
  approve: { name: 'Allow once', kind: 'allow_once' },
  approve_for_session: { name: 'Allow for this session', kind: 'allow_always' },
  approve_permanently: { name: 'Always allow', kind: 'allow_always' },
  deny: { name: 'Reject', kind: 'reject_once' },
};

/**
 * The options for an approval, in the order of PERMISSION_OPTIONS whatever order Vibe uses: ApexCode's auto-approve takes
 * the first "allow_always", which must never be the permanent one, since that outlives the session.
 */
function permissionOptions(detail) {
  const offered = new Set(detail.choices ?? []);
  if (!offered.has('approve_for_session')) offered.delete('approve_permanently');
  let outside = '';
  if (detail.outsideDefaultScope) {
    // Vibe accepts only a one-time approval here. Without the path the user could not tell what to approve.
    offered.delete('approve_for_session');
    offered.delete('approve_permanently');
    if (!detail.resolvedPath?.trim()) offered.delete('approve');
    outside = ` (outside the workspace: ${detail.resolvedPath})`;
  }
  return Object.entries(PERMISSION_OPTIONS)
    .filter(([id]) => offered.has(id))
    .map(([optionId, { name, kind }]) => ({ optionId, name: optionId === 'approve' ? name + outside : name, kind }));
}

class VibeSession {
  /** @param {AppServer} server */
  constructor(server, cwd) {
    this.server = server;
    this.cwd = cwd;
    this.id = '';
    this.opened = false;
    this.runtime = null;
    this.lastOptions = '';
    this.lastUsage = '';
    /** Entries of the running turn. @type {Map<string, any>} */
    this.entries = new Map();
    /** Text already sent, by entry id. @type {Map<string, string>} */
    this.sentText = new Map();
    this.lastTextEntry = '';
    /** @type {Map<string, NodeJS.Timeout>} */
    this.outputTimers = new Map();
    /** The turn the server is running, whether or not a prompt started it. */
    this.activeTurn = '';
    /** @type {(() => void)[]} */
    this.idleWaiters = [];
    /** @type {Map<string, (turn: any) => void>} */
    this.turnWaiters = new Map();
    /** Turns that ended before their waiter was there. @type {Map<string, any>} */
    this.endedTurns = new Map();
    /** The prompt being answered. @type {{ cancelled: boolean, onCancel: () => void } | null} */
    this.prompt = null;
    /** @type {{ id: any, blocks: any[] }[]} */
    this.queue = [];

    server.onNotification = (method, params) => this.handleNotification(method, params);
    server.onRequest = (method, params) => this.handleRequest(method, params);
    server.onExit = (err) => {
      for (const resolve of this.turnWaiters.values()) resolve({ status: 'failed', error: { message: err.message } });
      this.turnWaiters.clear();
      this.setIdle();
      // Without its server the session is lost. Exit, so that ApexCode sees it and can resume the session.
      if (!closing && this.opened && sessions.get(this.id) === this) {
        process.stderr.write('vibe-app-server exited unexpectedly\n');
        setTimeout(() => process.exit(1), 50);
      }
    };
  }

  /** Starts a session, or resumes the one with sessionId. */
  async open(mcpServers, sessionId) {
    const servers = convertMcpServers(mcpServers, this.cwd);
    // ApexCode shows no question form for ACP agents. Vibe's cron tool lasts only as long as this process, while
    // ApexCode's schedule_task keeps its schedules.
    const disabledTools = ['ask_user_question'];
    if (servers.some((s) => s.name === 'apexcode')) disabledTools.push('cron');
    const agentConfig = { cwd: this.cwd, disabledTools, mcpServers: servers };
    const res = sessionId
      ? await this.server.request('session/resume', { sessionId, agentConfig, historyLimit: 1, interruptLeftTurn: true })
      : await this.server.request('session/start', { agentConfig, sessionOnly: true });
    this.id = String(res.state?.session?.id ?? '');
    if (!this.id) throw new Error('vibe-app-server returned no session id');
    try {
      await this.server.request('session/ready/wait', { sessionId: this.id, modelCatalog: true });
    } catch {
      // The models that are known so far are listed.
    }
    if (!sessionId) await this.addProjectInstructions();
    this.runtime = (await this.server.request('runtime/read', { sessionId: this.id })).runtime;
    this.lastOptions = JSON.stringify(this.configOptions());
    this.opened = true;
    // On resume this comes before the answer, so that ApexCode takes the earlier usage as its starting point.
    if (sessionId) this.sendUsage(this.runtime?.stats, this.runtime?.contextWindow);
    void this.sendAccountLimits();
  }

  /**
   * Reports the Vibe allowance of an account that signed in with Mistral. An API key has none, so nothing is sent for
   * one and ApexCode shows its usage as unavailable. Not checked with a real account yet.
   */
  async sendAccountLimits() {
    if (process.env.VIBE_AUTH_MECHANISM === 'api_key') return;
    try {
      const { account } = await this.server.request('account/read', { sessionId: this.id });
      if (account?.status !== 'ready' || account.apiKey || !account.budget) return;
      const { usagePercentage, resetAt, windows } = account.budget;
      const limits = [{ name: 'month', usedPercent: usagePercentage, resetsAt: resetAt }]
        .concat((windows ?? []).map((w) => ({ name: w.name, usedPercent: w.usagePercentage, resetsAt: w.resetsAt })))
        .filter((l) => Number.isFinite(l.usedPercent))
        .map((l) => ({ ...l, resetsAt: l.resetsAt ?? '' }));
      if (limits.length > 0) sendUpdate(this.id, { sessionUpdate: '_apexcode/account_limits', limits });
    } catch {
      // Usage is only shown. Without it the session works the same.
    }
  }

  /**
   * Vibe reads a project's AGENTS.md only in a folder that the user trusted, which would also load the project's hooks,
   * tools and MCP servers. That decision stays with the user, so only the text of AGENTS.md is added here.
   */
  async addProjectInstructions() {
    try {
      const trust = await this.server.request('workspace/trust/status', { cwd: this.cwd });
      if (trust.status !== 'untrusted') return;
      const text = projectInstructions(this.cwd);
      if (!text) return;
      await this.server.request('session/context/inject', {
        sessionId: this.id,
        input: [{ type: 'text', text: `Project instructions (AGENTS.md) for this workspace:\n\n${text}` }],
      });
    } catch {
      process.stderr.write('could not add the project AGENTS.md\n');
    }
  }

  // ---- Settings ----

  modes() {
    return (this.runtime?.approvalPolicies ?? []).map((p) => ({
      id: p.name,
      name: p.displayName || p.name,
      description: p.description || '',
    }));
  }

  currentMode() {
    return this.runtime?.activeApprovalPolicy?.name ?? '';
  }

  /** The models this account can use. Vibe also lists models that need another plan, and refuses a turn on them. */
  models() {
    return (this.runtime?.config?.models ?? []).filter((m) => !m.requires);
  }

  configOptions() {
    const active = this.runtime?.config?.activeModel ?? {};
    const levels = Array.isArray(active.thinkingLevels) ? active.thinkingLevels : [];
    const options = [
      {
        id: 'model',
        name: 'Model',
        category: 'model',
        type: 'select',
        currentValue: String(active.alias ?? ''),
        options: this.models().map((m) => ({ value: m.alias, name: m.displayName || m.alias })),
      },
    ];
    if (levels.length > 0) {
      options.push({
        id: 'thought_level',
        name: 'Thinking Level',
        category: 'thought_level',
        type: 'select',
        currentValue: String(active.thinking ?? ''),
        options: levels.map((l) => ({ value: l, name: l.charAt(0).toUpperCase() + l.slice(1) })),
      });
    }
    options.push({
      id: 'mode',
      name: 'Mode',
      category: 'mode',
      type: 'select',
      currentValue: this.currentMode(),
      options: this.modes().map((m) => ({ value: m.id, name: m.name, description: m.description })),
    });
    return options;
  }

  describe() {
    return {
      sessionId: this.id,
      modes: { currentModeId: this.currentMode(), availableModes: this.modes() },
      models: {
        currentModelId: String(this.runtime?.config?.activeModel?.alias ?? ''),
        availableModels: this.models().map((m) => ({
          modelId: m.alias,
          name: m.displayName || m.alias,
          _meta: { reasoningEfforts: (m.thinkingLevels ?? []).map((value) => ({ value })) },
        })),
      },
      configOptions: this.configOptions(),
    };
  }

  setRuntime(runtime, notify) {
    if (!runtime?.config) return;
    const mode = this.currentMode();
    this.runtime = runtime;
    const options = this.configOptions();
    const key = JSON.stringify(options);
    if (!this.opened || key === this.lastOptions) return;
    this.lastOptions = key;
    if (!notify) return;
    sendUpdate(this.id, { sessionUpdate: 'config_option_update', configOptions: options });
    if (this.currentMode() !== mode) {
      sendUpdate(this.id, { sessionUpdate: 'current_mode_update', currentModeId: this.currentMode() });
    }
  }

  async setOption(id, value) {
    let res;
    if (id === 'mode') {
      res = await this.server.request('session/approvalPolicy/update', { sessionId: this.id, approvalPolicy: value });
    } else {
      // sessionOnly: otherwise the pick also becomes the user's default for every other session.
      const pick = id === 'model' ? { modelAlias: value } : { reasoningEffort: value };
      res = await this.server.request('config/model/write', { sessionId: this.id, ...pick, sessionOnly: true });
    }
    this.setRuntime(res.runtime, false);
  }

  // ---- Events ----

  handleNotification(method, params) {
    if (method === 'runtime/updated') {
      this.setRuntime(params.runtime, true);
      return;
    }
    // Subagents run in sessions of their own. The tool call that started one reports its result.
    if (params.sessionId && this.id && params.sessionId !== this.id) return;
    switch (method) {
      case 'turn/started':
        this.activeTurn = String(params.turn?.id ?? '');
        return;
      case 'turn/completed':
        this.endTurn(params.turn ?? {});
        return;
      case 'turn/retrying':
        sendUpdate(this.id, {
          sessionUpdate: 'agent_thought_chunk',
          content: { type: 'text', text: `\n[Vibe is retrying: ${params.detail || params.category}]\n` },
        });
        return;
      case 'session/statsUpdated':
        this.sendUsage(params.stats, params.contextWindow);
        return;
      case 'session/updated': {
        const title = (params.patch ?? []).find((op) => op.path === '/title')?.value;
        if (typeof title === 'string' && title) sendUpdate(this.id, { sessionUpdate: 'session_info_update', title });
        return;
      }
      case 'history/entryAdded':
        if (params.entry?.id) {
          this.entries.set(params.entry.id, params.entry);
          this.showEntry(params.entry, true);
        }
        return;
      case 'history/entryUpdated': {
        const entry = this.entries.get(params.entryId);
        if (!entry) return;
        applyPatch(entry, params.patch);
        this.showEntry(entry, false);
        return;
      }
      default:
    }
  }

  showEntry(entry, added) {
    switch (entry.type) {
      case 'message':
        if (entry.role === 'assistant') this.showText(entry, 'agent_message_chunk');
        return;
      case 'reasoning':
        this.showText(entry, 'agent_thought_chunk');
        return;
      case 'effect':
        this.showTool(entry, added);
        return;
      case 'notice':
        if (added && (entry.level === 'warning' || entry.level === 'error') && entry.message) {
          this.lastTextEntry = '';
          sendUpdate(this.id, {
            sessionUpdate: 'agent_thought_chunk',
            content: { type: 'text', text: `\n[${entry.level}] ${entry.message}\n` },
          });
        }
        return;
      default:
    }
  }

  showText(entry, sessionUpdate) {
    const text = entryText(entry);
    const sent = this.sentText.get(entry.id) ?? '';
    if (text === sent) return;
    // Sent text cannot be taken back, so a rewritten entry is sent again in full.
    let chunk = text.startsWith(sent) ? text.slice(sent.length) : `\n\n${text}`;
    if (!sent && this.lastTextEntry === sessionUpdate) chunk = `\n\n${chunk}`;
    this.sentText.set(entry.id, text);
    this.lastTextEntry = sessionUpdate;
    if (chunk) sendUpdate(this.id, { sessionUpdate, content: { type: 'text', text: chunk } });
  }

  showTool(entry, added) {
    this.lastTextEntry = '';
    if (entry.detail?.kind === 'todo') {
      const entries = planEntries(entry);
      if (entries && entry.state?.status === 'completed') sendUpdate(this.id, { sessionUpdate: 'plan', entries });
      if (entry.state?.status !== 'failed') return;
    }
    if (added || entry.detail?.kind === 'todo') {
      sendUpdate(this.id, { sessionUpdate: 'tool_call', toolCallId: entry.id, ...toolCallFields(entry) });
      return;
    }
    const send = () => {
      clearTimeout(this.outputTimers.get(entry.id));
      this.outputTimers.delete(entry.id);
      sendUpdate(this.id, { sessionUpdate: 'tool_call_update', toolCallId: entry.id, ...toolCallFields(entry) });
    };
    if (TOOL_STATUSES[entry.state?.status] === 'in_progress') {
      if (!this.outputTimers.has(entry.id)) this.outputTimers.set(entry.id, setTimeout(send, OUTPUT_INTERVAL_MS));
    } else {
      send();
    }
  }

  sendUsage(stats, contextWindow) {
    if (!stats || !(stats.contextTokens > 0)) return;
    const update = { sessionUpdate: 'usage_update', used: stats.contextTokens, size: Number(contextWindow ?? 0) };
    // Vibe reports a model without a known price as 0. No cost is sent then, rather than a cost of zero.
    if (stats.inputPricePerMillion > 0 || stats.outputPricePerMillion > 0) {
      const cached = Number(stats.sessionCachedTokens ?? 0);
      const cachedPrice = stats.cachedInputPricePerMillion ?? stats.inputPricePerMillion;
      const amount =
        ((stats.sessionPromptTokens - cached) * stats.inputPricePerMillion +
          cached * cachedPrice +
          stats.sessionCompletionTokens * stats.outputPricePerMillion) /
        1e6;
      if (amount > 0) update.cost = { amount, currency: 'USD' };
    }
    const key = JSON.stringify(update);
    if (key === this.lastUsage) return;
    this.lastUsage = key;
    sendUpdate(this.id, update);
  }

  async handleRequest(method, params) {
    if (method !== 'callback/call') throw new Error(`Method not found: ${method}`);
    const callback = params.callback ?? {};
    if (callback.detail?.kind !== 'approval') return { callbackId: callback.callbackId, accepted: false };
    // The answer follows as a request of its own, after this acknowledgement.
    setImmediate(() => void this.askPermission(callback));
    return { callbackId: callback.callbackId, accepted: true };
  }

  async askPermission(callback) {
    const { detail } = callback;
    const options = permissionOptions(detail);
    const entry = { id: detail.relatedEntryId || callback.callbackId, title: callback.title, detail: detail.effect, state: { status: 'pending' } };
    let decision = 'cancel_turn';
    try {
      const { outcome } = await callClient('session/request_permission', {
        sessionId: this.id,
        toolCall: { toolCallId: entry.id, ...toolCallFields(entry) },
        options,
      });
      if (outcome?.outcome === 'selected' && options.some((o) => o.optionId === outcome.optionId)) decision = outcome.optionId;
    } catch {
      decision = 'deny';
    }
    try {
      await this.server.request('callback/result', {
        // A subagent's request belongs to the subagent's session.
        sessionId: callback.sessionId || this.id,
        result: {
          callbackId: callback.callbackId,
          output: {
            type: 'approval',
            decision: {
              type: decision,
              ...(decision === 'approve' && detail.outsideDefaultScope ? { allowOutsideDefaultScope: true } : {}),
            },
          },
        },
      });
    } catch {
      // The turn ended first, and with it the request.
    }
  }

  // ---- Turns ----

  setIdle() {
    this.activeTurn = '';
    for (const resolve of this.idleWaiters.splice(0)) resolve();
  }

  endTurn(turn) {
    for (const timer of this.outputTimers.values()) clearTimeout(timer);
    this.outputTimers.clear();
    this.entries.clear();
    this.sentText.clear();
    this.lastTextEntry = '';
    const id = String(turn.id ?? '');
    const resolve = this.turnWaiters.get(id);
    this.turnWaiters.delete(id);
    if (resolve) resolve(turn);
    else this.endedTurns.set(id, turn);
    this.setIdle();
  }

  waitIdle() {
    return this.activeTurn ? new Promise((resolve) => this.idleWaiters.push(() => resolve(undefined))) : Promise.resolve();
  }

  waitTurn(id) {
    const ended = this.endedTurns.get(id);
    if (ended) return Promise.resolve(ended);
    return new Promise((resolve) => this.turnWaiters.set(id, resolve));
  }

  /** Starts a turn once the server is idle: Vibe also starts turns itself, for example when a goal continues. */
  async startTurn(message, prompt) {
    for (;;) {
      await this.waitIdle();
      if (prompt.cancelled) return null;
      this.endedTurns.clear();
      try {
        const res = await this.server.request('turn/start', { sessionId: this.id, message, clientUserMessageId: randomUUID() });
        const id = String(res.turn?.id ?? '');
        if (!this.endedTurns.has(id)) this.activeTurn = id;
        return id;
      } catch (err) {
        const running = err?.code === 'conflict' ? err.data?.details?.active_turn_id : '';
        if (!running) throw err;
        if (!this.endedTurns.has(running)) this.activeTurn = running;
      }
    }
  }

  interrupt() {
    if (!this.activeTurn) return;
    this.server.request('turn/interrupt', { sessionId: this.id, expectedTurnId: this.activeTurn }).catch(() => {
      // It ended first.
    });
  }

  async runPrompt(blocks) {
    const message = convertPrompt(blocks);
    if (message.length === 0) return 'end_turn';
    let timer;
    const prompt = { cancelled: false, onCancel: () => {} };
    this.prompt = prompt;
    // Set once the turn has started, because a turn can only be interrupted by its id.
    const cancelTimeout = new Promise((resolve) => {
      prompt.onCancel = () => {
        timer ??= setTimeout(() => resolve({ status: 'interrupted' }), CANCEL_TIMEOUT_MS);
        this.interrupt();
      };
    });
    try {
      const turnId = await Promise.race([this.startTurn(message, prompt), cancelTimeout]);
      if (typeof turnId !== 'string') return 'cancelled';
      if (prompt.cancelled) this.interrupt();
      const turn = await Promise.race([this.waitTurn(turnId), cancelTimeout]);
      if (prompt.cancelled || turn.status === 'interrupted') return 'cancelled';
      if (turn.status === 'failed') {
        if (turn.error?.code === 'refusal') return 'refusal';
        const err = new Error(String(turn.error?.message || 'the Vibe turn failed'));
        throw Object.assign(err, { code: turn.error?.code, safeBridgeError: true });
      }
      if (turn.stopReason === 'limit') return 'max_turn_requests';
      if (turn.stopReason === 'length') return 'max_tokens';
      return 'end_turn';
    } finally {
      clearTimeout(timer);
      this.prompt = null;
    }
  }

  submit(id, blocks) {
    this.queue.push({ id, blocks });
    if (!this.prompt && this.queue.length === 1) void this.drain();
  }

  async drain() {
    while (this.queue.length > 0) {
      const { id, blocks } = this.queue[0];
      try {
        writeMsg({ id, result: { stopReason: await this.runPrompt(blocks) } });
        void this.sendAccountLimits();
      } catch (err) {
        const { code, message } = asAcpError(err);
        writeMsg({ id, error: { code, message } });
      }
      this.queue.shift();
    }
  }

  cancel() {
    // The first one is running; its own turn answers it.
    for (const queued of this.queue.splice(1)) writeMsg({ id: queued.id, result: { stopReason: 'cancelled' } });
    if (!this.prompt) return;
    this.prompt.cancelled = true;
    this.prompt.onCancel();
    for (const resolve of this.idleWaiters.splice(0)) resolve();
  }

  /** Adds a message to the running turn. False when there is no turn to add it to. */
  async steer(blocks) {
    const message = convertPrompt(blocks);
    if (message.length === 0) return true;
    if (!this.activeTurn || this.prompt?.cancelled) return false;
    try {
      await this.server.request('turn/steer', {
        sessionId: this.id,
        expectedTurnId: this.activeTurn,
        message,
        clientUserMessageId: randomUUID(),
      });
      return true;
    } catch (err) {
      if (err?.code === 'conflict' || err?.code === 'stale_turn' || !this.activeTurn) return false;
      throw err;
    }
  }

  async close() {
    sessions.delete(this.id);
    this.cancel();
    if (!this.server.exited && this.id) {
      // Saves the session. The process ends in any case.
      await Promise.race([
        this.server.request('session/stop', { sessionId: this.id }).catch(() => {}),
        new Promise((resolve) => setTimeout(resolve, SERVER_EXIT_TIMEOUT_MS)),
      ]);
    }
    await this.server.close();
  }
}

// ---- ACP methods ----

async function openSession(params, sessionId) {
  const cwd = path.resolve(String(params?.cwd || process.cwd()));
  const server = await takeServer();
  if (closing) {
    await server.forceClose();
    throw new Error('vibe-app-server bridge is shutting down');
  }
  const session = new VibeSession(server, cwd);
  try {
    await session.open(params?.mcpServers, sessionId);
    if (closing) {
      await session.server.forceClose();
      throw new Error('vibe-app-server bridge is shutting down');
    }
  } catch (err) {
    await session.server.forceClose();
    throw err;
  }
  sessions.set(session.id, session);
  return session.describe();
}

function findSession(params) {
  const session = sessions.get(String(params?.sessionId ?? ''));
  if (!session) throw new AcpError(CODE_INVALID_PARAMS, `unknown sessionId: ${params?.sessionId ?? ''}`);
  return session;
}

const OPTION_IDS = { model: 'model', thought_level: 'thought_level', effort: 'thought_level', mode: 'mode' };

const METHODS = {
  async initialize() {
    let version;
    if (!spareServer || spareServer.exited) {
      const server = await startServer();
      if (closing) {
        await server.forceClose();
        throw new Error('vibe-app-server bridge is shutting down');
      }
      version = server.version;
      if (!spareServer || spareServer.exited) {
        spareServer = server;
      } else {
        await server.forceClose();
      }
    } else {
      version = spareServer.version;
    }
    return {
      protocolVersion: ACP_PROTOCOL_VERSION,
      agentCapabilities: {
        loadSession: true,
        promptCapabilities: { image: true, embeddedContext: true },
        mcpCapabilities: { http: true, sse: false },
        sessionCapabilities: { close: {} },
        _meta: { steer: true, steering: { supported: true } },
      },
      agentInfo: { name: 'mistral-vibe', version },
    };
  },

  'session/new': (params) => openSession(params, ''),

  async 'session/load'(params) {
    const sessionId = String(params?.sessionId ?? '').trim();
    if (!sessionId) throw new AcpError(CODE_INVALID_PARAMS, 'session/load requires sessionId');
    // A session that this process already holds keeps its running turn.
    return sessions.get(sessionId)?.describe() ?? openSession(params, sessionId);
  },

  async 'session/close'(params) {
    await findSession(params).close();
    return {};
  },

  async 'session/set_mode'(params) {
    await findSession(params).setOption('mode', String(params?.modeId ?? ''));
    return {};
  },

  async 'session/set_model'(params) {
    await findSession(params).setOption('model', String(params?.modelId ?? ''));
    return {};
  },

  async 'session/set_config_option'(params) {
    const session = findSession(params);
    const option = OPTION_IDS[String(params?.configId ?? '').trim().toLowerCase()];
    if (!option) throw new AcpError(CODE_INVALID_PARAMS, `unknown config option: ${params?.configId ?? ''}`);
    await session.setOption(option, String(params?.value ?? ''));
    return { configOptions: session.configOptions() };
  },

  async 'session/steer'(params) {
    if (await findSession(params).steer(params?.prompt)) return { accepted: true, outcome: 'injected' };
    throw new AcpError(CODE_INVALID_PARAMS, 'no active turn to steer');
  },

  async '_session/steering'(params) {
    if (await findSession(params).steer(params?.prompt)) return { accepted: true, outcome: 'injected' };
    return { outcome: 'promptRequired', reason: 'noRunningTurn' };
  },
};

async function handleMessage(line) {
  let msg;
  try {
    msg = JSON.parse(line);
  } catch {
    return;
  }
  const { id, method, params } = msg;
  if (method === undefined) {
    const answer = clientCalls.get(id);
    clientCalls.delete(id);
    answer?.(msg);
    return;
  }
  if (method === 'session/cancel') {
    sessions.get(String(params?.sessionId ?? ''))?.cancel();
    return;
  }
  if (id === undefined || id === null) return;
  try {
    if (method === 'session/prompt') {
      // Answered when the turn ends. Steering and cancelling must be read before that.
      findSession(params).submit(id, params?.prompt);
      return;
    }
    if (!Object.hasOwn(METHODS, method)) throw new AcpError(CODE_METHOD_NOT_FOUND, `Method not found: ${method}`);
    writeMsg({ id, result: await METHODS[method](params) });
  } catch (err) {
    const { code, message } = asAcpError(err);
    writeMsg({ id, error: { code, message } });
  }
}

async function shutdown() {
  if (closing) return;
  closing = true;
  const servers = [...activeServers];
  spareServer = null;
  await Promise.allSettled(servers.map((s) => s.forceClose()));
  process.exit(0);
}

readline
  .createInterface({ input: process.stdin })
  .on('line', (line) => void handleMessage(line))
  .on('close', () => void shutdown());
process.on('SIGTERM', () => void shutdown());
process.on('SIGINT', () => void shutdown());
