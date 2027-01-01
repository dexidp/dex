package grants

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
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

// IDJAGPolicy maps the Resource Authorization Servers (audiences) a client may
// request an ID-JAG for to what it may request at each of them.
type IDJAGPolicy struct {
	Audiences map[string]IDJAGAudience
}

// IDJAGAudience is what a client may request at one audience.
type IDJAGAudience struct {
	// ClientID is the client's ID at that Resource Authorization Server. Empty
	// means the dex client ID.
	ClientID string
	// Scopes the client may request at the audience.
	Scopes []string
	// Claims of the subject token copied into the ID-JAGs issued for the
	// audience (draft §3.1). Only "groups" is supported.
	Claims []string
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

// subjectConnectorID returns the connector in a verified Dex ID token.
// Invalid subjects resolve to no connector and are rejected by Authorize.
func (g *idJAG) subjectConnectorID(ctx context.Context, req *Request, client storage.Client) string {
	if req.SubjectTokenType != oauth2.TokenTypeID {
		return ""
	}
	idToken, err := g.verifySubjectToken(ctx, req, client)
	if err != nil {
		return ""
	}
	var subject internal.IDTokenSubject
	if err := internal.Unmarshal(idToken.Subject, &subject); err != nil {
		return ""
	}
	return subject.ConnId
}

// verifySubjectToken verifies the subject token once per request. A failure is
// final: a retry could succeed after the connector checks were skipped.
func (g *idJAG) verifySubjectToken(ctx context.Context, req *Request, client storage.Client) (*oidc.IDToken, error) {
	if req.idJAGSubjectToken == nil && req.idJAGSubjectErr == nil {
		req.idJAGSubjectToken, req.idJAGSubjectErr = g.issuer.VerifyIDToken(ctx, req.SubjectToken, client.ID)
	}
	return req.idJAGSubjectToken, req.idJAGSubjectErr
}

// Authorize verifies the subject token, an ID token this server issued to the
// client, applies the client's policy and issues the ID-JAG. checkLock refuses
// a user whose account was locked after the subject token was issued.
func (g *idJAG) Authorize(ctx context.Context, req *Request, client storage.Client, checkLock func(ctx context.Context, userID, connectorID string) *oauth2.Error) (Responder, error) {
	connectorID := req.ConnectorID
	logAttrs := []any{
		"client_id", client.ID,
		"audience", req.Audience, "resource", req.Resource, "requested_scope", req.Scopes,
	}
	reject := func(reason string, oerr *oauth2.Error, attrs ...any) error {
		g.logger.InfoContext(ctx, "ID-JAG token exchange rejected", append(append(logAttrs, "connector_id", connectorID, "reason", reason), attrs...)...)
		g.metrics.reject()
		return oerr
	}
	deny := func(reason string, oerr *oauth2.Error) error {
		g.logger.InfoContext(ctx, "ID-JAG token exchange denied by policy", append(logAttrs, "connector_id", connectorID, "reason", reason)...)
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
	if req.ActorToken != "" {
		return nil, reject("unsupported_actor_token", invalidRequest("actor_token is not supported for an ID-JAG"))
	}
	if req.SubjectTokenType != oauth2.TokenTypeID {
		return nil, reject("invalid_subject_token_type", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Invalid subject_token_type.", Status: http.StatusBadRequest})
	}
	if len(req.AuthorizationDetails) > 0 {
		return nil, reject("unsupported_authorization_details", &oauth2.Error{Type: oauth2.InvalidAuthorizationDetails, Description: "authorization_details is not supported.", Status: http.StatusBadRequest})
	}

	idToken, err := g.verifySubjectToken(ctx, req, client)
	if err != nil {
		return nil, reject("invalid_subject_token", &oauth2.Error{Type: oauth2.InvalidRequest, Description: invalidSubjectTokenDescription, Status: http.StatusBadRequest}, "err", err)
	}
	var subject internal.IDTokenSubject
	if err := internal.Unmarshal(idToken.Subject, &subject); err != nil || subject.ConnId == "" {
		return nil, reject("invalid_subject_token", &oauth2.Error{Type: oauth2.InvalidRequest, Description: invalidSubjectTokenDescription, Status: http.StatusBadRequest})
	}
	if req.ConnectorID != "" && subject.ConnId != req.ConnectorID {
		return nil, reject("connector_mismatch", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "subject_token was not issued through the requested connector.", Status: http.StatusBadRequest})
	}
	connectorID = subject.ConnId
	logAttrs = append(logAttrs, "sub", idToken.Subject)

	var subjectClaims struct {
		Email         string   `json:"email"`
		EmailVerified bool     `json:"email_verified"`
		SessionID     string   `json:"sid"`
		AuthTime      int64    `json:"auth_time"`
		Groups        []string `json:"groups"`

		Act json.RawMessage `json:"act"`
	}
	if err := idToken.Claims(&subjectClaims); err != nil {
		g.logger.ErrorContext(ctx, "failed to decode subject token claims", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	if subjectClaims.Act != nil {
		return nil, reject("delegated_subject", invalidRequest("delegated subject tokens require an actor_token"))
	}
	// Same rule as introspection: ending the session revokes the tokens of a
	// client bound to it.
	if subjectClaims.SessionID != "" && client.RefreshBoundToSession() && !g.sessions.Alive(ctx, subjectClaims.SessionID) {
		return nil, reject("session_ended", &oauth2.Error{Type: oauth2.InvalidRequest, Description: invalidSubjectTokenDescription, Status: http.StatusBadRequest})
	}

	if oerr := checkLock(ctx, subject.UserId, subject.ConnId); oerr != nil {
		if oerr.Type == oauth2.ServerError {
			return nil, oerr
		}
		return nil, reject("account_locked", oerr)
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

	policy := g.config.Policies[client.ID].Audiences[audience]
	clientID := client.ID
	if policy.ClientID != "" {
		clientID = policy.ClientID
	}
	claims := tokens.IDJAGClaims{
		Subject:  idToken.Subject,
		Audience: audience,
		ClientID: clientID,
		Scope:    strings.Join(scopes, " "),
		AuthTime: subjectClaims.AuthTime,
	}
	if len(req.Resource) == 1 {
		claims.Resource = req.Resource[0]
	}
	// The Resource AS may use email to resolve or provision the user, so only a
	// verified one is passed on.
	if subjectClaims.EmailVerified && subjectClaims.Email != "" {
		claims.Email = subjectClaims.Email
		claims.EmailVerified = true
	}
	if slices.Contains(policy.Claims, "groups") {
		claims.Groups = subjectClaims.Groups
	}

	token, claims, err := g.issuer.SignIDJAG(ctx, claims, g.config.ValidFor)
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to sign ID-JAG", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	scopesReduced := claims.Scope != strings.Join(req.Scopes, " ")
	g.logger.InfoContext(ctx, "ID-JAG issued", append(logAttrs, "connector_id", connectorID, "granted_scope", scopes, "jti", claims.JWTID)...)
	g.metrics.issue(scopesReduced)

	resp := tokens.Response{
		AccessToken:     token,
		IssuedTokenType: oauth2.TokenTypeIDJAG,
		TokenType:       "N_A",
		ExpiresIn:       int(g.config.ValidFor.Seconds()),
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
		if _, ok := p.Audiences[audience]; ok {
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
	entry, ok := policy.Audiences[audience]
	if !ok {
		return nil, idJAGAudienceNotAllowed
	}

	var granted []string
	for _, scope := range scopes {
		if slices.Contains(entry.Scopes, scope) && !slices.Contains(granted, scope) {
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
