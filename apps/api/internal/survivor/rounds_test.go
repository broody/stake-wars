package survivor

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"stakewars.com/api/internal/database"
)

func TestNextDailyDeadline(t *testing.T) {
	for _, tc := range []struct{ now, want string }{
		{"2026-11-21T21:59:59.999-05:00", "2026-11-22T03:00:00Z"},
		{"2026-11-21T22:00:00-05:00", "2026-11-23T03:00:00Z"},
		{"2026-07-01T22:15:00-04:00", "2026-07-02T03:00:00Z"},
		{"2026-12-31T23:30:00Z", "2027-01-01T03:00:00Z"},
	} {
		t.Run(tc.now, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339Nano, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := NextDailyDeadline(now).Format(time.RFC3339); got != tc.want {
				t.Fatalf("next cutoff = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRolloverOnDailyCutoff(t *testing.T) {
	for _, tc := range []struct {
		name   string
		player string
		winner bool
	}{
		{name: "empty"},
		{name: "guest", player: "guest-test"},
		{name: "any wallet", player: "0xabc", winner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := database.Open(ctx, filepath.Join(t.TempDir(), "rounds.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			store := NewStore(db, "SN_SEPOLIA")
			cutoff := time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
			now := cutoff.Add(-time.Minute)
			store.Now = func() time.Time { return now }
			id, err := store.Open(ctx, cutoff)
			if err != nil {
				t.Fatal(err)
			}
			if tc.player != "" {
				ticket, err := store.Start(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				store.Verify = func(context.Context, uint32, []byte, int64) (RunResult, error) {
					return RunResult{Destroyed: 0, Upgrades: []Upgrade{}}, nil
				}
				_, err = finishNow(t, store, ticket.Token, tc.player, "")
				if err != nil {
					t.Fatal(err)
				}
			}
			now = cutoff
			// The very first run at cutoff must get a ticket for the successor
			// even when the periodic worker has not ticked yet.
			ticket, err := store.Start(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			current, err := store.Board(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			history, err := store.Board(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !history.Round.Closed || (tc.player != "" && len(history.Entries) != 1) {
				t.Fatal(history)
			}
			// Any signed wallet wins. The closed round keeps its winner, and the next
			// round opens either way.
			if tc.winner != (history.Round.Winner != nil) || (tc.winner && history.Round.Winner.Wallet != tc.player) {
				t.Fatal(history.Round)
			}
			next := current.Round
			if next == nil || next.ID != id+1 || next.PreviousID == nil || *next.PreviousID != id || next.Closed || next.Winner != nil || next.PrizeAmount == nil || *next.PrizeAmount != DailyPrize || len(current.Entries) != 0 || !next.Deadline.Equal(cutoff.Add(24*time.Hour)) {
				t.Fatal(current)
			}
			payload, err := hex.DecodeString(ticket.Token)
			if err != nil || int64(binary.BigEndian.Uint64(payload[:8])) != next.ID {
				t.Fatal("first ticket missed new round", err)
			}
			now = cutoff.AddDate(0, 0, 5).Add(time.Hour)
			// Simultaneous checks after several days offline open one current
			// successor, without creating prizes for the missed days.
			group := new(sync.WaitGroup)
			for range 6 {
				group.Go(func() {
					if err := store.Reconcile(ctx); err != nil {
						t.Error(err)
					}
				})
			}
			group.Wait()
			current, err = store.Board(ctx, 0)
			if err != nil || current.Round.ID != next.ID+1 || !current.Round.Deadline.Equal(cutoff.AddDate(0, 0, 6)) || *current.Round.PrizeAmount != DailyPrize {
				t.Fatal(current, err)
			}
		})
	}
}

// The final round opens as usual. Once it closes no round opens, new runs get
// all-time tickets, and the board says prizes have ended.
func TestRolloverStopsAfterFinalPrize(t *testing.T) {
	ctx := t.Context()
	db, err := database.Open(ctx, filepath.Join(t.TempDir(), "final.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewStore(db, "SN_SEPOLIA")
	first := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	final := first.Add(24 * time.Hour)
	store.FinalPrizeDeadline = final
	now := first.Add(-time.Minute)
	store.Now = func() time.Time { return now }
	if _, err = store.Open(ctx, first); err != nil {
		t.Fatal(err)
	}
	board, err := store.Board(ctx, 0)
	if err != nil || board.PrizesEnded || board.FinalPrizeDeadline == nil || !board.FinalPrizeDeadline.Equal(final) {
		t.Fatal(board, err)
	}

	now = first
	board, err = store.Board(ctx, 0)
	if err != nil || board.Round == nil || !board.Round.Deadline.Equal(final) || board.Round.Closed || board.PrizesEnded {
		t.Fatal("the final round should open on schedule", board, err)
	}
	finalID := board.Round.ID

	now = final.Add(time.Hour)
	if err = store.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	board, err = store.Board(ctx, 0)
	if err != nil || board.Round == nil || board.Round.ID != finalID || !board.Round.Closed || !board.PrizesEnded {
		t.Fatal("no round should open after the final one", board, err)
	}
	all, err := store.AllTime(ctx)
	if err != nil || !all.PrizesEnded || all.FinalPrizeDeadline == nil {
		t.Fatal(all, err)
	}
	ticket, err := store.Start(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := hex.DecodeString(ticket.Token)
	if err != nil || binary.BigEndian.Uint64(payload[:8]) != 0 {
		t.Fatal("runs after the final prize should get all-time tickets", err)
	}

	// A round an operator opens by hand afterwards still runs, and prizes no
	// longer count as ended while it is open.
	if _, err = store.Open(ctx, NextDailyDeadline(now).Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	board, err = store.Board(ctx, 0)
	if err != nil || board.Round.ID == finalID || board.Round.Closed || board.PrizesEnded {
		t.Fatal(board, err)
	}
}
