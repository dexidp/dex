// Package flows is the "flow tester" mode of the example app: the OpenID
// Connect flows and the tools for looking at their tokens.
package flows

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Config configures the Tester.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	IssuerURL    string
	PKCE         bool
	RootCAs      string
	Debug        bool

	// SessionCheckInterval is how stale the app lets its idea of the provider's
	// session get before confirming it with a prompt=none request. Zero turns
	// the check off.
	SessionCheckInterval time.Duration
}

// Tester serves the flow tester's pages.
type Tester struct {
	clientID     string
	clientSecret string
	redirectURI  string
	pkce         bool

	sessionCheckInterval time.Duration

	provider        *oidc.Provider
	verifier        *oidc.IDTokenVerifier
	scopesSupported []string
	grantsSupported []string
	offlineAsScope  bool

	// Discovered endpoint URLs.
	deviceAuthURL      string
	userInfoURL        string
	jwksURL            string
	introspectURL      string
	endSessionEndpoint string

	client   *http.Client
	web      *web.Renderer
	sessions *session.Store
}

// New performs OIDC discovery and returns a Tester.
func New(cfg Config, renderer *web.Renderer) (*Tester, error) {
	client, err := newHTTPClient(cfg.RootCAs, cfg.Debug)
	if err != nil {
		return nil, err
	}

	ctx := oidc.ClientContext(context.Background(), client)
	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("failed to query provider %q: %v", cfg.IssuerURL, err)
	}

	// Extract discovery metadata: scopes and endpoint URLs.
	var discovery struct {
		ScopesSupported             []string `json:"scopes_supported"`
		GrantTypesSupported         []string `json:"grant_types_supported"`
		UserInfoEndpoint            string   `json:"userinfo_endpoint"`
		DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint"`
		JWKSURI                     string   `json:"jwks_uri"`
		IntrospectionEndpoint       string   `json:"introspection_endpoint"`
		EndSessionEndpoint          string   `json:"end_session_endpoint"`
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

	return &Tester{
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		redirectURI:  cfg.RedirectURI,
		pkce:         cfg.PKCE,

		sessionCheckInterval: cfg.SessionCheckInterval,

		provider:        provider,
		verifier:        provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		scopesSupported: discovery.ScopesSupported,
		grantsSupported: discovery.GrantTypesSupported,
		offlineAsScope:  offlineAsScope,

		deviceAuthURL:      discovery.DeviceAuthorizationEndpoint,
		userInfoURL:        discovery.UserInfoEndpoint,
		jwksURL:            discovery.JWKSURI,
		introspectURL:      introspectURL,
		endSessionEndpoint: discovery.EndSessionEndpoint,

		client:   client,
		web:      renderer,
		sessions: session.NewStore(),
	}, nil
}

// Register adds the flow tester's routes to mux.
func (s *Tester) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// Back-channel logout. The provider POSTs here directly, so it takes no
	// session cookie and belongs to no browser. The event stream is the other
	// half: it is how an open page finds out, without waiting to be reloaded.
	mux.HandleFunc("POST /backchannel-logout", s.handleBackchannelLogout)
	mux.HandleFunc("GET /events", s.handleEvents)

	// Parse redirect URI to register callback on the correct path.
	callbackPath := "/callback"
	if u, err := url.Parse(s.redirectURI); err == nil && u.Path != "" {
		callbackPath = u.Path
	}
	mux.HandleFunc("GET "+callbackPath, s.handleAuthCallback)

	mux.HandleFunc("POST /device/login", s.handleDeviceStart)
	mux.HandleFunc("GET /device", s.handleDeviceStatus)
	mux.HandleFunc("POST /device/poll", s.handleDevicePoll)
	mux.HandleFunc("GET /device/result", s.handleDeviceComplete)

	// Grants that need no browser redirect: a page for the parameters, and the
	// endpoint the page posts to.
	mux.HandleFunc("GET /grant/{grant}", s.handleGrantForm)
	mux.HandleFunc("POST /grant/refresh", s.handleRefreshGrant)
	mux.HandleFunc("POST /grant/client-credentials", s.handleClientCredentialsGrant)
	mux.HandleFunc("POST /grant/password", s.handlePasswordGrant)
	mux.HandleFunc("POST /grant/token-exchange", s.handleTokenExchangeGrant)

	mux.HandleFunc("GET /tokens", s.handleTokens)

	// Tools for looking at a token you already hold.
	mux.HandleFunc("GET /tools", s.handleTools)
	mux.HandleFunc("GET /tools/{tool}", s.handleToolForm)
	mux.HandleFunc("POST /tools/introspect", s.handleIntrospect)
	mux.HandleFunc("POST /tools/verify", s.handleVerify)
	mux.HandleFunc("POST /userinfo", s.handleUserInfo)
}

// supportsGrant reports whether the provider advertises a grant, to leave out
// the buttons of the ones it would refuse.
func (s *Tester) supportsGrant(grant string) bool {
	if len(s.grantsSupported) == 0 {
		// Nothing advertised: offer everything rather than nothing, since the
		// metadata field is optional.
		return true
	}
	return slices.Contains(s.grantsSupported, grant)
}

// oauth2Config returns an oauth2.Config for the given scopes.
func (s *Tester) oauth2Config(scopes []string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     s.clientID,
		ClientSecret: s.clientSecret,
		Endpoint:     s.provider.Endpoint(),
		Scopes:       scopes,
		RedirectURL:  s.redirectURI,
	}
}

// sessionKey is the context key of a request's sessionHolder.
type sessionKey struct{}

// sessionHolder remembers the session resolved for one request, so that asking
// twice on a browser's first request cannot create two sessions.
type sessionHolder struct{ sess *session.Session }

// WithSession gives every request a place to remember its session. The routes
// added by Register need it.
func (s *Tester) WithSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), sessionKey{}, &sessionHolder{})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// session returns this browser's session, creating one if needed. It is for
// handlers that are about to record something on it.
func (s *Tester) session(w http.ResponseWriter, r *http.Request) *session.Session {
	holder := r.Context().Value(sessionKey{}).(*sessionHolder)
	if holder.sess == nil {
		holder.sess = s.sessions.Ensure(w, r, s.secureCookies())
	}
	return holder.sess
}

// existingSession returns this browser's session, or nil if it has none.
func (s *Tester) existingSession(r *http.Request) *session.Session {
	holder := r.Context().Value(sessionKey{}).(*sessionHolder)
	if holder.sess == nil {
		holder.sess = s.sessions.Lookup(r)
	}
	return holder.sess
}

// sessionState returns what this browser's session holds, without creating one.
func (s *Tester) sessionState(r *http.Request) session.State {
	if sess := s.existingSession(r); sess != nil {
		return sess.State()
	}
	return session.State{}
}

// secureCookies reports whether the app is served over HTTPS, judging by its
// redirect URI.
func (s *Tester) secureCookies() bool {
	return strings.HasPrefix(s.redirectURI, "https://")
}
