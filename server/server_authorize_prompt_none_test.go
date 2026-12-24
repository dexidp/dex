package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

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
			require.Equal(t, "abc", u.Query().Get("state"))
		})
	}
}
