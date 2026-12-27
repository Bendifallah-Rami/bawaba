package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Bendifallah-Rami/bawaba/internal/catalog"
	"github.com/Bendifallah-Rami/bawaba/internal/provider"
)

// Variables and not constants, only so that tests can shorten them.
var (
	firstByteTimeout = 30 * time.Second // a stream must start before this
	idleTimeout      = 60 * time.Second // longest silence in the middle of a stream
	answerTimeout    = 2 * time.Minute  // a full answer, without streaming
)

const retryPause = 200 * time.Millisecond

var errTooSlow = errors.New("model is too slow")

// target is a model that can answer the request.
type target struct {
	model    catalog.Model
	provider provider.Provider
	body     []byte
}

// reply is an answer that has started to arrive. The caller must call close.
type reply struct {
	status      int
	contentType string
	stream      *bufio.Reader // nil if this is not a stream
	answer      []byte        // the full answer if this is not a stream
	close       func()
}

// call asks one model and waits for the start of its answer.
func call(parent context.Context, t target, wantsStream bool) (*reply, error) {
	limit := answerTimeout
	if wantsStream {
		limit = firstByteTimeout
	}
	// The timer cancels the call. A normal context timeout would also cut a
	// long stream that works well, but this timer can be stopped and restarted.
	ctx, cancel := context.WithCancelCause(parent)
	timer := time.AfterFunc(limit, func() { cancel(errTooSlow) })

	resp, err := t.provider.Chat(ctx, t.body)
	if err != nil {
		timer.Stop()
		err = slowOr(ctx, err)
		cancel(nil)
		return nil, err
	}
	rep := &reply{status: resp.Status, contentType: resp.ContentType}
	rep.close = func() {
		timer.Stop()
		cancel(nil)
		resp.Body.Close()
	}

	if resp.Status == http.StatusOK && strings.HasPrefix(resp.ContentType, "text/event-stream") {
		// Wait for the first byte without consuming it. If the model fails
		// here, the client has received nothing, so we can still switch.
		rep.stream = bufio.NewReader(&idleReader{ctx: ctx, src: resp.Body, timer: timer})
		_, err = rep.stream.Peek(1)
	} else {
		// A normal answer arrives in one piece, so we read it completely.
		rep.answer, err = io.ReadAll(resp.Body)
		err = slowOr(ctx, err)
	}
	if err != nil {
		rep.close()
		return nil, fmt.Errorf("no answer: %w", err)
	}
	return rep, nil
}

// slowOr returns errTooSlow if our timer caused err.
func slowOr(ctx context.Context, err error) error {
	if err != nil && context.Cause(ctx) == errTooSlow {
		return errTooSlow
	}
	return err
}

// idleReader stops a stream that is silent for too long. The timer runs only
// while we wait for the model, so a slow client is not a problem.
type idleReader struct {
	ctx     context.Context
	src     io.Reader
	timer   *time.Timer
	started bool
}

func (r *idleReader) Read(p []byte) (int, error) {
	if r.started { // the first read still uses the first byte timeout
		r.timer.Reset(idleTimeout)
	}
	r.started = true

	n, err := r.src.Read(p)
	r.timer.Stop()
	if err != nil && err != io.EOF {
		err = slowOr(r.ctx, err)
	}
	return n, err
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

// shouldRetry reports whether the same model could work a moment later. After a
// timeout, the client has already waited long enough.
func shouldRetry(rep *reply, err error) bool {
	if err != nil {
		return !errors.Is(err, errTooSlow)
	}
	switch rep.status {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable:
		return true
	}
	return false
}

// pause waits a short random time, so that many failed requests do not all come
// back at the same moment. It stops early if the client leaves.
func pause(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(retryPause + rand.N(retryPause)):
	}
}
