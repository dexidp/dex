package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/connector/mock"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

func TestHandleTokenExchangeConnectorError(t *testing.T) {
	tests := []struct {
		name               string
		connectorErr       error
		expectedCode       int
		expectedError      string
		expectedRetryAfter string
	}{
		{
			name:          "subject-token-does-not-verify",
			connectorErr:  errors.New("mock: subject token does not verify"),
			expectedCode:  http.StatusBadRequest,
			expectedError: oauth2.InvalidRequest,
		},
		{
			name:               "upstream-unavailable",
			connectorErr:       &connector.UpstreamUnavailableError{Err: errors.New("mock: upstream unreachable")},
			expectedCode:       http.StatusServiceUnavailable,
			expectedError:      oauth2.ServerError,
			expectedRetryAfter: "30",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			httpServer, s := newTestServer(t, func(c *Config) {
				c.Storage.CreateClient(ctx, storage.Client{
					ID:     "client_1",
					Secret: "secret_1",
				})
			})
			defer httpServer.Close()
			mockConn, ok := s.connectors.Cached("mock")
			require.True(t, ok)
			mockConn.Connector.(*mock.Callback).TokenIdentityErr = tc.connectorErr
			vals := make(url.Values)
			vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
			vals.Set("connector_id", "mock")
			vals.Set("scope", "openid")
			vals.Set("requested_token_type", oauth2.TokenTypeAccess)
			vals.Set("subject_token_type", oauth2.TokenTypeID)
			vals.Set("subject_token", "foobar")
			vals.Set("client_id", "client_1")
			vals.Set("client_secret", "secret_1")
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
			req.Header.Set("content-type", "application/x-www-form-urlencoded")

			s.ServeHTTP(rr, req)

			require.Equal(t, tc.expectedCode, rr.Code, rr.Body.String())
			var res struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&res))
			require.Equal(t, tc.expectedError, res.Error)
			require.Equal(t, tc.expectedRetryAfter, rr.Result().Header.Get("Retry-After"))
		})
	}
}

func TestHandleTokenExchange(t *testing.T) {
	tests := []struct {
		name               string
		scope              string
		requestedTokenType string
		subjectTokenType   string
		subjectToken       string

		expectedCode      int
		expectedTokenType string
	}{
		{
			"id-for-acccess",
			"openid",
			oauth2.TokenTypeAccess,
			oauth2.TokenTypeID,
			"foobar",
			http.StatusOK,
			oauth2.TokenTypeAccess,
		},
		{
			"id-for-id",
			"openid",
			oauth2.TokenTypeID,
			oauth2.TokenTypeID,
			"foobar",
			http.StatusOK,
			oauth2.TokenTypeID,
		},
		{
			"id-for-default",
			"openid",
			"",
			oauth2.TokenTypeID,
			"foobar",
			http.StatusOK,
			oauth2.TokenTypeAccess,
		},
		{
			"access-for-access",
			"openid",
			oauth2.TokenTypeAccess,
			oauth2.TokenTypeAccess,
			"foobar",
			http.StatusOK,
			oauth2.TokenTypeAccess,
		},
		{
			"missing-subject_token_type",
			"openid",
			oauth2.TokenTypeAccess,
			"",
			"foobar",
			http.StatusBadRequest,
			"",
		},
		{
			"missing-subject_token",
			"openid",
			oauth2.TokenTypeAccess,
			oauth2.TokenTypeAccess,
			"",
			http.StatusBadRequest,
			"",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			httpServer, s := newTestServer(t, func(c *Config) {
				c.Storage.CreateClient(ctx, storage.Client{
					ID:     "client_1",
					Secret: "secret_1",
				})
			})
			defer httpServer.Close()
			vals := make(url.Values)
			vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
			setNonEmpty(vals, "connector_id", "mock")
			setNonEmpty(vals, "scope", tc.scope)
			setNonEmpty(vals, "requested_token_type", tc.requestedTokenType)
			setNonEmpty(vals, "subject_token_type", tc.subjectTokenType)
			setNonEmpty(vals, "subject_token", tc.subjectToken)
			setNonEmpty(vals, "client_id", "client_1")
			setNonEmpty(vals, "client_secret", "secret_1")

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
			req.Header.Set("content-type", "application/x-www-form-urlencoded")

			s.ServeHTTP(rr, req)

			require.Equal(t, tc.expectedCode, rr.Code, rr.Body.String())
			require.Equal(t, "application/json", rr.Result().Header.Get("content-type"))
			if tc.expectedCode == http.StatusOK {
				var res tokens.Response
				err := json.NewDecoder(rr.Result().Body).Decode(&res)
				require.NoError(t, err)
				require.Equal(t, tc.expectedTokenType, res.IssuedTokenType)
			}
		})
	}
}

