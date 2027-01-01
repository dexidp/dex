// Package server assembles the example app from its two modes and serves it.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dexidp/dex/examples/example-app/admin"
	"github.com/dexidp/dex/examples/example-app/flows"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Options configures the Server.
type Options struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	IssuerURL    string
	PKCE         bool
	RootCAs      string
	Debug        bool

	// ListenAddr is the URL the app is served at, as given to Run. It and the
	// redirect URI name the hosts a request may be addressed to.
	ListenAddr string

	// SessionCheckInterval is how stale the app lets its idea of the provider's
	// session get before confirming it with a prompt=none request. Zero turns
	// the check off.
	SessionCheckInterval time.Duration

	// gRPC API. An empty GRPCAddr leaves the admin console unconnected.
	GRPCAddr       string
	GRPCCA         string
	GRPCClientCert string
	GRPCClientKey  string
}

// Server is the HTTP server for the example OIDC client application.
type Server struct {
	handler http.Handler
	admin   *admin.Console
	cancel  context.CancelFunc // stops the background work
}

// New creates a Server. It performs OIDC discovery, so the provider must be up.
func New(opts Options) (*Server, error) {
	renderer, err := web.NewRenderer()
	if err != nil {
		return nil, err
	}
	static, err := web.Static()
	if err != nil {
		return nil, err
	}

	console, err := admin.New(admin.Config{
		Addr:       opts.GRPCAddr,
		CA:         opts.GRPCCA,
		ClientCert: opts.GRPCClientCert,
		ClientKey:  opts.GRPCClientKey,
		ClientID:   opts.ClientID,
	}, renderer)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	tester, err := flows.New(ctx, flows.Config{
		ClientID:             opts.ClientID,
		ClientSecret:         opts.ClientSecret,
		RedirectURI:          opts.RedirectURI,
		IssuerURL:            opts.IssuerURL,
		PKCE:                 opts.PKCE,
		RootCAs:              opts.RootCAs,
		Debug:                opts.Debug,
		SessionCheckInterval: opts.SessionCheckInterval,
	}, renderer)
	if err != nil {
		cancel()
		console.Close()
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", static))
	tester.Register(mux)
	console.Register(mux)

	// Refuse cross-origin form posts, which would otherwise let any web page act
	// through this app. Server-to-server calls such as back-channel logout pass.
	handler, err := knownHosts(opts.ListenAddr, opts.RedirectURI,
		http.NewCrossOriginProtection().Handler(tester.WithSession(mux)))
	if err != nil {
		cancel()
		console.Close()
		return nil, err
	}

	return &Server{handler: handler, admin: console, cancel: cancel}, nil
}

// Handler returns the app's HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close stops the app's background work and closes its connections.
func (s *Server) Close() {
	s.cancel()
	s.admin.Close()
}

// Run starts the HTTP(S) server with graceful shutdown on SIGINT/SIGTERM.
func (s *Server) Run(listenAddr, tlsCert, tlsKey string) error {
	defer s.Close()

	u, err := url.Parse(listenAddr)
	if err != nil {
		return fmt.Errorf("parse listen address: %v", err)
	}

	// Shutdown waits for handlers to return and does not cancel their contexts, so
	// a response that never ends on its own — the event stream — would hold it open
	// forever. Deriving every request from a context cancelled below is what lets
	// those handlers notice and finish.
	baseCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()

	srv := &http.Server{
		Addr:        u.Host,
		Handler:     s.Handler(),
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening on " + listenAddr)
		switch u.Scheme {
		case "http":
			errCh <- srv.ListenAndServe()
		case "https":
			errCh <- srv.ListenAndServeTLS(tlsCert, tlsKey)
		default:
			errCh <- fmt.Errorf("listen address %q is not using http or https", listenAddr)
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down...")
		s.Close()

		// Cut the long-lived handlers loose, then give the rest a moment to drain.
		// The deadline matters: a second interrupt will not help, because
		// NotifyContext has already taken the signal away from the default handler.
		cancelRequests()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}
