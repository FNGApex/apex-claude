<script lang="ts">
  import { getContext, tick, untrack } from 'svelte';
  import ApexLogo from './ApexLogo.svelte';
  import { isApexAgentSkill } from './apex';
  import { formatError, formatSafeError, harnessBadge, type BackendClient } from './backend';
  import { copyTextToClipboard } from './clipboard';
  import CollapsibleBlock from './CollapsibleBlock.svelte';
  import {
    HELP_TEXT,
    parseSlashCommand,
    pickQueuedPromptForUpArrow,
    resolveComposerUpArrowAction,
    resolvePermissionKey,
    resolvePromptSubmitDelivery,
    shouldSubmitPrompt,
  } from './commands';
  import {
    COMPOSER_MAX_ROWS,
    clearThreadDraft,
    computeComposerHeight,
    getPromptHistory,
    getThreadDraft,
    pushPromptHistory,
    removePromptHistoryEntry,
    setThreadDraft,
    stepPromptHistory,
    type PromptHistoryCursor,
  } from './drafts';
  import {
    envStateTone,
    formatSandboxBadge,
    formatThreadEnvBadge,
    sandboxModeLabel,
  } from './env';
  import ChatMarkdown from './ChatMarkdown.svelte';
  import HighlightedCode from './HighlightedCode.svelte';
  import HighlightedText from './HighlightedText.svelte';
  import MessageBubble from './MessageBubble.svelte';
  import { parseMessageSegments, type MessageSegment } from './markdown';
  import {
    formatMessageTimestamp,
    parseA2AMessageBlock,
    parseLegacyA2AEnvelope,
    parseSwarmSystemBlock,
  } from './messages';
  import type { PathFormatContext, WorkspaceRootEntry } from './paths';
  import PermissionPrompt from './PermissionPrompt.svelte';
  import QuestionCard from './QuestionCard.svelte';
  import VaultRequestPrompt, { type VaultRequestApprovePayload } from './VaultRequestPrompt.svelte';
  import {
    attachVoiceOwner,
    cancelVoiceRecording,
    dismissVoiceError,
    formatVoiceDuration,
    handleVoiceKeyDown,
    handleVoiceKeyUp,
    handleVoiceWindowBlur,
    stopVoiceRecording,
    toggleManualVoiceRecording,
    voiceSessionState,
    type VoiceTranscriptDeliveryMeta,
  } from './voiceSession.svelte';
  import { countMatchesInText, searchStreamBlocks, stepMatchIndex } from './search';
  import {
    expandBlock,
    groupToolBlocks,
    isDisplayCollapsibleBlock,
    MAX_CRASH_RETRIES,
    nextDisplayBlockFocus,
    prependHistoryPage,
    toggleBlock,
    toolDisplayTitle,
    type DisplayBlock,
    type SessionState,
  } from './stream';
  import type { ThreadRecord } from './threads';
  import {
    elementSwallowsKeybinds,
    isInsideCollapsibleOrStreamBlock,
    shouldAutoFocusComposer,
  } from './tuiNav';
  import {
    applyLiveSwarmLock,
    buildAgySwarmCommand,
    fetchLiveSwarm,
    hasOpenModal,
    hostedCommandNotice,
    hostModeLabel,
    isCrossAcpSwarmIntent,
    isSwarmBoardCommand,
    nonHealthyQuotaAccounts,
    swarmLockKey,
    swarmPowerLabel,
    visibleVaultRequests,
    worstQuotaStatus,
  } from './swarm';
  import type {
    AgentInfo,
    AgySwarmSnapshot,
    ApexSwarmSnapshot,
    EnvironmentStatus,
    FileMatch,
    PermissionResponse,
    QuestionResponse,
    PromptDeliveryMode,
    SkillSummary,
    SwarmQuotaHostContext,
    ThreadInfo,
    UsageSnapshot,
    VaultEntryRequest,
    VoiceStatus,
  } from './types';
  import {
    blockMeasureKey,
    buildLayoutMetrics,
    computeVirtualWindow,
    DEFAULT_VIEWPORT_HEIGHT,
    pruneMeasuredHeights,
    resolveOffscreenJumpTarget,
    rowPaddingTop,
  } from './virtual';
  import {
    bottomOffset,
    consumesScroll,
    createViewportSync,
    followsInput,
    followsScroll,
    listScrollTop,
    readerTarget,
    scrollKeyDirection,
    type ReaderLayout,
  } from './scrollState';

  interface Props {
    client: BackendClient;
    threadId: string;
    thread: ThreadRecord;
    agySwarm?: AgySwarmSnapshot | null;
    apexSwarm?: ApexSwarmSnapshot | null;
    usageSnapshot?: UsageSnapshot | null;
    envStatus?: EnvironmentStatus | null;
    workspaceEnvTarget?: string;
    workspaceEnvSummary?: string;
    workspaceRoots?: readonly (string | WorkspaceRootEntry)[];
    agents: AgentInfo[];
    focused: boolean;
    voiceStatus?: VoiceStatus | null;
    pendingVaultRequests?: VaultEntryRequest[];
    showSystemLogs?: boolean;
    showThoughts?: boolean;
    autoExpandTools?: boolean;
    midRunDelivery?: 'queue' | 'steer';
    minimalChrome?: boolean;
    onUpdateSession: (threadId: string, updater: (state: SessionState) => SessionState) => void;
    onResumeThread: (threadId: string) => Promise<void>;
    onRestartThread: (threadId: string) => Promise<void>;
    onArchiveThread?: (threadId: string) => Promise<void>;
    onDetachThread?: () => void;
    onRedockThread?: () => void;
    onOpenSettings?: () => void;
    onOpenVoiceSettings?: () => void;
    onOpenEnv?: (workspaceId?: string) => void;
    onOpenOnboarding?: () => void;
    onOpenSwarm?: (rootThreadId?: string) => void;
    onOpenVault?: () => void;
    onOpenBrowser?: (url?: string) => void;
    onOpenFileLink?: (filePath: string, lineStart?: number, lineEnd?: number) => void;
    onFocusPane?: () => void;
  }

  let {
    client,
    threadId,
    thread,
    agySwarm = null,
    apexSwarm = null,
    usageSnapshot,
    envStatus = null,
    workspaceEnvTarget = '',
    workspaceEnvSummary = '',
    workspaceRoots = [],
    agents,
    focused,
    voiceStatus = null,
    pendingVaultRequests = [],
    showSystemLogs = false,
    showThoughts = true,
    autoExpandTools = false,
    midRunDelivery = 'queue',
    minimalChrome = false,
    onUpdateSession,
    onResumeThread,
    onRestartThread,
    onArchiveThread,
    onDetachThread,
    onRedockThread,
    onOpenSettings,
    onOpenVoiceSettings,
    onOpenEnv,
    onOpenOnboarding,
    onOpenSwarm,
    onOpenVault,
    onOpenBrowser,
    onOpenFileLink,
    onFocusPane,
  }: Props = $props();

  const voiceShortcutLabel = 'Ctrl+Space';
  const voiceAltShortcutLabel = 'Ctrl+Shift+Space';
  const swarmQuotaCtx = getContext<SwarmQuotaHostContext | undefined>('apexcode:swarm-quota-context');

  const hostThreads = getContext<Map<string, ThreadInfo>>('apexcode:host-threads');
  let host = $derived(hostThreads?.get(threadId) ?? thread.info);
  let hosted = $derived(Boolean(host.remoteHostId || host.remoteSwarmId));
  let hostId = $derived(host.remoteHostId || 'local');
  let swarmId = $derived(host.remoteSwarmId);
  let hostLabel = $derived.by(() => {
    const mode = host.remoteNetworkMode ? hostModeLabel(host.remoteNetworkMode)
      : hostId === 'local' ? 'Local' : 'Host';
    const name = host.remoteHostName || (hostId !== 'local' ? hostId : '');
    return name ? mode + ': ' + name : mode;
  });
  let sleeping = $derived(host.swarmPowerState === 'sleeping');
  function lockHolder(info: ThreadInfo): string {
    return info.lockHolderLabel || info.swarmLock?.clientLabel || info.swarmLock?.clientId || 'another client';
  }
  // An unknown own client id makes every lock foreign, so taking it still needs a confirmation.
  function isForeignLock(info: ThreadInfo): boolean {
    const clientId = info.swarmLock?.clientId;
    return !info.lockOwned && Boolean(clientId) && clientId !== swarmQuotaCtx?.daemonStatus?.clientId;
  }
  let holder = $derived(lockHolder(host));
  let foreignLock = $derived(isForeignLock(host));
  let lockStatus = $derived(
    host.lockOwned ? 'Locked'
      : foreignLock ? 'Locked by ' + holder
      : host.swarmLock?.clientId ? 'Lock not held'
      : 'Lock holder unknown',
  );
  let hostAction = $state<'lock' | 'detach' | 'power' | null>(null);
  let confirmingLock = $state<string | null>(null);
  let lockKey = $derived(host.swarmLock?.clientId ? threadId + ':' + swarmLockKey(host.swarmLock) : null);
  function isViewOnly(): boolean {
    return hosted && (!host.lockOwned || hostAction === 'detach');
  }
  let viewOnly = $derived(isViewOnly());

  async function handleHostAction(action: 'lock' | 'detach' | 'power'): Promise<void> {
    if (hostAction || !hosted || (action === 'power' && isViewOnly())) return;
    const tid = threadId;
    const target = host;
    const targetHostId = hostId;
    const targetSwarmId = swarmId;
    const force = action === 'lock' && isForeignLock(target);
    if (force && confirmingLock !== lockKey) {
      confirmingLock = lockKey;
      return;
    }
    confirmingLock = null;
    hostAction = action;
    localError = null;
    try {
      let change: Partial<ThreadInfo>;
      if (action === 'detach') {
        await client.detachHostSession(tid);
        change = { lockOwned: false, swarmLock: null, lockHolderLabel: undefined };
      } else if (!targetSwarmId) {
        throw new Error('Missing swarm ID. Reattach from Swarm Hosts.');
      } else if (action === 'lock') {
        await acquireLock(tid, target, targetHostId, targetSwarmId, force);
        return;
      } else {
        const snapshot = sleeping
          ? await client.wakeSwarm(targetHostId, targetSwarmId)
          : await client.sleepSwarm(targetHostId, targetSwarmId);
        change = { swarmPowerState: snapshot.powerState };
      }
      // A newer roster can arrive before the RPC completes. Keep its ownership.
      if (hostThreads?.get(tid) === target) {
        hostThreads.set(tid, { ...target, ...change });
      }
    } catch (err) {
      if (tid === threadId) localError = formatSafeError(err);
    } finally {
      hostAction = null;
    }
  }

  async function acquireLock(
    tid: string,
    target: ThreadInfo,
    targetHostId: string,
    targetSwarmId: string,
    force: boolean,
  ): Promise<void> {
    try {
      const lock = await client.acquireSwarmLock(targetHostId, targetSwarmId, force);
      // The entry may have been replaced meanwhile. Only a newer lock outranks this one.
      const latest = hostThreads?.get(tid);
      if (latest && (latest.swarmLock?.fencingToken ?? 0) <= lock.fencingToken) {
        hostThreads.set(tid, {
          ...latest,
          swarmLock: { ...lock, lockId: '' },
          lockOwned: true,
          lockHolderLabel: undefined,
        });
      }
    } catch (err) {
      const live = await fetchLiveSwarm(client, targetHostId, targetSwarmId).catch(() => null);
      if (live) {
        if (hostThreads?.get(tid) === target) {
          hostThreads.set(tid, applyLiveSwarmLock(target, live.lock));
        }
        const latest = hostThreads?.get(tid);
        if (!force && latest && isForeignLock(latest)) {
          throw new Error(`Session locked by ${lockHolder(latest)}. Use Take Over Lock to take it.`);
        }
      }
      throw err;
    }
  }

  const initialDraft = getThreadDraft(untrack(() => threadId));
  let promptText = $state(initialDraft.text);
  let shellMode = $state(false);
  let historyCursor = $state<PromptHistoryCursor>({ index: null, draft: '' });
  let pulledQueuedText = $state<string | null>(null);
  let loadingHistory = $state(false);
  let actionBusy = $state(false);
  let respondingPermissionId = $state<string | null>(null);
  let respondingQuestionId = $state<string | null>(null);
  let resolvingVaultReqId = $state<string | null>(null);
  let vaultReqError = $state<string | null>(null);
  let localError = $state<string | null>(null);
  let localNotice = $state<string | null>(null);
  let pinnedToBottom = $state(true);
  let lastThreadId = $state(untrack(() => threadId));
  let threadSwitches = 0;

  // Push-to-talk local Voice Mode state (100% local whisper.cpp, persisted at module scope)
  let voiceTranscriptEl = $state<HTMLDivElement | null>(null);
  let isMyVoiceSession = $derived(voiceSessionState.activeOwnerId === threadId);
  let pttSnapshot = $derived(
    isMyVoiceSession
      ? voiceSessionState.snapshot
      : { state: 'idle' as const, level: 0, durationMs: 0, previewText: '', error: null },
  );
  let manualMicToggled = $derived(isMyVoiceSession && voiceSessionState.manualToggled);
  let voiceError = $derived(
    voiceSessionState.errorOwnerId === threadId ? voiceSessionState.voiceError : null,
  );
  let isOtherVoiceSessionActive = $derived(
    voiceSessionState.activeOwnerId !== null &&
      voiceSessionState.activeOwnerId !== threadId &&
      voiceSessionState.snapshot.state !== 'idle',
  );

  $effect(() => {
    // Track previewText & state so the wrapping live transcript always stays scrolled to the newest words.
    const _text = pttSnapshot.previewText;
    const _state = pttSnapshot.state;
    const el = voiceTranscriptEl;
    if (el && (_state === 'recording' || _state === 'transcribing') && _text) {
      el.scrollTop = el.scrollHeight;
    }
  });

  let matchingVaultRequests = $derived(
    visibleVaultRequests(pendingVaultRequests, { threadId, focused, viewOnly }),
  );
  let activeVaultRequest = $derived(matchingVaultRequests[0] ?? null);

  function insertVoiceTranscript(text: string, meta?: VoiceTranscriptDeliveryMeta): void {
    const clean = text.trim();
    if (!clean) return;
    pulledQueuedText = null;
    if (promptEl && typeof promptEl.selectionStart === 'number' && promptText.length > 0) {
      const start = promptEl.selectionStart;
      const end = promptEl.selectionEnd ?? start;
      const before = promptText.slice(0, start);
      const after = promptText.slice(end);
      const padLeft = before.length > 0 && !/\s$/.test(before) ? ' ' : '';
      const padRight = after.length > 0 && !/^\s/.test(after) ? ' ' : '';
      promptText = `${before}${padLeft}${clean}${padRight}${after}`;
    } else if (promptText.trim().length === 0) {
      promptText = clean;
    } else {
      const sep = /\s$/.test(promptText) ? '' : ' ';
      promptText = `${promptText}${sep}${clean}`;
    }
    dismissVoiceError(threadId);
    void tick().then(() => {
      resizePrompt();
      promptEl?.focus();
    });
    if (!viewOnly && voiceStatus?.config.autoSend && !meta?.recovered) {
      void handleSubmit();
    }
  }

  function handleMicToggle(): void {
    if (viewOnly || isOtherVoiceSessionActive) return;
    onFocusPane?.();
    void toggleManualVoiceRecording(threadId);
  }

  async function handleApproveVaultRequest(
    req: VaultEntryRequest,
    payload: VaultRequestApprovePayload,
  ): Promise<void> {
    // A thread's own request belongs to the lock holder; a global one can be answered from any view.
    if (req.threadId && isViewOnly()) return;
    if (resolvingVaultReqId === payload.requestId) return;
    resolvingVaultReqId = payload.requestId;
    vaultReqError = null;
    try {
      await client.resolvePendingVaultRequest({
        requestId: payload.requestId,
        approved: true,
        credential: payload.credential,
      });
    } catch (err) {
      vaultReqError = formatError(err);
    } finally {
      resolvingVaultReqId = null;
    }
  }

  async function handleDenyVaultRequest(req: VaultEntryRequest, reason: string): Promise<void> {
    if (req.threadId && isViewOnly()) return;
    if (resolvingVaultReqId === req.id) return;
    resolvingVaultReqId = req.id;
    vaultReqError = null;
    try {
      await client.resolvePendingVaultRequest({
        requestId: req.id,
        approved: false,
        reason,
      });
    } catch (err) {
      vaultReqError = formatError(err);
    } finally {
      resolvingVaultReqId = null;
    }
  }

  // Slash command & custom skills autocomplete menu
  interface SlashMenuItem {
    cmd: string;
    usage?: string;
    description: string;
    source: 'builtin' | 'skill' | 'agent';
    submitImmediately?: boolean;
  }
  const BUILTIN_SLASH_ITEMS: readonly SlashMenuItem[] = [
    { cmd: '/mode', usage: '/mode <id>', description: 'Switch ACP permission/operation mode', source: 'builtin' },
    { cmd: '/model', usage: '/model <id>', description: 'Switch active ACP model', source: 'builtin' },
    { cmd: '/effort', usage: '/effort <level>', description: 'Switch reasoning/thinking effort level', source: 'builtin' },
    { cmd: '/swarm', usage: '/swarm [task | --apex task | board]', description: 'Start persistent cross-ACP or AGY swarm, or open board', source: 'builtin' },
    { cmd: '/improve', usage: '/improve [filter]', description: 'Run sign-off reflection Improvement Cycle', source: 'builtin' },
    { cmd: '/rename', usage: '/rename <title>', description: 'Rename thread & window title', source: 'builtin' },
    { cmd: '/resume', description: 'Resume ACP session preserving scrollback', source: 'builtin', submitImmediately: true },
    { cmd: '/restart', description: 'Start a fresh ACP session', source: 'builtin', submitImmediately: true },
    { cmd: '/stop', description: 'Stop ACP agent process', source: 'builtin', submitImmediately: true },
    { cmd: '/archive', description: 'Archive and settle chat session', source: 'builtin', submitImmediately: true },
    { cmd: '/cancel', description: 'Cancel active turn', source: 'builtin', submitImmediately: true },
    { cmd: '/clear', description: 'Clear local chat scrollback', source: 'builtin', submitImmediately: true },
    { cmd: '/detach', description: 'Pop out thread into floating window', source: 'builtin', submitImmediately: true },
    { cmd: '/redock', description: 'Re-dock floating window into main window', source: 'builtin', submitImmediately: true },
    { cmd: '/settings', description: 'Open ApexCode Settings', source: 'builtin', submitImmediately: true },
    { cmd: '/env', description: 'Open Project Environment controls (WSL / Tart / VM)', source: 'builtin', submitImmediately: true },
    { cmd: '/onboard', description: 'Open Guided Project Onboarding wizard', source: 'builtin', submitImmediately: true },
    { cmd: '/browser', usage: '/browser [url]', description: 'Open Mozilla Agentic Browser tab', source: 'builtin' },
    { cmd: '/vault', description: 'Open Credential Vault tab', source: 'builtin', submitImmediately: true },
    { cmd: '/help', description: 'Show commands and shortcuts', source: 'builtin', submitImmediately: true },
  ];

  let workspaceSkills = $state<SkillSummary[]>([]);
  let agentCallerSkills = $derived(workspaceSkills.filter(isApexAgentSkill));
  let selectedSkills = $state<string[]>([]);
  let skillsLoadedFor = $state('');
  let slashMenuDismissed = $state(false);
  let slashMenuIndex = $state(0);

  function addAgentSkill(name: string): void {
    const clean = name.trim();
    if (!clean) return;
    if (!selectedSkills.includes(clean)) {
      selectedSkills = [...selectedSkills, clean];
    }
    localError = null;
  }

  function removeAgentSkill(name: string): void {
    selectedSkills = selectedSkills.filter((s) => s !== name);
    void tick().then(() => {
      resizePrompt();
      promptEl?.focus();
    });
  }

  function consumeInlineSkillTrigger(): boolean {
    if (agentCallerSkills.length === 0 || !promptText.startsWith('/')) return false;
    let changed = false;

    while (promptText.startsWith('/')) {
      const withSpace = /^\/([a-zA-Z0-9_-]+)\s+([\s\S]*)$/.exec(promptText);
      if (withSpace) {
        const token = withSpace[1].toLowerCase();
        const match = agentCallerSkills.find((s) => s.name.toLowerCase() === token);
        if (match) {
          addAgentSkill(match.name);
          promptText = withSpace[2];
          changed = true;
          continue;
        }
        break;
      }

      const exact = /^\/([a-zA-Z0-9_-]+)$/.exec(promptText);
      if (exact) {
        const token = exact[1].toLowerCase();
        const match = agentCallerSkills.find((s) => s.name.toLowerCase() === token);
        if (match) {
          const hasLongerPrefix = agentCallerSkills.some(
            (s) =>
              s.name.toLowerCase() !== match.name.toLowerCase() &&
              s.name.toLowerCase().startsWith(token),
          );
          if (!hasLongerPrefix) {
            addAgentSkill(match.name);
            promptText = '';
            changed = true;
          }
        }
      }
      break;
    }

    if (changed) {
      slashMenuDismissed = false;
      slashMenuIndex = 0;
      void tick().then(() => {
        resizePrompt();
        promptEl?.focus();
      });
    }
    return changed;
  }

  $effect(() => {
    const cwd = (thread.session.cwd || thread.info.cwd || '').trim();
    if (!cwd || cwd === skillsLoadedFor) return;
    skillsLoadedFor = cwd;
    void client
      .listSkills(cwd)
      .then((res) => {
        if (skillsLoadedFor === cwd) {
          workspaceSkills = res.skills ?? [];
        }
      })
      .catch(() => {
        if (skillsLoadedFor === cwd) {
          workspaceSkills = [];
        }
      });
  });

  let slashQuery = $derived.by(() => {
    if (shellMode || slashMenuDismissed) return null;
    if (!promptText.startsWith('/') || promptText.includes('\n')) return null;
    const firstSpace = promptText.indexOf(' ');
    if (firstSpace !== -1) return null;
    return promptText.slice(1).toLowerCase();
  });

  let slashMenuItems = $derived.by<SlashMenuItem[]>(() => {
    if (slashQuery === null) return [];
    const seen = new Set<string>(BUILTIN_SLASH_ITEMS.map((i) => i.cmd.toLowerCase()));
    const agentItems: SlashMenuItem[] = [];
    for (const c of session.availableCommands ?? []) {
      const name = c.name.trim().replace(/^\/+/, '');
      if (!name) continue;
      const cmd = `/${name}`;
      if (seen.has(cmd.toLowerCase())) continue;
      seen.add(cmd.toLowerCase());
      agentItems.push({
        cmd,
        usage: c.hint ? `${cmd} ${c.hint}` : undefined,
        description: c.description || 'ACP command',
        source: 'agent',
      });
    }
    const skillItems: SlashMenuItem[] = [];
    for (const s of workspaceSkills) {
      const cmd = `/${s.name}`;
      if (seen.has(cmd.toLowerCase())) continue;
      seen.add(cmd.toLowerCase());
      skillItems.push({
        cmd,
        description: s.description || `Skill (${s.source || 'workspace'})`,
        source: 'skill',
      });
    }
    const all = [...BUILTIN_SLASH_ITEMS, ...agentItems, ...skillItems];
    if (!slashQuery) return all;
    return all.filter(
      (item) =>
        item.cmd.toLowerCase().includes(slashQuery) ||
        item.description.toLowerCase().includes(slashQuery),
    );
  });

  $effect(() => {
    if (slashMenuItems.length === 0) {
      slashMenuIndex = 0;
    } else if (slashMenuIndex >= slashMenuItems.length) {
      slashMenuIndex = 0;
    }
  });

  function applySlashMenuItem(item: SlashMenuItem): void {
    if (item.source !== 'builtin') {
      const rawName = item.cmd.replace(/^\/+/, '');
      const agentMatch = agentCallerSkills.find(
        (s) => s.name.toLowerCase() === rawName.toLowerCase(),
      );
      if (agentMatch) {
        addAgentSkill(agentMatch.name);
        promptText = '';
        pulledQueuedText = null;
        slashMenuDismissed = false;
        void tick().then(() => {
          resizePrompt();
          promptEl?.focus();
        });
        return;
      }
    }
    if (item.source === 'builtin' && (item.cmd === '/mode' || item.cmd === '/model' || item.cmd === '/effort')) {
      const pickerKind = item.cmd.slice(1) as InlineCmdPickerKind;
      slashMenuDismissed = false;
      if (openCmdPicker(pickerKind)) {
        return;
      }
    }
    if (item.submitImmediately) {
      promptText = item.cmd;
      slashMenuDismissed = false;
      void handleSubmit();
      return;
    }
    promptText = `${item.cmd} `;
    pulledQueuedText = null;
    slashMenuDismissed = true;
    void tick().then(() => {
      resizePrompt();
      promptEl?.focus();
    });
  }

  // In-place command picker (replaces composer textarea for bare /mode, /model, /effort)
  type InlineCmdPickerKind = 'mode' | 'model' | 'effort';
  interface InlineCmdPickerOption {
    value: string;
    label: string;
    description?: string;
    group?: string;
    active: boolean;
  }
  let activeCmdPicker = $state<InlineCmdPickerKind | null>(null);
  let cmdPickerFilter = $state('');
  let cmdPickerIndex = $state(0);
  let cmdPickerInputEl = $state<HTMLInputElement | null>(null);
  let cmdPickerListEl = $state<HTMLDivElement | null>(null);

  function getCmdPickerOptionsFor(kind: InlineCmdPickerKind): InlineCmdPickerOption[] {
    if (kind === 'mode') {
      const modeOpt = (session.configOptions ?? []).find(
        (o) => o.category?.toLowerCase() === 'mode' || o.id.toLowerCase() === 'mode',
      );
      if (modeOpt && (modeOpt.options?.length ?? 0) > 0) {
        const cur = modeOpt.currentValue || session.permissionMode || '';
        return (modeOpt.options ?? []).map((o) => ({
          value: o.value,
          label: o.name || o.value,
          description: o.description,
          group: o.group,
          active: o.value === cur,
        }));
      }
      const cur = session.permissionMode || '';
      return (session.availableModes ?? []).map((m) => ({
        value: m.id,
        label: m.name || m.id,
        description: m.description,
        active: m.id === cur,
      }));
    }
    if (kind === 'model') {
      const modelOpt = selectConfigOptions.find(
        (o) => o.category?.toLowerCase() === 'model' || o.id.toLowerCase() === 'model',
      );
      const cur = modelOpt?.currentValue || session.model || '';
      if (modelOpt && (modelOpt.options?.length ?? 0) > 0) {
        return (modelOpt.options ?? []).map((o) => ({
          value: o.value,
          label: o.name || o.value,
          description: o.description,
          group: o.group,
          active: o.value === cur,
        }));
      }
      return [];
    }
    // kind === 'effort'
    const effortOpt = selectConfigOptions.find(
      (o) =>
        o.category?.toLowerCase() === 'thought_level' ||
        o.id.toLowerCase() === 'thought_level' ||
        o.id.toLowerCase() === 'effort',
    );
    const cur = effortOpt?.currentValue || session.effort || '';
    if (effortOpt && (effortOpt.options?.length ?? 0) > 0) {
      return (effortOpt.options ?? []).map((o) => ({
        value: o.value,
        label: o.name || o.value,
        description: o.description,
        group: o.group,
        active: o.value === cur,
      }));
    }
    return [];
  }

  let cmdPickerAllOptions = $derived<InlineCmdPickerOption[]>(
    activeCmdPicker ? getCmdPickerOptionsFor(activeCmdPicker) : [],
  );

  let cmdPickerFilteredOptions = $derived.by<InlineCmdPickerOption[]>(() => {
    const q = cmdPickerFilter.trim().toLowerCase();
    if (!q) return cmdPickerAllOptions;
    return cmdPickerAllOptions.filter(
      (opt) =>
        opt.label.toLowerCase().includes(q) ||
        opt.value.toLowerCase().includes(q) ||
        (opt.description?.toLowerCase().includes(q) ?? false) ||
        (opt.group?.toLowerCase().includes(q) ?? false),
    );
  });

  $effect(() => {
    if (cmdPickerFilteredOptions.length === 0) {
      cmdPickerIndex = 0;
    } else if (cmdPickerIndex >= cmdPickerFilteredOptions.length) {
      cmdPickerIndex = 0;
    }
  });

  function scrollCmdPickerActiveIntoView(): void {
    void tick().then(() => {
      const el = cmdPickerListEl?.querySelector<HTMLElement>(`[data-picker-idx="${cmdPickerIndex}"]`);
      el?.scrollIntoView({ block: 'nearest' });
    });
  }

  function openCmdPicker(kind: InlineCmdPickerKind): boolean {
    const opts = getCmdPickerOptionsFor(kind);
    if (opts.length === 0) {
      return false;
    }
    activeCmdPicker = kind;
    cmdPickerFilter = '';
    const activeIdx = opts.findIndex((o) => o.active);
    cmdPickerIndex = activeIdx >= 0 ? activeIdx : 0;
    promptText = '';
    localNotice = null;
    localError = null;
    void tick().then(() => {
      resizePrompt();
      cmdPickerInputEl?.focus();
      scrollCmdPickerActiveIntoView();
    });
    return true;
  }

  function closeCmdPicker(): void {
    activeCmdPicker = null;
    cmdPickerFilter = '';
    cmdPickerIndex = 0;
    void tick().then(() => {
      resizePrompt();
      promptEl?.focus();
    });
  }

  async function selectCmdPickerOption(opt: InlineCmdPickerOption): Promise<void> {
    if (isViewOnly()) return;
    const kind = activeCmdPicker;
    if (!kind) return;
    closeCmdPicker();
    if (kind === 'mode') {
      await handleSelectMode(opt.value);
      return;
    }
    if (kind === 'model') {
      const modelOpt = selectConfigOptions.find(
        (o) => o.category?.toLowerCase() === 'model' || o.id.toLowerCase() === 'model',
      );
      if (modelOpt) {
        await handleSelectConfigOption(modelOpt.id, opt.value);
      } else {
        configBusy = true;
        localError = null;
        try {
          await client.setModel(threadId, opt.value);
        } catch (err) {
          localError = formatError(err);
        } finally {
          configBusy = false;
        }
      }
      return;
    }
    const effortOpt = selectConfigOptions.find(
      (o) =>
        o.category?.toLowerCase() === 'thought_level' ||
        o.id.toLowerCase() === 'thought_level' ||
        o.id.toLowerCase() === 'effort',
    );
    if (effortOpt) {
      await handleSelectConfigOption(effortOpt.id, opt.value);
    }
  }

  function handleCmdPickerKeydown(event: KeyboardEvent): void {
    const count = cmdPickerFilteredOptions.length;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeCmdPicker();
      return;
    }
    if (event.key === 'ArrowDown' || (event.ctrlKey && event.key.toLowerCase() === 'n')) {
      if (count > 0) {
        event.preventDefault();
        cmdPickerIndex = (cmdPickerIndex + 1) % count;
        scrollCmdPickerActiveIntoView();
      }
      return;
    }
    if (event.key === 'ArrowUp' || (event.ctrlKey && event.key.toLowerCase() === 'p')) {
      if (count > 0) {
        event.preventDefault();
        cmdPickerIndex = (cmdPickerIndex - 1 + count) % count;
        scrollCmdPickerActiveIntoView();
      }
      return;
    }
    if (event.key === 'Home' && count > 0) {
      event.preventDefault();
      cmdPickerIndex = 0;
      scrollCmdPickerActiveIntoView();
      return;
    }
    if (event.key === 'End' && count > 0) {
      event.preventDefault();
      cmdPickerIndex = count - 1;
      scrollCmdPickerActiveIntoView();
      return;
    }
    if ((event.key === 'Enter' || event.key === 'Tab') && count > 0) {
      event.preventDefault();
      event.stopPropagation();
      const chosen = cmdPickerFilteredOptions[cmdPickerIndex] ?? cmdPickerFilteredOptions[0];
      if (chosen) {
        void selectCmdPickerOption(chosen);
      }
    }
  }

  // @file mention autocomplete & attached context chips
  let attachedFiles = $state<string[]>(initialDraft.files);
  let fileMenuItems = $state<FileMatch[]>([]);
  let fileMenuDismissed = $state(false);
  let fileMenuIndex = $state(0);
  let fileSearchTimer: ReturnType<typeof setTimeout> | null = null;
  let fileSearchSeq = 0;

  let atMention = $derived.by<{ start: number; query: string } | null>(() => {
    if (shellMode || fileMenuDismissed || slashQuery !== null) return null;
    const match = /(?:^|\s)@([^\s@]*)$/.exec(promptText);
    if (!match) return null;
    const atOffset = promptText.lastIndexOf('@');
    if (atOffset < 0) return null;
    return { start: atOffset, query: match[1] ?? '' };
  });

  $effect(() => {
    const tid = threadId;
    const mention = atMention;
    if (fileSearchTimer) {
      clearTimeout(fileSearchTimer);
      fileSearchTimer = null;
    }
    if (!mention) {
      fileMenuItems = [];
      fileMenuIndex = 0;
      return;
    }
    const seq = ++fileSearchSeq;
    const query = mention.query;
    fileSearchTimer = setTimeout(() => {
      void client
        .listThreadFiles(tid, query)
        .then((items) => {
          if (seq === fileSearchSeq && tid === threadId) {
            fileMenuItems = items;
            fileMenuIndex = 0;
          }
        })
        .catch(() => {
          if (seq === fileSearchSeq) {
            fileMenuItems = [];
          }
        });
    }, 80);
    return () => {
      if (fileSearchTimer) {
        clearTimeout(fileSearchTimer);
        fileSearchTimer = null;
      }
    };
  });

  $effect(() => {
    if (fileMenuItems.length === 0) {
      fileMenuIndex = 0;
    } else if (fileMenuIndex >= fileMenuItems.length) {
      fileMenuIndex = 0;
    }
  });

  function applyFileMenuItem(item: FileMatch): void {
    const mention = atMention;
    if (mention) {
      promptText = `${promptText.slice(0, mention.start)}@${item.path} `;
    } else {
      promptText = `${promptText}${promptText.endsWith(' ') || promptText.length === 0 ? '' : ' '}@${item.path} `;
    }
    pulledQueuedText = null;
    if (!attachedFiles.includes(item.path)) {
      attachedFiles = [...attachedFiles, item.path];
    }
    fileMenuItems = [];
    fileMenuDismissed = true;
    void tick().then(() => {
      resizePrompt();
      promptEl?.focus();
    });
  }

  function removeAttachedFile(path: string): void {
    attachedFiles = attachedFiles.filter((p) => p !== path);
  }

  // Inline scrollback search state (Cmd/Ctrl+F)
  let searchOpen = $state(false);
  let searchQuery = $state('');
  let activeMatchIdx = $state(-1);
  let searchInputEl: HTMLInputElement | undefined = $state();

  // Copy feedback for fenced code blocks
  let copiedCodeKey = $state<string | null>(null);
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  let streamEl: HTMLDivElement | undefined = $state();
  let promptEl: HTMLTextAreaElement | undefined = $state();

  // Virtualized scrollback viewport & measured height cache
  let scrollTop = $state(0);
  let viewportHeight = $state(DEFAULT_VIEWPORT_HEIGHT);
  let measureRevision = $state(0);
  let listEl: HTMLDivElement | undefined = $state();
  let listOrigin = $state(0);
  let measuredHeights = $derived.by(() => {
    void threadId;
    return new Map<string, number>();
  });

  let session = $derived(thread.session);
  let effectiveCwd = $derived((session.cwd || thread.info.cwd || '').trim());
  let pathCtx = $derived<PathFormatContext>({ cwd: effectiveCwd, workspaceRoots });
  let activePermission = $derived(session.pendingPermissions[0] ?? null);
  let activeQuestion = $derived(session.pendingQuestions[0] ?? null);
  let isRecovering = $derived(session.recovering);
  let isRecoveryExhausted = $derived(
    !session.recovering && session.runState === 'error' && session.crashCount > 0,
  );
  let isTurnActive = $derived(
    session.runState === 'running' || session.runState === 'waiting-permission',
  );
  let isBusyForQueue = $derived(
    isTurnActive || session.runState === 'starting' || isRecovering,
  );
  let defaultBusyDelivery = $derived<'soft' | 'hard'>(
    midRunDelivery === 'steer' ? 'hard' : 'soft',
  );
  let hasWaitingSteer = $derived(
    session.activeToolCount > 0 && session.queuedPrompts.some((q) => q.mode === 'hard'),
  );
  let queueBusy = $state(false);
  let displayStateLabel = $derived.by(() => {
    if (session.recovering) {
      return session.runState === 'starting' ? 'Reconnecting' : 'Recovering';
    }
    if (activeQuestion && session.runState !== 'waiting-permission') return 'Answer needed';
    switch (session.runState) {
      case 'idle':
        return 'Idle';
      case 'starting':
        return 'Starting';
      case 'running':
        return 'Running';
      case 'waiting-permission':
        return 'Approval needed';
      case 'stopped':
        return 'Stopped';
      case 'error':
        return 'Error';
      default:
        return session.runState;
    }
  });
  let displayStateClass = $derived(
    session.recovering ? 'recovering' : activeQuestion ? 'waiting-permission' : session.runState,
  );
  let threadHarness = $derived(session.harness || thread.info.harness || 'agy');
  let badge = $derived(harnessBadge(threadHarness, agents));
  let effectiveEnvTarget = $derived(
    thread.info.envTarget ||
      (thread.info.scratch ? '' : envStatus?.target || workspaceEnvTarget || ''),
  );
  let effectiveEnvSummary = $derived(
    thread.info.envSummary ||
      (thread.info.scratch ? '' : envStatus?.summary || workspaceEnvSummary || ''),
  );
  let effectiveGuestCwd = $derived(
    thread.info.guestCwd || (thread.info.scratch ? '' : envStatus?.guestWorkDir || ''),
  );
  let envBadgeLabel = $derived(formatThreadEnvBadge(effectiveEnvTarget, effectiveEnvSummary));
  let envTone = $derived(envStateTone(envStatus?.state));
  let effectiveSandboxMode = $derived(thread.info.sandboxMode || '');
  let effectiveSandboxBackend = $derived(thread.info.sandboxBackend || '');
  let sandboxBadgeLabel = $derived(formatSandboxBadge(effectiveSandboxMode));
  let effectiveApexSwarm = $derived.by((): ApexSwarmSnapshot | null => {
    if (apexSwarm?.swarmId) return apexSwarm;
    const all = Object.values(swarmQuotaCtx?.apexSwarms ?? {});
    const matching = all.filter((s) => s.rootThreadId === threadId);
    if (matching.length === 0) return null;
    matching.sort((a, b) => {
      if (a.live !== b.live) return a.live ? -1 : 1;
      const aT = a.createdAt ? Date.parse(a.createdAt) : 0;
      const bT = b.createdAt ? Date.parse(b.createdAt) : 0;
      return bT - aT;
    });
    return matching[0];
  });
  let effectiveUsageSnapshot = $derived<UsageSnapshot | null>(
    usageSnapshot !== undefined ? usageSnapshot : (swarmQuotaCtx?.usageSnapshot ?? null),
  );
  let constrainedQuotaAccounts = $derived(nonHealthyQuotaAccounts(effectiveUsageSnapshot));
  let worstQuota = $derived(worstQuotaStatus(constrainedQuotaAccounts));

  let activeDisplaySwarm = $derived<ApexSwarmSnapshot | AgySwarmSnapshot | null>(
    effectiveApexSwarm ?? (threadHarness === 'agy' && agySwarm?.exists ? agySwarm : null),
  );
  let swarmActiveCount = $derived(activeDisplaySwarm ? activeDisplaySwarm.workingCount : 0);

  // Explicit user collapse/expand overrides for condensed tool_group blocks (`true` = collapsed).
  let groupCollapsedOverrides = $state<Record<string, boolean>>({});

  let filteredBlocks = $derived(
    session.blocks.filter((b) => {
      if (!showSystemLogs && b.kind === 'system' && b.level !== 'error' && !parseSwarmSystemBlock(b)) {
        return false;
      }
      if (!showThoughts && b.kind === 'thought') return false;
      return true;
    }),
  );

  function blockSpeakerKey(block: DisplayBlock): string {
    if (block.kind === 'user') {
      const legacy = parseLegacyA2AEnvelope(block.text, block.timestamp);
      return legacy ? `a2a:${legacy.direction}:${legacy.from}` : 'user';
    }
    if (block.kind === 'a2a_message') {
      const parsed = parseA2AMessageBlock(block);
      return `a2a:${parsed.direction}:${parsed.from}`;
    }
    if (block.kind === 'system') {
      const swarmMsg = parseSwarmSystemBlock(block);
      return swarmMsg ? `swarm:${swarmMsg.direction}:${swarmMsg.from}` : 'system';
    }
    return 'assistant';
  }

  let displayBlocks = $derived(
    groupToolBlocks(filteredBlocks, groupCollapsedOverrides, !autoExpandTools, pathCtx),
  );

  // Honor per-ACP autoExpandTools pref for newly arriving tool_call blocks without overriding manual collapses.
  const autoExpandedToolIds = new Set<string>();
  $effect(() => {
    if (!autoExpandTools) return;
    const toExpand: string[] = [];
    for (const b of session.blocks) {
      if (b.kind === 'tool_call' && !autoExpandedToolIds.has(b.id)) {
        autoExpandedToolIds.add(b.id);
        if (b.collapsed) {
          toExpand.push(b.id);
        }
      }
    }
    if (toExpand.length > 0) {
      const expandSet = new Set(toExpand);
      onUpdateSession(threadId, (prev) => ({
        ...prev,
        blocks: prev.blocks.map((b) =>
          b.kind === 'tool_call' && expandSet.has(b.id) ? { ...b, collapsed: false } : b,
        ),
      }));
    }
  });

  // Live ACP config controls (used by /mode, /model, /effort commands & picker)
  let configBusy = $state(false);
  let selectConfigOptions = $derived(
    (session.configOptions ?? []).filter(
      (o) =>
        (o.options?.length ?? 0) > 0 &&
        o.id.toLowerCase() !== 'mode' &&
        o.category?.toLowerCase() !== 'mode',
    ),
  );

  async function handleSelectConfigOption(configId: string, value: string): Promise<void> {
    if (isViewOnly()) return;
    if (!value || configBusy) return;
    configBusy = true;
    localError = null;
    try {
      await client.setConfigOption(threadId, configId, value);
    } catch (err) {
      localError = formatError(err);
    } finally {
      configBusy = false;
    }
  }

  async function handleSelectMode(modeId: string): Promise<void> {
    if (isViewOnly()) return;
    if (!modeId || configBusy) return;
    configBusy = true;
    localError = null;
    try {
      await client.setMode(threadId, modeId);
    } catch (err) {
      localError = formatError(err);
    } finally {
      configBusy = false;
    }
  }
  let hasCollapsible = $derived(displayBlocks.some(isDisplayCollapsibleBlock));

  let activeSearchQuery = $derived(searchOpen ? searchQuery.trim() : '');
  let searchResult = $derived(searchStreamBlocks(displayBlocks, activeSearchQuery, pathCtx));
  let totalMatches = $derived(searchResult.matches.length);

  let layoutMetrics = $derived.by(() => {
    void measureRevision;
    return buildLayoutMetrics(displayBlocks, measuredHeights);
  });
  let virtualWindow = $derived(computeVirtualWindow(
    layoutMetrics,
    listScrollTop(pinnedToBottom, scrollTop, listOrigin, layoutMetrics.totalHeight, viewportHeight),
    viewportHeight,
  ));
  let visibleBlocks = $derived(
    displayBlocks.slice(virtualWindow.startIndex, virtualWindow.endIndex),
  );

  $effect(() => {
    return () => {
      if (copyTimer) {
        clearTimeout(copyTimer);
        copyTimer = null;
      }
    };
  });

  // Save outgoing thread's draft, load incoming thread's draft, clear transient UI state,
  // reset height cache, and re-pin scroll when switching threads.
  $effect(() => {
    if (threadId !== lastThreadId) {
      const prevThreadId = lastThreadId;
      if (prevThreadId) {
        setThreadDraft(
          prevThreadId,
          untrack(() => promptText),
          untrack(() => attachedFiles),
        );
      }
      lastThreadId = threadId;
      threadSwitches += 1;
      const nextDraft = getThreadDraft(threadId);
      promptText = nextDraft.text;
      attachedFiles = [...nextDraft.files];
      selectedSkills = [];
      shellMode = false;
      loadingHistory = false;
      confirmingLock = null;
      historyCursor = { index: null, draft: '' };
      pulledQueuedText = null;
      localError = null;
      pinnedToBottom = true;
      searchOpen = false;
      searchQuery = '';
      activeMatchIdx = -1;
      slashMenuDismissed = false;
      fileMenuItems = [];
      fileMenuDismissed = false;
      groupCollapsedOverrides = {};
      viewportSync.cancel();
      hasScrollBaseline = false;
      readerLayout = undefined;
      remainder = 0;
      scrollTop = streamEl?.scrollTop ?? 0;
      listOrigin = 0;
      void tick().then(resizePrompt);
    }
  });

  // Attach this thread to the persistent module-level voice session after draft restoration.
  // Detaching on unmount/tab switch NEVER stops an active recording; any transcript finalized
  // while unmounted is automatically flushed here when returning to this thread.
  $effect(() => {
    const ownerId = threadId;
    if (!ownerId) return;
    return untrack(() =>
      attachVoiceOwner(ownerId, {
        getHoldDelayMs: () => voiceStatus?.config.holdDelayMs ?? 300,
        isLivePreviewEnabled: () => voiceStatus?.config.livePreview ?? true,
        getContext: () => ({
          voiceEnabled: !viewOnly && (voiceStatus?.config.enabled ?? true),
          modalOpen: hasOpenModal(),
          composerElement: promptEl ?? null,
          composerValue: promptText,
        }),
        beforeStart: async () => {
          if (typeof client.checkVoiceCaptureReady !== 'function') return;
          const check = await client.checkVoiceCaptureReady();
          if (!check.ready) {
            throw new Error(check.error || 'ApexCode was moved or deleted. Please restart it.');
          }
        },
        transcribe: async (req) => {
          const res = await client.transcribeAudio({
            audioBase64: req.audioBase64,
            isPreview: req.isPreview,
            language: voiceStatus?.config.language || 'en',
          });
          return { text: res.text };
        },
        onFinalTranscript: (text, meta) => {
          insertVoiceTranscript(text, meta);
        },
      }),
    );
  });

  // Continuously persist the active thread's draft text + attached files (guarded by lastThreadId
  // so thread switches never overwrite the newly focused thread with the previous thread's draft).
  $effect(() => {
    const tid = threadId;
    const text = promptText;
    const files = attachedFiles;
    if (tid && tid === untrack(() => lastThreadId)) {
      setThreadDraft(tid, text, files);
    }
  });

  // Keep composer height cleanly synced to text length (1–4 rows) and pane width changes.
  $effect(() => {
    const el = promptEl;
    void promptText;
    void threadId;
    if (!el) return;
    resizePrompt();
    if (typeof ResizeObserver === 'undefined') return;
    let lastW = el.clientWidth;
    const ro = new ResizeObserver(() => {
      const w = el.clientWidth;
      if (Math.abs(w - lastW) >= 1) {
        lastW = w;
        resizePrompt();
      }
    });
    ro.observe(el);
    return () => ro.disconnect();
  });

  // Prune stale height measurements whenever blocks are evicted or cleared.
  $effect(() => {
    pruneMeasuredHeights(measuredHeights, displayBlocks);
  });

  // ── Composer auto-focus triggers (strictly in-window DOM focus) ───────────
  const STREAM_CLICK_IGNORE_SELECTOR =
    'a, button, input, textarea, select, summary, label, [role="button"], [role="link"], [role="dialog"], [role="menu"], [role="listbox"], [role="combobox"], [contenteditable="true"], [contenteditable=""], [contenteditable="plaintext-only"], [data-swallows-keys="true"], [data-slot="collapsible-trigger"], [data-slot="collapsible-block"]';

  let cancelScheduledAutoFocus: (() => void) | null = null;
  let prevFocused = false;
  let prevAutoFocusThreadId = '';

  function focusPromptPreventScroll(): void {
    if (!promptEl) return;
    try {
      promptEl.focus({ preventScroll: true });
    } catch {
      promptEl.focus();
    }
  }

  function canAutoFocusComposer(overrides?: { focusedBlockId?: string | null }): boolean {
    if (!promptEl || activeCmdPicker || searchOpen) return false;
    const focusedBlockId =
      overrides && 'focusedBlockId' in overrides
        ? (overrides.focusedBlockId ?? null)
        : session.focusedBlockId;
    return shouldAutoFocusComposer({
      focused,
      hasPendingPermission: Boolean(activePermission),
      hasPendingQuestion: Boolean(activeQuestion),
      hasPendingVaultRequest: Boolean(activeVaultRequest),
      activeElement: typeof document !== 'undefined' ? document.activeElement : null,
      promptEl,
      focusedBlockId,
    });
  }

  function focusComposerIfAllowed(): void {
    if (!canAutoFocusComposer()) return;
    if (typeof document !== 'undefined' && document.activeElement === promptEl) return;
    focusPromptPreventScroll();
  }

  function scheduleComposerAutoFocus(): () => void {
    cancelScheduledAutoFocus?.();
    let cancelled = false;
    let rafId: number | null = null;
    const cancel = (): void => {
      cancelled = true;
      if (rafId !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(rafId);
        rafId = null;
      }
      if (cancelScheduledAutoFocus === cancel) {
        cancelScheduledAutoFocus = null;
      }
    };
    cancelScheduledAutoFocus = cancel;
    void tick().then(() => {
      if (cancelled) return;
      if (typeof requestAnimationFrame === 'function') {
        rafId = requestAnimationFrame(() => {
          rafId = null;
          if (cancelled) return;
          if (cancelScheduledAutoFocus === cancel) {
            cancelScheduledAutoFocus = null;
          }
          untrack(() => focusComposerIfAllowed());
        });
      } else {
        if (cancelScheduledAutoFocus === cancel) {
          cancelScheduledAutoFocus = null;
        }
        untrack(() => focusComposerIfAllowed());
      }
    });
    return cancel;
  }

  // Auto-focus when tabbing back into this pane or switching threads while focused.
  $effect(() => {
    const isFocused = focused;
    const tid = threadId;
    const justFocused = isFocused && !prevFocused;
    const threadSwitchedWhileFocused =
      isFocused && prevAutoFocusThreadId !== '' && tid !== prevAutoFocusThreadId;
    prevFocused = isFocused;
    prevAutoFocusThreadId = tid;
    if (!justFocused && !threadSwitchedWhileFocused) {
      return;
    }
    return untrack(() => scheduleComposerAutoFocus());
  });

  // Auto-focus when returning to the window or un-hiding the document while focused.
  $effect(() => {
    if (!focused || typeof window === 'undefined' || typeof document === 'undefined') {
      return;
    }
    const onWindowFocus = (): void => {
      untrack(() => scheduleComposerAutoFocus());
    };
    const onVisibilityChange = (): void => {
      if (!document.hidden) {
        untrack(() => scheduleComposerAutoFocus());
      }
    };
    window.addEventListener('focus', onWindowFocus);
    document.addEventListener('visibilitychange', onVisibilityChange);
    return () => {
      window.removeEventListener('focus', onWindowFocus);
      document.removeEventListener('visibilitychange', onVisibilityChange);
      cancelScheduledAutoFocus?.();
    };
  });

  // Clicking passive empty space in the chat stream restores composer focus.
  $effect(() => {
    const el = streamEl;
    if (!el) return;
    const onStreamClick = (event: MouseEvent): void => {
      if (event.button !== 0) return;
      untrack(() => {
        if (!focused) return;
        if (
          typeof window !== 'undefined' &&
          typeof window.getSelection === 'function' &&
          window.getSelection()?.toString().trim()
        ) {
          return;
        }
        const rawTarget = event.target;
        const targetEl =
          rawTarget instanceof Element
            ? rawTarget
            : rawTarget instanceof Node
              ? rawTarget.parentElement
              : null;
        if (targetEl?.closest(STREAM_CLICK_IGNORE_SELECTOR)) {
          return;
        }
        if (session.focusedBlockId !== null) {
          onUpdateSession(threadId, (s) => ({ ...s, focusedBlockId: null }));
        }
        if (
          canAutoFocusComposer({ focusedBlockId: null }) &&
          (typeof document === 'undefined' || document.activeElement !== promptEl)
        ) {
          focusPromptPreventScroll();
        }
      });
    };
    el.addEventListener('click', onStreamClick);
    return () => {
      el.removeEventListener('click', onStreamClick);
    };
  });

  // Keep activeMatchIdx clamped when search results change.
  $effect(() => {
    if (!activeSearchQuery || totalMatches === 0) {
      activeMatchIdx = -1;
    } else if (activeMatchIdx < 0 || activeMatchIdx >= totalMatches) {
      activeMatchIdx = 0;
    }
  });

  // All size notifications share one post-render read. Never retain an action's
  // old block/index across a keyed row update or a canvas reused for another thread.
  let sizeObserver: ResizeObserver | undefined;
  function observeStreamSize(node: HTMLElement) {
    if (typeof ResizeObserver === 'undefined') return;
    sizeObserver ??= new ResizeObserver(() => void viewportSync.schedule());
    sizeObserver.observe(node, { box: 'border-box' });
    return { destroy: () => sizeObserver?.unobserve(node) };
  }

  function measureRows(list: HTMLElement): void {
    let changed = false;
    for (const node of list.children) {
      if (!(node instanceof HTMLElement) || node.dataset.blockIndex === undefined) continue;
      const block = displayBlocks[Number(node.dataset.blockIndex)];
      if (!block || block.id !== node.dataset.blockId) continue;
      const key = blockMeasureKey(block);
      const height = node.getBoundingClientRect().height;
      if (Number.isFinite(height) && height > 0 && measuredHeights.get(key) !== height) {
        measuredHeights.set(key, height);
        changed = true;
      }
    }
    if (changed) measureRevision += 1;
  }

  let readerLayout: ReaderLayout | undefined;
  let remainder = 0;
  let hasScrollBaseline = false;
  const viewportSync = createViewportSync(tick, () => {
    const el = streamEl;
    if (!el?.clientHeight || document.hidden) {
      hasScrollBaseline = false;
      return 'done';
    }
    const gap = bottomOffset(el) - el.scrollTop;
    syncViewport(el);
    if (!pinnedToBottom || !listEl) return 'done';
    return gap > 2 ? 'growing' : 'pinned';
  }, globalThis);

  function stopFollowing(): void {
    viewportSync.cancel();
    pinnedToBottom = false;
    if (streamEl) scrollTop = streamEl.scrollTop;
  }

  function readScroll(el: HTMLElement): void {
    // Also check before a pending frame writes, since native scrollbar drags
    // can change scrollTop before Chromium delivers the scroll event.
    const follow = followsScroll(
      pinnedToBottom,
      hasScrollBaseline ? scrollTop : undefined,
      el,
      el.matches(':active'),
    );
    hasScrollBaseline = true;
    if (follow !== pinnedToBottom) {
      viewportSync.cancel();
      pinnedToBottom = follow;
    }
    if (scrollTop !== el.scrollTop) remainder = 0;
    scrollTop = el.scrollTop;
    viewportHeight = el.clientHeight;
  }

  function syncViewport(el: HTMLElement): void {
    const lastTop = scrollTop;
    readScroll(el);
    const list = listEl;
    if (!list) {
      readerLayout = undefined;
      return;
    }
    listOrigin = list.getBoundingClientRect().top - el.getBoundingClientRect().top
      - el.clientTop + el.scrollTop;
    measureRows(list);
    const next: ReaderLayout = { blocks: displayBlocks, metrics: layoutMetrics, origin: listOrigin };
    if (pinnedToBottom) {
      remainder = 0;
      el.scrollTop = el.scrollHeight;
    } else if (readerLayout) {
      const { top: target, anchor } = readerTarget(readerLayout, next, el, lastTop, remainder);
      next.anchor = anchor;
      if (target !== scrollTop + remainder) {
        el.scrollTop = target;
        remainder = target - el.scrollTop;
      }
    }
    readerLayout = next;
    scrollTop = el.scrollTop;
  }

  $effect(() => {
    void threadId;
    void thread.hydrated;
    void focused;
    void session.hasEarlierHistory;
    void session.truncated;
    void virtualWindow;
    void listEl;
    void streamEl;
    void viewportSync.schedule();
  });

  $effect(() => {
    const wake = () => {
      viewportSync.cancel();
      hasScrollBaseline = false;
      if (!document.hidden && streamEl) {
        scrollTop = streamEl.scrollTop;
        void viewportSync.schedule();
      }
    };
    window.addEventListener('focus', wake);
    document.addEventListener('visibilitychange', wake);
    return () => {
      window.removeEventListener('focus', wake);
      document.removeEventListener('visibilitychange', wake);
      viewportSync.cancel();
      sizeObserver?.disconnect();
    };
  });

  function jumpToBlock(blockId: string, align: 'nearest' | 'center'): void {
    if (!streamEl) return;
    const jump = resolveOffscreenJumpTarget(
      displayBlocks,
      layoutMetrics,
      blockId,
      streamEl.scrollTop - listOrigin,
      streamEl.clientHeight || viewportHeight,
      align,
    );
    if (!jump) return;
    stopFollowing();
    remainder = 0;
    readerLayout = { blocks: displayBlocks, metrics: layoutMetrics, origin: listOrigin };
    streamEl.scrollTop = listOrigin + jump.targetScrollTop;
    scrollTop = streamEl.scrollTop;
  }

  async function scrollToActiveMatch(index: number): Promise<void> {
    if (index < 0 || index >= searchResult.matches.length) return;
    stopFollowing();
    const generation = viewportSync.generation;
    const hit = searchResult.matches[index];
    if (hit.parentGroupId) {
      groupCollapsedOverrides = { ...groupCollapsedOverrides, [hit.parentGroupId]: false };
    }
    if (hit.collapsible) {
      onUpdateSession(threadId, (s) => expandBlock(s, hit.blockId));
    }
    if (hit.parentGroupId || hit.collapsible) {
      await tick();
    }
    if (!streamEl || generation !== viewportSync.generation) return;
    jumpToBlock(hit.blockId, 'center');
    const jumpGeneration = viewportSync.generation;
    await tick();
    if (!streamEl || jumpGeneration !== viewportSync.generation) return;
    const el = streamEl.querySelector<HTMLElement>(`mark[data-match-index="${index}"]`);
    if (el) {
      syncViewport(streamEl);
      el.scrollIntoView({ block: 'center' });
      scrollTop = streamEl.scrollTop;
    }
  }

  function openSearch(): void {
    searchOpen = true;
    void tick().then(() => {
      searchInputEl?.focus();
      searchInputEl?.select();
    });
  }

  function closeSearch(): void {
    searchOpen = false;
    searchQuery = '';
    activeMatchIdx = -1;
    promptEl?.focus();
  }

  function stepSearch(delta: 1 | -1): void {
    if (totalMatches === 0) return;
    const next = stepMatchIndex(activeMatchIdx, totalMatches, delta);
    activeMatchIdx = next;
    void scrollToActiveMatch(next);
  }

  function handleSearchKeydown(event: KeyboardEvent): void {
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeSearch();
      return;
    }
    if (event.key === 'Enter') {
      event.preventDefault();
      event.stopPropagation();
      stepSearch(event.shiftKey ? -1 : 1);
    }
  }

  async function handleCopyCode(key: string, code: string): Promise<void> {
    const ok = await copyTextToClipboard(code);
    if (!ok) return;
    copiedCodeKey = key;
    if (copyTimer) clearTimeout(copyTimer);
    copyTimer = setTimeout(() => {
      if (copiedCodeKey === key) copiedCodeKey = null;
      copyTimer = null;
    }, 1500);
  }

  function segmentOffsets(
    segments: MessageSegment[],
    baseOffset: number,
    query: string,
  ): number[] {
    const offsets: number[] = [];
    let cursor = baseOffset;
    for (const seg of segments) {
      offsets.push(cursor);
      if (query) {
        cursor += countMatchesInText(seg.kind === 'code' ? seg.code : seg.text, query);
      }
    }
    return offsets;
  }

  function planEntryOffsets(entries: { content: string }[], baseOffset: number, query: string): number[] {
    const offsets: number[] = [];
    let cursor = baseOffset;
    for (const entry of entries) {
      offsets.push(cursor);
      if (query) {
        cursor += countMatchesInText(entry.content, query);
      }
    }
    return offsets;
  }

  async function handleLoadEarlierHistory(loadAll = false): Promise<void> {
    if (loadingHistory || !session.hasEarlierHistory) return;
    loadingHistory = true;
    localError = null;
    const tid = threadId;
    const switches = threadSwitches;
    try {
      const maxPages = loadAll ? 40 : 1;
      let cursor = session.oldestSeq;
      for (let i = 0; i < maxPages; i += 1) {
        if (tid !== threadId) break;
        const page = await client.loadThreadHistory(tid, cursor, loadAll ? 1000 : 500);
        if (tid !== threadId || switches !== threadSwitches || !streamEl) break;
        // The regular layout reconciliation anchors the current reader after
        // the page arrives, even if they moved or new output streamed meanwhile.
        onUpdateSession(tid, (s) =>
          prependHistoryPage(s, page.events, page.hasMore, page.oldestSeq),
        );
        await tick();
        if (!page.hasMore || page.events.length === 0 || (page.oldestSeq > 0 && page.oldestSeq >= cursor && cursor > 0)) {
          break;
        }
        cursor = page.oldestSeq;
      }
    } catch (err) {
      if (tid === threadId && switches === threadSwitches) localError = formatError(err);
    } finally {
      if (tid === threadId && switches === threadSwitches) {
        loadingHistory = false;
      }
    }
  }

  function nestedScrollerConsumes(event: Event, el: HTMLElement, direction: number): boolean {
    for (const node of event.composedPath()) {
      if (node === el) break;
      if (!(node instanceof HTMLElement) || node.scrollHeight <= node.clientHeight) continue;
      const style = getComputedStyle(node);
      if (/^(auto|scroll|overlay)$/.test(style.overflowY)
        && consumesScroll(node, direction, style.overscrollBehaviorY !== 'auto')) return true;
    }
    return false;
  }

  $effect(() => {
    const el = streamEl;
    if (!el) return;
    let touchY: number | undefined;
    function intent(event: Event, direction: number): void {
      if (!el || !direction || event.defaultPrevented || nestedScrollerConsumes(event, el, direction)) return;
      const follow = followsInput(pinnedToBottom, direction, el);
      if (follow !== pinnedToBottom) {
        if (follow) scrollToBottom();
        else stopFollowing();
      }
    }
    const wheel = (event: WheelEvent) => {
      if (!event.ctrlKey) intent(event, event.deltaY);
    };
    const touchStart = (event: TouchEvent) => {
      touchY = event.touches.length === 1 ? event.touches[0].clientY : undefined;
    };
    const touchMove = (event: TouchEvent) => {
      const next = event.touches.length === 1 ? event.touches[0].clientY : undefined;
      if (next !== undefined && touchY !== undefined) intent(event, touchY - next);
      touchY = next;
    };
    const keydown = (event: KeyboardEvent) => {
      if (event.altKey || isEditableTarget(event.target)) return;
      if (event.key === ' ' && event.target instanceof Element && event.target.closest('button')) return;
      intent(event, scrollKeyDirection(event.key, event.shiftKey, event.ctrlKey || event.metaKey));
    };
    const pointerDown = (event: PointerEvent) => {
      if (event.button !== 0 || event.target !== el || bottomOffset(el) <= 0) return;
      const x = event.clientX - el.getBoundingClientRect().left - el.clientLeft;
      if (x < 0 || x >= el.clientWidth) stopFollowing();
    };
    const events = new AbortController();
    const options = { passive: true, signal: events.signal };
    el.addEventListener('wheel', wheel, options);
    el.addEventListener('touchstart', touchStart, options);
    el.addEventListener('touchmove', touchMove, options);
    el.addEventListener('keydown', keydown, options);
    el.addEventListener('pointerdown', pointerDown, options);
    return () => events.abort();
  });

  function handleStreamScroll(): void {
    const el = streamEl;
    if (!el?.clientHeight || document.hidden) return;
    const bottom = bottomOffset(el);
    if (pinnedToBottom && bottom - el.scrollTop > 2) {
      // A clamp followed by regrowth can leave the tail mounted and an empty
      // spacer in view. Restore it before paint, then verify after rendering.
      syncViewport(el);
      if (pinnedToBottom) void viewportSync.schedule();
    } else if (!pinnedToBottom && scrollTop > bottom) {
      syncViewport(el);
    } else {
      readScroll(el);
    }
    if (scrollTop <= 24 && !pinnedToBottom && session.hasEarlierHistory && !loadingHistory) {
      void handleLoadEarlierHistory(false);
    }
  }

  function scrollToBottom(): void {
    viewportSync.cancel();
    pinnedToBottom = true;
    if (streamEl) scrollTop = streamEl.scrollTop;
    void viewportSync.schedule();
  }

  function resizePrompt(): void {
    if (!promptEl) return;
    // Measure unconstrained content height with overflow hidden so border-box never traps a scrollbar.
    promptEl.style.overflowY = 'hidden';
    promptEl.style.height = '0px';
    const cs = typeof getComputedStyle === 'function' ? getComputedStyle(promptEl) : null;
    const fontSize = cs ? parseFloat(cs.fontSize) || 13 : 13;
    const parsedLine = cs ? parseFloat(cs.lineHeight) : Number.NaN;
    const lineHeight = Number.isFinite(parsedLine) && parsedLine > 0 ? parsedLine : fontSize * 1.35;
    const { heightPx, overflowY } = computeComposerHeight({
      scrollHeight: promptEl.scrollHeight,
      lineHeight,
      paddingTop: cs ? parseFloat(cs.paddingTop) || 0 : 4,
      paddingBottom: cs ? parseFloat(cs.paddingBottom) || 0 : 4,
      borderTop: cs ? parseFloat(cs.borderTopWidth) || 0 : 1,
      borderBottom: cs ? parseFloat(cs.borderBottomWidth) || 0 : 1,
      maxRows: COMPOSER_MAX_ROWS,
    });
    promptEl.style.height = `${heightPx}px`;
    promptEl.style.overflowY = overflowY;
  }

  function isEditableTarget(target: EventTarget | null): boolean {
    if (!(target instanceof HTMLElement)) return false;
    const tag = target.tagName;
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable;
  }

  async function focusBlockElement(blockId: string | null): Promise<void> {
    if (!blockId || !streamEl) return;
    jumpToBlock(blockId, 'nearest');
    const generation = viewportSync.generation;
    await tick();
    if (!streamEl || generation !== viewportSync.generation) return;
    const button =
      streamEl.querySelector<HTMLButtonElement>(
        `button[data-block-id="${CSS.escape(blockId)}"]`,
      ) ??
      streamEl.querySelector<HTMLButtonElement>(
        `[data-block-id="${CSS.escape(blockId)}"] button[data-slot="collapsible-trigger"]`,
      );
    if (button) {
      syncViewport(streamEl);
      button.focus({ preventScroll: true });
      button.scrollIntoView({ block: 'nearest' });
      scrollTop = streamEl.scrollTop;
    }
  }

  async function handleResume(): Promise<void> {
    if (actionBusy || isViewOnly()) return;
    actionBusy = true;
    localError = null;
    try {
      await onResumeThread(threadId);
      promptEl?.focus();
    } catch (err) {
      localError = formatError(err);
    } finally {
      actionBusy = false;
    }
  }

  async function handleRestart(): Promise<void> {
    if (actionBusy || isViewOnly()) return;
    actionBusy = true;
    localError = null;
    try {
      await onRestartThread(threadId);
      promptEl?.focus();
    } catch (err) {
      localError = formatError(err);
    } finally {
      actionBusy = false;
    }
  }

  async function handleStop(): Promise<void> {
    if (actionBusy || isViewOnly()) return;
    actionBusy = true;
    localError = null;
    try {
      await client.stopThread(threadId);
    } catch (err) {
      localError = formatError(err);
    } finally {
      actionBusy = false;
    }
  }

  async function handleCancelTurn(): Promise<void> {
    if (isViewOnly()) return;
    localError = null;
    try {
      await client.cancelTurn(threadId);
    } catch (err) {
      localError = formatError(err);
    }
  }

  async function handleClearEvents(): Promise<void> {
    if (isViewOnly()) return;
    localError = null;
    try {
      await client.clearEvents(threadId);
    } catch (err) {
      localError = formatError(err);
    }
  }

  async function handleRespondPermission(response: PermissionResponse): Promise<void> {
    if (isViewOnly()) return;
    if (respondingPermissionId === response.requestId) return;
    respondingPermissionId = response.requestId;
    localError = null;
    try {
      await client.respondPermission(threadId, response);
    } catch (err) {
      localError = formatError(err);
    } finally {
      respondingPermissionId = null;
    }
  }

  async function handleRespondQuestion(response: QuestionResponse): Promise<void> {
    if (isViewOnly() || respondingQuestionId === response.requestId) return;
    respondingQuestionId = response.requestId;
    localError = null;
    try {
      await client.respondQuestion(threadId, response);
    } catch (err) {
      localError = formatError(err);
    } finally {
      respondingQuestionId = null;
    }
  }

  async function handleSubmit(mode: PromptDeliveryMode = 'soft'): Promise<void> {
    if (isViewOnly()) return;
    const targetThreadId = threadId;
    const targetCwd = effectiveCwd;
    const targetHarness = threadHarness;
    const isHosted = hosted;
    const switchesAtSubmit = threadSwitches;
    const raw = promptText;
    const trimmed = raw.trim();
    const skillsToSend = [...selectedSkills];

    // Puts a failed send back where it came from and reports whether the composer took it.
    // Omit `files` when the send left the attachments in place.
    function restoreFailedSend(composerText: string, draftText: string, files?: string[]): boolean {
      // The switch effect saves the composer under lastThreadId, so that decides where to write.
      const inComposer = lastThreadId === targetThreadId;
      const draft = inComposer
        ? { text: promptText, files: attachedFiles }
        : getThreadDraft(targetThreadId);
      // After a switch, anything the user wrote there since is newer than the failed send.
      if (threadSwitches !== switchesAtSubmit && (draft.text || (files && draft.files.length > 0))) {
        return false;
      }
      const text = inComposer ? composerText : draftText;
      if (inComposer) {
        promptText = text;
        if (files) attachedFiles = files;
        void tick().then(resizePrompt);
      }
      setThreadDraft(targetThreadId, text, files ?? draft.files);
      return inComposer;
    }

    // Shell mode (`!` prefix or interactive shellMode) runs locally in the project cwd
    // regardless of ACP agent state (idle, busy, or stopped) and never sends to the LLM.
    const isShellSubmit = shellMode || (skillsToSend.length === 0 && trimmed.startsWith('!'));
    if (isShellSubmit) {
      const shellCmd = (shellMode ? trimmed : trimmed.slice(1)).trim();
      if (!shellCmd) return;
      const blocked = hostedCommandNotice(isHosted, 'shell');
      if (blocked) {
        localNotice = blocked;
        return;
      }
      pushPromptHistory(`!${shellCmd}`);
      historyCursor = { index: null, draft: '' };
      pulledQueuedText = null;
      promptText = '';
      shellMode = false;
      clearThreadDraft(targetThreadId);
      slashMenuDismissed = false;
      fileMenuItems = [];
      fileMenuDismissed = false;
      localError = null;
      pinnedToBottom = true;
      void tick().then(resizePrompt);
      try {
        await client.runShellCommand(targetThreadId, shellCmd);
      } catch (err) {
        // A draft keeps no shell mode, so it needs the `!` to stay a shell command.
        if (restoreFailedSend(shellCmd, `!${shellCmd}`)) shellMode = true;
        if (threadId === targetThreadId) localError = formatError(err);
      }
      return;
    }

    if (!trimmed && skillsToSend.length === 0) return;

    const cmd = skillsToSend.length === 0 ? parseSlashCommand(trimmed) : null;
    // These run on this machine, so a hosted thread keeps the composer as it is.
    if (cmd?.kind === 'improve' || (cmd?.kind === 'swarm' && !isSwarmBoardCommand(cmd.goal))) {
      const blocked = hostedCommandNotice(isHosted, cmd.kind);
      if (blocked) {
        localNotice = blocked;
        return;
      }
    }
    if (cmd && cmd.kind !== 'unknown') {
      pushPromptHistory(trimmed);
      historyCursor = { index: null, draft: '' };
      pulledQueuedText = null;
      promptText = '';
      slashMenuDismissed = false;
      localNotice = null;
      void tick().then(resizePrompt);

      switch (cmd.kind) {
        case 'resume':
          await handleResume();
          return;
        case 'start':
          await handleRestart();
          return;
        case 'stop':
          await handleStop();
          return;
        case 'archive':
          if (onArchiveThread) {
            await onArchiveThread(threadId);
          } else {
            await client.archiveThread(threadId);
          }
          return;
        case 'cancel':
          await handleCancelTurn();
          return;
        case 'clear':
          await handleClearEvents();
          return;
        case 'rename':
          if (!cmd.title) {
            localError = 'Usage: /rename <new title>';
            return;
          }
          try {
            await client.renameThread(targetThreadId, cmd.title);
            if (threadId === targetThreadId) localError = null;
          } catch (err) {
            if (threadId === targetThreadId) localError = formatError(err);
          }
          return;
        case 'mode': {
          if (!cmd.modeId) {
            if (openCmdPicker('mode')) return;
            localNotice = `This ACP session does not expose switchable modes (current: ${session.permissionMode || 'default'}).`;
            return;
          }
          await handleSelectMode(cmd.modeId);
          return;
        }
        case 'model': {
          if (!cmd.modelId) {
            if (openCmdPicker('model')) return;
            localNotice = `This ACP session does not expose switchable models (current: ${session.model || 'default'}).`;
            return;
          }
          configBusy = true;
          localError = null;
          try {
            await client.setModel(targetThreadId, cmd.modelId);
          } catch (err) {
            if (threadId === targetThreadId) localError = formatError(err);
          } finally {
            configBusy = false;
          }
          return;
        }
        case 'effort': {
          const effortOpt = selectConfigOptions.find(
            (o) =>
              o.category?.toLowerCase() === 'thought_level' ||
              o.id.toLowerCase() === 'thought_level' ||
              o.id.toLowerCase() === 'effort',
          );
          if (!cmd.effort) {
            if (openCmdPicker('effort')) return;
            localNotice = 'This ACP session does not expose a live effort/thought_level option.';
            return;
          }
          if (!effortOpt) {
            localError = 'This ACP session does not expose a live effort/thought_level option.';
            return;
          }
          await handleSelectConfigOption(effortOpt.id, cmd.effort);
          return;
        }
        case 'swarm': {
          const liveApexSwarm = effectiveApexSwarm?.live ? effectiveApexSwarm : null;
          const liveAgySwarm = targetHarness === 'agy' && agySwarm?.exists && agySwarm.live ? agySwarm : null;

          if (isSwarmBoardCommand(cmd.goal)) {
            // A hosted thread's swarm is on its host, so a local Antigravity swarm does not count.
            if (liveApexSwarm || (!isHosted && liveAgySwarm)) {
              onOpenSwarm?.(targetThreadId);
              return;
            }
            localNotice = isHosted
              ? 'No swarm is loaded for this thread. Load it from Swarm Hosts.'
              : 'No active swarm for this thread. Run /swarm <task> to start one.';
            return;
          }

          const intent = isCrossAcpSwarmIntent(
            cmd.goal,
            targetHarness,
            Boolean(liveApexSwarm),
          );

          // Enforce 1-swarm-per-TUI across native AGY and persistent cross-ACP swarms.
          if (intent.useApex && liveAgySwarm && !liveApexSwarm) {
            localError =
              'This thread already has a live Antigravity swarm (1 swarm per TUI). Conclude it before starting a cross-ACP swarm.';
            return;
          }
          if (!intent.useApex && liveApexSwarm) {
            localError =
              'This thread already has a live persistent swarm (1 swarm per TUI). Submit to it or conclude it first.';
            return;
          }

          if (!intent.useApex) {
            if (session.runState !== 'idle' && session.runState !== 'stopped' && session.runState !== 'error') {
              localError = `Thread is ${session.runState}. Press Esc or Ctrl+C to cancel.`;
              return;
            }
            const swarmPrompt = buildAgySwarmCommand(intent.cleanGoal);
            const filesToSend = [...attachedFiles];
            attachedFiles = [];
            fileMenuItems = [];
            fileMenuDismissed = false;
            localError = null;
            pinnedToBottom = true;
            try {
              await client.submitPrompt(targetThreadId, swarmPrompt, filesToSend, 'soft');
              if (threadId === targetThreadId) localNotice = 'Antigravity /swarm started';
            } catch (err) {
              restoreFailedSend(raw, raw, filesToSend);
              if (threadId === targetThreadId) localError = formatError(err);
            }
            return;
          }

          if (!intent.cleanGoal) {
            if (liveApexSwarm) {
              onOpenSwarm?.(targetThreadId);
            } else {
              localError = 'Usage: /swarm [--apex] <task>';
            }
            return;
          }

          localError = null;
          try {
            const daemonSt = await client.ensureSwarmDaemon();
            swarmQuotaCtx?.onDaemonStatus(daemonSt);
            let targetSwarm = liveApexSwarm;
            if (!targetSwarm) {
              targetSwarm = await client.createApexSwarm({
                title: intent.cleanGoal.slice(0, 64),
                rootThreadId: targetThreadId,
                repoPaths: targetCwd ? [targetCwd] : [],
                preferredHarness: targetHarness,
              });
              swarmQuotaCtx?.onApexSwarmSnapshot(targetSwarm);
            }
            const task = await client.submitSwarmRequest({
              swarmId: targetSwarm.swarmId,
              prompt: intent.cleanGoal,
              title: intent.cleanGoal.slice(0, 64),
              repoPath: targetCwd || targetSwarm.repoPaths[0] || '',
              preferredHarness: targetHarness,
            });
            void client
              .getApexSwarm(targetSwarm.swarmId)
              .then((updated) => swarmQuotaCtx?.onApexSwarmSnapshot(updated))
              .catch(() => {});
            if (threadId === targetThreadId) {
              onOpenSwarm?.(targetSwarm.rootThreadId || targetSwarm.swarmId);
              localNotice = `Persistent cross-ACP swarm active (${targetSwarm.title || targetSwarm.swarmId}) — queued feature ${task.id}`;
            }
          } catch (err) {
            restoreFailedSend(raw, raw);
            if (threadId === targetThreadId) localError = formatError(err);
          }
          return;
        }
        case 'improve': {
          const filter = (cmd.filter ?? '').trim();
          const swarmMatch = /^swarm=(\S+)$/i.exec(filter);
          const swarmFilterId = swarmMatch ? swarmMatch[1] : '';
          localError = null;
          try {
            const [stats, digest] = await Promise.all([
              client.getReflectionStats(targetCwd).catch(() => null),
              client.getReflectionDigest(targetCwd, 'pending', swarmFilterId),
            ]);
            if (
              (stats && stats.pending === 0 && !swarmFilterId) ||
              !digest.trim() ||
              digest.includes('_No matching reflections._')
            ) {
              if (threadId === targetThreadId) {
                localNotice = 'No pending sign-off reflections found for an improvement cycle.';
              }
              return;
            }
            const improvePrompt = [
              '/improve-cycle',
              filter ? `Filter: ${filter}` : '',
              '',
              'Run an Improvement Cycle over the accumulated sign-off reflections below. Analyze cross-feature patterns, audit repo tooling/skills/configs for inconsistencies, implement improvements, and mark processed reflections consumed.',
              '',
              digest.trim(),
            ]
              .filter((line, idx) => idx > 1 || line.length > 0)
              .join('\n');
            await client.submitPrompt(targetThreadId, improvePrompt, [], 'soft');
            if (threadId === targetThreadId) {
              localNotice = 'Improvement cycle submitted with pending reflections digest.';
            }
          } catch (err) {
            // The command stays cleared while its error is on screen; after a switch it goes back to the draft.
            if (threadId === targetThreadId) localError = formatError(err);
            else restoreFailedSend(raw, raw);
          }
          return;
        }
        case 'detach':
          onDetachThread?.();
          return;
        case 'redock':
          onRedockThread?.();
          return;
        case 'settings':
          onOpenSettings?.();
          return;
        case 'env':
          if (onOpenEnv) {
            onOpenEnv(thread.info.workspaceId || undefined);
          } else {
            localNotice = 'Environment controls are available in the main workspace window.';
          }
          return;
        case 'onboard':
          if (onOpenOnboarding) {
            onOpenOnboarding();
          } else {
            localNotice = 'Project onboarding is available in the main workspace window.';
          }
          return;
        case 'vault':
          onOpenVault?.();
          return;
        case 'browser':
          onOpenBrowser?.(cmd.url);
          return;
        case 'help':
          localNotice = HELP_TEXT;
          return;
      }
    }

    const filesToSend = [...attachedFiles];
    const skillPrefix = skillsToSend.map((s) => `/${s}`).join(' ');
    const fullPrompt = [skillPrefix, trimmed].filter(Boolean).join('\n').trim();
    pushPromptHistory(fullPrompt);
    historyCursor = { index: null, draft: '' };
    pulledQueuedText = null;
    promptText = '';
    selectedSkills = [];
    attachedFiles = [];
    clearThreadDraft(targetThreadId);
    fileMenuItems = [];
    fileMenuDismissed = false;
    void tick().then(resizePrompt);
    localError = null;
    pinnedToBottom = true;

    try {
      await client.submitPrompt(targetThreadId, fullPrompt, filesToSend, mode);
    } catch (err) {
      // A draft keeps no skill chips, so it takes the prompt with the skills written out.
      const draftText = skillsToSend.length > 0 ? fullPrompt : raw;
      if (restoreFailedSend(raw, draftText, filesToSend)) selectedSkills = skillsToSend;
      if (threadId === targetThreadId) localError = formatError(err);
    }
  }

  async function handleEditQueuedPrompt(queueId: string): Promise<void> {
    if (queueBusy || isViewOnly()) return;
    queueBusy = true;
    localError = null;
    const targetThreadId = threadId;
    try {
      const removed = await client.removeQueuedPrompt(targetThreadId, queueId);
      // Immediately clear the unsent item from the steer/queue bar without waiting for the next state event.
      onUpdateSession(targetThreadId, (s) => ({
        ...s,
        queuedPrompts: s.queuedPrompts.filter((q) => q.id !== queueId),
      }));
      if (removed.text) {
        removePromptHistoryEntry(removed.text);
      }
      if (threadId !== targetThreadId) {
        return;
      }
      if (removed.text) {
        promptText = promptText.trim()
          ? `${removed.text}\n${promptText}`
          : removed.text;
      }
      pulledQueuedText = promptText.trim() || null;
      historyCursor = { index: null, draft: '' };
      if (removed.files && removed.files.length > 0) {
        const merged = new Set([...attachedFiles, ...removed.files]);
        attachedFiles = Array.from(merged);
      }
      void tick().then(() => {
        resizePrompt();
        if (promptEl) {
          promptEl.focus();
          const end = promptEl.value.length;
          promptEl.setSelectionRange(end, end);
        }
      });
    } catch (err) {
      localError = formatError(err);
    } finally {
      queueBusy = false;
    }
  }

  async function handleRemoveQueuedPrompt(queueId: string): Promise<void> {
    if (queueBusy || isViewOnly()) return;
    queueBusy = true;
    localError = null;
    const targetThreadId = threadId;
    try {
      await client.removeQueuedPrompt(targetThreadId, queueId);
      onUpdateSession(targetThreadId, (s) => ({
        ...s,
        queuedPrompts: s.queuedPrompts.filter((q) => q.id !== queueId),
      }));
    } catch (err) {
      localError = formatError(err);
    } finally {
      queueBusy = false;
    }
  }

  async function handleClearPromptQueue(): Promise<void> {
    if (queueBusy || isViewOnly()) return;
    queueBusy = true;
    localError = null;
    try {
      await client.clearPromptQueue(threadId);
    } catch (err) {
      localError = formatError(err);
    } finally {
      queueBusy = false;
    }
  }

  async function handleResumePromptQueue(): Promise<void> {
    if (queueBusy || isViewOnly()) return;
    queueBusy = true;
    localError = null;
    try {
      await client.resumePromptQueue(threadId);
    } catch (err) {
      localError = formatError(err);
    } finally {
      queueBusy = false;
    }
  }

  function isPromptSingleLine(): boolean {
    if (!promptEl) return !promptText.includes('\n');
    if (promptText.includes('\n')) return false;
    const cs = typeof getComputedStyle === 'function' ? getComputedStyle(promptEl) : null;
    const lh = cs ? parseFloat(cs.lineHeight) || 22 : 22;
    const py = cs ? (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.paddingBottom) || 0) : 6;
    return promptEl.scrollHeight <= Math.ceil(lh + py + 4);
  }

  function currentComposerHistoryText(): string {
    if (shellMode) {
      return promptText.length > 0 ? `!${promptText}` : '!';
    }
    return promptText;
  }

  function applyHistoryEntry(nextText: string): void {
    pulledQueuedText = null;
    if (nextText.startsWith('!')) {
      shellMode = true;
      promptText = nextText.slice(1);
    } else {
      shellMode = false;
      promptText = nextText;
    }
    slashMenuDismissed = true;
    fileMenuDismissed = true;
    fileMenuItems = [];
    void tick().then(() => {
      resizePrompt();
      if (promptEl) {
        const end = promptEl.value.length;
        promptEl.setSelectionRange(end, end);
      }
    });
  }

  function handlePromptKeydown(event: KeyboardEvent): void {
    if (isViewOnly()) return;
    if (
      event.key === '!' &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      !shellMode &&
      promptText.length === 0 &&
      selectedSkills.length === 0
    ) {
      event.preventDefault();
      shellMode = true;
      slashMenuDismissed = true;
      fileMenuDismissed = true;
      fileMenuItems = [];
      return;
    }

    if (
      event.key === 'Backspace' &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      shellMode &&
      promptEl &&
      (promptEl.selectionStart ?? 0) === 0 &&
      (promptEl.selectionEnd ?? 0) === 0 &&
      promptText.length === 0
    ) {
      event.preventDefault();
      shellMode = false;
      return;
    }
    if (
      event.key === 'Backspace' &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      selectedSkills.length > 0 &&
      promptEl &&
      (promptEl.selectionStart ?? 0) === 0 &&
      (promptEl.selectionEnd ?? 0) === 0
    ) {
      event.preventDefault();
      selectedSkills = selectedSkills.slice(0, -1);
      void tick().then(resizePrompt);
      return;
    }

    if (slashMenuItems.length > 0) {
      if (event.key === 'ArrowDown') {
        event.preventDefault();
        slashMenuIndex = (slashMenuIndex + 1) % slashMenuItems.length;
        return;
      }
      if (event.key === 'ArrowUp') {
        event.preventDefault();
        slashMenuIndex = (slashMenuIndex - 1 + slashMenuItems.length) % slashMenuItems.length;
        return;
      }
      if (event.key === 'Tab') {
        event.preventDefault();
        applySlashMenuItem(slashMenuItems[slashMenuIndex]);
        return;
      }
      if (event.key === 'Escape') {
        event.preventDefault();
        slashMenuDismissed = true;
        return;
      }
      if (shouldSubmitPrompt(event)) {
        event.preventDefault();
        applySlashMenuItem(slashMenuItems[slashMenuIndex]);
        return;
      }
    }

    if (fileMenuItems.length > 0) {
      if (event.key === 'ArrowDown') {
        event.preventDefault();
        fileMenuIndex = (fileMenuIndex + 1) % fileMenuItems.length;
        return;
      }
      if (event.key === 'ArrowUp') {
        event.preventDefault();
        fileMenuIndex = (fileMenuIndex - 1 + fileMenuItems.length) % fileMenuItems.length;
        return;
      }
      if (event.key === 'Tab') {
        event.preventDefault();
        applyFileMenuItem(fileMenuItems[fileMenuIndex]);
        return;
      }
      if (event.key === 'Escape') {
        event.preventDefault();
        fileMenuDismissed = true;
        fileMenuItems = [];
        return;
      }
      if (shouldSubmitPrompt(event)) {
        event.preventDefault();
        applyFileMenuItem(fileMenuItems[fileMenuIndex]);
        return;
      }
    }

    if (
      (event.key === 'ArrowUp' || event.key === 'ArrowDown') &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      !event.shiftKey
    ) {
      const selStart = promptEl?.selectionStart ?? 0;
      const selEnd = promptEl?.selectionEnd ?? selStart;
      if (selStart === selEnd) {
        if (event.key === 'ArrowUp') {
          const atTop =
            promptText.length === 0 ||
            selStart === 0 ||
            isPromptSingleLine() ||
            (historyCursor.index !== null && !promptText.slice(0, selStart).includes('\n'));
          const upAction = resolveComposerUpArrowAction({
            queuedPrompts: session.queuedPrompts,
            promptText,
            pulledQueuedText,
            shellMode,
            hasSelectedSkills: selectedSkills.length > 0,
            queueBusy,
            atTop,
          });
          if (upAction.kind === 'edit_queued') {
            event.preventDefault();
            event.stopPropagation();
            void handleEditQueuedPrompt(upAction.queueId);
            return;
          }
          if (upAction.kind === 'wait_queue') {
            event.preventDefault();
            event.stopPropagation();
            return;
          }
          if (upAction.kind === 'history') {
            const stepped = stepPromptHistory(
              'up',
              getPromptHistory(),
              historyCursor,
              currentComposerHistoryText(),
            );
            if (stepped.changed) {
              event.preventDefault();
              historyCursor = stepped.cursor;
              applyHistoryEntry(stepped.text);
              return;
            }
          }
        } else if (historyCursor.index !== null) {
          const atBottom =
            selEnd === promptText.length ||
            isPromptSingleLine() ||
            !promptText.slice(selEnd).includes('\n');
          if (atBottom) {
            const stepped = stepPromptHistory(
              'down',
              getPromptHistory(),
              historyCursor,
              currentComposerHistoryText(),
            );
            if (stepped.changed) {
              event.preventDefault();
              historyCursor = stepped.cursor;
              applyHistoryEntry(stepped.text);
              return;
            }
          }
        }
      }
    }

    if (shellMode && shouldSubmitPrompt(event)) {
      event.preventDefault();
      void handleSubmit('soft');
      return;
    }

    const delivery = resolvePromptSubmitDelivery(event, isBusyForQueue, defaultBusyDelivery);
    if (delivery) {
      event.preventDefault();
      void handleSubmit(delivery);
      return;
    }

    if (event.key === 'Escape' && !activePermission) {
      event.preventDefault();
      if (shellMode) {
        shellMode = false;
      } else if (localNotice) {
        localNotice = null;
      } else if (activeQuestion) {
        // The least destructive meaning: a second Escape still cancels the turn.
        void handleRespondQuestion({ requestId: activeQuestion.requestId, outcome: 'dismissed' });
      } else if (isTurnActive) {
        void handleCancelTurn();
      } else {
        promptEl?.blur();
      }
    }
  }

  function handleGlobalKeydown(event: KeyboardEvent): void {
    if (hasOpenModal()) return;
    // Only the focused pane's active canvas consumes global hotkeys.
    if (!focused) {
      return;
    }

    if (
      event.key === 'Escape' &&
      isMyVoiceSession &&
      (pttSnapshot.state === 'recording' ||
        pttSnapshot.state === 'holding' ||
        pttSnapshot.state === 'transcribing')
    ) {
      event.preventDefault();
      event.stopPropagation();
      cancelVoiceRecording(threadId);
      return;
    }

    if (!viewOnly && handleVoiceKeyDown(threadId, event)) {
      return;
    }

    // Cmd/Ctrl+F opens inline scrollback search for this pane.
    if (
      (event.metaKey || event.ctrlKey) &&
      !event.altKey &&
      !event.shiftKey &&
      event.key.toLowerCase() === 'f'
    ) {
      event.preventDefault();
      openSearch();
      return;
    }

    // Ctrl+C cancels an active turn when nothing is selected for copy.
    if (event.ctrlKey && !event.metaKey && !event.altKey && event.key.toLowerCase() === 'c') {
      const hasSelection = Boolean(window.getSelection()?.toString());
      if (!hasSelection && isTurnActive) {
        event.preventDefault();
        void handleCancelTurn();
      }
      return;
    }

    if (event.ctrlKey || event.metaKey || event.altKey) {
      return;
    }

    const editable = isEditableTarget(event.target);
    const inEmptyPrompt = event.target === promptEl && promptText.length === 0;

    // Inline permission hotkeys (y / a / n / Esc): zero-mouse reachable whenever pending.
    if (!viewOnly && activePermission && (!editable || inEmptyPrompt || event.key === 'Escape')) {
      const action = resolvePermissionKey(event.key, activePermission);
      if (action) {
        event.preventDefault();
        if (respondingPermissionId === activePermission.requestId) {
          return;
        }
        if (action.action === 'respond') {
          void handleRespondPermission(action.response);
        } else {
          void handleCancelTurn();
        }
        return;
      }
    }

    if (editable) {
      return;
    }

    const activeEl = typeof document !== 'undefined' ? document.activeElement : null;
    const blockNavActive =
      hasCollapsible &&
      session.focusedBlockId !== null &&
      isInsideCollapsibleOrStreamBlock(activeEl);

    if (
      event.key.length === 1 &&
      !blockNavActive &&
      !activeCmdPicker &&
      !searchOpen &&
      event.target !== promptEl &&
      !(
        event.key === ' ' &&
        activeEl instanceof HTMLElement &&
        activeEl.tagName === 'BUTTON'
      ) &&
      !elementSwallowsKeybinds(activeEl, promptEl) &&
      shouldAutoFocusComposer({
        focused,
        hasPendingPermission: Boolean(activePermission),
        hasPendingQuestion: Boolean(activeQuestion),
        hasPendingVaultRequest: Boolean(activeVaultRequest),
        activeElement: activeEl,
        promptEl,
        focusedBlockId: session.focusedBlockId,
      })
    ) {
      focusPromptPreventScroll();
      return;
    }

    if (event.key === 'j' || event.key === 'ArrowDown') {
      if (hasCollapsible) {
        event.preventDefault();
        const nextFocus = nextDisplayBlockFocus(displayBlocks, session.focusedBlockId, 1);
        if (nextFocus) {
          onUpdateSession(threadId, (s) => ({ ...s, focusedBlockId: nextFocus }));
          void focusBlockElement(nextFocus);
        }
      }
      return;
    }

    if (event.key === 'ArrowUp') {
      const waitingItem = pickQueuedPromptForUpArrow(session.queuedPrompts);
      if (waitingItem && !shellMode && !viewOnly) {
        const upAction = resolveComposerUpArrowAction({
          queuedPrompts: session.queuedPrompts,
          promptText,
          pulledQueuedText,
          shellMode,
          hasSelectedSkills: selectedSkills.length > 0,
          queueBusy,
          atTop: false,
        });
        if (upAction.kind === 'edit_queued') {
          event.preventDefault();
          event.stopPropagation();
          void handleEditQueuedPrompt(upAction.queueId);
          return;
        }
        if (upAction.kind === 'wait_queue') {
          event.preventDefault();
          event.stopPropagation();
          return;
        }
      }
    }

    if (event.key === 'k' || event.key === 'ArrowUp') {
      if (hasCollapsible) {
        event.preventDefault();
        const nextFocus = nextDisplayBlockFocus(displayBlocks, session.focusedBlockId, -1);
        if (nextFocus) {
          onUpdateSession(threadId, (s) => ({ ...s, focusedBlockId: nextFocus }));
          void focusBlockElement(nextFocus);
        }
      }
      return;
    }

    if (viewOnly && event.key !== 'Escape') return;

    if (event.key === 'i') {
      event.preventDefault();
      promptEl?.focus();
      return;
    }

    if (event.key === '/') {
      event.preventDefault();
      if (promptText.length === 0) {
        promptText = '/';
        pulledQueuedText = null;
      }
      promptEl?.focus();
      return;
    }

    if (event.key === '!') {
      event.preventDefault();
      if (promptText.length === 0 && selectedSkills.length === 0) {
        shellMode = true;
      }
      promptEl?.focus();
      return;
    }

    if (event.key === 'Escape') {
      if (searchOpen) {
        event.preventDefault();
        closeSearch();
        return;
      }
      if (isTurnActive) {
        event.preventDefault();
        void handleCancelTurn();
      }
    }
  }

  function handleGlobalKeyup(event: KeyboardEvent): void {
    if (!focused) return;
    handleVoiceKeyUp(threadId, event);
  }

  function handleGlobalBlur(): void {
    // Keep click-toggled recordings running when tabbing out; finalize hold-to-talk safely.
    handleVoiceWindowBlur();
  }

  function handleToggleBlock(id: string): void {
    const group = displayBlocks.find((b) => b.kind === 'tool_group' && b.id === id);
    if (group && group.kind === 'tool_group') {
      groupCollapsedOverrides = { ...groupCollapsedOverrides, [id]: !group.collapsed };
      onUpdateSession(threadId, (s) => ({ ...s, focusedBlockId: id }));
      return;
    }
    onUpdateSession(threadId, (s) => toggleBlock(s, id));
  }

  function handleFocusBlock(id: string): void {
    onUpdateSession(threadId, (s) => ({ ...s, focusedBlockId: id }));
  }

  function formatSteerTime(ts?: string): string {
    if (!ts) return '';
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return '';
    return d.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit', second: '2-digit' });
  }

  function formatSteerDelay(sentTs?: string, readTs?: string): string {
    if (!sentTs || !readTs) return '';
    const sent = Date.parse(sentTs);
    const read = Date.parse(readTs);
    if (Number.isNaN(sent) || Number.isNaN(read)) return '';
    const sec = Math.floor((read - sent) / 1000);
    if (sec < 1) return '';
    if (sec < 60) return `+${sec}s`;
    const mins = Math.floor(sec / 60);
    const rem = sec % 60;
    return rem > 0 ? `+${mins}m ${rem}s` : `+${mins}m`;
  }

  function formatSteerReceiptTooltip(sentTs?: string, readTs?: string): string {
    const sent = formatSteerTime(sentTs);
    const read = formatSteerTime(readTs);
    const delay = formatSteerDelay(sentTs, readTs);
    if (read) {
      const parts = [];
      if (sent) parts.push(`Steered at ${sent}`);
      parts.push(`Read by agent at ${read}${delay ? ` (${delay})` : ''}`);
      return parts.join(' · ');
    }
    return sent ? `Steered at ${sent} · waiting for agent to pick up` : 'Steer prompt · waiting for agent to pick up';
  }
