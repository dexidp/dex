package server

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

// A connector ID may hold characters that need escaping in a URL. The links dex
// builds itself have to lead back to that connector.
func TestLoginLinksEscapeConnectorID(t *testing.T) {
	const redirectURI = "https://app.example/callback"

	for _, issuerPath := range []string{"", "/dex"} {
		for _, connID := range []string{"plain", "a b", "a/b", "a%b", "a?b#c", "http://idp.example/"} {
			t.Run("issuer="+issuerPath+" connector="+connID, func(t *testing.T) {
				httpServer, s := newTestServerMultipleConnectors(t, func(c *Config) {
					c.Issuer += issuerPath
				})
				defer httpServer.Close()

				conn := storage.Connector{
					ID:              connID,
					Type:            "mockPassword",
					Name:            "Password",
					ResourceVersion: "1",
					Config:          []byte(`{"username": "foo", "password": "bar"}`),
				}
				require.NoError(t, s.storage.CreateConnector(t.Context(), conn))
				_, err := s.connectors.Open(conn)
				require.NoError(t, err)
				require.NoError(t, s.storage.CreateClient(t.Context(), storage.Client{
					ID: "app", Secret: "secret", RedirectURIs: []string{redirectURI},
				}))

				do := func(method, target string, form url.Values) *httptest.ResponseRecorder {
					r := httptest.NewRequest(method, target, nil)
					r.PostForm = form
					rr := httptest.NewRecorder()
					s.ServeHTTP(rr, r)
					return rr
				}
				// login starts at the connector link and ends with the password accepted.
				login := func(link string) {
					rr := do(http.MethodGet, link, nil)
					require.Equal(t, http.StatusFound, rr.Code, link)
					form := rr.Header().Get("Location")
					require.Equal(t, http.StatusOK, do(http.MethodGet, form, nil).Code, form)
					rr = do(http.MethodPost, form, url.Values{"login": {"foo"}, "password": {"bar"}})
					require.Equal(t, http.StatusSeeOther, rr.Code, form)
				}

				query := url.Values{
					"client_id": {"app"}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "scope": {"openid"},
				}

				// The connector selection page.
				rr := do(http.MethodGet, issuerPath+"/auth?"+query.Encode(), nil)
				require.Equal(t, http.StatusOK, rr.Code)
				link := regexp.MustCompile(`href="([^"]*` + regexp.QuoteMeta(url.PathEscape(connID)) + `\?[^"]*)"`).FindStringSubmatch(rr.Body.String())
				require.NotNil(t, link, rr.Body.String())
				login(html.UnescapeString(link[1]))

				// The client names the connector.
				query.Set("connector_id", connID)
				rr = do(http.MethodGet, issuerPath+"/auth?"+query.Encode(), nil)
				require.Equal(t, http.StatusFound, rr.Code)
				login(rr.Header().Get("Location"))
			})
		}
	}
}
