package authflow

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

// RFC 6749 sections 4.1.2, 4.1.2.1 and 4.2.2 return "state" only if it was
// present in the authorization request. Clients that sent none reject a
// response that carries an empty one. RFC 9207 section 2 requires "iss" in every
// response, errors included.
func TestAuthResponseStateAndIssuer(t *testing.T) {
	_, server := newTestHandler(t, nil)
	require.NoError(t, server.Storage.CreateClient(t.Context(), storage.Client{ID: "example-app"}))

	tests := []struct {
		name          string
		responseTypes []string
		state         string
	}{
		{"code flow with state", []string{oauth2.ResponseTypeCode}, "abc"},
		{"code flow without state", []string{oauth2.ResponseTypeCode}, ""},
		{"implicit flow with state", []string{oauth2.ResponseTypeIDToken, oauth2.ResponseTypeToken}, "abc"},
		{"implicit flow without state", []string{oauth2.ResponseTypeIDToken, oauth2.ResponseTypeToken}, ""},
		{"hybrid flow with state", []string{oauth2.ResponseTypeCode, oauth2.ResponseTypeIDToken}, "abc"},
		{"hybrid flow without state", []string{oauth2.ResponseTypeCode, oauth2.ResponseTypeIDToken}, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authReq := storage.AuthRequest{
				ID:            storage.NewID(),
				ClientID:      "example-app",
				ResponseTypes: tc.responseTypes,
				Scopes:        []string{"openid"},
				RedirectURI:   "https://example.com/callback",
				State:         tc.state,
				Nonce:         "nonce",
				LoggedIn:      true,
				ConnectorID:   "mock",
				Claims:        storage.Claims{UserID: "user-1"},
				Expiry:        time.Now().Add(time.Hour),
			}
			require.NoError(t, server.Storage.CreateAuthRequest(t.Context(), authReq))

			w := httptest.NewRecorder()
			server.writeResponse(w, httptest.NewRequest(http.MethodGet, "/approval", nil), authReq)
			require.Equal(t, http.StatusSeeOther, w.Code)

			u, err := url.Parse(w.Header().Get("Location"))
			require.NoError(t, err)

			params := u.Query()
			if len(tc.responseTypes) > 1 {
				params, err = url.ParseQuery(u.EscapedFragment())
				require.NoError(t, err)
			}
			requireState(t, params, tc.state)
			require.Equal(t, []string{server.IssuerURL.String()}, params["iss"])
		})
	}

	for name, state := range map[string]string{"error with state": "abc", "error without state": ""} {
		t.Run(name, func(t *testing.T) {
			authErr := &redirectedAuthErr{
				Issuer:      "https://dex.example.com",
				State:       state,
				RedirectURI: "https://example.com/callback",
				Type:        oauth2.AccessDenied,
			}

			w := httptest.NewRecorder()
			authErr.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/auth", nil))
			require.Equal(t, http.StatusSeeOther, w.Code)

			u, err := url.Parse(w.Header().Get("Location"))
			require.NoError(t, err)
			require.Equal(t, oauth2.AccessDenied, u.Query().Get("error"))
			requireState(t, u.Query(), state)
			require.Equal(t, []string{"https://dex.example.com"}, u.Query()["iss"])
		})
	}
}

// requireState checks that params carry the state the client sent, and no
// state parameter at all when the client sent none.
func requireState(t *testing.T, params url.Values, want string) {
	t.Helper()
	if want == "" {
		require.NotContains(t, params, "state")
		return
	}
	require.Equal(t, []string{want}, params["state"])
}
