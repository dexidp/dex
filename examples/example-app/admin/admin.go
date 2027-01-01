// Package admin is the "Admin API" mode of the example app: a console over
// dex's gRPC API.
package admin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	api "github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Config says where dex's gRPC API is. An empty Addr leaves the console
// unconnected: its page then says what to pass.
type Config struct {
	Addr       string
	CA         string
	ClientCert string
	ClientKey  string
	ClientID   string // the client the app itself runs as
}

// Console serves the admin pages.
type Console struct {
	web  *web.Renderer
	conn *grpc.ClientConn
	api  api.DexClient // nil without an address

	clientID string
}

// New returns a Console, connected if cfg names an address. Plaintext is allowed
// because that is how dex's example config exposes the API locally; anything
// reachable off the host should be given the certificates instead.
func New(cfg Config, renderer *web.Renderer) (*Console, error) {
	c := &Console{web: renderer, clientID: cfg.ClientID}
	if cfg.Addr == "" {
		return c, nil
	}

	creds := insecure.NewCredentials()

	if cfg.CA != "" {
		pool := x509.NewCertPool()
		caCert, err := os.ReadFile(cfg.CA)
		if err != nil {
			return nil, fmt.Errorf("read gRPC CA: %v", err)
		}
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("no certificates found in %q", cfg.CA)
		}

		tlsConfig := &tls.Config{RootCAs: pool}
		if cfg.ClientCert != "" || cfg.ClientKey != "" {
			cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
			if err != nil {
				return nil, fmt.Errorf("load gRPC client key pair: %v", err)
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}
		creds = credentials.NewTLS(tlsConfig)
	}

	conn, err := grpc.NewClient(cfg.Addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("dial gRPC API at %q: %v", cfg.Addr, err)
	}

	c.conn, c.api = conn, api.NewDexClient(conn)
	return c, nil
}

// Close closes the gRPC connection.
func (s *Console) Close() {
	if s.conn != nil {
		s.conn.Close()
	}
}

// Register adds the console's routes to mux.
func (s *Console) Register(mux *http.ServeMux) {
	// The page is served even without a connection, to say what to pass.
	mux.HandleFunc("GET /admin", s.handleAdmin)
	if s.api == nil {
		return
	}
	mux.HandleFunc("GET /admin/client/{id}", s.handleAdminClientDetail)
	mux.HandleFunc("GET /admin/connector/{id}", s.handleAdminConnectorDetail)
	mux.HandleFunc("GET /admin/user/{connector}/{user}", s.handleAdminUserDetail)
	for _, a := range actions {
		mux.HandleFunc("POST "+a.path, s.handleAction(a))
	}
}

// callTimeout bounds the gRPC calls one request makes.
const callTimeout = 10 * time.Second

// connectorTypes are offered by the create form, as the API cannot list them.
// Keep in sync with ConnectorsConfig in server/connector.go.
var connectorTypes = []string{
	"atlassian-crowd", "authproxy", "bitbucket-cloud", "gitea", "github",
	"gitlab", "google", "keystone", "ldap", "linkedin", "microsoft",
	"mockCallback", "mockPassword", "oauth", "oidc", "openshift", "saml",
}

// message is an error as the pages show it: dex's words, without the gRPC
// framing.
func message(err error) string { return status.Convert(err).Message() }

// isNotFound reports whether dex has no such object. It answers some lookups
// with the storage's error under an unknown code.
func isNotFound(err error) bool {
	return status.Code(err) == codes.NotFound || message(err) == "not found"
}

// versionInfo reads what the sidebar shows about the server.
func (s *Console) versionInfo(ctx context.Context) (version, issuer string, err error) {
	v, err := s.api.GetVersion(ctx, &api.VersionReq{})
	if err == nil {
		version = fmt.Sprintf("%s (API %d)", v.Server, v.Api)
	}
	if disco, err := s.api.GetDiscovery(ctx, &api.DiscoveryReq{}); err == nil {
		issuer = disco.Issuer
	}
	return version, issuer, err
}

// connectorGrantTypes pairs each grant with a readable name: the two URNs are
// forty characters of boilerplate and four of meaning.
func connectorGrantTypes() []web.Option {
	return []web.Option{
		{Value: "authorization_code", Label: "authorization_code"},
		{Value: "refresh_token", Label: "refresh_token"},
		{Value: "urn:ietf:params:oauth:grant-type:device_code", Label: "device_code"},
		{Value: "urn:ietf:params:oauth:grant-type:token-exchange", Label: "token_exchange"},
		{Value: "client_credentials", Label: "client_credentials"},
		{Value: "password", Label: "password"},
	}
}

// clientGrantTypes are the grants a client can be restricted to, with those in
// selected ticked. A client can also be limited to the implicit flow.
func clientGrantTypes(selected []string) []web.Option {
	return ticked(append(connectorGrantTypes(), web.Option{Value: "implicit", Label: "implicit"}), selected)
}

// ticked marks the selected options. One that is selected and not offered is
// added, so that saving a form does not drop it.
func ticked(options []web.Option, selected []string) []web.Option {
	for i := range options {
		options[i].Selected = slices.Contains(selected, options[i].Value)
	}
	for _, v := range selected {
		if !slices.ContainsFunc(options, func(o web.Option) bool { return o.Value == v }) {
			options = append(options, web.Option{Value: v, Label: v, Selected: true})
		}
	}
	return options
}

// sections is the console's navigation.
var sections = []web.NavItem{
	{Label: "Clients", URL: sectionURL("clients")},
	{Label: "Passwords", URL: sectionURL("passwords")},
	{Label: "Connectors", URL: sectionURL("connectors")},
	{Label: "Users", URL: sectionURL("identities")},
	{Label: "Sessions", URL: sectionURL("sessions")},
	{Label: "Discovery", URL: sectionURL("discovery")},
}

