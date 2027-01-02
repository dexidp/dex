package router

import (
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/gorilla/handlers"

	"github.com/dexidp/dex/server/reqctx"
)

// Mux registers HTTP routes. New returns the implementation used by the server
// (path prefixing, per-route headers, CORS); handlers only name their routes and
// the methods they accept. Other methods are answered with 405; a route mounted
// without methods accepts all of them.
//
// A route that lists HEAD serves it with its GET handler, and net/http drops the
// body. List HEAD only where GET changes nothing.
type Mux interface {
	// Handle mounts h at pattern.
	Handle(pattern string, h http.Handler, methods ...string)
	// HandleFunc mounts h at pattern.
	HandleFunc(pattern string, h http.HandlerFunc, methods ...string)
	// HandleCORS mounts h at pattern with cross-origin support (discovery,
	// token, keys and similar public endpoints).
	HandleCORS(pattern string, h http.HandlerFunc, methods ...string)
	// HandleRootCORS is HandleCORS for a route that lives outside the issuer
	// path: pattern is registered as given, without the issuer path prefix.
	// RFC 8414 needs it, as it puts the issuer path after the well-known part.
	HandleRootCORS(pattern string, h http.HandlerFunc, methods ...string)
	// HandlePrefix mounts h for every path under pattern, stripping the prefix.
	HandlePrefix(pattern string, h http.Handler)
}

// Handler is a self-contained domain that mounts its own routes on the given
// Mux. The server collects handlers and calls Mount on each.
type Handler interface {
	Mount(Mux)
}

// Config configures the Mux returned by New.
type Config struct {
	// Router is the underlying mux routes are registered on.
	Router *http.ServeMux
	// IssuerPath is prefixed onto every registered route.
	IssuerPath string
	// Headers are added to every response.
	Headers http.Header
	// RealIPHeader, when set, names the header the real client IP is read from.
	RealIPHeader string
	// Instrument wraps a handler with request metrics.
	Instrument func(name string, h http.Handler) http.HandlerFunc
	// RealIP extracts the client IP from a request.
	RealIP func(*http.Request) (string, error)
	// MethodNotAllowed answers requests with a method the route does not accept.
	MethodNotAllowed http.HandlerFunc
	// CORSOrigins / CORSHeaders configure HandleCORS; CORS is skipped when
	// CORSOrigins is empty.
	CORSOrigins []string
	CORSHeaders []string
}

// New returns a Mux backed by the given config. Handle/HandleFunc/HandleCORS
// prefix the route with the issuer path and wrap it with the response headers,
// request-id/real-ip context, and instrumentation. HandlePrefix mounts static
// asset trees directly (stripped of the prefix) without that wrapping.
func New(c Config) Mux { return mountMux{c} }

type mountMux struct{ c Config }

// wrap applies the common response headers, request-id/real-ip context, and
// instrumentation to a handler.
func (m mountMux) wrap(name string, h http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for k, v := range m.c.Headers {
			w.Header()[k] = v
		}
		// Context values are used for logging purposes with the log/slog logger.
		rCtx := reqctx.WithRequestID(r.Context())
		if m.c.RealIPHeader != "" && m.c.RealIP != nil {
			if realIP, err := m.c.RealIP(r); err == nil {
				rCtx = reqctx.WithRemoteIP(rCtx, realIP)
			}
		}
		m.c.Instrument(name, h)(w, r.WithContext(rCtx))
	}
}

// restrict passes only the given methods to h. No methods means all of them.
func (m mountMux) restrict(h http.Handler, methods []string) http.Handler {
	if len(methods) == 0 {
		return h
	}
	allow := strings.Join(methods, ", ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(methods, r.Method) {
			w.Header().Set("Allow", allow)
			m.c.MethodNotAllowed(w, r)
			return
		}
		if r.Method == http.MethodHead {
			get := *r
			get.Method = http.MethodGet
			r = &get
		}
		h.ServeHTTP(w, r)
	})
}

func (m mountMux) Handle(p string, h http.Handler, methods ...string) {
	pattern := path.Join(m.c.IssuerPath, p)
	if strings.HasSuffix(pattern, "/") {
		// A trailing slash would match the whole subtree.
		pattern += "{$}"
	}
	m.c.Router.Handle(pattern, m.wrap(p, m.restrict(h, methods)))
}

func (m mountMux) HandleFunc(p string, h http.HandlerFunc, methods ...string) {
	m.Handle(p, h, methods...)
}

func (m mountMux) HandlePrefix(p string, h http.Handler) {
	prefix := path.Join(m.c.IssuerPath, p)
	m.c.Router.Handle(prefix+"/", http.StripPrefix(prefix, h))
}

// cors restricts h to the given methods and adds cross-origin support.
func (m mountMux) cors(h http.HandlerFunc, methods []string) http.Handler {
	// Inside the CORS handler, which answers preflight requests itself.
	handler := m.restrict(h, methods)
	if len(m.c.CORSOrigins) > 0 {
		cors := handlers.CORS(
			handlers.AllowedOrigins(m.c.CORSOrigins),
			handlers.AllowedHeaders(m.c.CORSHeaders),
		)
		handler = cors(handler)
	}
	return handler
}

func (m mountMux) HandleCORS(p string, h http.HandlerFunc, methods ...string) {
	m.Handle(p, m.cors(h, methods))
}

func (m mountMux) HandleRootCORS(p string, h http.HandlerFunc, methods ...string) {
	m.c.Router.Handle(p, m.wrap(p, m.cors(h, methods)))
}
