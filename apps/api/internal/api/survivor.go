package api

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"stakewars.com/api/internal/auth"
	"stakewars.com/api/internal/starknet"
	"stakewars.com/api/internal/survivor"
)

func (s *server) survivorLeaderboard(w http.ResponseWriter, r *http.Request) {
	var id int64
	if raw := r.URL.Query().Get("round"); raw != "" {
		var err error
		id, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 1 {
			writeProblem(w, 400, "invalid request", "round must be a positive integer")
			return
		}
	}
	var board survivor.Board
	var err error
	switch r.URL.Query().Get("scope") {
	case "":
		board, err = s.survivors.Board(r.Context(), id)
	case "all":
		if id != 0 {
			writeProblem(w, 400, "invalid request", "choose a round or all-time standings")
			return
		}
		board, err = s.survivors.AllTime(r.Context())
	default:
		writeProblem(w, 400, "invalid scope", "unknown leaderboard scope")
		return
	}
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	board.PayoutsEnabled = s.dependencies.SurvivorPayouts
	writeJSON(w, http.StatusOK, board)
}

func (s *server) startSurvivorRun(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Round int64 `json:"round"`
	}
	if err := decodeJSON(w, r, &input); err != nil || input.Round < 0 {
		writeProblem(w, 400, "invalid request", "invalid round ID")
		return
	}
	ticket, err := s.survivors.Start(r.Context(), input.Round)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, ticket)
}

func (s *server) finishSurvivorRun(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Survivor)
	if !ok {
		return
	}
	var input struct {
		Token    string `json:"token"`
		Replay   []byte `json:"replay"`
		WalletID string `json:"walletId"`
	}
	if err := decodeLimitedJSON(w, r, &input, 310000); err != nil {
		writeProblem(w, 400, "invalid replay", "a run ticket and base64 replay are required")
		return
	}
	if s.dependencies.SurvivorAccounts == nil {
		writeProblem(w, 503, "Survivor unavailable", "wallet verification is unavailable")
		return
	}
	score, err := s.survivors.Submit(r.Context(), input.Token, session.WalletAddress, input.Replay, input.WalletID)
	if errors.Is(err, survivor.ErrVerifying) {
		// Most runs verify in a few seconds, so wait for them here. The wait
		// stays inside the server's 30-second write timeout.
		score, err = s.survivors.Wait(r.Context(), input.Token, session.WalletAddress, finishWait)
	}
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, score)
}

// finishWait is how long a finish request waits for the verifier.
var finishWait = 20 * time.Second

// survivorRunStatus reports a submitted run without a wallet session, so a
// client can follow a long verification after its session expires.
func (s *server) survivorRunStatus(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, 400, "invalid request", "a run ticket is required")
		return
	}
	status, err := s.survivors.Status(r.Context(), input.Token)
	if errors.Is(err, survivor.ErrTicket) {
		writeProblem(w, 404, "run not found", "no run was submitted with this ticket")
		return
	}
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, status)
}

// survivorClip serves a run's death clip as the verifier wrote it: gzipped
// JSON that the game decompresses itself.
func (s *server) survivorClip(w http.ResponseWriter, r *http.Request) {
	run, err := strconv.ParseInt(r.PathValue("run"), 10, 64)
	if err != nil || run < 1 {
		writeProblem(w, 400, "invalid request", "run must be a positive integer")
		return
	}
	clip, err := s.survivors.Clip(r.Context(), run)
	if errors.Is(err, survivor.ErrNoClip) {
		writeProblem(w, 404, "no death clip", err.Error())
		return
	}
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	// A run's clip never changes. Pruning only removes it.
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(clip)
}

func (s *server) survivorWalletProfile(w http.ResponseWriter, r *http.Request) {
	wallet, err := starknet.NormalizeAddress(r.URL.Query().Get("wallet"))
	if err != nil {
		writeProblem(w, 400, "invalid wallet", "supply a Starknet address")
		return
	}
	name, err := s.survivors.Profile(r.Context(), wallet)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"name": name})
}

