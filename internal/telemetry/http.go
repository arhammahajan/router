package telemetry

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

const sessionCookieName = "router_telemetry_session"

type principalCtxKey struct{}

type authPrincipal struct {
	Authed      bool
	Role        string // "admin" | "viewer"
	APIKeyID    string
	APIKeyLabel string
}

type sessionInfo struct {
	Role        string
	APIKeyID    string
	APIKeyLabel string
	ExpiresAt   time.Time
}

type clientKeyEntry struct {
	raw   string
	id    string
	label string
}

// HTTPServer serves the embedded telemetry UI and JSON/SSE API on its own
// dedicated listener, completely isolated from the inference server port.
type HTTPServer struct {
	cfg           *config.TelemetryConfig
	store         *Store
	recorder      *Recorder
	targets       *TargetManager
	backups       *BackupManager
	pricingSyncer *PricingSyncer
	uiFS          fs.FS
	version       string
	mux           *http.ServeMux

	cfgMu          sync.RWMutex
	clientKeys     []clientKeyEntry
	lastSyncStatus PricingSyncStatus

	sessMu   sync.RWMutex
	sessions map[string]sessionInfo
}

// NewHTTPServer constructs the standalone telemetry HTTP server. uiFS may be
// nil (API-only mode in tests); when set, unknown non-API paths serve the SPA
// index.html for client-side routing.
func NewHTTPServer(cfg *config.TelemetryConfig, rec *Recorder, tm *TargetManager, uiFS fs.FS, version string) *HTTPServer {
	var st *Store
	if rec != nil {
		st = rec.Store()
	} else if tm != nil {
		st = tm.store
	}
	var bm *BackupManager
	if st != nil && st.Path() != "" {
		bm = NewBackupManager(st, st.Path(), cfg)
	}
	s := &HTTPServer{
		cfg:      cfg,
		store:    st,
		recorder: rec,
		targets:  tm,
		backups:  bm,
		uiFS:     uiFS,
		version:  version,
		mux:      http.NewServeMux(),
		sessions: map[string]sessionInfo{},
	}
	s.registerRoutes()
	return s
}

// SetBackupManager attaches an explicit BackupManager (e.g. one running a
// periodic schedule) to the HTTP server.
func (s *HTTPServer) SetBackupManager(bm *BackupManager) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	s.backups = bm
	s.cfgMu.Unlock()
}

// SetPricingSyncer attaches an optional PricingSyncer for live status and
// on-demand catalog syncs.
func (s *HTTPServer) SetPricingSyncer(ps *PricingSyncer) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	s.pricingSyncer = ps
	s.cfgMu.Unlock()
}

// SetClientAPIKeys enables scoped read-only viewer login using any of the
// router's configured client API keys. Raw keys are compared in constant time
// and never exposed to browsers or stored in SQLite.
func (s *HTTPServer) SetClientAPIKeys(rawKeys []string) {
	if s == nil {
		return
	}
	entries := make([]clientKeyEntry, 0, len(rawKeys))
	seen := map[string]bool{}
	for _, rk := range rawKeys {
		trimmed := strings.TrimSpace(rk)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		id := config.KeyFingerprint(trimmed)
		label := config.MaskKeyHint(trimmed)
		if s.cfg != nil {
			if l, ok := s.cfg.KeyLabels[id]; ok && l != "" {
				label = l
			}
		}
		entries = append(entries, clientKeyEntry{raw: trimmed, id: id, label: label})
	}
	s.cfgMu.Lock()
	s.clientKeys = entries
	s.cfgMu.Unlock()
}

// Handler returns the HTTP handler for this telemetry server.
func (s *HTTPServer) Handler() http.Handler {
	return s.mux
}

