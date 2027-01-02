package authflow

import (
	"context"
	"crypto"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/connector/mock"
	"github.com/dexidp/dex/server/mfa"
	"github.com/dexidp/dex/storage"
)

// Keep the original request around to model a caller that read it before login.
func firstLogin(t *testing.T, h *testServer) (storage.AuthRequest, storage.AuthRequest) {
	t.Helper()
	ctx := t.Context()
	req := storage.AuthRequest{
		ID:            storage.NewID(),
		ClientID:      "app",
		ConnectorID:   "mock",
		RedirectURI:   "https://client.example/callback",
		ResponseTypes: []string{"code"},
		Scopes:        []string{"openid", "groups"},
		HMACKey:       storage.NewHMACKey(crypto.SHA256),
		Expiry:        h.Now().Add(time.Hour),
	}
	client := storage.Client{ID: req.ClientID, RedirectURIs: []string{req.RedirectURI}}
	require.NoError(t, h.Storage.CreateClient(ctx, client))
	require.NoError(t, h.Storage.CreateAuthRequest(ctx, req))
	id := connector.Identity{UserID: "first", Groups: []string{"original"}, ConnectorData: []byte("original")}
	first, err := h.finalizeLogin(ctx, id, req, nil)
	require.NoError(t, err)
	require.Equal(t, id.UserID, first.Claims.UserID)
	h.Now = func() time.Time { return first.AuthTime.Add(time.Minute) }
	return req, first
}

func TestAuthorizationCodePreservesAuthenticatedSubject(t *testing.T) {
	_, h := newTestHandler(t, nil)
	ctx := t.Context()
	req, first := firstLogin(t, h)
	next := h.buildContinueURL(first)
	other := connector.Identity{UserID: "second", ConnectorData: []byte("replacement")}
	_, conflict := h.finalizeLogin(ctx, other, req, nil)

	// Check the code the dispatcher actually persisted for the first continuation.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, next, nil))
	require.Equal(t, http.StatusSeeOther, w.Code)
	location, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	codeID := location.Query().Get("code")
	require.NotEmpty(t, codeID)
	code, err := h.Storage.GetAuthCode(ctx, codeID)
	require.NoError(t, err)
	require.Equal(t, first.ConnectorID, code.ConnectorID)
	require.Equal(t, first.Claims, code.Claims)
	require.Equal(t, first.ConnectorData, code.ConnectorData)
	require.Equal(t, first.AuthTime, code.AuthTime)
	require.Error(t, conflict)
}

func TestMFAValidationIsBoundToAuthenticatedSubject(t *testing.T) {
	ctx := t.Context()
	providers := map[string]mfa.Provider{"otp": mfa.NewTOTPProvider("test", nil)}
	_, h := newTestHandler(t, func(c *testFlowConfig) {
		c.MFAProviders = providers
		c.DefaultMFAChain = []string{"otp"}
	})
	req, first := firstLogin(t, h)
	require.False(t, first.MFAValidated)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.buildContinueURL(first), nil))
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, h.buildMFAURL(first), w.Header().Get("Location"))

	// Model the completion of a verified factor, as in mfa.TestCompleteStep.
	steps := mfa.Handler{
		Storage:         h.Storage,
		Connectors:      h.Connectors,
		IssuerURL:       h.IssuerURL,
		MFAProviders:    providers,
		DefaultMFAChain: h.DefaultMFAChain,
	}
	_, err := steps.CompleteStep(ctx, first, "otp")
	require.NoError(t, err)
	validated, err := h.Storage.GetAuthRequest(ctx, req.ID)
	require.NoError(t, err)
	require.True(t, validated.MFAValidated)
	require.Equal(t, first.Claims.UserID, validated.Claims.UserID)

	_, conflict := h.finalizeLogin(ctx, connector.Identity{UserID: "second"}, req, nil)
	saved, err := h.Storage.GetAuthRequest(ctx, req.ID)
	require.NoError(t, err)
	require.True(t, saved.MFAValidated)
	require.Equal(t, validated.ConnectorID, saved.ConnectorID)
	require.Equal(t, validated.Claims.UserID, saved.Claims.UserID)
	require.Error(t, conflict)
}

func TestRepeatedLoginPreservesOriginalClaims(t *testing.T) {
	ctx := t.Context()
	_, h := newTestHandler(t, nil)
	req, first := firstLogin(t, h)
	repeated := connector.Identity{
		UserID:        first.Claims.UserID,
		Groups:        []string{"changed"},
		ConnectorData: []byte("replacement"),
	}
	// Regardless of the retry policy, a second result cannot replace the first.
	got, retryErr := h.finalizeLogin(ctx, repeated, req, nil)
	saved, err := h.Storage.GetAuthRequest(ctx, req.ID)
	require.NoError(t, err)
	require.Equal(t, first, saved)
	if retryErr == nil {
		require.Equal(t, first, got)
	}
}

type offlineUpdateFailure struct {
	storage.Storage
	err error
}

func (s offlineUpdateFailure) UpdateOfflineSessions(context.Context, string, string, func(storage.OfflineSessions) (storage.OfflineSessions, error)) error {
	return s.err
}

// The presence of an offline session does not prove this login updated it.
func TestFinalizeLoginOfflineUpdateFailure(t *testing.T) {
	ctx := t.Context()
	_, h := newTestHandler(t, nil)
	req := storage.AuthRequest{
		ID:          storage.NewID(),
		ClientID:    "app",
		ConnectorID: "mock",
		Scopes:      []string{"openid", "offline_access"},
		Expiry:      h.Now().Add(time.Hour),
	}
	store := h.Storage
	require.NoError(t, store.CreateClient(ctx, storage.Client{ID: req.ClientID}))
	require.NoError(t, store.CreateAuthRequest(ctx, req))
	id := connector.Identity{UserID: "first", ConnectorData: []byte("new")}
	require.NoError(t, store.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID:        id.UserID,
		ConnID:        req.ConnectorID,
		ConnectorData: []byte("previous"),
		Refresh:       map[string]*storage.RefreshTokenRef{"other": {ID: "keep", ClientID: "other"}},
	}))

	conn := mock.NewCallbackConnector(h.Logger)
	failure := errors.New("offline update failed")
	h.Storage = offlineUpdateFailure{store, failure}
	_, err := h.finalizeLogin(ctx, id, req, conn)
	require.ErrorIs(t, err, failure)
	partial, err := store.GetAuthRequest(ctx, req.ID)
	require.NoError(t, err)
	require.True(t, partial.LoggedIn)

	// An immediate retry cannot claim success while the write is still failing.
	_, err = h.finalizeLogin(ctx, id, partial, conn)
	require.Error(t, err)
	offline, err := store.GetOfflineSessions(ctx, id.UserID, req.ConnectorID)
	require.NoError(t, err)
	require.Equal(t, []byte("previous"), offline.ConnectorData)
	require.NotNil(t, offline.Refresh["other"])
	require.Equal(t, "keep", offline.Refresh["other"].ID)
}
