package grants

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// authorizationCode serves the authorization_code grant: the client redeems a
// code minted at the /auth endpoint for tokens.
type authorizationCode struct {
	issuer     *tokens.Issuer
	storage    storage.Storage
	connectors *connectors.Cache
	now        func() time.Time
	logger     *slog.Logger
}

func (g *authorizationCode) GrantType() string {
	return oauth2.GrantTypeAuthorizationCode
}

func (g *authorizationCode) RequiresClientAuth() bool {
	return true
}

// Scopes are passed through: they were validated at /auth and stored on the code.
func (g *authorizationCode) ScopePolicy() ScopePolicy {
	return ScopePolicy{}
}

// ConnectorID is empty: the connector is recorded on the stored auth code and
// was already authorized at /auth. The grant resolves it (without re-running the
// invariant) only to decide on a refresh token, inside ExchangeAuthCode.
func (g *authorizationCode) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	return "", nil
}

// handle an access token request https://tools.ietf.org/html/rfc6749#section-4.1.3
func (g *authorizationCode) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	if req.Code == "" {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Required param: code.", Status: http.StatusBadRequest}
	}

	authCode, err := g.storage.GetAuthCode(ctx, req.Code)
	if err != nil || g.now().After(authCode.Expiry) || authCode.ClientID != client.ID {
		if err != nil && err != storage.ErrNotFound {
			g.logger.ErrorContext(ctx, "failed to get auth code", "err", err)
			return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
		}
		return nil, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "Invalid or expired code parameter.", Status: http.StatusBadRequest}
	}

	if oerr := verifyPKCE(req.CodeVerifier, authCode.PKCE); oerr != nil {
		return nil, oerr
	}

	if authCode.RedirectURI != req.RedirectURI {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "redirect_uri did not match URI from initial request.", Status: http.StatusBadRequest}
	}

	auth, withRefresh, err := ExchangeAuthCode(ctx, g.storage, g.connectors, g.logger, authCode, client)
	if err != nil {
		return nil, err
	}
	resp, err := issueTokens(ctx, g.logger, g.issuer, auth, authCode.ID, withRefresh)
	if err != nil {
		return nil, err
	}
	resp.Scope = strings.Join(authCode.Scopes, " ")
	return resp, nil
}

// ExchangeAuthCode consumes a validated authorization code and returns the
// authorization to issue tokens for and whether a refresh token is warranted. The
// caller then mints the tokens, binding authCode.ID into c_hash. It is shared by
// the authorization_code grant and the device flow, which both redeem an auth
// code for tokens.
//
// DeleteAuthCode is the atomic single-use gate: it serializes concurrent
// redemptions of the same code, so a second request finds the code already gone
// and is rejected — a code yields tokens at most once. Consuming it before
// minting means a signing failure afterwards leaves the code spent, which is the
// right trade: replay safety over a retry on a rare signer outage.
func ExchangeAuthCode(ctx context.Context, s storage.Storage, conns *connectors.Cache, logger *slog.Logger, authCode storage.AuthCode, client storage.Client) (tokens.Authorization, bool, error) {
	if err := s.DeleteAuthCode(ctx, authCode.ID); err != nil {
		if err == storage.ErrNotFound {
			return tokens.Authorization{}, false, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "Invalid or expired code parameter.", Status: http.StatusBadRequest}
		}
		logger.ErrorContext(ctx, "failed to delete auth code", "err", err)
		return tokens.Authorization{}, false, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	auth := tokens.Authorization{
		Client:        client,
		Claims:        authCode.Claims,
		Scopes:        authCode.Scopes,
		ConnectorID:   authCode.ConnectorID,
		Nonce:         authCode.Nonce,
		AuthTime:      authCode.AuthTime,
		ConnectorData: authCode.ConnectorData,

		// Stamped on the code while the browser was still here: the token endpoint
		// has no cookie to consult, and resolving the session from the user would
		// hand this token whichever session that user has open elsewhere. A code
		// redeemed after its session ended still names it, which is what the sid
		// means — where the token came from. Whether that token is good for
		// anything is the session check in introspection and refresh.
		SessionID: authCode.SessionID,
	}

	// A refresh token is only issued when the connector supports it, the grant
	// type is allowed and offline_access was requested (RFC 6749 §1.5).
	conn, err := conns.Get(ctx, authCode.ConnectorID)
	if err != nil {
		logger.ErrorContext(ctx, "connector not found", "connector_id", authCode.ConnectorID, "err", err)
		return tokens.Authorization{}, false, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	return auth, shouldIssueRefreshToken(conn, client, authCode.Scopes), nil
}