func (s *HTTPServer) registerRoutes() {
	s.mux.HandleFunc("GET /livez", s.handleLivez)
	s.mux.HandleFunc("GET /api/meta", s.handleMeta)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)

	s.mux.HandleFunc("GET /api/overview", s.withAuth(s.handleOverview))
	s.mux.HandleFunc("GET /api/requests", s.withAuth(s.handleRequests))
	s.mux.HandleFunc("GET /api/analytics", s.withAuth(s.handleAnalytics))
	s.mux.HandleFunc("GET /api/cache", s.withAuth(s.handleCacheMetrics))
	s.mux.HandleFunc("GET /api/cache/routes", s.withAuth(s.handleCacheRoutes))
	s.mux.HandleFunc("GET /api/cache/sessions", s.withAuth(s.handleCacheSessions))
	s.mux.HandleFunc("GET /api/export.csv", s.withAuth(s.handleExportCSV))
	s.mux.HandleFunc("GET /api/stream", s.withAuth(s.handleStream))

	s.mux.HandleFunc("GET /api/targets", s.withAdmin(s.handleTargets))
	s.mux.HandleFunc("POST /api/targets/refresh", s.withAdmin(s.handleTargetsRefresh))
	s.mux.HandleFunc("GET /api/targets/{id}", s.withAdmin(s.handleTargetDetail))
	s.mux.HandleFunc("POST /api/targets/{id}/refresh", s.withAdmin(s.handleTargetRefresh))
	s.mux.HandleFunc("PATCH /api/targets/{id}/settings", s.withAdmin(s.handleTargetSettings))

	s.mux.HandleFunc("GET /api/pricing", s.withAdmin(s.handlePricingList))
	s.mux.HandleFunc("PUT /api/pricing", s.withAdmin(s.handlePricingUpsert))
	s.mux.HandleFunc("DELETE /api/pricing", s.withAdmin(s.handlePricingDelete))
	s.mux.HandleFunc("POST /api/pricing/sync", s.withAdmin(s.handlePricingSync))
	s.mux.HandleFunc("POST /api/pricing/reprice", s.withAdmin(s.handlePricingReprice))

	s.mux.HandleFunc("GET /api/system/db", s.withAdmin(s.handleSystemDB))
	s.mux.HandleFunc("POST /api/system/backups", s.withAdmin(s.handleSystemBackupCreate))
	s.mux.HandleFunc("GET /api/system/backups/{name}", s.withAdmin(s.handleSystemBackupDownload))

	if s.uiFS != nil {
		fileServer := http.FileServer(http.FS(s.uiFS))
		s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSONError(w, http.StatusNotFound, "not_found", "API endpoint not found")
				return
			}
			// Serve static assets directly if present, otherwise SPA fallback to index.html.
			clean := strings.TrimPrefix(r.URL.Path, "/")
			if clean != "" {
				if f, err := s.uiFS.Open(clean); err == nil {
					_ = f.Close()
					fileServer.ServeHTTP(w, r)
					return
				}
			}
			data, err := fs.ReadFile(s.uiFS, "index.html")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
		})
	} else {
		s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			writeJSONError(w, http.StatusNotFound, "not_found", "UI assets not embedded")
		})
	}
}

func (s *HTTPServer) authRequired() bool {
	return s.cfg != nil && strings.TrimSpace(s.cfg.AdminKey) != ""
}

func (s *HTTPServer) matchKey(candidate string) (authPrincipal, bool) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return authPrincipal{}, false
	}
	if s.cfg != nil && strings.TrimSpace(s.cfg.AdminKey) != "" {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(s.cfg.AdminKey)) == 1 {
			return authPrincipal{Authed: true, Role: "admin"}, true
		}
	}
	s.cfgMu.RLock()
	keys := s.clientKeys
	s.cfgMu.RUnlock()
	for _, k := range keys {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(k.raw)) == 1 {
			return authPrincipal{
				Authed:      true,
				Role:        "viewer",
				APIKeyID:    k.id,
				APIKeyLabel: k.label,
			}, true
		}
	}
	return authPrincipal{}, false
}

