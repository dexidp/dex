package flows

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Client is this application as the provider knows it: its credentials, what
// discovery said, and the HTTP client to reach the provider with.
type Client struct {
	clientID     string
	clientSecret string // empty for a public client
	redirectURI  string
	issuerURL    string

	http *http.Client

	provider        *oidc.Provider
	verifier        *oidc.IDTokenVerifier
	scopesSupported []string
	grantsSupported []string
	offlineAsScope  bool

	responseTypesSupported    []string
	challengeMethodsSupported []string
	chainingTokenTypes        []string // token types for identity chaining

	jwksURL string

	userInfoURL        string
	introspectURL      string
	endSessionEndpoint string
}

// discover queries the provider's metadata and returns a Client for it.
func discover(cfg Config) (*Client, error) {
	httpClient, err := newHTTPClient(cfg.RootCAs, cfg.Debug)
	if err != nil {
		return nil, err
	}

	ctx := oidc.ClientContext(context.Background(), httpClient)
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to query provider %q: %v", cfg.IssuerURL, err)
	}

	var discovery struct {
		ScopesSupported       []string `json:"scopes_supported"`
		GrantTypesSupported   []string `json:"grant_types_supported"`
		ResponseTypes         []string `json:"response_types_supported"`
		ChallengeMethods      []string `json:"code_challenge_methods_supported"`
		ChainingTokenTypes    []string `json:"identity_chaining_requested_token_types_supported"`
		JWKSURI               string   `json:"jwks_uri"`
		UserInfoEndpoint      string   `json:"userinfo_endpoint"`
		IntrospectionEndpoint string   `json:"introspection_endpoint"`
		EndSessionEndpoint    string   `json:"end_session_endpoint"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, fmt.Errorf("failed to parse provider discovery claims: %v", err)
	}

	// Determine offline access strategy.
	offlineAsScope := true
	if len(discovery.ScopesSupported) > 0 {
		offlineAsScope = slices.Contains(discovery.ScopesSupported, oidc.ScopeOfflineAccess)
	}

	introspectURL := discovery.IntrospectionEndpoint
	if introspectURL == "" {
		// Dex serves it but has not always advertised it.
		introspectURL = strings.TrimSuffix(cfg.IssuerURL, "/") + "/token/introspect"
	}

	return &Client{
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		redirectURI:  cfg.RedirectURI,
		issuerURL:    cfg.IssuerURL,

		http: httpClient,

		provider:        provider,
		verifier:        provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		scopesSupported: discovery.ScopesSupported,
		grantsSupported: discovery.GrantTypesSupported,
		offlineAsScope:  offlineAsScope,

		responseTypesSupported:    discovery.ResponseTypes,
		challengeMethodsSupported: discovery.ChallengeMethods,
		chainingTokenTypes:        discovery.ChainingTokenTypes,
		jwksURL:                   discovery.JWKSURI,

		userInfoURL:        discovery.UserInfoEndpoint,
		introspectURL:      introspectURL,
		endSessionEndpoint: discovery.EndSessionEndpoint,
	}, nil
}

// providerSessions reports whether the provider keeps sessions of its own. dex
// advertises end_session_endpoint exactly when it does.
func (c *Client) providerSessions() bool { return c.endSessionEndpoint != "" }

// public reports whether this is a public client: one without a secret, which
// identifies itself with client_id alone.
func (c *Client) public() bool { return c.clientSecret == "" }

// supportsGrant reports whether the provider advertises a grant, to leave out
// the buttons of the ones it would refuse.
func (c *Client) supportsGrant(grant string) bool {
	if len(c.grantsSupported) == 0 {
		// Nothing advertised: offer everything rather than nothing, since the
		// metadata field is optional.
		return true
	}
	return slices.Contains(c.grantsSupported, grant)
}

// oauth2Config returns an oauth2.Config for the given scopes.
func (c *Client) oauth2Config(scopes []string) *oauth2.Config {
	endpoint := c.provider.Endpoint()
	if c.public() {
		// client_id in the body, and no Authorization header.
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	return &oauth2.Config{
		ClientID:     c.clientID,
		ClientSecret: c.clientSecret,
		Endpoint:     endpoint,
		Scopes:       scopes,
		RedirectURL:  c.redirectURI,
	}
}

// postForm posts a form to one of the provider's endpoints, authenticating as
// this client, and returns the response with its body. A public client adds its
// client_id to the form.
func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values) (*http.Response, []byte, error) {
	if c.public() {
		form.Set("client_id", c.clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if !c.public() {
		// RFC 6749 section 2.3.1: both are form-encoded before being used as Basic credentials.
		req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))
	}
	return c.do(req)
}

// do sends a request to the provider and reads the whole response.
func (c *Client) do(req *http.Request) (*http.Response, []byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, body, nil
}

// tokenError is the token endpoint refusing a request.
type tokenError struct {
	status      string
	code        string
	description string
	body        string
}

// tokenError is also how an error the provider sent back on the redirect is
// carried, which has no status or body.
func (e *tokenError) Error() string {
	switch {
	case e.status == "":
		return e.code + ": " + e.description
	case e.code == "":
		return e.status + ": " + e.body
	case e.description == "":
		return e.status + ": " + e.code
	default:
		return e.status + ": " + e.code + ": " + e.description
	}
}

// requestToken posts a grant to the token endpoint. The result records the
// request it made.
func (c *Client) requestToken(ctx context.Context, form url.Values) (*TokenResult, error) {
	resp, body, err := c.postForm(ctx, c.provider.Endpoint().TokenURL, form)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var oauthErr struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &oauthErr) // a body that is not JSON is reported as it is
		return nil, &tokenError{
			status:      resp.Status,
			code:        oauthErr.Error,
			description: oauthErr.Description,
			body:        strings.TrimSpace(string(body)),
		}
	}
	result, err := parseTokenResponse(body)
	if err != nil {
		return nil, err
	}
	result.TokenRequest = redactedParams(form)
	return result, nil
}

// redactedParams lists a token request's form for showing: secrets are hidden
// and tokens abbreviated.
func redactedParams(form url.Values) []session.Param {
	params := sortedParams(form)
	for i, p := range params {
		switch p.Name {
		case "client_secret", "password":
			params[i].Value = "(hidden)"
		case "code", "code_verifier", "refresh_token", "subject_token", "actor_token":
			params[i].Value = abbreviate(p.Value)
		}
	}
	return params
}

// sortedParams lists values by name.
func sortedParams(values url.Values) []session.Param {
	var params []session.Param
	for _, name := range slices.Sorted(maps.Keys(values)) {
		for _, value := range values[name] {
			params = append(params, session.Param{Name: name, Value: value})
		}
	}
	return params
}

// scopeField offers the scopes the provider advertises, with defaults ticked.
func (c *Client) scopeField(defaults ...string) web.Field {
	options := make([]web.Option, 0, len(c.scopesSupported))
	for _, scope := range c.scopesSupported {
		options = append(options, web.Option{Value: scope, Label: scope, Selected: slices.Contains(defaults, scope)})
	}

	return web.Field{
		Name:    "scopes",
		Label:   "Scopes",
		Type:    "scopes",
		Wide:    true,
		Options: options,
		Hint:    "What the token should be good for. Add any the provider does not advertise.",
	}
}
