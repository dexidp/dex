package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

// newRevocationTestServer serves the token revocation endpoint with one local
// password user and two clients, "test" and "other".
func newRevocationTestServer(t *testing.T, updateConfig func(c *Config)) *Server {
	t.Helper()

	httpServer, s := newTestServer(t, func(c *Config) {
		c.PasswordConnector = "local"
		if updateConfig != nil {
			updateConfig(c)
		}
	})
	t.Cleanup(httpServer.Close)
	seedLocalPasswordDB(t, s)
	require.NoError(t, s.storage.CreateClient(t.Context(), storage.Client{
		ID:           "other",
		Secret:       "other-secret",
		RedirectURIs: []string{"https://other.example.com/callback"},
	}))
	return s
}

// passwordGrantTokens issues tokens to the "test" client with the password grant.
func passwordGrantTokens(t *testing.T, s *Server) tokenResponse {
	t.Helper()

	form := url.Values{
		"grant_type": {"password"},
		"scope":      {"openid email offline_access"},
		"username":   {"user@example.com"},
		"password":   {"secret"},
	}
	rr := postForm(s, "/token", form, "test", "barfoo")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var resp tokenResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.RefreshToken)
	return resp
}

func postForm(s *Server, p string, form url.Values, clientID, clientSecret string) *httptest.ResponseRecorder {
	u := s.issuerURL.URL
	u.Path = path.Join(u.Path, p)
	req := httptest.NewRequest(http.MethodPost, u.String(), bytes.NewBufferString(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if clientID != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr
}

func revoke(s *Server, token, clientID, clientSecret string) *httptest.ResponseRecorder {
	return postForm(s, "/token/revoke", url.Values{"token": {token}}, clientID, clientSecret)
}

func oauth2ErrorCode(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp), rr.Body.String())
	return resp.Error
}

func TestRevokeRefreshToken(t *testing.T) {
	s := newRevocationTestServer(t, nil)
	tokens := passwordGrantTokens(t, s)

	var token internal.RefreshToken
	require.NoError(t, internal.Unmarshal(tokens.RefreshToken, &token))
	refresh, err := s.storage.GetRefresh(t.Context(), token.RefreshId)
	require.NoError(t, err)

	rr := revoke(s, tokens.RefreshToken, "test", "barfoo")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Empty(t, rr.Body.String())
	assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))

	_, err = s.storage.GetRefresh(t.Context(), token.RefreshId)
	require.ErrorIs(t, err, storage.ErrNotFound, "the refresh token must be deleted")
	offline, err := s.storage.GetOfflineSessions(t.Context(), refresh.Claims.UserID, refresh.ConnectorID)
	require.NoError(t, err)
	assert.NotContains(t, offline.Refresh, "test", "the offline session must not reference the revoked token")

	rr = doRefreshGrant(t, s, tokens.RefreshToken, 0)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Equal(t, "invalid_grant", oauth2ErrorCode(t, rr))

	// Revoking it again is not an error (RFC 7009 §2.2).
	rr = revoke(s, tokens.RefreshToken, "test", "barfoo")
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

