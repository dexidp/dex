// Package admin is the "Admin API" mode of the example app: a console over
// dex's gRPC API.
package admin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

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
}

// Console serves the admin pages.
type Console struct {
	web  *web.Renderer
	conn *grpc.ClientConn
	api  api.DexClient // nil without an address
}

// New returns a Console, connected if cfg names an address. Plaintext is allowed
// because that is how dex's example config exposes the API locally; anything
// reachable off the host should be given the certificates instead.
func New(cfg Config, renderer *web.Renderer) (*Console, error) {
	c := &Console{web: renderer}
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
	if s.api != nil {
		mux.HandleFunc("POST /admin/client/create", s.handleAdminCreateClient)
		mux.HandleFunc("POST /admin/client/update", s.handleAdminUpdateClient)
		mux.HandleFunc("POST /admin/client/delete", s.handleAdminDeleteClient)
		mux.HandleFunc("POST /admin/password/create", s.handleAdminCreatePassword)
		mux.HandleFunc("POST /admin/password/update", s.handleAdminUpdatePassword)
		mux.HandleFunc("POST /admin/password/verify", s.handleAdminVerifyPassword)
		mux.HandleFunc("POST /admin/password/delete", s.handleAdminDeletePassword)
		mux.HandleFunc("POST /admin/connector/create", s.handleAdminCreateConnector)
		mux.HandleFunc("POST /admin/connector/delete", s.handleAdminDeleteConnector)
		mux.HandleFunc("POST /admin/identity/delete", s.handleAdminDeleteIdentity)
		mux.HandleFunc("POST /admin/session/delete", s.handleAdminDeleteSession)
		mux.HandleFunc("POST /admin/session/terminate", s.handleAdminTerminateSessions)
		mux.HandleFunc("POST /admin/session/terminate-connector", s.handleAdminTerminateByConnector)
		mux.HandleFunc("GET /admin/client/{id}", s.handleAdminClientDetail)
		mux.HandleFunc("GET /admin/connector/{id}", s.handleAdminConnectorDetail)
		mux.HandleFunc("GET /admin/user/{connector}/{user}", s.handleAdminUserDetail)
		mux.HandleFunc("POST /admin/connector/update", s.handleAdminUpdateConnector)
		mux.HandleFunc("POST /admin/consent/revoke", s.handleAdminRevokeConsent)
		mux.HandleFunc("POST /admin/webauthn/delete", s.handleAdminDeleteWebAuthn)
		mux.HandleFunc("POST /admin/mfa/reset", s.handleAdminResetMFA)
		mux.HandleFunc("POST /admin/mfa/secret/delete", s.handleAdminDeleteMFASecret)
		mux.HandleFunc("POST /admin/refresh/revoke", s.handleAdminRevokeRefresh)
	}
}

