// Package proxy forwards client requests to the AI provider.
package proxy

import (
	"bufio"
	"bytes"
	"context"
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

// ChatHandler sends each chat request to a provider of its model, streams the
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

	models, err := catalog.FindModels(r.Context(), h.pool, req.model)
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

	var targets []target
	var candidates []budget.Candidate
	for _, model := range models {
		p, ok := h.providers[model.Provider]
		if !ok {
			slog.Error("model has no configured provider", "model", model.Name, "provider", model.Provider)
			continue
		}
		body, err := req.bodyFor(model.Name)
		if err != nil {
			slog.Error("cannot create model request", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		maxInput, maxOutput := req.maxTokens(body, model.ContextSize)
		targets = append(targets, target{model: model, provider: p, body: body})
		candidates = append(candidates, budget.Candidate{PriceID: model.PriceID, MaxInput: maxInput, MaxOutput: maxOutput})
	}
	if len(targets) == 0 {
		http.Error(w, "model is not available", http.StatusServiceUnavailable)
		return
	}

	requestID := uuid.New()
	w.Header().Set("X-Request-Id", requestID.String())

	reservation, err := h.budgets.Reserve(r.Context(), requestID.String(), key.TenantID, candidates)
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

	res := h.forward(w, r, targets, req)

	event := usage.Event{
		RequestID:    requestID,
		KeyID:        key.ID,
		ModelID:      res.model.ID,
		PriceID:      res.model.PriceID,
		InputTokens:  res.counts.Input,
		OutputTokens: res.counts.Output,
		Latency:      time.Since(start),
		Status:       res.status,
	}
	log := slog.With("request_id", requestID, "key_id", key.ID, "requested", req.model, "model", res.model.Name, "status", res.status,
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

// target is a model that can answer the request.
type target struct {
	model    catalog.Model
	provider provider.Provider
	body     []byte
}

// result says how the request ended.
type result struct {
	model         catalog.Model // the last model we tried
	status        string
	counts        tokenCounts
	estimated     bool
	cutConnection bool
}

// forward tries the targets in order and sends the first good answer to the
// client. It switches only before anything was sent: later, the client would
// get two different answers glued together.
func (h *chatHandler) forward(w http.ResponseWriter, r *http.Request, targets []target, req chatRequest) result {
	for i, t := range targets {
		// r.Context() is cancelled when the client disconnects, which also
		// cancels this call to the model.
		rep, err := call(r.Context(), t)
		if err != nil && r.Context().Err() != nil {
			var m meter
			counts, estimated := m.result(req.inputText)
			return result{model: t.model, status: usage.Cancelled, counts: counts, estimated: estimated}
		}

		isLast := i == len(targets)-1
		if err == nil && (isLast || !shouldSwitch(rep.status)) {
			defer rep.body.Close()
			res := send(w, r, rep, req)
			res.model = t.model
			return res
		}

		if err == nil {
			rep.body.Close()
			err = fmt.Errorf("status %d", rep.status)
		}
		slog.Error("model call failed", "model", t.model.Name, "switching", !isLast, "error", err)
	}

	http.Error(w, "model is unreachable", http.StatusBadGateway)
	return result{model: targets[len(targets)-1].model, status: usage.Failed}
}

// shouldSwitch reports whether another model could do better. A 400 means that
// the request itself is wrong, so every model would refuse it.
func shouldSwitch(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, // our key is wrong
		http.StatusNotFound, // the provider does not know this model
		http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return status >= 500
}

// reply is an answer that has started to arrive.
type reply struct {
	status      int
	contentType string
	stream      *bufio.Reader // nil if this is not a stream
	answer      []byte        // the full answer if this is not a stream
	body        io.Closer
}

// call asks one model and waits for the start of its answer.
func call(ctx context.Context, t target) (*reply, error) {
	resp, err := t.provider.Chat(ctx, t.body)
	if err != nil {
		return nil, err
	}
	rep := &reply{status: resp.Status, contentType: resp.ContentType, body: resp.Body}

	if resp.Status == http.StatusOK && strings.HasPrefix(resp.ContentType, "text/event-stream") {
		// Wait for the first byte without consuming it. If the model fails
		// here, the client has received nothing, so we can still switch.
		rep.stream = bufio.NewReader(resp.Body)
		_, err = rep.stream.Peek(1)
	} else {
		// A normal answer arrives in one piece, so we read it completely.
		rep.answer, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("no answer: %w", err)
	}
	return rep, nil
}

// send copies the answer to the client and counts what it used.
func send(w http.ResponseWriter, r *http.Request, rep *reply, req chatRequest) result {
	if rep.status == http.StatusUnauthorized || rep.status == http.StatusForbidden {
		// Our key at the provider is wrong. If we passed this on, clients
		// would think that their Bawaba key is wrong.
		slog.Error("provider refused our API key", "status", rep.status)
		http.Error(w, "model is not available", http.StatusBadGateway)
		return result{status: usage.Failed}
	}

	var m meter
	finish := func(status string) result {
		counts, estimated := m.result(req.inputText)
		return result{status: status, counts: counts, estimated: estimated}
	}

	w.Header().Set("Content-Type", rep.contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(rep.status)

	if rep.stream == nil {
		w.Write(rep.answer)
		if rep.status != http.StatusOK {
			slog.Error("model returned an error", "status", rep.status)
			return result{status: usage.Failed}
		}
		m.observe(rep.answer)
		return finish(usage.Completed)
	}

	err := stream(w, rep.stream, &m, !req.wantsUsage)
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

// stream copies SSE events from reader to w and flushes each one as it arrives.
// With hideCounts, it drops the token counts that the client did not ask for.
func stream(w http.ResponseWriter, reader *bufio.Reader, m *meter, hideCounts bool) error {
	rc := http.NewResponseController(w)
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
