package grants

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/router"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// Request is the parsed token-endpoint request. Every field the grants read is
// parsed once, here, so a grant never reaches into the raw form.
type Request struct {
	ClientID     string
	ClientSecret string
	Scopes       []string
	Nonce        string
	ConnectorID  string

	// authorization_code
	Code         string
	RedirectURI  string
	CodeVerifier string

	// refresh_token
	RefreshToken string

	// device_code
	DeviceCode string

	// password
	Username string
	Password string

	// token exchange (RFC 8693)
	SubjectToken         string
	SubjectTokenType     string
	RequestedTokenType   string
	Audience             []string
	Resource             []string
	AuthorizationDetails []string
	ActorToken           string
	ActorTokenType       string

	// refresh holds the refresh token the refresh grant looks up while resolving
	// the connector, so it is fetched and decoded once and reused in Authorize.
	refresh   *storage.RefreshToken
	refreshID *internal.RefreshToken

	// idJAGSubjectToken and idJAGSubjectErr hold the outcome of verifying the
	// subject token of an ID-JAG request, so it is verified only once.
	idJAGSubjectToken *oidc.IDToken
	idJAGSubjectErr   error
}

// parseRequest reads the whole token request form once. Client credentials come
// from the Authorization header when present, otherwise from the form.
func parseRequest(r *http.Request) (*Request, *oauth2.Error) {
	if err := r.ParseForm(); err != nil {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Status: http.StatusBadRequest}
	}

	req := &Request{
		Scopes:               strings.Fields(r.PostFormValue("scope")),
		Nonce:                r.PostFormValue("nonce"),
		ConnectorID:          r.PostFormValue("connector_id"),
		DeviceCode:           r.PostFormValue("device_code"),
		Code:                 r.PostFormValue("code"),
		RedirectURI:          r.PostFormValue("redirect_uri"),
		CodeVerifier:         r.PostFormValue("code_verifier"),
		RefreshToken:         r.PostFormValue("refresh_token"),
		Username:             r.PostFormValue("username"),
		Password:             r.PostFormValue("password"),
		SubjectToken:         r.PostFormValue("subject_token"),
		SubjectTokenType:     r.PostFormValue("subject_token_type"),
		RequestedTokenType:   r.PostFormValue("requested_token_type"),
		Audience:             r.PostForm["audience"],
		Resource:             r.PostForm["resource"],
		AuthorizationDetails: r.PostForm["authorization_details"],
		ActorToken:           r.PostFormValue("actor_token"),
		ActorTokenType:       r.PostFormValue("actor_token_type"),
	}

	var oerr *oauth2.Error
	if req.ClientID, req.ClientSecret, oerr = ClientCredentials(r, r.PostForm); oerr != nil {
		return nil, oerr
	}

	return req, nil
}

// Responder writes the token endpoint's HTTP response body. tokens.Response is
// the usual one; a grant that returns an already-serialized body (device_code
// relays the token stored by the browser callback) returns its own.
type Responder interface {
	Write(w http.ResponseWriter) error
}

// Grant serves one OAuth2 grant type at the token endpoint. It is a set of hooks
// the Handler calls in order — the shared phases (client auth, scope validation,
// connector resolution, response writing) live on the Handler, so a grant only
// fills in the parts unique to it and cannot forget a shared step.
type Grant interface {
	// GrantType is the grant_type value this grant serves.
	GrantType() string
	// RequiresClientAuth reports whether the endpoint must authenticate the
	// client before the request is processed.
	RequiresClientAuth() bool
	// ScopePolicy reports how the endpoint validates the requested scopes for
	// this grant.
	ScopePolicy() ScopePolicy
	// ConnectorID is the connector this grant authenticates against; the endpoint
	// resolves it and enforces the connector-authorization invariant (client
	// allows it, connector allows the grant type) before Authorize. The grant may
	// read it from the request or look it up in storage; returning an error
	// rejects the request. Returning "" skips the step — for a grant that uses no
	// connector (client_credentials, device_code), or one already authorized
	// elsewhere (authorization_code was gated at /auth and resolves its connector
	// inside Authorize only to decide on a refresh token).
	ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error)
	// Authorize proves the identity against conn (the zero Connector when
	// ConnectorID is "") and produces the response to write. Standard grants build
	// it with the shared issueTokens helper; a grant with a non-standard response
	// builds its own. Returning an *oauth2.Error makes the endpoint write it.
	Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error)
}

