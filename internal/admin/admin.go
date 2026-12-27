// Package admin is the API and the dashboard for the people who run Bawaba.
package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/apikey"
)

const (
	minTokenLength = 16
	queryTimeout   = 10 * time.Second
	maxBodyBytes   = 10 << 10
)

// The page is part of the program, so there is nothing else to install.
//
//go:embed web
var webFiles embed.FS

type handler struct {
	pool *pgxpool.Pool
}

// Handler serves everything under /admin/. The page itself is public but holds
// no data; every API call needs the token.
func Handler(pool *pgxpool.Pool, token string) (http.Handler, error) {
	if len(token) < minTokenLength {
		return nil, errors.New("ADMIN_TOKEN must have at least 16 characters")
	}
	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}

	h := &handler{pool: pool}
	api := http.NewServeMux()
	api.HandleFunc("GET /admin/api/usage", h.usage)
	api.HandleFunc("GET /admin/api/keys", h.keys)
	api.HandleFunc("POST /admin/api/keys", h.createKey)
	api.HandleFunc("DELETE /admin/api/keys/{id}", h.revokeKey)
	api.HandleFunc("PUT /admin/api/tenants/{id}/budget", h.setBudget)

	mux := http.NewServeMux()
	mux.Handle("/admin/api/", requireToken(token, api))
	mux.Handle("/admin/", http.StripPrefix("/admin/", http.FileServerFS(web)))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only our own files may run, and no other site may show the page.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	}), nil
}

// requireToken compares hashes, in a time that does not depend on how much of
// the token is right. Otherwise an attacker could guess it piece by piece.
func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(given))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "missing or invalid admin token", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *handler) usage(w http.ResponseWriter, r *http.Request) {
	month := time.Now().UTC()
	if text := r.URL.Query().Get("month"); text != "" {
		var err error
		if month, err = time.Parse("2006-01", text); err != nil {
			http.Error(w, "month must look like 2026-12", http.StatusBadRequest)
			return
		}
	}
	report, err := readReport(r.Context(), h.pool, month)
	if err != nil {
		fail(w, "cannot read usage", err)
		return
	}
	sendJSON(w, http.StatusOK, report)
}

func (h *handler) keys(w http.ResponseWriter, r *http.Request) {
	keys, err := readKeys(r.Context(), h.pool)
	if err != nil {
		fail(w, "cannot read keys", err)
		return
	}
	sendJSON(w, http.StatusOK, keys)
}

func (h *handler) createKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tenant         string `json:"tenant"`
		LimitPerMinute int    `json:"limit_per_minute"` // 0 = no limit
	}
	if !readJSON(w, r, &body) {
		return
	}
	body.Tenant = strings.TrimSpace(body.Tenant)
	if body.Tenant == "" || utf8.RuneCountInString(body.Tenant) > 100 {
		http.Error(w, "tenant must have 1 to 100 characters", http.StatusBadRequest)
		return
	}
	if body.LimitPerMinute < 0 || body.LimitPerMinute > 1_000_000 {
		http.Error(w, "limit_per_minute must be between 0 and 1000000", http.StatusBadRequest)
		return
	}

	key, _, err := apikey.Create(r.Context(), h.pool, body.Tenant, body.LimitPerMinute)
	if errors.Is(err, apikey.ErrNotActive) {
		http.Error(w, "tenant is not active", http.StatusConflict)
		return
	}
	if err != nil {
		fail(w, "cannot create key", err)
		return
	}
	slog.Info("admin created a key", "tenant", body.Tenant)
	sendJSON(w, http.StatusCreated, map[string]string{"key": key})
}

// revokeKey stops a key at once: the gateway reads it from PostgreSQL on every
// request. The row stays, because old usage points to it.
func (h *handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	tag, err := h.pool.Exec(r.Context(), `UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		fail(w, "cannot revoke key", err)
		return
	}
	if tag.RowsAffected() == 0 {
		http.Error(w, "no active key with this ID", http.StatusNotFound)
		return
	}
	slog.Info("admin revoked a key", "key_id", id)
	w.WriteHeader(http.StatusNoContent)
}

// Money stays text until PostgreSQL reads it as NUMERIC, so it is never rounded.
var moneyFormat = regexp.MustCompile(`^\d{1,8}(\.\d{1,6})?$`)

// setBudget changes the monthly limit, or removes it if the value is null. It
// works from the next request, because Reserve reads the limit every time.
func (h *handler) setBudget(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body map[string]*string
	if !readJSON(w, r, &body) {
		return
	}
	limit, ok := body["monthly_limit_usd"]
	if !ok || len(body) != 1 { // a typing mistake must not remove the budget
		http.Error(w, "monthly_limit_usd is missing", http.StatusBadRequest)
		return
	}

	var err error
	if limit == nil {
		_, err = h.pool.Exec(r.Context(), `DELETE FROM budgets WHERE tenant_id = $1`, id)
	} else {
		if !moneyFormat.MatchString(*limit) || strings.Trim(*limit, "0.") == "" {
			http.Error(w, `monthly_limit_usd must be an amount above 0, for example "10.50"`, http.StatusBadRequest)
			return
		}
		_, err = h.pool.Exec(r.Context(), `
			INSERT INTO budgets (tenant_id, monthly_limit_usd) VALUES ($1, $2::text::numeric)
			ON CONFLICT (tenant_id) DO UPDATE SET monthly_limit_usd = EXCLUDED.monthly_limit_usd`, id, *limit)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" { // foreign key
		http.Error(w, "unknown tenant", http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, "cannot change budget", err)
		return
	}
	slog.Info("admin changed a budget", "tenant_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid ID", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	decoder.DisallowUnknownFields() // so a typing mistake is not ignored
	if err := decoder.Decode(value); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("cannot send admin answer", "error", err)
	}
}

func fail(w http.ResponseWriter, message string, err error) {
	slog.Error(message, "error", err)
	http.Error(w, message, http.StatusServiceUnavailable)
}