func sectionURL(section string) string { return "/admin?section=" + section }

// page builds the layout data of a console page.
func page(section, title string) web.Page {
	return web.NewPage(web.ModeAdmin, title, sectionURL(section), sections)
}

// handleAdmin renders one section of the API.
func (s *Console) handleAdmin(w http.ResponseWriter, r *http.Request) {
	section := r.URL.Query().Get("section")
	if section == "" {
		section = "clients"
	}

	data := AdminPageData{
		Page:        page(section, "Admin API"),
		Configured:  s.api != nil,
		Section:     section,
		Notice:      r.URL.Query().Get("notice"),
		Error:       r.URL.Query().Get("error"),
		UserID:      r.URL.Query().Get("user_id"),
		ConnectorID: r.URL.Query().Get("connector_id"),
		Form:        r.URL.Query().Get("mode"),

		ConnectorTypes:      connectorTypes,
		ConnectorGrantTypes: connectorGrantTypes(),
		ClientGrantTypes:    clientGrantTypes(nil),
		OwnClientID:         s.clientID,
	}
	// Without --grpc-addr the page explains itself rather than 404ing, which is
	// how you find out the feature exists at all.
	if s.api == nil {
		s.web.Render(w, "admin", data)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()

	fail := func(err error) {
		if data.Error == "" {
			data.Error = message(err)
		}
	}

	var err error
	if data.Footer.Version, data.Footer.Issuer, err = s.versionInfo(ctx); err != nil {
		fail(err)
	}

	switch section {
	case "clients":
		if resp, err := s.api.ListClients(ctx, &api.ListClientReq{}); err == nil {
			for _, c := range resp.Clients {
				data.Clients = append(data.Clients, clientView(c))
			}
		} else {
			fail(err)
		}

	case "passwords":
		if resp, err := s.api.ListPasswords(ctx, &api.ListPasswordReq{}); err == nil {
			for _, p := range resp.Passwords {
				data.Passwords = append(data.Passwords, AdminPassword{
					Email:    p.Email,
					Username: p.Username,
					UserID:   p.UserId,
				})
			}
		} else {
			fail(err)
		}

	case "connectors":
		if resp, err := s.api.ListConnectors(ctx, &api.ListConnectorReq{}); err == nil {
			for _, c := range resp.Connectors {
				data.Connectors = append(data.Connectors, connectorView(c))
			}
		} else {
			fail(err)
		}

	case "identities":
		if resp, err := s.api.ListUserIdentities(ctx, &api.ListUserIdentitiesReq{}); err == nil {
			for _, u := range resp.Identities {
				data.Identities = append(data.Identities, identityView(u))
			}
		} else {
			fail(err)
		}

	case "discovery":
		endpoints, capabilities, err := s.discoveryEntries(ctx)
		if err != nil {
			fail(err)
		}
		data.Endpoints, data.Capabilities = endpoints, capabilities

	default:
		data.Error = fmt.Sprintf("there is no section %q", section)
		s.web.RenderStatus(w, http.StatusNotFound, "admin", data)
		return

	case "sessions":
		// The two listings are keyed differently, which is a property of the API
		// rather than a choice here: sessions are stored under the ID the
		// connector gave the user, refresh tokens under the encoded sub claim
		// that ends up in tokens.
		// Both are optional filters: without them every session is listed.
		req := &api.ListAuthSessionsReq{UserId: data.UserID, ConnectorId: data.ConnectorID}
		if resp, err := s.api.ListAuthSessions(ctx, req); err == nil {
			for _, sess := range resp.Sessions {
				data.Sessions = append(data.Sessions, AdminSession{
					ID:          sess.Id,
					UserID:      sess.UserId,
					ConnectorID: sess.ConnectorId,
					IPAddress:   sess.IpAddress,
					UserAgent:   sess.UserAgent,
					Created:     epochText(sess.CreatedAt),
					Expires:     epochText(sess.AbsoluteExpiry),
				})
			}
		} else {
			fail(err)
		}

		// Refresh tokens are keyed by the sub claim, which is the user and the
		// connector encoded together.
		if data.UserID != "" && data.ConnectorID != "" {
			subject := idTokenSubject(data.UserID, data.ConnectorID)
			if resp, err := s.api.ListRefresh(ctx, &api.ListRefreshReq{UserId: subject}); err == nil {
				for _, t := range resp.RefreshTokens {
					data.RefreshTokens = append(data.RefreshTokens, AdminRefreshToken{
						ID:       t.Id,
						ClientID: t.ClientId,
						Created:  epochText(t.CreatedAt),
						LastUsed: epochText(t.LastUsed),
					})
				}
			} else {
				fail(err)
			}
		}
	}

	// An edit starts from a row, so the form comes back filled in.
	if id := r.URL.Query().Get("edit"); id != "" && section == "clients" {
		if resp, err := s.api.GetClient(ctx, &api.GetClientReq{Id: id}); err == nil && resp.Client != nil {
			client := clientView(resp.Client)
			data.EditClient = &client
			data.ClientGrantTypes = clientGrantTypes(client.GrantTypes)
		} else if err != nil {
			fail(err)
		}
	}
	if email := r.URL.Query().Get("edit"); email != "" && section == "passwords" {
		for _, p := range data.Passwords {
			if p.Email == email {
				entry := p
				data.EditPassword = &entry
				break
			}
		}
	}

	s.web.Render(w, "admin", data)
}
