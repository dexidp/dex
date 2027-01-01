package grants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/server/useridentity"
	"github.com/dexidp/dex/storage"
)

// tokenExchange serves the RFC 8693 token-exchange grant: a subject token
// (ID or access token) verified by a connector is exchanged for a new token.
// Its response carries a single requested token plus issued_token_type, so it
// builds its own response from the issuer primitives instead of the standard
// Issue mint.
//
// A client with a delegation policy may also present an actor token; the
// issued token then carries the actor in its "act" claim (RFC 8693 §4.1),
// nested in front of any actor the subject token already names, and only the
// audiences and scopes the policy allows.
type tokenExchange struct {
	issuer *tokens.Issuer
	logger *slog.Logger
	idJAG  *idJAG // nil when ID-JAG issuance is disabled

	storage         storage.Storage
	sessionsEnabled bool
	now             func() time.Time

	delegation delegationPolicies
	// resolveConnector is the Handler's connector resolution, reused for the
	// actor connector so the client's allowedConnectors and the connector's
	// grantTypes apply to it as they do to the subject connector.
	resolveConnector func(ctx context.Context, connID string, client storage.Client, grantType string) (connectors.Connector, *oauth2.Error)
}

// checkLock refuses a locked account, as the password and refresh grants do.
// Without sessions there is no account lock.
func (g *tokenExchange) checkLock(ctx context.Context, userID, connectorID string) *oauth2.Error {
	if !g.sessionsEnabled {
		return nil
	}
	err := useridentity.CheckLock(ctx, g.storage, g.logger, g.now, userID, connectorID)
	var locked *useridentity.LockedError
	switch {
	case errors.As(err, &locked):
		return &oauth2.Error{Type: oauth2.InvalidGrant, Description: fmt.Sprintf("Account is locked until %s.", locked.Until.Format(time.RFC3339)), Status: http.StatusBadRequest}
	case err != nil:
		return &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	return nil
}

func (g *tokenExchange) GrantType() string {
	return oauth2.GrantTypeTokenExchange
}

func (g *tokenExchange) RequiresClientAuth() bool {
	return true
}

// Scopes are passed through: for token exchange the requested scope maps to the
// issued token's scope and is not validated against a fixed set.
func (g *tokenExchange) ScopePolicy() ScopePolicy {
	return ScopePolicy{}
}

// ConnectorID reads the connector_id parameter (a Dex extension). Without it the
// subject token is one this server issued, which names the connector the user
// logged in through.
func (g *tokenExchange) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	if req.ConnectorID == "" && req.ActorToken == "" && g.idJAG != nil && req.RequestedTokenType == oauth2.TokenTypeIDJAG {
		return g.idJAG.subjectConnectorID(ctx, req, client), nil
	}
	return req.ConnectorID, nil
}

