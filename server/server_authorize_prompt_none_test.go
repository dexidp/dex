package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
)

// With sessions disabled Dex can't tell whether the user is signed in, so
// prompt=none has to answer login_required without showing any UI (OIDC Core
// 3.1.2.1), both on the connector selection page and at the connector.
func TestAuthPromptNoneSessionsDisabled(t *testing.T) {
	t.Setenv("DEX_SESSIONS_ENABLED", "false")

	tests := []struct {
		name       string
		path       string
		connectors []storage.Connector
	}{
		{"connector selection", "/auth", []storage.Connector{mockConnector("mock"), mockConnector("mock2")}},
		{"connector login", "/auth/mock", []storage.Connector{mockConnector("mock")}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, s := newTestServerWith(t, tc.connectors, func(c *Config) {
				require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{
					ID:           "test",
					RedirectURIs: []string{"http://example.com/callback"},
				}))
			})
			defer httpServer.Close()

			v := url.Values{}
			v.Set("response_type", "code")
			v.Set("client_id", "test")
			v.Set("redirect_uri", "http://example.com/callback")
			v.Set("scope", "openid")
			v.Set("state", "abc")
			v.Set("prompt", "none")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, httpServer.URL+tc.path+"?"+v.Encode(), nil))
			require.Equal(t, http.StatusSeeOther, rr.Code, rr.Body.String())

			u, err := url.Parse(rr.Header().Get("Location"))
			require.NoError(t, err)
			require.Equal(t, "example.com", u.Host)
			require.Equal(t, "login_required", u.Query().Get("error"))
			require.Equal(t, "User not authenticated", u.Query().Get("error_description"))
			require.Equal(t, "abc", u.Query().Get("state"))
		})
	}
}

// The description names an id_token_hint mismatch only when there is a session
// and the hint is about someone else.
func TestAuthPromptNoneErrorDescription(t *testing.T) {
	t.Setenv("DEX_SESSIONS_ENABLED", "true")

	two := []storage.Connector{mockConnector("mock"), mockConnector("mock2")}
	one := two[:1]

	tests := []struct {
		name       string
		path       string
		connectors []storage.Connector
		session    string // user of the browser's session, if it has one
		hint       string // user of the id_token_hint, if one is sent
		want       string
	}{
		{"no session, no hint", "/auth", two, "", "", "User not authenticated"},
		{"hint without a session", "/auth/mock", one, "", "user1", "User not authenticated"},
		{"hint of another user", "/auth/mock", one, "user2", "user1", "id_token_hint does not match authenticated user"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, s := newTestServerWith(t, tc.connectors, func(c *Config) {
				require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{
					ID:           "test",
					RedirectURIs: []string{"http://example.com/callback"},
				}))
			})
			defer httpServer.Close()

			v := url.Values{}
			v.Set("response_type", "code")
			v.Set("client_id", "test")
			v.Set("redirect_uri", "http://example.com/callback")
			v.Set("scope", "openid")
			v.Set("prompt", "none")
			if tc.hint != "" {
				v.Set("id_token_hint", newTestIDToken(t, s, "test", tc.hint, "mock", ""))
			}
			req := httptest.NewRequest(http.MethodGet, httpServer.URL+tc.path+"?"+v.Encode(), nil)

			if tc.session != "" {
				now := time.Now()
				require.NoError(t, s.storage.CreateAuthSession(t.Context(), storage.AuthSession{
					ID: "nonce", Secret: testSessionSecret("nonce"),
					UserID: tc.session, ConnectorID: "mock",
					CreatedAt: now, LastActivity: now,
					IdleExpiry: now.Add(time.Hour), AbsoluteExpiry: now.Add(time.Hour),
				}))
				req.AddCookie(&http.Cookie{
					Name:  "dex_session",
					Value: internal.SessionCookieValue("nonce", testSessionSecret("nonce"), testSessionKey),
				})
			}

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, http.StatusSeeOther, rr.Code, rr.Body.String())

			u, err := url.Parse(rr.Header().Get("Location"))
			require.NoError(t, err)
			require.Equal(t, "login_required", u.Query().Get("error"))
			require.Equal(t, tc.want, u.Query().Get("error_description"))
		})
	}
}
