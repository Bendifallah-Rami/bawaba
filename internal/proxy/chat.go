// Package proxy forwards client requests to the AI provider.
package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/budget"
	"github.com/Bendifallah-Rami/bawaba/internal/catalog"
	"github.com/Bendifallah-Rami/bawaba/internal/provider"
	"github.com/Bendifallah-Rami/bawaba/internal/usage"
)

const maxBodyBytes = 1 << 20 // 1 MB

// errClientGone means we could not write to the client.
var errClientGone = errors.New("client is gone")

type chatHandler struct {
	pool      *pgxpool.Pool
	budgets   *budget.Budgets
	providers map[string]provider.Provider
}

// ChatHandler sends each chat request to the provider of its model, streams the
// answer back and saves what it used. The key of providers is models.provider.
func ChatHandler(pool *pgxpool.Pool, budgets *budget.Budgets, providers map[string]provider.Provider) http.Handler {
	return &chatHandler{pool: pool, budgets: budgets, providers: providers}
}

func (h *chatHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	key, ok := auth.KeyFrom(r.Context())
	if !ok {
		// Only possible if this route is not behind auth.RequireKey.
		slog.Error("chat request without an API key")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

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

	req, err := parseRequest(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	model, err := catalog.FindModel(r.Context(), h.pool, req.model)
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

	chosen, ok := h.providers[model.Provider]
	if !ok {
		slog.Error("model has no configured provider", "model", req.model, "provider", model.Provider)
		http.Error(w, "model is not available", http.StatusServiceUnavailable)
		return
	}

	requestID := uuid.New()
	w.Header().Set("X-Request-Id", requestID.String())

	maxInput, maxOutput := req.maxTokens(model.ContextSize)
	reservation, err := h.budgets.Reserve(r.Context(), budget.Request{
		ID:        requestID.String(),
		TenantID:  key.TenantID,
		PriceID:   model.PriceID,
		MaxInput:  maxInput,
		MaxOutput: maxOutput,
	})
	if errors.Is(err, budget.ErrExceeded) {
		http.Error(w, "not enough budget left for the maximum cost of this request", http.StatusPaymentRequired)
		return
	}
	if err != nil {
		if r.Context().Err() != nil {
			return // the client left, nobody is waiting for an answer
		}
		// We cannot check the budget, so we refuse: this protects money.
		slog.Error("cannot check budget", "error", err)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	res := h.forward(w, r, chosen, req)

	event := usage.Event{
		RequestID:    requestID,
		KeyID:        key.ID,
		ModelID:      model.ID,
		PriceID:      model.PriceID,
		InputTokens:  res.counts.Input,
		OutputTokens: res.counts.Output,
		Latency:      time.Since(start),
		Status:       res.status,
	}
	log := slog.With("request_id", requestID, "key_id", key.ID, "model", req.model, "status", res.status,
		"input_tokens", res.counts.Input, "output_tokens", res.counts.Output, "estimated", res.estimated,
		"latency_ms", event.Latency.Milliseconds())

	cost, err := usage.Save(r.Context(), h.pool, event)
	if err != nil {
		// The real cost is unknown, so the reservation stays until it expires.
		log.Error("cannot save usage", "error", err)
	} else if err := h.budgets.Settle(r.Context(), reservation, cost); err != nil {
		log.Error("cannot settle budget", "cost_nano_usd", cost, "error", err)
	} else {
		log.Info("usage saved", "reserved_nano_usd", reservation.Amount, "cost_nano_usd", cost)
	}

	if res.cutConnection {
		// The 200 status is already sent, so the only way to signal the
		// failure is to cut the connection. Go's server handles this panic.
		panic(http.ErrAbortHandler)
	}
}

// result says how a call to the model ended.
type result struct {
	status        string
	counts        tokenCounts
	estimated     bool
	cutConnection bool
}

// forward sends the request to the provider and the answer to the client.
func (h *chatHandler) forward(w http.ResponseWriter, r *http.Request, p provider.Provider, req chatRequest) result {
	var m meter
	finish := func(status string) result {
		counts, estimated := m.result(req.inputText)
		return result{status: status, counts: counts, estimated: estimated}
	}
	// unreachable is for errors before anything was sent to the client.
	unreachable := func(err error) result {
		if r.Context().Err() != nil {
			return finish(usage.Cancelled)
		}
		slog.Error("model call failed", "error", err)
		http.Error(w, "model is unreachable", http.StatusBadGateway)
		return result{status: usage.Failed}
	}

	// r.Context() is cancelled when the client disconnects, which also
	// cancels this call to the model.
	resp, err := p.Chat(r.Context(), req.body)
	if err != nil {
		return unreachable(err)
	}
	defer resp.Body.Close()

	if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
		// Our key at the provider is wrong. If we passed this on, clients
		// would think that their Bawaba key is wrong.
		slog.Error("provider refused our API key", "status", resp.Status)
		http.Error(w, "model is not available", http.StatusBadGateway)
		return result{status: usage.Failed}
	}

	isStream := resp.Status == http.StatusOK && strings.HasPrefix(resp.ContentType, "text/event-stream")

	// A normal answer arrives in one piece, so we read it before replying.
	var answer []byte
	if !isStream {
		if answer, err = io.ReadAll(resp.Body); err != nil {
			return unreachable(err)
		}
	}

	w.Header().Set("Content-Type", resp.ContentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(resp.Status)

	if !isStream {
		w.Write(answer)
		if resp.Status != http.StatusOK {
			slog.Error("model returned an error", "status", resp.Status)
			return result{status: usage.Failed}
		}
		m.observe(answer)
		return finish(usage.Completed)
	}

	err = stream(w, resp.Body, &m, !req.wantsUsage)
	switch {
	case err == nil || m.done: // many clients leave as soon as they see [DONE]
		return finish(usage.Completed)
	case errors.Is(err, errClientGone) || r.Context().Err() != nil:
		return finish(usage.Cancelled)
	default:
		slog.Error("stream interrupted", "error", err)
		res := finish(usage.Failed)
		res.cutConnection = true
		return res
	}
}

// stream copies SSE events from src to w and flushes each one as it arrives.
// With hideCounts, it drops the token counts that the client did not ask for.
func stream(w http.ResponseWriter, src io.Reader, m *meter, hideCounts bool) error {
	rc := http.NewResponseController(w)
	reader := bufio.NewReader(src)
	var event []byte

	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		event = append(event, line...)

		// An empty line ends an event.
		if len(bytes.TrimSpace(line)) == 0 || readErr == io.EOF {
			countsOnly := m.observeEvent(event)
			if len(event) > 0 && !(countsOnly && hideCounts) {
				if _, err := w.Write(event); err != nil {
					return fmt.Errorf("%w: %w", errClientGone, err)
				}
				if err := rc.Flush(); err != nil {
					return fmt.Errorf("%w: %w", errClientGone, err)
				}
			}
			event = event[:0]
		}
		if readErr == io.EOF {
			return nil
		}
	}
}
