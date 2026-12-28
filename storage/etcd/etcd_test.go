package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/conformance"
)

func withTimeout(t time.Duration, f func()) {
	c := make(chan struct{})
	defer close(c)

	go func() {
		select {
		case <-c:
		case <-time.After(t):
			// Dump a stack trace of the program. Useful for debugging deadlocks.
			buf := make([]byte, 2<<20)
			fmt.Fprintf(os.Stderr, "%s\n", buf[:runtime.Stack(buf, true)])
			panic("test took too long")
		}
	}()

	f()
}

func cleanDB(c *conn) error {
	ctx := context.TODO()
	for _, prefix := range []string{
		clientPrefix,
		authCodePrefix,
		refreshTokenPrefix,
		authRequestPrefix,
		passwordPrefix,
		offlineSessionPrefix,
		connectorPrefix,
		deviceRequestPrefix,
		deviceTokenPrefix,
	} {
		_, err := c.db.Delete(ctx, prefix, clientv3.WithPrefix())
		if err != nil {
			return err
		}
	}
	return nil
}

func TestEtcd(t *testing.T) {
	testEtcdEnv := "DEX_ETCD_ENDPOINTS"
	endpointsStr := os.Getenv(testEtcdEnv)
	if endpointsStr == "" {
		t.Skipf("test environment variable %q not set, skipping", testEtcdEnv)
		return
	}
	endpoints := strings.Split(endpointsStr, ",")

	newStorage := func(t *testing.T) storage.Storage {
		s := &Etcd{
			Endpoints: endpoints,
		}
		logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
		conn, err := s.open(logger)
		if err != nil {
			fmt.Fprintln(os.Stdout, err)
			t.Fatal(err)
		}

		if err := cleanDB(conn); err != nil {
			fmt.Fprintln(os.Stdout, err)
			t.Fatal(err)
		}
		return conn
	}

	withTimeout(time.Second*10, func() {
		conformance.RunTests(t, newStorage)
	})

	withTimeout(time.Minute*1, func() {
		conformance.RunTransactionTests(t, newStorage)
	})

	withTimeout(time.Minute*1, func() {
		conformance.RunConcurrencyTests(t, newStorage)
	})
}

func TestEtcdUpdateDeletedObject(t *testing.T) {
	testEtcdEnv := "DEX_ETCD_ENDPOINTS"
	endpointsStr := os.Getenv(testEtcdEnv)
	if endpointsStr == "" {
		t.Skipf("test environment variable %q not set, skipping", testEtcdEnv)
		return
	}
	endpoints := strings.Split(endpointsStr, ",")

	newStorage := func(t *testing.T) *conn {
		s := &Etcd{
			Endpoints: endpoints,
		}
		logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
		conn, err := s.open(logger)
		if err != nil {
			fmt.Fprintln(os.Stdout, err)
			t.Fatal(err)
		}

		if err := cleanDB(conn); err != nil {
			fmt.Fprintln(os.Stdout, err)
			t.Fatal(err)
		}
		return conn
	}

	withTimeout(time.Second*30, func() {
		t.Run("updating a deleted object reports not found", func(t *testing.T) {
			c := newStorage(t)
			ctx := context.Background()
			client := storage.Client{
				ID:           storage.NewID(),
				Secret:       storage.NewID(),
				Name:         "name",
				RedirectURIs: []string{"http://foo"},
			}
			if err := c.CreateClient(ctx, client); err != nil {
				t.Fatal(err)
			}
			if err := c.DeleteClient(ctx, client.ID); err != nil {
				t.Fatal(err)
			}

			err := c.UpdateClient(ctx, client.ID, func(old storage.Client) (storage.Client, error) {
				old.Name = "updated"
				return old, nil
			})
			if !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("expected storage.ErrNotFound, got %v", err)
			}
			if _, err := c.GetClient(ctx, client.ID); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("expected the deleted client to stay deleted, got %v", err)
			}
		})

		t.Run("a retry after a concurrent delete does not recreate the object", func(t *testing.T) {
			c := newStorage(t)
			ctx := context.Background()
			client := storage.Client{
				ID:           storage.NewID(),
				Secret:       storage.NewID(),
				Name:         "name",
				RedirectURIs: []string{"http://foo"},
			}
			if err := c.CreateClient(ctx, client); err != nil {
				t.Fatal(err)
			}
			key := keyID(clientPrefix, client.ID)
			attempts := 0
			err := retryOnConflict(ctx, func() error {
				attempts++
				if attempts == 1 {
					// another writer deletes the key between our read and our put
					if err := c.DeleteClient(ctx, client.ID); err != nil {
						t.Fatal(err)
					}
					return fmt.Errorf("failed to update key=%q: %w", key, errConcurrentUpdate)
				}
				return c.txnUpdate(ctx, key, func(current []byte) ([]byte, error) {
					return json.Marshal(client)
				})
			})
			if !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("expected storage.ErrNotFound, got %v", err)
			}
			if attempts != 2 {
				t.Fatalf("expected the conflict to be retried once, got %d attempts", attempts)
			}
			if _, err := c.GetClient(ctx, client.ID); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("expected the deleted client to stay deleted, got %v", err)
			}
		})

		t.Run("updating the keys still creates the missing key", func(t *testing.T) {
			c := newStorage(t)
			ctx := context.Background()
			if _, err := c.db.Delete(ctx, keysName); err != nil {
				t.Fatal(err)
			}
			if err := c.UpdateKeys(ctx, func(old storage.Keys) (storage.Keys, error) {
				return old, nil
			}); err != nil {
				t.Fatal(err)
			}
			resp, err := c.db.Get(ctx, keysName)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Count != 1 {
				t.Fatalf("expected the keys to be created, got %d", resp.Count)
			}
		})
	})
}
