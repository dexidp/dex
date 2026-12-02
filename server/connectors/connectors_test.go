package connectors

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

// stubConn is a trivial connector.Connector (which is interface{}) tagged with
// the version it was resolved from, so tests can tell reopens apart.
type stubConn struct{ version string }

func newTestCache(t *testing.T) (*Cache, storage.Storage, *int) {
	t.Helper()
	store := memory.New(slog.New(slog.DiscardHandler))
	calls := 0
	resolve := func(c storage.Connector) (connector.Connector, error) {
		calls++
		return stubConn{version: c.ResourceVersion}, nil
	}
	return NewCache(store, resolve), store, &calls
}

func TestGetOpensAndCaches(t *testing.T) {
	ctx := context.Background()
	cache, store, calls := newTestCache(t)

	require.NoError(t, store.CreateConnector(ctx, storage.Connector{
		ID: "c1", Type: "mock", ResourceVersion: "1", GrantTypes: []string{"authorization_code"},
	}))

	got, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	require.Equal(t, 1, *calls)
	require.Equal(t, "mock", got.Type)
	require.Equal(t, "1", got.ResourceVersion)
	require.Equal(t, []string{"authorization_code"}, got.GrantTypes)
	require.Equal(t, stubConn{version: "1"}, got.Connector)

	// Second Get hits the cache; the connector is not resolved again.
	got2, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	require.Equal(t, 1, *calls)
	require.Equal(t, got, got2)
}

func TestGetReopensOnVersionChange(t *testing.T) {
	ctx := context.Background()
	cache, store, calls := newTestCache(t)

	require.NoError(t, store.CreateConnector(ctx, storage.Connector{ID: "c1", Type: "mock", ResourceVersion: "1"}))
	_, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	require.Equal(t, 1, *calls)

	// A stored resource-version bump must invalidate the cached entry.
	require.NoError(t, store.UpdateConnector(ctx, "c1", func(old storage.Connector) (storage.Connector, error) {
		old.ResourceVersion = "2"
		return old, nil
	}))

	got, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	require.Equal(t, 2, *calls)
	require.Equal(t, "2", got.ResourceVersion)
	require.Equal(t, stubConn{version: "2"}, got.Connector)
}

func TestGetNotFound(t *testing.T) {
	ctx := context.Background()
	cache, _, calls := newTestCache(t)

	_, err := cache.Get(ctx, "missing")
	require.ErrorIs(t, err, storage.ErrNotFound)
	require.NotErrorIs(t, err, ErrConnectorUnavailable)
	require.Equal(t, 0, *calls)
}

func TestOpenResolveErrorNotCached(t *testing.T) {
	store := memory.New(slog.New(slog.DiscardHandler))
	cache := NewCache(store, func(storage.Connector) (connector.Connector, error) {
		return nil, errors.New("boom")
	})

	_, err := cache.Open(storage.Connector{ID: "c1"})
	require.Error(t, err)

	_, ok := cache.Cached("c1")
	require.False(t, ok)
	require.Equal(t, 0, cache.Len())
}

func TestSetCachedCloseLen(t *testing.T) {
	cache, _, _ := newTestCache(t)

	require.Equal(t, 0, cache.Len())
	_, ok := cache.Cached("c1")
	require.False(t, ok)

	cache.Set("c1", Connector{Type: "mock", ResourceVersion: "1", Connector: stubConn{version: "1"}})
	cache.Set("c2", Connector{Type: "ldap"})
	require.Equal(t, 2, cache.Len())

	got, ok := cache.Cached("c1")
	require.True(t, ok)
	require.Equal(t, "mock", got.Type)

	cache.Close("c1")
	_, ok = cache.Cached("c1")
	require.False(t, ok)
	require.Equal(t, 1, cache.Len())

	// Closing an unknown id is a no-op.
	cache.Close("nope")
	require.Equal(t, 1, cache.Len())
}

// A local user deleted, or replaced by another user with the same email, ends
// the refresh with ErrUserRevoked, which the refresh grant answers with invalid_grant.
func TestPasswordDBRefreshUserRevoked(t *testing.T) {
	store := memory.New(slog.New(slog.DiscardHandler))
	db := passwordDB{store}
	ctx := t.Context()

	_, err := db.Refresh(ctx, connector.Scopes{}, connector.Identity{UserID: "old", Email: "jane@example.com"})
	require.ErrorIs(t, err, connector.ErrUserRevoked)

	require.NoError(t, store.CreatePassword(ctx, storage.Password{Email: "jane@example.com", UserID: "new"}))
	_, err = db.Refresh(ctx, connector.Scopes{}, connector.Identity{UserID: "old", Email: "jane@example.com"})
	require.ErrorIs(t, err, connector.ErrUserRevoked)

	_, err = db.Refresh(ctx, connector.Scopes{}, connector.Identity{UserID: "new", Email: "jane@example.com"})
	require.NoError(t, err)
}

// flakyResolver fails to open a connector until it is told to succeed.
type flakyResolver struct {
	works atomic.Bool
	calls atomic.Int64
}

func (r *flakyResolver) resolve(c storage.Connector) (connector.Connector, error) {
	r.calls.Add(1)
	if !r.works.Load() {
		return nil, errors.New("provider is down")
	}
	return stubConn{version: c.ResourceVersion}, nil
}

