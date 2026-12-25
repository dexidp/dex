package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/storage"
)

func TestHandlePassword(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name                  string
		scopes                string
		offlineSessionCreated bool
	}{
		{
			name:                  "Password login, request refresh token",
			scopes:                "openid offline_access email",
			offlineSessionCreated: true,
		},
		{
			name:                  "Password login",
			scopes:                "openid email",
			offlineSessionCreated: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup a dex server.
			httpServer, s := newTestServer(t, func(c *Config) {
				c.PasswordConnector = "test"
				c.Now = time.Now
			})
			defer httpServer.Close()

			mockConnectorDataTestStorage(t, s.storage)

			makeReq := func(username, password string) *httptest.ResponseRecorder {
				u, err := url.Parse(s.issuerURL.String())
				require.NoError(t, err)

				u.Path = path.Join(u.Path, "/token")
				v := url.Values{}
				v.Add("scope", tc.scopes)
				v.Add("grant_type", "password")
				v.Add("username", username)
				v.Add("password", password)

				req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded; param=value")
				req.SetBasicAuth("test", "barfoo")

				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, req)

				return rr
			}

			// Wrong resource owner credentials are an invalid grant (RFC 6749 §5.2).
			{
				rr := makeReq("test", "invalid")
				require.Equal(t, http.StatusBadRequest, rr.Code)

				var errResp struct {
					Error string `json:"error"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
				require.Equal(t, "invalid_grant", errResp.Error)
			}

			// Check that we received expected refresh token
			{
				rr := makeReq("test", "test")
				require.Equal(t, 200, rr.Code)

				var ref struct {
					Token string `json:"refresh_token"`
				}
				err := json.Unmarshal(rr.Body.Bytes(), &ref)
				require.NoError(t, err)

				newSess, err := s.storage.GetOfflineSessions(ctx, "0-385-28089-0", "test")
				if tc.offlineSessionCreated {
					require.NoError(t, err)
					require.Equal(t, `{"test": "true"}`, string(newSess.ConnectorData))
				} else {
					require.Error(t, storage.ErrNotFound, err)
				}
			}
		})
	}
}

func TestHandlePassword_LocalPasswordDBClaims(t *testing.T) {
	ctx := t.Context()

	// Setup a dex server.
	httpServer, s := newTestServer(t, func(c *Config) {
		c.PasswordConnector = "local"
	})
	defer httpServer.Close()

	// Client credentials for password grant.
	client := storage.Client{
		ID:           "test",
		Secret:       "barfoo",
		RedirectURIs: []string{"foo://bar.com/", "https://auth.example.com"},
	}
	require.NoError(t, s.storage.CreateClient(ctx, client))

	// Enable local connector.
	localConn := storage.Connector{
		ID:              "local",
		Type:            connectors.LocalConnector,
		Name:            "Email",
		ResourceVersion: "1",
	}
	require.NoError(t, s.storage.CreateConnector(ctx, localConn))
	_, err := s.connectors.Open(localConn)
	require.NoError(t, err)

	// Create a user in the password DB with groups and preferred_username.
	pw := "secret"
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	require.NoError(t, err)
	require.NoError(t, s.storage.CreatePassword(ctx, storage.Password{
		Email:             "user@example.com",
		Username:          "user-login",
		Name:              "User Full Name",
		EmailVerified:     boolPtr(false),
		PreferredUsername: "user-public",
		UserID:            "user-id",
		Groups:            []string{"team-a", "team-a/admins"},
		Hash:              hash,
	}))

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "/token")

	v := url.Values{}
	v.Add("scope", "openid profile email groups")
	v.Add("grant_type", "password")
	v.Add("username", "user@example.com")
	v.Add("password", pw)

	req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("test", "barfoo")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var tokenResponse struct {
		IDToken string `json:"id_token"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &tokenResponse))
	require.NotEmpty(t, tokenResponse.IDToken)

	p, err := oidc.NewProvider(ctx, httpServer.URL)
	require.NoError(t, err)
	idToken, err := p.Verifier(&oidc.Config{SkipClientIDCheck: true}).Verify(ctx, tokenResponse.IDToken)
	require.NoError(t, err)

	var claims struct {
		Name              string   `json:"name"`
		EmailVerified     bool     `json:"email_verified"`
		PreferredUsername string   `json:"preferred_username"`
		Groups            []string `json:"groups"`
	}
	require.NoError(t, idToken.Claims(&claims))
	require.Equal(t, "User Full Name", claims.Name)
	require.False(t, claims.EmailVerified)
	require.Equal(t, "user-public", claims.PreferredUsername)
	require.Equal(t, []string{"team-a", "team-a/admins"}, claims.Groups)
}