// connectorTypes are the types dex's config parser knows. The list is short,
// fixed, and impossible to guess the spelling of, so the form offers it rather
// than asking you to type one.
var connectorTypes = []string{
	"atlassian-crowd", "authproxy", "bitbucket-cloud", "gitea", "github",
	"gitlab", "google", "keystone", "ldap", "linkedin", "microsoft",
	"mockCallback", "mockPassword", "oauth", "oidc", "openshift", "saml",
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
	}
	// Without --grpc-addr the page explains itself rather than 404ing, which is
	// how you find out the feature exists at all.
	if s.api == nil {
		s.web.Render(w, "admin", data)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	fail := func(err error) {
		if data.Error == "" {
			data.Error = err.Error()
		}
	}

	if version, err := s.api.GetVersion(ctx, &api.VersionReq{}); err == nil {
		data.Version = fmt.Sprintf("%s (API %d)", version.Server, version.Api)
	} else {
		fail(err)
	}
	if disco, err := s.api.GetDiscovery(ctx, &api.DiscoveryReq{}); err == nil {
		data.Issuer = disco.Issuer
	}

	switch section {
	case "clients":
		if resp, err := s.api.ListClients(ctx, &api.ListClientReq{}); err == nil {
			for _, c := range resp.Clients {
				data.Clients = append(data.Clients, AdminClient{
					ID:                     c.Id,
					Name:                   c.Name,
					RedirectURIs:           c.RedirectUris,
					TrustedPeers:           c.TrustedPeers,
					Public:                 c.Public,
					LogoURL:                c.LogoUrl,
					AllowedConnectors:      c.AllowedConnectors,
					SSOSharedWith:          c.SsoSharedWith,
					BackchannelLogoutURI:   c.BackchannelLogoutUri,
					PostLogoutRedirectURIs: c.PostLogoutRedirectUris,
					RefreshTokenLifetime:   c.RefreshTokenLifetime,
				})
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
				data.Connectors = append(data.Connectors, AdminConnector{
					ID: c.Id, Type: c.Type, Name: c.Name, GrantTypes: c.GrantTypes,
				})
			}
		} else {
			fail(err)
		}

	case "identities":
		if resp, err := s.api.ListUserIdentities(ctx, &api.ListUserIdentitiesReq{}); err == nil {
			for _, u := range resp.Identities {
				identity := AdminIdentity{
					UserID:        u.UserId,
					ConnectorID:   u.ConnectorId,
					Email:         u.Email,
					EmailVerified: u.EmailVerified,
					Username:      u.Username,
					Groups:        u.Groups,
				}
				for _, d := range u.MfaDevices {
					identity.MFADevices = append(identity.MFADevices, AdminMFADevice{AuthenticatorID: d.AuthenticatorId})
				}
				data.Identities = append(data.Identities, identity)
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

	case "sessions":
		// The two listings are keyed differently, which is a property of the API
		// rather than a choice here: sessions are stored under the ID the
		// connector gave the user, refresh tokens under the encoded sub claim
		// that ends up in tokens.
		if data.UserID != "" {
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
			c := resp.Client
			data.EditClient = &AdminClient{
				ID:                     c.Id,
				Name:                   c.Name,
				RedirectURIs:           c.RedirectUris,
				TrustedPeers:           c.TrustedPeers,
				Public:                 c.Public,
				LogoURL:                c.LogoUrl,
				AllowedConnectors:      c.AllowedConnectors,
				SSOSharedWith:          c.SsoSharedWith,
				BackchannelLogoutURI:   c.BackchannelLogoutUri,
				PostLogoutRedirectURIs: c.PostLogoutRedirectUris,
				RefreshTokenLifetime:   c.RefreshTokenLifetime,
			}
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

// epochText renders one of the API's Unix timestamps, which are zero when the
// field was never set.
func epochText(epoch int64) string {
	if epoch == 0 {
		return ""
	}
	return time.Unix(epoch, 0).UTC().Format("2 Jan 2006, 15:04 UTC")
}

// handleAdminCreateClient registers an OAuth2 client.
func (s *Console) handleAdminCreateClient(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	req := &api.CreateClientReq{
		Client: &api.Client{
			Id:                     r.FormValue("id"),
			Name:                   r.FormValue("name"),
			Secret:                 r.FormValue("secret"),
			LogoUrl:                r.FormValue("logo_url"),
			RedirectUris:           r.Form["redirect_uris"],
			TrustedPeers:           r.Form["trusted_peers"],
			AllowedConnectors:      r.Form["allowed_connectors"],
			SsoSharedWith:          r.Form["sso_shared_with"],
			BackchannelLogoutUri:   r.FormValue("backchannel_logout_uri"),
			PostLogoutRedirectUris: r.Form["post_logout_redirect_uris"],
			RefreshTokenLifetime:   r.FormValue("refresh_token_lifetime"),
			Public:                 r.FormValue("public") != "",
		},
	}

	resp, err := s.api.CreateClient(ctx, req)
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.AlreadyExists:
		s.adminRedirect(w, r, "", fmt.Sprintf("client %q already exists", req.Client.Id))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("created client %q", req.Client.Id), "")
	}
}

// handleAdminDeleteClient removes an OAuth2 client.
func (s *Console) handleAdminDeleteClient(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id := r.FormValue("id")
	resp, err := s.api.DeleteClient(ctx, &api.DeleteClientReq{Id: id})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("client %q not found", id))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted client %q", id), "")
	}
}

// handleAdminCreatePassword adds a user to dex's local password database. The
// API takes a bcrypt hash rather than a password, so the hashing happens here.
func (s *Console) handleAdminCreatePassword(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	password := r.FormValue("password")
	if password == "" {
		s.adminRedirect(w, r, "", "password is required")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	email := r.FormValue("email")
	req := &api.CreatePasswordReq{
		Password: &api.Password{
			Email:    email,
			Username: r.FormValue("username"),
			UserId:   r.FormValue("user_id"),
			Hash:     hash,
		},
	}

	resp, err := s.api.CreatePassword(ctx, req)
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.AlreadyExists:
		s.adminRedirect(w, r, "", fmt.Sprintf("password for %q already exists", email))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("created password for %q", email), "")
	}
}

