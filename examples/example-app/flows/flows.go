// Package flows is the "flow tester" mode of the example app: the OpenID
// Connect flows and the tools for looking at their tokens.
package flows

import (
	"context"
	"net/http"
	"strings"
	"time"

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
	*Client

	// ctx ends when the server does; device polls hang off it.
	ctx context.Context

	pkce                 bool
	sessionCheckInterval time.Duration

	web      *web.Renderer
	sessions *session.Store
}

// New performs OIDC discovery and returns a Tester. Cancelling ctx stops its
// background work.
func New(ctx context.Context, cfg Config, renderer *web.Renderer) (*Tester, error) {
	client, err := discover(cfg)
	if err != nil {
		return nil, err
	}

	return &Tester{
		Client:               client,
		ctx:                  ctx,
		pkce:                 cfg.PKCE,
		sessionCheckInterval: cfg.SessionCheckInterval,
		web:                  renderer,
		sessions:             session.NewStore(),
	}, nil
}

// Register adds the flow tester's routes to mux.
func (s *Tester) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /", s.handleNotFound)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// Back-channel logout. The provider POSTs here directly, so it takes no
	// session cookie and belongs to no browser. The event stream is the other
	// half: it is how an open page finds out, without waiting to be reloaded.
	mux.HandleFunc("POST /backchannel-logout", s.handleBackchannelLogout)
	mux.HandleFunc("GET /events", s.handleEvents)

	// Parse redirect URI to register callback on the correct path.
	mux.HandleFunc("GET "+s.callbackPath(), s.handleAuthCallback)
	mux.HandleFunc("POST "+s.fragmentPath(), s.handleFragment)

	mux.HandleFunc("GET /device/new", s.handleDeviceForm)
	mux.HandleFunc("POST /device/login", s.handleDeviceStart)
	mux.HandleFunc("GET /device", s.handleDeviceStatus)
	mux.HandleFunc("POST /device/poll", s.handleDevicePoll)
	mux.HandleFunc("GET /device/result", s.handleDeviceComplete)

	// Grants that need no browser redirect: a page for the parameters, and the
	// endpoint the page posts to.
	mux.HandleFunc("GET /grant/{id}", s.handleGrantForm)
	mux.HandleFunc("POST /grant/{id}", s.handleGrant)

	mux.HandleFunc("GET /tokens", s.handleTokens)

	// Tools for looking at a token you already hold.
	mux.HandleFunc("GET /tools", s.handleTools)
	mux.HandleFunc("GET /tools/{id}", s.handleToolForm)
	mux.HandleFunc("POST /tools/{id}", s.handleTool)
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
