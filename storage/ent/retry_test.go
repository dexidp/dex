//go:build cgo

package ent

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"github.com/dexidp/dex/storage"
)

func openRetryPostgres(t *testing.T) storage.Storage {
	t.Helper()

	host := os.Getenv(PostgresEntHostEnv)
	if host == "" {
		t.Skipf("test environment variable %s not set, skipping", PostgresEntHostEnv)
	}

	port := uint64(5432)
	if rawPort := os.Getenv(PostgresEntPortEnv); rawPort != "" {
		var err error
		port, err = strconv.ParseUint(rawPort, 10, 32)
		if err != nil {
			t.Fatalf("invalid postgres port %q: %s", rawPort, err)
		}
	}

	s := newPostgresStorage(t, host, port)
	t.Cleanup(func() { s.Close() })
	return s
}

func openRetryMySQL(t *testing.T) storage.Storage {
	t.Helper()

	host := os.Getenv(MySQLEntHostEnv)
	if host == "" {
		t.Skipf("test environment variable %s not set, skipping", MySQLEntHostEnv)
	}

	port := uint64(3306)
	if rawPort := os.Getenv(MySQLEntPortEnv); rawPort != "" {
		var err error
		port, err = strconv.ParseUint(rawPort, 10, 32)
		if err != nil {
			t.Fatalf("invalid mysql port %q: %s", rawPort, err)
		}
	}

	s := newMySQLStorage(t, host, port)
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPostgresUpdateAuthRequestRetries(t *testing.T) {
	testUpdateAuthRequestRetries(t, openRetryPostgres(t))
}

func TestMySQLUpdateAuthRequestRetries(t *testing.T) {
	s := openRetryMySQL(t)

	id := storage.NewID()
	a := storage.AuthRequest{ID: id, ClientID: "client", HMACKey: []byte("hmac"), Expiry: time.Now().Add(time.Hour)}
	if err := s.CreateAuthRequest(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DeleteAuthRequest(context.Background(), id) })

	errCh := make(chan error, 2)
	go func() {
		errCh <- s.UpdateAuthRequest(t.Context(), id, func(old storage.AuthRequest) (storage.AuthRequest, error) {
			time.Sleep(20 * time.Millisecond)
			old.State = "updated"
			return old, nil
		})
	}()
	go func() {
		errCh <- s.UpdateAuthRequest(t.Context(), id, func(old storage.AuthRequest) (storage.AuthRequest, error) {
			time.Sleep(20 * time.Millisecond)
			old.Nonce = "concurrent"
			return old, nil
		})
	}()
	for range 2 {
		if err := <-errCh; err != nil {
			t.Errorf("parallel update: %v", err)
		}
	}

	got, err := s.GetAuthRequest(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "updated" || got.Nonce != "concurrent" {
		t.Errorf("expected both changes, got state %q and nonce %q", got.State, got.Nonce)
	}
}

func testUpdateAuthRequestRetries(t *testing.T, s storage.Storage) {
	t.Helper()

	create := func(t *testing.T) string {
		t.Helper()
		a := storage.AuthRequest{ID: storage.NewID(), ClientID: "client", HMACKey: []byte("hmac"), Expiry: time.Now().Add(time.Hour)}
		if err := s.CreateAuthRequest(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.DeleteAuthRequest(context.Background(), a.ID) })
		return a.ID
	}

	conflict := func(t *testing.T, id string) {
		t.Helper()
		err := s.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.Nonce += "x"
			return a, nil
		})
		if err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
	}

	t.Run("one conflict", func(t *testing.T) {
		id := create(t)

		runs := 0
		err := s.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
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

		got, err := s.GetAuthRequest(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != "updated" || got.Nonce != "x" {
			t.Errorf("expected both changes, got state %q and nonce %q", got.State, got.Nonce)
		}
	})

	t.Run("conflict every time", func(t *testing.T) {
		id := create(t)

		runs := 0
		err := s.UpdateAuthRequest(t.Context(), id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			runs++
			conflict(t, id)
			return a, nil
		})
		if !isConflict(err) {
			t.Errorf("expected a serialization failure or deadlock, got %v", err)
		}
		if runs != 9 {
			t.Errorf("expected 9 runs, got %d", runs)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		id := create(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		runs := 0
		err := s.UpdateAuthRequest(ctx, id, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			runs++
			conflict(t, id)
			cancel()
			return a, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected cancellation, got %v", err)
		}
		if runs != 1 {
			t.Errorf("expected 1 run, got %d", runs)
		}
	})

	t.Run("missing row", func(t *testing.T) {
		runs := 0
		err := s.UpdateAuthRequest(t.Context(), storage.NewID(), func(a storage.AuthRequest) (storage.AuthRequest, error) {
			runs++
			return a, nil
		})
		if !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("expected not found, got %v", err)
		}
		if runs != 0 {
			t.Errorf("expected the updater not to run, ran %d times", runs)
		}
	})
}