func TestHandleTokenExchangeInvalidSubjectTokenType(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Storage.CreateClient(ctx, storage.Client{
			ID:     "client_1",
			Secret: "secret_1",
		})
	})
	defer httpServer.Close()
	vals := make(url.Values)
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	vals.Set("connector_id", "mock")
	vals.Set("subject_token_type", oauth2.TokenTypeRefresh)
	vals.Set("subject_token", "foobar")
	vals.Set("client_id", "client_1")
	vals.Set("client_secret", "secret_1")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")

	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), `"error":"invalid_request"`)
}

func TestHandleTokenExchangeLogsSuccess(t *testing.T) {
	ctx := t.Context()
	var logBuf bytes.Buffer
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		c.Storage.CreateClient(ctx, storage.Client{
			ID:     "client_1",
			Secret: "secret_1",
		})
	})
	defer httpServer.Close()

	vals := make(url.Values)
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	vals.Set("connector_id", "mock")
	vals.Set("scope", "openid")
	vals.Set("requested_token_type", oauth2.TokenTypeAccess)
	vals.Set("subject_token_type", oauth2.TokenTypeID)
	vals.Set("subject_token", "foobar")
	vals.Set("client_id", "client_1")
	vals.Set("client_secret", "secret_1")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")

	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var found map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["msg"] == "token exchange successful" {
			found = entry
			break
		}
	}
	require.NotNil(t, found, "expected \"token exchange successful\" log line, got: %s", logBuf.String())
	require.Equal(t, "INFO", found["level"])
	require.Equal(t, "mock", found["connector_id"])
	require.Equal(t, "client_1", found["client_id"])
	require.Equal(t, "0-385-28089-0", found["user_id"])
	require.Equal(t, "Kilgore Trout", found["username"])
	require.Equal(t, "kilgore@kilgore.trout", found["email"])
	require.Equal(t, []any{"authors"}, found["groups"])
	require.Equal(t, oauth2.TokenTypeID, found["subject_token_type"])
	require.Equal(t, oauth2.TokenTypeAccess, found["requested_token_type"])
}

func TestHandleTokenExchangeRejectsRequestedTokenTypeBeforeConnector(t *testing.T) {
	ctx := t.Context()
	var logBuf bytes.Buffer
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		c.Storage.CreateClient(ctx, storage.Client{
			ID:     "client_1",
			Secret: "secret_1",
		})
	})
	defer httpServer.Close()
	vals := make(url.Values)
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	vals.Set("connector_id", "mock")
	vals.Set("requested_token_type", oauth2.TokenTypeIDJAG)
	vals.Set("subject_token_type", oauth2.TokenTypeID)
	vals.Set("subject_token", "foobar")
	vals.Set("client_id", "client_1")
	vals.Set("client_secret", "secret_1")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")

	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.NotContains(t, logBuf.String(), "token exchange successful")
}

