// Package google implements logging in through Google's OpenID Connect provider.
package google

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/exp/slices"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	admin "google.golang.org/api/admin/directory/v1"
	cloudidentity "google.golang.org/api/cloudidentity/v1"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"

	"github.com/dexidp/dex/connector"
	pkg_groups "github.com/dexidp/dex/pkg/groups"
	"github.com/dexidp/dex/pkg/httpclient"
)

const (
	issuerURL                  = "https://accounts.google.com"
	wildcardDomainToAdminEmail = "*"
)

// jwksFetchTimeout bounds a fetch of Google's signing keys.
var jwksFetchTimeout = 5 * time.Second

// googleTokenInfoURL returns which client an access token was issued to.
const googleTokenInfoURL = "https://oauth2.googleapis.com/tokeninfo"

// Config holds configuration options for Google logins.
type Config struct {
	ClientID     string `json:"clientID"`
	ClientSecret string `json:"clientSecret"`
	RedirectURI  string `json:"redirectURI"`

	Scopes []string `json:"scopes"` // defaults to "profile" and "email"

	// Optional list of whitelisted domains
	// If this field is nonempty, only users from a listed domain will be allowed to log in
	HostedDomains []string `json:"hostedDomains"`

	// Optional list of whitelisted groups
	// If this field is nonempty, only users from a listed group will be allowed to log in
	Groups []string `json:"groups"`

	// Optional path to service account json
	// If nonempty, and groups claim is made, will use authentication from file to
	// check groups with the admin directory api
	ServiceAccountFilePath string `json:"serviceAccountFilePath"`

	// Deprecated: Use DomainToAdminEmail
	AdminEmail string

	// Required if ServiceAccountFilePath
	// The map workspace domain to email of a GSuite super user which the service account will impersonate
	// when listing groups. An empty email disables impersonation: the service account then calls the
	// Directory API as itself and needs an admin role (e.g. Groups Reader) assigned in the Workspace.
	// In that mode only groups from the user's own domain are returned.
	DomainToAdminEmail map[string]string

	// If this field is true, fetch direct group membership and transitive group membership
	FetchTransitiveGroupMembership bool `json:"fetchTransitiveGroupMembership"`

	// Optional value for the prompt parameter, defaults to consent when offline_access
	// scope is requested
	PromptType *string `json:"promptType"`
}

// Open returns a connector which can be used to login users through Google.
func (c *Config) Open(id string, logger *slog.Logger) (conn connector.Connector, err error) {
	logger = logger.With(slog.Group("connector", "type", "google", "id", id))
	if c.AdminEmail != "" {
		logger.Warn(`use "domainToAdminEmail.*" option instead of "adminEmail"`, "deprecated", true)
		if c.DomainToAdminEmail == nil {
			c.DomainToAdminEmail = make(map[string]string)
		}

		c.DomainToAdminEmail[wildcardDomainToAdminEmail] = c.AdminEmail
	}

	httpClient, err := httpclient.NewHTTPClient(nil, false)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %v", err)
	}

	bgctx, cancel := context.WithCancel(context.Background())
	// The provider keeps this client for fetching the signing keys too.
	ctx := context.WithValue(bgctx, oauth2.HTTPClient, httpClient)

	provider, err := oidc.NewProvider(ctx, issuerURL)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to get provider: %v", err)
	}

	scopes := []string{oidc.ScopeOpenID}
	if len(c.Scopes) > 0 {
		scopes = append(scopes, c.Scopes...)
	} else {
		scopes = append(scopes, "profile", "email")
	}

	adminSrv := make(map[string]*admin.Service)

	// A service account credential needs domainToAdminEmail to know which domains to serve.
	// An empty admin email for a domain makes the service account call the API as itself.
	if len(c.DomainToAdminEmail) == 0 && c.ServiceAccountFilePath != "" {
		cancel()
		return nil, fmt.Errorf("directory service requires the domainToAdminEmail option to be configured")
	}

	if (len(c.DomainToAdminEmail) > 0) || slices.Contains(scopes, "groups") {
		for domain, adminEmail := range c.DomainToAdminEmail {
			srv, err := createDirectoryService(httpClient, c.ServiceAccountFilePath, adminEmail, logger)
			if err != nil {
				cancel()
				return nil, fmt.Errorf("could not create directory service: %v", err)
			}

			adminSrv[domain] = srv
		}
	}

	promptType := "consent"
	if c.PromptType != nil {
		promptType = *c.PromptType
	}

	clientID := c.ClientID
	verifier := newVerifier(ctx, provider, clientID)
	return &googleConnector{
		redirectURI: c.RedirectURI,
		oauth2Config: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: c.ClientSecret,
			Endpoint:     provider.Endpoint(),
			Scopes:       scopes,
			RedirectURL:  c.RedirectURI,
		},
		clientID:                       clientID,
		provider:                       provider,
		verifier:                       verifier,
		httpClient:                     httpClient,
		tokenInfoURL:                   googleTokenInfoURL,
		logger:                         logger,
		cancel:                         cancel,
		hostedDomains:                  c.HostedDomains,
		groups:                         c.Groups,
		serviceAccountFilePath:         c.ServiceAccountFilePath,
		domainToAdminEmail:             c.DomainToAdminEmail,
		fetchTransitiveGroupMembership: c.FetchTransitiveGroupMembership,
		adminSrv:                       adminSrv,
		promptType:                     promptType,
	}, nil
}