func (g *tokenExchange) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	if (req.ActorToken == "") != (req.ActorTokenType == "") {
		return nil, invalidRequest("actor_token and actor_token_type must be sent together")
	}
	if g.idJAG != nil && req.RequestedTokenType == oauth2.TokenTypeIDJAG {
		return g.authorizeIDJAG(ctx, req, client)
	}

	switch requestedTokenType(req) {
	case oauth2.TokenTypeID, oauth2.TokenTypeAccess:
	default:
		return nil, &oauth2.Error{Type: oauth2.RequestNotSupported, Description: "Invalid requested_token_type.", Status: http.StatusBadRequest}
	}
	switch req.SubjectTokenType {
	case oauth2.TokenTypeID, oauth2.TokenTypeAccess: // ok, continue
	default:
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Invalid subject_token_type.", Status: http.StatusBadRequest}
	}
	if req.SubjectToken == "" {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Missing subject_token", Status: http.StatusBadRequest}
	}
	if g.delegation.isActorConnector(client.ID, req.ConnectorID) {
		return nil, invalidRequest("connector only verifies actor tokens")
	}

	delegating := req.ActorToken != ""
	if delegating {
		policy, enabled := g.delegation.byClient[client.ID]
		if !enabled || client.Public {
			return nil, invalidRequest("delegation is not enabled for this client")
		}
		if len(req.Resource) > 0 {
			return nil, invalidTarget("resource is not supported, use audience")
		}
		for _, aud := range req.Audience {
			if aud == client.ID {
				continue
			}
			if !slices.Contains(policy.AllowedAudiences, aud) {
				return nil, invalidTarget("audience not allowed for delegation")
			}
			trusted, err := tokens.CrossClientTrusted(ctx, g.storage, client.ID, aud)
			if err != nil {
				g.logger.ErrorContext(ctx, "error validating cross client trust", "client_id", client.ID, "peer_id", aud, "err", err)
				return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
			}
			if !trusted {
				return nil, invalidTarget("audience not allowed for delegation")
			}
		}
		for _, scope := range req.Scopes {
			if _, crossClient := tokens.ParseCrossClientScope(scope); crossClient {
				return nil, invalidScope("use the audience parameter for delegation")
			}
			if !standardScopes[scope] && !slices.Contains(policy.AllowedScopes, scope) {
				return nil, invalidScope("scope not allowed for delegation")
			}
		}
	}
	subject, oerr := g.verifySubject(ctx, req, client, conn, delegating)
	if oerr != nil {
		return nil, oerr
	}
	if oerr := g.checkLock(ctx, subject.identity.UserID, subject.connectorID); oerr != nil {
		return nil, oerr
	}
	actor, expiresAt, oerr := g.authorizeActor(ctx, req, client, subject.claims)
	if oerr != nil {
		return nil, oerr
	}
	scopes := req.Scopes
	var audience []string
	var granted string
	if actor != nil {
		scopes = delegatedScopes(scopes, subject.claims["scope"], subject.claims["act"] != nil)
		if len(req.Scopes) > 0 && len(scopes) == 0 {
			return nil, invalidScope("subject token does not carry the requested scopes")
		}
		audience = req.Audience
		granted = strings.Join(scopes, " ")
	}
	response, err := g.respond(ctx, tokens.Authorization{
		Client:      client,
		Claims:      tokens.ClaimsFromIdentity(subject.identity),
		Scopes:      scopes,
		ConnectorID: subject.connectorID,
		SessionID:   subject.sessionID,
		Act:         actor,
		ScopeClaim:  granted,
		Audience:    audience,
		ExpiresAt:   expiresAt,
	}, requestedTokenType(req), granted)
	if err != nil {
		return nil, err
	}
	attrs := append(identityLogAttrs(subject, client), "subject_token_type", req.SubjectTokenType, "requested_token_type", requestedTokenType(req))
	if actor != nil {
		attrs = append(attrs, "actor_iss", actor.Issuer, "actor_sub", actor.Subject)
		if actor.Act != nil {
			attrs = append(attrs, "prior_actor_sub", actor.Act.Subject, "prior_client_id", claimString(subject.claims, "client_id"))
		}
	}
	g.logger.InfoContext(ctx, "token exchange successful", attrs...)
	return response, nil
}

// subject is the verified subject token: the identity to issue for, the
// connector that becomes part of the sub, the browser session it is bound to,
// and the token's own claims when the verifier exposes them (nil for a
// connector without TokenClaimsConnector).
type subject struct {
	identity    connector.Identity
	connectorID string
	sessionID   string
	claims      map[string]any
}

// verifySubject verifies the subject token: with Dex's own keys when no
// connector_id was sent, otherwise through that connector. A token that does
// not verify is refused with invalid_request on every path (RFC 8693 §2.2.2).
//
// A Dex-issued subject needs an actor_token. Without one, a client named in the
// aud of another client's token could turn it into a token issued to itself,
// and use that where only its own tokens are accepted, as in an ID-JAG request.
func (g *tokenExchange) verifySubject(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector, delegating bool) (*subject, *oauth2.Error) {
	if req.ConnectorID == "" {
		if !delegating {
			return nil, invalidRequest("an actor_token is required without a connector_id")
		}
		return g.selfSubject(ctx, req, client, g.issuer.VerifyIssuedToken)
	}
	return g.connectorSubject(ctx, req, client, conn, delegating)
}