func (s *HTTPServer) authenticate(r *http.Request) authPrincipal {
	if auth := r.Header.Get("Authorization"); len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		if p, ok := s.matchKey(auth[7:]); ok {
			return p
		}
	}
	if hdr := strings.TrimSpace(r.Header.Get("X-Admin-Key")); hdr != "" {
		if p, ok := s.matchKey(hdr); ok {
			return p
		}
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.sessMu.RLock()
		si, ok := s.sessions[c.Value]
		s.sessMu.RUnlock()
		if ok && time.Now().Before(si.ExpiresAt) {
			return authPrincipal{
				Authed:      true,
				Role:        si.Role,
				APIKeyID:    si.APIKeyID,
				APIKeyLabel: si.APIKeyLabel,
			}
		}
	}
	if !s.authRequired() {
		return authPrincipal{Authed: true, Role: "admin"}
	}
	return authPrincipal{}
}

func principalFromRequest(r *http.Request) authPrincipal {
	if p, ok := r.Context().Value(principalCtxKey{}).(authPrincipal); ok {
		return p
	}
	return authPrincipal{Authed: true, Role: "admin"}
}

func (s *HTTPServer) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := s.authenticate(r)
		if !p.Authed {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Telemetry authentication required")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalCtxKey{}, p)))
	}
}

func (s *HTTPServer) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := s.authenticate(r)
		if !p.Authed {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Telemetry authentication required")
			return
		}
		if p.Role != "admin" {
			writeJSONError(w, http.StatusForbidden, "forbidden", "Admin privileges required")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalCtxKey{}, p)))
	}
}

func (s *HTTPServer) handleLivez(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": s.version})
}

func (s *HTTPServer) handleMeta(w http.ResponseWriter, r *http.Request) {
	cur := config.DefaultTelemetryCurrency
	if s.cfg != nil && s.cfg.Currency != "" {
		cur = s.cfg.Currency
	}
	p := s.authenticate(r)
	s.cfgMu.RLock()
	viewerEnabled := len(s.clientKeys) > 0
	s.cfgMu.RUnlock()

	resp := map[string]any{
		"version":              s.version,
		"currency":             cur,
		"currencies":           SupportedCurrencies,
		"auth_required":        s.authRequired(),
		"authenticated":        p.Authed,
		"viewer_login_enabled": viewerEnabled,
	}
	if p.Authed {
		resp["role"] = p.Role
		if p.APIKeyID != "" {
			resp["scoped_api_key_id"] = p.APIKeyID
			resp["scoped_api_key_label"] = p.APIKeyLabel
		}
	}
	if p.Authed && s.store != nil {
		opts, _ := s.store.QueryFilterOptions(r.Context())
		if p.Role == "admin" && s.targets != nil {
			// Merge live configured providers into filter dropdown even before traffic arrives.
			if targets, err := s.targets.ListTargets(r.Context(), time.Now().UTC()); err == nil {
				seen := map[string]bool{}
				for _, prov := range opts.Providers {
					seen[prov] = true
				}
				for _, t := range targets {
					if !seen[t.Provider] {
						seen[t.Provider] = true
						opts.Providers = append(opts.Providers, t.Provider)
					}
				}
			}
		} else if p.Role == "viewer" {
			opts.APIKeys = []KeyOptionView{{ID: p.APIKeyID, Label: p.APIKeyLabel}}
		}
		resp["filters"] = opts
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		if !s.authRequired() {
			writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "role": "admin"})
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
		return
	}
	p, ok := s.matchKey(body.Key)
	if !ok {
		if !s.authRequired() && strings.TrimSpace(body.Key) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "role": "admin"})
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Invalid key")
		return
	}
	var tok [24]byte
	_, _ = rand.Read(tok[:])
	token := hex.EncodeToString(tok[:])
	exp := time.Now().Add(7 * 24 * time.Hour)
	s.sessMu.Lock()
	s.sessions[token] = sessionInfo{
		Role:        p.Role,
		APIKeyID:    p.APIKeyID,
		APIKeyLabel: p.APIKeyLabel,
		ExpiresAt:   exp,
	}
	s.sessMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	resp := map[string]any{
		"authenticated": true,
		"role":          p.Role,
	}
	if p.APIKeyID != "" {
		resp["scoped_api_key_id"] = p.APIKeyID
		resp["scoped_api_key_label"] = p.APIKeyLabel
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.sessMu.Lock()
		delete(s.sessions, c.Value)
		s.sessMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
}