// newVerifier returns the ID token verifier for logins and token exchange.
// go-oidc fetches the signing keys in the background, on a context detached
// from the request, and every verification that needs the keys waits on that
// one fetch. The default client has no overall timeout, so a keys endpoint that
// accepts the connection and never answers would stall every verification.
func newVerifier(ctx context.Context, provider *oidc.Provider, clientID string) *oidc.IDTokenVerifier {
	keysCtx := context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
		Timeout: jwksFetchTimeout,
	})
	return provider.VerifierContext(keysCtx, &oidc.Config{ClientID: clientID})
}

// verifyError wraps err from a token verification with msg. A failure to fetch
// Google's signing keys becomes a connector.UpstreamUnavailableError, unless ctx
// was canceled, because then the request ended and not the upstream. go-oidc
// formats that failure into the verification error with %v, so it can only be
// recognized by go-oidc's wording.
func verifyError(ctx context.Context, msg string, err error) error {
	unavailable := strings.HasPrefix(err.Error(), "failed to verify signature: fetching keys") && ctx.Err() == nil
	err = fmt.Errorf("%s: %v", msg, err)
	if unavailable {
		return &connector.UpstreamUnavailableError{Err: err}
	}
	return err
}

var (
	_ connector.CallbackConnector      = (*googleConnector)(nil)
	_ connector.RefreshConnector       = (*googleConnector)(nil)
	_ connector.TokenIdentityConnector = (*googleConnector)(nil)
)

type googleConnector struct {
	redirectURI                    string
	oauth2Config                   *oauth2.Config
	clientID                       string
	provider                       *oidc.Provider
	verifier                       *oidc.IDTokenVerifier
	httpClient                     *http.Client
	tokenInfoURL                   string
	cancel                         context.CancelFunc
	logger                         *slog.Logger
	hostedDomains                  []string
	groups                         []string
	serviceAccountFilePath         string
	domainToAdminEmail             map[string]string
	fetchTransitiveGroupMembership bool
	adminSrv                       map[string]*admin.Service
	promptType                     string
}

func (c *googleConnector) Close() error {
	c.cancel()
	return nil
}

// matchHostedDomain reports whether the given Google "hd" claim is allowed by
// the configured hostedDomains list. An entry of "*" acts as a wildcard that
// accepts any non-empty hd claim, allowing operators to require that users
// authenticate with a Workspace account (any domain) rather than a personal
// account, without enumerating every domain.
func matchHostedDomain(claim string, allowed []string) bool {
	for _, domain := range allowed {
		if domain == "*" && claim != "" {
			return true
		}
		if claim == domain {
			return true
		}
	}
	return false
}

