package survivor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"stakewars.com/api/internal/database"
)

// testReplay is one movement tick, which passes the checks made before
// simulation even when no time has passed since the ticket.
var testReplay = []byte{127, 127}

// finishNow submits a run and verifies it at once, as the background
// verifier would.
func finishNow(t *testing.T, s *Store, token, player, walletID string) (Finished, error) {
	t.Helper()
	finished, err := s.Submit(t.Context(), token, player, testReplay, walletID)
	if !errors.Is(err, ErrVerifying) {
		return finished, err
	}
	if _, err := s.ProcessNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s.Wait(t.Context(), token, player, 0)
}

func queueStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	db, err := database.Open(t.Context(), filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := NewStore(db, "SN_SEPOLIA")
	now := time.Unix(1_000_000, 0)
	s.Now = func() time.Time { return now }
	return s, &now
}

func TestQueuedRunVerifiesOnceForTheWalletThatSentIt(t *testing.T) {
	ctx := t.Context()
	s, _ := queueStore(t)
	calls := 0
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
		calls++
		return RunResult{Destroyed: 42, DurationSeconds: 1, Upgrades: []Upgrade{}}, nil
	}
	ticket, err := s.Start(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = s.Submit(ctx, ticket.Token, "0x1", testReplay, ""); !errors.Is(err, ErrVerifying) {
			t.Fatal("expected a queued run", err)
		}
	}
	if _, err = s.Submit(ctx, ticket.Token, "0x2", testReplay, ""); !errors.Is(err, ErrTicket) {
		t.Fatal("another wallet claimed a queued ticket", err)
	}
	if _, err = s.Wait(ctx, ticket.Token, "0x2", 0); !errors.Is(err, ErrTicket) {
		t.Fatal("another wallet read a queued ticket", err)
	}
	if status, err := s.Status(ctx, ticket.Token); err != nil || status.State != "verifying" {
		t.Fatal(status, err)
	}
	if _, err = s.Wait(ctx, ticket.Token, "0x1", 0); !errors.Is(err, ErrVerifying) {
		t.Fatal(err)
	}
	if done, err := s.ProcessNext(ctx); !done || err != nil {
		t.Fatal(done, err)
	}
	if done, err := s.ProcessNext(ctx); done || err != nil {
		t.Fatal("verified an empty queue", done, err)
	}
	finished, err := s.Submit(ctx, ticket.Token, "0x1", []byte{1, 1, 1, 1}, "")
	if err != nil || finished.Destroyed != 42 || calls != 1 {
		t.Fatalf("resubmission %+v %v after %d verifications", finished, err, calls)
	}
	if status, err := s.Status(ctx, ticket.Token); err != nil || status.State != "recorded" || status.Destroyed != 42 {
		t.Fatal(status, err)
	}
	if _, err = s.Submit(ctx, ticket.Token, "0x2", testReplay, ""); !errors.Is(err, ErrTicket) {
		t.Fatal("another wallet claimed a recorded ticket", err)
	}
	unknown := ticket.Token[:127] + "0"
	if unknown == ticket.Token {
		unknown = ticket.Token[:127] + "1"
	}
	if _, err = s.Status(ctx, unknown); !errors.Is(err, ErrTicket) {
		t.Fatal("an unknown ticket has a status", err)
	}
}

