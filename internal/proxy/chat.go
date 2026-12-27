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
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/breaker"
	"github.com/Bendifallah-Rami/bawaba/internal/budget"
	"github.com/Bendifallah-Rami/bawaba/internal/cache"
	"github.com/Bendifallah-Rami/bawaba/internal/catalog"
	"github.com/Bendifallah-Rami/bawaba/internal/metrics"
	"github.com/Bendifallah-Rami/bawaba/internal/provider"
	"github.com/Bendifallah-Rami/bawaba/internal/usage"
)

const maxBodyBytes = 1 << 20 // 1 MB

var (
	// errClientGone means we could not write to the client.
	errClientGone = errors.New("client is gone")
	// errIncomplete means the model closed the stream too early.
	errIncomplete = errors.New("stream ended without [DONE]")
)

// errorEvent tells the client that its answer is not complete.
const errorEvent = `data: {"error":{"message":"the model stopped before the end of its answer","type":"model_error"}}` + "\n\n"

type chatHandler struct {
	Options
	breakers breaker.Group
	flights  cache.Flights
}

// Options is what the chat handler needs.
type Options struct {
	Pool      *pgxpool.Pool
	Budgets   *budget.Budgets
	Usage     *usage.Queue
	Cache     *cache.Cache
	Providers map[string]provider.Provider // by models.provider
}

// ChatHandler sends each chat request to a provider of its model, streams the
// answer back and saves what it used.
func ChatHandler(o Options) http.Handler {
	return &chatHandler{Options: o}
}

// job is a valid request, ready to be answered.
type job struct {
	id         uuid.UUID
	start      time.Time
	key        auth.Key
	req        chatRequest
	targets    []target
	candidates []budget.Candidate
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

	models, err := catalog.FindModels(r.Context(), h.Pool, req.model)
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
		p, ok := h.Providers[model.Provider]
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

	id := uuid.New()
	w.Header().Set("X-Request-Id", id.String())
	j := job{id: id, start: start, key: key, req: req, targets: targets, candidates: candidates}

	if req.cacheable() {
		h.answerOnce(w, r, j)
	} else {
		h.answer(w, r, j)
	}
}

// answerOnce asks the model only if nobody has the answer yet: not the cache,
// and not an identical request that is running right now.
func (h *chatHandler) answerOnce(w http.ResponseWriter, r *http.Request, j job) {
	identity, err := j.req.identity()
	if err != nil {
		slog.Error("cannot use cache", "error", err)
		h.answer(w, r, j)
		return
	}
	key := cache.Key(j.key.TenantID, identity)

	flight, leader := h.flights.Join(key)
	if !leader {
		select {
		case <-flight.Done:
		case <-r.Context().Done():
			return
		}
		if flight.Answer != nil {
			metrics.Cache.WithLabelValues("shared").Inc()
			sendCached(w, j, flight.Answer)
		} else {
			h.answer(w, r, j) // the leader failed or left, so we do not wait again
		}
		return
	}

	var answer *cache.Answer
	defer func() { h.flights.Finish(key, answer) }()

	answer, err = h.Cache.Get(r.Context(), key)
	if err != nil {
		slog.Error("cannot read cache", "error", err) // continue without it
	}
	if answer != nil {
		metrics.Cache.WithLabelValues("hit").Inc()
		sendCached(w, j, answer)
		return
	}
	metrics.Cache.WithLabelValues("miss").Inc()
	answer = h.answer(w, r, j)
	if answer != nil {
		if err := h.Cache.Set(r.Context(), key, answer); err != nil {
			slog.Error("cannot write cache", "error", err)
		}
	}
}

