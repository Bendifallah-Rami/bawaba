// Command createkey creates an API key for a tenant and shows it once.
//
// Usage: go run ./cmd/createkey -tenant acme -limit 60
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/joho/godotenv"

	"github.com/Bendifallah-Rami/bawaba/internal/apikey"
	"github.com/Bendifallah-Rami/bawaba/internal/database"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	tenantFlag := flag.String("tenant", "", "tenant name (created if it does not exist)")
	limit := flag.Int("limit", 60, "maximum requests per minute, 0 = no limit")
	flag.Parse()

	tenant := strings.TrimSpace(*tenantFlag)
	if tenant == "" {
		return errors.New("tenant name is missing, use: -tenant acme")
	}

	if *limit < 0 {
		return errors.New("limit cannot be negative")
	}

	_ = godotenv.Load()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := database.Connect(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	key := apikey.New()
	var created bool

	// One transaction: if saving the key fails, a new tenant is not kept either.
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		created, err = saveKey(ctx, tx, tenant, apikey.Hash(key), *limit)
		return err
	})
	if err != nil {
		return err
	}

	// Show the key only now, once we know it is saved.
	if created {
		fmt.Printf("New tenant %q created.\n", tenant)
	}
	fmt.Printf("API key for %q:\n\n  %s\n\n", tenant, key)
	fmt.Println("Copy it now: only its hash is stored, so it cannot be shown again.")
	return nil
}

// saveKey stores the key hash, creating the tenant first if needed.
// It reports whether the tenant is new.
func saveKey(ctx context.Context, tx pgx.Tx, tenant string, hash []byte, limit int) (created bool, err error) {
	tag, err := tx.Exec(ctx,
		`INSERT INTO tenants (name) VALUES ($1) ON CONFLICT (name) DO NOTHING`, tenant)
	if err != nil {
		return false, fmt.Errorf("cannot create tenant: %w", err)
	}

	var id int64
	var status string
	err = tx.QueryRow(ctx, `SELECT id, status FROM tenants WHERE name = $1`, tenant).Scan(&id, &status)
	if err != nil {
		return false, fmt.Errorf("cannot read tenant: %w", err)
	}
	if status != "active" {
		return false, fmt.Errorf("tenant %q is %s", tenant, status)
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO api_keys (tenant_id, key_hash, rate_limit_per_minute) VALUES ($1, $2, NULLIF($3::int, 0))`,
		id, hash, limit)
	if err != nil {
		return false, fmt.Errorf("cannot save key: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
