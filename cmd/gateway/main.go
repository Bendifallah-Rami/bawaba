package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/Bendifallah-Rami/bawaba/internal/admin"
	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/budget"
	"github.com/Bendifallah-Rami/bawaba/internal/cache"
	"github.com/Bendifallah-Rami/bawaba/internal/database"
	"github.com/Bendifallah-Rami/bawaba/internal/metrics"
	"github.com/Bendifallah-Rami/bawaba/internal/provider"
	"github.com/Bendifallah-Rami/bawaba/internal/proxy"
	"github.com/Bendifallah-Rami/bawaba/internal/ratelimit"
	"github.com/Bendifallah-Rami/bawaba/internal/usage"
)

func main() {
	if err := run(); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	// .env is only for local development, so a missing file is fine.
	_ = godotenv.Load()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is not set")
	}
	modelURL := os.Getenv("MODEL_URL")
	if modelURL == "" {
		return errors.New("MODEL_URL is not set")
	}
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		return errors.New("REDIS_URL is not set")
	}

	// ctx is cancelled when you press Ctrl+C.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	slog.Info("connected to PostgreSQL")

	redisClient, err := database.ConnectRedis(ctx, redisURL)
	if err != nil {
		return err
	}
	defer redisClient.Close()
	slog.Info("connected to Redis")

	providers := map[string]provider.Provider{
		"fake": provider.NewOpenAI(modelURL, ""),
	}
	if url := os.Getenv("BACKUP_MODEL_URL"); url != "" {
		providers["fake-backup"] = provider.NewOpenAI(url, "")
	}
	if key := os.Getenv("GEMINI_API_KEY"); key != "" {
		providers["gemini"] = provider.NewOpenAI(provider.GeminiURL, key)
		slog.Info("Gemini is enabled")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	budgets := budget.New(pool, redisClient)
	queue := usage.NewQueue(pool, budgets)
	defer queue.Close() // runs before the connections above are closed

	chat := proxy.ChatHandler(proxy.Options{
		Pool:      pool,
		Budgets:   budgets,
		Usage:     queue,
		Cache:     cache.New(redisClient),
		Providers: providers,
	})
	mux.Handle("POST /v1/chat/completions", metrics.Count(auth.RequireKey(pool, ratelimit.Limit(redisClient, chat))))
	metrics.WatchQueue(queue.Len)

	// Without ADMIN_TOKEN, the admin pages do not exist.
	if token := os.Getenv("ADMIN_TOKEN"); token != "" {
		pages, err := admin.Handler(pool, token)
		if err != nil {
			return err
		}
		mux.Handle("/admin/", pages)
		slog.Info("dashboard is enabled", "url", "http://localhost:8080/admin/")
	}

	// Only programs on this machine can reach this address.
	internal := &http.Server{Addr: "127.0.0.1:6060", Handler: metrics.Handler(), ReadHeaderTimeout: 5 * time.Second}
	defer internal.Close()
	go func() {
		if err := internal.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("metrics are not available", "error", err)
		}
	}()

	server := &http.Server{
		Addr:              ":8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()
	slog.Info("gateway listening", "url", "http://localhost:8080")

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}
