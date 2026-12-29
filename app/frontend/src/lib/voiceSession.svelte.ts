/**
 * Module-level persistent voice session manager for ApexCode.
 *
 * Lives outside any Svelte component lifecycle so active recordings and
 * transcriptions keep running continuously across tab switches, opening
 * Settings, splitting/switching panes, and tabbing out of ApexCode.
 *
 * Also maintains a persistent per-owner transcript buffer (in-memory +
 * localStorage `apexcode:voice-draft:<ownerId>`) so dictated text is never
 * lost if the originating component unmounts or if transcription fails
 * after capturing partial live preview text.
 */

import {
  createPTTController,
  shouldTriggerSpacePTT,
  type PTTController,
  type PTTStateSnapshot,
  type PTTTranscribeRequest,
  type PTTTranscribeResponse,
  type SpacePTTContext,
  type SpacePTTKeyEvent,
  type VoiceAudioCaptureLike,
} from './voice';

export const VOICE_DRAFT_STORAGE_PREFIX = 'apexcode:voice-draft:';

export interface VoiceTranscriptDeliveryMeta {
  /** True when the text was recovered from live preview after an unexpected stop or error. */
  recovered?: boolean;
}

export interface VoiceOwnerRegistration {
  getContext: () => SpacePTTContext;
  getHoldDelayMs?: () => number;
  isLivePreviewEnabled?: () => boolean;
  beforeStart?: () => Promise<void> | void;
  transcribe: (req: PTTTranscribeRequest) => Promise<PTTTranscribeResponse>;
  createCapture?: () => VoiceAudioCaptureLike;
  previewIntervalMs?: number;
  levelPollIntervalMs?: number;
  onFinalTranscript: (text: string, meta?: VoiceTranscriptDeliveryMeta) => void;
  onClearEmptySpace?: () => void;
  onClearTriggerSpace?: () => void;
}

export interface VoiceSessionState {
  snapshot: PTTStateSnapshot;
  activeOwnerId: string | null;
  manualToggled: boolean;
  voiceError: string | null;
  errorOwnerId: string | null;
  lastSavedPreview: string;
}

interface StoredVoiceDraft {
  pending: string;
  preview: string;
  recovered: boolean;
  updatedAt: number;
}

const IDLE_SNAPSHOT: PTTStateSnapshot = {
  state: 'idle',
  level: 0,
  durationMs: 0,
  previewText: '',
  error: null,
};

export const voiceSessionState = $state<VoiceSessionState>({
  snapshot: { ...IDLE_SNAPSHOT },
  activeOwnerId: null,
  manualToggled: false,
  voiceError: null,
  errorOwnerId: null,
  lastSavedPreview: '',
});

const owners = new Map<string, VoiceOwnerRegistration>();
const ownerDrafts = new Map<string, StoredVoiceDraft>();

let activeController: PTTController | null = null;
let activeRunId = 0;
let runOwnerId: string | null = null;
let runExplicitlyCancelled = false;
let runFinalDelivered = false;
let runErrorHandled = false;
let runLastPreview = '';

// Captured from the starting owner so background recording/transcribing continues
// seamlessly even after the originating component unmounts.
let runTranscribe: ((req: PTTTranscribeRequest) => Promise<PTTTranscribeResponse>) | null = null;
let runBeforeStart: (() => Promise<void> | void) | undefined;
let runIsLivePreviewEnabled: (() => boolean) | undefined;
let runGetHoldDelayMs: (() => number) | undefined;
let runGetContext: (() => SpacePTTContext) | null = null;

function storageKey(ownerId: string): string {
  return `${VOICE_DRAFT_STORAGE_PREFIX}${ownerId}`;
}

function appendTranscriptText(existing: string, addition: string): string {
  const cleanAdd = addition.trim();
  if (!cleanAdd) return existing;
  const cleanExisting = existing.trim();
  if (!cleanExisting) return cleanAdd;
  const sep = /\s$/.test(cleanExisting) ? '' : ' ';
  return `${cleanExisting}${sep}${cleanAdd}`;
}