func TestHandleTokenExchangeConnectorGrantTypeRestriction(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Storage.CreateClient(ctx, storage.Client{
			ID:     "client_1",
			Secret: "secret_1",
		})
	})
	defer httpServer.Close()

	// Restrict mock connector to authorization_code only
	err := s.storage.UpdateConnector(ctx, "mock", func(c storage.Connector) (storage.Connector, error) {
		c.GrantTypes = []string{oauth2.GrantTypeAuthorizationCode}
		return c, nil
	})
	require.NoError(t, err)
	// Clear cached connector to pick up new grant types
	s.connectors.Close("mock")

	vals := make(url.Values)
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	vals.Set("connector_id", "mock")
	vals.Set("scope", "openid")
	vals.Set("requested_token_type", oauth2.TokenTypeAccess)
	vals.Set("subject_token_type", oauth2.TokenTypeID)
	vals.Set("subject_token", "foobar")
	vals.Set("client_id", "client_1")
	vals.Set("client_secret", "secret_1")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")

	s.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}

func TestHandleTokenExchangeAllowedConnectors(t *testing.T) {
	tests := []struct {
		name              string
		allowedConnectors []string
		expectedCode      int
	}{
		{
			name:              "connector in allowed list",
			allowedConnectors: []string{"mock"},
			expectedCode:      http.StatusOK,
		},
		{
			name:              "connector matches non-first entry in allowed list",
			allowedConnectors: []string{"other", "mock"},
			expectedCode:      http.StatusOK,
		},
		{
			name:              "connector not in allowed list",
			allowedConnectors: []string{"other"},
			expectedCode:      http.StatusBadRequest,
		},
		{
			name:              "empty allowed list permits any connector",
			allowedConnectors: nil,
			expectedCode:      http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			httpServer, s := newTestServer(t, func(c *Config) {
				c.Storage.CreateClient(ctx, storage.Client{
					ID:                "client_1",
					Secret:            "secret_1",
					AllowedConnectors: tc.allowedConnectors,
				})
			})
			defer httpServer.Close()

			vals := make(url.Values)
			vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
			vals.Set("connector_id", "mock")
			vals.Set("scope", "openid")
			vals.Set("requested_token_type", oauth2.TokenTypeAccess)
			vals.Set("subject_token_type", oauth2.TokenTypeID)
			vals.Set("subject_token", "foobar")
			vals.Set("client_id", "client_1")
			vals.Set("client_secret", "secret_1")

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
			req.Header.Set("content-type", "application/x-www-form-urlencoded")

			s.ServeHTTP(rr, req)

			require.Equal(t, tc.expectedCode, rr.Code, rr.Body.String())
			if tc.expectedCode == http.StatusBadRequest {
				require.Contains(t, rr.Body.String(), "Connector not allowed",
					"rejection must be for the connector policy, not an unrelated reason")
			}
		})
	}
}

// createLockedIdentity stores an identity for a user who is locked for an hour.
func createLockedIdentity(t *testing.T, s *Server, userID, connectorID string) {
	t.Helper()
	require.NoError(t, s.storage.CreateUserIdentity(t.Context(), storage.UserIdentity{
		UserID:              userID,
		ConnectorID:         connectorID,
		Claims:              storage.Claims{UserID: userID},
		Consents:            map[string][]string{},
		MFASecrets:          map[string]*storage.MFASecret{},
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{},
		CreatedAt:           time.Now(),
		LastLogin:           time.Now(),
		BlockedUntil:        time.Now().Add(time.Hour),
	}))
}

func unlockIdentity(t *testing.T, s *Server, userID, connectorID string) {
	t.Helper()
	require.NoError(t, s.storage.UpdateUserIdentity(t.Context(), userID, connectorID, func(ui storage.UserIdentity) (storage.UserIdentity, error) {
		ui.BlockedUntil = time.Time{}
		return ui, nil
	}))
}