func (s *HTTPServer) handleOverview(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	p := principalFromRequest(r)
	q := r.URL.Query()
	rangeStr := q.Get("range")
	endMS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	provider := strings.TrimSpace(q.Get("provider"))
	apiKey := strings.TrimSpace(q.Get("api_key"))

	var live LiveStats
	var targets []TargetSummary
	if p.Role == "viewer" {
		apiKey = p.APIKeyID
	} else {
		if s.recorder != nil {
			live = s.recorder.Live(now)
		}
		if s.targets != nil {
			targets, _ = s.targets.ListTargets(r.Context(), now)
		}
	}
	resp, err := s.store.QueryOverview(r.Context(), rangeStr, endMS, provider, apiKey, live, targets, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query overview")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleRequests(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	p := principalFromRequest(r)
	q := r.URL.Query()
	endMS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	minLat, _ := strconv.ParseInt(q.Get("min_latency_ms"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))

	apiKey := strings.TrimSpace(q.Get("api_key"))
	if p.Role == "viewer" {
		apiKey = p.APIKeyID
	}
	f := QueryFilter{
		Provider:     strings.TrimSpace(q.Get("provider")),
		Model:        strings.TrimSpace(q.Get("model")),
		AccountID:    strings.TrimSpace(q.Get("account")),
		APIKeyID:     apiKey,
		SessionKey:   strings.TrimSpace(q.Get("session_key")),
		StatusFilter: strings.TrimSpace(q.Get("status")),
		Search:       strings.TrimSpace(q.Get("q")),
		MinLatencyMS: minLat,
		Limit:        limit,
		Offset:       offset,
	}
	resp, err := s.store.QueryRequests(r.Context(), q.Get("range"), endMS, f, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query requests")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	p := principalFromRequest(r)
	q := r.URL.Query()
	endMS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	apiKey := strings.TrimSpace(q.Get("api_key"))
	if p.Role == "viewer" {
		apiKey = p.APIKeyID
	}
	resp, err := s.store.QueryAnalytics(r.Context(), q.Get("range"), endMS, q.Get("group_by"),
		strings.TrimSpace(q.Get("provider")), apiKey, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query analytics")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) queryCacheFromRequest(r *http.Request) (CacheMetricsResponse, error) {
	now := time.Now().UTC()
	p := principalFromRequest(r)
	q := r.URL.Query()
	endMS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	apiKey := strings.TrimSpace(q.Get("api_key"))
	if p.Role == "viewer" {
		apiKey = p.APIKeyID
	}
	f := QueryFilter{
		Provider:   strings.TrimSpace(q.Get("provider")),
		Model:      strings.TrimSpace(q.Get("model")),
		APIKeyID:   apiKey,
		SessionKey: strings.TrimSpace(q.Get("session_key")),
	}
	return s.store.QueryCacheMetrics(r.Context(), q.Get("range"), endMS, f, limit, now)
}

func (s *HTTPServer) handleCacheMetrics(w http.ResponseWriter, r *http.Request) {
	resp, err := s.queryCacheFromRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query cache metrics")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handleCacheRoutes(w http.ResponseWriter, r *http.Request) {
	full, err := s.queryCacheFromRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query route cache metrics")
		return
	}
	writeJSON(w, http.StatusOK, CacheRoutesResponse{
		Period:     full.Period,
		Summary:    full.Summary,
		ByRoute:    full.ByRoute,
		ByProvider: full.ByProvider,
	})
}

func (s *HTTPServer) handleCacheSessions(w http.ResponseWriter, r *http.Request) {
	full, err := s.queryCacheFromRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to query session cache metrics")
		return
	}
	writeJSON(w, http.StatusOK, CacheSessionsResponse{
		Period:        full.Period,
		Limit:         full.Limit,
		TotalSessions: full.TotalSessions,
		Summary:       full.Summary,
		Sessions:      full.BySession,
	})
}

func (s *HTTPServer) handleTargets(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	if s.targets != nil && (r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true") {
		_ = s.targets.SnapshotOnce(r.Context(), now)
	}
	targets := []TargetSummary{}
	if s.targets != nil {
		var err error
		targets, err = s.targets.ListTargets(r.Context(), now)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to load targets")
			return
		}
	}
	attention := 0
	byProvider := map[string]int{}
	for _, t := range targets {
		byProvider[t.Provider]++
		if t.Status == "auth_required" || t.Status == "unavailable" || t.Status == "warning" {
			attention++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":          len(targets),
		"need_attention": attention,
		"by_provider":    byProvider,
		"targets":        targets,
	})
}

