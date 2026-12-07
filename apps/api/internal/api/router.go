package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"stakewars.com/api/internal/auth"
	"stakewars.com/api/internal/beacon"
	"stakewars.com/api/internal/images"
	"stakewars.com/api/internal/networkstats"
	"stakewars.com/api/internal/stakingstats"
	"stakewars.com/api/internal/survivor"
)

const maxJSONBodyBytes = 64 * 1024

type PublicConfig struct {
	Network             string
	MaxImageBytes       int64
	AuthEnabled         bool
	ToriiURL            string
	ImageUploadsEnabled bool
}

type Dependencies struct {
	SurvivorAccounts interface {
		IsOutis(context.Context, string) (bool, error)
	}
	SurvivorSignatures interface {
		VerifySurvivorMessage(context.Context, string, json.RawMessage, []string) (bool, error)
	}
	SurvivorPayouts bool
	// Survivors is the Survivor store whose verifier runs in the background.
	// When it is nil, the handler builds its own store without one.
	Survivors      *survivor.Store
	DB             *sql.DB
	Auth           *auth.Service
	Config         PublicConfig
	AllowedOrigins []string
	Torii          *ToriiGateway
	Images         *images.Service
	BeaconImages   *images.BeaconService
	Beacon         beaconReader
	BeaconHistory  beaconHistoryReader
	NetworkStats   networkstats.Reader
	Staking        StakingReader
}

// StakingReader serves the cached Starknet staking snapshot and history.
type StakingReader interface {
	Current(ctx context.Context) (stakingstats.Snapshot, error)
	History(ctx context.Context) (stakingstats.History, error)
}

type beaconReader interface {
	Current(ctx context.Context) (beacon.Snapshot, error)
}

type beaconHistoryReader interface {
	List(ctx context.Context, limit int, cursor string) (beacon.HistoryPage, error)
}

// NewHandler returns the API's HTTP routes.
func NewHandler(dependencies Dependencies) http.Handler {
	survivors := dependencies.Survivors
	if survivors == nil {
		survivors = survivor.NewStore(dependencies.DB, dependencies.Config.Network)
	}
	server := &server{dependencies: dependencies, survivors: survivors}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", server.health)
	mux.HandleFunc("GET /readyz", server.ready)
	mux.HandleFunc("GET /v1/config", server.publicConfig)
	mux.HandleFunc("GET /v1/stats", server.networkStats)
	mux.HandleFunc("GET /v1/staking", server.stakingSnapshot)
	mux.HandleFunc("GET /v1/staking/history", server.stakingHistory)
	if dependencies.DB != nil {
		mux.HandleFunc("GET /v1/survivors/leaderboard", server.survivorLeaderboard)
		mux.HandleFunc("POST /v1/survivors/runs", server.startSurvivorRun)
		mux.HandleFunc("POST /v1/survivors/runs/finish", server.finishSurvivorRun)
		mux.HandleFunc("POST /v1/survivors/runs/status", server.survivorRunStatus)
		mux.HandleFunc("POST /v1/survivors/runs/wallet", server.attachSurvivorWallet)
		mux.HandleFunc("GET /v1/survivors/runs/{run}/clip", server.survivorClip)
		mux.HandleFunc("POST /v1/survivors/profile/wallet", server.setSurvivorWalletName)
		mux.HandleFunc("GET /v1/survivors/profile", server.survivorWalletProfile)
		mux.HandleFunc("POST /v1/survivors/profile", server.survivorProfile)
	} else {
		mux.HandleFunc("/v1/survivors/", func(w http.ResponseWriter, _ *http.Request) {
			writeProblem(w, http.StatusServiceUnavailable, "Survivor unavailable", "database is not configured")
		})
	}
	mux.HandleFunc("GET /v1/beacon", server.beaconState)
	mux.HandleFunc("GET /v1/beacon/history", server.beaconHistory)
	mux.HandleFunc("POST /v1/auth/challenges", server.createChallenge)
	mux.HandleFunc("POST /v1/auth/sessions", server.createSession)
	mux.HandleFunc("GET /v1/sector-artworks", server.listSectorImages)
	mux.HandleFunc("POST /v1/sector-artworks/uploads", server.authorizeSectorImage)
	mux.HandleFunc("POST /v1/sector-artworks/uploads/{uploadID}/complete", server.completeSectorImage)
	mux.HandleFunc("POST /v1/beacon/artwork/uploads", server.authorizeBeaconImage)
	mux.HandleFunc("POST /v1/beacon/artwork/uploads/{uploadID}/complete", server.completeBeaconImage)
	if dependencies.Torii != nil {
		mux.Handle("/torii/graphql", dependencies.Torii)
		mux.Handle("/torii/health", dependencies.Torii)
	}

	return securityHeaders(cors(dependencies.AllowedOrigins, mux))
}

