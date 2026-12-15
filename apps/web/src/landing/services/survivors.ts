import { useEffect, useState } from 'react';

const apiDomain = import.meta.env.VITE_API_DOMAIN || 'https://api.stakewars.gg';

/** When the Core Survivors daily prizes end, as the API reports it. */
export interface SurvivorPrizes {
  /** The deadline of the last prize round, when one is set. */
  finalDeadline: Date | null;
  /** The last prize round has closed and no round is open. */
  ended: boolean;
}

export async function getSurvivorPrizes(
  signal?: AbortSignal
): Promise<SurvivorPrizes> {
  const response = await fetch(
    `${apiDomain}/v1/survivors/leaderboard?scope=all`,
    { cache: 'no-store', signal }
  );
  if (!response.ok) {
    throw new Error(
      `Survivor leaderboard request failed with HTTP ${response.status}`
    );
  }
  const board = (await response.json()) as {
    finalPrizeDeadline?: string;
    prizesEnded?: boolean;
  };
  const final = board.finalPrizeDeadline
    ? new Date(board.finalPrizeDeadline)
    : null;
  return {
    finalDeadline: final && !Number.isNaN(final.getTime()) ? final : null,
    ended: Boolean(board.prizesEnded),
  };
}

/**
 * Reads the prize terms once. Until they load, or if the request fails, the
 * page keeps its usual daily prize copy.
 */
export function useSurvivorPrizes(): SurvivorPrizes | null {
  const [prizes, setPrizes] = useState<SurvivorPrizes | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    getSurvivorPrizes(controller.signal).then(setPrizes, () => {});
    return () => controller.abort();
  }, []);
  return prizes;
}

export function formatPrizeDeadline(deadline: Date): string {
  return deadline.toLocaleString(undefined, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
    timeZoneName: 'short',
  });
}
