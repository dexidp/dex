package userinfo

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

const testIssuer = "https://test.tech/non-root-path"

// endedSessions reports sessions as enabled and every one of them as ended.
type endedSessions struct{}

func (endedSessions) Enabled() bool { return true }

func (endedSessions) Alive(context.Context, string) bool { return false }

func testTokenIssuer(t *testing.T, s storage.Storage, sig signer.Signer, now func() time.Time) *tokens.Issuer {
	t.Helper()
	issURL, err := url.Parse(testIssuer)
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	issuer := tokens.NewIssuer(s, sig, *issURL, tokens.NewExpiryPolicy(time.Hour, nil, logger), now, logger)
	issuer.Sessions = endedSessions{}
	return issuer
}

func signAccessToken(t *testing.T, issuer *tokens.Issuer, clientID, sessionID string) string {
	t.Helper()
	token, _, err := issuer.SignAccessToken(context.Background(), tokens.Authorization{
		Client:      storage.Client{ID: clientID},
		Claims:      storage.Claims{UserID: "1", Username: "jane", Email: "jane@example.com"},
		Scopes:      []string{"openid", "email"},
		ConnectorID: "test",
		SessionID:   sessionID,
	})
	require.NoError(t, err)
	return token
}

func TestUserInfo(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	sig, err := signer.NewMockSigner(nil)
	require.NoError(t, err)
	store := memory.New(logger)
	require.NoError(t, store.CreateClient(t.Context(), storage.Client{ID: "standalone"}))
	require.NoError(t, store.CreateClient(t.Context(), storage.Client{ID: "bound", RefreshTokenLifetime: storage.RefreshTokenLifetimeSession}))

	issuer := testTokenIssuer(t, store, sig, time.Now)
	expiredIssuer := testTokenIssuer(t, store, sig, func() time.Time { return time.Now().Add(-2 * time.Hour) })
	h := &Handler{TokenIssuer: issuer, Logger: logger}

	tests := []struct {
		name             string
		authorization    string
		wantStatus       int
		wantError        string
		wantAuthenticate string
	}{
		{
			name:          "valid access token",
			authorization: "Bearer " + signAccessToken(t, issuer, "standalone", ""),
			wantStatus:    http.StatusOK,
		},
		{
			name:             "no authorization header",
			wantStatus:       http.StatusUnauthorized,
			wantError:        "access_denied",
			wantAuthenticate: "Bearer",
		},
		{
			name:             "malformed token",
			authorization:    "Bearer not-a-jwt",
			wantStatus:       http.StatusUnauthorized,
			wantError:        "invalid_token",
			wantAuthenticate: `Bearer error="invalid_token"`,
		},
		{
			name:             "expired token",
			authorization:    "Bearer " + signAccessToken(t, expiredIssuer, "standalone", ""),
			wantStatus:       http.StatusUnauthorized,
			wantError:        "invalid_token",
			wantAuthenticate: `Bearer error="invalid_token"`,
		},
		{
			name:             "ended session of a session-bound client",
			authorization:    "Bearer " + signAccessToken(t, issuer, "bound", "ended"),
			wantStatus:       http.StatusUnauthorized,
			wantError:        "invalid_token",
			wantAuthenticate: `Bearer error="invalid_token"`,
		},
		{
			name:          "ended session of a standalone client",
			authorization: "Bearer " + signAccessToken(t, issuer, "standalone", "ended"),
			wantStatus:    http.StatusOK,
		},
		{
			name:             "deleted client",
			authorization:    "Bearer " + signAccessToken(t, issuer, "deleted", ""),
			wantStatus:       http.StatusUnauthorized,
			wantError:        "invalid_token",
			wantAuthenticate: `Bearer error="invalid_token"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, testIssuer+"/userinfo", nil)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}
			rr := httptest.NewRecorder()
			h.handle(rr, req)

			require.Equal(t, tc.wantStatus, rr.Code, rr.Body.String())
			require.Equal(t, tc.wantAuthenticate, rr.Header().Get("WWW-Authenticate"))

			var body map[string]any
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
			if tc.wantError != "" {
				require.Equal(t, tc.wantError, body["error"])
				return
			}
			require.Equal(t, "jane@example.com", body["email"])
		})
	}
}
