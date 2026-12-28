package authflow

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/connector/authproxy"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/storage"
)

func TestProxyClientRestriction(t *testing.T) {
	_, dex := newTestHandler(t, func(c *testFlowConfig) { c.SkipApproval = true })
	dex.Connectors = connectors.NewCache(t.Context(), dex.Storage, func(c storage.Connector) (connector.Connector, error) {
		if c.Type != "authproxy" {
			return testResolveConnector(c)
		}
		config := authproxy.Config{}
		if c.ID == "proxy" {
			config.AllowedClientsHeader = "X-Allowed-Clients"
		}
		return config.Open(c.ID, dex.Logger)
	})
	for _, id := range []string{"proxy", "default"} {
		require.NoError(t, dex.Storage.CreateConnector(t.Context(), storage.Connector{ID: id, Type: "authproxy", ResourceVersion: "1"}))
	}
	for _, clientID := range []string{"beta", "alpha", "outside"} {
		require.NoError(t, dex.Storage.CreateClient(t.Context(), storage.Client{
			ID: clientID, RedirectURIs: []string{"https://" + clientID + ".example.test/callback"},
		}))
	}

	request := func(target, limit string, status int) string {
		t.Helper()
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-Remote-User", "user@example.test")
		if limit != "" {
			req.Header.Set("X-Allowed-Clients", limit)
		}
		dex.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, "request path %s", req.URL.Path)
		return res.Header().Get("Location")
	}
	authURL := func(path, clientID string) string {
		query := url.Values{
			"client_id": {clientID}, "connector_id": {"proxy"},
			"redirect_uri":  {"https://" + clientID + ".example.test/callback"},
			"response_type": {"code"}, "scope": {"openid"}, "state": {"client-state"},
		}
		return path + "?" + query.Encode()
	}
	complete := func(target, clientID, limit string) {
		t.Helper()
		callback := request(target, limit, http.StatusSeeOther)
		u, err := url.Parse(callback)
		require.NoError(t, err)
		require.Equal(t, clientID+".example.test", u.Host)
		require.NotEmpty(t, u.Query().Get("code"))
		require.Equal(t, "client-state", u.Query().Get("state"))
	}

	request(authURL("/auth", "alpha"), "beta", http.StatusForbidden)
	request(authURL("/auth/proxy", "alpha"), "beta", http.StatusForbidden)
	request(authURL("/auth", "alpha")+"&client_id=beta", "beta", http.StatusForbidden)

	const allowed = "alpha,beta,gamma"
	for _, clientID := range []string{"alpha", "beta"} {
		login := request(authURL("/auth", clientID), allowed, http.StatusFound)
		callback := request(login, allowed, http.StatusFound)
		next := request(callback, allowed, http.StatusSeeOther)
		complete(next, clientID, allowed)
	}
	request(authURL("/auth", "outside"), allowed, http.StatusForbidden)
	request(authURL("/auth", "alpha"), "alpha-admin,beta", http.StatusForbidden)
	for _, invalid := range []string{"alpha,,beta", "alpha, beta", "alpha,"} {
		request(authURL("/auth", "alpha"), invalid, http.StatusForbidden)
	}
	req := httptest.NewRequest(http.MethodGet, authURL("/auth", "alpha"), nil)
	req.Header.Add("X-Allowed-Clients", allowed)
	req.Header.Add("X-Allowed-Clients", "outside")
	res := httptest.NewRecorder()
	dex.ServeHTTP(res, req)
	require.Equal(t, http.StatusForbidden, res.Code)

	request(authURL("/auth", "alpha"), "", http.StatusForbidden)
	login := request(authURL("/auth", "alpha"), "alpha", http.StatusFound)
	request(login, "beta", http.StatusForbidden)
	callback := request(login, "alpha", http.StatusFound)
	request(callback+"&client_id=beta", "beta", http.StatusForbidden)
	next := request(callback, "alpha", http.StatusSeeOther)
	request(next+"&client_id=beta", "beta", http.StatusForbidden)
	complete(next, "alpha", "alpha")
	for _, id := range []string{"mock", "default"} {
		request(strings.Replace(authURL("/auth/"+id, "alpha"), "connector_id=proxy", "connector_id="+id, 1), "beta", http.StatusFound)
	}
}