func TestGetReportsUnavailableConnector(t *testing.T) {
	ctx := t.Context()
	store := memory.New(slog.New(slog.DiscardHandler))
	r := &flakyResolver{}
	cache := NewCache(store, r.resolve)
	require.NoError(t, store.CreateConnector(ctx, storage.Connector{ID: "c1", Type: "oidc", ResourceVersion: "1"}))

	_, err := cache.Get(ctx, "c1")
	require.ErrorIs(t, err, ErrConnectorUnavailable)
	require.NotErrorIs(t, err, storage.ErrNotFound)

	r.works.Store(true)
	got, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	require.Equal(t, stubConn{version: "1"}, got.Connector)
}

func TestGetSharesOpeningAttempt(t *testing.T) {
	ctx := t.Context()
	store := memory.New(slog.New(slog.DiscardHandler))
	release := make(chan struct{})
	var calls atomic.Int64
	cache := NewCache(store, func(c storage.Connector) (connector.Connector, error) {
		calls.Add(1)
		<-release
		return stubConn{version: c.ResourceVersion}, nil
	})
	require.NoError(t, store.CreateConnector(ctx, storage.Connector{ID: "c1", Type: "oidc", ResourceVersion: "1"}))

	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Go(func() {
			_, err := cache.Get(ctx, "c1")
			errs <- err
		})
	}
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int64(1), calls.Load(), "concurrent requests must share one opening attempt")
}

func TestGetStopsWaitingWhenContextEnds(t *testing.T) {
	store := memory.New(slog.New(slog.DiscardHandler))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cache := NewCache(store, func(c storage.Connector) (connector.Connector, error) {
		<-release
		return stubConn{version: c.ResourceVersion}, nil
	})
	require.NoError(t, store.CreateConnector(t.Context(), storage.Connector{ID: "c1", Type: "oidc", ResourceVersion: "1"}))

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := cache.Get(ctx, "c1")
	require.ErrorIs(t, err, ErrConnectorUnavailable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRetryFailed(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	store := memory.New(logger)
	r := &flakyResolver{}
	cache := NewCache(store, r.resolve)
	for _, id := range []string{"down", "deleted"} {
		conn := storage.Connector{ID: id, Type: "oidc", ResourceVersion: "1"}
		require.NoError(t, store.CreateConnector(ctx, conn))
		_, err := cache.Open(conn)
		require.Error(t, err)
	}

	// While the provider is down the failures stay recorded.
	cache.retryFailed(ctx, logger)
	_, ok := cache.Cached("down")
	require.False(t, ok)
	requireConnectorOpen(t, cache, `
dex_connector_open{connector_id="deleted",connector_type="oidc"} 0
dex_connector_open{connector_id="down",connector_type="oidc"} 0
`)

	r.works.Store(true)
	require.NoError(t, store.DeleteConnector(ctx, "deleted"))
	cache.retryFailed(ctx, logger)

	_, ok = cache.Cached("down")
	require.True(t, ok, "the connector must open once its provider is back")
	requireConnectorOpen(t, cache, `
dex_connector_open{connector_id="down",connector_type="oidc"} 1
`)
}

func TestRetryFailedRunsInBackground(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logger := slog.New(slog.DiscardHandler)
	store := memory.New(logger)
	r := &flakyResolver{}
	cache := NewCache(store, r.resolve)
	conn := storage.Connector{ID: "down", Type: "oidc", ResourceVersion: "1"}
	require.NoError(t, store.CreateConnector(ctx, conn))
	_, err := cache.Open(conn)
	require.Error(t, err)

	done := make(chan struct{})
	go func() {
		cache.RetryFailed(ctx, 10*time.Millisecond, logger)
		close(done)
	}()

	r.works.Store(true)
	require.Eventually(t, func() bool {
		_, ok := cache.Cached("down")
		return ok
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	<-done
}

func TestCollectReportsLastAttempt(t *testing.T) {
	ctx := t.Context()
	store := memory.New(slog.New(slog.DiscardHandler))
	r := &flakyResolver{}
	cache := NewCache(store, r.resolve)
	require.NoError(t, store.CreateConnector(ctx, storage.Connector{ID: "c1", Type: "oidc", ResourceVersion: "1"}))
	require.NoError(t, store.CreateConnector(ctx, storage.Connector{ID: "idle", Type: "ldap", ResourceVersion: "1"}))

	r.works.Store(true)
	_, err := cache.Get(ctx, "c1")
	require.NoError(t, err)
	requireConnectorOpen(t, cache, `
dex_connector_open{connector_id="c1",connector_type="oidc"} 1
`)

	// A new version that fails to open is reported, although the previous one
	// is still cached.
	r.works.Store(false)
	require.NoError(t, store.UpdateConnector(ctx, "c1", func(c storage.Connector) (storage.Connector, error) {
		c.ResourceVersion = "2"
		return c, nil
	}))
	_, err = cache.Get(ctx, "c1")
	require.ErrorIs(t, err, ErrConnectorUnavailable)
	requireConnectorOpen(t, cache, `
dex_connector_open{connector_id="c1",connector_type="oidc"} 0
`)

	cache.Close("c1")
	requireConnectorOpen(t, cache, "")
}

func requireConnectorOpen(t *testing.T, cache *Cache, series string) {
	t.Helper()

	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(cache))
	expected := ""
	if strings.TrimSpace(series) != "" {
		expected = `
# HELP dex_connector_open Result of the last attempt to open the connector on this instance: 1 if it opened, 0 if it failed.
# TYPE dex_connector_open gauge
` + strings.TrimLeft(series, "\n")
	}
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(expected), "dex_connector_open"))
}
