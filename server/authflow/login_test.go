package authflow

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/storage"
)

type staticSAMLConnector struct {
	action  string
	request string
}

func (c staticSAMLConnector) POSTData(connector.Scopes, string) (string, string, error) {
	return c.action, c.request, nil
}

func (c staticSAMLConnector) HandlePOST(connector.Scopes, string, string) (connector.Identity, error) {
	return connector.Identity{}, nil
}

// TestSAMLFormEscapesActionAndInputs verifies that the SAML auto-submit form
// HTML-escapes the connector-supplied action and request values, so even a
// connector returning attribute-breaking characters cannot inject markup.
func TestSAMLFormEscapesActionAndInputs(t *testing.T) {
	ctx := t.Context()
	_, s := newTestHandler(t, nil)

	require.NoError(t, s.Storage.CreateConnector(ctx, storage.Connector{
		ID:              "saml",
		Type:            "saml",
		Name:            "SAML",
		ResourceVersion: "1",
	}))
	s.Connectors.Set("saml", connectors.Connector{
		Type:            "saml",
		ResourceVersion: "1",
		Connector: staticSAMLConnector{
			action:  `https://idp.example.com/sso?x=" onmouseover="alert(1)`,
			request: `req"'<>`,
		},
	})
	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID:           "cli",
		Secret:       "secret",
		Name:         "cli",
		RedirectURIs: []string{"https://example.com/cb"},
	}))

	q := url.Values{
		"client_id":     {"cli"},
		"redirect_uri":  {"https://example.com/cb"},
		"response_type": {"code"},
		"scope":         {"openid"},
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/auth/saml?"+q.Encode(), nil))
	require.Equal(t, http.StatusOK, rr.Code)

	body := rr.Body.String()
	require.Contains(t, body, `action="https://idp.example.com/sso?x=&#34; onmouseover=&#34;alert(1)"`)
	require.Contains(t, body, `value="req&#34;&#39;&lt;&gt;"`)
	require.NotContains(t, body, `action="https://idp.example.com/sso?x=" onmouseover="alert(1)"`)
}