func (s *HTTPServer) handleTargetsRefresh(w http.ResponseWriter, r *http.Request) {
	if s.targets != nil {
		_ = s.targets.SnapshotOnce(r.Context(), time.Now().UTC())
	}
	s.handleTargets(w, r)
}

func (s *HTTPServer) handleTargetDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.targets == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "Target not found")
		return
	}
	detail, found, err := s.targets.TargetDetail(r.Context(), id, time.Now().UTC())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "query_failed", "Failed to load target detail")
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "not_found", "Target not found")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *HTTPServer) handleTargetRefresh(w http.ResponseWriter, r *http.Request) {
	if s.targets != nil {
		_ = s.targets.SnapshotOnce(r.Context(), time.Now().UTC())
	}
	s.handleTargetDetail(w, r)
}

func (s *HTTPServer) handleTargetSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || s.store == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Missing target id")
		return
	}
	var st TargetSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&st); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
		return
	}
	st.TargetID = id
	if st.BudgetWindow != "" && st.BudgetWindow != "daily" && st.BudgetWindow != "weekly" && st.BudgetWindow != "monthly" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "budget_window must be daily, weekly, or monthly")
		return
	}
	if st.BudgetLimitUSD < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "budget_limit_usd must be >= 0")
		return
	}
	if err := s.store.UpsertTargetSettings(r.Context(), st); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "save_failed", "Failed to save target settings")
		return
	}
	s.handleTargetDetail(w, r)
}