function readDraft(ownerId: string): StoredVoiceDraft {
  const mem = ownerDrafts.get(ownerId);
  if (mem) {
    return { ...mem };
  }
  try {
    if (typeof localStorage !== 'undefined') {
      const raw = localStorage.getItem(storageKey(ownerId));
      if (raw) {
        try {
          const parsed = JSON.parse(raw) as Partial<StoredVoiceDraft>;
          if (parsed && typeof parsed === 'object') {
            const draft: StoredVoiceDraft = {
              pending: typeof parsed.pending === 'string' ? parsed.pending : '',
              preview: typeof parsed.preview === 'string' ? parsed.preview : '',
              recovered: Boolean(parsed.recovered),
              updatedAt: typeof parsed.updatedAt === 'number' ? parsed.updatedAt : Date.now(),
            };
            ownerDrafts.set(ownerId, draft);
            return { ...draft };
          }
        } catch {
          // Plain-text fallback
          const trimmed = raw.trim();
          if (trimmed) {
            const draft: StoredVoiceDraft = {
              pending: trimmed,
              preview: '',
              recovered: true,
              updatedAt: Date.now(),
            };
            ownerDrafts.set(ownerId, draft);
            return { ...draft };
          }
        }
      }
    }
  } catch {
    // Ignore storage access errors in restricted environments.
  }
  return { pending: '', preview: '', recovered: false, updatedAt: 0 };
}

function writeDraft(ownerId: string, draft: StoredVoiceDraft): void {
  const cleanPending = draft.pending.trim();
  const cleanPreview = draft.preview.trim();
  if (!cleanPending && !cleanPreview) {
    ownerDrafts.delete(ownerId);
    try {
      if (typeof localStorage !== 'undefined') {
        localStorage.removeItem(storageKey(ownerId));
      }
    } catch {
      // Ignore storage errors.
    }
    return;
  }
  const normalized: StoredVoiceDraft = {
    pending: cleanPending,
    preview: cleanPreview,
    recovered: draft.recovered,
    updatedAt: Date.now(),
  };
  ownerDrafts.set(ownerId, normalized);
  try {
    if (typeof localStorage !== 'undefined') {
      localStorage.setItem(storageKey(ownerId), JSON.stringify(normalized));
    }
  } catch {
    // Ignore storage quota/access errors.
  }
}

function persistLivePreview(ownerId: string, previewText: string): void {
  const clean = previewText.trim();
  if (!clean) return;
  runLastPreview = clean;
  voiceSessionState.lastSavedPreview = clean;
  const draft = readDraft(ownerId);
  if (draft.preview !== clean) {
    draft.preview = clean;
    writeDraft(ownerId, draft);
  }
}

function clearLivePreviewDraft(ownerId: string): void {
  const draft = readDraft(ownerId);
  if (draft.preview) {
    draft.preview = '';
    writeDraft(ownerId, draft);
  }
}

function deliverOrQueueTranscript(ownerId: string, text: string, recovered: boolean): void {
  const clean = text.trim();
  if (!clean) return;

  const draft = readDraft(ownerId);
  draft.preview = '';
  const combined = appendTranscriptText(draft.pending, clean);
  const owner = owners.get(ownerId);

  if (owner) {
    draft.pending = '';
    draft.recovered = false;
    writeDraft(ownerId, draft);
    owner.onFinalTranscript(combined, { recovered });
  } else {
    draft.pending = combined;
    draft.recovered = draft.recovered || recovered;
    writeDraft(ownerId, draft);
  }
}

function recoverPreviewIfNeeded(ownerId: string, preview: string): void {
  const clean = preview.trim();
  if (!clean) return;
  runLastPreview = '';
  voiceSessionState.lastSavedPreview = '';
  deliverOrQueueTranscript(ownerId, clean, true);
}

