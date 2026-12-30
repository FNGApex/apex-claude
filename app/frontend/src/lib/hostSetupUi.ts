import type { BackendClient } from './backend';
import type { HostHarnessLogin, HostHarnessLoginPrompt } from './types';

// The desktop filters prompts and rechecks the full page (including query) at open time.
// Keep automatic actions limited to the three expected provider pages and prompt kinds.
export function setupPrompt(login: HostHarnessLogin): HostHarnessLoginPrompt | undefined {
  const p = login.prompt;
  if (login.state !== 'waiting' || !p?.url || !login.loginId || !login.accountId) return;
  if (login.expiresAt && !(Date.parse(login.expiresAt) > Date.now())) return;
  if (p.url.length > 4096 || /[\s"'<>\\`#]/.test(p.url)) return;
  const page = p.url.split('?', 1)[0];
  if (login.harness === 'codex' && p.kind === 'device-code' &&
      page === 'https://auth.openai.com/codex/device' && /^[A-Za-z0-9-]{4,32}$/.test(p.userCode ?? '')) return p;
  if (p.kind !== 'paste-code' || !login.acceptsInput) return;
  if (login.harness === 'claude' && [
    'https://claude.com/cai/oauth/authorize', 'https://claude.ai/oauth/authorize',
    'https://platform.claude.com/oauth/authorize', 'https://console.anthropic.com/oauth/authorize',
  ].includes(page)) return p;
  if (login.harness === 'agy' && [
    'https://accounts.google.com/o/oauth2/auth', 'https://accounts.google.com/o/oauth2/v2/auth',
  ].includes(page)) return p;
}

// Effects and manual retries use the same actions. Never surface browser or clipboard errors.
export async function openSetupPage(client: BackendClient, harness: string, page: string): Promise<string> {
  try {
    await client.openHostHarnessLogin(harness, page);
    return '';
  } catch {
    return 'Could not open the sign-in page. Try opening it again or skip this step.';
  }
}

export async function copySetupCode(code: string): Promise<string> {
  try {
    await navigator.clipboard.writeText(code);
    return 'Code copied.';
  } catch {
    return 'Could not copy the code. Select and copy it manually.';
  }
}
