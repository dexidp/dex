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
	"strings"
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

// testUpdateRetries checks that update succeeds although its updater calls conflict,
// which commits a change to the same row while the update is still open.
func testUpdateRetries(t *testing.T, conflict func() error, update func(beforeWrite func()) error) {
	t.Helper()

	t.Run("one conflict", func(t *testing.T) {
		runs := 0
		err := update(func() {
			if runs++; runs == 1 {
				if err := conflict(); err != nil {
					t.Fatalf("concurrent update: %v", err)
				}
			}
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if runs != 2 {
			t.Errorf("expected the updater to run twice, ran %d times", runs)
		}
	})

	t.Run("conflict every time", func(t *testing.T) {
		runs := 0
		err := update(func() {
			runs++
			if err := conflict(); err != nil {
				t.Fatalf("concurrent update: %v", err)
			}
		})
		if !isSerializationFailure(err) {
			t.Errorf("expected a serialization failure, got %v", err)
		}
		if runs != maxTxRetries+1 {
			t.Errorf("expected %d runs, got %d", maxTxRetries+1, runs)
		}
	})
}

func TestPostgresUpdateRefreshTokenRetries(t *testing.T) {
	c := openTestPostgres(t)

	r := storage.RefreshToken{ID: storage.NewID(), Token: "0", ClientID: "client", ConnectorID: "connector"}
	if err := c.CreateRefresh(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.DeleteRefresh(context.Background(), r.ID) })

	testUpdateRetries(t, func() error {
		return c.UpdateRefreshToken(t.Context(), r.ID, func(old storage.RefreshToken) (storage.RefreshToken, error) {
			old.Nonce += "x"
			return old, nil
		})
	}, func(beforeWrite func()) error {
		return c.UpdateRefreshToken(t.Context(), r.ID, func(old storage.RefreshToken) (storage.RefreshToken, error) {
			beforeWrite()
			old.Token += "1"
			return old, nil
		})
	})

	// One update got through with its one conflict, the other never did.
	got, err := c.GetRefresh(t.Context(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("x", 1+maxTxRetries+1); got.Token != "01" || got.Nonce != want {
		t.Errorf("expected token %q and nonce %q, got %q and %q", "01", want, got.Token, got.Nonce)
	}
}

func TestPostgresUpdateOfflineSessionsRetries(t *testing.T) {
	c := openTestPostgres(t)

	s := storage.OfflineSessions{UserID: storage.NewID(), ConnID: "connector", Refresh: map[string]*storage.RefreshTokenRef{}}
	if err := c.CreateOfflineSessions(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.DeleteOfflineSessions(context.Background(), s.UserID, s.ConnID) })

	// Two clients of one user renew their refresh tokens at the same time.
	use := func(client string, beforeWrite func()) error {
		return c.UpdateOfflineSessions(t.Context(), s.UserID, s.ConnID, func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
			beforeWrite()
			old.Refresh[client] = &storage.RefreshTokenRef{ID: "id-" + client, ClientID: client}
			return old, nil
		})
	}
	testUpdateRetries(t, func() error {
		return use("one", func() {})
	}, func(beforeWrite func()) error {
		return use("two", beforeWrite)
	})

	got, err := c.GetOfflineSessions(t.Context(), s.UserID, s.ConnID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Refresh["one"] == nil || got.Refresh["two"] == nil {
		t.Errorf("expected the tokens of both clients, got %v", got.Refresh)
	}
}
