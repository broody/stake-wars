import { Fragment, useEffect, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import {
  Badge,
  Button,
  ExternalLink,
  Callout,
  PageTitle,
  Panel,
  PanelSection,
  Eyebrow,
  SectionHeading,
  SegmentedControl,
  Stat,
  Table,
  TableHead,
  TableRow,
  TableCell,
  TableHeaderCell,
  buttonStyles,
} from '../../ui';
import { useWallet } from '../contexts/WalletContext';
import {
  hasPlayedSurvivor,
  retrySurvivorRuns,
  survivorGuestId,
} from '../survivors/guest';
import { SurvivorGuide } from '../components/ui/SurvivorGuide';
import { SurvivorFinalSkills } from '../components/ui/SurvivorFinalSkills';
import { SurvivorChase } from '../components/3d/SurvivorChase';
import { voyagerTransactionUrl } from '../utils/voyager';
import { WalletMark } from '../components/ui/WalletMark';
import { walletLabel } from '../utils/wallets';
import { api, type SurvivorBoard } from '../services/api';
import { config } from '../services/config';
import {
  survivorsSession,
  WATCH_PARAM,
  type ClipPlayerName,
} from '../survivors/session';
import {
  addressesMatch,
  formatCountdown,
  formatStrk,
  formatSurvivalTime,
  shortAddress,
} from '../utils/format';

export function Survivors() {
  const navigate = useNavigate();
  const { address } = useWallet();
  const [board, setBoard] = useState<
    (SurvivorBoard & { isCurrent: boolean }) | null
  >(null);
  const [error, setError] = useState('');
  const [startError, setStartError] = useState('');
  const [starting, setStarting] = useState(false);
  const [showGuide, setShowGuide] = useState(false);
  const [expandedEntry, setExpandedEntry] = useState<string | null>(null);
  // Unset until the player picks a period. It then defaults to all time once
  // prizes have ended, because new runs no longer join a round.
  const [scope, setScope] = useState<'round' | 'all' | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [now, setNow] = useState(Date.now);
  const [params, setParams] = useSearchParams();
  const viewedRound = params.get('round') || undefined;
  const [watching, setWatching] = useState<number | null>(null);
  const [watchError, setWatchError] = useState('');
  async function watch(run: number, player: ClipPlayerName) {
    if (watching !== null) return;
    setWatching(run);
    setWatchError('');
    try {
      await survivorsSession.loadClip(run, player);
      navigate(`/?survive=1&${WATCH_PARAM}=${run}`);
    } catch (reason) {
      setWatchError(
        reason instanceof Error
          ? reason.message
          : 'Could not load the death replay.'
      );
    } finally {
      setWatching(null);
    }
  }
  // A shared link names a run. Play its clip once, then drop it from the address.
  const linkedRun = Number(params.get(WATCH_PARAM));
  useEffect(() => {
    if (!Number.isSafeInteger(linkedRun) || linkedRun < 1) return;
    setParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete(WATCH_PARAM);
        return next;
      },
      { replace: true }
    );
    void watch(linkedRun, null);
    // Only a new link starts a replay.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [linkedRun]);
  useEffect(() => {
    if (!address) return;
    const flush = () => void retrySurvivorRuns(address);
    flush();
    window.addEventListener('online', flush);
    const timer = window.setInterval(flush, 15000);
    return () => {
      window.removeEventListener('online', flush);
      window.clearInterval(timer);
    };
  }, [address]);
  useEffect(() => {
    setBoard(null);
    setStartError('');
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    let archivedRound: string | undefined;
    async function read() {
      let pollDelay = 15000;
      try {
        // Once a round is historical, only its own scores and payout need polling.
        let next = await api.getSurvivorBoard(controller.signal, archivedRound);
        if (
          !controller.signal.aborted &&
          viewedRound &&
          !archivedRound &&
          viewedRound !== String(next.round?.id)
        ) {
          const latestId = next.round?.id;
          next = await api.getSurvivorBoard(controller.signal, viewedRound);
          if (latestId && next.round && next.round.id < latestId)
            archivedRound = viewedRound;
        }
        if (controller.signal.aborted) return;
        if (next.network !== config.starknetChainId)
          throw new Error('The leaderboard is on a different network.');
        const allTime =
          scope === 'all' ||
          (scope === null && Boolean(next.prizesEnded) && !viewedRound);
        if (allTime && next.round) {
          const all = await api.getSurvivorBoard(
            controller.signal,
            undefined,
            true
          );
          if (controller.signal.aborted) return;
          if (all.network !== next.network)
            throw new Error('The leaderboard is on a different network.');
          next = { ...next, entries: all.entries };
        }
        setBoard({ ...next, isCurrent: !archivedRound });
        setError('');
        if (next.round && !next.round.closed) {
          const untilClose = Date.parse(next.round.deadline) - Date.now();
          if (untilClose > 0) pollDelay = Math.min(pollDelay, untilClose);
        }
      } catch (reason) {
        if (controller.signal.aborted) return;
        setError(
          reason instanceof Error ? reason.message : 'Leaderboard unavailable.'
        );
      }
      if (!controller.signal.aborted) timer = setTimeout(read, pollDelay);
    }
    void read();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [refresh, viewedRound, scope]);

  const round = board?.round;
  const ended = Boolean(board?.prizesEnded && !viewedRound);
  const view = scope ?? (ended ? 'all' : 'round');
  const finalRound = Boolean(
    round &&
      board?.finalPrizeDeadline &&
      Date.parse(round.deadline) === Date.parse(board.finalPrizeDeadline)
  );
  const deadline = round && !round.closed ? Date.parse(round.deadline) : 0;
  useEffect(() => {
    if (!deadline) return;
    const tick = () => setNow(Date.now());
    tick();
    const timer = window.setInterval(tick, 1000);
    return () => window.clearInterval(timer);
  }, [deadline]);
  const remainingSeconds = Math.max(0, Math.ceil((deadline - now) / 1000));
  const open = remainingSeconds > 0;
  async function start() {
    if (!board || starting) return;
    setStarting(true);
    setStartError('');
    try {
      const ticket = await api.startSurvivorRun();
      survivorGuestId();
      survivorsSession.ticket = ticket;
      setShowGuide(false);
      navigate('/?survive=1');
    } catch (reason) {
      setStartError(
        reason instanceof Error ? reason.message : 'Could not start this run.'
      );
    } finally {
      setStarting(false);
    }
  }

  const prize = round?.prizeAmount
    ? formatStrk(BigInt(round.prizeAmount)) + ' STRK'
    : '';
  const winner = round?.closed ? round.winner : null;
  // Runs that arrived before the deadline can still change a closed round.
  const verifying = round?.closed ? (round.verifying ?? 0) : 0;
  const verifyingNote =
    verifying === 1
      ? 'One run that arrived before the deadline is still being verified. The winner is final once it is checked.'
      : `${verifying} runs that arrived before the deadline are still being verified. The winner is final once they are checked.`;
  const showPrizeColumn = view === 'round' && Boolean(winner && prize);
  const standings = board?.entries ?? [];
  // The winning wallet can rank below the public top 100 when guests fill it.
  const rows =
    view === 'round' &&
    winner?.wallet &&
    !standings.some(
      (entry) =>
        entry.wallet &&
        winner.wallet &&
        addressesMatch(entry.wallet, winner.wallet)
    )
      ? [...standings, winner]
      : standings;

  return (
    <div className="h-full overflow-y-auto bg-surface">
      <div className="mx-auto max-w-5xl px-4 pb-16 pt-16 sm:px-6">
        <header className="relative isolate flex flex-col md:min-h-96 md:justify-center">
          <SurvivorChase />
          <div className="relative py-6 md:w-1/2 md:py-10">
            {round && !error && (
              <Eyebrow tone="accent" className="uppercase">
                {ended ? (
                  'Daily prizes ended'
                ) : (
                  <>
                    {finalRound ? 'Final round' : 'Round'} {round.id} /{' '}
                    {round.closed ? 'Closed' : open ? 'Open' : 'Finalizing'}
                  </>
                )}
              </Eyebrow>
            )}
            <PageTitle className="mt-3">Core Survivors</PageTitle>
            <p className="mt-3 text-lead text-fg-secondary">
              Fight the Hollow Legion.
            </p>
            <Button
              variant="solid"
              tone="accent"
              size="xl"
              className="mt-6 text-title font-bold"
              disabled={!board || Boolean(error)}
              busy={starting}
              onClick={() => {
                if (hasPlayedSurvivor()) void start();
                else setShowGuide(true);
              }}
            >
              Play
            </Button>
          </div>
        </header>
        <section aria-label="Prize round" className="border-y border-line py-4">
          {error ? (
            <Callout
              className="mt-3"
              tone="warning"
              role="alert"
              action={
                <Button
                  variant="outline"
                  onClick={() => setRefresh((n) => n + 1)}
                >
                  Retry
                </Button>
              }
            >
              {error}
            </Callout>
          ) : !board ? (
            <p role="status" className="mt-3 text-body text-fg-muted">
              Loading standings…
            </p>
          ) : !round ? (
            <p className="mt-3 text-body text-fg-muted">No open prize round.</p>
          ) : ended ? (
            <PrizesEnded
              round={round}
              prize={prize}
              payoutsEnabled={board.payoutsEnabled}
              verifyingNote={verifying ? verifyingNote : ''}
            />
          ) : (
            <>
              <div className="flex items-center gap-3 whitespace-nowrap sm:gap-8">
                {prize && (
                  <Stat
                    label={finalRound ? 'FINAL PRIZE' : 'DAILY PRIZE'}
                    value={prize}
                    emphasis
                    className="p-0"
                  />
                )}
                {!round.closed && (
                  <Stat
                    label="ENDS IN"
                    value={
                      open ? (
                        <span role="timer" aria-label="Time remaining">
                          {formatCountdown(remainingSeconds)}
                        </span>
                      ) : (
                        'Finalizing…'
                      )
                    }
                    emphasis
                    className="border-l border-line py-0 pl-3 pr-0 sm:pl-8"
                  />
                )}
              </div>
              {prize && board.isCurrent ? (
                <div className="mt-4 border-t border-line pt-4">
                  <p
                    role="status"
                    className="min-w-0 self-center text-body text-fg-secondary"
                  >
                    {verifying ? (
                      verifyingNote
                    ) : verifying ? (
                      <p className="mt-3 text-body text-fg-secondary">
                        {verifyingNote}
                      </p>
                    ) : round.closed && !winner ? (
                      'No wallet submitted a score for this prize.'
                    ) : (
                      <PrizeEligibility final={finalRound} />
                    )}
                  </p>
                </div>
              ) : verifying ? (
                <p className="mt-3 text-body text-fg-secondary">
                  {verifyingNote}
                </p>
              ) : round.closed && !winner ? (
                <p className="mt-3 text-body text-fg-secondary">
                  {prize
                    ? 'No wallet submitted a score for this prize.'
                    : 'No runs finished this round.'}
                </p>
              ) : null}
            </>
          )}
          {startError && !showGuide && (
            <Callout className="mt-3" tone="warning" role="alert">
              {startError}
            </Callout>
          )}
        </section>
        <section className="mt-8" aria-label="Leaderboard">
          <SectionHeading title="Leaderboard">
            {round?.closed && view === 'round' && !error && (
              <p className="text-caption text-fg-muted">
                Closed{' '}
                <time dateTime={round.deadline}>
                  {new Date(round.deadline).toLocaleString(undefined, {
                    dateStyle: 'medium',
                    timeStyle: 'long',
                    timeZone: 'UTC',
                  })}
                </time>
              </p>
            )}
          </SectionHeading>
          {watchError && (
            <Callout className="mt-3" tone="warning" role="alert">
              {watchError}
            </Callout>
          )}
          {round && (
            <SegmentedControl
              label="Leaderboard period"
              className="mt-3 w-fit"
              value={view}
              onChange={setScope}
              options={[
                {
                  value: 'round',
                  label: ended ? 'Final round' : 'This round',
                },
                { value: 'all', label: 'All time' },
              ]}
            />
          )}
          {!round && board && (
            <p className="mt-2 text-caption text-fg-muted">All time</p>
          )}
          {board &&
            !error &&
            (rows.length ? (
              <div className="mt-3 overflow-x-auto">
                <Table aria-label="Players ranked by enemies destroyed">
                  <TableHead>
                    <TableRow>
                      <TableHeaderCell>Rank</TableHeaderCell>
                      <TableHeaderCell>Player</TableHeaderCell>
                      <TableHeaderCell numeric>Destroyed</TableHeaderCell>
                      <TableHeaderCell numeric>Duration</TableHeaderCell>
                      <TableHeaderCell className="text-right">
                        Death replay
                      </TableHeaderCell>
                      {showPrizeColumn && (
                        <TableHeaderCell className="text-right">
                          Prize
                        </TableHeaderCell>
                      )}
                    </TableRow>
                  </TableHead>
                  <tbody>
                    {rows.map((entry, i) => {
                      const isWinner =
                        view === 'round' &&
                        winner &&
                        entry.wallet &&
                        winner.wallet &&
                        addressesMatch(entry.wallet, winner.wallet);
                      const identity = entry.wallet ?? entry.guest;
                      const name =
                        entry.name ||
                        (entry.wallet
                          ? shortAddress(entry.wallet)
                          : 'Anonymous');
                      const id = `survivor-upgrades-${board.round?.id}-${identity}`;
                      const expanded = expandedEntry === id;
                      const toggleUpgrades = () =>
                        setExpandedEntry((current) =>
                          current === id ? null : id
                        );
                      return (
                        <Fragment key={identity}>
                          <TableRow
                            className="cursor-pointer hover:bg-surface-hover"
                            onClick={(event) => {
                              if (
                                !(event.target as Element).closest(
                                  'button, a, [role="menu"]'
                                )
                              )
                                toggleUpgrades();
                            }}
                          >
                            <TableCell>
                              {i < standings.length
                                ? i + 1
                                : standings.length === 100
                                  ? '100+'
                                  : '—'}
                            </TableCell>
                            <TableCell>
                              <Button
                                variant="link"
                                size="sm"
                                aria-label={`${expanded ? 'Hide' : 'Show'} final skills for ${name}`}
                                aria-expanded={expanded}
                                aria-controls={expanded ? id : undefined}
                                title={entry.wallet}
                                className="text-caption no-underline"
                                onClick={toggleUpgrades}
                              >
                                <span
                                  aria-hidden="true"
                                  className="text-fg-muted"
                                >
                                  {expanded ? '▾' : '▸'}
                                </span>
                                {name}
                              </Button>
                              <WalletMark kind={entry.walletKind} />
                              {isWinner && (
                                <Badge tone="accent" className="ml-2">
                                  Winner
                                </Badge>
                              )}
                            </TableCell>
                            <TableCell numeric>
                              {entry.destroyed.toLocaleString()}
                            </TableCell>
                            <TableCell numeric>
                              {entry.durationSeconds == null
                                ? 'Unrecorded'
                                : formatSurvivalTime(entry.durationSeconds)}
                            </TableCell>
                            <TableCell className="text-right">
                              {entry.clip && entry.run ? (
                                <Button
                                  tone="accent"
                                  size="sm"
                                  className="w-8 px-0"
                                  aria-label={`Watch ${name}’s death replay`}
                                  busy={watching === entry.run}
                                  onClick={() =>
                                    void watch(entry.run!, { name })
                                  }
                                >
                                  <PlayIcon />
                                </Button>
                              ) : (
                                <span
                                  className="text-fg-disabled"
                                  aria-label="No death replay"
                                >
                                  —
                                </span>
                              )}
                            </TableCell>
                            {showPrizeColumn && (
                              <TableCell className="text-right">
                                {isWinner && round && (
                                  <WinnerPrize
                                    key={round.id}
                                    round={round}
                                    prize={prize}
                                    payoutsEnabled={board.payoutsEnabled}
                                  />
                                )}
                              </TableCell>
                            )}
                          </TableRow>
                          {expanded && (
                            <TableRow id={id}>
                              <TableCell colSpan={showPrizeColumn ? 6 : 5}>
                                <SurvivorFinalSkills
                                  upgrades={entry.upgrades}
                                />
                                {entry.clip && entry.run && (
                                  <div className="mt-3">
                                    <Button
                                      variant="outline"
                                      size="sm"
                                      busy={watching === entry.run}
                                      onClick={() =>
                                        void watch(entry.run!, { name })
                                      }
                                    >
                                      WATCH DEATH REPLAY
                                    </Button>
                                  </div>
                                )}
                              </TableCell>
                            </TableRow>
                          )}
                        </Fragment>
                      );
                    })}
                  </tbody>
                </Table>
              </div>
            ) : (
              <p className="mt-3 text-body text-fg-muted">
                No scores recorded.
              </p>
            ))}
        </section>
        <nav aria-label="Prize rounds" className="mt-4 flex gap-4">
          {round?.previousId && (
            <Link
              className={buttonStyles({ variant: 'link' })}
              to={`/survivors?round=${round.previousId}`}
            >
              Previous round
            </Link>
          )}
          {viewedRound && (
            <Link className={buttonStyles({ variant: 'link' })} to="/survivors">
              Current round
            </Link>
          )}
        </nav>
      </div>
      {showGuide && (
        <SurvivorGuide
          starting={starting}
          error={startError}
          onClose={() => setShowGuide(false)}
          onStart={() => void start()}
        />
      )}
    </div>
  );
}

/** What the page shows in place of the prize round once prizes have ended. */
function PrizesEnded({
  round,
  prize,
  payoutsEnabled,
  verifyingNote,
}: {
  round: NonNullable<SurvivorBoard['round']>;
  prize: string;
  payoutsEnabled: boolean;
  verifyingNote: string;
}) {
  const winner = round.winner;
  return (
    <Panel tone="strong" aria-labelledby="survivor-prizes-ended">
      <PanelSection>
        <h2
          id="survivor-prizes-ended"
          className="text-heading font-bold text-fg"
        >
          The daily prizes are over
        </h2>
        <p className="mt-2 text-body text-fg-secondary">
          Round {round.id} was the last prize round. It closed on{' '}
          <time dateTime={round.deadline}>
            {new Date(round.deadline).toLocaleString(undefined, {
              dateStyle: 'medium',
              timeStyle: 'short',
              timeZone: 'UTC',
            })}{' '}
            UTC
          </time>
          . Thanks to everyone who played.
        </p>
        <p className="mt-2 text-body text-fg-secondary">
          You can keep playing. New scores go on the all-time leaderboard, and
          no more prizes are paid.
        </p>
      </PanelSection>
      <PanelSection>
        {verifyingNote ? (
          <p className="text-body text-fg-secondary">{verifyingNote}</p>
        ) : winner && prize ? (
          <div className="flex flex-wrap items-start gap-x-8 gap-y-3">
            <Stat
              label="FINAL WINNER"
              value={
                winner.name ||
                (winner.wallet ? shortAddress(winner.wallet) : 'Anonymous')
              }
              className="p-0"
            />
            <div className="text-body text-fg-secondary">
              <WinnerPrize
                round={round}
                prize={prize}
                payoutsEnabled={payoutsEnabled}
              />
            </div>
          </div>
        ) : (
          <p className="text-body text-fg-secondary">
            No wallet submitted a score for the final prize.
          </p>
        )}
      </PanelSection>
    </Panel>
  );
}

function PrizeEligibility({ final }: { final: boolean }) {
  const { isConnected, address, walletName, walletId } = useWallet();
  const prize = final ? 'the final daily prize' : 'the daily prize';
  if (!isConnected || !address)
    return (
      <>
        Play as a guest. Submit your score with any supported Starknet wallet to
        compete for {prize}.
      </>
    );
  return (
    <>
      <strong className="font-medium text-success">
        {walletLabel(walletId, walletName)} connected.
      </strong>{' '}
      Submit your score with this wallet to compete for {prize}.
    </>
  );
}

function WinnerPrize({
  round,
  prize,
  payoutsEnabled,
}: {
  round: NonNullable<SurvivorBoard['round']>;
  prize: string;
  payoutsEnabled: boolean;
}) {
  const status = round.paymentStatus ?? '';
  let message = `Sending ${prize}`;
  if (status === 'succeeded') message = `Paid ${prize}`;
  else if (['reverted', 'failed'].includes(status))
    message = 'Payment delayed. Retrying.';
  else if (!status && !payoutsEnabled) message = 'Payouts paused';
  return (
    <div role="status">
      {message}
      {round.transactionHash && (
        <div>
          <ExternalLink href={voyagerTransactionUrl(round.transactionHash)}>
            View transaction
          </ExternalLink>
        </div>
      )}
    </div>
  );
}

/** A play triangle for the leaderboard's replay buttons. */
function PlayIcon() {
  return (
    <svg
      viewBox="0 0 16 16"
      width={14}
      height={14}
      aria-hidden="true"
      fill="currentColor"
    >
      <path d="M4 2.5v11l9-5.5z" />
    </svg>
  );
}
