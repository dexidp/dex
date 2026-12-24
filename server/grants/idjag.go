package grants

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// IDJAGConfig enables issuing Identity Assertion JWT Authorization Grants
// through token exchange (draft-ietf-oauth-identity-assertion-authz-grant).
type IDJAGConfig struct {
	// ValidFor is the lifetime of an issued ID-JAG.
	ValidFor time.Duration
	// Policies maps a client ID to the audiences and scopes it may request. A
	// client without a policy cannot obtain an ID-JAG.
	Policies map[string]IDJAGPolicy
}

// IDJAGPolicy lists the Resource Authorization Servers (audiences) a client may
// request an ID-JAG for, and the scopes it may request at them.
type IDJAGPolicy struct {
	AllowedAudiences []string
	AllowedScopes    []string
	// AudienceClientIDs maps an audience to the client's ID at that Resource
	// Authorization Server. Without an entry, client_id is the dex client ID.
	AudienceClientIDs map[string]string
}

// IDJAGMetrics counts ID-JAG requests. A nil *IDJAGMetrics records nothing.
type IDJAGMetrics struct {
	requests         *prometheus.CounterVec
	policyRejections *prometheus.CounterVec
	scopeReductions  prometheus.Counter
}

// NewIDJAGMetrics creates the ID-JAG counters and registers them with reg.
func NewIDJAGMetrics(reg prometheus.Registerer) *IDJAGMetrics {
	m := &IDJAGMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dex_id_jag_requests_total",
			Help: "Total number of ID-JAG token exchange requests.",
		}, []string{"result"}),
		policyRejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dex_id_jag_policy_rejections_total",
			Help: "Total number of ID-JAG policy rejections by reason.",
		}, []string{"reason"}),
		scopeReductions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dex_id_jag_scope_modifications_total",
			Help: "Total number of ID-JAG requests where policy reduced the requested scopes.",
		}),
	}
	reg.MustRegister(m.requests, m.policyRejections, m.scopeReductions)
	return m
}

// ID-JAG policy denial reasons, used in logs and the policy rejection metric.
const (
	idJAGUnknownAudience    = "unknown_audience"
	idJAGClientHasNoPolicy  = "client_has_no_policy"
	idJAGAudienceNotAllowed = "audience_not_allowed"
	idJAGNoScopeAllowed     = "no_scope_allowed"
)

// idJAG issues ID-JAGs for token-exchange requests with requested_token_type
// urn:ietf:params:oauth:token-type:id-jag.
type idJAG struct {
	config   IDJAGConfig
	issuer   *tokens.Issuer
	sessions *session.Manager
	metrics  *IDJAGMetrics
	logger   *slog.Logger
}

func newIDJAG(config *IDJAGConfig, issuer *tokens.Issuer, sessions *session.Manager, metrics *IDJAGMetrics, logger *slog.Logger) *idJAG {
	if config == nil {
		return nil
	}
	g := &idJAG{config: *config, issuer: issuer, sessions: sessions, metrics: metrics, logger: logger}
	if g.config.ValidFor == 0 {
		g.config.ValidFor = 5 * time.Minute
	}
	return g
}

