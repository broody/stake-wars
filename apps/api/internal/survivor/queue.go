package survivor

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// A submitted run waits in survivor_submissions until the background verifier
// replays it. The submitting request waits a short while for the result, so a
// short run is recorded in the same request. A long run is reported as still
// verifying, and the client asks again later.

const (
	// maxQueuedPerPlayer bounds one wallet's runs waiting for verification.
	maxQueuedPerPlayer = 3
	// maxQueued bounds the whole queue.
	maxQueued = 200
	// maxFailedPerPlayer bounds one wallet's invalid replays in a day. Each
	// one can cost minutes of CPU.
	maxFailedPerPlayer = 10
	// maxVerifyAttempts bounds retries after a timeout or crash.
	maxVerifyAttempts = 3
	retryDelay        = 30 * time.Second
	// Invalid replays are kept for diagnosis, within these limits.
	keepFailedFor = 7 * 24 * time.Hour
	maxFailedKept = 200
	// Unverified runs are kept longer, so they can be requeued.
	keepUnverifiedFor = 30 * 24 * time.Hour
	// walletKindTimeout bounds the onchain lookup for the leaderboard icon.
	walletKindTimeout = 10 * time.Second
)

// Status reports a submitted run.
type Status struct {
	// State is "recorded", "verifying", "failed" (the replay is invalid) or
	// "unverified" (the verifier could not finish checking it).
	State string `json:"status"`
	*Finished
	Error string `json:"error,omitempty"`
}

func ticketDigest(token string) ([]byte, error) {
	if len(token) != 64 && len(token) != 128 {
		return nil, ErrTicket
	}
	// Canonical lowercase encoding gives every ticket exactly one receipt key.
	if strings.ToLower(token) != token {
		return nil, ErrTicket
	}
	digest := sha256.Sum256([]byte(token))
	return digest[:], nil
}

