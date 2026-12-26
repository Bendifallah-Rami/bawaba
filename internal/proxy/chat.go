// Package proxy forwards client requests to the AI provider.
package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/catalog"
)

const (
	maxBodyBytes  = 1 << 20 // 1 MB
	headerTimeout = 2 * time.Minute
)

// ChatHandler forwards chat requests to modelURL and streams the answer back.
func ChatHandler(pool *pgxpool.Pool, modelURL string) http.Handler {
	// This limits only the wait for the response headers. We do not set
	// http.Client.Timeout, because it would also cut long answers.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	client := &http.Client{Transport: transport}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request body is too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "cannot read request body", http.StatusBadRequest)
			return
		}

		keyID, ok := auth.KeyID(r.Context())
		if !ok {
			// Only possible if this route is not behind auth.RequireKey.
			slog.Error("chat request without an API key ID")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		name, err := modelName(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		model, err := catalog.FindModel(r.Context(), pool, name)
		if errors.Is(err, catalog.ErrUnknownModel) {
			http.Error(w, "unknown model", http.StatusNotFound)
			return
		}
		if err != nil {
			if r.Context().Err() != nil {
				return // the client left, nobody is waiting for an answer
			}
			slog.Error("cannot find model", "error", err)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		slog.Info("chat request", "key_id", keyID, "model_id", model.ID, "price_id", model.PriceID)

		// r.Context() is cancelled when the client disconnects, which also
		// cancels this call to the model.
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, modelURL, bytes.NewReader(body))
		if err != nil {
			slog.Error("cannot create model request", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// Client headers are not copied: its Authorization header holds a
		// Bawaba key, which the provider must never see.
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			if r.Context().Err() != nil {
				slog.Info("client left before the answer started")
				return
			}
			slog.Error("model call failed", "error", err)
			http.Error(w, "model is unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(resp.StatusCode)

		if err := stream(w, resp.Body); err != nil {
			if r.Context().Err() != nil {
				slog.Info("client left, model call cancelled")
				return
			}
			slog.Error("stream interrupted", "error", err)
			// The 200 status is already sent, so the only way to signal the
			// failure is to cut the connection. Go's server handles this panic.
			panic(http.ErrAbortHandler)
		}
	})
}

// modelName reads the "model" field of a chat request.
func modelName(body []byte) (string, error) {
	// A map matches "model" exactly. A struct would also accept "MODEL", so a
	// client could send both, use one model and be billed for the other.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", errors.New("invalid JSON body")
	}
	var name string
	if err := json.Unmarshal(fields["model"], &name); err != nil || name == "" {
		return "", errors.New("the model field is missing or invalid")
	}
	return name, nil
}

// stream copies src to w and flushes each chunk as soon as it arrives.
func stream(w http.ResponseWriter, src io.Reader) error {
	rc := http.NewResponseController(w)
	buf := make([]byte, 4096)

	for {
		// Read can return data and an error together, so handle data first.
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			if err := rc.Flush(); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
