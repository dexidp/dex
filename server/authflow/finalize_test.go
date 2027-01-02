package authflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/connector/mock"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/storage"
)

func TestFinalizeLoginBlockedAccount(t *testing.T) {
	t.Setenv("DEX_SESSIONS_ENABLED", "true")

	httpServer, server := newTestHandler(t, func(c *testFlowConfig) {
		c.SessionConfig = &session.Config{AbsoluteLifetime: time.Hour, ValidIfNotUsedFor: time.Hour}
	})
	defer httpServer.Close()

	ctx := t.Context()

	ident := connector.Identity{UserID: "user-1", Email: "user@example.com"}
	authReq := storage.AuthRequest{
		ID:          "login-req",
		ClientID:    "example-app",
		Expiry:      time.Now().Add(time.Hour),
		ConnectorID: "mock",
	}
	require.NoError(t, server.Storage.CreateAuthRequest(ctx, authReq))
	require.NoError(t, server.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:              "user-1",
		ConnectorID:         "mock",
		Claims:              storage.Claims{UserID: "user-1", Email: "user@example.com"},
		Consents:            map[string][]string{},
		MFASecrets:          map[string]*storage.MFASecret{},
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{},
		CreatedAt:           time.Now(),
		LastLogin:           time.Now(),
		BlockedUntil:        time.Now().Add(time.Hour),
	}))

	// Blocked: finalizeLogin must reject without marking the request logged in.
	_, err := server.finalizeLogin(ctx, ident, authReq, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "locked")

	updated, err := server.Storage.GetAuthRequest(ctx, authReq.ID)
	require.NoError(t, err)
	require.False(t, updated.LoggedIn, "blocked account must not be logged in")

	// Clear the block: login should now proceed.
	require.NoError(t, server.Storage.UpdateUserIdentity(ctx, "user-1", "mock", func(u storage.UserIdentity) (storage.UserIdentity, error) {
		u.BlockedUntil = time.Time{}
		return u, nil
	}))
	_, err = server.finalizeLogin(ctx, ident, authReq, nil)
	require.NoError(t, err)
}

// The authorization code flow's success line is the only record of a login that
// operators get, and without the client it cannot answer which application was
// signed in to when several share a connector.
func TestFinalizeLoginLogsClientID(t *testing.T) {
	var logBuf bytes.Buffer
	httpServer, server := newTestHandler(t, func(c *testFlowConfig) {
		c.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	})
	defer httpServer.Close()

	ctx := t.Context()

	authReq := storage.AuthRequest{
		ID:          "login-req",
		ClientID:    "example-app",
		Expiry:      time.Now().Add(time.Hour),
		ConnectorID: "mock",
	}
	require.NoError(t, server.Storage.CreateAuthRequest(ctx, authReq))

	ident := connector.Identity{UserID: "user-1", Email: "user@example.com"}
	_, err := server.finalizeLogin(ctx, ident, authReq, nil)
	require.NoError(t, err)

	var logged bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["msg"] != "login successful" {
			continue
		}
		logged = true
		require.Equal(t, "example-app", record["client_id"])
	}
	require.True(t, logged, "finalizeLogin did not log a successful login")
}

// statefulLogoutConnector stands for a connector whose login data holds claims in front of
// the fields its logout needs; it keeps only the latter.
type statefulLogoutConnector struct{}

func (statefulLogoutConnector) LogoutSessionData(connectorData []byte) ([]byte, error) {
	if bytes.HasPrefix(connectorData, []byte("fail")) {
		return nil, errors.New("unusable connector data")
	}
	return bytes.TrimPrefix(connectorData, []byte("login-claims+")), nil
}

func (statefulLogoutConnector) LogoutURLWithState(context.Context, []byte, string) (string, []byte, error) {
	return "", nil, nil
}

func (statefulLogoutConnector) HandleLogoutCallbackWithState(context.Context, *http.Request, []byte) error {
	return nil
}

// plainConnector implements no logout capability, like the OIDC and OAuth2 connectors.
type plainConnector struct{}