func TestRevokeRefreshTokenErrors(t *testing.T) {
	s := newRevocationTestServer(t, nil)
	tokens := passwordGrantTokens(t, s)

	tests := []struct {
		name         string
		form         url.Values
		clientID     string
		clientSecret string
		wantStatus   int
		wantError    string
	}{
		{
			name:         "unknown token",
			form:         url.Values{"token": {"unknown"}},
			clientID:     "test",
			clientSecret: "barfoo",
			wantStatus:   http.StatusOK,
		},
		{
			name:         "token hint is ignored",
			form:         url.Values{"token": {"unknown"}, "token_type_hint": {"access_token"}},
			clientID:     "test",
			clientSecret: "barfoo",
			wantStatus:   http.StatusOK,
		},
		{
			name:       "no client authentication",
			form:       url.Values{"token": {tokens.RefreshToken}},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_client",
		},
		{
			name:         "wrong client secret",
			form:         url.Values{"token": {tokens.RefreshToken}},
			clientID:     "test",
			clientSecret: "wrong",
			wantStatus:   http.StatusUnauthorized,
			wantError:    "invalid_client",
		},
		{
			name:         "token of another client",
			form:         url.Values{"token": {tokens.RefreshToken}},
			clientID:     "other",
			clientSecret: "other-secret",
			wantStatus:   http.StatusBadRequest,
			wantError:    "invalid_grant",
		},
		{
			name:         "access token",
			form:         url.Values{"token": {tokens.AccessToken}},
			clientID:     "test",
			clientSecret: "barfoo",
			wantStatus:   http.StatusBadRequest,
			wantError:    "unsupported_token_type",
		},
		{
			name:         "ID token",
			form:         url.Values{"token": {tokens.IDToken}},
			clientID:     "test",
			clientSecret: "barfoo",
			wantStatus:   http.StatusBadRequest,
			wantError:    "unsupported_token_type",
		},
		{
			name:         "no token",
			form:         url.Values{},
			clientID:     "test",
			clientSecret: "barfoo",
			wantStatus:   http.StatusBadRequest,
			wantError:    "invalid_request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := postForm(s, "/token/revoke", tt.form, tt.clientID, tt.clientSecret)
			require.Equal(t, tt.wantStatus, rr.Code, rr.Body.String())
			if tt.wantError != "" {
				assert.Equal(t, tt.wantError, oauth2ErrorCode(t, rr))
			}
		})
	}

	// None of the refused requests revoked the token.
	rr := doRefreshGrant(t, s, tokens.RefreshToken, 0)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

func TestRevokeSignedTokens(t *testing.T) {
	for _, alg := range []jose.SignatureAlgorithm{jose.EdDSA, jose.MLDSA44, jose.MLDSA65, jose.MLDSA87} {
		t.Run(string(alg), func(t *testing.T) {
			s := newRevocationTestServer(t, func(c *Config) {
				cfg := signer.LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: alg}
				sig, err := cfg.Open(t.Context(), c.Storage, time.Hour, time.Now, c.Logger)
				require.NoError(t, err)
				c.Signer = sig
			})
			tokens := passwordGrantTokens(t, s)
			for _, token := range []string{tokens.AccessToken, tokens.IDToken} {
				rr := revoke(s, token, "test", "barfoo")
				require.Equal(t, http.StatusBadRequest, rr.Code)
				require.Equal(t, "unsupported_token_type", oauth2ErrorCode(t, rr))
			}
		})
	}
}

func TestRevokeRefreshTokenMethodNotAllowed(t *testing.T) {
	s := newRevocationTestServer(t, nil)

	req := httptest.NewRequest(http.MethodGet, s.issuerURL.String()+"/token/revoke", nil)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	assert.Contains(t, rr.Header().Get("Allow"), http.MethodPost)
}

// failingRefreshStorage fails every read of a refresh token.
type failingRefreshStorage struct {
	storage.Storage
}

func (s *failingRefreshStorage) GetRefresh(context.Context, string) (storage.RefreshToken, error) {
	return storage.RefreshToken{}, errors.New("storage unavailable")
}

func TestRevokeRefreshTokenStorageFailure(t *testing.T) {
	var store *failingRefreshStorage
	s := newRevocationTestServer(t, func(c *Config) {
		store = &failingRefreshStorage{Storage: memory.New(newLogger(t))}
		c.Storage = store
	})

	rr := revoke(s, "some-refresh-token", "test", "barfoo")
	require.Equal(t, http.StatusServiceUnavailable, rr.Code, rr.Body.String())
	assert.Equal(t, "server_error", oauth2ErrorCode(t, rr))
	assert.Equal(t, "5", rr.Header().Get("Retry-After"))
}

func TestRevocationEndpointInDiscovery(t *testing.T) {
	s := newRevocationTestServer(t, nil)

	discovery := discoveryDocument(t, s)
	assert.Equal(t, s.issuerURL.String()+"/token/revoke", discovery["revocation_endpoint"])
	assert.Equal(t, []any{"client_secret_basic", "client_secret_post"}, discovery["revocation_endpoint_auth_methods_supported"])
}

func discoveryDocument(t *testing.T, s *Server) map[string]any {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, s.issuerURL.String()+"/.well-known/openid-configuration", nil)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var doc map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &doc))
	return doc
}