// authorizeIDJAG verifies the subject token, an ID token this server issued to the
// client, applies the client's policy and issues the ID-JAG.
func (exchange *tokenExchange) authorizeIDJAG(ctx context.Context, req *Request, client storage.Client) (Responder, error) {
	g := exchange.idJAG
	logAttrs := []any{
		"client_id", client.ID, "connector_id", req.ConnectorID,
		"audience", req.Audience, "resource", req.Resource, "requested_scope", req.Scopes,
	}
	reject := func(reason string, oerr *oauth2.Error, attrs ...any) error {
		g.logger.InfoContext(ctx, "ID-JAG token exchange rejected", append(append(logAttrs, "reason", reason), attrs...)...)
		g.metrics.reject()
		return oerr
	}
	deny := func(reason string, oerr *oauth2.Error) error {
		g.logger.InfoContext(ctx, "ID-JAG token exchange denied by policy", append(logAttrs, "reason", reason)...)
		g.metrics.deny(reason)
		return oerr
	}

	// A public client, or one without a secret, has not authenticated, which
	// the draft requires.
	if client.Public || client.Secret == "" {
		return nil, reject("public_client", &oauth2.Error{Type: oauth2.InvalidClient, Description: "Client authentication is required.", Status: http.StatusUnauthorized})
	}
	if len(req.Audience) != 1 || req.Audience[0] == "" {
		return nil, reject("invalid_audience", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Exactly one audience is required.", Status: http.StatusBadRequest})
	}
	if len(req.Resource) > 1 {
		return nil, reject("invalid_resource", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "At most one resource is supported.", Status: http.StatusBadRequest})
	}
	if len(req.Resource) == 1 && !validResource(req.Resource[0]) {
		return nil, reject("invalid_resource", &oauth2.Error{Type: oauth2.InvalidTarget, Description: "resource must be an absolute URI without a fragment.", Status: http.StatusBadRequest})
	}
	if req.SubjectTokenType != oauth2.TokenTypeID {
		return nil, reject("invalid_subject_token_type", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Invalid subject_token_type.", Status: http.StatusBadRequest})
	}
	if len(req.AuthorizationDetails) > 0 {
		return nil, reject("unsupported_authorization_details", &oauth2.Error{Type: oauth2.InvalidAuthorizationDetails, Description: "authorization_details is not supported.", Status: http.StatusBadRequest})
	}

	subject, reason, oerr := exchange.idJAGSubject(ctx, req, client)
	if oerr != nil {
		return nil, reject(reason, oerr)
	}
	logAttrs = append(logAttrs, "sub", claimString(subject.claims, "sub"))

	actor, expiresAt, err := exchange.authorizeActor(ctx, req, client, subject.claims)
	if err != nil {
		return nil, err
	}
	audience := req.Audience[0]
	scopes, reason := g.config.evaluate(client.ID, audience, req.Scopes)
	switch reason {
	case "":
	case idJAGUnknownAudience:
		return nil, deny(reason, &oauth2.Error{Type: oauth2.InvalidTarget, Status: http.StatusBadRequest})
	case idJAGNoScopeAllowed:
		return nil, deny(reason, &oauth2.Error{Type: oauth2.InvalidScope, Status: http.StatusBadRequest})
	default:
		return nil, deny(reason, &oauth2.Error{Type: oauth2.AccessDenied, Status: http.StatusBadRequest})
	}

	if actor != nil {
		scopes = delegatedScopes(scopes, subject.claims["scope"], subject.claims["act"] != nil)
		if len(req.Scopes) > 0 && len(scopes) == 0 {
			return nil, invalidScope("subject token does not carry the requested scopes")
		}
	}
	clientID := client.ID
	if id, ok := g.config.Policies[client.ID].AudienceClientIDs[audience]; ok {
		clientID = id
	}
	claims := tokens.IDJAGClaims{
		Act:      actor,
		Subject:  claimString(subject.claims, "sub"),
		Audience: audience,
		ClientID: clientID,
		Scope:    strings.Join(scopes, " "),
		AuthTime: claimInt64(subject.claims, "auth_time"),
	}
	if len(req.Resource) == 1 {
		claims.Resource = req.Resource[0]
	}
	// The Resource AS may use email to resolve or provision the user, so only a
	// verified one is passed on.
	if verified, _ := subject.claims["email_verified"].(bool); verified {
		claims.Email = claimString(subject.claims, "email")
	}

	if actor != nil && !expiresAt.IsZero() {
		claims.Expiry = expiresAt.Unix()
	}
	token, claims, err := g.issuer.SignIDJAG(ctx, claims, g.config.ValidFor)
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to sign ID-JAG", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	scopesReduced := claims.Scope != strings.Join(req.Scopes, " ")
	g.logger.InfoContext(ctx, "ID-JAG issued", append(logAttrs, "granted_scope", scopes, "jti", claims.JWTID)...)
	g.metrics.issue(scopesReduced)

	resp := tokens.Response{
		AccessToken:     token,
		IssuedTokenType: oauth2.TokenTypeIDJAG,
		TokenType:       "N_A",
		ExpiresIn:       int(claims.Expiry - claims.IssuedAt),
	}
	if scopesReduced {
		resp.Scope = claims.Scope
	}
	return resp, nil
}

// evaluate returns the scopes the client may obtain for audience, or the reason
// the request is denied. An audience that no policy lists is unknown to dex,
// which the draft reports differently from a known one the client may not use.
func (c IDJAGConfig) evaluate(clientID, audience string, scopes []string) ([]string, string) {
	known := false
	for _, p := range c.Policies {
		if slices.Contains(p.AllowedAudiences, audience) {
			known = true
			break
		}
	}
	if !known {
		return nil, idJAGUnknownAudience
	}

	policy, ok := c.Policies[clientID]
	if !ok {
		return nil, idJAGClientHasNoPolicy
	}
	if !slices.Contains(policy.AllowedAudiences, audience) {
		return nil, idJAGAudienceNotAllowed
	}

	var granted []string
	for _, scope := range scopes {
		if slices.Contains(policy.AllowedScopes, scope) && !slices.Contains(granted, scope) {
			granted = append(granted, scope)
		}
	}
	if len(scopes) > 0 && len(granted) == 0 {
		return nil, idJAGNoScopeAllowed
	}
	return granted, ""
}

// validResource reports whether resource is an absolute URI without a fragment
// (RFC 8707 §2).
func validResource(resource string) bool {
	u, err := url.Parse(resource)
	return err == nil && u.IsAbs() && u.Fragment == "" && !strings.Contains(resource, "#")
}

func (m *IDJAGMetrics) reject() {
	if m == nil {
		return
	}
	m.requests.WithLabelValues("rejected").Inc()
}

func (m *IDJAGMetrics) deny(reason string) {
	if m == nil {
		return
	}
	m.requests.WithLabelValues("denied").Inc()
	m.policyRejections.WithLabelValues(reason).Inc()
}

func (m *IDJAGMetrics) issue(scopesReduced bool) {
	if m == nil {
		return
	}
	m.requests.WithLabelValues("issued").Inc()
	if scopesReduced {
		m.scopeReductions.Inc()
	}
}

// idJAGSubject verifies the subject token of an ID-JAG request. It must be an
// identity assertion Dex issued, an ID token, whose aud names the requesting
// client (draft-ietf-oauth-identity-assertion-authz-grant Section 4.3.3).
//
// Without an actor_token the token must also have been issued to the client
// (azp), so a client cannot obtain an ID-JAG from another client's token without
// being recorded. With an actor_token the client acts for the subject: the
// subject is verified as a delegating client's Dex-issued subject, and the
// connector comes from its sub. A connector_id, when sent, must name that
// connector, and it may not be one of the client's actor connectors.
//
// On a refusal it returns the log reason and the error to answer with.
func (exchange *tokenExchange) idJAGSubject(ctx context.Context, req *Request, client storage.Client) (*subject, string, *oauth2.Error) {
	if req.ActorToken == "" {
		return exchange.idJAGOwnSubject(ctx, req, client)
	}
	verified, err := exchange.selfSubject(ctx, req, client, exchange.issuer.VerifyIdentityAssertion)
	if err != nil {
		var oerr *oauth2.Error
		if errors.As(err, &oerr) {
			return nil, "invalid_subject_token", oerr
		}
		return nil, "invalid_subject_token", &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	if req.ConnectorID != "" && req.ConnectorID != verified.connectorID {
		return nil, "connector_mismatch", invalidRequest("subject_token was not issued through the requested connector.")
	}
	return verified, "", nil
}

// idJAGOwnSubject verifies an ID token Dex issued to the requesting client
// through the requested connector, with the client's session check.
func (exchange *tokenExchange) idJAGOwnSubject(ctx context.Context, req *Request, client storage.Client) (*subject, string, *oauth2.Error) {
	g := exchange.idJAG
	if req.ConnectorID == "" {
		return nil, "missing_connector_id", invalidRequest("Missing connector_id.")
	}
	idToken, err := g.issuer.VerifyIDToken(ctx, req.SubjectToken, client.ID)
	if err != nil {
		g.logger.InfoContext(ctx, "failed to verify ID-JAG subject token", "err", err)
		return nil, "invalid_subject_token", invalidRequest("Invalid subject_token.")
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, "invalid_subject_token", &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	var encoded internal.IDTokenSubject
	if err := internal.Unmarshal(idToken.Subject, &encoded); err != nil || encoded.ConnId != req.ConnectorID {
		return nil, "connector_mismatch", invalidRequest("subject_token was not issued through the requested connector.")
	}
	sessionID := claimString(claims, "sid")
	// Same rule as introspection: ending the session revokes the tokens of a
	// client bound to it.
	if sessionID != "" && client.RefreshBoundToSession() && !g.sessions.Alive(ctx, sessionID) {
		return nil, "session_ended", invalidRequest("Invalid subject_token.")
	}
	if exchange.delegation.isActorConnector(client.ID, req.ConnectorID) {
		return nil, "actor_connector", invalidRequest("connector only verifies actor tokens")
	}
	return &subject{connectorID: encoded.ConnId, sessionID: sessionID, claims: claims}, "", nil
}

// claimInt64 returns a numeric claim, or 0 when absent or not a number.
func claimInt64(claims map[string]any, name string) int64 {
	n, _ := claims[name].(float64)
	return int64(n)
}