func (c *googleConnector) LoginURL(s connector.Scopes, callbackURL, state string) (string, []byte, error) {
	if c.redirectURI != callbackURL {
		return "", nil, fmt.Errorf("expected callback URL %q did not match the URL in the config %q", callbackURL, c.redirectURI)
	}

	var opts []oauth2.AuthCodeOption
	if len(c.hostedDomains) > 0 {
		preferredDomain := c.hostedDomains[0]
		if len(c.hostedDomains) > 1 {
			preferredDomain = "*"
		}
		opts = append(opts, oauth2.SetAuthURLParam("hd", preferredDomain))
	}

	if s.OfflineAccess {
		opts = append(opts, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", c.promptType))
	}

	return c.oauth2Config.AuthCodeURL(state, opts...), nil, nil
}

func (c *googleConnector) HandleCallback(s connector.Scopes, connData []byte, r *http.Request) (identity connector.Identity, err error) {
	q := r.URL.Query()
	if errType := q.Get("error"); errType != "" {
		return identity, connector.CallbackError(errType, q.Get("error_description"))
	}

	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, c.httpClient)

	token, err := c.oauth2Config.Exchange(ctx, q.Get("code"))
	if err != nil {
		return identity, connector.ExchangeError("google", err)
	}

	return c.createIdentity(ctx, identity, s, token)
}

func (c *googleConnector) Refresh(ctx context.Context, s connector.Scopes, identity connector.Identity) (connector.Identity, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.httpClient)

	t := &oauth2.Token{
		RefreshToken: string(identity.ConnectorData),
		Expiry:       time.Now().Add(-time.Hour),
	}
	if err := connector.CheckRefreshable(t); err != nil {
		return identity, fmt.Errorf("google: %w", err)
	}
	token, err := c.oauth2Config.TokenSource(ctx, t).Token()
	if err != nil {
		return identity, fmt.Errorf("google: failed to get token: %w", err)
	}

	return c.createIdentity(ctx, identity, s, token)
}