func TestReplayFasterThanRealTimeIsRefusedBeforeQueueing(t *testing.T) {
	ctx := t.Context()
	s, _ := queueStore(t)
	ticket, err := s.Start(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 100 ticks is more than three seconds of play, sent at once.
	if _, err = s.Submit(ctx, ticket.Token, "0x1", make([]byte, 200), ""); !errors.Is(err, ErrReplay) {
		t.Fatal(err)
	}
	if _, err = s.Status(ctx, ticket.Token); !errors.Is(err, ErrTicket) {
		t.Fatal("queued a refused replay", err)
	}
}

func TestRunThatArrivesBeforeTheDeadlineCanStillWin(t *testing.T) {
	ctx := t.Context()
	s, now := queueStore(t)
	destroyed := 10
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
		return RunResult{Destroyed: destroyed, DurationSeconds: 1, Upgrades: []Upgrade{}}, nil
	}
	deadline := now.Add(time.Hour)
	round, err := s.Open(ctx, deadline)
	if err != nil {
		t.Fatal(err)
	}
	ticket := func() Ticket {
		t.Helper()
		ticket, err := s.Start(ctx, round)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	if _, err = finishNow(t, s, ticket().Token, "0xa", ""); err != nil {
		t.Fatal(err)
	}
	*now = deadline.Add(-time.Second)
	onTime, late := ticket(), ticket()
	if _, err = s.Submit(ctx, onTime.Token, "0xb", testReplay, ""); !errors.Is(err, ErrVerifying) {
		t.Fatal(err)
	}
	*now = deadline
	if _, err = s.Submit(ctx, late.Token, "0xc", testReplay, ""); !errors.Is(err, ErrVerifying) {
		t.Fatal(err)
	}

	// Past the payout delay, the queued on-time run still holds the prize.
	*now = deadline.Add(PayoutDelay + time.Minute)
	board, err := s.Board(ctx, round)
	if err != nil || board.Round.Verifying != 1 || board.Round.Winner == nil || board.Round.Winner.Wallet != "0xa" {
		t.Fatalf("closed round while verifying %+v %v", board.Round, err)
	}
	sender := &recordingSender{}
	duty := PayoutDuty{Store: s, Sender: sender}
	if err = duty.Reconcile(ctx); err != nil || len(sender.paid) != 0 {
		t.Fatal("paid before an on-time run was verified", sender.paid, err)
	}

	destroyed = 50
	if _, err = s.ProcessNext(ctx); err != nil {
		t.Fatal(err)
	}
	destroyed = 90
	if _, err = s.ProcessNext(ctx); err != nil {
		t.Fatal(err)
	}
	board, err = s.Board(ctx, round)
	if err != nil || board.Round.Verifying != 0 || board.Round.Winner == nil || board.Round.Winner.Wallet != "0xb" || len(board.Entries) != 2 {
		t.Fatalf("closed round after verifying %+v %+v %v", board.Round, board.Entries, err)
	}
	all, err := s.AllTime(ctx)
	if err != nil || len(all.Entries) != 3 || all.Entries[0].Wallet != "0xc" {
		t.Fatalf("a late run belongs on the all-time board: %+v %v", all.Entries, err)
	}
	if err = duty.Reconcile(ctx); err != nil || len(sender.paid) != 1 || sender.paid[0].wallet != "0xb" {
		t.Fatal(sender.paid, err)
	}
}

func TestFailedVerificationIsFinalAndRetriesAreBounded(t *testing.T) {
	ctx := t.Context()
	s, now := queueStore(t)
	var verdict error
	calls := 0
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
		calls++
		return RunResult{}, verdict
	}
	submit := func(wallet string) Ticket {
		t.Helper()
		ticket, err := s.Start(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Submit(ctx, ticket.Token, wallet, testReplay, ""); !errors.Is(err, ErrVerifying) {
			t.Fatal(err)
		}
		return ticket
	}

	// An invalid replay fails at once, and resending it does not verify again.
	verdict = ErrReplay
	invalid := submit("0x1")
	if _, err := s.ProcessNext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(ctx, invalid.Token, "0x1", testReplay, ""); !errors.Is(err, ErrReplay) || calls != 1 {
		t.Fatal(err, calls)
	}
	if status, err := s.Status(ctx, invalid.Token); err != nil || status.State != "failed" {
		t.Fatal(status, err)
	}

	// A timeout is retried after a delay, up to maxVerifyAttempts. Then the
	// run is kept as unverified, not rejected.
	verdict = errVerifierFailed
	slow := submit("0x2")
	for attempt := 1; attempt <= maxVerifyAttempts; attempt++ {
		if done, err := s.ProcessNext(ctx); !done || err != nil {
			t.Fatal(attempt, done, err)
		}
		if done, _ := s.ProcessNext(ctx); done {
			t.Fatal("retried before the delay", attempt)
		}
		*now = now.Add(time.Duration(attempt) * retryDelay)
	}
	if status, err := s.Status(ctx, slow.Token); err != nil || status.State != "unverified" || calls != 1+maxVerifyAttempts {
		t.Fatal(status, err, calls)
	}
	if _, err := s.Submit(ctx, slow.Token, "0x2", testReplay, ""); !errors.Is(err, ErrUnverified) {
		t.Fatal(err)
	}

	// A shutdown leaves the run queued and uses no attempt.
	stopping, stop := context.WithCancel(ctx)
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
		stop()
		return RunResult{}, errVerifierFailed
	}
	interrupted := submit("0x3")
	if done, err := s.ProcessNext(stopping); done || !errors.Is(err, context.Canceled) {
		t.Fatal(done, err)
	}
	var attempts int
	if err := s.DB.QueryRow("SELECT attempts FROM survivor_submissions WHERE status='queued'").Scan(&attempts); err != nil || attempts != 0 {
		t.Fatal(attempts, err)
	}
	if status, err := s.Status(ctx, interrupted.Token); err != nil || status.State != "verifying" {
		t.Fatal(status, err)
	}

	// Invalid replays are kept for a week, and unverified runs for 30 days.
	*now = now.Add(keepFailedFor + time.Minute)
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(ctx, invalid.Token); !errors.Is(err, ErrTicket) {
		t.Fatal("kept an old invalid replay", err)
	}
	if status, err := s.Status(ctx, slow.Token); err != nil || status.State != "unverified" {
		t.Fatal("dropped an unverified run too soon", status, err)
	}
	*now = now.Add(keepUnverifiedFor)
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(ctx, slow.Token); !errors.Is(err, ErrTicket) {
		t.Fatal("kept an old unverified run", err)
	}
}