</script>

<svelte:window onkeydown={handleGlobalKeydown} onkeyup={handleGlobalKeyup} onblur={handleGlobalBlur} />

<section
  class="canvas"
  data-slot="chat-canvas"
  data-state={displayStateClass}
  aria-label={`Thread ${thread.info.title}`}
>
  {#if hosted}
    <header class="canvas-head host-head" aria-label="Swarm host">
      <span class="pill truncate" title={hostLabel}>{hostLabel}</span>
      <span class="pill" class:sleeping>{swarmPowerLabel(host.swarmPowerState)}</span>
      <button
        type="button"
        class="pill-btn"
        disabled={viewOnly || !!hostAction || !swarmId || host.swarmPowerState === 'waking'}
        onclick={() => void handleHostAction('power')}
      >
        {sleeping ? 'Wake' : 'Sleep'}
      </button>
      <span class="pill truncate" class:owned={host.lockOwned} title={host.lockOwned ? 'Locked by you' : lockStatus}>
        {lockStatus}
      </span>
      <button type="button" class="pill-btn" disabled={!!hostAction} onclick={() => void handleHostAction('detach')}>
        Detach
      </button>
    </header>
  {/if}

  {#if !minimalChrome}
    <header class="canvas-head" data-slot="canvas-header">
      <div class="head-left">
        <span class="dot state-{displayStateClass}" aria-hidden="true"></span>
        <span class="head-title truncate" title={thread.info.title}>{thread.info.title}</span>
        <span class="pill" translate="no">{badge}</span>
        {#if session.branch}
          <span class="branch-chip truncate" title={session.branch} translate="no">
            <svg class="inline-icon" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <line x1="6" y1="3" x2="6" y2="15"></line>
              <circle cx="18" cy="6" r="3"></circle>
              <circle cx="6" cy="18" r="3"></circle>
              <path d="M18 9a9 9 0 0 1-9 9"></path>
            </svg>
            <span class="truncate">{session.branch}</span>
          </span>
        {/if}
        {#if envBadgeLabel}
          <button
            type="button"
            class="env-pill tone-{envTone}"
            title={`Environment: ${effectiveEnvSummary || effectiveEnvTarget}${effectiveGuestCwd ? `\nGuest CWD: ${effectiveGuestCwd}` : ''}${onOpenEnv ? '\nClick to open Environment controls' : ''}`}
            onclick={() => onOpenEnv?.(thread.info.workspaceId || undefined)}
          >
            {#if envStatus}
              <span class="env-dot tone-{envTone}" aria-hidden="true"></span>
            {/if}
            <span class="truncate">{envBadgeLabel}</span>
          </button>
        {/if}
        {#if sandboxBadgeLabel}
          <button
            type="button"
            class="sbx-pill"
            class:strict={effectiveSandboxMode === 'strict'}
            title={`OS Sandbox: ${sandboxModeLabel(effectiveSandboxMode)}${effectiveSandboxBackend ? `\nBackend: ${effectiveSandboxBackend}` : ''}${onOpenEnv ? '\nClick to open Environment & Sandbox controls' : ''}`}
            onclick={() => onOpenEnv?.(thread.info.workspaceId || undefined)}
          >
            <span class="truncate">{sandboxBadgeLabel}</span>
          </button>
        {/if}
      </div>
      <div class="head-actions">
        {#if constrainedQuotaAccounts.length > 0 && worstQuota}
          <button
            type="button"
            class="quota-pill"
            class:warn={worstQuota === 'constrained'}
            class:err={worstQuota === 'throttled' || worstQuota === 'cooldown'}
            title={constrainedQuotaAccounts
              .map((a) => `${a.harness}/${a.modelFamily}: ${a.status} (${Math.round(a.headroom * 100)}% headroom)`)
              .join('\n')}
            onclick={() => {
              if (swarmQuotaCtx) {
                swarmQuotaCtx.onOpenSettingsModels();
              } else {
                onOpenSettings?.();
              }
            }}
          >
            Quota: {worstQuota}
          </button>
        {/if}
        <span class="state-pill state-text-{displayStateClass}">{displayStateLabel}</span>
        {#if onOpenSwarm && Boolean(activeDisplaySwarm)}
          <button
            type="button"
            class="swarm-head-btn"
            class:has-active={swarmActiveCount > 0 || Boolean(activeDisplaySwarm)}
            title={effectiveApexSwarm ? 'Open Persistent Swarm Board' : 'Open Antigravity Swarm Board'}
            onclick={() => onOpenSwarm(threadId)}
          >
            <span>Swarm</span>
            {#if swarmActiveCount > 0}
              <span class="swarm-badge">{swarmActiveCount}</span>
            {:else if activeDisplaySwarm && activeDisplaySwarm.postCount > 0}
              <span class="swarm-badge muted">#{activeDisplaySwarm.postCount}</span>
            {/if}
          </button>
        {/if}
        <button
          type="button"
          class="head-icon-btn"
          class:active={searchOpen}
          aria-label="Search conversation"
          title="Search conversation (Cmd/Ctrl+F)"
          onclick={() => (searchOpen ? closeSearch() : openSearch())}
        >
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <circle cx="11" cy="11" r="7"></circle>
            <line x1="21" y1="21" x2="16.65" y2="16.65"></line>
          </svg>
        </button>
      </div>
    </header>
  {/if}

  {#if localNotice}
    <div class="notice-bar" class:minimal={minimalChrome} role="status" aria-live="polite">
      <div class="notice-inner">
        <pre class="notice-text">{localNotice}</pre>
        <button
          type="button"
          class="ghost-icon-btn"
          aria-label="Dismiss notice"
          title="Dismiss"
          onclick={() => (localNotice = null)}
        >
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <line x1="18" y1="6" x2="6" y2="18"></line>
            <line x1="6" y1="6" x2="18" y2="18"></line>
          </svg>
        </button>
      </div>
    </div>
  {/if}

  {#if searchOpen}
    <div class="search-bar" role="search" aria-label="Search scrollback">
      <div class="search-inner">
        <svg class="search-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <circle cx="11" cy="11" r="7"></circle>
          <line x1="21" y1="21" x2="16.65" y2="16.65"></line>
        </svg>
        <input
          bind:this={searchInputEl}
          bind:value={searchQuery}
          type="text"
          class="search-input"
          autocomplete="off"
          spellcheck="false"
          placeholder="Find in conversation…"
          aria-label="Search scrollback"
          oninput={() => {
            activeMatchIdx = 0;
            if (searchQuery.trim().length > 0) {
              void tick().then(() => void scrollToActiveMatch(0));
            }
          }}
          onkeydown={handleSearchKeydown}
        />
        <span class="search-count" aria-live="polite">
          {#if activeSearchQuery}
            {totalMatches > 0 ? `${activeMatchIdx + 1} / ${totalMatches}` : '0 matches'}
          {/if}
        </span>
        <div class="search-actions">
          <button
            type="button"
            class="ghost-icon-btn"
            disabled={totalMatches === 0}
            aria-label="Previous match"
            title="Previous match (Shift+Enter)"
            onclick={() => stepSearch(-1)}
          >
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <polyline points="18 15 12 9 6 15"></polyline>
            </svg>
          </button>
          <button
            type="button"
            class="ghost-icon-btn"
            disabled={totalMatches === 0}
            aria-label="Next match"
            title="Next match (Enter)"
            onclick={() => stepSearch(1)}
          >
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <polyline points="6 9 12 15 18 9"></polyline>
            </svg>
          </button>
          <button
            type="button"
            class="ghost-icon-btn"
            aria-label="Close search"
            title="Close search (Esc)"
            onclick={closeSearch}
          >
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <line x1="18" y1="6" x2="6" y2="18"></line>
              <line x1="6" y1="6" x2="18" y2="18"></line>
            </svg>
          </button>
        </div>
      </div>
    </div>
  {/if}

  {#if isRecovering}
    <div class="banner recovering" role="status" aria-live="polite">
      <div class="banner-inner">
        <div class="banner-msg">
          <span class="dot state-recovering" aria-hidden="true"></span>
          <span class="truncate">
            {#if session.runState === 'starting'}
              Reconnecting agent{#if session.crashCount > 0}{' '}(attempt {session.crashCount}/{MAX_CRASH_RETRIES}){/if}…
            {:else}
              Agent exited unexpectedly — auto-recovery{#if session.crashCount > 0}{' '}attempt {session.crashCount}/{MAX_CRASH_RETRIES}{/if} in progress…
            {/if}
          </span>
        </div>
        <div class="banner-actions">
          {#if session.runState !== 'starting'}
            <button
              type="button"
              class="pill-btn ok"
              disabled={actionBusy || viewOnly}
              onclick={() => void handleResume()}
              title="Cancel backoff and resume immediately"
            >
              Resume now
            </button>
          {/if}
          <button
            type="button"
            class="pill-btn danger"
            disabled={actionBusy || viewOnly}
            onclick={() => void handleStop()}
            title="Cancel automatic crash recovery"
          >
            Stop
          </button>
        </div>
      </div>
    </div>
  {/if}

  {#if localError || (session.error && !isRecovering)}
    <div class="banner error" role="alert">
      <div class="banner-inner">
        <div class="banner-msg">
          <span class="dot state-error" aria-hidden="true"></span>
          <span class="truncate">{localError || session.error}</span>
        </div>
        {#if localError}
          <button type="button" class="pill-btn" onclick={() => (localError = null)}>Dismiss</button>
        {/if}
      </div>
    </div>
  {/if}

  <div class="stream-wrap">
    <div
      class="stream"
      bind:this={streamEl}
      use:observeStreamSize
      onscroll={handleStreamScroll}
      role="log"
      aria-live="polite"
    >
      {#if !thread.hydrated}
        <div class="empty">
          <div class="empty-dot state-starting" aria-hidden="true"></div>
          <div class="empty-title">Connecting to thread…</div>
          <div class="empty-sub"><code translate="no">{threadId}</code></div>
        </div>
      {:else}
        {#if session.hasEarlierHistory}
          <div class="history-load-bar" use:observeStreamSize>
            <button
              type="button"
              class="history-load-btn"
              disabled={loadingHistory}
              onclick={() => void handleLoadEarlierHistory(false)}
            >
              {loadingHistory ? 'Loading earlier history…' : 'Load earlier history'}
            </button>
            <button
              type="button"
              class="history-load-btn subtle"
              disabled={loadingHistory}
              onclick={() => void handleLoadEarlierHistory(true)}
            >
              Load all
            </button>
          </div>
        {:else if session.truncated}
          <div class="stream-cap-notice" use:observeStreamSize>
            Earlier events from this legacy session were truncated before full archiving was enabled.
          </div>
        {/if}

        {#if displayBlocks.length === 0}
          <div class="empty">
            <div class="empty-dot state-{displayStateClass}" aria-hidden="true"></div>
            <div class="empty-title">
              {#if isRecovering}
                Recovering session…
              {:else if session.runState === 'starting'}
                Starting session…
              {:else if isRecoveryExhausted}
                Session crashed
              {:else if session.runState === 'error'}
                Session error
              {:else}
                Ready when you are
              {/if}
            </div>
            <div class="empty-sub">
              {#if isRecoveryExhausted || session.runState === 'error'}
                Send a message to reconnect automatically, or run <code translate="no">/restart</code> for a fresh session
              {:else if !isRecovering && session.runState !== 'starting'}
                Ask a question, mention <code translate="no">@file</code>, or type <code translate="no">/</code> for commands
              {/if}
            </div>
          </div>
        {:else}
          <div class="virtual-list" bind:this={listEl} use:observeStreamSize data-total-blocks={displayBlocks.length}>
            {#if virtualWindow.topSpacerPx > 0}
              <div
                class="virtual-spacer"
                style:height="{virtualWindow.topSpacerPx}px"
                aria-hidden="true"
              ></div>
            {/if}
            {#each visibleBlocks as block, offsetIdx (block.id)}
              {@const blockIndex = virtualWindow.startIndex + offsetIdx}
              {@const prevBlock = blockIndex > 0 ? displayBlocks[blockIndex - 1] : null}
              {@const legacyA2A = block.kind === 'user' ? parseLegacyA2AEnvelope(block.text, block.timestamp) : null}
              {@const parsedA2A = block.kind === 'a2a_message' ? parseA2AMessageBlock(block) : null}
              {@const swarmMsg = block.kind === 'system' ? parseSwarmSystemBlock(block) : null}
              {@const isMessageBubble = Boolean(legacyA2A || parsedA2A || swarmMsg)}
              {@const isActualUser = block.kind === 'user' && !legacyA2A}
              {@const isOutgoing = isActualUser || parsedA2A?.direction === 'outgoing' || swarmMsg?.direction === 'outgoing'}
              {@const isCollapsible = block.kind !== 'user' && block.kind !== 'assistant' && block.kind !== 'plan' && block.kind !== 'system'}
              {@const isTurnSwitch = Boolean(prevBlock && blockSpeakerKey(prevBlock) !== blockSpeakerKey(block))}
              {@const blockOffset = searchResult.blockOffsets[block.id] ?? 0}
              {@const blockCount = searchResult.blockMatchCounts[block.id] ?? 0}
              <div
                class="virtual-row"
                class:is-user={isActualUser}
                class:is-outgoing={isOutgoing}
                class:is-message-bubble={isMessageBubble}
                class:is-collapsible={isCollapsible && !parsedA2A}
                class:is-turn-switch={isTurnSwitch}
                style:padding-top="{rowPaddingTop(blockIndex, isCollapsible && !parsedA2A, isTurnSwitch)}px"
                data-block-index={blockIndex}
                data-block-id={block.id}
                use:observeStreamSize
              >
                {#if block.kind === 'user'}
                  {#if legacyA2A}
                    <MessageBubble
                      variant="a2a"
                      direction={legacyA2A.direction}
                      sender={legacyA2A.from}
                      target={legacyA2A.to}
                      sourceId={legacyA2A.fromThreadId}
                      badge={legacyA2A.subtype}
                      summary={legacyA2A.summary}
                      body={legacyA2A.body}
                      timestamp={legacyA2A.timestamp}
                      collapsible={false}
                      searchQuery={activeSearchQuery}
                      matchOffset={blockOffset}
                      activeMatchIndex={activeMatchIdx}
                      {client}
                      cwd={effectiveCwd}
                      {onOpenFileLink}
                    />
                  {:else}
                  {@const userTime = formatMessageTimestamp(block.timestamp)}
                  <div class="user-bubble" class:is-steer={block.delivery === 'hard'} data-slot="user-turn">
                    <div class="user-row">
                      <span class="user-prompt-mark" aria-hidden="true">›</span>
                      <div class="user-content">
                        {#if activeSearchQuery}
                          <div class="text-body user-text"><HighlightedText
                              text={block.text}
                              query={activeSearchQuery}
                              baseMatchIndex={blockOffset}
                              activeMatchIndex={activeMatchIdx}
                            /></div>
                        {:else}
                          <div class="user-text">
                            <ChatMarkdown
                              text={block.text}
                              {client}
                              cwd={effectiveCwd}
                              mode="inline"
                              {onOpenFileLink}
                            />
                          </div>
                        {/if}
                        {#if block.delivery === 'hard'}
                          {@const readLabel = formatSteerTime(block.steerReadAt)}
                          {@const delayLabel = formatSteerDelay(block.timestamp, block.steerReadAt)}
                          <div
                            class="steer-receipt"
                            class:is-read={Boolean(block.steerReadAt)}
                            data-slot="steer-receipt"
                            title={formatSteerReceiptTooltip(block.timestamp, block.steerReadAt)}
                          >
                            {#if block.steerReadAt}
                              <svg class="steer-receipt-icon" width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                <polyline points="20 6 9 17 4 12"></polyline>
                              </svg>
                              <span>Steer · Read{readLabel ? ` ${readLabel}` : ''}</span>
                              {#if delayLabel}
                                <span class="steer-receipt-delay">({delayLabel})</span>
                              {/if}
                            {:else if isTurnActive}
                              <span class="steer-receipt-dot" aria-hidden="true"></span>
                              <span>Steer · Sent · waiting</span>
                            {:else}
                              <span>Steer · Sent</span>
                            {/if}
                          </div>
                        {/if}
                      </div>
                      {#if userTime}
                        <span class="timestamp tabular-nums user-timestamp" data-slot="message-timestamp" title={block.timestamp}>{userTime}</span>
                      {/if}
                    </div>
                  </div>
                  {/if}
                {:else if block.kind === 'a2a_message'}
                  {@const parsed = parsedA2A ?? parseA2AMessageBlock(block)}
                  <MessageBubble
                    variant="a2a"
                    direction={parsed.direction}
                    sender={parsed.from}
                    target={parsed.to}
                    sourceId={parsed.fromThreadId}
                    badge={parsed.subtype}
                    summary={parsed.summary}
                    body={parsed.body}
                    timestamp={parsed.timestamp}
                    collapsible={true}
                    collapsed={block.collapsed}
                    focused={focused && session.focusedBlockId === block.id}
                    searchQuery={activeSearchQuery}
                    matchOffset={blockOffset}
                    matchCount={blockCount}
                    activeMatchIndex={activeMatchIdx}
                    {client}
                    cwd={effectiveCwd}
                    {onOpenFileLink}
                    onToggle={() => handleToggleBlock(block.id)}
                    onFocus={() => handleFocusBlock(block.id)}
                  />
                {:else if block.kind === 'assistant'}
                  {@const assistantTime = formatMessageTimestamp(block.timestamp)}
                  {@const segments = parseMessageSegments(block.text)}
                  {@const segOffsets = segmentOffsets(segments, blockOffset, activeSearchQuery)}
                  <div class="assistant-block" data-slot="assistant-turn">
                    {#if assistantTime}
                      <div class="assistant-head">
                        <span class="timestamp tabular-nums" data-slot="message-timestamp" title={block.timestamp}>{assistantTime}</span>
                      </div>
                    {/if}
                    {#each segments as seg, sIdx (sIdx)}
                      {#if seg.kind === 'code'}
                        {@const copyKey = `${block.id}:${sIdx}`}
                        <div class="code-block">
                          <div class="code-head">
                            <span class="code-lang" translate="no">{seg.lang || 'text'}</span>
                            <button
                              type="button"
                              class="copy-btn"
                              class:copied={copiedCodeKey === copyKey}
                              aria-label={copiedCodeKey === copyKey ? 'Code copied' : 'Copy code block'}
                              onclick={() => void handleCopyCode(copyKey, seg.code)}
                            >
                              {#if copiedCodeKey === copyKey}
                                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                  <polyline points="20 6 9 17 4 12"></polyline>
                                </svg>
                                <span>Copied</span>
                              {:else}
                                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                  <rect x="9" y="9" width="13" height="13" rx="2" ry="2"></rect>
                                  <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"></path>
                                </svg>
                                <span>Copy</span>
                              {/if}
                            </button>
                          </div>
                          <pre class="code-pre"><code><HighlightedCode
                                code={seg.code}
                                lang={seg.lang}
                                query={activeSearchQuery}
                                baseMatchIndex={segOffsets[sIdx] ?? 0}
                                activeMatchIndex={activeMatchIdx}
                              /></code></pre>
                        </div>
                      {:else if activeSearchQuery}
                        <div class="text-body"><HighlightedText
                            text={seg.text}
                            query={activeSearchQuery}
                            baseMatchIndex={segOffsets[sIdx] ?? 0}
                            activeMatchIndex={activeMatchIdx}
                          /></div>
                      {:else}
                        <ChatMarkdown
                          text={seg.text}
                          {client}
                          cwd={effectiveCwd}
                          mode="prose"
                          {onOpenFileLink}
                        />
                      {/if}
                    {/each}
                  </div>
                {:else if block.kind === 'plan'}
                  {@const entryOffsets = planEntryOffsets(block.entries, blockOffset, activeSearchQuery)}
                  <div class="plan-block">
                    <div class="plan-head">Plan</div>
                    <ul class="plan-list">
                      {#each block.entries as entry, idx (idx)}
                        <li class="plan-item status-{entry.status}">
                          <span class="plan-dot" aria-hidden="true"></span>
                          <span class="plan-status">{entry.status.replace(/_/g, ' ')}</span>
                          <span class="plan-content">
                            <HighlightedText
                              text={entry.content}
                              query={activeSearchQuery}
                              baseMatchIndex={entryOffsets[idx] ?? 0}
                              activeMatchIndex={activeMatchIdx}
                            />
                          </span>
                        </li>
                      {/each}
                    </ul>
                  </div>
                {:else if block.kind === 'system'}
                  {#if swarmMsg}
                    <MessageBubble
                      variant="swarm"
                      direction={swarmMsg.direction}
                      sender={swarmMsg.from}
                      sourceId={swarmMsg.swarmId}
                      badge={swarmMsg.kind}
                      featureId={swarmMsg.featureId}
                      summary={swarmMsg.summary}
                      body={swarmMsg.body}
                      timestamp={swarmMsg.timestamp}
                      collapsible={false}
                      searchQuery={activeSearchQuery}
                      matchOffset={blockOffset}
                      activeMatchIndex={activeMatchIdx}
                      {client}
                      cwd={effectiveCwd}
                      {onOpenFileLink}
                    />
                  {:else}
                    <div class="sys-line {block.level}">
                      <span class="sys-dot" aria-hidden="true"></span>
                      <div class="sys-body"><HighlightedText
                          text={block.message}
                          query={activeSearchQuery}
                          baseMatchIndex={blockOffset}
                          activeMatchIndex={activeMatchIdx}
                        /></div>
                    </div>
                  {/if}
                {:else}
                  <CollapsibleBlock
                    {block}
                    focused={focused && session.focusedBlockId === block.id}
                    focusedBlockId={focused ? session.focusedBlockId : null}
                    cwd={effectiveCwd}
                    {workspaceRoots}
                    searchQuery={activeSearchQuery}
                    blockMatchOffset={blockOffset}
                    blockMatchCount={blockCount}
                    blockMatchOffsets={searchResult.blockOffsets}
                    blockMatchCounts={searchResult.blockMatchCounts}
                    activeMatchIndex={activeMatchIdx}
                    onToggle={handleToggleBlock}
                    onFocus={handleFocusBlock}
                  />
                {/if}
              </div>
            {/each}
            {#if virtualWindow.bottomSpacerPx > 0}
              <div
                class="virtual-spacer"
                style:height="{virtualWindow.bottomSpacerPx}px"
                aria-hidden="true"
              ></div>
            {/if}
          </div>
        {/if}
      {/if}
    </div>

    {#if !pinnedToBottom}
      <button type="button" class="jump-bottom" onclick={scrollToBottom}>
        <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <line x1="12" y1="5" x2="12" y2="19"></line>
          <polyline points="19 12 12 19 5 12"></polyline>
        </svg>
        <span>Jump to bottom</span>
      </button>
    {/if}
  </div>

  <div class="composer-dock" data-slot="composer-dock">
    <div class="composer-dock-inner">
      {#if hosted && !host.lockOwned}
        <div class="host-notice" role="status">
          <span>
            {foreignLock ? 'Session locked by ' + holder
              : host.swarmLock?.clientId ? 'Your session lock is not active here'
              : 'No lock holder is known'} — view-only
          </span>
          {#if foreignLock && confirmingLock === lockKey}
            <span>Take the lock from the current holder?</span>
            <button type="button" class="pill-btn danger" onclick={() => void handleHostAction('lock')}>
              Confirm takeover
            </button>
            <button type="button" class="pill-btn" onclick={() => (confirmingLock = null)}>Cancel</button>
          {:else}
            <button
              type="button"
              class="pill-btn"
              disabled={!!hostAction || !swarmId}
              onclick={() => void handleHostAction('lock')}
            >
              {foreignLock ? 'Take Over Lock' : 'Acquire Lock'}
            </button>
          {/if}
        </div>
      {/if}
      {#if hosted && sleeping}
        <div class="host-hint" role="status">Swarm is sleeping — sending a prompt will wake it automatically</div>
      {/if}
      {#if activePermission && !viewOnly}
        <PermissionPrompt
          request={activePermission}
          queueCount={session.pendingPermissions.length}
          busy={respondingPermissionId === activePermission.requestId}
          cwd={effectiveCwd}
          {workspaceRoots}
          onRespond={(resp) => void handleRespondPermission(resp)}
          onCancelTurn={() => void handleCancelTurn()}
        />
      {/if}

      {#if activePermission && viewOnly}
        <div class="host-notice" role="status">
          <span title={activePermission.title}>
            Permission requested: {toolDisplayTitle(
              {
                title: activePermission.title,
                rawInput: undefined,
                toolKind: activePermission.toolKind,
              },
              pathCtx,
            )}. The lock holder has to answer.
          </span>
        </div>
      {/if}

      {#if !viewOnly}
        {#each session.pendingQuestions.slice(0, 1) as shown (shown.requestId)}
          <QuestionCard
            request={shown}
            queueCount={session.pendingQuestions.length}
            busy={respondingQuestionId === shown.requestId}
            {focused}
            onRespond={(resp) => void handleRespondQuestion(resp)}
          />
        {/each}
      {/if}

      <!-- Keyed by id so Approve and Deny act on the request that was on screen. -->
      {#each matchingVaultRequests.slice(0, 1) as shown (shown.id)}
        <VaultRequestPrompt
          request={shown}
          queueCount={matchingVaultRequests.length}
          busy={resolvingVaultReqId === shown.id}
          error={vaultReqError}
          onApprove={(payload) => handleApproveVaultRequest(shown, payload)}
          onDeny={(reason) => handleDenyVaultRequest(shown, reason)}
        />
      {/each}

      {#if slashMenuItems.length > 0 && !viewOnly}
        <div class="slash-menu" role="listbox" aria-label="Slash commands and skills">
          {#each slashMenuItems as item, idx (item.cmd)}
            <button
              type="button"
              role="option"
              aria-selected={idx === slashMenuIndex}
              class="slash-item"
              class:active={idx === slashMenuIndex}
              onmousedown={(e) => {
                e.preventDefault();
                applySlashMenuItem(item);
              }}
            >
              <span class="slash-cmd" translate="no">{item.usage ?? item.cmd}</span>
              <span class="slash-kind">
                {item.source === 'skill' ? 'skill' : item.source === 'agent' ? 'acp' : 'cmd'}
              </span>
              <span class="slash-desc truncate">{item.description}</span>
            </button>
          {/each}
        </div>
      {/if}

      {#if fileMenuItems.length > 0 && !viewOnly}
        <div class="slash-menu" role="listbox" aria-label="Workspace files">
          {#each fileMenuItems as item, idx (item.path)}
            <button
              type="button"
              role="option"
              aria-selected={idx === fileMenuIndex}
              class="slash-item"
              class:active={idx === fileMenuIndex}
              onmousedown={(e) => {
                e.preventDefault();
                applyFileMenuItem(item);
              }}
            >
              <span class="slash-cmd" translate="no">@{item.name}</span>
              <span class="slash-kind">file</span>
              <span class="slash-desc mono truncate">{item.path}</span>
            </button>
          {/each}
        </div>
      {/if}

      {#if session.queuedPrompts.length > 0}
        <div class="queue-tray" role="region" aria-label="Queued prompts">
          <div class="queue-tray-head">
            <span class="queue-tag">Queued <span class="queue-count">{session.queuedPrompts.length}</span></span>
            {#if session.queuePaused}
              <span class="queue-status paused">Paused</span>
            {:else if hasWaitingSteer}
              <span class="queue-status steer">
                Waiting for {session.activeToolCount} {session.activeToolCount === 1 ? 'tool' : 'tools'}… · ↑ edit
              </span>
            {:else}
              <span class="queue-hint">Auto-sends in order when ready · ↑ edit</span>
            {/if}
            <div class="queue-head-actions">
              {#if session.queuePaused || session.runState === 'idle'}
                <button
                  type="button"
                  class="pill-btn ok"
                  disabled={queueBusy || viewOnly}
                  onclick={() => void handleResumePromptQueue()}
                  title="Send the next queued prompt now"
                >
                  Send next
                </button>
              {/if}
              <button
                type="button"
                class="pill-btn"
                disabled={queueBusy || viewOnly}
                onclick={() => void handleClearPromptQueue()}
                title="Clear all queued prompts"
              >
                Clear
              </button>
            </div>
          </div>
          <div class="queue-list">
            {#each session.queuedPrompts as item, idx (item.id)}
              {@const queuedTime = formatMessageTimestamp(item.queuedAt)}
              <div class="queue-row mode-{item.mode}">
                <span class="queue-idx">#{idx + 1}</span>
                <span class="queue-mode-badge mode-{item.mode}">
                  {item.mode === 'hard' ? 'steer' : item.mode}
                </span>
                <span class="queue-text truncate" title={item.text}>
                  {item.text.replace(/\s+/g, ' ').trim()}
                </span>
                {#if item.files && item.files.length > 0}
                  <span class="queue-files">+{item.files.length}f</span>
                {/if}
                {#if queuedTime}
                  <span class="timestamp tabular-nums queue-timestamp" data-slot="message-timestamp" title={item.queuedAt}>{queuedTime}</span>
                {/if}
                <div class="queue-row-actions">
                  <button
                    type="button"
                    class="queue-btn"
                    disabled={queueBusy || viewOnly}
                    title="Move back into composer to edit"
                    onclick={() => void handleEditQueuedPrompt(item.id)}
                  >
                    Edit
                  </button>
                  <button
                    type="button"
                    class="queue-btn queue-rm"
                    disabled={queueBusy || viewOnly}
                    aria-label="Remove queued prompt"
                    title="Remove from queue"
                    onclick={() => void handleRemoveQueuedPrompt(item.id)}
                  >
                    ×
                  </button>
                </div>
              </div>
            {/each}
          </div>
        </div>
      {/if}

      {#if pttSnapshot.state !== 'idle' || voiceError}
        <div
          class="voice-bar"
          class:recording={pttSnapshot.state === 'recording'}
          class:transcribing={pttSnapshot.state === 'transcribing'}
          class:has-error={Boolean(voiceError)}
          role="status"
          aria-live="polite"
        >
          {#if pttSnapshot.state === 'recording'}
            <div class="voice-bar-head">
              <span class="voice-rec-dot" aria-hidden="true"></span>
              <span class="voice-tag">REC {formatVoiceDuration(pttSnapshot.durationMs)}</span>
              <span class="voice-meter" aria-hidden="true">
                <span
                  class="voice-meter-fill"
                  style="width: {Math.min(100, Math.round(pttSnapshot.level * 280))}%"
                ></span>
              </span>
              <span class="voice-hint">
                {manualMicToggled
                  ? 'Click mic or Stop to finish · Esc cancel'
                  : `Release ${voiceShortcutLabel} · Esc cancel`}
              </span>
              {#if manualMicToggled}
                <button
                  type="button"
                  class="pill-btn ok"
                  onclick={() => {
                    void stopVoiceRecording(threadId);
                  }}
                  aria-label="Stop and transcribe voice recording"
                >
                  Stop
                </button>
              {/if}
              <button
                type="button"
                class="pill-btn"
                onclick={() => {
                  cancelVoiceRecording(threadId);
                }}
                aria-label="Cancel voice recording"
              >
                Cancel
              </button>
            </div>
            <div class="voice-preview" bind:this={voiceTranscriptEl}>
              {pttSnapshot.previewText || 'Listening locally (whisper.cpp)…'}
            </div>
          {:else if pttSnapshot.state === 'holding'}
            <div class="voice-bar-head">
              <span class="voice-tag">Voice</span>
              <span class="voice-preview-inline">Hold {voiceShortcutLabel} to start dictation…</span>
            </div>
          {:else if pttSnapshot.state === 'transcribing'}
            <div class="voice-bar-head">
              <span class="voice-tag">Transcribing</span>
              <span class="voice-hint">Finalizing local whisper.cpp transcript…</span>
            </div>
            {#if pttSnapshot.previewText}
              <div class="voice-preview" bind:this={voiceTranscriptEl}>
                {pttSnapshot.previewText}
              </div>
            {/if}
          {:else if voiceError}
            <span class="voice-err-text truncate">{voiceError}</span>
            {#if onOpenVoiceSettings}
              <button
                type="button"
                class="pill-btn ok"
                onclick={() => {
                  dismissVoiceError(threadId);
                  onOpenVoiceSettings();
                }}
              >
                Voice settings
              </button>
            {/if}
            <button
              type="button"
              class="ghost-icon-btn"
              onclick={() => dismissVoiceError(threadId)}
              aria-label="Dismiss voice error"
            >
              <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                <line x1="18" y1="6" x2="6" y2="18"></line>
                <line x1="6" y1="6" x2="18" y2="18"></line>
              </svg>
            </button>
          {/if}
        </div>
      {:else if isOtherVoiceSessionActive}
        <div class="voice-bar" role="status" aria-live="polite">
          <div class="voice-bar-head">
            <span class="voice-rec-dot" aria-hidden="true"></span>
            <span class="voice-tag">
              {voiceSessionState.snapshot.state === 'transcribing'
                ? 'Transcribing in another tab'
                : `REC ${formatVoiceDuration(voiceSessionState.snapshot.durationMs)} in another tab`}
            </span>
            <span class="voice-hint">Recording continues in background</span>
            {#if voiceSessionState.snapshot.state === 'recording'}
              <button
                type="button"
                class="pill-btn ok"
                onclick={() => void stopVoiceRecording()}
                aria-label="Stop background voice recording"
              >
                Stop
              </button>
            {/if}
          </div>
        </div>
      {/if}

      <form
        class="composer-card"
        class:shell-mode={shellMode}
        data-slot="composer"
        onsubmit={(e) => {
          e.preventDefault();
          void handleSubmit(isBusyForQueue ? defaultBusyDelivery : 'soft');
        }}
      >
        {#if attachedFiles.length > 0}
          <div class="attached-files-bar" aria-label="Attached files">
            {#each attachedFiles as filePath (filePath)}
              <span class="file-chip" title={filePath}>
                <span class="file-chip-tag" aria-hidden="true">@</span>
                <span class="file-chip-path truncate" translate="no">{filePath}</span>
                <button
                  type="button"
                  class="file-chip-rm"
                  aria-label={`Remove ${filePath}`}
                  onclick={() => removeAttachedFile(filePath)}
                >
                  ×
                </button>
              </span>
            {/each}
          </div>
        {/if}

        {#if activeCmdPicker && !viewOnly}
          <div
            class="cmd-picker"
            data-slot="cmd-picker"
            role="region"
            aria-label={`Select ${activeCmdPicker}`}
          >
            <div class="cmd-picker-head">
              <span class="cmd-picker-badge" translate="no">/{activeCmdPicker}</span>
              <input
                bind:this={cmdPickerInputEl}
                bind:value={cmdPickerFilter}
                type="text"
                class="cmd-picker-filter"
                placeholder={`Filter ${activeCmdPicker}… (↑↓ move · ↵ select · Esc cancel)`}
                aria-label={`Filter ${activeCmdPicker} options`}
                onkeydown={handleCmdPickerKeydown}
                oninput={() => {
                  cmdPickerIndex = 0;
                }}
              />
              <button
                type="button"
                class="cmd-picker-close"
                title="Cancel (Esc)"
                aria-label="Cancel selection"
                onclick={closeCmdPicker}
              >
                ×
              </button>
            </div>
            <div
              bind:this={cmdPickerListEl}
              class="cmd-picker-list"
              role="listbox"
              aria-label={`${activeCmdPicker} options`}
            >
              {#if cmdPickerFilteredOptions.length === 0}
                <div class="cmd-picker-empty">No matching {activeCmdPicker} options</div>
              {:else}
                {#each cmdPickerFilteredOptions as opt, idx (opt.value)}
                  <button
                    type="button"
                    role="option"
                    aria-selected={opt.active}
                    data-picker-idx={idx}
                    class="cmd-picker-item"
                    class:highlighted={idx === cmdPickerIndex}
                    class:active={opt.active}
                    disabled={configBusy || viewOnly}
                    onmouseenter={() => (cmdPickerIndex = idx)}
                    onclick={() => void selectCmdPickerOption(opt)}
                  >
                    <span class="cmd-picker-check" aria-hidden="true">
                      {opt.active ? '✓' : ''}
                    </span>
                    <span class="cmd-picker-label truncate">{opt.label}</span>
                    {#if opt.label !== opt.value}
                      <span class="cmd-picker-val truncate" translate="no">{opt.value}</span>
                    {/if}
                    {#if opt.description}
                      <span class="cmd-picker-desc truncate">{opt.description}</span>
                    {:else if opt.group}
                      <span class="cmd-picker-desc truncate">{opt.group}</span>
                    {/if}
                  </button>
                {/each}
              {/if}
            </div>
          </div>
        {:else}
        <div class="composer-input-row">
          <div class="composer-input-main">
            {#if shellMode}
              <button
                type="button"
                class="shell-mode-bang"
                data-slot="shell-mode-chip"
                aria-label="Exit shell mode"
                title={`Shell mode (${effectiveCwd || 'project directory'}) · click, Backspace, or Esc to exit`}
                onclick={() => {
                  shellMode = false;
                  promptEl?.focus();
                }}
              >!</button>
            {:else}
              {#each selectedSkills as sk (sk)}
                <span
                  class="agent-caller-chip"
                  data-slot="agent-caller-chip"
                  title={`Agent caller (/${sk}) · Backspace to remove`}
                >
                  <ApexLogo variant="mark" size={12} className="agent-caller-icon" />
                  <span class="agent-caller-name" translate="no">{sk}</span>
                  <button
                    type="button"
                    class="agent-caller-rm"
                    aria-label={`Remove agent caller ${sk}`}
                    title={`Remove /${sk}`}
                    onclick={() => removeAgentSkill(sk)}
                  >
                    ×
                  </button>
                </span>
              {/each}
            {/if}
            <textarea
              bind:this={promptEl}
              bind:value={promptText}
              class="composer-textarea"
              disabled={viewOnly}
              class:shell-input={shellMode}
              data-voice-composer="true"
              data-tui-autofocus
              rows="1"
              aria-label={shellMode
                ? `Shell command in ${effectiveCwd || 'project directory'}`
                : `Prompt for ${thread.info.title}`}
              onfocus={() => onFocusPane?.()}
              oninput={() => {
                historyCursor = { index: null, draft: '' };
                pulledQueuedText = null;
                if (!shellMode && selectedSkills.length === 0 && promptText.startsWith('!')) {
                  shellMode = true;
                  promptText = promptText.slice(1);
                }
                slashMenuDismissed = false;
                fileMenuDismissed = false;
                if (!shellMode) {
                  consumeInlineSkillTrigger();
                }
                resizePrompt();
              }}
              onkeydown={handlePromptKeydown}
            ></textarea>
          </div>

          <div class="composer-actions">
            {#if voiceStatus === null || voiceStatus.config.enabled}
              <button
                type="button"
                class="voice-mic-btn"
                class:recording={pttSnapshot.state === 'recording'}
                class:transcribing={pttSnapshot.state === 'transcribing'}
                disabled={isOtherVoiceSessionActive || viewOnly}
                aria-pressed={pttSnapshot.state === 'recording'}
                aria-label={isOtherVoiceSessionActive
                  ? 'Voice recording active in another tab'
                  : pttSnapshot.state === 'recording'
                    ? 'Stop voice recording'
                    : 'Click to toggle dictation (local whisper.cpp)'}
                title={isOtherVoiceSessionActive
                  ? 'Voice recording is active in another tab'
                  : pttSnapshot.state === 'recording'
                    ? 'Click to stop recording · Esc cancel'
                    : `Click to toggle dictation · Hold ${voiceShortcutLabel} or ${voiceAltShortcutLabel} for push-to-talk`}
                onclick={handleMicToggle}
              >
                {#if pttSnapshot.state === 'recording'}
                  <span class="mic-rec-dot" aria-hidden="true"></span>
                  <span>REC</span>
                {:else if pttSnapshot.state === 'transcribing'}
                  <span>…</span>
                {:else}
                  <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                    <path d="M12 1a3 3 0 0 0-3 3v8a3 3 0 0 0 6 0V4a3 3 0 0 0-3-3z"></path>
                    <path d="M19 10v2a7 7 0 0 1-14 0v-2"></path>
                    <line x1="12" y1="19" x2="12" y2="23"></line>
                    <line x1="8" y1="23" x2="16" y2="23"></line>
                  </svg>
                {/if}
              </button>
            {/if}

            {#if !shellMode && isTurnActive && promptText.trim().length === 0 && selectedSkills.length === 0}
              <button
                type="button"
                class="stop-btn"
                disabled={viewOnly}
                aria-label="Stop response"
                title="Stop response (Esc / Ctrl+C)"
                onclick={() => void handleCancelTurn()}
              >
                <svg width="12" height="12" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                  <rect x="5" y="5" width="14" height="14" rx="2"></rect>
                </svg>
              </button>
            {:else}
              <button
                type="submit"
                class="send-btn"
                class:shell-send={shellMode}
                aria-label={shellMode
                  ? 'Run shell command'
                  : isBusyForQueue
                    ? defaultBusyDelivery === 'hard'
                      ? 'Steer turn'
                      : 'Queue prompt'
                    : 'Send prompt'}
                title={shellMode
                  ? `Run in ${effectiveCwd || 'project directory'} (Enter)`
                  : isBusyForQueue
                    ? defaultBusyDelivery === 'hard'
                      ? 'Steer turn (Enter)'
                      : 'Queue prompt (Enter)'
                    : 'Send prompt (Enter)'}
                disabled={viewOnly || (shellMode
                  ? !promptText.trim()
                  : !promptText.trim() && selectedSkills.length === 0)}
              >
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <line x1="12" y1="19" x2="12" y2="5"></line>
                  <polyline points="5 12 12 5 19 12"></polyline>
                </svg>
              </button>
            {/if}
          </div>
        </div>
        {/if}
      </form>
    </div>
  </div>
</section>

<style>
  .canvas {
    position: relative;
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
    background: var(--bg);
    color: var(--fg);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
  }

  /* ── Quiet slim header ──────────────────────────────────────────────── */
  .canvas-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    min-height: 40px;
    padding: 6px 14px;
    background: var(--bg);
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
    min-width: 0;
  }

  .canvas-head.host-head,
  .host-notice {
    display: flex;
    align-items: center;
    justify-content: flex-start;
    flex-wrap: wrap;
    gap: 5px;
    font-size: 12px;
  }

  .host-head .pill {
    max-width: min(22ch, 100%);
  }

  .host-head .owned {
    color: var(--ok);
  }

  .host-head .sleeping,
  .host-notice {
    color: var(--warn);
  }

  .host-notice {
    padding-block: 4px;
    overflow-wrap: anywhere;
  }

  .host-hint {
    color: var(--fg-muted);
    font-size: 11.5px;
  }

  .head-left,
  .head-actions {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .head-left {
    flex: 1;
    overflow: hidden;
  }

  .head-actions {
    flex-shrink: 0;
  }

  .head-title {
    color: var(--fg);
    font-size: 13px;
    font-weight: 500;
    letter-spacing: -0.01em;
    flex: 0 1 auto;
    min-width: 60px;
  }

  .pill {
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 500;
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    border-radius: var(--radius-pill, 999px);
    padding: 2px 8px;
    line-height: 1.4;
    flex-shrink: 0;
  }

  .branch-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    max-width: 140px;
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-dim);
    flex: 0 2 auto;
    min-width: 0;
  }

  .inline-icon {
    flex-shrink: 0;
    opacity: 0.75;
  }

  .env-pill {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    max-width: 190px;
    font-size: 11px;
    font-weight: 500;
    padding: 2px 9px;
    border: 1px solid transparent;
    border-radius: var(--radius-pill, 999px);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    color: var(--accent);
    cursor: pointer;
    flex-shrink: 0;
    line-height: 1.4;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .env-pill:hover {
    background: color-mix(in srgb, var(--accent) 18%, transparent);
    border-color: transparent;
  }

  .env-pill.tone-ok {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .env-pill.tone-ok:hover {
    background: color-mix(in srgb, var(--ok) 18%, transparent);
  }

  .env-pill.tone-warn {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .env-pill.tone-warn:hover {
    background: color-mix(in srgb, var(--warn) 18%, transparent);
  }

  .env-pill.tone-err {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .env-pill.tone-err:hover {
    background: color-mix(in srgb, var(--err) 18%, transparent);
  }

  .env-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
    background: var(--fg-dim);
  }

  .env-dot.tone-ok {
    background: var(--ok);
  }

  .env-dot.tone-warn {
    background: var(--warn);
  }

  .env-dot.tone-err {
    background: var(--err);
  }

  .sbx-pill {
    display: inline-flex;
    align-items: center;
    max-width: 150px;
    font-size: 11px;
    font-weight: 500;
    padding: 2px 9px;
    border: 1px solid transparent;
    border-radius: var(--radius-pill, 999px);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    color: var(--ok);
    cursor: pointer;
    flex-shrink: 0;
    line-height: 1.4;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .sbx-pill:hover {
    background: color-mix(in srgb, var(--ok) 18%, transparent);
    border-color: transparent;
  }

  .sbx-pill.strict {
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
    color: var(--warn);
  }

  .sbx-pill.strict:hover {
    background: color-mix(in srgb, var(--warn) 18%, transparent);
  }

  .quota-pill {
    display: inline-flex;
    align-items: center;
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 500;
    padding: 2px 8px;
    border: 1px solid transparent;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .quota-pill.warn {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .quota-pill.warn:hover {
    background: color-mix(in srgb, var(--warn) 20%, transparent);
  }

  .quota-pill.err {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .quota-pill.err:hover {
    background: color-mix(in srgb, var(--err) 20%, transparent);
  }

  .state-pill {
    font-size: 11px;
    font-weight: 500;
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .state-text-idle {
    color: var(--fg-dim);
  }

  .state-text-running,
  .state-text-starting {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .state-text-waiting-permission,
  .state-text-recovering {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .state-text-error {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .state-text-stopped {
    color: var(--fg-dim);
  }

  .dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    flex-shrink: 0;
    background: var(--fg-dim);
  }

  .dot.state-idle {
    background: var(--ok);
  }

  .dot.state-running,
  .dot.state-starting {
    background: var(--accent);
  }

  .dot.state-running {
    animation: status-pulse 1.8s ease-in-out infinite;
  }

  .dot.state-waiting-permission,
  .dot.state-recovering {
    background: var(--warn);
  }

  .dot.state-recovering {
    animation: status-pulse 1.4s ease-in-out infinite;
  }

  .dot.state-error {
    background: var(--err);
  }

  @keyframes status-pulse {
    0%,
    100% {
      opacity: 1;
    }
    50% {
      opacity: 0.35;
    }
  }

  .head-icon-btn,
  .ghost-icon-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    padding: 0;
    border: 1px solid transparent;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    color: var(--fg-dim);
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .head-icon-btn:hover:not(:disabled),
  .ghost-icon-btn:hover:not(:disabled) {
    background: var(--bg-hover);
    border-color: transparent;
    color: var(--fg);
  }

  .head-icon-btn.active {
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    color: var(--fg);
  }

  .pill-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 5px;
    padding: 3px 10px;
    font-size: 11.5px;
    font-weight: 500;
    border-radius: var(--radius-pill, 999px);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-surface, var(--bg-elevated));
    color: var(--fg-muted);
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      border-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .pill-btn:hover:not(:disabled) {
    background: var(--bg-hover);
    border-color: var(--border);
    color: var(--fg);
  }

  .pill-btn.ok {
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    border-color: transparent;
    color: var(--ok);
  }

  .pill-btn.ok:hover:not(:disabled) {
    background: color-mix(in srgb, var(--ok) 20%, transparent);
    border-color: transparent;
  }

  .pill-btn.danger {
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
    border-color: transparent;
    color: var(--err);
  }

  .pill-btn.danger:hover:not(:disabled) {
    background: color-mix(in srgb, var(--err) 20%, transparent);
    border-color: transparent;
  }

  .swarm-head-btn {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 3px 10px;
    font-size: 11.5px;
    font-weight: 500;
    border-radius: var(--radius-pill, 999px);
    border: 1px solid transparent;
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    color: var(--fg-muted);
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .swarm-head-btn:hover {
    background: var(--bg-hover);
    border-color: transparent;
    color: var(--fg);
  }

  .swarm-head-btn.has-active {
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    color: var(--accent);
  }

  .swarm-head-btn.has-active:hover {
    background: color-mix(in srgb, var(--accent) 18%, transparent);
  }

  .swarm-badge {
    font-family: var(--font-mono);
    font-size: 10px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
    border-radius: var(--radius-pill, 999px);
    padding: 0 5px;
    line-height: 1.4;
  }

  .swarm-badge.muted {
    color: var(--fg-muted);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
  }

  /* ── Floating non-shifting notice pill, search & status banners ─────── */
  .notice-bar {
    position: absolute;
    top: 44px;
    left: 14px;
    z-index: 30;
    width: fit-content;
    max-width: calc(100% - 28px);
    padding: 8px 10px 8px 14px;
    border: 1px solid var(--border);
    border-radius: var(--radius-lg, 12px);
    background: var(--bg-surface, var(--bg-elevated));
    box-shadow: var(--shadow-md, 0 8px 24px rgba(0, 0, 0, 0.32));
  }

  .notice-bar.minimal {
    top: 8px;
  }

  .notice-inner {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 10px;
    max-height: 220px;
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  .notice-text {
    margin: 0;
    white-space: pre-wrap;
    word-break: break-word;
    font-family: var(--font-mono);
    font-size: 11.5px;
    line-height: 1.55;
    color: var(--fg);
  }

  .search-bar {
    padding: 6px 14px;
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
  }

  .search-inner {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .search-icon {
    color: var(--fg-dim);
    flex-shrink: 0;
  }

  .search-input {
    flex: 1;
    min-width: 0;
    padding: 4px 10px;
    font-size: 12.5px;
    border-radius: var(--radius-sm, 6px);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg-surface, var(--bg-elevated));
    color: var(--fg);
    transition: border-color var(--dur-fast, 120ms) var(--ease-out, ease),
      box-shadow var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .search-input:focus-visible {
    outline: none;
    border-color: var(--border-strong);
    box-shadow: none;
  }

  .search-count {
    font-family: var(--font-mono);
    font-size: 11px;
    font-variant-numeric: tabular-nums;
    color: var(--fg-muted);
    min-width: 60px;
    text-align: right;
    flex-shrink: 0;
  }

  .search-actions {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    flex-shrink: 0;
  }

  .banner {
    padding: 7px 14px;
    font-size: 12.5px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    flex-shrink: 0;
  }

  .banner-inner {
    width: 100%;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .banner-msg {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    flex: 1;
  }

  .banner.error {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .banner.recovering {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .banner-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  /* ── Phone-conversation message board stream (75% max bubble width) ─── */
  .stream-wrap {
    position: relative;
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
  }

  .stream {
    flex: 1;
    min-height: 0;
    min-width: 0;
    overflow-x: hidden;
    overflow-y: auto;
    overscroll-behavior: contain;
    overflow-anchor: none;
    padding: 10px 14px 14px;
    display: flex;
    flex-direction: column;
    gap: 0;
  }

  .virtual-list {
    width: 100%;
    min-width: 0;
    display: flex;
    flex-direction: column;
    flex-shrink: 0;
  }

  /* Even the global reduced-motion duration keeps old geometry for a frame. */
  .virtual-row,
  .virtual-spacer {
    transition-property: none;
  }

  .virtual-spacer {
    flex-shrink: 0;
    pointer-events: none;
  }

  .virtual-row {
    box-sizing: border-box;
    width: 100%;
    min-width: 0;
    max-width: 100%;
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    padding: 4px 0;
    flex-shrink: 0;
  }

  .virtual-row.is-collapsible {
    padding: 2px 0;
  }

  .virtual-row.is-collapsible > :global(.block) {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
  }

  .virtual-row.is-user {
    align-items: flex-end;
    padding: 4px 0;
  }

  .virtual-row.is-outgoing {
    align-items: flex-end;
  }

  .virtual-row.is-message-bubble {
    width: 100%;
    align-items: stretch;
    padding: 4px 0;
  }

  .history-load-bar {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 4px 0 6px;
  }

  .history-load-btn {
    padding: 4px 10px;
    font-size: 11.5px;
    font-weight: 500;
    border-radius: var(--radius-sm, 6px);
    border: 1px solid var(--border);
    background: var(--bg-elevated);
    color: var(--fg);
    cursor: pointer;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      border-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .history-load-btn:hover:not(:disabled) {
    background: var(--bg-hover);
    border-color: var(--border-strong);
  }

  .history-load-btn.subtle {
    background: transparent;
    border-color: transparent;
    color: var(--fg-muted);
  }

  .history-load-btn.subtle:hover:not(:disabled) {
    color: var(--fg);
    background: var(--bg-hover);
  }

  .history-load-btn:disabled {
    opacity: 0.6;
    cursor: default;
  }

  .stream-cap-notice {
    width: 100%;
    padding: 4px 0;
    border-radius: 0;
    background: transparent;
    color: var(--warn);
    font-size: 11.5px;
  }

  .empty {
    width: 100%;
    margin: 0;
    padding: 20px 2px;
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    justify-content: flex-start;
    text-align: left;
    gap: 6px;
  }

  .empty-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--fg-dim);
    margin-bottom: 2px;
  }

  .empty-dot.state-idle {
    background: var(--ok);
  }

  .empty-dot.state-running,
  .empty-dot.state-starting {
    background: var(--accent);
  }

  .empty-dot.state-waiting-permission,
  .empty-dot.state-recovering {
    background: var(--warn);
  }

  .empty-dot.state-error {
    background: var(--err);
  }

  .empty-title {
    font-size: 15px;
    font-weight: 500;
    letter-spacing: -0.01em;
    color: var(--fg);
    text-wrap: balance;
  }

  .empty-sub {
    font-size: 12.5px;
    color: var(--fg-muted);
    text-wrap: pretty;
  }

  .empty-sub code {
    font-family: var(--font-mono);
    font-size: 0.92em;
    color: var(--fg);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    padding: 1px 6px;
    border-radius: var(--radius-xs, 4px);
  }

  /* Outgoing user / operator bubble */
  .user-bubble {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
    overflow-wrap: anywhere;
    background: color-mix(in srgb, var(--accent) 12%, var(--bg-surface));
    border: 1px solid color-mix(in srgb, var(--accent) 26%, var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent)));
    border-radius: 12px 12px 3px 12px;
    padding: 8px 12px;
  }

  .user-bubble.is-steer {
    border-color: color-mix(in srgb, var(--accent) 44%, var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent)));
  }

  .user-row {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    min-width: 0;
    max-width: 100%;
  }

  .user-prompt-mark {
    font-family: var(--font-mono);
    font-size: calc(var(--tui-font-size, 13px) * 1.1);
    font-weight: 600;
    line-height: 1.5;
    color: var(--accent);
    opacity: 0.85;
    flex-shrink: 0;
    user-select: none;
  }

  .timestamp {
    font-size: 10.5px;
    line-height: 1;
    color: var(--fg-dim);
    white-space: nowrap;
    flex-shrink: 0;
  }

  .user-timestamp {
    margin-left: auto;
    align-self: flex-start;
    padding-left: 6px;
    padding-top: 3px;
  }

  .user-content {
    flex: 1 1 auto;
    min-width: 0;
    max-width: 100%;
  }

  .user-text {
    color: var(--fg);
    font-weight: 500;
    line-height: 1.55;
    min-width: 0;
    max-width: 100%;
    overflow-wrap: anywhere;
  }

  .steer-receipt {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    margin-top: 4px;
    font-family: var(--font-mono);
    font-size: 11px;
    line-height: 1.2;
    color: var(--fg-dim);
    user-select: none;
  }

  .steer-receipt-icon {
    color: var(--ok);
    flex-shrink: 0;
  }

  .steer-receipt-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: var(--accent);
    flex-shrink: 0;
    animation: status-pulse 1.4s ease-in-out infinite;
  }

  .steer-receipt-delay {
    opacity: 0.8;
  }

  /* Incoming assistant / agent bubble */
  .assistant-block {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
    overflow-wrap: anywhere;
    background: var(--bg-elevated);
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: 12px 12px 12px 3px;
    padding: 9px 13px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .assistant-head {
    display: flex;
    align-items: center;
    justify-content: flex-end;
    margin-bottom: -2px;
  }

  .assistant-block :global(.prose-block) {
    max-width: 100%;
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .assistant-block :global(.prose-table-wrap),
  .assistant-block :global(pre),
  .assistant-block :global(table) {
    max-width: 100%;
    min-width: 0;
    overflow-x: auto;
  }

  .text-body {
    margin: 0;
    max-width: 100%;
    min-width: 0;
    white-space: pre-wrap;
    word-break: break-word;
    overflow-wrap: anywhere;
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: calc(var(--tui-font-size, 13px) * 1.05);
    line-height: 1.62;
    color: var(--fg);
  }

  /* Code blocks */
  .code-block {
    max-width: 100%;
    min-width: 0;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-sm, 6px);
    background: var(--bg-code);
    overflow: hidden;
  }

  .code-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 4px 10px;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: transparent;
  }

  .code-lang {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-dim);
    letter-spacing: 0.02em;
  }

  .copy-btn {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: 11px;
    font-weight: 500;
    padding: 2px 8px;
    border-radius: var(--radius-sm, 6px);
    color: var(--fg-muted);
    background: transparent;
    border: 1px solid transparent;
    line-height: 1.4;
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .copy-btn:hover {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: transparent;
  }

  .copy-btn.copied {
    color: var(--ok);
    background: var(--ok-soft, color-mix(in srgb, var(--ok) 12%, transparent));
  }

  .code-pre {
    margin: 0;
    padding: 8px 10px;
    max-width: 100%;
    min-width: 0;
    overflow-x: auto;
    white-space: pre;
    font-family: var(--font-mono);
    font-size: calc(var(--tui-font-size, 13px) * 0.94);
    line-height: 1.52;
  }

  .code-pre code {
    font-family: inherit;
    font-size: inherit;
  }

  /* Plan block */
  .plan-block {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
    overflow-wrap: anywhere;
    border: none;
    border-left: 2px solid var(--border);
    border-radius: 0;
    padding: 2px 0 2px 10px;
    background: transparent;
    font-size: 12.5px;
  }

  .plan-head {
    color: var(--fg-dim);
    font-size: 10.5px;
    font-weight: 600;
    letter-spacing: 0.03em;
    text-transform: uppercase;
    margin-bottom: 4px;
  }

  .plan-list {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 3px;
  }

  .plan-item {
    display: flex;
    align-items: baseline;
    gap: 8px;
    line-height: 1.45;
  }

  .plan-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--fg-dim);
    flex-shrink: 0;
    transform: translateY(-1px);
  }

  .plan-item.status-completed .plan-dot {
    background: var(--ok);
  }

  .plan-item.status-in_progress .plan-dot {
    background: var(--accent);
  }

  .plan-status {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-dim);
    flex-shrink: 0;
  }

  .plan-item.status-completed .plan-status {
    color: var(--ok);
  }

  .plan-item.status-in_progress .plan-status {
    color: var(--accent);
  }

  .plan-content {
    color: var(--fg);
    min-width: 0;
  }

  /* System lines */
  .sys-line {
    width: fit-content;
    max-width: 75%;
    min-width: 0;
    overflow-wrap: anywhere;
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 2px 0;
    border-radius: 0;
    background: transparent;
    font-size: 12px;
    color: var(--fg-muted);
  }

  .sys-line.warn {
    color: var(--warn);
    background: transparent;
  }

  .sys-line.error {
    color: var(--err);
    background: transparent;
  }

  .sys-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: currentColor;
    opacity: 0.7;
    margin-top: 6px;
    flex-shrink: 0;
  }

  .sys-body {
    margin: 0;
    white-space: pre-wrap;
    word-break: break-word;
    line-height: 1.48;
    min-width: 0;
  }

  /* Jump to bottom floating pill */
  .jump-bottom {
    position: absolute;
    right: 16px;
    bottom: 14px;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    font-weight: 500;
    padding: 5px 12px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-surface, var(--bg-elevated));
    border: 1px solid var(--border);
    box-shadow: var(--shadow-md, 0 8px 24px rgba(0, 0, 0, 0.32));
    color: var(--fg);
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      border-color var(--dur-fast, 120ms) var(--ease-out, ease),
      transform var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .jump-bottom:hover {
    background: var(--bg-hover);
    border-color: var(--border-strong);
    transform: translateY(-1px);
  }

  /* ── Full-width composer dock ───────────────────────────────────────── */
  .composer-dock {
    padding: 4px 14px 10px;
    border-top: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    background: var(--bg);
    flex-shrink: 0;
  }

  .composer-dock-inner {
    position: relative;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  /* Floating non-shifting @file and / command popover */
  .slash-menu {
    position: absolute;
    left: 0;
    right: 0;
    bottom: calc(100% + 6px);
    z-index: 40;
    background: var(--bg-surface, var(--bg-elevated));
    border: 1px solid var(--border);
    border-radius: var(--radius-lg, 12px);
    box-shadow: var(--shadow-lg, 0 16px 40px rgba(0, 0, 0, 0.42));
    padding: 4px;
    max-height: 230px;
    overflow-y: auto;
    overscroll-behavior: contain;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }

  .slash-item {
    display: flex;
    align-items: center;
    gap: 8px;
    width: 100%;
    padding: 6px 10px;
    border: 1px solid transparent;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    text-align: left;
    font-size: 12.5px;
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .slash-item.active,
  .slash-item:hover {
    background: var(--bg-hover);
    border-color: transparent;
  }

  .slash-cmd {
    font-family: var(--font-mono);
    font-size: 12px;
    color: var(--accent);
    font-weight: 500;
    flex-shrink: 0;
  }

  .slash-kind {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-dim);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    border-radius: var(--radius-pill, 999px);
    padding: 1px 6px;
    flex-shrink: 0;
  }

  .slash-desc {
    color: var(--fg-muted);
    font-size: 12px;
    min-width: 0;
    flex: 1 1 auto;
  }

  .slash-desc.mono {
    font-family: var(--font-mono);
    font-size: 11px;
  }

  /* Queued prompts strip */
  .queue-tray {
    border: none;
    border-bottom: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: 0;
    background: transparent;
    padding: 5px 0 6px;
    display: flex;
    flex-direction: column;
    gap: 4px;
    font-size: 12px;
  }

  .queue-tray-head {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .queue-tag {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    color: var(--fg);
    font-size: 11.5px;
    font-weight: 600;
    flex-shrink: 0;
  }

  .queue-count {
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-variant-numeric: tabular-nums;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    border-radius: var(--radius-pill, 999px);
    padding: 0 6px;
  }

  .queue-status {
    font-size: 10.5px;
    font-weight: 500;
    padding: 1px 7px;
    border-radius: var(--radius-pill, 999px);
    flex-shrink: 0;
  }

  .queue-status.paused {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .queue-status.steer {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .queue-hint {
    color: var(--fg-dim);
    font-size: 11px;
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .queue-head-actions {
    margin-left: auto;
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }

  .queue-list {
    display: flex;
    flex-direction: column;
    gap: 2px;
    max-height: 136px;
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  .queue-row {
    display: flex;
    align-items: center;
    gap: 7px;
    padding: 3px 2px;
    background: transparent;
    border: none;
    border-radius: 0;
    min-width: 0;
  }

  .queue-row.mode-hard {
    border-left: 2px solid color-mix(in srgb, var(--warn) 55%, transparent);
    padding-left: 6px;
  }

  .queue-row.mode-interrupt {
    border-left: 2px solid color-mix(in srgb, var(--err) 55%, transparent);
    padding-left: 6px;
  }

  .queue-idx {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    color: var(--fg-dim);
    font-size: 10.5px;
    flex-shrink: 0;
  }

  .queue-mode-badge {
    font-family: var(--font-mono);
    font-size: 10px;
    padding: 1px 6px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    color: var(--fg-muted);
    flex-shrink: 0;
    text-transform: lowercase;
  }

  .queue-mode-badge.mode-hard {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .queue-mode-badge.mode-interrupt {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .queue-text {
    flex: 1 1 auto;
    min-width: 0;
    color: var(--fg);
  }

  .queue-files {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
    color: var(--fg-dim);
    font-size: 10.5px;
    flex-shrink: 0;
  }

  .queue-row-actions {
    display: inline-flex;
    align-items: center;
    gap: 3px;
    flex-shrink: 0;
  }

  .queue-btn {
    padding: 2px 7px;
    font-size: 10.5px;
    font-weight: 500;
    border-radius: var(--radius-sm, 6px);
    color: var(--fg-muted);
    background: transparent;
    border: 1px solid transparent;
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .queue-btn:hover:not(:disabled) {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: transparent;
  }

  .queue-btn.steer:hover:not(:disabled) {
    color: var(--warn);
    background: var(--warn-soft, color-mix(in srgb, var(--warn) 12%, transparent));
  }

  .queue-btn.interrupt:hover:not(:disabled) {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .queue-btn.queue-rm {
    padding: 2px 6px;
  }

  /* Voice live feedback strip (expands upwards above composer and auto-scrolls) */
  .voice-bar {
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: 6px;
    padding: 8px 12px;
    border: 1px solid var(--border-subtle, color-mix(in srgb, var(--border) 55%, transparent));
    border-radius: var(--radius-md, 8px);
    background: var(--bg-subtle, color-mix(in srgb, var(--bg-elevated) 55%, var(--bg)));
    font-size: 12px;
    color: var(--fg);
    min-width: 0;
  }

  .voice-bar.has-error {
    flex-direction: row;
    align-items: center;
    gap: 8px;
  }

  .voice-bar-head {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  .voice-bar.recording {
    border-bottom-color: color-mix(in srgb, var(--accent) 45%, transparent);
  }

  .voice-bar.has-error {
    border-bottom-color: color-mix(in srgb, var(--err) 45%, transparent);
  }

  .voice-rec-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--err);
    flex-shrink: 0;
    animation: status-pulse 1s ease-in-out infinite;
  }

  .voice-tag {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--accent);
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    flex-shrink: 0;
  }

  .voice-meter {
    width: 52px;
    height: 5px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    overflow: hidden;
    flex-shrink: 0;
  }

  .voice-meter-fill {
    display: block;
    height: 100%;
    border-radius: var(--radius-pill, 999px);
    background: var(--ok);
    transition: width 60ms linear;
  }

  .voice-preview {
    width: 100%;
    min-width: 0;
    max-height: 160px;
    overflow-y: auto;
    white-space: pre-wrap;
    word-break: break-word;
    line-height: 1.45;
    color: var(--fg);
    font-style: italic;
    padding-right: 4px;
  }

  .voice-preview-inline {
    flex: 1 1 auto;
    min-width: 0;
    color: var(--fg);
    font-style: italic;
  }

  .voice-hint {
    margin-left: auto;
    color: var(--fg-dim);
    font-size: 11px;
    flex-shrink: 0;
  }

  .voice-err-text {
    flex: 1 1 auto;
    min-width: 0;
    color: var(--err);
  }

  /* Flat cardless TUI composer — keeps red tint/border ONLY in shell (`!`) mode */
  .composer-card {
    display: flex;
    flex-direction: column;
    background: transparent;
    border: none;
    border-radius: 0;
    box-shadow: none;
    padding: 4px 0;
    transition:
      border-color var(--dur-fast, 120ms) var(--ease-out, ease),
      background-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .composer-card.shell-mode,
  .composer-card.shell-mode:focus-within {
    border: 1px solid color-mix(in srgb, var(--syn-del, var(--err)) 72%, var(--border));
    border-radius: var(--radius-sm, 6px);
    padding: 4px 8px;
    background: color-mix(in srgb, var(--syn-del, var(--err)) 11%, var(--bg-surface, var(--bg-elevated)));
  }

  .attached-files-bar {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 2px 0 4px;
    flex-wrap: wrap;
  }

  .file-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    max-width: 280px;
    padding: 2px 8px;
    border-radius: var(--radius-pill, 999px);
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg);
  }

  .file-chip-tag {
    color: var(--accent);
    font-weight: 600;
  }

  .file-chip-path {
    min-width: 0;
  }

  .file-chip-rm {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    padding: 0 2px;
    font-size: 13px;
    line-height: 1;
    cursor: pointer;
    border-radius: var(--radius-pill, 999px);
    transition: color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .file-chip-rm:hover {
    color: var(--err);
    background: transparent;
  }

  .composer-input-row {
    display: flex;
    flex-wrap: nowrap;
    align-items: flex-end;
    gap: 8px;
    padding: 2px 0;
  }

  .composer-input-main {
    flex: 1 1 0%;
    min-width: 0;
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    gap: 6px;
  }

  /* In-place command picker (/mode, /model, /effort) replacing the typing box */
  .cmd-picker {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 8px 10px 6px;
  }

  .cmd-picker-head {
    display: flex;
    align-items: center;
    gap: 8px;
    padding-bottom: 4px;
    border-bottom: 1px solid color-mix(in srgb, var(--border-subtle, var(--border)) 45%, transparent);
  }

  .cmd-picker-badge {
    font-family: var(--font-mono);
    font-size: 11.5px;
    font-weight: 600;
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    padding: 2px 7px;
    border-radius: var(--radius-sm, 6px);
    flex-shrink: 0;
  }

  .cmd-picker-filter {
    flex: 1 1 auto;
    min-width: 0;
    border: 0;
    background: transparent;
    color: var(--fg);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: 12.5px;
    line-height: 1.4;
    padding: 2px 0;
    outline: none;
  }

  .cmd-picker-filter::placeholder {
    color: var(--fg-dim);
  }

  .cmd-picker-filter:focus,
  .cmd-picker-filter:focus-visible {
    outline: none;
    border-color: transparent;
    background: transparent;
    box-shadow: none;
  }

  .cmd-picker-close {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 22px;
    height: 22px;
    border: 0;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    font-size: 15px;
    line-height: 1;
    cursor: pointer;
    flex-shrink: 0;
  }

  .cmd-picker-close:hover {
    background: var(--bg-hover);
    color: var(--fg);
  }

  .cmd-picker-list {
    display: flex;
    flex-direction: column;
    gap: 2px;
    max-height: 184px;
    overflow-y: auto;
    overscroll-behavior: contain;
  }

  .cmd-picker-empty {
    padding: 10px 8px;
    font-size: 12px;
    color: var(--fg-dim);
    text-align: center;
  }

  .cmd-picker-item {
    display: flex;
    align-items: center;
    gap: 8px;
    width: 100%;
    padding: 5px 8px;
    border: 1px solid transparent;
    border-radius: var(--radius-sm, 6px);
    background: transparent;
    color: var(--fg);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: 12.5px;
    text-align: left;
    cursor: pointer;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      border-color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .cmd-picker-item.highlighted {
    background: var(--bg-hover);
    border-color: var(--border-subtle, color-mix(in srgb, var(--border) 60%, transparent));
  }

  .cmd-picker-item.active .cmd-picker-label {
    color: var(--accent);
    font-weight: 600;
  }

  .cmd-picker-check {
    width: 14px;
    flex-shrink: 0;
    text-align: center;
    font-size: 11.5px;
    color: var(--accent);
    font-weight: 700;
  }

  .cmd-picker-label {
    flex: 0 1 auto;
    min-width: 0;
    font-weight: 500;
  }

  .cmd-picker-val {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-dim);
    flex-shrink: 0;
  }

  .cmd-picker-desc {
    margin-left: auto;
    font-size: 11.5px;
    color: var(--fg-muted);
    min-width: 0;
    max-width: 45%;
  }

  .shell-mode-bang {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    height: 28px;
    padding: 0;
    margin: 0;
    border: 0;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--syn-del, var(--err));
    font-family: var(--font-mono);
    font-size: calc(var(--tui-font-size, 13px) * 0.98);
    font-weight: 700;
    line-height: 22px;
    flex-shrink: 0;
    cursor: pointer;
    user-select: none;
  }

  .shell-mode-bang:hover {
    opacity: 0.78;
    background: transparent;
    border-color: transparent;
  }

  .composer-textarea.shell-input {
    font-family: var(--font-mono);
    font-size: calc(var(--tui-font-size, 13px) * 0.98);
  }

  /* Custom-shaped inline Agent-Caller boxed badge */
  .agent-caller-chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    height: 22px;
    margin-top: 3px;
    padding: 0 5px 0 7px;
    border-radius: 5px;
    border: 1px solid color-mix(in srgb, var(--accent) 45%, transparent);
    border-left: 2.5px solid var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
    color: var(--accent);
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: 12px;
    font-weight: 600;
    line-height: 1;
    letter-spacing: -0.01em;
    flex-shrink: 0;
    user-select: none;
  }

  .agent-caller-icon {
    flex-shrink: 0;
    color: var(--accent);
  }

  .agent-caller-name {
    color: var(--fg);
  }

  .agent-caller-rm {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 15px;
    height: 15px;
    padding: 0;
    border: 0;
    border-radius: var(--radius-xs, 4px);
    background: transparent;
    color: var(--fg-muted);
    font-size: 13px;
    line-height: 1;
    cursor: pointer;
    opacity: 0.65;
    touch-action: manipulation;
    transition: opacity var(--dur-fast, 120ms) var(--ease-out, ease),
      background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .agent-caller-chip:hover .agent-caller-rm,
  .agent-caller-rm:focus-visible {
    opacity: 1;
  }

  .agent-caller-rm:hover {
    background: color-mix(in srgb, var(--accent) 18%, transparent);
    color: var(--fg);
  }

  .composer-textarea {
    flex: 1 1 120px;
    min-width: 0;
    resize: none;
    min-height: 28px;
    overflow-y: hidden;
    border: 0;
    background: transparent;
    color: var(--fg);
    padding: 3px 0;
    margin: 0;
    font-family: var(--font-sans, -apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Inter', system-ui, sans-serif);
    font-size: calc(var(--tui-font-size, 13px) * 1.03);
    line-height: 22px;
    outline: none;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .composer-textarea:focus,
  .composer-textarea:focus-visible {
    outline: none;
    border-color: transparent;
    background: transparent;
    box-shadow: none;
  }

  .composer-textarea::-webkit-scrollbar {
    width: 4px;
  }

  .composer-textarea::-webkit-scrollbar-thumb {
    background: color-mix(in srgb, var(--fg-dim) 28%, transparent);
    border-radius: var(--radius-pill, 999px);
  }

  .composer-textarea::-webkit-scrollbar-thumb:hover {
    background: color-mix(in srgb, var(--fg-muted) 52%, transparent);
  }

  .composer-actions {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }

  .voice-mic-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 5px;
    min-width: 28px;
    height: 28px;
    padding: 0 7px;
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-weight: 600;
    border-radius: var(--radius-pill, 999px);
    color: var(--fg-muted);
    border: 1px solid transparent;
    background: transparent;
    flex-shrink: 0;
    user-select: none;
    cursor: pointer;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      color var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .voice-mic-btn:hover {
    color: var(--fg);
    background: var(--bg-hover);
    border-color: transparent;
  }

  .voice-mic-btn.recording {
    color: var(--err);
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
  }

  .voice-mic-btn.transcribing {
    color: var(--accent);
    background: var(--accent-soft, color-mix(in srgb, var(--accent) 12%, transparent));
  }

  .mic-rec-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--err);
    animation: status-pulse 1s ease-in-out infinite;
  }

  .send-btn,
  .stop-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 28px;
    height: 28px;
    padding: 0;
    border: 1px solid transparent;
    border-radius: var(--radius-pill, 999px);
    cursor: pointer;
    flex-shrink: 0;
    touch-action: manipulation;
    transition: background-color var(--dur-fast, 120ms) var(--ease-out, ease),
      opacity var(--dur-fast, 120ms) var(--ease-out, ease),
      transform var(--dur-fast, 120ms) var(--ease-out, ease);
  }

  .send-btn {
    background: var(--accent);
    color: var(--accent-fg, #fff);
  }

  .send-btn.shell-send:not(:disabled) {
    background: var(--syn-del, var(--err));
    color: var(--accent-fg, #fff);
  }

  .send-btn:hover:not(:disabled) {
    opacity: 0.9;
    border-color: transparent;
  }

  .send-btn:active:not(:disabled) {
    transform: scale(0.96);
  }

  .send-btn:disabled {
    background: var(--bg-active, color-mix(in srgb, var(--fg) 8%, transparent));
    color: var(--fg-dim);
    opacity: 0.6;
    cursor: default;
  }

  .stop-btn {
    background: var(--err-soft, color-mix(in srgb, var(--err) 12%, transparent));
    color: var(--err);
  }

  .stop-btn:hover {
    background: color-mix(in srgb, var(--err) 22%, transparent);
    border-color: transparent;
  }

  /* Quiet focus-visible styling inside chat canvas (no distracting glowing focus rings) */
  .env-pill:focus-visible,
  .sbx-pill:focus-visible,
  .head-icon-btn:focus-visible,
  .ghost-icon-btn:focus-visible,
  .pill-btn:focus-visible,
  .swarm-head-btn:focus-visible,
  .copy-btn:focus-visible,
  .jump-bottom:focus-visible,
  .slash-item:focus-visible,
  .queue-btn:focus-visible,
  .voice-mic-btn:focus-visible,
  .send-btn:focus-visible,
  .stop-btn:focus-visible,
  .agent-caller-rm:focus-visible,
  .shell-mode-bang:focus-visible,
  .file-chip-rm:focus-visible {
    outline: none;
    box-shadow: none;
  }

  .head-icon-btn:focus-visible,
  .ghost-icon-btn:focus-visible,
  .copy-btn:focus-visible,
  .queue-btn:focus-visible,
  .voice-mic-btn:focus-visible {
    color: var(--fg);
  }

  .truncate {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .muted {
    color: var(--fg-muted);
  }

  @media (prefers-reduced-motion: reduce) {
    .dot.state-running,
    .dot.state-recovering,
    .voice-rec-dot,
    .mic-rec-dot {
      animation: none;
    }

    .env-pill,
    .sbx-pill,
    .head-icon-btn,
    .ghost-icon-btn,
    .pill-btn,
    .swarm-head-btn,
    .search-input,
    .copy-btn,
    .jump-bottom,
    .slash-item,
    .queue-btn,
    .voice-meter-fill,
    .composer-card,
    .agent-caller-rm,
    .file-chip-rm,
    .voice-mic-btn,
    .send-btn,
    .stop-btn {
      transition: none;
    }
  }
</style>