// TestHandleTokenExchangeLockedAccountDenied verifies token exchange enforces
// the account lock like the password and refresh grants do.
func TestHandleTokenExchangeLockedAccountDenied(t *testing.T) {
	for _, requestedTokenType := range []string{oauth2.TokenTypeAccess, oauth2.TokenTypeID} {
		t.Run(requestedTokenType, func(t *testing.T) {
			var logBuf bytes.Buffer
			httpServer, s := newTestServerWithSessions(t, func(c *Config) {
				c.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))
				require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: "client_1", Secret: "secret_1"}))
			})
			defer httpServer.Close()

			vals := make(url.Values)
			vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
			vals.Set("connector_id", "mock")
			vals.Set("scope", "openid")
			vals.Set("requested_token_type", requestedTokenType)
			vals.Set("subject_token_type", oauth2.TokenTypeID)
			vals.Set("subject_token", "foobar")
			vals.Set("client_id", "client_1")
			vals.Set("client_secret", "secret_1")

			// A user with no stored identity has never been locked.
			rr := postToken(t, s, httpServer, vals)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

			logBuf.Reset()
			createLockedIdentity(t, s, "0-385-28089-0", "mock")
			rr = postToken(t, s, httpServer, vals)
			require.Equal(t, http.StatusBadRequest, rr.Code, "locked account must not get tokens: %s", rr.Body.String())
			require.Contains(t, rr.Body.String(), oauth2.InvalidGrant)
			require.NotContains(t, logBuf.String(), "token exchange successful")

			unlockIdentity(t, s, "0-385-28089-0", "mock")
			rr = postToken(t, s, httpServer, vals)
			require.Equal(t, http.StatusOK, rr.Code, "unlocked account should get tokens: %s", rr.Body.String())
		})
	}
}

// An exchange without an actor token must not drop what an external subject
// token says about actors.
func TestHandleTokenExchangeActorClaims(t *testing.T) {
	for _, tc := range []struct {
		name        string
		claims      map[string]any
		tokenType   string
		description string
	}{
		{name: "no actor claims", claims: map[string]any{"sub": "1"}},
		{name: "act", claims: map[string]any{"act": map[string]any{"sub": "workload"}}, description: "delegated subject tokens require an actor_token"},
		{name: "act on an access token is not visible", claims: map[string]any{"act": map[string]any{"sub": "workload"}}, tokenType: oauth2.TokenTypeAccess},
		{name: "may_act names the client", claims: map[string]any{"may_act": map[string]any{"client_id": "client_1", "email": "a@example.com"}}},
		{name: "may_act names another client", claims: map[string]any{"may_act": map[string]any{"client_id": "client_2"}}, description: "may_act"},
		{name: "may_act names a subject", claims: map[string]any{"may_act": map[string]any{"client_id": "client_1", "sub": "workload"}}, description: "may_act"},
		{name: "may_act has an unknown member", claims: map[string]any{"may_act": map[string]any{"client_id": "client_1", "tenant": "a"}}, description: "may_act"},
		{name: "may_act identifies nobody", claims: map[string]any{"may_act": map[string]any{"email": "a@example.com"}}, description: "may_act"},
		{name: "may_act is not an object", claims: map[string]any{"may_act": "client_1"}, description: "may_act"},
		{name: "may_act is null", claims: map[string]any{"may_act": nil}, description: "may_act"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, s := newTestServer(t, func(c *Config) {
				require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: "client_1", Secret: "secret_1"}))
			})
			defer httpServer.Close()
			conn, ok := s.connectors.Cached("mock")
			require.True(t, ok)
			conn.Connector.(*mock.Callback).Claims = tc.claims

			tokenType := tc.tokenType
			if tokenType == "" {
				tokenType = oauth2.TokenTypeID
			}
			vals := make(url.Values)
			vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
			vals.Set("connector_id", "mock")
			vals.Set("scope", "openid")
			vals.Set("subject_token_type", tokenType)
			vals.Set("subject_token", "foobar")
			vals.Set("client_id", "client_1")
			vals.Set("client_secret", "secret_1")
			rr := postToken(t, s, httpServer, vals)
			if tc.description == "" {
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				return
			}
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			require.Contains(t, rr.Body.String(), tc.description)
		})
	}
}