function createControllerForOwner(ownerId: string, owner: VoiceOwnerRegistration): PTTController {
  const myRunId = ++activeRunId;
  runOwnerId = ownerId;
  runExplicitlyCancelled = false;
  runFinalDelivered = false;
  runErrorHandled = false;
  runLastPreview = '';
  runTranscribe = owner.transcribe;
  runBeforeStart = owner.beforeStart;
  runIsLivePreviewEnabled = owner.isLivePreviewEnabled;
  runGetHoldDelayMs = owner.getHoldDelayMs;
  runGetContext = owner.getContext;
  voiceSessionState.lastSavedPreview = '';

  const ctrl = createPTTController({
    getHoldDelayMs: () => {
      const current = owners.get(ownerId);
      if (current?.getHoldDelayMs) return current.getHoldDelayMs();
      return runGetHoldDelayMs ? runGetHoldDelayMs() : 300;
    },
    isLivePreviewEnabled: () => {
      const current = owners.get(ownerId);
      if (current?.isLivePreviewEnabled) return current.isLivePreviewEnabled();
      return runIsLivePreviewEnabled ? runIsLivePreviewEnabled() : true;
    },
    previewIntervalMs: owner.previewIntervalMs,
    levelPollIntervalMs: owner.levelPollIntervalMs,
    createCapture: owner.createCapture,
    getContext: () => {
      const current = owners.get(ownerId);
      if (current) return current.getContext();
      return runGetContext ? runGetContext() : { voiceEnabled: true };
    },
    beforeStart: async () => {
      const current = owners.get(ownerId);
      const fn = current?.beforeStart ?? runBeforeStart;
      if (fn) {
        await fn();
      }
    },
    transcribe: async (req) => {
      const current = owners.get(ownerId);
      const fn = current?.transcribe ?? runTranscribe;
      if (!fn) {
        throw new Error('Voice transcription client unavailable');
      }
      return fn(req);
    },
    onPreviewText: (text) => {
      if (myRunId !== activeRunId) return;
      persistLivePreview(ownerId, text);
    },
    onStateChange: (snap) => {
      if (myRunId !== activeRunId) return;
      const prevState = voiceSessionState.snapshot.state;
      voiceSessionState.snapshot = snap;

      if (snap.state === 'recording') {
        if (voiceSessionState.errorOwnerId === ownerId) {
          voiceSessionState.voiceError = null;
          voiceSessionState.errorOwnerId = null;
        }
        if (snap.previewText.trim()) {
          persistLivePreview(ownerId, snap.previewText);
        }
      }

      if (snap.state === 'idle') {
        voiceSessionState.manualToggled = false;
        if (voiceSessionState.activeOwnerId === ownerId) {
          voiceSessionState.activeOwnerId = null;
        }
        if (prevState !== 'idle' && !runExplicitlyCancelled && !snap.error) {
          const savedPreview = runLastPreview;
          const capturedRunId = myRunId;
          queueMicrotask(() => {
            if (
              capturedRunId === activeRunId &&
              !runFinalDelivered &&
              !runErrorHandled &&
              !runExplicitlyCancelled &&
              savedPreview
            ) {
              recoverPreviewIfNeeded(ownerId, savedPreview);
            }
          });
        }
      }
    },
    onClearEmptySpace: () => {
      owners.get(ownerId)?.onClearEmptySpace?.();
    },
    onClearTriggerSpace: () => {
      owners.get(ownerId)?.onClearTriggerSpace?.();
    },
    onFinalTranscript: (text) => {
      if (myRunId !== activeRunId) return;
      runFinalDelivered = true;
      runLastPreview = '';
      voiceSessionState.lastSavedPreview = '';
      deliverOrQueueTranscript(ownerId, text, false);
    },
    onError: (msg) => {
      if (myRunId !== activeRunId) return;
      runErrorHandled = true;
      voiceSessionState.voiceError = msg;
      voiceSessionState.errorOwnerId = ownerId;
      if (!runExplicitlyCancelled && runLastPreview) {
        recoverPreviewIfNeeded(ownerId, runLastPreview);
      } else {
        clearLivePreviewDraft(ownerId);
      }
    },
  });

  activeController = ctrl;
  return ctrl;
}

/**
 * Attaches a mounted component (`ChatCanvas` or `LauncherPane`) as the active
 * listener for `ownerId`. Immediately flushes any pending/recovered transcript
 * queued while the component was unmounted.
 *
 * Returns a `detach()` cleanup function that ONLY detaches the listener — it
 * NEVER stops or cancels an active recording or transcription!
 */