func TestOneWalletCannotFillTheQueue(t *testing.T) {
	ctx := t.Context()
	s, now := queueStore(t)
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) { return RunResult{}, ErrReplay }
	submit := func(wallet string) error {
		t.Helper()
		ticket, err := s.Start(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Submit(ctx, ticket.Token, wallet, testReplay, "")
		return err
	}
	for range maxQueuedPerPlayer {
		if err := submit("0x1"); !errors.Is(err, ErrVerifying) {
			t.Fatal(err)
		}
	}
	if err := submit("0x1"); !errors.Is(err, ErrQueueFull) {
		t.Fatal("queued too many runs for one wallet", err)
	}
	if err := submit("0x2"); !errors.Is(err, ErrVerifying) {
		t.Fatal("another wallet was refused", err)
	}
	// Every queued run fails. Failures count against the wallet for a day.
	for {
		done, err := s.ProcessNext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !done {
			break
		}
	}
	for range maxFailedPerPlayer - maxQueuedPerPlayer {
		if err := submit("0x1"); !errors.Is(err, ErrVerifying) {
			t.Fatal(err)
		}
		if _, err := s.ProcessNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := submit("0x1"); !errors.Is(err, ErrQueueFull) {
		t.Fatal("kept verifying a wallet whose runs all fail", err)
	}
	*now = now.Add(24*time.Hour + time.Second)
	if err := submit("0x1"); !errors.Is(err, ErrVerifying) {
		t.Fatal(err)
	}
}

func TestWalletIconLookupNeverFailsARun(t *testing.T) {
	ctx := t.Context()
	s, _ := queueStore(t)
	s.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
		return RunResult{Destroyed: 5, DurationSeconds: 1, Upgrades: []Upgrade{}}, nil
	}
	s.IsOutis = func(context.Context, string) (bool, error) { return false, errors.New("RPC unavailable") }
	for wallet, reported := range map[string]string{"0x1": "braavos", "0x2": "outis"} {
		ticket, err := s.Start(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = finishNow(t, s, ticket.Token, wallet, reported); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.AllTime(ctx)
	if err != nil || len(all.Entries) != 2 {
		t.Fatal(all, err)
	}
	kinds := map[string]string{}
	for _, entry := range all.Entries {
		kinds[entry.Wallet] = entry.WalletKind
	}
	// A client cannot claim Outis. Only the chain can confirm it.
	if kinds["0x1"] != "braavos" || kinds["0x2"] != "" {
		t.Fatal(kinds)
	}
}