func (s *server) survivorProfile(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Guest string  `json:"guestId"`
		Name  *string `json:"name"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, 400, "invalid profile", "invalid profile fields")
		return
	}
	player, err := survivor.GuestPlayer(input.Guest)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	var name string
	if input.Name == nil {
		name, err = s.survivors.Profile(r.Context(), player)
	} else {
		name, err = s.survivors.SetGuestName(r.Context(), player, *input.Name)
	}
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"name": name})
}

func (s *server) setSurvivorWalletName(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Wallet    string   `json:"wallet"`
		Name      string   `json:"name"`
		Signature []string `json:"signature"`
		Revision  int64    `json:"revision"`
	}
	if err := decodeJSON(w, r, &input); err != nil || len(input.Signature) > 64 {
		writeProblem(w, 400, "invalid profile", "invalid wallet name request")
		return
	}
	wallet, err := starknet.NormalizeAddress(input.Wallet)
	if err != nil {
		writeProblem(w, 400, "invalid wallet", "supply a Starknet address")
		return
	}
	name, err := survivor.ValidName(input.Name)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	revision, err := s.survivors.NextNameRevision(r.Context(), wallet)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	data, err := starknet.SurvivorNameData(s.dependencies.Config.Network, wallet, name, revision)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if len(input.Signature) == 0 {
		writeJSON(w, 200, map[string]any{"revision": revision, "typedData": data})
		return
	}
	if input.Revision != revision {
		s.survivorError(w, r, survivor.ErrRevision)
		return
	}
	if s.dependencies.SurvivorSignatures == nil {
		writeProblem(w, 503, "profile unavailable", "wallet verification is unavailable")
		return
	}
	ok, err := s.dependencies.SurvivorSignatures.VerifySurvivorMessage(r.Context(), wallet, data, input.Signature)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	if !ok {
		writeProblem(w, 403, "invalid signature", "sign the name change with this wallet")
		return
	}
	if err = s.survivors.SetWalletName(r.Context(), wallet, name, revision); err != nil {
		s.survivorError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"name": name})
}

func (s *server) attachSurvivorWallet(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Survivor)
	if !ok {
		return
	}
	var input struct {
		Token    string `json:"token"`
		Guest    string `json:"guestId"`
		WalletID string `json:"walletId"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, 400, "invalid run", "supply a run ticket and guest ID")
		return
	}
	from, err := survivor.GuestPlayer(input.Guest)
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	if s.dependencies.SurvivorAccounts == nil {
		writeProblem(w, 503, "Survivor unavailable", "wallet verification is unavailable")
		return
	}
	err = s.survivors.Attach(r.Context(), input.Token, from, session.WalletAddress, survivor.DetectWallet(s.dependencies.SurvivorAccounts.IsOutis, input.WalletID))
	if err != nil {
		s.survivorError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"wallet": session.WalletAddress})
}

// survivorVerifyingTitle marks a run that is queued or being verified. The
// game looks for it to tell this 503 apart from an outage.
const survivorVerifyingTitle = "verifying run"

// survivorUnverifiedTitle marks a run the verifier could not finish checking.
const survivorUnverifiedTitle = "run unverified"

func (s *server) survivorError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, survivor.ErrName), errors.Is(err, survivor.ErrGuest):
		writeProblem(w, 400, "invalid player", err.Error())
	case errors.Is(err, sql.ErrNoRows):
		writeProblem(w, 404, "round unavailable", "round not found")
	case errors.Is(err, survivor.ErrTicket):
		writeProblem(w, 403, "invalid ticket", err.Error())
	case errors.Is(err, survivor.ErrReplay):
		writeProblem(w, 422, "invalid replay", err.Error())
	case errors.Is(err, survivor.ErrRevision):
		writeProblem(w, 409, "name changed", err.Error())
	case errors.Is(err, survivor.ErrClosed):
		writeProblem(w, 409, "round closed", err.Error())
	case errors.Is(err, survivor.ErrVerifying):
		// Clients already retry a 503, and a retry only checks on the queued run.
		w.Header().Set("Retry-After", "5")
		writeProblem(w, 503, survivorVerifyingTitle, err.Error())
	case errors.Is(err, survivor.ErrUnverified):
		// Deployed clients keep a run on 409 and do not retry it every few
		// seconds, which suits a run that is waiting to be requeued.
		writeProblem(w, 409, survivorUnverifiedTitle, err.Error())
	case errors.Is(err, survivor.ErrQueueFull):
		w.Header().Set("Retry-After", "60")
		writeProblem(w, 429, "too many runs", err.Error())
	case errors.Is(err, survivor.ErrBusy):
		w.Header().Set("Retry-After", "30")
		writeProblem(w, 503, "verifier busy", err.Error())
	default:
		slog.ErrorContext(r.Context(), "Survivor request failed", "error", err)
		writeProblem(w, 500, "Survivor unavailable", "could not process this request")
	}
}