func TestSessionAuthRequestConnectorData(t *testing.T) {
	httpServer, server := newTestHandler(t, nil)
	defer httpServer.Close()

	ctx := t.Context()
	authReq := storage.AuthRequest{ID: "req", ConnectorData: []byte("login-claims+logout-fields")}

	t.Run("StatefulLogoutConnectorKeepsWhatItAsksFor", func(t *testing.T) {
		got := server.sessionAuthRequest(ctx, authReq, statefulLogoutConnector{})
		require.Equal(t, []byte("logout-fields"), got.ConnectorData)
		require.Equal(t, authReq.ID, got.ID)
		require.Equal(t, []byte("login-claims+logout-fields"), authReq.ConnectorData, "the login's own request must keep its data")
	})

	t.Run("OtherConnectorsDropData", func(t *testing.T) {
		got := server.sessionAuthRequest(ctx, authReq, plainConnector{})
		require.Nil(t, got.ConnectorData)
		require.Equal(t, authReq.ID, got.ID)
	})

	t.Run("UnusableDataIsDropped", func(t *testing.T) {
		got := server.sessionAuthRequest(ctx, storage.AuthRequest{ID: "req", ConnectorData: []byte("fail")}, statefulLogoutConnector{})
		require.Nil(t, got.ConnectorData)
	})
}

func TestFinalizeLoginOnce(t *testing.T) {
	s, h := newTestHandler(t, nil)
	defer s.Close()
	ctx := t.Context()
	req := storage.AuthRequest{ID: "request", ConnectorID: "mock", Expiry: time.Now().Add(time.Hour)}
	require.NoError(t, h.Storage.CreateAuthRequest(ctx, req))
	type result struct {
		req storage.AuthRequest
		err error
	}
	results := make(chan result, 2)
	for _, id := range []string{"first", "second"} {
		go func() {
			got, err := h.finalizeLogin(ctx, connector.Identity{UserID: id, ConnectorData: []byte(id)}, req, nil)
			results <- result{got, err}
		}()
	}
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	require.NoError(t, winner.err)
	require.ErrorIs(t, loser.err, errLoginAlreadyFinalized)
	require.True(t, winner.req.LoggedIn)
	require.Equal(t, []byte(winner.req.Claims.UserID), winner.req.ConnectorData)
	_, err := h.finalizeLogin(ctx, connector.Identity{UserID: "late"}, req, nil)
	require.ErrorIs(t, err, errLoginAlreadyFinalized)
	stored, err := h.Storage.GetAuthRequest(ctx, req.ID)
	require.NoError(t, err)
	require.Equal(t, winner.req, stored)
}

type failingLoginStorage struct {
	storage.Storage
	err error
}

func (s failingLoginStorage) CreateOfflineSessions(context.Context, storage.OfflineSessions) error {
	return s.err
}

func (s failingLoginStorage) CreateUserIdentity(context.Context, storage.UserIdentity) error {
	return s.err
}

func TestFinalizeLoginStorageFailure(t *testing.T) {
	for name, profile := range map[string]bool{"profile": true, "offline": false} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DEX_SESSIONS_ENABLED", "true")
			_, h := newTestHandler(t, func(c *testFlowConfig) {
				if profile {
					c.SessionConfig = &session.Config{AbsoluteLifetime: time.Hour, ValidIfNotUsedFor: time.Hour}
				}
			})
			ctx := t.Context()
			req := storage.AuthRequest{ID: "request", ClientID: "app", ConnectorID: "mock", Scopes: []string{"offline_access"}, Expiry: time.Now().Add(time.Hour)}
			require.NoError(t, h.Storage.CreateClient(ctx, storage.Client{ID: req.ClientID}))
			require.NoError(t, h.Storage.CreateAuthRequest(ctx, req))
			store := h.Storage
			failure := errors.New("write failed")
			h.Storage = failingLoginStorage{store, failure}
			login := func() error {
				_, err := h.finalizeLogin(ctx, connector.Identity{UserID: "user"}, req, mock.NewCallbackConnector(h.Logger))
				return err
			}
			require.ErrorIs(t, login(), failure)
			saved, err := store.GetAuthRequest(ctx, req.ID)
			require.NoError(t, err)
			require.Equal(t, !profile, saved.LoggedIn)
			h.Storage = store
			if profile {
				require.NoError(t, login())
			} else {
				require.ErrorIs(t, login(), errLoginAlreadyFinalized)
			}
		})
	}
}
