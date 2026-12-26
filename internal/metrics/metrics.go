// Package metrics counts what the gateway does, for Prometheus.
//
// Labels hold only model names and fixed words. A label per tenant or per key
// would create a new time series for each client; that detail is in PostgreSQL.
package metrics

import (
	"net/http"
	"net/http/pprof"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// From 1 ms (cache) to about 2 minutes (long answers).
var seconds = prometheus.ExponentialBuckets(0.001, 2.5, 14)

var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_http_requests_total", Help: "Chat requests by HTTP status, refused ones included.",
	}, []string{"code"})
	activeRequests = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "bawaba_active_requests", Help: "Chat requests running now.",
	})

	Answers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_answers_total", Help: "Requests sent to a model, by final status.",
	}, []string{"model", "status"})
	ModelFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_model_failures_total", Help: "Failed calls that made us try something else or give up.",
	}, []string{"model"})
	ModelSkips = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_model_skips_total", Help: "Calls avoided by the circuit breaker.",
	}, []string{"model"})
	FirstByte = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "bawaba_first_byte_seconds", Help: "Time until the answer starts.", Buckets: seconds,
	}, []string{"model"})
	Duration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "bawaba_answer_seconds", Help: "Time until the answer ends.", Buckets: seconds,
	}, []string{"model"})
	Tokens = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_tokens_total", Help: "Tokens used, by direction (input or output).",
	}, []string{"model", "direction"})
	Cache = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bawaba_cache_total", Help: "Cacheable requests: hit, shared with a running request, or miss.",
	}, []string{"result"})
)

// WatchQueue reports the number of usage events that wait to be saved.
func WatchQueue(length func() int) {
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "bawaba_usage_queue_length", Help: "Usage events waiting to be saved.",
	}, func() float64 { return float64(length()) })
}

// Count measures every request to next, also those refused by a middleware.
func Count(next http.Handler) http.Handler {
	return promhttp.InstrumentHandlerInFlight(activeRequests, promhttp.InstrumentHandlerCounter(httpRequests, next))
}

// Handler serves the metrics and the Go profiler. It must not be public: a
// profile shows internal details and costs CPU time.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	return mux
}