// ScopePolicy configures the shared scope-validation phase for a grant. It is
// the single place scope rules are enforced, so no grant re-implements the
// cross-client trust check or scope filtering.
type ScopePolicy struct {
	// Standard is the set of standard (non cross-client) scopes the grant
	// accepts. When nil, scopes are passed through unvalidated (token exchange).
	Standard map[string]bool
	// RequireOpenID rejects the request when the openid scope is absent.
	RequireOpenID bool
	// Rejected maps an explicitly refused scope to its rejection message.
	Rejected map[string]string
	// ErrorType is the OAuth2 error code returned for scope violations.
	ErrorType string
}

// Handler is the /token endpoint. It owns the phases shared by every grant —
// dispatch by grant_type, client authentication, scope validation, connector
// resolution and writing the response or error — while each grant carries only
// its own narrow dependencies. It mounts its own routes (router.Handler).
type Handler struct {
	Issuer              *tokens.Issuer
	Storage             storage.Storage
	Connectors          *connectors.Cache
	Now                 func() time.Time
	Logger              *slog.Logger
	PasswordConnector   string
	ExpiryPolicy        *tokens.ExpiryPolicy
	Sessions            *session.Manager
	SessionsEnabled     bool
	SupportedGrantTypes []string
	IDJAG               *IDJAGConfig
	IDJAGMetrics        *IDJAGMetrics
	// Delegation enables RFC 8693 delegation on the token-exchange grant for
	// the listed clients.
	Delegation []DelegationPolicy

	grants map[string]Grant
}

func (h *Handler) register(supported []string, gs ...Grant) {
	for _, g := range gs {
		if slices.Contains(supported, g.GrantType()) {
			h.grants[g.GrantType()] = g
		}
	}
}

// Mount wires the endpoint's grants and registers the token route. Only grants
// whose type is in SupportedGrantTypes are registered, so a grant type disabled
// by config is simply not served.
func (h *Handler) Mount(m router.Mux) {
	h.grants = map[string]Grant{}
	h.register(h.SupportedGrantTypes,
		&clientCredentials{issuer: h.Issuer, logger: h.Logger},
		&password{issuer: h.Issuer, logger: h.Logger, connectorID: h.PasswordConnector, storage: h.Storage, sessionsEnabled: h.SessionsEnabled, now: h.Now},
		&tokenExchange{issuer: h.Issuer, logger: h.Logger, idJAG: newIDJAG(h.IDJAG, h.Issuer, h.Sessions, h.IDJAGMetrics, h.Logger), storage: h.Storage, sessionsEnabled: h.SessionsEnabled, now: h.Now, delegation: newDelegationPolicies(h.Delegation), resolveConnector: h.resolveConnector},
		&authorizationCode{issuer: h.Issuer, storage: h.Storage, connectors: h.Connectors, now: h.Now, logger: h.Logger},
		&refresh{storage: h.Storage, issuer: h.Issuer, expiry: h.ExpiryPolicy, sessions: h.Sessions, sessionsEnabled: h.SessionsEnabled, now: h.Now, logger: h.Logger},
		&deviceCode{storage: h.Storage, now: h.Now, logger: h.Logger},
	)
	m.HandleCORS("/token", h.handleToken, http.MethodPost)
}

// handleToken serves /token: it validates the request shape and dispatches to the
// grant for its grant_type.
func (h *Handler) handleToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Content-Type", "application/json")
	if err := r.ParseForm(); err != nil {
		h.Logger.ErrorContext(ctx, "could not parse request body", "err", err)
		h.writeError(w, r, &oauth2.Error{Type: oauth2.InvalidRequest, Status: http.StatusBadRequest})
		return
	}

	grantType := r.PostFormValue("grant_type")
	if !h.dispatch(w, r, grantType) {
		h.Logger.ErrorContext(ctx, "unsupported grant type", "grant_type", grantType)
		h.writeError(w, r, &oauth2.Error{Type: oauth2.UnsupportedGrantType, Status: http.StatusBadRequest})
	}
}