func (s *HTTPServer) handlePricingList(w http.ResponseWriter, r *http.Request) {
	rates := map[string]PriceRate{}
	entries := []PricingEntry{}
	var litellmProv any
	if s.recorder != nil && s.recorder.Pricer() != nil {
		rates = s.recorder.Pricer().List()
		entries = s.recorder.Pricer().ListDetailed()
		if p := s.recorder.Pricer().LiteLLMProvenance(); p != nil {
			litellmProv = p
		}
	}
	s.cfgMu.RLock()
	ps := s.pricingSyncer
	syncStatus := s.lastSyncStatus
	s.cfgMu.RUnlock()
	if ps != nil {
		syncStatus = ps.Status()
	}
	resp := map[string]any{
		"rates":   rates,
		"entries": entries,
		"sync":    syncStatus,
	}
	if litellmProv != nil {
		resp["litellm"] = litellmProv
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *HTTPServer) handlePricingUpsert(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ModelPattern string    `json:"model_pattern"`
		Rate         PriceRate `json:"rate"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
		return
	}
	pat := strings.TrimSpace(body.ModelPattern)
	if pat == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "model_pattern is required")
		return
	}
	if body.Rate.InputPerM < 0 || body.Rate.OutputPerM < 0 || body.Rate.CacheReadPerM < 0 || body.Rate.CacheWritePerM < 0 || body.Rate.CacheWrite1hPerM < 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "pricing rates must be >= 0")
		return
	}
	if s.store != nil {
		if err := s.store.UpsertPricingOverride(r.Context(), pat, body.Rate); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "save_failed", "Failed to save pricing override")
			return
		}
	}
	if s.recorder != nil && s.recorder.Pricer() != nil {
		s.recorder.Pricer().SetOverride(pat, body.Rate)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "model_pattern": strings.ToLower(pat), "rate": body.Rate})
}

func (s *HTTPServer) handlePricingDelete(w http.ResponseWriter, r *http.Request) {
	pat := strings.TrimSpace(r.URL.Query().Get("model_pattern"))
	if pat == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "model_pattern query parameter is required")
		return
	}
	if s.store != nil {
		if err := s.store.DeletePricingOverride(r.Context(), pat); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "delete_failed", "Failed to delete pricing override")
			return
		}
	}
	if s.recorder != nil && s.recorder.Pricer() != nil {
		s.recorder.Pricer().DeleteOverride(pat)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "model_pattern": strings.ToLower(pat)})
}

func (s *HTTPServer) handlePricingSync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	}
	s.cfgMu.RLock()
	ps := s.pricingSyncer
	s.cfgMu.RUnlock()

	if ps != nil && strings.TrimSpace(body.URL) == "" {
		status, err := ps.SyncOnce(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "sync_failed", "Pricing sync failed: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "sync": status})
		return
	}

	rawURL := strings.TrimSpace(body.URL)
	if rawURL == "" {
		if s.cfg != nil && s.cfg.PricingSyncURL != "" {
			rawURL = s.cfg.PricingSyncURL
		} else {
			rawURL = DefaultOpenRouterModelsURL
		}
	}
	rates, err := FetchOpenRouterPricing(r.Context(), rawURL, nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "sync_failed", "Pricing sync failed: "+err.Error())
		return
	}
	if s.recorder != nil && s.recorder.Pricer() != nil {
		s.recorder.Pricer().SetSyncedRates(rates)
	}
	resolved := rawURL
	if strings.EqualFold(resolved, "openrouter") {
		resolved = DefaultOpenRouterModelsURL
	}
	st := PricingSyncStatus{
		SyncedCount: len(rates),
		LastSyncTS:  time.Now().UTC().UnixMilli(),
		SourceURL:   resolved,
	}
	s.cfgMu.Lock()
	s.lastSyncStatus = st
	s.cfgMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "sync": st})
}

func (s *HTTPServer) handlePricingReprice(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ModelPattern string `json:"model_pattern"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	}
	if s.store == nil || s.recorder == nil || s.recorder.Pricer() == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "updated": 0})
		return
	}
	n, err := s.store.RepriceRequests(r.Context(), s.recorder.Pricer(), body.ModelPattern)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "reprice_failed", "Failed to reprice historical requests")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "updated": n})
}

func (s *HTTPServer) handleSystemDB(w http.ResponseWriter, r *http.Request) {
	retDays := config.DefaultTelemetryRetentionDays
	if s.cfg != nil {
		retDays = s.cfg.RetentionDays
	}
	stats := DBStats{RetentionDays: retDays}
	if s.store != nil {
		var err error
		stats, err = s.store.DBStats(r.Context(), retDays)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "stats_failed", "Failed to read database stats")
			return
		}
	}
	s.cfgMu.RLock()
	bm := s.backups
	s.cfgMu.RUnlock()
	var backupStatus BackupStatus
	if bm != nil {
		backupStatus = bm.Status()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":  stats,
		"backup": backupStatus,
	})
}

func (s *HTTPServer) handleSystemBackupCreate(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	bm := s.backups
	s.cfgMu.RUnlock()
	if bm == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "backup_unavailable", "Backup manager is not initialized")
		return
	}
	info, err := bm.RunBackup(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "backup_failed", "Failed to create SQLite backup")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"backup": info,
	})
}

