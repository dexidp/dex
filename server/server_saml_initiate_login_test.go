package server

import (
	"bytes"
	"errors"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

// tileSAMLConnector accepts only an answer to its own request, as the SAML connector does.
type tileSAMLConnector struct{ responses int }

func (c *tileSAMLConnector) POSTData(_ connector.Scopes, requestID string) (string, string, error) {
	return "https://idp.example.com/sso", requestID, nil
}

func (c *tileSAMLConnector) HandlePOST(_ connector.Scopes, samlResponse, inResponseTo string) (connector.Identity, error) {
	c.responses++
	if samlResponse != "answer to "+inResponseTo {
		return connector.Identity{}, errors.New("unexpected InResponseTo")
	}
	return connector.Identity{UserID: "jane", Username: "jane", Email: "jane@example.com", EmailVerified: true}, nil
}

func newTileServer(t *testing.T) (*Server, *tileSAMLConnector) {
	t.Helper()
	httpServer, s := newTestServerWithSessions(t, func(c *Config) {
		c.Issuer += "/dex"
	})
	t.Cleanup(httpServer.Close)

	saml := &tileSAMLConnector{}
	registerTestConnector(t, s, "okta", saml)
	registerTestConnector(t, s, "okta/prod", saml)

	for _, client := range []storage.Client{
		{ID: "tile", InitiateLoginURI: "https://app.example.com/login"},
		{ID: "query", InitiateLoginURI: "https://app.example.com/login?tenant=a%26b&iss=https%3A%2F%2Fevil.example.com"},
		{ID: "no-uri"},
		{ID: "mock-only", InitiateLoginURI: "https://app.example.com/login", AllowedConnectors: []string{"mock"}},
		{ID: "insecure", InitiateLoginURI: "http://app.example.com/login"},
	} {
		client.Secret = "secret"
		client.RedirectURIs = []string{"https://app.example.com/callback"}
		require.NoError(t, s.storage.CreateClient(t.Context(), client))
	}
	return s, saml
}

func postCallback(s *Server, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr
}

func TestUnsolicitedSAMLResponseStartsClientLogin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       string
		clientID   string
		wantParams url.Values
	}{
		{name: "bare callback", path: "/dex/callback", clientID: "tile", wantParams: url.Values{}},
		{name: "connector callback", path: "/dex/callback/okta", clientID: "tile", wantParams: url.Values{}},
		{name: "escaped connector", path: "/dex/callback/okta%2Fprod", clientID: "tile", wantParams: url.Values{}},
		{name: "URI with a query", path: "/dex/callback", clientID: "query", wantParams: url.Values{"tenant": {"a&b"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, saml := newTileServer(t)

			rr := postCallback(s, tc.path, url.Values{"RelayState": {tc.clientID}, "SAMLResponse": {"unsolicited"}})

			require.Equal(t, http.StatusSeeOther, rr.Code)
			location, err := url.Parse(rr.Header().Get("Location"))
			require.NoError(t, err)
			tc.wantParams.Set("iss", s.issuerURL.String())
			require.Equal(t, tc.wantParams, location.Query())
			location.RawQuery = ""
			require.Equal(t, "https://app.example.com/login", location.String())

			require.Zero(t, saml.responses, "the response must not be read")
			require.Empty(t, rr.Header().Values("Set-Cookie"))
			sessions, err := s.storage.ListAuthSessions(t.Context())
			require.NoError(t, err)
			require.Empty(t, sessions)
		})
	}
}