// dispatch runs the token-endpoint pipeline for the grant registered for
// grantType. It reports whether a grant handled the request, so the caller can
// fall back (e.g. the implicit grant, which is not a token-endpoint grant).
func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request, grantType string) bool {
	grant, ok := h.grants[grantType]
	if !ok {
		return false
	}

	ctx := r.Context()
	req, oerr := parseRequest(r)
	if oerr != nil {
		h.writeError(w, r, oerr)
		return true
	}

	// 1. Authenticate the client.
	client := storage.Client{}
	if grant.RequiresClientAuth() {
		client, ok = h.authenticateClient(w, r, req)
		if !ok {
			return true
		}
		if !client.AllowsGrantType(grantType) {
			h.writeError(w, r, &oauth2.Error{Type: oauth2.UnauthorizedClient, Description: "Grant type is not allowed for this client.", Status: http.StatusBadRequest})
			return true
		}
	}

	// 2. Validate the requested scopes.
	if oerr := h.validateScopes(ctx, client, req, grant.ScopePolicy()); oerr != nil {
		h.writeError(w, r, oerr)
		return true
	}

	// 3. Resolve the grant's connector and enforce the connector-authorization
	// invariant. A grant that uses no connector resolves to the zero Connector.
	connID, oerr := grant.ConnectorID(ctx, req, client)
	if oerr != nil {
		h.writeError(w, r, oerr)
		return true
	}
	conn, oerr := h.resolveConnector(ctx, connID, client, grant.GrantType())
	if oerr != nil {
		h.writeError(w, r, oerr)
		return true
	}

	// 4. Let the grant prove the identity and produce the response.
	resp, err := grant.Authorize(ctx, req, client, conn)
	if err != nil {
		h.writeError(w, r, err)
		return true
	}

	// 5. Write the response.
	if err := resp.Write(w); err != nil {
		h.Logger.ErrorContext(ctx, "failed to write token response", "err", err)
	}
	return true
}

// validateScopes validates the requested scopes per the grant's policy: it
// rejects refused scopes, filters unknown ones, enforces openid when required,
// and verifies cross-client trust — the security-sensitive check that must run
// for every grant. A nil policy set passes scopes through unvalidated.
func (h *Handler) validateScopes(ctx context.Context, client storage.Client, req *Request, p ScopePolicy) *oauth2.Error {
	if p.Standard == nil {
		return nil
	}

	var unrecognized, invalid []string
	for _, scope := range req.Scopes {
		if msg, refused := p.Rejected[scope]; refused {
			return &oauth2.Error{Type: p.ErrorType, Description: msg, Status: http.StatusBadRequest}
		}
		if p.Standard[scope] {
			continue
		}

		peerID, ok := tokens.ParseCrossClientScope(scope)
		if !ok {
			unrecognized = append(unrecognized, scope)
			continue
		}
		trusted, err := tokens.CrossClientTrusted(ctx, h.Storage, client.ID, peerID)
		if err != nil {
			h.Logger.ErrorContext(ctx, "error validating cross client trust", "client_id", client.ID, "peer_id", peerID, "err", err)
			return &oauth2.Error{Type: oauth2.InvalidClient, Description: "Error validating cross client trust.", Status: http.StatusBadRequest}
		}
		if !trusted {
			invalid = append(invalid, scope)
		}
	}

	if p.RequireOpenID && !tokens.HasOpenID(req.Scopes) {
		return &oauth2.Error{Type: p.ErrorType, Description: `Missing required scope(s) ["openid"].`, Status: http.StatusBadRequest}
	}
	if len(unrecognized) > 0 {
		return oauth2.Errorf(p.ErrorType, http.StatusBadRequest, "Unrecognized scope(s) %q", unrecognized)
	}
	if len(invalid) > 0 {
		return oauth2.Errorf(p.ErrorType, http.StatusBadRequest, "Client can't request scope(s) %q", invalid)
	}
	return nil
}

