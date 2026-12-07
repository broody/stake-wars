import {
  api,
  ApiError,
  isSurvivorVerifying,
  SURVIVOR_UNVERIFIED,
  type SurvivorFinish,
  type SurvivorRunStatus,
} from '../services/api';
import { config } from '../services/config';

const guestKey = 'stakewars.survivor.guest';
const pendingPrefix = `stakewars.survivor.wallet-run.${config.starknetChainId}.`;
let memoryId: string | undefined;

export function hasPlayedSurvivor(): boolean {
  try {
    return Boolean(memoryId || localStorage.getItem(guestKey));
  } catch {
    return Boolean(memoryId);
  }
}

export function survivorGuestId(): string {
  try {
    const saved = localStorage.getItem(guestKey);
    if (
      saved &&
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(
        saved
      )
    )
      return saved;
    memoryId ??= crypto.randomUUID();
    localStorage.setItem(guestKey, memoryId);
  } catch {
    memoryId ??= crypto.randomUUID();
  }
  return memoryId;
}

/**
 * A finished run kept on this device until the API records it. The key and
 * shape match what earlier versions stored, so their runs are still sent.
 */
export interface PendingRun {
  token: string;
  replay: string;
  wallet: string;
  // The connector ID, such as "braavos", that picks the leaderboard icon.
  walletId?: string | null;
  /** The API queued this run, so only its status needs checking. */
  accepted?: boolean;
}

/** A recorded score, or `'verifying'` while the API checks a long run. */
export type SurvivorOutcome = SurvivorFinish | 'verifying';

const inFlight = new Map<string, Promise<SurvivorOutcome>>();
const unsaved = new Map<string, PendingRun>();

const pendingKey = (run: PendingRun) =>
  pendingPrefix + run.wallet + '.' + run.token;

function persist(run: PendingRun) {
  unsaved.set(pendingKey(run), run);
  try {
    localStorage.setItem(pendingKey(run), JSON.stringify(run));
  } catch {
    /* Still submit this session. */
  }
}

function forget(run: PendingRun) {
  unsaved.delete(pendingKey(run));
  try {
    localStorage.removeItem(pendingKey(run));
  } catch {
    /* Storage may be unavailable. */
  }
}

/**
 * Keep a finished run on this device before the wallet is asked to sign, so
 * a reload or a failed sign-in does not lose it.
 */
export function savePendingRun(
  token: string,
  bytes: Uint8Array,
  wallet: string,
  walletId?: string | null
): PendingRun {
  let binary = '';
  for (const byte of bytes) binary += String.fromCharCode(byte);
  const run: PendingRun = {
    token,
    replay: btoa(binary),
    wallet: wallet.toLowerCase(),
    walletId,
  };
  const saved = unsaved.get(pendingKey(run));
  if (saved) return saved;
  persist(run);
  return run;
}

/**
 * Send a saved run, or check on one the API has already queued. Sending
 * needs a wallet session. Checking does not.
 */
export function submitPendingRun(run: PendingRun): Promise<SurvivorOutcome> {
  const key = pendingKey(run);
  const running = inFlight.get(key);
  if (running) return running;
  const send = (run.accepted ? check(run) : upload(run)).finally(() =>
    inFlight.delete(key)
  );
  inFlight.set(key, send);
  return send;
}

async function upload(run: PendingRun): Promise<SurvivorOutcome> {
  try {
    const result = await api.finishSurvivorRun(
      run.token,
      run.replay,
      run.wallet,
      run.walletId
    );
    forget(run);
    return result;
  } catch (error) {
    if (isSurvivorVerifying(error)) {
      run.accepted = true;
      persist(run);
      return 'verifying';
    }
    // The API kept a run it could not check, so only its status is followed.
    if (error instanceof ApiError && error.title === SURVIVOR_UNVERIFIED) {
      run.accepted = true;
      persist(run);
    }
    if (error instanceof ApiError && [400, 403, 422].includes(error.status))
      forget(run);
    throw error;
  }
}

async function check(run: PendingRun): Promise<SurvivorOutcome> {
  let status: SurvivorRunStatus;
  try {
    status = await api.getSurvivorRunStatus(run.token);
  } catch (error) {
    // An API without the status route, or one that no longer has the run,
    // is sent the run again.
    if (!(error instanceof ApiError) || error.status !== 404) throw error;
    run.accepted = false;
    persist(run);
    if (!api.hasSurvivorSession(run.wallet)) throw error;
    return upload(run);
  }
  if (status.status === 'recorded') {
    forget(run);
    return {
      destroyed: status.destroyed ?? 0,
      run: status.run ?? 0,
      clip: Boolean(status.clip),
    };
  }
  if (status.status === 'unverified')
    throw new ApiError(
      status.error || 'Your run could not be checked yet.',
      409,
      SURVIVOR_UNVERIFIED
    );
  if (status.status === 'failed') {
    // The API keeps a failed replay for a week so the failure can be studied.
    forget(run);
    throw new ApiError(status.error || 'The run could not be verified.', 422);
  }
  return 'verifying';
}

export async function retrySurvivorRuns(wallet: string) {
  const prefix = pendingPrefix + wallet.toLowerCase() + '.';
  try {
    for (const key of Object.keys(localStorage)) {
      if (!key.startsWith(prefix) || unsaved.has(key)) continue;
      const value = localStorage.getItem(key);
      if (value) {
        const run: PendingRun = JSON.parse(value);
        if (run.wallet === wallet.toLowerCase() && key === prefix + run.token)
          unsaved.set(key, run);
      }
    }
  } catch {
    /* In-memory runs can still be retried. */
  }
  const signedIn = api.hasSurvivorSession(wallet);
  for (const run of [...unsaved.values()]) {
    if (run.wallet !== wallet.toLowerCase()) continue;
    if (!run.accepted && !signedIn) continue;
    try {
      await submitPendingRun(run);
    } catch {
      /* Retry when the connection or verifier recovers. */
    }
  }
}