// TestHandlePasswordLockedAccountDenied covers the review on #5168: the
// password grant runs the same account-lock check the browser flow's finalize
// step does, or a locked account could still mint tokens.
func TestHandlePasswordLockedAccountDenied(t *testing.T) {
	var logBuf bytes.Buffer
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))
		c.PasswordConnector = "local"
		c.SessionConfig = testSessionConfig()
	})
	defer httpServer.Close()
	seedLocalPasswordDB(t, s)

	ctx := t.Context()
	require.NoError(t, s.storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:              "user-id",
		ConnectorID:         "local",
		Claims:              storage.Claims{UserID: "user-id", Email: "user@example.com"},
		Consents:            map[string][]string{},
		MFASecrets:          map[string]*storage.MFASecret{},
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{},
		CreatedAt:           time.Now(),
		LastLogin:           time.Now(),
		BlockedUntil:        time.Now().Add(time.Hour),
	}))

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "/token")

	makeReq := func() *httptest.ResponseRecorder {
		v := url.Values{}
		v.Add("scope", "openid email offline_access")
		v.Add("grant_type", "password")
		v.Add("username", "user@example.com")
		v.Add("password", "secret")

		req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("test", "barfoo")

		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		return rr
	}

	rr := makeReq()
	require.Equal(t, http.StatusBadRequest, rr.Code, "locked account must not get tokens: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), "invalid_grant")
	require.NotContains(t, logBuf.String(), "password grant successful")

	// Clear the block: the same credentials must succeed again.
	require.NoError(t, s.storage.UpdateUserIdentity(ctx, "user-id", "local", func(ui storage.UserIdentity) (storage.UserIdentity, error) {
		ui.BlockedUntil = time.Time{}
		return ui, nil
	}))
	rr = makeReq()
	require.Equal(t, http.StatusOK, rr.Code, "unlocked account should get tokens: %s", rr.Body.String())
	require.Contains(t, logBuf.String(), `msg="password grant successful" connector_id=local client_id=test user_id=user-id`)
}

// TestHandlePasswordAllowedConnectors verifies the password grant enforces the
// client's AllowedConnectors (mirrors TestHandleTokenExchangeAllowedConnectors
// and TestHandleRefreshTokenAllowedConnectors — every token grant must enforce it).
func TestHandlePasswordAllowedConnectors(t *testing.T) {
	tests := []struct {
		name              string
		allowedConnectors []string
		expectedCode      int
	}{
		{"connector in allowed list", []string{"test"}, http.StatusOK},
		{"connector matches non-first entry", []string{"other", "test"}, http.StatusOK},
		{"connector not in allowed list", []string{"other"}, http.StatusBadRequest},
		{"empty allowed list permits any connector", nil, http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			httpServer, s := newTestServer(t, func(c *Config) {
				c.PasswordConnector = "test"
				c.Now = time.Now
			})
			defer httpServer.Close()

			mockConnectorDataTestStorage(t, s.storage)
			require.NoError(t, s.storage.UpdateClient(ctx, "test", func(c storage.Client) (storage.Client, error) {
				c.AllowedConnectors = tc.allowedConnectors
				return c, nil
			}))

			u, err := url.Parse(s.issuerURL.String())
			require.NoError(t, err)
			u.Path = path.Join(u.Path, "/token")

			v := url.Values{}
			v.Add("scope", "openid email")
			v.Add("grant_type", "password")
			v.Add("username", "test")
			v.Add("password", "test")

			req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("test", "barfoo")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, tc.expectedCode, rr.Code, rr.Body.String())
			if tc.expectedCode == http.StatusBadRequest {
				require.Contains(t, rr.Body.String(), "Connector not allowed",
					"rejection must be for the connector policy, not an unrelated reason")
			}
		})
	}
}