// resolveConnector enforces the connector-authorization invariant and returns the
// opened connector: the client must allow the connector, and the connector must
// permit the grant type. connID == "" (a grant that uses no connector) resolves
// to the zero Connector. Running here, before Authorize, means no grant can
// forget the check.
func (h *Handler) resolveConnector(ctx context.Context, connID string, client storage.Client, grantType string) (connectors.Connector, *oauth2.Error) {
	if connID == "" {
		return connectors.Connector{}, nil
	}

	if !connectors.ConnectorAllowed(client.AllowedConnectors, connID) {
		h.Logger.WarnContext(ctx, "connector not allowed for client", "client_id", client.ID, "connector_id", connID)
		return connectors.Connector{}, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "Connector not allowed for this client.", Status: http.StatusBadRequest}
	}
	conn, err := h.Connectors.Get(ctx, connID)
	if err != nil {
		h.Logger.ErrorContext(ctx, "failed to get connector", "connector_id", connID, "err", err)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return connectors.Connector{}, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested connector does not exist.", Status: http.StatusBadRequest}
		case errors.Is(err, connectors.ErrConnectorUnavailable):
			// The connector exists but cannot be opened right now, for example
			// because its provider is down. The client may retry later, and a
			// refresh token stays valid.
			return connectors.Connector{}, &oauth2.Error{
				Type:        oauth2.ServerError,
				Description: "The connector is temporarily unavailable.",
				Status:      http.StatusServiceUnavailable,
				RetryAfter:  30 * time.Second,
			}
		default:
			return connectors.Connector{}, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
		}
	}
	if !oauth2.GrantTypeAllowed(conn.GrantTypes, grantType) {
		h.Logger.ErrorContext(ctx, "connector does not allow grant", "connector_id", connID, "grant_type", grantType)
		return connectors.Connector{}, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested connector does not support this grant type.", Status: http.StatusBadRequest}
	}
	return conn, nil
}

// authenticateClient resolves the client from the parsed credentials. On failure
// it writes the error response and returns ok=false.
func (h *Handler) authenticateClient(w http.ResponseWriter, r *http.Request, req *Request) (storage.Client, bool) {
	client, oerr := AuthenticateClient(r.Context(), h.Storage, h.Logger, req.ClientID, req.ClientSecret)
	if oerr != nil {
		h.writeError(w, r, oerr)
		return storage.Client{}, false
	}
	return client, true
}

// writeError writes err as an OAuth2 error response. An *oauth2.Error carries its
// own type/description/status; anything else is reported as a server error.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var oerr *oauth2.Error
	if !errors.As(err, &oerr) || oerr == nil {
		h.Logger.ErrorContext(r.Context(), "token request failed", "err", err)
		oerr = &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	SetClientChallenge(w, r, oerr)
	if oerr.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(oerr.RetryAfter.Seconds())))
	}
	oauth2.WriteErrorResponse(h.Logger, w, oerr.Type, oerr.Description, oerr.Status)
}

// issueTokens mints the standard token response — the single mint every standard grant
// shares — logging and mapping a signing failure to a server error. code is the
// authorization code bound into the ID token's c_hash, empty when there is none.
func issueTokens(ctx context.Context, logger *slog.Logger, issuer *tokens.Issuer, auth tokens.Authorization, code string, withRefresh bool) (tokens.Response, error) {
	resp, err := issuer.IssueResponse(ctx, auth, code, withRefresh)
	if err != nil {
		logger.ErrorContext(ctx, "failed to issue tokens", "err", err)
		return tokens.Response{}, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	return resp, nil
}

// shouldIssueRefreshToken reports whether a refresh token should be issued: the
// connector supports refresh, the connector and the client both permit the
// refresh_token grant, and offline_access was requested. A refresh token is never
// mandatory (RFC 6749 §1.5).
func shouldIssueRefreshToken(conn connectors.Connector, client storage.Client, scopes []string) bool {
	if _, ok := conn.Connector.(connector.RefreshConnector); !ok {
		return false
	}
	if !oauth2.GrantTypeAllowed(conn.GrantTypes, oauth2.GrantTypeRefreshToken) {
		return false
	}
	if !client.AllowsGrantType(oauth2.GrantTypeRefreshToken) {
		return false
	}
	return slices.Contains(scopes, oauth2.ScopeOfflineAccess)
}
