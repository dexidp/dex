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

	runs := 0
	err := newRetryConn(t).execTxWithRetry(t.Context(), func(*trans) error {
		runs++
		return txErr
	})
	return runs, err
}

func newRetryConn(t *testing.T) *conn {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	flavor := flavorSQLite3
	flavor.retryable = isSerializationFailure
	return &conn{db: db, flavor: &flavor, logger: slog.New(slog.DiscardHandler)}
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

func TestExecTxWithRetryStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	runs := 0
	err := newRetryConn(t).execTxWithRetry(ctx, func(*trans) error {
		runs++
		cancel()
		return &pq.Error{Code: "40001"}
	})
	if !errors.Is(err, context.Canceled) || !isSerializationFailure(err) {
		t.Errorf("expected the cancellation and the last failure, got %v", err)
	}
	if runs != 1 {
		t.Errorf("expected 1 run, got %d", runs)
	}
}

type failingScanner struct{ err error }

func (s failingScanner) Scan(...any) error { return s.err }

// The read at the start of an update can fail with a conflict too.
func TestScanErrorsAreRetryable(t *testing.T) {
	s := failingScanner{&pq.Error{Code: "40001"}}
	scans := map[string]func() error{
		"client":        func() error { _, err := scanClient(s); return err },
		"password":      func() error { _, err := scanPassword(s); return err },
		"user identity": func() error { _, err := scanUserIdentity(s); return err },
		"auth session":  func() error { _, err := scanAuthSession(s); return err },
		"connector":     func() error { _, err := scanConnector(s); return err },
	}
	for name, scan := range scans {
		t.Run(name, func(t *testing.T) {
			if err := scan(); !isSerializationFailure(err) {
				t.Errorf("expected a serialization failure, got %v", err)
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

// TestPostgresUpdatesRetry commits a change to one field while an update of
// another field is open, and expects the retry to keep both.
func TestPostgresUpdatesRetry(t *testing.T) {
	c := openTestPostgres(t)
	expiry := time.Now().Add(time.Hour)

	// change gets pointers to two text fields of the object.
	type change func(a, b *string)

	tests := []struct {
		name   string
		create func(ctx context.Context, id string) error
		remove func(ctx context.Context, id string) error
		update func(ctx context.Context, id string, fn change) error
	}{
		{
			name: "client",
			create: func(ctx context.Context, id string) error {
				return c.CreateClient(ctx, storage.Client{ID: id})
			},
			remove: c.DeleteClient,
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdateClient(ctx, id, func(old storage.Client) (storage.Client, error) {
					fn(&old.Name, &old.Secret)
					return old, nil
				})
			},
		},
		{
			name: "password",
			create: func(ctx context.Context, id string) error {
				return c.CreatePassword(ctx, storage.Password{Email: id, Hash: []byte("hash")})
			},
			remove: c.DeletePassword,
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdatePassword(ctx, id, func(old storage.Password) (storage.Password, error) {
					fn(&old.Name, &old.Username)
					return old, nil
				})
			},
		},
		{
			name: "user identity",
			create: func(ctx context.Context, id string) error {
				return c.CreateUserIdentity(ctx, storage.UserIdentity{UserID: id, ConnectorID: "mock"})
			},
			remove: func(ctx context.Context, id string) error {
				return c.DeleteUserIdentity(ctx, id, "mock")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdateUserIdentity(ctx, id, "mock", func(old storage.UserIdentity) (storage.UserIdentity, error) {
					fn(&old.Claims.Username, &old.Claims.Email)
					return old, nil
				})
			},
		},
		{
			name: "auth session",
			create: func(ctx context.Context, id string) error {
				return c.CreateAuthSession(ctx, storage.AuthSession{ID: id, AbsoluteExpiry: expiry, IdleExpiry: expiry})
			},
			remove: c.DeleteAuthSession,
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdateAuthSession(ctx, id, func(old storage.AuthSession) (storage.AuthSession, error) {
					fn(&old.IPAddress, &old.UserAgent)
					return old, nil
				})
			},
		},
		{
			name: "connector",
			create: func(ctx context.Context, id string) error {
				return c.CreateConnector(ctx, storage.Connector{ID: id})
			},
			remove: c.DeleteConnector,
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdateConnector(ctx, id, func(old storage.Connector) (storage.Connector, error) {
					fn(&old.Name, &old.Type)
					return old, nil
				})
			},
		},
		{
			name: "device token",
			create: func(ctx context.Context, id string) error {
				return c.CreateDeviceToken(ctx, storage.DeviceToken{DeviceCode: id, Expiry: expiry})
			},
			remove: c.DeleteDeviceToken,
			update: func(ctx context.Context, id string, fn change) error {
				return c.UpdateDeviceToken(ctx, id, func(old storage.DeviceToken) (storage.DeviceToken, error) {
					fn(&old.Status, &old.Token)
					return old, nil
				})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id := storage.NewID()
			if err := tc.create(ctx, id); err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { tc.remove(context.Background(), id) })

			runs := 0
			err := tc.update(ctx, id, func(a, _ *string) {
				if runs++; runs == 1 {
					if err := tc.update(ctx, id, func(_, b *string) { *b = "concurrent" }); err != nil {
						t.Errorf("concurrent update: %v", err)
					}
				}
				*a = "updated"
			})
			if err != nil {
				t.Fatalf("update: %v", err)
			}
			if runs != 2 {
				t.Errorf("expected the updater to run twice, ran %d times", runs)
			}

			err = tc.update(ctx, id, func(a, b *string) {
				if *a != "updated" || *b != "concurrent" {
					t.Errorf("expected both changes, got %q and %q", *a, *b)
				}
			})
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
		})
	}
}