export function attachVoiceOwner(
  ownerId: string,
  registration: VoiceOwnerRegistration,
): () => void {
  owners.set(ownerId, registration);

  // Flush any queued transcript (and orphaned recovery preview if no recording is active for this owner).
  const isCurrentlyActive =
    voiceSessionState.activeOwnerId === ownerId &&
    voiceSessionState.snapshot.state !== 'idle';
  const draft = readDraft(ownerId);

  if (draft.pending) {
    const toDeliver = draft.pending;
    const wasRecovered = draft.recovered;
    draft.pending = '';
    draft.recovered = false;
    if (!isCurrentlyActive) {
      draft.preview = '';
    }
    writeDraft(ownerId, draft);
    registration.onFinalTranscript(toDeliver, { recovered: wasRecovered });
  } else if (!isCurrentlyActive && draft.preview) {
    const recoveredPreview = draft.preview;
    draft.preview = '';
    draft.recovered = false;
    writeDraft(ownerId, draft);
    registration.onFinalTranscript(recoveredPreview, { recovered: true });
  }

  return () => {
    if (owners.get(ownerId) === registration) {
      owners.delete(ownerId);
    }
  };
}

/**
 * Starts click-to-toggle manual recording for `ownerId`.
 * Does nothing if another recording/transcription is already in progress.
 */
export async function startManualVoiceRecording(ownerId: string): Promise<void> {
  if (voiceSessionState.snapshot.state !== 'idle') {
    return;
  }
  const owner = owners.get(ownerId);
  if (!owner) {
    return;
  }
  const ctrl = createControllerForOwner(ownerId, owner);
  voiceSessionState.activeOwnerId = ownerId;
  voiceSessionState.manualToggled = true;
  voiceSessionState.voiceError = null;
  voiceSessionState.errorOwnerId = null;
  await ctrl.startManualRecording();
}

/**
 * Stops the active recording and finalizes transcription.
 * If `ownerId` is provided, only stops if that owner owns the active session.
 */
export async function stopVoiceRecording(ownerId?: string): Promise<void> {
  if (ownerId && voiceSessionState.activeOwnerId !== ownerId) {
    return;
  }
  if (!activeController || voiceSessionState.snapshot.state === 'idle') {
    return;
  }
  voiceSessionState.manualToggled = false;
  await activeController.stopAndTranscribe();
}

/**
 * Toggles click-to-record dictation for `ownerId`.
 */
export async function toggleManualVoiceRecording(ownerId: string): Promise<void> {
  if (
    voiceSessionState.snapshot.state === 'recording' &&
    voiceSessionState.activeOwnerId === ownerId
  ) {
    await stopVoiceRecording(ownerId);
    return;
  }
  if (voiceSessionState.snapshot.state === 'idle') {
    await startManualVoiceRecording(ownerId);
  }
}

/**
 * Explicitly cancels the active recording/transcription (Cancel button or Escape).
 * Discards the in-progress live preview because the user explicitly cancelled.
 */
export function cancelVoiceRecording(ownerId?: string): void {
  if (ownerId && voiceSessionState.activeOwnerId !== ownerId) {
    return;
  }
  if (!activeController) {
    return;
  }
  const targetOwner = voiceSessionState.activeOwnerId ?? runOwnerId;
  runExplicitlyCancelled = true;
  runLastPreview = '';
  voiceSessionState.lastSavedPreview = '';
  voiceSessionState.manualToggled = false;
  if (targetOwner) {
    clearLivePreviewDraft(targetOwner);
  }
  activeController.cancel();
  voiceSessionState.activeOwnerId = null;
}

/**
 * Explicitly stops any active voice session belonging to `ownerId` (e.g. when
 * the user closes a thread or window). Preserves any captured non-empty preview
 * into the owner's draft unless `discardPreview` is true.
 */
export function stopVoiceForOwner(
  ownerId: string,
  options: { discardPreview?: boolean } = {},
): void {
  if (voiceSessionState.activeOwnerId !== ownerId) {
    return;
  }
  const savedPreview = runLastPreview;
  if (!options.discardPreview && savedPreview) {
    runExplicitlyCancelled = true;
    runLastPreview = '';
    voiceSessionState.lastSavedPreview = '';
    voiceSessionState.manualToggled = false;
    activeController?.cancel();
    voiceSessionState.activeOwnerId = null;
    deliverOrQueueTranscript(ownerId, savedPreview, true);
    return;
  }
  cancelVoiceRecording(ownerId);
}

