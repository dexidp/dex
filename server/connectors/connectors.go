package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/storage"
)

// Connector is a connector with resource version metadata.
type Connector struct {
	Type            string
	ResourceVersion string
	Connector       connector.Connector
	GrantTypes      []string
}

// ErrConnectorUnavailable reports that a stored connector failed to open, for
// example because its upstream provider is down.
var ErrConnectorUnavailable = errors.New("connector unavailable")

// ResolveFunc builds the underlying connector implementation for a stored
// connector. The server injects it so that connector construction (the local
// password DB and the connector-config registry) stays in the server package.
type ResolveFunc func(storage.Connector) (connector.Connector, error)

// Cache resolves connectors from storage and keeps the opened instances in
// memory, refreshing an entry when its stored resource version changes. It is
// the sole owner of the connector map and its mutex.
type Cache struct {
	mu    sync.Mutex
	conns map[string]Connector
	// failed holds the connectors whose last opening attempt failed, by ID.
	failed  map[string]failure
	storage storage.Storage
	resolve ResolveFunc
	opening singleflight.Group
}

// failure describes a failed attempt to open a stored connector.
type failure struct {
	connectorType   string
	resourceVersion string
}

// NewCache returns an empty cache backed by the given storage and resolver.
func NewCache(storage storage.Storage, resolve ResolveFunc) *Cache {
	return &Cache{
		conns:   make(map[string]Connector),
		failed:  make(map[string]failure),
		storage: storage,
		resolve: resolve,
	}
}

var connectorOpenDesc = prometheus.NewDesc(
	"dex_connector_open",
	"Result of the last attempt to open the connector on this instance: 1 if it opened, 0 if it failed.",
	[]string{"connector_id", "connector_type"},
	nil,
)

// Describe implements prometheus.Collector.
func (c *Cache) Describe(ch chan<- *prometheus.Desc) {
	ch <- connectorOpenDesc
}

// Collect implements prometheus.Collector. It reports the connectors this
// instance has tried to open, from memory; a connector it has not tried to open
// yet has no series.
func (c *Cache) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, f := range c.failed {
		ch <- prometheus.MustNewConstMetric(connectorOpenDesc, prometheus.GaugeValue, 0, id, f.connectorType)
	}
	for id, conn := range c.conns {
		if _, ok := c.failed[id]; ok {
			continue
		}
		ch <- prometheus.MustNewConstMetric(connectorOpenDesc, prometheus.GaugeValue, 1, id, conn.Type)
	}
}

// Open builds the connector for the given stored connector and records it in the
// cache, replacing any existing entry for the same ID. A failure is recorded
// too, so that RetryFailed opens the connector again.
func (c *Cache) Open(conn storage.Connector) (Connector, error) {
	impl, err := c.resolve(conn)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failed[conn.ID] = failure{connectorType: conn.Type, resourceVersion: conn.ResourceVersion}
		return Connector{}, fmt.Errorf("failed to open connector: %w", err)
	}

	opened := Connector{
		Type:            conn.Type,
		ResourceVersion: conn.ResourceVersion,
		Connector:       impl,
		GrantTypes:      conn.GrantTypes,
	}
	c.conns[conn.ID] = opened
	delete(c.failed, conn.ID)

	return opened, nil
}

// Set records an already-opened connector under the given id, replacing any
// existing entry. It is used to inject connectors that are not built from stored
// config (for example the built-in local connector, or mocks in tests).
func (c *Cache) Set(id string, conn Connector) {
	c.mu.Lock()
	c.conns[id] = conn
	delete(c.failed, id)
	c.mu.Unlock()
}

// Cached returns the connector currently held for id without consulting storage.
func (c *Cache) Cached(id string) (Connector, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, ok := c.conns[id]
	return conn, ok
}

// Len reports the number of cached connectors.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.conns)
}

// Close removes the connector from the in-memory cache.
func (c *Cache) Close(id string) {
	c.mu.Lock()
	delete(c.conns, id)
	delete(c.failed, id)
	c.mu.Unlock()
}

// Get returns the connector with the given id, opening (or reopening) it when it
// is missing from the cache or its stored resource version has changed.
//
// A connector that fails to open is reported with ErrConnectorUnavailable.
// Concurrent calls for the same stored version share one opening attempt. A
// caller whose context ends stops waiting for the attempt, which goes on for
// the others.
func (c *Cache) Get(ctx context.Context, id string) (Connector, error) {
	storageConnector, err := c.storage.GetConnector(ctx, id)
	if err != nil {
		return Connector{}, fmt.Errorf("failed to get connector object from storage: %w", err)
	}

	c.mu.Lock()
	conn, ok := c.conns[id]
	c.mu.Unlock()

	if ok && storageConnector.ResourceVersion == conn.ResourceVersion {
		return conn, nil
	}

	// Not cached, or updated in storage since it was last opened.
	key := id + "\x00" + storageConnector.ResourceVersion
	result := c.opening.DoChan(key, func() (any, error) {
		if cached, ok := c.Cached(id); ok && cached.ResourceVersion == storageConnector.ResourceVersion {
			return cached, nil
		}
		opened, err := c.Open(storageConnector)
		if err != nil {
			return Connector{}, fmt.Errorf("%w: %w", ErrConnectorUnavailable, err)
		}
		return opened, nil
	})
	select {
	case <-ctx.Done():
		return Connector{}, fmt.Errorf("%w: waiting for the connector to open: %w", ErrConnectorUnavailable, ctx.Err())
	case res := <-result:
		if res.Err != nil {
			return Connector{}, res.Err
		}
		return res.Val.(Connector), nil
	}
}

// RetryFailed opens again, every interval until ctx is done, the connectors
// whose last opening attempt failed. Without it, a connector that failed to
// open, for example because its provider was down at startup, is opened again
// only when a request uses it, and only on the instance that serves the
// request.
func (c *Cache) RetryFailed(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	// A pass can take a while, so the next one starts a full interval after it.
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		c.retryFailed(ctx, logger)
		timer.Reset(interval)
	}
}

func (c *Cache) retryFailed(ctx context.Context, logger *slog.Logger) {
	c.mu.Lock()
	ids := slices.Sorted(maps.Keys(c.failed))
	c.mu.Unlock()

	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		conn, err := c.Get(ctx, id)
		switch {
		case err == nil:
			logger.InfoContext(ctx, "opened connector after a failed attempt", "connector_id", id, "connector_type", conn.Type)
		case errors.Is(err, storage.ErrNotFound):
			// Deleted from storage: there is nothing to open.
			c.Close(id)
		default:
			// The first failure has been logged where it happened.
			logger.DebugContext(ctx, "connector still fails to open", "connector_id", id, "err", err)
		}
	}
}