// Submit queues a finished run for verification. It returns the recorded
// result when the ticket already has one, and ErrVerifying when the run is
// waiting for the verifier. The first replay sent for a ticket is the one
// verified, and only the wallet that sent it can see or claim the result.
func (s *Store) Submit(ctx context.Context, token, wallet string, replay []byte, walletID string) (Finished, error) {
	digest, err := ticketDigest(token)
	if err != nil {
		return Finished{}, err
	}
	a, err := s.admission(ctx, token, wallet, digest)
	if err != nil {
		return Finished{}, err
	}
	if a.score.Valid {
		return s.finished(ctx, s.DB, digest, wallet)
	}
	if status, owner, err := s.lookup(ctx, digest); !errors.Is(err, ErrTicket) {
		if err != nil {
			return Finished{}, err
		}
		if owner != wallet {
			return Finished{}, ErrTicket
		}
		return statusResult(status)
	}
	received := s.Now()
	ticks, err := replayTicks(replay, received.UnixMilli()-a.started)
	if err != nil {
		return Finished{}, err
	}
	// The arrival time decides prize eligibility, however long the queue is.
	if a.roundID != 0 && received.Unix() >= a.deadline {
		a.roundID = 0
	}
	var queued, failed, total int
	err = s.DB.QueryRowContext(ctx, `SELECT
        coalesce(sum(player=?2 AND status='queued'),0),
        coalesce(sum(player=?2 AND status='invalid' AND failed_ms>?3),0),
        coalesce(sum(status='queued'),0)
        FROM survivor_submissions WHERE network=?1`,
		s.Network, wallet, received.Add(-24*time.Hour).UnixMilli()).Scan(&queued, &failed, &total)
	if err != nil {
		return Finished{}, err
	}
	if queued >= maxQueuedPerPlayer || failed >= maxFailedPerPlayer {
		return Finished{}, ErrQueueFull
	}
	if total >= maxQueued {
		return Finished{}, ErrBusy
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO survivor_submissions
        (ticket_hash,network,player,wallet_id,round_id,seed,started_ms,received_ms,ticks,replay,status,next_attempt_ms)
        VALUES(?,?,?,?,nullif(?,0),?,?,?,?,?,'queued',?)
        ON CONFLICT(ticket_hash) DO NOTHING`,
		digest, s.Network, wallet, walletID, a.roundID, a.seed, a.started, received.UnixMilli(), ticks, replay, received.UnixMilli())
	if err != nil {
		return Finished{}, err
	}
	s.wakeVerifier()
	// Another request may have queued this ticket first.
	status, owner, err := s.lookup(ctx, digest)
	if err != nil {
		return Finished{}, err
	}
	if owner != wallet {
		return Finished{}, ErrTicket
	}
	return statusResult(status)
}

func statusResult(status Status) (Finished, error) {
	switch status.State {
	case "recorded":
		return *status.Finished, nil
	case "failed":
		return Finished{}, ErrReplay
	case "unverified":
		return Finished{}, ErrUnverified
	default:
		return Finished{}, ErrVerifying
	}
}

// Status reports a ticket's run without checking who submitted it. The
// ticket itself is the secret that identifies the run.
func (s *Store) Status(ctx context.Context, token string) (Status, error) {
	digest, err := ticketDigest(token)
	if err != nil {
		return Status{}, err
	}
	status, _, err := s.lookup(ctx, digest)
	return status, err
}

// Wait returns a submitted run's result once the verifier records it. It
// returns ErrVerifying if the run is still waiting after limit.
func (s *Store) Wait(ctx context.Context, token, wallet string, limit time.Duration) (Finished, error) {
	digest, err := ticketDigest(token)
	if err != nil {
		return Finished{}, err
	}
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	// The database is the source of truth. The change signal only shortens
	// the wait when the verifier shares this Store.
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	for {
		changed := s.changes()
		status, owner, err := s.lookup(ctx, digest)
		if err != nil {
			return Finished{}, err
		}
		if owner != wallet {
			return Finished{}, ErrTicket
		}
		if status.State != "verifying" {
			return statusResult(status)
		}
		select {
		case <-changed:
		case <-poll.C:
		case <-timeout.C:
			return Finished{}, ErrVerifying
		case <-ctx.Done():
			return Finished{}, ctx.Err()
		}
	}
}

// lookup finds a ticket's recorded run or queued submission, and its owner.
func (s *Store) lookup(ctx context.Context, digest []byte) (Status, string, error) {
	var f Finished
	var owner string
	err := s.DB.QueryRowContext(ctx, `SELECT id,player,destroyed,EXISTS(SELECT 1 FROM survivor_clips c WHERE c.run_id=survivor_runs.id)
        FROM survivor_runs WHERE ticket_hash=? AND network=? AND destroyed IS NOT NULL`,
		digest, s.Network).Scan(&f.Run, &owner, &f.Destroyed, &f.Clip)
	if err == nil {
		return Status{State: "recorded", Finished: &f}, owner, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Status{}, "", err
	}
	var state string
	var failure sql.NullString
	err = s.DB.QueryRowContext(ctx, `SELECT player,status,error FROM survivor_submissions WHERE ticket_hash=? AND network=?`,
		digest, s.Network).Scan(&owner, &state, &failure)
	if errors.Is(err, sql.ErrNoRows) {
		return Status{}, "", ErrTicket
	}
	if err != nil {
		return Status{}, "", err
	}
	switch state {
	case "invalid":
		return Status{State: "failed", Error: ErrReplay.Error()}, owner, nil
	case "unverified":
		return Status{State: "unverified", Error: ErrUnverified.Error()}, owner, nil
	}
	return Status{State: "verifying"}, owner, nil
}

type submission struct {
	digest            []byte
	player, walletID  string
	roundID           int64
	seed              uint32
	started, received int64
	replay            []byte
	attempts          int
}

// ProcessNext verifies the oldest queued run that is due. It reports whether
// it found one. A shutdown leaves the run queued without using an attempt.
func (s *Store) ProcessNext(ctx context.Context) (bool, error) {
	var job submission
	err := s.DB.QueryRowContext(ctx, `SELECT ticket_hash,player,wallet_id,coalesce(round_id,0),seed,started_ms,received_ms,replay,attempts
        FROM survivor_submissions WHERE network=? AND status='queued' AND next_attempt_ms<=?
        ORDER BY received_ms,rowid LIMIT 1`, s.Network, s.Now().UnixMilli()).Scan(
		&job.digest, &job.player, &job.walletID, &job.roundID, &job.seed, &job.started, &job.received, &job.replay, &job.attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	verified, err := s.Verify(ctx, job.seed, job.replay, job.received-job.started)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		err = s.failAttempt(ctx, job, err)
		s.changed()
		return true, err
	}
	kind := s.walletKind(ctx, job.player, job.walletID)
	if err = s.record(ctx, job, verified, kind); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// A run that cannot be saved uses an attempt, so it is not
		// verified again every few seconds.
		return true, errors.Join(err, s.failAttempt(ctx, job, err))
	}
	s.changed()
	return true, nil
}

// failAttempt marks an invalid replay at once. A timeout or crash is retried
// a few times first, then marked unverified. Only an invalid replay counts
// against the wallet.
func (s *Store) failAttempt(ctx context.Context, job submission, cause error) error {
	now := s.Now()
	attempts := job.attempts + 1
	if !errors.Is(cause, ErrReplay) && attempts < maxVerifyAttempts {
		slog.WarnContext(ctx, "Survivor verification will be retried", "attempt", attempts, "error", cause)
		_, err := s.DB.ExecContext(ctx, `UPDATE survivor_submissions SET attempts=?,next_attempt_ms=?,error=? WHERE ticket_hash=?`,
			attempts, now.Add(time.Duration(attempts)*retryDelay).UnixMilli(), cause.Error(), job.digest)
		return err
	}
	status := "invalid"
	if !errors.Is(cause, ErrReplay) {
		status = "unverified"
	}
	slog.WarnContext(ctx, "Survivor run failed verification", "player", job.player, "status", status, "attempts", attempts, "error", cause)
	_, err := s.DB.ExecContext(ctx, `UPDATE survivor_submissions SET status=?,attempts=?,failed_ms=?,error=? WHERE ticket_hash=?`,
		status, attempts, now.UnixMilli(), cause.Error(), job.digest)
	return err
}

// walletKind picks the leaderboard icon. Outis is recorded only when the
// chain confirms it. A failed lookup never fails the run.
func (s *Store) walletKind(ctx context.Context, player, reported string) string {
	if guest(player) {
		return ""
	}
	if s.IsOutis != nil {
		ctx, cancel := context.WithTimeout(ctx, walletKindTimeout)
		outis, err := s.IsOutis(ctx, player)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "Could not check whether a Survivor wallet is Outis", "player", player, "error", err)
		} else if outis {
			return "outis"
		}
	}
	if reportedWallets[reported] {
		return reported
	}
	return ""
}

func (s *Store) record(ctx context.Context, job submission, verified RunResult, kind string) error {
	upgrades, err := json.Marshal(verified.Upgrades)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO survivor_runs(ticket_hash,network,round_id,player,destroyed,duration_seconds,upgrades,outis,wallet_kind)
        VALUES(?,?,nullif(?,0),?,?,?,?,?,nullif(?,''))
        ON CONFLICT(ticket_hash) DO UPDATE SET round_id=excluded.round_id,destroyed=excluded.destroyed,
        duration_seconds=excluded.duration_seconds,upgrades=excluded.upgrades,outis=excluded.outis,wallet_kind=excluded.wallet_kind
        WHERE survivor_runs.player=excluded.player AND survivor_runs.network=excluded.network AND survivor_runs.destroyed IS NULL`,
		job.digest, s.Network, job.roundID, job.player, verified.Destroyed, verified.DurationSeconds, string(upgrades), kind == "outis", kind)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	// A run the ticket already recorded keeps its result.
	if n > 0 {
		if job.roundID != 0 {
			if _, err = tx.ExecContext(ctx, "UPDATE survivor_rounds SET submissions=submissions+1 WHERE id=?", job.roundID); err != nil {
				return err
			}
			if !guest(job.player) {
				if err = updateLeader(ctx, tx, job.digest); err != nil {
					return err
				}
			}
		}
		if len(verified.Clip) > maxClipBytes {
			verified.Clip = nil
		}
		if verified.Clip != nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO survivor_clips(run_id,clip)
                SELECT id,? FROM survivor_runs WHERE ticket_hash=?`, verified.Clip, job.digest)
			if err != nil {
				return err
			}
			if err = s.pruneClips(ctx, tx, job.player); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM survivor_submissions WHERE ticket_hash=?", job.digest); err != nil {
		return err
	}
	return tx.Commit()
}

// RunVerifier verifies queued runs one at a time until ctx ends.
func (s *Store) RunVerifier(ctx context.Context) error {
	for {
		processed, err := s.ProcessNext(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			slog.ErrorContext(ctx, "Survivor verification failed", "error", err)
		}
		if processed && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.wake:
		case <-time.After(5 * time.Second):
		}
	}
}

// pruneFailed keeps invalid replays for a week, and at most maxFailedKept.
// It keeps unverified runs for 30 days.
func (s *Store) pruneFailed(ctx context.Context) error {
	now := s.Now()
	_, err := s.DB.ExecContext(ctx, `DELETE FROM survivor_submissions WHERE network=?1 AND (
        (status='invalid' AND (failed_ms<?2 OR ticket_hash NOT IN (
            SELECT ticket_hash FROM survivor_submissions WHERE network=?1 AND status='invalid' ORDER BY failed_ms DESC LIMIT ?3)))
        OR (status='unverified' AND failed_ms<?4))`,
		s.Network, now.Add(-keepFailedFor).UnixMilli(), maxFailedKept, now.Add(-keepUnverifiedFor).UnixMilli())
	return err
}

func (s *Store) wakeVerifier() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// changes returns a channel that closes the next time a queued run changes.
func (s *Store) changes() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notify == nil {
		s.notify = make(chan struct{})
	}
	return s.notify
}

func (s *Store) changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notify != nil {
		close(s.notify)
	}
	s.notify = make(chan struct{})
}
