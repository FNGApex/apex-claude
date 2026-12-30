// A stand-in for `vibe-app-server`, with the message shapes recorded from Vibe 3.2.9. The text of a prompt picks what
// happens. $FAKE_VIBE_ACCOUNT is the answer to account/read, and
// $FAKE_VIBE_APPROVAL holds further fields for an approval request. Every request is appended to $FAKE_VIBE_LOG as a JSON line.
import { spawn } from 'node:child_process';
import { appendFileSync, renameSync, writeFileSync } from 'node:fs';
import readline from 'node:readline';

const {
  FAKE_VIBE_LOG: logFile,
  FAKE_VIBE_PROTOCOL: protocol,
  FAKE_VIBE_VERSION: version,
  FAKE_VIBE_TRUST: trust,
  FAKE_VIBE_ACCOUNT: account,
  FAKE_VIBE_APPROVAL: approval,
  FAKE_VIBE_INIT_ERROR: initError,
  FAKE_VIBE_START_ERROR: startError,
  FAKE_VIBE_STDERR_AND_EXIT: stderrAndExit,
  FAKE_VIBE_FAIL_IN: failIn,
  FAKE_VIBE_STALL_IN: stallIn,
  FAKE_VIBE_ORPHAN_ON: orphanOn,
  FAKE_VIBE_PID_FILE: pidFile,
  FAKE_VIBE_CHILD_PID_FILE: childPidFile,
  FAKE_VIBE_IGNORE_EOF: ignoreEof,
  MISTRAL_API_KEY: key,
} = process.env;
const STALL = Symbol('stall');
const rawProtocol = protocol === undefined ? 1 : (/^-?\d+$/.test(protocol) ? Number(protocol) : protocol);
const writeAtomic = (file, data) => {
  const tmp = `${file}.tmp`;
  writeFileSync(tmp, data);
  renameSync(tmp, file);
};
const spawnIndependentChild = () => {
  if (childPidFile) {
    const script =
      'const fs = require("node:fs");' +
      'const f = process.env.FAKE_VIBE_CHILD_PID_FILE;' +
      'fs.writeFileSync(f + ".tmp", String(process.pid));' +
      'fs.renameSync(f + ".tmp", f);' +
      'setInterval(() => {}, 60000);';
    const child = spawn(process.execPath, ['-e', script], {
      stdio: ['ignore', 'ignore', 'ignore'],
      env: { ...process.env, FAKE_VIBE_CHILD_PID_FILE: childPidFile },
      windowsHide: true,
    });
    child.unref();
  }
  if (pidFile) writeAtomic(pidFile, String(process.pid));
};
const stallWithChild = () => {
  spawnIndependentChild();
  return STALL;
};
const SID = '0e12963d-844e-813a-29c1-b979978a8fe1';
const LEVELS = ['low', 'medium', 'high'];
const model = (alias, requires = null) => ({ name: alias, alias, displayName: alias.toUpperCase(), thinking: 'high', thinkingLevels: LEVELS, requires });
const models = [model('mistral-large-4-0'), model('devstral-x'), model('locked', 'pro')];
const policies = ['ask', 'accept-edits', 'auto-approve'].map((name) => ({ name, displayName: name, description: '', safety: 'safe' }));
const active = { model: models[0], thinking: 'high', policy: policies[1] };
let turn = '';
let turns = 0;
let events = 0;
let calls = 0;
let tokens = 0;
const answers = new Map();
const steered = [];

const send = (m) => process.stdout.write(JSON.stringify({ jsonrpc: '2.0', ...m }) + '\n');
const event = (method, params) => send({ method, params: { eventId: ++events, sessionId: SID, ...params } });
const stats = () => ({
  contextTokens: tokens, sessionPromptTokens: tokens, sessionCompletionTokens: 0, sessionCachedTokens: 0,
  inputPricePerMillion: 0.7, outputPricePerMillion: 2.1, cachedInputPricePerMillion: 0.07,
});
const runtime = () => ({
  config: { activeModel: { ...active.model, thinking: active.thinking }, models },
  activeApprovalPolicy: active.policy, approvalPolicies: policies, stats: stats(), contextWindow: 400000,
});
const entry = (e) => event('history/entryAdded', { turnId: turn, entry: { sessionId: SID, turnId: turn, ...e } });
const patch = (entryId, ops) => event('history/entryUpdated', { turnId: turn, entryId, patch: ops });
const say = (id, text) => entry({ id, type: 'message', role: 'assistant', content: [{ type: 'text', text }] });
const end = (status, error = null) => {
  const id = turn;
  turn = '';
  event('turn/completed', { turn: { id, status, error, stopReason: null } });
};