func (s *server) networkStats(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.NetworkStats == nil {
		writeProblem(w, http.StatusServiceUnavailable, "stats unavailable", "indexed staking statistics are not configured")
		return
	}
	snapshot, err := s.dependencies.NetworkStats.Current(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "read network stats", "error", err)
		writeProblem(w, http.StatusBadGateway, "stats unavailable", "could not read indexed staking statistics")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=300")
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *server) stakingSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Staking == nil {
		writeProblem(w, http.StatusServiceUnavailable, "staking unavailable", "staking statistics are not configured")
		return
	}
	snapshot, err := s.dependencies.Staking.Current(r.Context())
	if err != nil {
		s.writeStakingError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=120")
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *server) stakingHistory(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Staking == nil {
		writeProblem(w, http.StatusServiceUnavailable, "staking unavailable", "staking statistics are not configured")
		return
	}
	history, err := s.dependencies.Staking.History(r.Context())
	if err != nil {
		s.writeStakingError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=60, stale-while-revalidate=300")
	writeJSON(w, http.StatusOK, history)
}

func (s *server) writeStakingError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, stakingstats.ErrNotReady) {
		w.Header().Set("Retry-After", "30")
		writeProblem(w, http.StatusServiceUnavailable, "staking indexing", "staking statistics are still being prepared")
		return
	}
	slog.ErrorContext(r.Context(), "read staking statistics", "error", err)
	writeProblem(w, http.StatusBadGateway, "staking unavailable", "could not read staking statistics")
}

func (s *server) beaconHistory(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.BeaconHistory == nil {
		w.Header().Set("Cache-Control", "public, max-age=10")
		writeJSON(w, http.StatusOK, beacon.HistoryPage{Entries: []beacon.HistoryEntry{}})
		return
	}
	limit := 0
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, "invalid request", "limit must be an integer")
			return
		}
		limit = parsed
	}
	page, err := s.dependencies.BeaconHistory.List(
		r.Context(),
		limit,
		r.URL.Query().Get("cursor"),
	)
	if errors.Is(err, beacon.ErrInvalidHistoryQuery) {
		writeProblem(w, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "read Beacon history", "error", err)
		writeProblem(
			w,
			http.StatusInternalServerError,
			"Beacon history unavailable",
			"could not read verified Beacon history",
		)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=10")
	writeJSON(w, http.StatusOK, page)
}

func (s *server) beaconState(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Beacon == nil {
		w.Header().Set("Cache-Control", "public, max-age=5")
		writeJSON(w, http.StatusOK, beacon.Snapshot{
			Network:    s.dependencies.Config.Network,
			Phase:      beacon.PhaseNone,
			ObservedAt: time.Now().UTC(),
		})
		return
	}
	snapshot, err := s.dependencies.Beacon.Current(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "read Beacon state", "error", err)
		writeProblem(
			w,
			http.StatusBadGateway,
			"Beacon unavailable",
			"could not verify the current Beacon round",
		)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=5")
	writeJSON(w, http.StatusOK, snapshot)
}

