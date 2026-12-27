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

	key, created, err := apikey.Create(ctx, pool, tenant, *limit)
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
