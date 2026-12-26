// Package auth checks the API key of each request.
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/apikey"
)

const lookupTimeout = 5 * time.Second

// A key is valid if it exists, is not revoked or expired, and its tenant is active.
const validKeyQuery = `
SELECT k.id
FROM api_keys k
JOIN tenants t ON t.id = k.tenant_id
WHERE k.key_hash = $1
  AND k.revoked_at IS NULL
  AND (k.expires_at IS NULL OR k.expires_at > now())
  AND t.status = 'active'`

// contextKey is private, so no other package can read or replace our value.
type contextKey struct{}

// KeyID returns the ID of the API key that RequireKey accepted.
func KeyID(ctx context.Context) (int64, bool) {
	id, ok := ctx.Value(contextKey{}).(int64)
	return id, ok
}

// RequireKey calls next only if the request has a valid API key.
func RequireKey(pool *pgxpool.Pool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := bearerToken(r)
		if !ok {
			unauthorized(w)
			return
		}

		id, err := findKey(r.Context(), pool, key)
		if errors.Is(err, pgx.ErrNoRows) {
			unauthorized(w)
			return
		}
		if err != nil {
			if r.Context().Err() != nil {
				return // the client left, nobody is waiting for an answer
			}
			// We cannot check the key, so we refuse. This is our fault, not
			// the client's, so it is a 503 and not a 401.
			slog.Error("cannot check API key", "error", err)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}

		// The new context is a child of the request's, so it is still
		// cancelled when the client leaves.
		ctx := context.WithValue(r.Context(), contextKey{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// findKey returns the ID of a valid key, or pgx.ErrNoRows.
func findKey(ctx context.Context, pool *pgxpool.Pool, key string) (int64, error) {
	// This timeout covers only the lookup, not the answer that follows.
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	var id int64
	err := pool.QueryRow(ctx, validKeyQuery, apikey.Hash(key)).Scan(&id)
	return id, err
}

// bearerToken reads the key from "Authorization: Bearer <key>".
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	return token, strings.EqualFold(scheme, "Bearer") && token != ""
}

// unauthorized sends the same message in every case, so a caller cannot learn
// whether a key exists but is revoked or expired.
func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "missing or invalid API key", http.StatusUnauthorized)
}