// selfSubject verifies a subject token Dex issued itself with verify, which uses
// Dex's own keys and the session check of the client it was issued to. The
// identity is rebuilt from the token so the issued sub is the same; the token's
// aud must name the requesting client, and the connector encoded in its sub must
// be one the requesting client may use for token exchange.
func (g *tokenExchange) selfSubject(ctx context.Context, req *Request, client storage.Client, verify func(context.Context, string) (*tokens.VerifiedToken, error)) (*subject, *oauth2.Error) {
	verified, err := verify(ctx, req.SubjectToken)
	switch {
	case errors.Is(err, tokens.ErrSessionEnded):
		return nil, invalidRequest("subject token session has ended")
	case errors.Is(err, tokens.ErrInvalidToken):
		g.logger.InfoContext(ctx, "failed to verify subject token", "err", err)
		return nil, invalidRequest(invalidSubjectTokenDescription)
	case err != nil:
		g.logger.ErrorContext(ctx, "failed to verify subject token", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	var claims map[string]any
	if err := verified.Token.Claims(&claims); err != nil {
		g.logger.ErrorContext(ctx, "failed to decode subject token claims", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	sessionID := claimString(claims, "sid")
	if !audienceContains(claims["aud"], client.ID) {
		return nil, invalidRequest("subject token audience does not include this client")
	}
	identity, connectorID, err := identityFromClaims(claims)
	if err != nil {
		g.logger.InfoContext(ctx, "failed to decode subject token", "err", err)
		return nil, invalidRequest(invalidSubjectTokenDescription)
	}
	if _, oerr := g.resolveConnector(ctx, connectorID, client, oauth2.GrantTypeTokenExchange); oerr != nil {
		if oerr.Type == oauth2.ServerError {
			return nil, oerr
		}
		return nil, invalidRequest(oerr.Description)
	}
	if g.delegation.isActorConnector(client.ID, connectorID) {
		return nil, invalidRequest("connector only verifies actor tokens")
	}
	if sessionID != "" && verified.Client.RefreshBoundToSession() && !client.RefreshBoundToSession() {
		return nil, invalidRequest("subject token is bound to a session this client does not end with")
	}
	return &subject{identity: identity, connectorID: connectorID, sessionID: sessionID, claims: claims}, nil
}

// connectorSubject verifies a subject token through its connector. Delegation
// requires the token's claims. Impersonation reads them when the connector can
// return them for an id_token, only to refuse a delegated subject and to
// enforce may_act, so it otherwise issues as it did before.
func (g *tokenExchange) connectorSubject(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector, delegating bool) (*subject, *oauth2.Error) {
	teConn, ok := conn.Connector.(connector.TokenIdentityConnector)
	if !ok {
		g.logger.ErrorContext(ctx, "connector doesn't implement token exchange", "connector_id", req.ConnectorID)
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested connector does not exist.", Status: http.StatusBadRequest}
	}
	claimsConn, hasClaims := conn.Connector.(connector.TokenClaimsConnector)
	if delegating {
		if !hasClaims {
			g.logger.ErrorContext(ctx, "connector cannot return verified claims", "connector_id", req.ConnectorID)
			return nil, invalidRequest("subject connector does not support delegation")
		}
		if req.SubjectTokenType != oauth2.TokenTypeID {
			return nil, invalidRequest("token type not supported for delegation")
		}
	}
	identity, err := teConn.TokenIdentity(ctx, req.SubjectTokenType, req.SubjectToken)
	if upstreamUnavailable(err) {
		g.logger.ErrorContext(ctx, "failed to verify subject token: upstream unavailable", "connector_id", req.ConnectorID, "err", err)
		return nil, errUpstreamUnavailable()
	}
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to verify subject token", "err", err)
		return nil, invalidRequest(invalidSubjectTokenDescription)
	}
	s := &subject{identity: identity, connectorID: req.ConnectorID}
	if !hasClaims || req.SubjectTokenType != oauth2.TokenTypeID {
		return s, nil
	}
	claims, err := claimsConn.TokenClaims(ctx, req.SubjectTokenType, req.SubjectToken)
	if upstreamUnavailable(err) {
		g.logger.ErrorContext(ctx, "failed to verify subject token claims: upstream unavailable", "connector_id", req.ConnectorID, "err", err)
		return nil, errUpstreamUnavailable()
	}
	if err != nil {
		g.logger.InfoContext(ctx, "failed to verify subject token claims", "connector_id", req.ConnectorID, "err", err)
		return nil, invalidRequest(invalidSubjectTokenDescription)
	}
	switch {
	case delegating:
		if !audienceContains(claims["aud"], client.ID) {
			return nil, invalidRequest("subject token audience does not include this client")
		}
		if scope, ok := claims["scope"]; ok {
			if _, isString := scope.(string); !isString {
				return nil, invalidRequest(invalidSubjectTokenDescription)
			}
		}
		s.claims = claims
	default:
		s.claims = map[string]any{}
		for _, name := range []string{"act", "may_act"} {
			if v, ok := claims[name]; ok {
				s.claims[name] = v
			}
		}
	}
	return s, nil
}

// verifyActor verifies the actor token with the client's actor connectors, in
// order, and returns the claims of the first that verifies it and that
// connector's ID. The request does not name the connector (RFC 8693 §2.1 has
// no such parameter). A connector the client may not use for token exchange,
// or that cannot return verified claims, is a configuration error: it is
// logged and skipped. When none verifies the token and one of them could not
// reach its provider, the token may still be valid, so the caller may retry.
func (g *tokenExchange) verifyActor(ctx context.Context, req *Request, client storage.Client, policy DelegationPolicy) (map[string]any, string, *oauth2.Error) {
	var unavailable *oauth2.Error
	for _, id := range policy.ActorConnectors {
		conn, oerr := g.resolveConnector(ctx, id, client, oauth2.GrantTypeTokenExchange)
		if oerr != nil {
			g.logger.ErrorContext(ctx, "actor connector unusable for this client", "client_id", client.ID, "actor_connector_id", id, "err", oerr.Description)
			if oerr.Type == oauth2.ServerError {
				unavailable = oerr
			}
			continue
		}
		claimsConn, ok := conn.Connector.(connector.TokenClaimsConnector)
		if !ok {
			g.logger.ErrorContext(ctx, "actor connector cannot return verified claims", "actor_connector_id", id)
			continue
		}
		claims, err := claimsConn.TokenClaims(ctx, req.ActorTokenType, req.ActorToken)
		if upstreamUnavailable(err) {
			g.logger.ErrorContext(ctx, "failed to verify actor token: upstream unavailable", "actor_connector_id", id, "err", err)
			unavailable = errUpstreamUnavailable()
			continue
		}
		if err != nil || claims == nil {
			g.logger.DebugContext(ctx, "actor token not verified by connector", "actor_connector_id", id, "err", err)
			continue
		}
		return claims, id, nil
	}
	if unavailable != nil {
		return nil, "", unavailable
	}
	g.logger.InfoContext(ctx, "failed to verify actor token", "client_id", client.ID)
	return nil, "", invalidRequest("invalid actor_token")
}

func upstreamUnavailable(err error) bool {
	var unavailable *connector.UpstreamUnavailableError
	return errors.As(err, &unavailable)
}

func errUpstreamUnavailable() *oauth2.Error {
	return &oauth2.Error{Type: oauth2.ServerError, Description: "The connector's upstream identity provider is unavailable.", Status: http.StatusServiceUnavailable, RetryAfter: 30 * time.Second}
}

// respond signs the requested token type. RFC 8693 returns a single requested
// token plus issued_token_type, not the standard access+id+refresh set, so it
// signs from the issuer primitives.
// scope, when not empty, is reported as the response's scope parameter (RFC
// 8693 §2.2.1).
func (g *tokenExchange) respond(ctx context.Context, auth tokens.Authorization, reqType, scope string) (Responder, error) {
	var (
		token  string
		expiry time.Time
		err    error
	)
	switch reqType {
	case oauth2.TokenTypeID:
		token, expiry, err = g.issuer.SignIDToken(ctx, auth, "", "")
	case oauth2.TokenTypeAccess:
		token, expiry, err = g.issuer.SignAccessToken(ctx, auth)
	default:
		return nil, &oauth2.Error{Type: oauth2.RequestNotSupported, Description: "Invalid requested_token_type.", Status: http.StatusBadRequest}
	}
	if err != nil {
		g.logger.ErrorContext(ctx, "token exchange failed to create new token", "requested_token_type", reqType, "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	return tokens.Response{
		AccessToken:     token,
		IssuedTokenType: reqType,
		TokenType:       "bearer",
		ExpiresIn:       int(expiry.Sub(g.now()).Seconds()),
		Scope:           scope,
	}, nil
}

func identityLogAttrs(subject *subject, client storage.Client) []any {
	identity := subject.identity
	email := identity.Email
	if !identity.EmailVerified {
		email += " (unverified)"
	}
	return []any{
		"connector_id", subject.connectorID, "client_id", client.ID,
		"user_id", identity.UserID,
		"username", identity.Username, "preferred_username", identity.PreferredUsername,
		"email", email, "groups", identity.Groups,
	}
}

// earliestExpiry is the earliest exp among the given claim sets; zero when none
// carries one.
func earliestExpiry(claimSets ...map[string]any) time.Time {
	var earliest time.Time
	for _, claims := range claimSets {
		if exp, ok := claimTime(claims, "exp"); ok && (earliest.IsZero() || exp.Before(earliest)) {
			earliest = exp
		}
	}
	return earliest
}

const invalidSubjectTokenDescription = "Invalid subject_token."

func invalidRequest(description string) *oauth2.Error {
	return &oauth2.Error{Type: oauth2.InvalidRequest, Description: description, Status: http.StatusBadRequest}
}

func invalidTarget(description string) *oauth2.Error {
	return &oauth2.Error{Type: oauth2.InvalidTarget, Description: description, Status: http.StatusBadRequest}
}

func invalidScope(description string) *oauth2.Error {
	return &oauth2.Error{Type: oauth2.InvalidScope, Description: description, Status: http.StatusBadRequest}
}

// requestedTokenType is the requested_token_type param, defaulting to an access
// token (RFC 8693 §2.1).
func requestedTokenType(req *Request) string {
	if req.RequestedTokenType != "" {
		return req.RequestedTokenType
	}
	return oauth2.TokenTypeAccess
}

// authorizeActor verifies the actor token and returns the act claim to issue,
// with the time the issued token must not outlive. Without an actor token it
// returns no actor, and refuses a subject that needs one.
func (g *tokenExchange) authorizeActor(ctx context.Context, req *Request, client storage.Client, subjectClaims map[string]any) (*tokens.ActorClaims, time.Time, *oauth2.Error) {
	if req.ActorToken == "" {
		return nil, time.Time{}, checkImpersonation(subjectClaims, client.ID)
	}
	policy, enabled := g.delegation.byClient[client.ID]
	if !enabled || client.Public {
		return nil, time.Time{}, invalidRequest("delegation is not enabled for this client")
	}
	if !slices.Contains([]string{oauth2.TokenTypeID, oauth2.TokenTypeJWT}, req.ActorTokenType) {
		return nil, time.Time{}, invalidRequest("token type not supported for delegation")
	}
	prior, err := priorActor(subjectClaims["act"], maxActorChainDepth-1)
	if errors.Is(err, errActorChainTooDeep) {
		return nil, time.Time{}, invalidRequest("delegation chain is too deep")
	}
	if err != nil {
		return nil, time.Time{}, invalidRequest(invalidSubjectTokenDescription)
	}

	actorClaims, actorConnID, oerr := g.verifyActor(ctx, req, client, policy)
	if oerr != nil {
		return nil, time.Time{}, oerr
	}
	if !audienceContains(actorClaims["aud"], client.ID) {
		return nil, time.Time{}, invalidRequest("actor token audience does not include this client")
	}
	if mayAct, ok := subjectClaims["may_act"]; ok && !mayActAllows(mayAct, actorClaims, client.ID, len(policy.ActorConnectors) == 1) {
		return nil, time.Time{}, invalidRequest("actor is not authorized by the subject token's may_act claim")
	}
	actor := &tokens.ActorClaims{Issuer: claimString(actorClaims, "iss"), Subject: claimString(actorClaims, "sub"), Act: prior}
	if actor.Subject == "" {
		return nil, time.Time{}, invalidRequest("invalid actor_token")
	}
	if encoded, err := json.Marshal(actor); err != nil || len(encoded) > maxActClaimBytes {
		return nil, time.Time{}, invalidRequest("delegation chain is too large")
	}
	g.logger.InfoContext(ctx, "token exchange actor verified", "client_id", client.ID, "actor_connector_id", actorConnID, "actor_iss", actor.Issuer, "actor_sub", actor.Subject)
	return actor, earliestExpiry(subjectClaims, actorClaims), nil
}
