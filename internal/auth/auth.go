// Package auth checks the API key of each request.
package auth

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/apikey"
)

const lookupTimeout = 5 * time.Second

// A key is valid if it exists, is not revoked or expired, and its tenant is active.
const validKeyQuery = `
SELECT EXISTS (
    SELECT 1
    FROM api_keys k
    JOIN tenants t ON t.id = k.tenant_id
    WHERE k.key_hash = $1
      AND k.revoked_at IS NULL
      AND (k.expires_at IS NULL OR k.expires_at > now())
      AND t.status = 'active'
)`

// RequireKey calls next only if the request has a valid API key.
func RequireKey(pool *pgxpool.Pool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := bearerToken(r)
		if !ok {
			unauthorized(w)
			return
		}

		valid, err := isValid(r.Context(), pool, key)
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
		if !valid {
			unauthorized(w)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func isValid(ctx context.Context, pool *pgxpool.Pool, key string) (bool, error) {
	// This timeout covers only the lookup, not the answer that follows.
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()

	var valid bool
	err := pool.QueryRow(ctx, validKeyQuery, apikey.Hash(key)).Scan(&valid)
	return valid, err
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