func TestPostgresUpdatesRetry(t *testing.T) {
	testUpdatesRetry(t, openRetryPostgres(t))
}

func TestMySQLUpdatesRetry(t *testing.T) {
	s := openRetryMySQL(t)
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)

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
				return s.CreateClient(ctx, storage.Client{ID: id, Name: "client"})
			},
			remove: s.DeleteClient,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateClient(ctx, id, func(old storage.Client) (storage.Client, error) {
					fn(&old.Name, &old.Secret)
					return old, nil
				})
			},
		},
		{
			name: "password",
			create: func(ctx context.Context, id string) error {
				return s.CreatePassword(ctx, storage.Password{
					Email:    id + "@example.com",
					Hash:     []byte("hash"),
					Username: "user",
					UserID:   id,
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeletePassword(ctx, id+"@example.com")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdatePassword(ctx, id+"@example.com", func(old storage.Password) (storage.Password, error) {
					fn(&old.Name, &old.Username)
					return old, nil
				})
			},
		},
		{
			name: "user identity",
			create: func(ctx context.Context, id string) error {
				return s.CreateUserIdentity(ctx, storage.UserIdentity{
					UserID: id, ConnectorID: "mock", CreatedAt: now, LastLogin: now,
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeleteUserIdentity(ctx, id, "mock")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateUserIdentity(ctx, id, "mock", func(old storage.UserIdentity) (storage.UserIdentity, error) {
					fn(&old.Claims.Username, &old.Claims.Email)
					return old, nil
				})
			},
		},
		{
			name: "auth session",
			create: func(ctx context.Context, id string) error {
				return s.CreateAuthSession(ctx, storage.AuthSession{
					ID:             id,
					UserID:         "user",
					ConnectorID:    "mock",
					Secret:         "secret",
					CreatedAt:      now,
					LastActivity:   now,
					AbsoluteExpiry: expiry,
					IdleExpiry:     expiry,
				})
			},
			remove: s.DeleteAuthSession,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateAuthSession(ctx, id, func(old storage.AuthSession) (storage.AuthSession, error) {
					fn(&old.IPAddress, &old.UserAgent)
					return old, nil
				})
			},
		},
		{
			name: "connector",
			create: func(ctx context.Context, id string) error {
				return s.CreateConnector(ctx, storage.Connector{ID: id, Type: "mock", Name: "mock", Config: []byte("{}")})
			},
			remove: s.DeleteConnector,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateConnector(ctx, id, func(old storage.Connector) (storage.Connector, error) {
					fn(&old.Name, &old.ResourceVersion)
					return old, nil
				})
			},
		},
		{
			name: "device token",
			create: func(ctx context.Context, id string) error {
				return s.CreateDeviceToken(ctx, storage.DeviceToken{
					DeviceCode:          id,
					Status:              "pending",
					Token:               "token",
					Expiry:              expiry,
					LastRequestTime:     now,
					PollIntervalSeconds: 5,
				})
			},
			remove: s.DeleteDeviceToken,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateDeviceToken(ctx, id, func(old storage.DeviceToken) (storage.DeviceToken, error) {
					fn(&old.Status, &old.Token)
					return old, nil
				})
			},
		},
		{
			name: "offline session",
			create: func(ctx context.Context, id string) error {
				return s.CreateOfflineSessions(ctx, storage.OfflineSessions{
					UserID:        id,
					ConnID:        "mock",
					ConnectorData: []byte("|"),
					Refresh:       map[string]*storage.RefreshTokenRef{},
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeleteOfflineSessions(ctx, id, "mock")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateOfflineSessions(ctx, id, "mock", func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
					a, b, _ := strings.Cut(string(old.ConnectorData), "|")
					fn(&a, &b)
					old.ConnectorData = []byte(a + "|" + b)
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

			errCh := make(chan error, 2)
			go func() {
				errCh <- tc.update(ctx, id, func(a, _ *string) {
					time.Sleep(20 * time.Millisecond)
					*a = "updated"
				})
			}()
			go func() {
				errCh <- tc.update(ctx, id, func(_, b *string) {
					time.Sleep(20 * time.Millisecond)
					*b = "concurrent"
				})
			}()
			for range 2 {
				if err := <-errCh; err != nil {
					t.Errorf("parallel update: %v", err)
				}
			}

			if err := tc.update(ctx, id, func(a, b *string) {
				if *a != "updated" || *b != "concurrent" {
					t.Errorf("expected both changes, got %q and %q", *a, *b)
				}
			}); err != nil {
				t.Fatalf("read back: %v", err)
			}
		})
	}
}

// testUpdatesRetry commits a change to one field while an update of
// another field is open, and expects the retry to keep both.
func testUpdatesRetry(t *testing.T, s storage.Storage) {
	t.Helper()

	now := time.Now().UTC()
	expiry := now.Add(time.Hour)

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
				return s.CreateClient(ctx, storage.Client{ID: id, Name: "client"})
			},
			remove: s.DeleteClient,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateClient(ctx, id, func(old storage.Client) (storage.Client, error) {
					fn(&old.Name, &old.Secret)
					return old, nil
				})
			},
		},
		{
			name: "password",
			create: func(ctx context.Context, id string) error {
				return s.CreatePassword(ctx, storage.Password{
					Email:    id + "@example.com",
					Hash:     []byte("hash"),
					Username: "user",
					UserID:   id,
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeletePassword(ctx, id+"@example.com")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdatePassword(ctx, id+"@example.com", func(old storage.Password) (storage.Password, error) {
					fn(&old.Name, &old.Username)
					return old, nil
				})
			},
		},
		{
			name: "user identity",
			create: func(ctx context.Context, id string) error {
				return s.CreateUserIdentity(ctx, storage.UserIdentity{
					UserID: id, ConnectorID: "mock", CreatedAt: now, LastLogin: now,
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeleteUserIdentity(ctx, id, "mock")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateUserIdentity(ctx, id, "mock", func(old storage.UserIdentity) (storage.UserIdentity, error) {
					fn(&old.Claims.Username, &old.Claims.Email)
					return old, nil
				})
			},
		},
		{
			name: "auth session",
			create: func(ctx context.Context, id string) error {
				return s.CreateAuthSession(ctx, storage.AuthSession{
					ID:             id,
					UserID:         "user",
					ConnectorID:    "mock",
					Secret:         "secret",
					CreatedAt:      now,
					LastActivity:   now,
					AbsoluteExpiry: expiry,
					IdleExpiry:     expiry,
				})
			},
			remove: s.DeleteAuthSession,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateAuthSession(ctx, id, func(old storage.AuthSession) (storage.AuthSession, error) {
					fn(&old.IPAddress, &old.UserAgent)
					return old, nil
				})
			},
		},
		{
			name: "connector",
			create: func(ctx context.Context, id string) error {
				return s.CreateConnector(ctx, storage.Connector{ID: id, Type: "mock", Name: "mock", Config: []byte("{}")})
			},
			remove: s.DeleteConnector,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateConnector(ctx, id, func(old storage.Connector) (storage.Connector, error) {
					fn(&old.Name, &old.ResourceVersion)
					return old, nil
				})
			},
		},
		{
			name: "device token",
			create: func(ctx context.Context, id string) error {
				return s.CreateDeviceToken(ctx, storage.DeviceToken{
					DeviceCode:          id,
					Status:              "pending",
					Token:               "token",
					Expiry:              expiry,
					LastRequestTime:     now,
					PollIntervalSeconds: 5,
				})
			},
			remove: s.DeleteDeviceToken,
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateDeviceToken(ctx, id, func(old storage.DeviceToken) (storage.DeviceToken, error) {
					fn(&old.Status, &old.Token)
					return old, nil
				})
			},
		},
		{
			name: "offline session",
			create: func(ctx context.Context, id string) error {
				return s.CreateOfflineSessions(ctx, storage.OfflineSessions{
					UserID:        id,
					ConnID:        "mock",
					ConnectorData: []byte("|"),
					Refresh:       map[string]*storage.RefreshTokenRef{},
				})
			},
			remove: func(ctx context.Context, id string) error {
				return s.DeleteOfflineSessions(ctx, id, "mock")
			},
			update: func(ctx context.Context, id string, fn change) error {
				return s.UpdateOfflineSessions(ctx, id, "mock", func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
					a, b, _ := strings.Cut(string(old.ConnectorData), "|")
					fn(&a, &b)
					old.ConnectorData = []byte(a + "|" + b)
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

func isConflict(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "40001" || pqErr.Code == "40P01"
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1213
	}
	return false
}
