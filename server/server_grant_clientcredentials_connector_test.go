package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
)

// TestHandleClientCredentials_Connector covers clients that are not registered
// in Dex and are authenticated, with their groups, by the configured
// client_credentials connector (here the local password DB).
func TestHandleClientCredentials_Connector(t *testing.T) {
	tests := []struct {
		name          string
		ccConnector   string
		clientID      string
		clientSecret  string
		wantCode      int
		wantConnector string
		wantGroups    []string
	}{
		{
			name:          "Connector client, right secret",
			ccConnector:   "local",
			clientID:      "svc@example.com",
			clientSecret:  "svc-secret",
			wantCode:      200,
			wantConnector: "local",
			wantGroups:    []string{"edge-a", "edge-a/telemetry"},
		},
		{
			name:         "Connector client, wrong secret",
			ccConnector:  "local",
			clientID:     "svc@example.com",
			clientSecret: "wrong",
			wantCode:     401,
		},
		{
			name:         "Connector client unknown to connector",
			ccConnector:  "local",
			clientID:     "nobody@example.com",
			clientSecret: "svc-secret",
			wantCode:     401,
		},
		{
			name:          "Registered client still uses storage",
			ccConnector:   "local",
			clientID:      "test",
			clientSecret:  "barfoo",
			wantCode:      200,
			wantConnector: "",
			wantGroups:    []string{"static-group"},
		},
		{
			name:         "Registered client with wrong secret does not fall back to the connector",
			ccConnector:  "local",
			clientID:     "test",
			clientSecret: "wrong",
			wantCode:     401,
		},
		{
			name:         "Connector not configured",
			ccConnector:  "",
			clientID:     "svc@example.com",
			clientSecret: "svc-secret",
			wantCode:     401,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()

			httpServer, s := newTestServer(t, func(c *Config) {
				c.Now = time.Now
				c.ClientCredentialsConnector = tc.ccConnector
			})
			defer httpServer.Close()

			require.NoError(t, s.storage.CreateClient(ctx, storage.Client{
				ID:                      "test",
				Secret:                  "barfoo",
				Name:                    "Test Client",
				ClientCredentialsClaims: &storage.ClientCredentialsClaims{Groups: []string{"static-group"}},
			}))

			localConn := storage.Connector{
				ID:              "local",
				Type:            connectors.LocalConnector,
				Name:            "Clients",
				ResourceVersion: "1",
				GrantTypes:      []string{"client_credentials"},
			}
			require.NoError(t, s.storage.CreateConnector(ctx, localConn))
			_, err := s.connectors.Open(localConn)
			require.NoError(t, err)

			hash, err := bcrypt.GenerateFromPassword([]byte("svc-secret"), bcrypt.DefaultCost)
			require.NoError(t, err)
			require.NoError(t, s.storage.CreatePassword(ctx, storage.Password{
				Email:    "svc@example.com",
				Username: "svc",
				UserID:   "svc-id",
				Groups:   []string{"edge-a", "edge-a/telemetry"},
				Hash:     hash,
			}))

			u, err := url.Parse(s.issuerURL.String())
			require.NoError(t, err)
			u.Path = path.Join(u.Path, "/token")
			v := url.Values{}
			v.Add("grant_type", "client_credentials")
			v.Add("scope", "openid groups")
			req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth(url.QueryEscape(tc.clientID), url.QueryEscape(tc.clientSecret))

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())
			if tc.wantCode != http.StatusOK {
				return
			}

			var resp struct {
				IDToken      string `json:"id_token"`
				RefreshToken string `json:"refresh_token"`
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			require.Empty(t, resp.RefreshToken)

			provider, err := oidc.NewProvider(ctx, httpServer.URL)
			require.NoError(t, err)
			idToken, err := provider.Verifier(&oidc.Config{ClientID: tc.clientID}).Verify(ctx, resp.IDToken)
			require.NoError(t, err)

			var sub internal.IDTokenSubject
			require.NoError(t, internal.Unmarshal(idToken.Subject, &sub))
			require.Equal(t, tc.wantConnector, sub.ConnId)

			var claims struct {
				Groups []string `json:"groups"`
			}
			require.NoError(t, idToken.Claims(&claims))
			require.Equal(t, tc.wantGroups, claims.Groups)
		})
	}
}

// TestHandleClientCredentials_ConnectorNotForPassword checks that a connector
// limited to client_credentials can't be used by the password grant.
func TestHandleClientCredentials_ConnectorNotForPassword(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, func(c *Config) {
		c.Now = time.Now
		c.PasswordConnector = "local"
		c.ClientCredentialsConnector = "local"
	})
	defer httpServer.Close()

	require.NoError(t, s.storage.CreateClient(ctx, storage.Client{ID: "test", Secret: "barfoo"}))
	localConn := storage.Connector{
		ID: "local", Type: connectors.LocalConnector, Name: "Clients",
		ResourceVersion: "1", GrantTypes: []string{"client_credentials"},
	}
	require.NoError(t, s.storage.CreateConnector(ctx, localConn))
	_, err := s.connectors.Open(localConn)
	require.NoError(t, err)

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "/token")
	v := url.Values{}
	v.Add("grant_type", "password")
	v.Add("scope", "openid")
	v.Add("username", "svc@example.com")
	v.Add("password", "svc-secret")
	req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("test", "barfoo")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}