func (s *HTTPServer) handleSystemBackupDownload(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	bm := s.backups
	s.cfgMu.RUnlock()
	if bm == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "Backup not found")
		return
	}
	name := r.PathValue("name")
	fullPath, err := bm.ResolveBackupPath(name)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "Backup not found")
		return
	}
	f, err := os.Open(fullPath)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "Backup not found")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "read_failed", "Failed to read backup")
		return
	}
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, stat.ModTime(), f)
}

func (s *HTTPServer) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	p := principalFromRequest(r)
	q := r.URL.Query()
	endMS, _ := strconv.ParseInt(q.Get("end"), 10, 64)
	apiKey := strings.TrimSpace(q.Get("api_key"))
	if p.Role == "viewer" {
		apiKey = p.APIKeyID
	}
	f := QueryFilter{
		Provider:     strings.TrimSpace(q.Get("provider")),
		Model:        strings.TrimSpace(q.Get("model")),
		AccountID:    strings.TrimSpace(q.Get("account")),
		APIKeyID:     apiKey,
		SessionKey:   strings.TrimSpace(q.Get("session_key")),
		StatusFilter: strings.TrimSpace(q.Get("status")),
		Search:       strings.TrimSpace(q.Get("q")),
	}
	recs, err := s.store.QueryExportRecords(r.Context(), q.Get("range"), endMS, f, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "export_failed", "Failed to export CSV")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"router-telemetry-%s.csv\"", now.Format("20060102-150405")))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{
		"id", "timestamp_utc", "model", "provider", "provider_kind", "account_id",
		"ingress", "upstream", "endpoint", "stream", "status", "error_class",
		"api_key_label", "client_name", "effort",
		"routing_ms", "connect_ms", "ttft_ms", "duration_ms",
		"input_tokens", "cache_read_tokens", "cache_write_tokens", "output_tokens", "reasoning_tokens", "cost_usd",
	})
	for _, rec := range recs {
		_ = cw.Write([]string{
			rec.ID,
			time.UnixMilli(rec.TS).UTC().Format(time.RFC3339),
			rec.Model,
			rec.Provider,
			rec.ProviderKind,
			rec.AccountID,
			rec.Ingress,
			rec.Upstream,
			rec.Endpoint,
			strconv.FormatBool(rec.Stream),
			strconv.Itoa(rec.Status),
			rec.ErrorClass,
			rec.APIKeyLabel,
			rec.ClientName,
			rec.Effort,
			strconv.FormatInt(rec.RoutingMS, 10),
			strconv.FormatInt(rec.ConnectMS, 10),
			strconv.FormatInt(rec.TTFTMS, 10),
			strconv.FormatInt(rec.DurationMS, 10),
			strconv.FormatInt(rec.InputTokens, 10),
			strconv.FormatInt(rec.CacheReadTokens, 10),
			strconv.FormatInt(rec.CacheWriteTokens, 10),
			strconv.FormatInt(rec.OutputTokens, 10),
			strconv.FormatInt(rec.ReasoningTokens, 10),
			strconv.FormatFloat(rec.CostUSD, 'f', 6, 64),
		})
	}
	cw.Flush()
}

func (s *HTTPServer) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "stream_unsupported", "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sub, unsub := s.recorder.Subscribe()
	defer unsub()

	sendEvent := func(event string, payload any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		flusher.Flush()
	}

	p := principalFromRequest(r)

	// Send immediate live stats snapshot (admin only; viewers see scoped events only).
	if p.Role == "admin" && s.recorder != nil {
		sendEvent("live", s.recorder.Live(time.Now().UTC()))
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case rec, ok := <-sub:
			if !ok {
				return
			}
			if p.Role == "viewer" && rec.APIKeyID != p.APIKeyID {
				continue
			}
			sendEvent("request", toRequestItemView(rec))
			if p.Role == "admin" && s.recorder != nil {
				sendEvent("live", s.recorder.Live(time.Now().UTC()))
			}
		case now := <-ticker.C:
			if p.Role == "admin" && s.recorder != nil {
				sendEvent("live", s.recorder.Live(now.UTC()))
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}
