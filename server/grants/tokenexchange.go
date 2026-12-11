package grants

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// tokenExchange serves the RFC 8693 token-exchange grant: a subject token
// (ID or access token) verified by a connector is exchanged for a new token.
// Its response carries a single requested token plus issued_token_type, so it
// builds its own response from the issuer primitives instead of the standard
// Issue mint.
type tokenExchange struct {
	issuer  *tokens.Issuer
	storage storage.Storage
	logger  *slog.Logger
	idJAG   *idJAG // nil when ID-JAG issuance is disabled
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

// ConnectorID reads the required connector_id parameter (an RFC 8693 extension).
func (g *tokenExchange) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	return req.ConnectorID, nil
}

func (g *tokenExchange) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	if g.idJAG != nil && req.RequestedTokenType == oauth2.TokenTypeIDJAG {
		return g.idJAG.Authorize(ctx, req, client)
	}

	switch req.SubjectTokenType {
	case oauth2.TokenTypeID, oauth2.TokenTypeAccess: // ok, continue
	default:
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Invalid subject_token_type.", Status: http.StatusBadRequest}
	}
	if req.SubjectToken == "" {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Missing subject_token", Status: http.StatusBadRequest}
	}
	reqType := requestedTokenType(req)
	switch reqType {
	case oauth2.TokenTypeID, oauth2.TokenTypeAccess: // ok, continue
	default:
		return nil, &oauth2.Error{Type: oauth2.RequestNotSupported, Description: "Invalid requested_token_type.", Status: http.StatusBadRequest}
	}
	scopes, oerr := g.audienceScopes(ctx, client, req.Audience, req.Scopes)
	if oerr != nil {
		return nil, oerr
	}

	teConn, ok := conn.Connector.(connector.TokenIdentityConnector)
	if !ok {
		g.logger.ErrorContext(ctx, "connector doesn't implement token exchange", "connector_id", req.ConnectorID)
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested connector does not exist.", Status: http.StatusBadRequest}
	}
	identity, err := teConn.TokenIdentity(ctx, req.SubjectTokenType, req.SubjectToken)
	var unavailableErr *connector.UpstreamUnavailableError
	if errors.As(err, &unavailableErr) {
		g.logger.ErrorContext(ctx, "failed to verify subject token: upstream unavailable", "connector_id", req.ConnectorID, "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Description: "The connector's upstream identity provider is unavailable.", Status: http.StatusServiceUnavailable, RetryAfter: 30 * time.Second}
	}
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to verify subject token", "err", err)
		return nil, &oauth2.Error{Type: oauth2.AccessDenied, Status: http.StatusUnauthorized}
	}

	email := identity.Email
	if !identity.EmailVerified {
		email += " (unverified)"
	}
	g.logger.InfoContext(ctx, "token exchange successful",
		"connector_id", req.ConnectorID, "client_id", client.ID,
		"user_id", identity.UserID,
		"username", identity.Username, "preferred_username", identity.PreferredUsername,
		"email", email, "groups", identity.Groups,
		"subject_token_type", req.SubjectTokenType, "requested_token_type", reqType, "audience", req.Audience)

	auth := tokens.Authorization{
		Client:      client,
		Claims:      tokens.ClaimsFromIdentity(identity),
		Scopes:      scopes,
		ConnectorID: req.ConnectorID,
	}

	// RFC 8693 returns a single requested token plus issued_token_type, not the
	// standard access+id+refresh set, so it signs from the issuer primitives.
	var (
		token  string
		expiry time.Time
	)
	switch reqType {
	case oauth2.TokenTypeID:
		token, expiry, err = g.issuer.SignIDToken(ctx, auth, "", "")
	case oauth2.TokenTypeAccess:
		token, expiry, err = g.issuer.SignAccessToken(ctx, auth)
	}
	if err != nil {
		g.logger.ErrorContext(ctx, "token exchange failed to create new token", "requested_token_type", reqType, "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	return tokens.Response{
		AccessToken:     token,
		IssuedTokenType: reqType,
		TokenType:       "bearer",
		ExpiresIn:       int(time.Until(expiry).Seconds()),
	}, nil
}

// requestedTokenType is the requested_token_type param, defaulting to an access
// token (RFC 8693 §2.1).
func requestedTokenType(req *Request) string {
	if req.RequestedTokenType != "" {
		return req.RequestedTokenType
	}
	return oauth2.TokenTypeAccess
}

// audienceScopes applies the RFC 8693 Section 2.1 audience parameter, which may
// be repeated. Each value names a target service for the issued token: either
// the requesting client itself or a client that lists it as a trusted peer. A
// foreign audience is expressed as a cross-client scope, so the token carries
// azp as it does for any cross-client grant, and the same trusted-peer policy
// applies. Section 2.2.2 names the refusal invalid_target.
func (g *tokenExchange) audienceScopes(ctx context.Context, client storage.Client, audiences, scopes []string) ([]string, *oauth2.Error) {
	for _, audience := range audiences {
		if audience == "" {
			return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "audience must not be empty.", Status: http.StatusBadRequest}
		}
		if audience == client.ID {
			continue
		}
		trusted, err := tokens.CrossClientTrusted(ctx, g.storage, client.ID, audience)
		if err != nil {
			g.logger.ErrorContext(ctx, "error validating audience trust", "client_id", client.ID, "audience", audience, "err", err)
			return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
		}
		if !trusted {
			g.logger.WarnContext(ctx, "audience does not trust client", "client_id", client.ID, "audience", audience)
			return nil, &oauth2.Error{Type: oauth2.InvalidTarget, Description: "Client can't request this audience.", Status: http.StatusBadRequest}
		}
		scopes = tokens.WithCrossClientScope(scopes, audience)
	}
	return scopes, nil
}
