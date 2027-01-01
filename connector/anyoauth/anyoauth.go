// Package anyoauth provides authentication strategies using AnyOAuth.
package anyoauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/pkg/httpclient"
)

const (
	defaultBaseURL  = "https://api.anyoauth.com"
	defaultProvider = "google"
)

var supportedProviders = map[string]struct{}{
	"google": {},
	"github": {},
	"email":  {},
}

// Config holds configuration options for AnyOAuth logins.
type Config struct {
	ClientID     string `json:"clientID"`
	ClientSecret string `json:"clientSecret"`
	RedirectURI  string `json:"redirectURI"`
	// Provider is the upstream identity provider AnyOAuth should use.
	// Supported values are "google" (default), "github" and "email".
	Provider string `json:"provider"`
	// BaseURL is the AnyOAuth API base URL. It defaults to https://api.anyoauth.com.
	BaseURL string `json:"baseURL"`
}

// Open returns a strategy for logging in through AnyOAuth.
func (c *Config) Open(id string, logger *slog.Logger) (connector.Connector, error) {
	baseURL := c.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL, err := normalizeBaseURL(baseURL)
	if err != nil {
		return nil, err
	}

	provider := c.Provider
	if provider == "" {
		provider = defaultProvider
	}
	if _, ok := supportedProviders[provider]; !ok {
		return nil, fmt.Errorf("anyoauth: unsupported provider %q, expected one of google, github, email", provider)
	}

	httpClient, err := httpclient.NewHTTPClient(nil, false)
	if err != nil {
		return nil, fmt.Errorf("anyoauth: create HTTP client: %v", err)
	}

	return &anyoauthConnector{
		baseURL:      baseURL,
		provider:     provider,
		clientID:     c.ClientID,
		clientSecret: c.ClientSecret,
		redirectURI:  c.RedirectURI,
		logger:       logger.With(slog.Group("connector", "type", "anyoauth", "id", id)),
		httpClient:   httpClient,
	}, nil
}

func normalizeBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("anyoauth: invalid baseURL %q: %v", raw, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("anyoauth: baseURL %q must include a host", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("anyoauth: baseURL %q must not include userinfo, query, or fragment", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
		default:
			return "", fmt.Errorf("anyoauth: baseURL %q must use https unless it is a loopback address", raw)
		}
	default:
		return "", fmt.Errorf("anyoauth: baseURL %q must use https", raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

type connectorData struct {
	CodeVerifier string `json:"codeVerifier"`
}

var _ connector.CallbackConnector = (*anyoauthConnector)(nil)

type anyoauthConnector struct {
	baseURL      string
	provider     string
	clientID     string
	clientSecret string
	redirectURI  string
	logger       *slog.Logger
	httpClient   *http.Client
}

func (c *anyoauthConnector) oauth2Config(_ connector.Scopes) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.clientID,
		ClientSecret: c.clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL: c.baseURL + "/authorize",
			// AnyOAuth accepts the standard form-encoded token request with the
			// client credentials in the body.
			TokenURL:  c.baseURL + "/v1/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
		RedirectURL: c.redirectURI,
	}
}

func (c *anyoauthConnector) LoginURL(scopes connector.Scopes, callbackURL, state string) (string, []byte, error) {
	if c.redirectURI != callbackURL {
		return "", nil, fmt.Errorf("expected callback URL %q did not match the URL in the config %q", c.redirectURI, callbackURL)
	}

	// AnyOAuth requires PKCE with S256. Keep the verifier in the per-request
	// connector data so the callback can present it at the token endpoint.
	verifier := oauth2.GenerateVerifier()
	connData, err := json.Marshal(connectorData{CodeVerifier: verifier})
	if err != nil {
		return "", nil, fmt.Errorf("anyoauth: marshal connector data: %v", err)
	}

	authURL := c.oauth2Config(scopes).AuthCodeURL(
		state,
		oauth2.SetAuthURLParam("provider", c.provider),
		oauth2.S256ChallengeOption(verifier),
	)
	return authURL, connData, nil
}

func (c *anyoauthConnector) HandleCallback(s connector.Scopes, connData []byte, r *http.Request) (identity connector.Identity, err error) {
	q := r.URL.Query()
	if errType := q.Get("error"); errType != "" {
		return identity, connector.CallbackError(errType, q.Get("error_description"))
	}

	if len(connData) == 0 {
		return identity, errors.New("anyoauth: missing connector data with PKCE code verifier")
	}
	var data connectorData
	if err := json.Unmarshal(connData, &data); err != nil {
		return identity, fmt.Errorf("anyoauth: unmarshal connector data: %v", err)
	}
	if data.CodeVerifier == "" {
		return identity, errors.New("anyoauth: connector data is missing the PKCE code verifier")
	}

	oauth2Config := c.oauth2Config(s)
	ctx := r.Context()
	if c.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, c.httpClient)
	}

	token, err := oauth2Config.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(data.CodeVerifier))
	if err != nil {
		return identity, connector.ExchangeError("anyoauth", err)
	}

	client := oauth2Config.Client(ctx, token)
	p, err := c.profile(ctx, client)
	if err != nil {
		return identity, fmt.Errorf("anyoauth: get profile: %w", err)
	}
	if p.Subject == "" {
		return identity, errors.New("anyoauth: profile response is missing required subject")
	}

	username := p.Name
	if username == "" {
		username = p.Username
	}
	if username == "" {
		username = p.Email
	}

	identity = connector.Identity{
		UserID:            p.Subject,
		Username:          username,
		PreferredUsername: p.Username,
		Email:             p.Email,
		EmailVerified:     p.EmailVerified,
	}

	c.logger.DebugContext(ctx, "anyoauth: login succeeded", "subject", p.Subject, "provider", p.Provider)
	return identity, nil
}

type profile struct {
	Subject       string `json:"subject"`
	Provider      string `json:"provider"`
	Name          string `json:"name"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"emailVerified"`
	AvatarURL     string `json:"avatarUrl"`
}

// profile queries the AnyOAuth profile endpoint. The HTTP client is created by
// golang.org/x/oauth2 and adds the bearer token to each request.
func (c *anyoauthConnector) profile(ctx context.Context, client *http.Client) (profile, error) {
	var p profile
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/profile", nil)
	if err != nil {
		return p, fmt.Errorf("new request: %v", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return p, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if err != nil {
			return p, fmt.Errorf("read response: %v", err)
		}
		return p, fmt.Errorf("unexpected status %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&p); err != nil {
		return p, fmt.Errorf("decode response: %v", err)
	}
	return p, nil
}