// sendCached costs nothing, so it needs no budget and saves no usage.
func sendCached(w http.ResponseWriter, j job, a *cache.Answer) {
	w.Header().Set("Content-Type", a.ContentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Bawaba-Cache", "hit")
	w.Write(a.Body)
	slog.Info("answered from cache", "request_id", j.id, "key_id", j.key.ID, "requested", j.req.model,
		"latency_ms", time.Since(j.start).Milliseconds())
}

// answer reserves the budget, asks the models and records the usage. It returns
// the answer if it can be cached, or nil.
func (h *chatHandler) answer(w http.ResponseWriter, r *http.Request, j job) *cache.Answer {
	reservation, err := h.Budgets.Reserve(r.Context(), j.id.String(), j.key.TenantID, j.candidates)
	if errors.Is(err, budget.ErrExceeded) {
		http.Error(w, "not enough budget left for the maximum cost of this request", http.StatusPaymentRequired)
		return nil
	}
	if err != nil {
		if r.Context().Err() != nil {
			return nil // the client left, nobody is waiting for an answer
		}
		// We cannot check the budget, so we refuse: this protects money.
		slog.Error("cannot check budget", "error", err)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return nil
	}

	res := h.forward(w, r, j)

	event := usage.Event{
		RequestID:    j.id,
		KeyID:        j.key.ID,
		ModelID:      res.model.ID,
		PriceID:      res.model.PriceID,
		InputTokens:  res.counts.Input,
		OutputTokens: res.counts.Output,
		Latency:      time.Since(j.start),
		Status:       res.status,
		FinishedAt:   time.Now(),
		Reservation:  reservation,
	}
	slog.Info("request finished", "request_id", j.id, "key_id", j.key.ID, "requested", j.req.model,
		"model", res.model.Name, "status", res.status, "input_tokens", res.counts.Input,
		"output_tokens", res.counts.Output, "estimated", res.estimated, "latency_ms", event.Latency.Milliseconds())
	h.Usage.Add(event)

	metrics.Answers.WithLabelValues(res.model.Name, res.status).Inc()
	metrics.Duration.WithLabelValues(res.model.Name).Observe(event.Latency.Seconds())
	metrics.Tokens.WithLabelValues(res.model.Name, "input").Add(float64(res.counts.Input))
	metrics.Tokens.WithLabelValues(res.model.Name, "output").Add(float64(res.counts.Output))

	if res.cutConnection {
		// The client got an error event, but some clients ignore those. A cut
		// connection cannot be ignored. Go's server handles this panic.
		panic(http.ErrAbortHandler)
	}
	return res.answer
}

// result says how the request ended.
type result struct {
	model         catalog.Model // the last model we tried
	status        string
	counts        tokenCounts
	estimated     bool
	cutConnection bool
	answer        *cache.Answer // nil if it cannot be cached
}

// forward tries the targets in order and sends the first good answer to the
// client. It switches only before anything was sent: later, the client would
// get two different answers glued together.
func (h *chatHandler) forward(w http.ResponseWriter, r *http.Request, j job) result {
	targets, req := j.targets, j.req
	for i, t := range targets {
		br := h.breakers.For(t.model.ID)
		if !br.Allow() {
			slog.Warn("model skipped, it failed too often", "model", t.model.Name)
			metrics.ModelSkips.WithLabelValues(t.model.Name).Inc()
			continue
		}

		// r.Context() is cancelled when the client disconnects, which also
		// cancels this call to the model.
		rep, err := call(r.Context(), t, req.stream)
		isLast := i == len(targets)-1
		if isLast && shouldRetry(rep, err) { // no other model left, so try again once
			if err == nil {
				rep.close()
			}
			pause(r.Context())
			rep, err = call(r.Context(), t, req.stream)
		}

		if err != nil && r.Context().Err() != nil {
			br.Release()
			var m meter
			counts, estimated := m.result(req.inputText)
			return result{model: t.model, status: usage.Cancelled, counts: counts, estimated: estimated}
		}

		failed := err != nil || shouldSwitch(rep.status)
		if failed {
			br.Failure()
			metrics.ModelFailures.WithLabelValues(t.model.Name).Inc()
		} else {
			br.Success()
		}
		if err == nil && (isLast || !failed) {
			defer rep.close()
			metrics.FirstByte.WithLabelValues(t.model.Name).Observe(time.Since(j.start).Seconds())
			res := send(w, r, rep, req)
			res.model = t.model
			return res
		}

		if err == nil {
			rep.close()
			err = fmt.Errorf("status %d", rep.status)
		}
		slog.Error("model call failed", "model", t.model.Name, "switching", !isLast, "error", err)
	}

	http.Error(w, "model is unreachable", http.StatusBadGateway)
	return result{model: targets[len(targets)-1].model, status: usage.Failed}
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

	var rec *recorder
	if req.cacheable() {
		rec = &recorder{}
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
		rec.add(rep.answer)
		res := finish(usage.Completed)
		res.answer = rec.result(rep.contentType)
		return res
	}

	err := stream(w, rep.stream, &m, rec, !req.wantsUsage)
	switch {
	case err == nil || m.done: // many clients leave as soon as they see [DONE]
		res := finish(usage.Completed)
		if m.done {
			res.answer = rec.result(rep.contentType)
		}
		return res
	case errors.Is(err, errClientGone) || r.Context().Err() != nil:
		return finish(usage.Cancelled)
	default:
		slog.Error("stream interrupted", "error", err)
		// The 200 status is already sent, so we say it inside the stream.
		io.WriteString(w, errorEvent)
		http.NewResponseController(w).Flush()
		res := finish(usage.Failed)
		res.cutConnection = true
		return res
	}
}

// stream copies SSE events from reader to w and flushes each one as it arrives.
// With hideCounts, it drops the token counts that the client did not ask for.
func stream(w http.ResponseWriter, reader *bufio.Reader, m *meter, rec *recorder, hideCounts bool) error {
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
			if readErr == io.EOF && !m.done {
				return errIncomplete // the last event may be cut, so we do not send it
			}
			if len(event) > 0 && !(countsOnly && hideCounts) {
				rec.add(event)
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