/**
 * Handles global keydown for `ownerId` (Ctrl+Space push-to-talk + Escape cancel).
 * Never interferes with an active recording owned by a different tab/thread.
 */
export function handleVoiceKeyDown(ownerId: string, event: SpacePTTKeyEvent): boolean {
  const activeState = voiceSessionState.snapshot.state;
  const activeOwner = voiceSessionState.activeOwnerId;

  if (event.key === 'Escape') {
    if (activeOwner === ownerId && activeState !== 'idle') {
      event.preventDefault?.();
      cancelVoiceRecording(ownerId);
      return true;
    }
    return false;
  }

  if (activeState !== 'idle') {
    if (activeOwner !== ownerId || !activeController) {
      return false;
    }
    return activeController.handleKeyDown(event);
  }

  const owner = owners.get(ownerId);
  if (!owner) {
    return false;
  }
  if (!shouldTriggerSpacePTT(event, owner.getContext())) {
    return false;
  }

  const ctrl = createControllerForOwner(ownerId, owner);
  voiceSessionState.activeOwnerId = ownerId;
  voiceSessionState.manualToggled = false;
  voiceSessionState.voiceError = null;
  voiceSessionState.errorOwnerId = null;
  return ctrl.handleKeyDown(event);
}

/**
 * Handles global keyup for `ownerId` (releases Ctrl+Space push-to-talk).
 */
export function handleVoiceKeyUp(ownerId: string, event: SpacePTTKeyEvent): boolean {
  if (voiceSessionState.activeOwnerId !== ownerId || !activeController) {
    return false;
  }
  return activeController.handleKeyUp(event);
}

/**
 * Handles window blur:
 * - Click-toggled (`manualToggled`) recordings KEEP RUNNING even when tabbing out of ApexCode.
 * - Keyboard hold-to-talk (`!manualToggled`) stops & transcribes on blur (since the window
 *   may miss keyup) so no dictated words are lost, or cancels if still in `holding`.
 */
export function handleVoiceWindowBlur(): void {
  if (voiceSessionState.manualToggled) {
    return;
  }
  const st = voiceSessionState.snapshot.state;
  if (st === 'recording') {
    void stopVoiceRecording();
  } else if (st === 'holding') {
    cancelVoiceRecording();
  }
}

export function dismissVoiceError(ownerId?: string): void {
  if (!ownerId || voiceSessionState.errorOwnerId === ownerId || voiceSessionState.errorOwnerId === null) {
    voiceSessionState.voiceError = null;
    voiceSessionState.errorOwnerId = null;
  }
}

/**
 * Returns any pending or recovery draft text currently saved for `ownerId`.
 */
export function getPendingVoiceDraft(ownerId: string): string {
  const draft = readDraft(ownerId);
  return draft.pending || draft.preview || '';
}

export function formatVoiceDuration(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  const min = Math.floor(totalSec / 60);
  const sec = totalSec % 60;
  return `${min}:${String(sec).padStart(2, '0')}`;
}

/**
 * Resets all module-level voice session state. Intended for unit tests only.
 */
export function resetVoiceSessionForTesting(): void {
  runExplicitlyCancelled = true;
  if (activeController) {
    activeController.destroy();
    activeController = null;
  }
  activeRunId++;
  runOwnerId = null;
  runFinalDelivered = false;
  runErrorHandled = false;
  runLastPreview = '';
  runTranscribe = null;
  runIsLivePreviewEnabled = undefined;
  runGetHoldDelayMs = undefined;
  runGetContext = null;
  owners.clear();
  for (const key of Array.from(ownerDrafts.keys())) {
    try {
      if (typeof localStorage !== 'undefined') {
        localStorage.removeItem(storageKey(key));
      }
    } catch {
      // ignore
    }
  }
  ownerDrafts.clear();
  voiceSessionState.snapshot = { ...IDLE_SNAPSHOT };
  voiceSessionState.activeOwnerId = null;
  voiceSessionState.manualToggled = false;
  voiceSessionState.voiceError = null;
  voiceSessionState.errorOwnerId = null;
  voiceSessionState.lastSavedPreview = '';
}