// handleAdminDeletePassword removes a user from the local password database.
func (s *Console) handleAdminDeletePassword(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	email := r.FormValue("email")
	resp, err := s.api.DeletePassword(ctx, &api.DeletePasswordReq{Email: email})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("password for %q not found", email))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted password for %q", email), "")
	}
}

// handleAdminRevokeRefresh revokes a user's refresh token for one client. This
// is the other half of the session story: it is what makes a sign-in stop
// working before the token expires on its own.
func (s *Console) handleAdminRevokeRefresh(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// The API keys refresh tokens by the sub claim, not by the user id the
	// connector gave — the same encoding the listing above uses.
	userID, clientID := r.FormValue("user_id"), r.FormValue("client_id")
	resp, err := s.api.RevokeRefresh(ctx, &api.RevokeRefreshReq{
		UserId:   idTokenSubject(userID, r.FormValue("connector_id")),
		ClientId: clientID,
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no refresh token for user %q and client %q", userID, clientID))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("revoked refresh token for user %q", userID), "")
	}
}

// adminRedirect returns to the admin page carrying the outcome, so a reload
// does not repeat the action.
func (s *Console) adminRedirect(w http.ResponseWriter, r *http.Request, notice, errMsg string) {
	q := url.Values{}
	if section := r.FormValue("section"); section != "" {
		q.Set("section", section)
	}
	if userID := r.FormValue("list_user_id"); userID != "" {
		q.Set("user_id", userID)
	}
	if connectorID := r.FormValue("list_connector_id"); connectorID != "" {
		q.Set("connector_id", connectorID)
	}
	switch {
	case errMsg != "":
		q.Set("error", errMsg)
	case notice != "":
		q.Set("notice", notice)
	}

	u := "/admin"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// handleAdminUpdateClient changes a client. Empty fields are left alone, since
// the API's update takes only what it should overwrite.
func (s *Console) handleAdminUpdateClient(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id := r.FormValue("id")

	// The form always submits the field, so an emptied box has to reach the API as
	// a present-but-empty value — that is what clears the URI. Sending nothing
	// would leave the old one in place, and the box would fill itself back in on
	// the next load.
	backchannelLogoutURI := r.FormValue("backchannel_logout_uri")
	refreshTokenLifetime := r.FormValue("refresh_token_lifetime")

	resp, err := s.api.UpdateClient(ctx, &api.UpdateClientReq{
		Id:                     id,
		Name:                   r.FormValue("name"),
		LogoUrl:                r.FormValue("logo_url"),
		RedirectUris:           r.Form["redirect_uris"],
		TrustedPeers:           r.Form["trusted_peers"],
		AllowedConnectors:      r.Form["allowed_connectors"],
		SsoSharedWith:          r.Form["sso_shared_with"],
		BackchannelLogoutUri:   &backchannelLogoutURI,
		PostLogoutRedirectUris: r.Form["post_logout_redirect_uris"],
		RefreshTokenLifetime:   &refreshTokenLifetime,
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("client %q not found", id))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("updated client %q", id), "")
	}
}

// handleAdminUpdatePassword changes a user's password or username.
func (s *Console) handleAdminUpdatePassword(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	req := &api.UpdatePasswordReq{
		Email:       r.FormValue("email"),
		NewUsername: r.FormValue("username"),
	}
	if password := r.FormValue("password"); password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			s.adminRedirect(w, r, "", err.Error())
			return
		}
		req.NewHash = hash
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	resp, err := s.api.UpdatePassword(ctx, req)
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("password for %q not found", req.Email))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("updated password for %q", req.Email), "")
	}
}

// handleAdminVerifyPassword checks a password without issuing anything, which
// is how a service that owns its own login screen would use dex's user store.
func (s *Console) handleAdminVerifyPassword(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	email := r.FormValue("email")
	resp, err := s.api.VerifyPassword(ctx, &api.VerifyPasswordReq{
		Email:    email,
		Password: r.FormValue("password"),
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no password for %q", email))
	case !resp.Verified:
		s.adminRedirect(w, r, "", fmt.Sprintf("password for %q does not match", email))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("password for %q verified", email), "")
	}
}

