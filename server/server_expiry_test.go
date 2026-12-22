package server

import (
	"testing"
	"time"

	gosundheit "github.com/AppsFlyer/go-sundheit"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func TestOpenConnectorsInstallsExpiryOverrides(t *testing.T) {
	conn := mockConnector("mock")
	conn.Expiry = &storage.ConnectorExpiry{IDTokens: "5m"}

	_, srv := newTestServerWith(t, []storage.Connector{conn}, nil)
	require.Equal(t, 5*time.Minute, srv.expiryPolicy.IDTokensValidFor("mock"))
}

func TestNewServerRejectsInvalidConnectorExpiry(t *testing.T) {
	ctx := t.Context()
	logger := newLogger(t)

	sig, err := signer.NewMockSigner(testKey)
	require.NoError(t, err)

	store := memory.New(logger)
	bad := mockConnector("bad")
	bad.Expiry = &storage.ConnectorExpiry{IDTokens: "0s"}
	require.NoError(t, store.CreateConnector(ctx, mockConnector("good")))
	require.NoError(t, store.CreateConnector(ctx, bad))

	config := Config{
		Issuer:             "http://127.0.0.1:5556",
		Storage:            store,
		Web:                WebConfig{Dir: "../web"},
		Logger:             logger,
		PrometheusRegistry: prometheus.NewRegistry(),
		HealthChecker:      gosundheit.New(),
		Signer:             sig,
		RefreshTokenPolicy: tokens.NewRefreshStrategy(true, 0, 0, 0, nil),
	}
	_, err = newServer(ctx, config)
	require.ErrorContains(t, err, "invalid connector expiry")

	// With ContinueOnConnectorFailure the server starts on the valid subset
	// and the rejected override is not installed.
	config.ContinueOnConnectorFailure = true
	srv, err := newServer(ctx, config)
	require.NoError(t, err)
	require.Equal(t, 24*time.Hour, srv.expiryPolicy.IDTokensValidFor("bad"))
}

func TestNewServerClampsLooserConnectorExpiry(t *testing.T) {
	conn := mockConnector("mock")
	conn.Expiry = &storage.ConnectorExpiry{
		IDTokens:      "48h", // above the 24h default
		RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
	}

	_, srv := newTestServerWith(t, []storage.Connector{conn}, nil)
	require.Equal(t, 24*time.Hour, srv.expiryPolicy.IDTokensValidFor("mock"))
	require.Equal(t, time.Hour, srv.expiryPolicy.RefreshStrategy("mock").AbsoluteLifetime(),
		"the stricter fields of the override must survive")
}

func TestConnectorExpiryFollowsStorage(t *testing.T) {
	ctx := t.Context()
	_, srv := newTestServerWith(t, []storage.Connector{mockConnector("mock")}, nil)

	// Write to storage directly, as another replica would.
	for _, tc := range []struct {
		version string
		expiry  *storage.ConnectorExpiry
		want    time.Duration
	}{
		{"2", &storage.ConnectorExpiry{IDTokens: "5m"}, 5 * time.Minute},
		{"3", &storage.ConnectorExpiry{IDTokens: "10m"}, 10 * time.Minute},
		{"4", nil, 24 * time.Hour},
		// A connector deleted and created again starts over at the same version.
		{"4", &storage.ConnectorExpiry{IDTokens: "15m"}, 15 * time.Minute},
	} {
		require.NoError(t, srv.storage.UpdateConnector(ctx, "mock", func(c storage.Connector) (storage.Connector, error) {
			c.ResourceVersion, c.Expiry = tc.version, tc.expiry
			return c, nil
		}))
		_, err := srv.connectors.Get(ctx, "mock")
		require.NoError(t, err)
		require.Equal(t, tc.want, srv.expiryPolicy.IDTokensValidFor("mock"))
	}
}
