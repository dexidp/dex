//go:build cgo

package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/dexidp/dex/storage"
)

// runRetry returns how often a transaction that always fails with txErr was run.
func runRetry(t *testing.T, txErr error) (int, error) {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	flavor := flavorSQLite3
	flavor.retryable = isSerializationFailure
	c := &conn{db: db, flavor: &flavor, logger: slog.New(slog.DiscardHandler)}

	runs := 0
	err = c.execTxWithRetry(func(*trans) error {
		runs++
		return txErr
	})
	return runs, err
}

func TestExecTxWithRetry(t *testing.T) {
	serialization := fmt.Errorf("update: %w", &pq.Error{Code: "40001"})
	tests := []struct {
		name string
		err  error
		runs int
	}{
		{"success", nil, 1},
		{"wrapped serialization failure", serialization, maxTxRetries + 1},
		{"other postgres error", fmt.Errorf("update: %w", &pq.Error{Code: "23505"}), 1},
		{"updater error", errors.New("updater failed"), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runs, err := runRetry(t, tc.err)
			if !errors.Is(err, tc.err) {
				t.Errorf("expected error %v, got %v", tc.err, err)
			}
			if runs != tc.runs {
				t.Errorf("expected %d runs, got %d", tc.runs, runs)
			}
		})
	}
}

func openTestPostgres(t *testing.T) *conn {
	t.Helper()

	host := os.Getenv(testPostgresEnv)
	if host == "" {
		t.Skipf("test environment variable %q not set, skipping", testPostgresEnv)
	}
	port, err := strconv.ParseUint(getenv("DEX_POSTGRES_PORT", "5432"), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Postgres{
		NetworkDB: NetworkDB{
			Database: getenv("DEX_POSTGRES_DATABASE", "postgres"),
			User:     getenv("DEX_POSTGRES_USER", "postgres"),
			Password: getenv("DEX_POSTGRES_PASSWORD", "postgres"),
			Host:     host,
			Port:     uint16(port),
		},
		SSL: SSL{Mode: pgSSLDisable},
	}
	c, err := cfg.open(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func createAuthRequest(t *testing.T, c *conn) string {
	t.Helper()

	a := storage.AuthRequest{ID: storage.NewID(), ClientID: "client", Expiry: time.Now().Add(time.Hour)}
	if err := c.CreateAuthRequest(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.DeleteAuthRequest(context.Background(), a.ID) })
	return a.ID
}

func TestPostgresUpdateAuthRequestRetries(t *testing.T) {
	c := openTestPostgres(t)

	// conflict commits a change to the same row while another update of it is open.
	conflict := func(t *testing.T, id string) {
		t.Helper()
		err := c.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.Nonce += "x"
			return a, nil
		})
		if err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
	}

	t.Run("one conflict", func(t *testing.T) {
		id := createAuthRequest(t, c)

		runs := 0
		err := c.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			if runs++; runs == 1 {
				conflict(t, id)
			}
			a.State = "updated"
			return a, nil
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if runs != 2 {
			t.Errorf("expected the updater to run twice, ran %d times", runs)
		}

		got, err := c.GetAuthRequest(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != "updated" || got.Nonce != "x" {
			t.Errorf("expected both changes, got state %q and nonce %q", got.State, got.Nonce)
		}
	})

	t.Run("conflict every time", func(t *testing.T) {
		id := createAuthRequest(t, c)

		runs := 0
		err := c.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			runs++
			conflict(t, id)
			return a, nil
		})
		if !isSerializationFailure(err) {
			t.Errorf("expected a serialization failure, got %v", err)
		}
		if runs != maxTxRetries+1 {
			t.Errorf("expected %d runs, got %d", maxTxRetries+1, runs)
		}
	})
}
