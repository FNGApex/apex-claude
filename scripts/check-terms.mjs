// Lints the two-integration (T3 Code + ApexCode) skills and docs:
//   1. Line endings: zero checked files may hold CRLF.
//   2. Airtight cross-leakage guard:
//        - skills/apex-init/templates/t3/** must never contain ApexCode-only MCP tools or "ApexCode".
//        - skills/apex-init/templates/apexcode/** must never contain T3-only MCP tools or "T3 Code" / ".t3/".
//   3. Removed-integration guard: zero references to removed integrations (apex channel, mono-harness,
//      multi-agent, ListAgents, SendMessage, token-spend, usage-footer, output-styles) across skills,
//      README.md, and docs/design/orchestration.md.
//   4. Model-name neutrality in skills/: no hardcoded model family names (sonnet, opus, fable, mythos, haiku).
// Usage: node scripts/check-terms.mjs [path ...]   (default: skills README.md docs/design/orchestration.md)
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = resolve(fileURLToPath(new URL('..', import.meta.url)))
const DEFAULTS = ['skills', 'README.md', 'docs/design/orchestration.md', 'docs/design/agents.md']
const EXEMPT = new Set(['MIGRATION.md'])

const T3_ONLY = /\b(delegate_task|orchestrator_capabilities|t3_thread_\w+|t3_worktree_\w+|pull_request_review|T3 Code)\b|\.t3\//
const APEXCODE_ONLY = /\b(launch_thread|spawn_subagent|spawn_internal_subagent|delegate_worker|worker_status|list_sessions|apexcode-comms|ApexCode)\b/
const REMOVED = /\b(apex channel|mono-harness|multi-agent|ListAgents|SendMessage|token-spend|usage-footer|output-styles|--with-claude-mods|--with-output-style|--check-ponytail|ponytail)\b/i
const MODEL_NAMES = /\b(sonnet|opus|fable|mythos|haiku)\b/i

const errors = []
const fail = (file, line, msg) => errors.push(`${file}${line ? `:${line}` : ''}: ${msg}`)
const rel = p => relative(root, p).split('\\').join('/')

function collect(p) {
  const st = statSync(p)
  if (!st.isDirectory()) return /\.(md|mjs)$/.test(p) ? [p] : []
  return readdirSync(p).sort().flatMap(n => collect(join(p, n)))
}

const given = process.argv.slice(2)
const files = []
for (const arg of given.length ? given : DEFAULTS) {
  const p = resolve(root, arg)
  if (!existsSync(p)) {
    fail(arg, 0, 'does not exist')
    continue
  }
  files.push(...collect(p))
}

for (const file of [...new Set(files)]) {
  const name = rel(file)
  if (EXEMPT.has(name)) continue
  const text = readFileSync(file, 'utf8')
  if (text.includes('\r\n')) fail(name, 0, 'has CRLF line endings; use LF')

  const isT3Template = name.startsWith('skills/apex-init/templates/t3/')
  const isApexCodeTemplate = name.startsWith('skills/apex-init/templates/apexcode/')
  const isSkill = name.startsWith('skills/')

  text.split('\n').forEach((line, i) => {
    const ln = i + 1
    if (isT3Template && APEXCODE_ONLY.test(line)) {
      fail(name, ln, `ApexCode-only term "${line.match(APEXCODE_ONLY)[0]}" leaked into templates/t3: ${line.trim()}`)
    }
    if (isApexCodeTemplate && T3_ONLY.test(line)) {
      fail(name, ln, `T3-only term "${line.match(T3_ONLY)[0]}" leaked into templates/apexcode: ${line.trim()}`)
    }
    if (REMOVED.test(line)) {
      fail(name, ln, `removed-integration term "${line.match(REMOVED)[0]}" found: ${line.trim()}`)
    }
    if (isSkill && MODEL_NAMES.test(line)) {
      fail(name, ln, `hardcoded model name "${line.match(MODEL_NAMES)[0]}" in skill: ${line.trim()}`)
    }
  })
}

if (errors.length) {
  console.error(errors.join('\n'))
  process.exit(1)
}
console.log('check-terms: ok')