async function run(text) {
  if (text === 'write') {
    const detail = { kind: 'file_write', toolName: 'file_system.write_file', display: { summary: 'Writing a.txt' }, input: { filePath: 'a.txt', content: 'hi' } };
    entry({ id: 'effect-1', type: 'effect', title: 'file_system.write_file', detail, state: { status: 'running', outputText: '' } });
    const decision = await new Promise((resolve) => {
      answers.set('cb-1', resolve);
      send({ id: ++calls, method: 'callback/call', params: { callback: { callbackId: 'cb-1', sessionId: SID, title: 'Approve', detail: { kind: 'approval', effect: detail, relatedEntryId: 'effect-1', choices: ['approve', 'approve_for_session', 'deny', 'cancel_turn'], ...JSON.parse(approval ?? '{}') } } } });
    });
    if (decision === 'cancel_turn') return end('interrupted');
    const ok = decision.startsWith('approve');
    patch('effect-1', ok
      ? [{ op: 'add', path: '/state/output', value: { filePath: '/w/a.txt', content: 'hi', previousContent: null } }, { op: 'replace', path: '/state/status', value: 'completed' }]
      : [{ op: 'add', path: '/state/error', value: { message: 'denied' } }, { op: 'replace', path: '/state/status', value: 'failed' }]);
  } else if (text === 'slow') {
    say('m-slow', 'tick');
    const id = turn;
    while (turn === id && steered.length === 0) await new Promise((r) => setTimeout(r, 10));
    if (turn !== id) return;
    say('m-steer', `steered: ${steered.shift()}`);
  } else if (text === 'fail') {
    return end('failed', { code: 'usage_limit', message: 'Your included usage is used up' });
  } else if (text === 'crash') {
    process.exit(3);
  } else {
    entry({ id: 'r', type: 'reasoning', text: 'hm' });
    say('m', 'Hel');
    patch('m', [{ op: 'append', path: '/content/0/text', value: 'lo' }]);
  }
  tokens += 1000;
  event('session/statsUpdated', { stats: stats(), contextWindow: 400000 });
  end('completed');
}

const methods = {
  initialize: () => {
    if (stallIn === 'initialize') return stallWithChild();
    if (stderrAndExit && failIn === 'initialize') {
      process.stderr.write(stderrAndExit + '\n');
      process.exit(4);
    }
    if (initError) throw JSON.parse(initError);
    return { serverInfo: { name: 'vibe-app-server', version: version ?? '3.2.9' }, protocolVersion: rawProtocol };
  },
  'session/start': () => {
    if (stallIn === 'session/start') return stallWithChild();
    if (stderrAndExit && (failIn ?? 'session/start') === 'session/start') {
      process.stderr.write(stderrAndExit + '\n');
      process.exit(4);
    }
    if (startError) throw JSON.parse(startError);
    if (!key) throw { code: 'unauthorized', message: 'Missing MISTRAL_API_KEY' };
    if (orphanOn === 'session/start') spawnIndependentChild();
    return { state: { session: { id: SID } } };
  },
  'session/resume': (p) => {
    if (p.sessionId !== SID) throw { code: 'not_found', message: `Session not found: ${p.sessionId}` };
    tokens = 5000;
    return { state: { session: { id: SID } } };
  },
  'session/ready/wait': () => ({ ready: true }),
  'session/stop': () => ({ closed: true }),
  'session/context/inject': () => ({ entries: [] }),
  'workspace/trust/status': () => ({ status: trust ?? 'untrusted' }),
  'account/read': () => ({ account: JSON.parse(account ?? '{"status":"ready"}') }),
  'runtime/read': () => ({ runtime: runtime() }),
  'config/model/write': (p) => {
    if (p.modelAlias) active.model = models.find((m) => m.alias === p.modelAlias);
    if (p.reasoningEffort) active.thinking = p.reasoningEffort;
    return { runtime: runtime() };
  },
  'session/approvalPolicy/update': (p) => {
    active.policy = policies.find((x) => x.name === p.approvalPolicy);
    return { runtime: runtime() };
  },
  'turn/start': (p) => {
    if (turn) throw { code: 'conflict', message: 'A turn is already running', data: { details: { active_turn_id: turn } } };
    turn = `turn-${++turns}`;
    const { id } = { id: turn };
    event('turn/started', { turn: { id, status: 'in_progress' } });
    setTimeout(() => void run(p.message.at(-1).text), 5);
    return { turn: { id, status: 'in_progress' } };
  },
  'turn/steer': (p) => {
    if (p.expectedTurnId !== turn) throw { code: 'stale_turn', message: 'stale' };
    steered.push(p.message[0].text);
    return { accepted: true };
  },
  'turn/interrupt': () => {
    setTimeout(() => end('interrupted'), 5);
    return { accepted: true };
  },
  'callback/result': (p) => {
    setTimeout(() => answers.get(p.result.callbackId)?.(p.result.output.decision.type), 1);
    return { accepted: true };
  },
};

readline
  .createInterface({ input: process.stdin })
  .on('line', (line) => {
    const { id, method, params } = JSON.parse(line);
    if (method && logFile) appendFileSync(logFile, JSON.stringify({ method, params }) + '\n');
    if (id === undefined || !method) return;
    try {
      if (!methods[method]) throw { code: 'method_not_found', message: method };
      const result = methods[method](params);
      if (result === STALL) return;
      send({ id, result });
    } catch (error) {
      send({ id, error });
    }
  })
  .on('close', () => {
    if (ignoreEof === '1') return;
    process.exit(0);
  });