// googleClaims are the claims read from a Google ID token or userinfo response.
type googleClaims struct {
	Subject       string `json:"sub"`
	Username      string `json:"name"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	HostedDomain  string `json:"hd"`
}

func (c *googleConnector) createIdentity(ctx context.Context, identity connector.Identity, s connector.Scopes, token *oauth2.Token) (connector.Identity, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return identity, errors.New("google: no id_token in token response")
	}
	idToken, err := c.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return identity, verifyError(ctx, "google: failed to verify ID Token", err)
	}

	var claims googleClaims
	if err := idToken.Claims(&claims); err != nil {
		return identity, fmt.Errorf("oidc: failed to decode claims: %v", err)
	}
	claims.Subject = idToken.Subject

	return c.identityFromClaims(ctx, identity, s, claims, token)
}

// TokenIdentity is used for token exchange. It accepts a Google ID token, which
// is verified against Google's signing keys, or a Google access token, which is
// checked with Google's tokeninfo endpoint and then read from userinfo. Either
// token must have been issued to the connector's client ID, otherwise any site
// with "Sign in with Google" could replay its users' tokens here. The same
// hosted domain and group checks as a regular login apply.
//
// The server decides whether to include group claims in the issued token.
// Cloud Identity membership lookups require a verified Google access token.
func (c *googleConnector) TokenIdentity(ctx context.Context, subjectTokenType, subjectToken string) (connector.Identity, error) {
	var identity connector.Identity
	var claims googleClaims
	var token oauth2.Token

	switch subjectTokenType {
	case "urn:ietf:params:oauth:token-type:id_token":
		idToken, err := c.verifier.Verify(ctx, subjectToken)
		if err != nil {
			return identity, verifyError(ctx, "google: failed to verify token", err)
		}
		if err := idToken.Claims(&claims); err != nil {
			return identity, fmt.Errorf("google: failed to decode claims: %v", err)
		}
		claims.Subject = idToken.Subject
	case "urn:ietf:params:oauth:token-type:access_token":
		tokenSubject, err := c.accessTokenSubject(ctx, subjectToken)
		if err != nil {
			return identity, err
		}
		if err := c.userInfo(ctx, subjectToken, &claims); err != nil {
			return identity, err
		}
		if claims.Subject != tokenSubject {
			return identity, errors.New("google: userinfo subject does not match the access token")
		}
		token.AccessToken = subjectToken
	default:
		return identity, fmt.Errorf("google: unknown token type for token exchange: %s", subjectTokenType)
	}

	if claims.Subject == "" {
		return identity, errors.New(`google: missing "sub" claim`)
	}

	return c.identityFromClaims(ctx, identity, connector.Scopes{Groups: true}, claims, &token)
}

// accessTokenSubject asks Google's tokeninfo endpoint about an access token and
// returns its subject if it was issued to the connector's client ID. Userinfo
// can't tell which client a token belongs to.
func (c *googleConnector) accessTokenSubject(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenInfoURL,
		strings.NewReader(url.Values{"access_token": {accessToken}}.Encode()))
	if err != nil {
		return "", fmt.Errorf("google: failed to create tokeninfo request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var info struct {
		Audience string `json:"aud"`
		Subject  string `json:"sub"`
	}
	if err := c.getJSON(req, "tokeninfo", &info); err != nil {
		return "", err
	}
	if info.Audience != c.clientID {
		return "", errors.New("google: access token was not issued to this client")
	}
	if info.Subject == "" {
		return "", errors.New(`google: tokeninfo response has no "sub"`)
	}
	return info.Subject, nil
}

// userInfo reads the claims of an access token's user from Google's userinfo
// endpoint.
func (c *googleConnector) userInfo(ctx context.Context, accessToken string, claims *googleClaims) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.provider.UserInfoEndpoint(), nil)
	if err != nil {
		return fmt.Errorf("google: failed to create userinfo request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	return c.getJSON(req, "userinfo", claims)
}

// getJSON sends req with the connector's HTTP client and decodes the JSON body
// of a 200 response into out. A request that doesn't get an answer, or gets a
// 5xx, returns a connector.UpstreamUnavailableError so the client can retry,
// unless ctx was canceled, because then the request ended and not the upstream.
// Any other status means Google rejected the token.
func (c *googleConnector) getJSON(req *http.Request, endpoint string, out any) error {
	client := c.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		err = fmt.Errorf("google: failed to call %s: %v", endpoint, err)
		if req.Context().Err() == nil {
			return &connector.UpstreamUnavailableError{Err: err}
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusInternalServerError {
		return &connector.UpstreamUnavailableError{Err: fmt.Errorf("google: %s returned %s", endpoint, resp.Status)}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("google: access token rejected by %s: %s", endpoint, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("google: failed to decode %s response: %v", endpoint, err)
	}
	return nil
}

func (c *googleConnector) identityFromClaims(ctx context.Context, identity connector.Identity, s connector.Scopes, claims googleClaims, token *oauth2.Token) (connector.Identity, error) {
	// Google sometimes do not return username and other claims. It is correct, according to OIDC spec.
	// One option to solve this is to call the user endpoint, but Google throttles it more aggressive than
	// the token endpoint. For concurrent refreshes it is an unwanted behavior.
	// As a tradeoff, dex preserves previous username and preferred username if absent in the ide token
	// as a way to keep the claims and do not call the userinfo endpoint.
	if claims.Username == "" {
		claims.Username = identity.Username
	}

	if len(c.hostedDomains) > 0 && !matchHostedDomain(claims.HostedDomain, c.hostedDomains) {
		return identity, fmt.Errorf("oidc: unexpected hd claim %v", claims.HostedDomain)
	}

	groups, err := c.getGroups(ctx, s, token, claims.Email, c.fetchTransitiveGroupMembership)
	if err != nil {
		return identity, fmt.Errorf("google: could not retrieve groups: %v", err)
	}

	if len(c.groups) > 0 {
		groups = pkg_groups.Filter(groups, c.groups)
		if len(groups) == 0 {
			return identity, fmt.Errorf("google: %w", &connector.UserNotInRequiredGroupsError{UserID: claims.Email, Groups: c.groups})
		}
	}
	if !s.Groups {
		// Keep allowlist-only memberships out of downstream claims.
		groups = nil
	}

	identity = connector.Identity{
		UserID:        claims.Subject,
		Username:      claims.Username,
		Email:         claims.Email,
		EmailVerified: claims.EmailVerified,
		ConnectorData: []byte(token.RefreshToken),
		Groups:        groups,
	}
	return identity, nil
}

// getGroups looks up memberships for group claims or the login allowlist.
func (c *googleConnector) getGroups(ctx context.Context, s connector.Scopes, token *oauth2.Token, email string, fetchTransitiveGroupMembership bool) ([]string, error) {
	if !s.Groups && len(c.groups) == 0 {
		return nil, nil
	}
	if len(c.adminSrv) > 0 {
		return c.getGroupsUsingAdmin(ctx, email, fetchTransitiveGroupMembership)
	}
	if token.AccessToken != "" && c.hasCloudIdentityGroupScope() {
		return c.getGroupsUsingUser(ctx, token, email, fetchTransitiveGroupMembership)
	}
	return nil, nil
}

// hasCloudIdentityGroupScope returns true if the provided scopes contain the required scope
// to retrieve groups from the Cloud Identity API.
func (c *googleConnector) hasCloudIdentityGroupScope() bool {
	return slices.ContainsFunc(c.oauth2Config.Scopes, func(s string) bool {
		return s == cloudidentity.CloudPlatformScope || s == cloudidentity.CloudIdentityGroupsScope || s == cloudidentity.CloudIdentityGroupsReadonlyScope
	})
}

// getGroupsUsingUser uses the user's OAuth token to look up direct and
// optionally nested memberships through Cloud Identity.
func (c *googleConnector) getGroupsUsingUser(ctx context.Context, token *oauth2.Token, email string, fetchTransitiveGroupMembership bool) ([]string, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.httpClient)
	svc, err := cloudidentity.NewService(ctx, option.WithHTTPClient(c.oauth2Config.Client(ctx, token)))
	if err != nil {
		return nil, err
	}

	var userGroups []string
	resp := &cloudidentity.SearchDirectGroupsResponse{}

	checkedGroups := make(map[string]struct{})
	stack := []string{email}
	for len(stack) > 0 {
		n := len(stack) - 1
		curEmail := stack[n]
		stack = stack[:n]

		query := fmt.Sprintf("member_key_id==%q", curEmail)
		for {
			resp, err = svc.Groups.Memberships.SearchDirectGroups("groups/-").
				Context(ctx).Query(query).PageToken(resp.NextPageToken).Do()
			if err != nil {
				return nil, fmt.Errorf("could not list groups: %v", err)
			}

			for _, m := range resp.Memberships {
				group := m.GroupKey.Id
				if _, exists := checkedGroups[group]; exists {
					continue
				}
				checkedGroups[group] = struct{}{}
				userGroups = append(userGroups, group)
				if !fetchTransitiveGroupMembership {
					continue
				}
				stack = append(stack, group)
			}

			if resp.NextPageToken == "" {
				break
			}
		}
	}

	return userGroups, nil
}

// getGroupsUsingAdmin lists memberships through the Admin SDK.
func (c *googleConnector) getGroupsUsingAdmin(ctx context.Context, email string, fetchTransitiveGroupMembership bool) ([]string, error) {
	var userGroups []string
	checkedGroups := make(map[string]struct{})
	stack := []string{email}
	for len(stack) > 0 {
		n := len(stack) - 1
		curEmail := stack[n]
		stack = stack[:n]

		domain := c.extractDomainFromEmail(curEmail)
		adminSrv, adminEmail, err := c.findAdminService(domain)
		if err != nil {
			return nil, err
		}

		// Without an impersonated admin the Directory API needs the
		// member's domain explicitly and limits the result to that domain.
		restrictToDomain := adminEmail == "" && domain != wildcardDomainToAdminEmail
		if restrictToDomain {
			c.logger.Debug("no admin to impersonate, listing groups of the member's domain only; groups from other domains are skipped",
				"member", curEmail, "domain", domain)
		}

		resp := &admin.Groups{}
		for {
			call := adminSrv.Groups.List().Context(ctx).UserKey(curEmail).PageToken(resp.NextPageToken)
			if restrictToDomain {
				call = call.Domain(domain)
			}
			resp, err = call.Do()
			if err != nil {
				return nil, fmt.Errorf("could not list groups: %v", err)
			}

			for _, g := range resp.Groups {
				group := g.Email
				if _, exists := checkedGroups[group]; exists {
					continue
				}
				checkedGroups[group] = struct{}{}
				// TODO (joelspeed): Make desired group key configurable
				userGroups = append(userGroups, group)
				if !fetchTransitiveGroupMembership {
					continue
				}
				stack = append(stack, group)
			}

			if resp.NextPageToken == "" {
				break
			}
		}
	}

	return userGroups, nil
}

// findAdminService returns the admin service for the domain, falling back to
// the wildcard one, together with the admin email it impersonates (empty if none).
func (c *googleConnector) findAdminService(domain string) (*admin.Service, string, error) {
	key := domain
	adminSrv, ok := c.adminSrv[key]
	if !ok {
		key = wildcardDomainToAdminEmail
		adminSrv, ok = c.adminSrv[key]
		c.logger.Debug("using wildcard admin email to fetch groups", "admin_email", c.domainToAdminEmail[key])
	}

	if !ok {
		return nil, "", fmt.Errorf("unable to find super admin email, domainToAdminEmail for domain: %s not set, %s is also empty", domain, wildcardDomainToAdminEmail)
	}

	return adminSrv, c.domainToAdminEmail[key], nil
}

// extracts the domain name from an email input. If the email is valid, it returns the domain name after the "@" symbol.
// However, in the case of a broken or invalid email, it returns a wildcard symbol.
func (c *googleConnector) extractDomainFromEmail(email string) string {
	at := strings.LastIndex(email, "@")
	if at >= 0 {
		_, domain := email[:at], email[at+1:]

		return domain
	}

	return wildcardDomainToAdminEmail
}

// getCredentialsFromFilePath reads and returns the service account credentials from the file at the provided path.
// If an error occurs during the read, it is returned.
func getCredentialsFromFilePath(serviceAccountFilePath string) ([]byte, error) {
	jsonCredentials, err := os.ReadFile(serviceAccountFilePath)
	if err != nil {
		return nil, fmt.Errorf("error reading credentials from file: %v", err)
	}
	return jsonCredentials, nil
}

// getCredentialsFromDefault retrieves the application's default credentials.
// If the default credential is empty, it attempts to create a new service with metadata credentials.
// If successful, it returns the service and nil error.
// If unsuccessful, it returns the error and a nil service.
func getCredentialsFromDefault(ctx context.Context, email string, logger *slog.Logger) ([]byte, *admin.Service, error) {
	credential, err := google.FindDefaultCredentials(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch application default credentials: %w", err)
	}

	if credential.JSON == nil {
		logger.Info("JSON is empty, using flow for GCE")
		service, err := createServiceWithMetadataServer(ctx, email, logger)
		if err != nil {
			return nil, nil, err
		}
		return nil, service, nil
	}

	return credential.JSON, nil, nil
}

// createServiceWithMetadataServer creates a new service using metadata server.
// If an error occurs during the process, it is returned along with a nil service.
func createServiceWithMetadataServer(ctx context.Context, adminEmail string, logger *slog.Logger) (*admin.Service, error) {
	serviceAccountEmail, err := metadata.EmailWithContext(ctx, "default")
	logger.Info("discovered serviceAccountEmail", "email", serviceAccountEmail)

	if err != nil {
		return nil, fmt.Errorf("unable to get service account email from metadata server: %v", err)
	}

	config := impersonate.CredentialsConfig{
		TargetPrincipal: serviceAccountEmail,
		Scopes:          []string{admin.AdminDirectoryGroupReadonlyScope},
		Lifetime:        0,
		Subject:         adminEmail,
	}

	tokenSource, err := impersonate.CredentialsTokenSource(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("unable to impersonate with %s, error: %v", adminEmail, err)
	}

	return admin.NewService(ctx, option.WithHTTPClient(oauth2.NewClient(ctx, tokenSource)))
}

// createDirectoryService sets up super user impersonation and creates an admin client for calling
// the google admin api. If no serviceAccountFilePath is defined, the application default credential
// is used. Both the token requests and the Directory API calls go through httpClient.
func createDirectoryService(httpClient *http.Client, serviceAccountFilePath, email string, logger *slog.Logger) (*admin.Service, error) {
	var jsonCredentials []byte

	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, httpClient)
	if serviceAccountFilePath == "" {
		logger.Warn("the application default credential is used since the service account file path is not used")
		var service *admin.Service
		var err error
		jsonCredentials, service, err = getCredentialsFromDefault(ctx, email, logger)
		if err != nil {
			return nil, err
		}
		if service != nil {
			return service, nil
		}
	} else {
		var err error
		jsonCredentials, err = getCredentialsFromFilePath(serviceAccountFilePath)
		if err != nil {
			return nil, err
		}
	}
	var cred struct {
		Type                           string `json:"type"`
		ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	}
	if err := json.Unmarshal(jsonCredentials, &cred); err != nil {
		return nil, fmt.Errorf("unable to parse credentials: %v", err)
	}

	switch cred.Type {
	case string(google.ServiceAccount):
		config, err := google.JWTConfigFromJSON(jsonCredentials, admin.AdminDirectoryGroupReadonlyScope)
		if err != nil {
			return nil, fmt.Errorf("unable to parse client secret file to config: %v", err)
		}

		// Only attempt impersonation when there is a user configured
		if email != "" {
			config.Subject = email
		}

		return admin.NewService(ctx, option.WithHTTPClient(config.Client(ctx)))

	case string(google.ExternalAccount):
		return createServiceWithExternalAccount(ctx, jsonCredentials, cred.ServiceAccountImpersonationURL, email, logger)

	default:
		return nil, fmt.Errorf("unsupported credential type %q (expected %q or %q)", cred.Type, google.ServiceAccount, google.ExternalAccount)
	}
}

// createServiceWithExternalAccount creates a directory service using Workload Identity Federation
// (external_account) credentials.
func createServiceWithExternalAccount(ctx context.Context, jsonCredentials []byte, impersonationURL, email string, logger *slog.Logger) (*admin.Service, error) {
	if email == "" {
		logger.Info("using workload identity federation without admin impersonation")
		creds, err := google.CredentialsFromJSONWithType(ctx, jsonCredentials, google.ExternalAccount, admin.AdminDirectoryGroupReadonlyScope)
		if err != nil {
			return nil, fmt.Errorf("unable to parse external account credentials: %v", err)
		}
		return admin.NewService(ctx, option.WithHTTPClient(oauth2.NewClient(ctx, creds.TokenSource)))
	}

	targetPrincipal, err := extractServiceAccountEmail(impersonationURL)
	if err != nil {
		return nil, fmt.Errorf("unable to extract service account from credentials: %v", err)
	}

	logger.Info("using workload identity federation", "targetPrincipal", targetPrincipal)

	// The external_account credential exchanges external cloud credentials for a token
	// impersonating targetPrincipal, and impersonate.CredentialsTokenSource then calls
	// IAM Credentials signJwt on targetPrincipal for domain-wide delegation. Because of
	// this, targetPrincipal needs the Service Account Token Creator role
	// (roles/iam.serviceAccountTokenCreator) on itself; without it Dex starts normally
	// and logins that request groups fail with 403.
	creds, err := google.CredentialsFromJSONWithType(ctx, jsonCredentials, google.ExternalAccount, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("unable to parse external account credentials: %v", err)
	}

	impConfig := impersonate.CredentialsConfig{
		TargetPrincipal: targetPrincipal,
		Scopes:          []string{admin.AdminDirectoryGroupReadonlyScope},
		Subject:         email,
	}

	tokenSource, err := impersonate.CredentialsTokenSource(ctx, impConfig, option.WithHTTPClient(oauth2.NewClient(ctx, creds.TokenSource)))
	if err != nil {
		return nil, fmt.Errorf("unable to create impersonated token source: %v", err)
	}

	return admin.NewService(ctx, option.WithHTTPClient(oauth2.NewClient(ctx, tokenSource)))
}

// extractServiceAccountEmail extracts the service account email from a service account impersonation URL.
// The URL format is: https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/EMAIL:generateAccessToken
func extractServiceAccountEmail(impersonationURL string) (string, error) {
	if impersonationURL == "" {
		return "", errors.New("service_account_impersonation_url is empty in credentials")
	}

	u, err := url.Parse(impersonationURL)
	if err != nil {
		return "", fmt.Errorf("unable to parse service_account_impersonation_url: %w", err)
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && parts[len(parts)-2] == "serviceAccounts" {
		sa, _, _ := strings.Cut(parts[len(parts)-1], ":")
		if sa != "" {
			return sa, nil
		}
	}

	return "", fmt.Errorf("unable to extract service account email from URL: %q", impersonationURL)
}