func TestHandlePasswordConnectorID(t *testing.T) {
	tests := []struct {
		name              string
		flag              bool
		passwordConnector string
		connectorID       string
		grantTypes        []string // of the "other" connector
		username          string
		password          string
		wantCode          int
		wantConnector     string
	}{
		{
			name:              "flag off, connector_id is ignored",
			passwordConnector: "test",
			connectorID:       "other",
			username:          "test",
			password:          "test",
			wantCode:          http.StatusOK,
			wantConnector:     "test",
		},
		{
			name:        "flag off, no password connector",
			connectorID: "other",
			username:    "foo",
			password:    "bar",
			wantCode:    http.StatusBadRequest,
		},
		{
			name:              "password connector by default",
			flag:              true,
			passwordConnector: "test",
			username:          "test",
			password:          "test",
			wantCode:          http.StatusOK,
			wantConnector:     "test",
		},
		{
			name:              "password connector by name",
			flag:              true,
			passwordConnector: "test",
			connectorID:       "test",
			username:          "test",
			password:          "test",
			wantCode:          http.StatusOK,
			wantConnector:     "test",
		},
		{
			name:              "password connector closes the others",
			flag:              true,
			passwordConnector: "test",
			connectorID:       "other",
			grantTypes:        []string{"password"},
			username:          "foo",
			password:          "bar",
			wantCode:          http.StatusBadRequest,
		},
		{
			name:          "all connectors",
			flag:          true,
			connectorID:   "other",
			username:      "foo",
			password:      "bar",
			wantCode:      http.StatusOK,
			wantConnector: "other",
		},
		{
			name:        "all connectors, one without the password grant",
			flag:        true,
			connectorID: "other",
			grantTypes:  []string{"authorization_code"},
			username:    "foo",
			password:    "bar",
			wantCode:    http.StatusBadRequest,
		},
		{
			name:     "all connectors, no connector_id",
			flag:     true,
			username: "foo",
			password: "bar",
			wantCode: http.StatusBadRequest,
		},
		{
			name:        "all connectors, unknown connector",
			flag:        true,
			connectorID: "missing",
			username:    "foo",
			password:    "bar",
			wantCode:    http.StatusBadRequest,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEX_PASSWORD_GRANT_ALL_CONNECTORS", strconv.FormatBool(tc.flag))
			httpServer, s := newTestServer(t, func(c *Config) {
				c.PasswordConnector = tc.passwordConnector
				c.AllowedGrantTypes = []string{"password"}
				c.Now = time.Now
			})
			defer httpServer.Close()

			mockConnectorDataTestStorage(t, s.storage)
			require.NoError(t, s.storage.CreateConnector(t.Context(), storage.Connector{
				ID:              "other",
				Type:            "mockPassword",
				Name:            "Other",
				ResourceVersion: "1",
				Config:          []byte(`{"username": "foo", "password": "bar"}`),
				GrantTypes:      tc.grantTypes,
			}))

			v := url.Values{}
			v.Set("scope", "openid federated:id")
			v.Set("grant_type", "password")
			v.Set("username", tc.username)
			v.Set("password", tc.password)
			if tc.connectorID != "" {
				v.Set("connector_id", tc.connectorID)
			}
			req := httptest.NewRequest(http.MethodPost, s.issuerURL.String()+"/token", bytes.NewBufferString(v.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("test", "barfoo")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())

			if tc.wantConnector == "" {
				return
			}

			var resp struct {
				IDToken string `json:"id_token"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			payload, err := base64.RawURLEncoding.DecodeString(strings.Split(resp.IDToken, ".")[1])
			require.NoError(t, err)
			var claims struct {
				Federated struct {
					ConnectorID string `json:"connector_id"`
				} `json:"federated_claims"`
			}
			require.NoError(t, json.Unmarshal(payload, &claims))
			require.Equal(t, tc.wantConnector, claims.Federated.ConnectorID)
		})
	}
}