// handleAdminCreateConnector adds a connector at runtime.
func (s *Console) handleAdminCreateConnector(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id := r.FormValue("id")
	resp, err := s.api.CreateConnector(ctx, &api.CreateConnectorReq{
		Connector: &api.Connector{
			Id:         id,
			Type:       r.FormValue("type"),
			Name:       r.FormValue("name"),
			Config:     []byte(r.FormValue("config")),
			GrantTypes: r.Form["grant_types"],
		},
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.AlreadyExists:
		s.adminRedirect(w, r, "", fmt.Sprintf("connector %q already exists", id))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("created connector %q", id), "")
	}
}

// handleAdminDeleteConnector removes a connector.
func (s *Console) handleAdminDeleteConnector(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	id := r.FormValue("id")
	resp, err := s.api.DeleteConnector(ctx, &api.DeleteConnectorReq{Id: id})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("connector %q not found", id))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted connector %q", id), "")
	}
}

// handleAdminDeleteIdentity forgets what dex recorded about a user from one
// connector. The next sign-in records it again.
func (s *Console) handleAdminDeleteIdentity(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	userID := r.FormValue("user_id")
	resp, err := s.api.DeleteUserIdentity(ctx, &api.DeleteUserIdentityReq{
		UserId:      userID,
		ConnectorId: r.FormValue("connector_id"),
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no identity for user %q", userID))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted identity for user %q", userID), "")
	}
}

// handleAdminDeleteSession ends one of dex's sessions.
func (s *Console) handleAdminDeleteSession(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// One session is one signed-in browser, so this ends that device and no other.
	sessionID := r.FormValue("session_id")
	resp, err := s.api.DeleteAuthSession(ctx, &api.DeleteAuthSessionReq{Id: sessionID})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no session %q", sessionID))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted session %q", sessionID), "")
	}
}

// handleAdminTerminateSessions ends every session a user has.
func (s *Console) handleAdminTerminateSessions(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	userID := r.FormValue("user_id")
	resp, err := s.api.TerminateSessionsByUser(ctx, &api.TerminateSessionsByUserReq{UserId: userID})
	if err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}
	s.adminRedirect(w, r, fmt.Sprintf("terminated %d session(s) for user %q", resp.SessionsTerminated, userID), "")
}

// handleAdminResetMFA clears a user's second factors so they enrol again.
func (s *Console) handleAdminResetMFA(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	userID := r.FormValue("user_id")
	resp, err := s.api.ResetMFA(ctx, &api.ResetMFAReq{
		UserId:      userID,
		ConnectorId: r.FormValue("connector_id"),
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no MFA enrolment for user %q", userID))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("reset MFA for user %q", userID), "")
	}
}

// handleAdminDeleteMFASecret removes one authenticator's secret, leaving the
// user's other factors alone.
func (s *Console) handleAdminDeleteMFASecret(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	userID, authenticator := r.FormValue("user_id"), r.FormValue("authenticator_id")
	resp, err := s.api.DeleteMFASecret(ctx, &api.DeleteMFASecretReq{
		UserId:          userID,
		ConnectorId:     r.FormValue("connector_id"),
		AuthenticatorId: authenticator,
	})
	switch {
	case err != nil:
		s.adminRedirect(w, r, "", err.Error())
	case resp.NotFound:
		s.adminRedirect(w, r, "", fmt.Sprintf("no %q secret for user %q", authenticator, userID))
	default:
		s.adminRedirect(w, r, fmt.Sprintf("deleted %q secret for user %q", authenticator, userID), "")
	}
}

// handleAdminTerminateByConnector ends every session that came through one
// connector — what you reach for when a connector is compromised or retired.
func (s *Console) handleAdminTerminateByConnector(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	connectorID := r.FormValue("connector_id")
	resp, err := s.api.TerminateSessionsByConnector(ctx, &api.TerminateSessionsByConnectorReq{ConnectorId: connectorID})
	if err != nil {
		s.adminRedirect(w, r, "", err.Error())
		return
	}
	s.detailRedirect(w, r, fmt.Sprintf("terminated %d session(s) from connector %q", resp.SessionsTerminated, connectorID), "")
}
