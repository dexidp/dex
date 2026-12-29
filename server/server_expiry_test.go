package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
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

func TestClientExpiryOverride(t *testing.T) {
	t0 := time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := t0
	httpServer, s := newTestServer(t, func(c *Config) {
		c.PasswordConnector = "local"
		c.Now = func() time.Time { return clock }
	})
	defer httpServer.Close()
	seedLocalPasswordDB(t, s)

	// Written to storage directly: the override is read per request, not cached.
	require.NoError(t, s.storage.UpdateClient(t.Context(), "test", func(c storage.Client) (storage.Client, error) {
		c.Expiry = &storage.ConnectorExpiry{
			IDTokens:      "5m",
			RefreshTokens: &storage.ConnectorRefreshExpiry{AbsoluteLifetime: "1h"},
		}
		return c, nil
	}))

	refreshToken := doPasswordGrant(t, s)
	rr := doRefreshGrant(t, s, refreshToken, 0)
	require.Equal(t, http.StatusOK, rr.Code, "refresh grant failed: %s", rr.Body.String())
	var resp tokenResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	claims := decodeJWTClaims(t, resp.IDToken)
	require.EqualValues(t, t0.Add(5*time.Minute).Unix(), claims["exp"], "the client's ID token lifetime applies")

	clock = t0.Add(2 * time.Hour)
	rr = doRefreshGrant(t, s, resp.RefreshToken, 0)
	require.Equal(t, http.StatusBadRequest, rr.Code, "refresh token outlived the client's absolute lifetime: %s", rr.Body.String())
}

func TestNewServerChecksClientExpiry(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	store := memory.New(logger)
	require.NoError(t, store.CreateClient(t.Context(), storage.Client{
		ID: "loose", Secret: "s", Expiry: &storage.ConnectorExpiry{IDTokens: "48h"},
	}))

	_, srv := newTestServer(t, func(c *Config) {
		c.Storage = store
		c.Logger = logger
	})
	require.Contains(t, buf.String(), "client_id=loose")
	require.Equal(t, 24*time.Hour, srv.expiryPolicy.IDTokensValidForClient("mock", &storage.Client{ID: "loose", Expiry: &storage.ConnectorExpiry{IDTokens: "48h"}}))
}
