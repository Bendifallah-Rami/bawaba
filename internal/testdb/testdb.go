// Package testdb gives each test its own PostgreSQL schema.
package testdb

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
)

// New returns a database with our tables and the data of seeds/dev.sql. It is a
// temporary schema of the real database, removed after the test. Without
// DATABASE_URL (or .env), the test is skipped.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		env, _ := godotenv.Read("../../.env")
		url = env["DATABASE_URL"]
	}
	if url == "" {
		t.Skip("DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal("DATABASE_URL is not valid") // the error could show the password
	}
	schema := fmt.Sprintf("bawaba_test_%d", rand.Uint64())
	config.MaxConns = 4 // tests run in parallel, and PostgreSQL accepts 100 connections
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error("cannot remove test schema:", err)
		}
		pool.Close()
	})

	files, err := filepath.Glob("../../migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatal("no migrations found", err)
	}
	script := "CREATE SCHEMA " + schema + ";"
	for _, file := range append(files, "../../seeds/dev.sql") {
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ := strings.Cut(string(sql), "-- +goose Down")
		script += up
	}
	if _, err := pool.Exec(t.Context(), script); err != nil {
		t.Fatal(err)
	}
	return pool
}