type server struct {
	survivors    *survivor.Store
	dependencies Dependencies
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.DB == nil {
		writeProblem(w, http.StatusServiceUnavailable, "not ready", "database is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.dependencies.DB.PingContext(ctx); err != nil {
		slog.ErrorContext(r.Context(), "readiness check failed", "error", err)
		writeProblem(w, http.StatusServiceUnavailable, "not ready", "database is unavailable")
		return
	}
	if s.dependencies.Torii != nil {
		if err := s.dependencies.Torii.Ready(ctx); err != nil {
			slog.ErrorContext(r.Context(), "Torii readiness check failed", "error", err)
			writeProblem(w, http.StatusServiceUnavailable, "not ready", "Torii is unavailable")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *server) publicConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"network":             s.dependencies.Config.Network,
		"maxImageBytes":       s.dependencies.Config.MaxImageBytes,
		"authEnabled":         s.dependencies.Config.AuthEnabled,
		"toriiUrl":            s.dependencies.Config.ToriiURL,
		"imageUploadsEnabled": s.dependencies.Config.ImageUploadsEnabled,
		"supportedImageTypes": []string{"image/webp", "image/jpeg", "image/png"},
	})
}

func (s *server) listSectorImages(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Images == nil {
		w.Header().Set("Cache-Control", "public, max-age=30")
		writeJSON(w, http.StatusOK, map[string]any{"artworks": []images.Artwork{}})
		return
	}
	approved, err := s.dependencies.Images.Approved(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "list sector images", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal error", "could not list Sector images")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=30")
	writeJSON(w, http.StatusOK, map[string]any{"artworks": approved})
}

func (s *server) authorizeSectorImage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Artwork)
	if !ok {
		return
	}
	if s.dependencies.Images == nil {
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image storage is not configured")
		return
	}
	var input struct {
		Targets       []images.Target  `json:"targets"`
		Placement     images.Placement `json:"placement"`
		ContentType   string           `json:"contentType"`
		DetailSize    int64            `json:"detailSize"`
		ThumbnailSize int64            `json:"thumbnailSize"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	// Preserve square placement for clients deployed before imageAspect existed.
	if input.Placement.ImageAspect == 0 {
		input.Placement.ImageAspect = 1
	}
	authorization, err := s.dependencies.Images.Authorize(
		r.Context(), session.WalletAddress, images.AuthorizeInput{
			Targets: input.Targets, Placement: input.Placement,
			ContentType: input.ContentType, DetailSize: input.DetailSize,
			ThumbnailSize: input.ThumbnailSize,
		},
	)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, authorization)
	case errors.Is(err, images.ErrInvalidImage):
		writeProblem(w, http.StatusBadRequest, "invalid image", err.Error())
	case errors.Is(err, images.ErrForbidden):
		writeProblem(w, http.StatusForbidden, "ownership required", "the authenticated wallet cannot manage this Sector image")
	case errors.Is(err, images.ErrUploadUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image uploads are not configured")
	default:
		slog.ErrorContext(r.Context(), "authorize sector image", "error", err)
		writeProblem(w, http.StatusBadGateway, "upload authorization failed", "could not authorize the image upload")
	}
}

func (s *server) completeSectorImage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Artwork)
	if !ok {
		return
	}
	if s.dependencies.Images == nil {
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image storage is not configured")
		return
	}
	uploadID := r.PathValue("uploadID")
	if uploadID == "" {
		writeProblem(w, http.StatusBadRequest, "invalid request", "upload ID is required")
		return
	}
	image, err := s.dependencies.Images.Complete(r.Context(), uploadID, session.WalletAddress)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, image)
	case errors.Is(err, images.ErrInvalidImage):
		writeProblem(w, http.StatusBadRequest, "invalid image", err.Error())
	case errors.Is(err, images.ErrForbidden), errors.Is(err, images.ErrUploadNotFound):
		writeProblem(w, http.StatusForbidden, "upload unavailable", "the upload is expired, completed, or no longer owned by this wallet")
	case errors.Is(err, images.ErrUploadUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image uploads are not configured")
	default:
		slog.ErrorContext(r.Context(), "complete sector image", "error", err)
		writeProblem(w, http.StatusBadGateway, "upload validation failed", "could not validate the uploaded image")
	}
}

func (s *server) authorizeBeaconImage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Artwork)
	if !ok {
		return
	}
	if s.dependencies.BeaconImages == nil {
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image storage is not configured")
		return
	}
	var input struct {
		Description    string `json:"description"`
		DestinationURL string `json:"destinationUrl"`
		ContentType    string `json:"contentType"`
		DetailSize     int64  `json:"detailSize"`
		ThumbnailSize  int64  `json:"thumbnailSize"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	authorization, err := s.dependencies.BeaconImages.Authorize(
		r.Context(),
		session.WalletAddress,
		images.BeaconAuthorizeInput{
			Description: input.Description, DestinationURL: input.DestinationURL,
			ContentType: input.ContentType, DetailSize: input.DetailSize,
			ThumbnailSize: input.ThumbnailSize,
		},
	)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, authorization)
	case errors.Is(err, images.ErrInvalidImage):
		writeProblem(w, http.StatusBadRequest, "invalid image", err.Error())
	case errors.Is(err, images.ErrInvalidAdvertisement):
		writeProblem(w, http.StatusBadRequest, "invalid advertisement", err.Error())
	case errors.Is(err, images.ErrBeaconAlreadyPublished):
		writeProblem(w, http.StatusConflict, "transmission locked", "the current Beacon controller has already published its one transmission")
	case errors.Is(err, images.ErrForbidden), errors.Is(err, beacon.ErrNoController):
		writeProblem(w, http.StatusForbidden, "controller required", "only the current Beacon controller can project an image")
	case errors.Is(err, images.ErrUploadUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image uploads are not configured")
	default:
		slog.ErrorContext(r.Context(), "authorize Beacon image", "error", err)
		writeProblem(w, http.StatusBadGateway, "upload authorization failed", "could not authorize the Beacon image upload")
	}
}