func TestUnsolicitedSAMLResponseRefused(t *testing.T) {
	const expired = "Your login request has expired. Go back to the application and sign in again."

	for _, tc := range []struct {
		name string
		path string
		form url.Values
		want string
	}{
		{name: "empty RelayState", path: "/dex/callback", form: url.Values{"SAMLResponse": {"unsolicited"}}, want: "The identity provider didn't return the RelayState parameter."},
		{name: "unknown client", path: "/dex/callback", form: url.Values{"RelayState": {"unknown"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "client without the URI", path: "/dex/callback", form: url.Values{"RelayState": {"no-uri"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "insecure URI in the storage", path: "/dex/callback", form: url.Values{"RelayState": {"insecure"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "connector not allowed", path: "/dex/callback/okta", form: url.Values{"RelayState": {"mock-only"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "not a SAML connector", path: "/dex/callback/mock", form: url.Values{"RelayState": {"mock-only"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "unknown connector", path: "/dex/callback/unknown", form: url.Values{"RelayState": {"tile"}, "SAMLResponse": {"unsolicited"}}, want: expired},
		{name: "SAML request", path: "/dex/callback", form: url.Values{"RelayState": {"tile"}, "SAMLRequest": {"logout"}}, want: expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, saml := newTileServer(t)

			rr := postCallback(s, tc.path, tc.form)

			require.Equal(t, http.StatusBadRequest, rr.Code)
			require.Contains(t, html.UnescapeString(rr.Body.String()), tc.want)
			require.Empty(t, rr.Header().Get("Location"))
			require.Zero(t, saml.responses, "the response must not be read")
		})
	}

	t.Run("OAuth2 callback", func(t *testing.T) {
		s, _ := newTileServer(t)

		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		require.NoError(t, form.WriteField("SAMLResponse", "unsolicited"))
		require.NoError(t, form.Close())
		req := httptest.NewRequest(http.MethodGet, "/dex/callback?state=tile", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)

		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), expired)
	})
}

// An auth request wins over a client with the same ID, even after it expired.
func TestSAMLAuthRequestWinsOverClientID(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expiry        time.Duration
		wantStatus    int
		wantResponses int
	}{
		{name: "valid", expiry: time.Hour, wantStatus: http.StatusSeeOther, wantResponses: 1},
		{name: "expired", expiry: -time.Hour, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, saml := newTileServer(t)
			require.NoError(t, s.storage.CreateAuthRequest(t.Context(), storage.AuthRequest{
				ID:            "tile",
				ClientID:      "tile",
				ConnectorID:   "okta",
				ResponseTypes: []string{oauth2.ResponseTypeCode},
				RedirectURI:   "https://app.example.com/callback",
				Expiry:        time.Now().Add(tc.expiry),
			}))

			rr := postCallback(s, "/dex/callback", url.Values{"RelayState": {"tile"}, "SAMLResponse": {"answer to tile"}})

			require.Equal(t, tc.wantStatus, rr.Code)
			require.NotContains(t, rr.Header().Get("Location"), "https://app.example.com/login")
			require.Equal(t, tc.wantResponses, saml.responses)
		})
	}
}

// The login that the client starts after the redirect ends with a code for the client's own state.
func TestUnsolicitedSAMLResponseThenLogin(t *testing.T) {
	s, saml := newTileServer(t)

	rr := postCallback(s, "/dex/callback/okta", url.Values{"RelayState": {"tile"}, "SAMLResponse": {"unsolicited"}})
	require.Equal(t, http.StatusSeeOther, rr.Code)

	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/dex/auth/okta?"+url.Values{
		"client_id":     {"tile"},
		"redirect_uri":  {"https://app.example.com/callback"},
		"response_type": {"code"},
		"scope":         {"openid"},
		"state":         {"client-state"},
	}.Encode(), nil))
	require.Equal(t, http.StatusOK, rr.Code)
	relayState := regexp.MustCompile(`name="RelayState" value="([^"]+)"`).FindStringSubmatch(rr.Body.String())
	require.Len(t, relayState, 2)

	rr = postCallback(s, "/dex/callback/okta", url.Values{"RelayState": {relayState[1]}, "SAMLResponse": {"answer to " + relayState[1]}})
	rr, path := followFlow(t, s, rr)
	require.Equal(t, "/callback", path)
	location, err := url.Parse(rr.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "app.example.com", location.Host)
	require.Equal(t, "client-state", location.Query().Get("state"))
	require.NotEmpty(t, location.Query().Get("code"))
	require.Equal(t, 1, saml.responses)
}
