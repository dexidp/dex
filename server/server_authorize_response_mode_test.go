package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

// OIDC Core 3.2.2.6 and 3.3.2.6: the authorization error response uses the
// default response mode of the request's response_type, which is the fragment
// for the implicit and hybrid flows and the query for the code flow.
func TestAuthErrorResponseMode(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, func(c *Config) {
		c.SupportedResponseTypes = []string{"code", "token", "id_token"}
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{
			ID:           "test",
			RedirectURIs: []string{"http://example.com/callback"},
		}))
	})
	defer httpServer.Close()

	tests := []struct {
		name         string
		responseType string
		wantFragment bool
	}{
		{"code flow", "code", false},
		{"implicit flow", "id_token token", true},
		{"hybrid flow", "code id_token", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := url.Values{}
			v.Set("response_type", tc.responseType)
			v.Set("client_id", "test")
			v.Set("redirect_uri", "http://example.com/callback")
			v.Set("scope", "openid")
			v.Set("nonce", "a_nonce")
			v.Set("state", "abc")
			// Invalid max_age: rejected after response_type has been validated,
			// so the server knows which response mode the client asked for.
			v.Set("max_age", "-5")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, httpServer.URL+"/auth?"+v.Encode(), nil))
			require.Equal(t, http.StatusFound, rr.Code, rr.Body.String())

			// One connector, so /auth forwards to /auth/mock with the query intact.
			loc := rr.Header().Get("Location")
			rr2 := httptest.NewRecorder()
			s.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, loc, nil))
			require.Equal(t, http.StatusSeeOther, rr2.Code, rr2.Body.String())

			u, err := url.Parse(rr2.Header().Get("Location"))
			require.NoError(t, err)
			t.Logf("redirect: %s", u)

			if tc.wantFragment {
				require.Empty(t, u.RawQuery, "error must not be returned in the query")
				params, err := url.ParseQuery(u.EscapedFragment())
				require.NoError(t, err)
				require.Equal(t, "invalid_request", params.Get("error"))
				require.Equal(t, "abc", params.Get("state"))
				return
			}
			require.Empty(t, u.EscapedFragment(), "error must not be returned in the fragment")
			require.Equal(t, "invalid_request", u.Query().Get("error"))
			require.Equal(t, "abc", u.Query().Get("state"))
		})
	}
}

// The silent-renewal case an implicit client actually depends on: prompt=none
// with no session answers login_required, which has to arrive in the fragment
// the client is listening on.
func TestAuthPromptNoneErrorResponseMode(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServerWithSessions(t, func(c *Config) {
		c.SupportedResponseTypes = []string{"code", "token", "id_token"}
		c.AllowedGrantTypes = append(c.AllowedGrantTypes, oauth2.GrantTypeImplicit)
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{
			ID:           "test",
			RedirectURIs: []string{"http://example.com/callback"},
		}))
	})
	defer httpServer.Close()

	v := url.Values{}
	v.Set("response_type", "id_token token")
	v.Set("client_id", "test")
	v.Set("redirect_uri", "http://example.com/callback")
	v.Set("scope", "openid")
	v.Set("nonce", "a_nonce")
	v.Set("state", "abc")
	v.Set("prompt", "none")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, httpServer.URL+"/auth?"+v.Encode(), nil))
	require.Equal(t, http.StatusFound, rr.Code, rr.Body.String())

	rr2 := httptest.NewRecorder()
	s.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil))
	require.Equal(t, http.StatusSeeOther, rr2.Code, rr2.Body.String())

	u, err := url.Parse(rr2.Header().Get("Location"))
	require.NoError(t, err)
	t.Logf("redirect: %s", u)

	require.Empty(t, u.RawQuery, "error must not be returned in the query")
	params, err := url.ParseQuery(u.EscapedFragment())
	require.NoError(t, err)
	require.Equal(t, "login_required", params.Get("error"))
	require.Equal(t, "abc", params.Get("state"))
}