func (s *server) completeBeaconImage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticate(w, r, auth.Artwork)
	if !ok {
		return
	}
	if s.dependencies.BeaconImages == nil {
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image storage is not configured")
		return
	}
	uploadID := r.PathValue("uploadID")
	if uploadID == "" {
		writeProblem(w, http.StatusBadRequest, "invalid request", "upload ID is required")
		return
	}
	artwork, err := s.dependencies.BeaconImages.Complete(
		r.Context(), uploadID, session.WalletAddress,
	)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, artwork)
	case errors.Is(err, images.ErrInvalidImage):
		writeProblem(w, http.StatusBadRequest, "invalid image", err.Error())
	case errors.Is(err, images.ErrInvalidAdvertisement):
		writeProblem(w, http.StatusBadRequest, "invalid advertisement", err.Error())
	case errors.Is(err, images.ErrBeaconAlreadyPublished):
		writeProblem(w, http.StatusConflict, "transmission locked", "the current Beacon controller has already published its one transmission")
	case errors.Is(err, images.ErrForbidden), errors.Is(err, images.ErrUploadNotFound),
		errors.Is(err, beacon.ErrNoController):
		writeProblem(w, http.StatusForbidden, "upload unavailable", "the upload is expired, completed, or no longer controlled by this wallet")
	case errors.Is(err, images.ErrUploadUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "uploads unavailable", "image uploads are not configured")
	default:
		slog.ErrorContext(r.Context(), "complete Beacon image", "error", err)
		writeProblem(w, http.StatusBadGateway, "upload validation failed", "could not validate the Beacon image")
	}
}

func (s *server) authenticate(w http.ResponseWriter, r *http.Request, scope auth.Scope) (auth.Session, bool) {
	if s.dependencies.Auth == nil {
		writeProblem(w, http.StatusServiceUnavailable, "authentication unavailable", "authentication is not configured")
		return auth.Session{}, false
	}
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) || strings.TrimSpace(strings.TrimPrefix(header, prefix)) == "" {
		writeProblem(w, http.StatusUnauthorized, "authentication required", "a valid bearer session is required")
		return auth.Session{}, false
	}
	session, err := s.dependencies.Auth.Authenticate(r.Context(), strings.TrimSpace(strings.TrimPrefix(header, prefix)))
	if errors.Is(err, auth.ErrSessionNotFound) {
		writeProblem(w, http.StatusUnauthorized, "authentication required", "the bearer session is invalid or expired")
		return auth.Session{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "authenticate API session", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal error", "could not authenticate the session")
		return auth.Session{}, false
	}
	if session.Scope != scope {
		writeProblem(w, http.StatusForbidden, "wrong session scope", "sign in for this action")
		return auth.Session{}, false
	}
	return session, true
}

func (s *server) createChallenge(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Auth == nil {
		writeProblem(w, http.StatusServiceUnavailable, "authentication unavailable", "authentication is not configured")
		return
	}
	var input struct {
		WalletAddress string     `json:"walletAddress"`
		Scope         auth.Scope `json:"scope"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if input.Scope == "" {
		input.Scope = auth.Artwork
	}
	if input.Scope.Statement() == "" {
		writeProblem(w, http.StatusBadRequest, "invalid scope", "unknown sign-in scope")
		return
	}
	challenge, err := s.dependencies.Auth.CreateChallenge(r.Context(), input.WalletAddress, input.Scope)
	if errors.Is(err, auth.ErrInvalidWallet) {
		writeProblem(w, http.StatusBadRequest, "invalid wallet", "walletAddress must be a non-zero Starknet address")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "create auth challenge", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal error", "could not create challenge")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, challenge)
}

func (s *server) createSession(w http.ResponseWriter, r *http.Request) {
	if s.dependencies.Auth == nil {
		writeProblem(w, http.StatusServiceUnavailable, "authentication unavailable", "authentication is not configured")
		return
	}
	var input struct {
		ChallengeID   string   `json:"challengeId"`
		WalletAddress string   `json:"walletAddress"`
		Signature     []string `json:"signature"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid request", err.Error())
		return
	}
	if input.ChallengeID == "" || input.WalletAddress == "" || len(input.Signature) == 0 {
		writeProblem(w, http.StatusBadRequest, "invalid request", "challengeId, walletAddress, and signature are required")
		return
	}

	session, err := s.dependencies.Auth.CreateSession(
		r.Context(), input.ChallengeID, input.WalletAddress, input.Signature,
	)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, session)
	case errors.Is(err, auth.ErrInvalidWallet):
		writeProblem(w, http.StatusBadRequest, "invalid wallet", "walletAddress must be a non-zero Starknet address")
	case errors.Is(err, auth.ErrChallengeNotFound),
		errors.Is(err, auth.ErrChallengeUnavailable),
		errors.Is(err, auth.ErrInvalidSignature):
		writeProblem(w, http.StatusUnauthorized, "authentication failed", "challenge or signature is invalid")
	case errors.Is(err, auth.ErrVerificationFailure):
		slog.WarnContext(r.Context(), "wallet verification unavailable", "error", err)
		writeProblem(w, http.StatusServiceUnavailable, "authentication unavailable", "wallet verification is temporarily unavailable")
	default:
		slog.ErrorContext(r.Context(), "create auth session", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal error", "could not create session")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	return decodeLimitedJSON(w, r, destination, maxJSONBodyBytes)
}

func decodeLimitedJSON(w http.ResponseWriter, r *http.Request, destination any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain one JSON object")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeProblem(w http.ResponseWriter, status int, title, detail string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"title":  title,
			"detail": detail,
		},
	})
}

func cors(allowedOrigins []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && slices.Contains(allowedOrigins, origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			if origin == "" || !slices.Contains(allowedOrigins, origin) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
