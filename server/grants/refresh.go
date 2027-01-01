package grants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	xoauth2 "golang.org/x/oauth2"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// refresh serves the refresh_token grant: it validates and rotates a refresh
// token, re-reads the identity (from the session or the upstream connector) and
// issues a fresh token set. Its response reuses the rotated refresh token rather
// than minting a new one, so it mints its own instead of the standard Issue.
type refresh struct {
	sessions        *session.Manager
	storage         storage.Storage
	issuer          *tokens.Issuer
	expiry          *tokens.ExpiryPolicy
	sessionsEnabled bool
	now             func() time.Time
	logger          *slog.Logger
}

func (g *refresh) GrantType() string {
	return oauth2.GrantTypeRefreshToken
}

func (g *refresh) RequiresClientAuth() bool {
	return true
}

// Scopes are validated against the token's originally authorized scopes in
// Authorize, not against a fixed set, so the shared phase passes them through.
func (g *refresh) ScopePolicy() ScopePolicy {
	return ScopePolicy{}
}

// ConnectorID validates the refresh token and reports the connector recorded on
// it, so the endpoint resolves and re-checks that connector on every refresh: a
// client's allowed connectors, or a connector's grant types, may have been
// tightened after the token was issued. The looked-up and decoded token is
// stashed on the request so Authorize reuses it without a second lookup or parse.
func (g *refresh) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	token, oerr := parseRefreshToken(req.RefreshToken)
	if oerr != nil {
		return "", oerr
	}

	refreshToken, _, err := tokens.LookupRefreshToken(ctx, g.storage, g.expiry, g.logger, &client.ID, &client, token)
	if err != nil {
		return "", refreshLookupError(err)
	}

	req.refresh, req.refreshID = refreshToken, token
	return refreshToken.ConnectorID, nil
}

// Authorize rotates the refresh token, re-reads the identity against the resolved
// connector, and returns the token set — reusing the rotated refresh token, so it
// mints its own response rather than the standard set (which would mint a second
// refresh token).
func (g *refresh) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	refreshToken := req.refresh

	scopes, oerr := g.refreshScopes(req, refreshToken)
	if oerr != nil {
		return nil, oerr
	}

	// Resolved before anything is rotated or read from the connector: a token whose
	// session has ended is not going to produce a token set. Skipped outright when
	// sessions are off — nothing was ever bound to one, so the read would only
	// confirm that, and refusing a refresh over it would be indefensible.
	var sessionID string
	if g.sessionsEnabled {
		var oerr *oauth2.Error
		if sessionID, oerr = g.sessionID(ctx, refreshToken, client); oerr != nil {
			return nil, oerr
		}
	}

	var userIdent *storage.UserIdentity
	if g.sessionsEnabled {
		ui, err := g.storage.GetUserIdentity(ctx, refreshToken.Claims.UserID, refreshToken.ConnectorID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				// No identity was persisted for this token — minted before
				// sessions were enabled, or by the password grant before it
				// recorded one. Under sessions there are no cached claims to
				// refresh against, so the token can no longer be honored:
				// invalid_grant, not a server fault.
				g.logger.InfoContext(ctx, "refresh: refused, no stored user identity",
					"client_id", refreshToken.ClientID, "user_id", refreshToken.Claims.UserID)
				return nil, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "No user identity is stored for this refresh token.", Status: http.StatusBadRequest}
			}
			g.logger.ErrorContext(ctx, "failed to get user identity", "err", err)
			return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
		}
		userIdent = &ui
		if !ui.BlockedUntil.IsZero() && g.now().Before(ui.BlockedUntil) {
			g.logger.WarnContext(ctx, "refresh: refused, account is locked",
				"client_id", refreshToken.ClientID, "user_id", refreshToken.Claims.UserID, "blocked_until", ui.BlockedUntil)
			return nil, &oauth2.Error{Type: oauth2.InvalidGrant, Description: fmt.Sprintf("Account is locked until %s.", ui.BlockedUntil.Format(time.RFC3339)), Status: http.StatusBadRequest}
		}
	}

	authTime := time.Time{}
	if userIdent != nil {
		authTime = userIdent.LastLogin
	}

	// When sessions are enabled, downstream refresh is disconnected from the
	// upstream provider: use the claims cached in UserIdentity at the last login
	// instead of contacting the connector (which may fail if the upstream token
	// has expired). Otherwise read connector data after reserving the rotation.
	// An earlier canceled request may have saved a new provider token while
	// leaving the client's token unchanged.
	freshIdentity := func(ctx context.Context) (connector.Identity, error) {
		if userIdent != nil {
			return tokens.IdentityFromClaims(userIdent.Claims), nil
		}
		current, err := g.storage.GetRefresh(ctx, refreshToken.ID)
		if err != nil {
			return connector.Identity{}, err
		}
		connectorData, err := g.refreshConnectorData(ctx, &current)
		if err != nil {
			return connector.Identity{}, err
		}
		return g.refreshWithConnector(ctx, conn, connectorData, scopes, tokens.IdentityFromClaims(current.Claims))
	}

	rawNewToken, ident, err := g.issuer.Refresh.Rotate(ctx, refreshToken, req.refreshID, g.expiry.RefreshStrategyForClient(refreshToken.ConnectorID, &client), freshIdentity)
	if err != nil {
		if upstreamRejected(err) {
			g.logger.InfoContext(ctx, "failed to rotate refresh token", "err", err)
		} else {
			g.logger.ErrorContext(ctx, "failed to rotate refresh token", "err", err)
		}
		return nil, rotateError(err)
	}

	auth := tokens.Authorization{
		Client:      client,
		Claims:      tokens.ClaimsFromIdentity(ident),
		Scopes:      scopes,
		ConnectorID: refreshToken.ConnectorID,
		Nonce:       refreshToken.Nonce,
		AuthTime:    authTime,
		SessionID:   sessionID,
	}

	accessToken, _, err := g.issuer.SignAccessToken(ctx, auth)
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to create new access token", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	idToken, expiry, err := g.issuer.SignIDToken(ctx, auth, accessToken, "")
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to create ID token", "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}

	ts := tokens.TokenSet{AccessToken: accessToken, IDToken: idToken, RefreshToken: rawNewToken, Expiry: expiry}
	return ts.Response(g.now()), nil
}

// sessionID returns the sid for the refreshed tokens, and refuses the refresh when
// the session has ended and the client asked its tokens to end with it.
//
// The sid names where a token came from and is carried across refreshes unchanged,
// dead session or not; stripping it would make the token active again at the next
// refresh, undoing what introspection just reported. Whether the token is still good
// for anything is the client's RefreshTokenLifetime, read the same way here and in
// introspection (see sessionAlive in server/introspection).
//
// Origin comes from the stored reference and nowhere else: a token minted outside a
// browser flow has none and must not acquire one from whatever session its user
// happens to have open.
func (g *refresh) sessionID(ctx context.Context, refreshToken *storage.RefreshToken, client storage.Client) (string, *oauth2.Error) {
	bound := client.RefreshBoundToSession()

	offlineSessions, err := g.storage.GetOfflineSessions(ctx, refreshToken.Claims.UserID, refreshToken.ConnectorID)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			g.logger.ErrorContext(ctx, "refresh: failed to read offline session for sid", "err", err)
		}
		if bound {
			// Nothing to check the token against. For a standalone token that costs
			// only its sid, which can make it look less bound than it is but never
			// more; for a bound one it would mean handing out a token whose whole
			// validity rests on a session nobody could read.
			return "", sessionEndedError()
		}
		return "", nil
	}

	// Shared with introspection so the two cannot disagree about which session a
	// token names (see tokens.RefreshReferenceSessionID).
	sid := tokens.RefreshReferenceSessionID(offlineSessions, refreshToken.ClientID)
	if sid == "" {
		// Issued outside a browser flow — the password grant, or before sessions were
		// turned on. There is no session to be bound to, so there is none to end.
		return "", nil
	}

	if !bound {
		return sid, nil
	}

	if !g.sessions.Alive(ctx, sid) {
		// Through the store, not storage.DeleteRefresh: the token and the offline
		// session's reference to it have to go together, or the admin API lists a
		// token that no longer exists and fails trying to revoke it.
		g.issuer.Refresh.RevokeClients(ctx, refreshToken.Claims.UserID, refreshToken.ConnectorID, sid,
			[]string{refreshToken.ClientID})

		g.logger.InfoContext(ctx, "refresh: refused, session ended",
			"client_id", refreshToken.ClientID, "user_id", refreshToken.Claims.UserID)
		return "", sessionEndedError()
	}
	return sid, nil
}

// sessionEndedError reports a refused refresh as invalid_grant, the one code RFC
// 6749 §5.2 has for a refresh token that is no longer good for anything. The client
// owns the session in question, so the description names the reason.
func sessionEndedError() *oauth2.Error {
	return &oauth2.Error{
		Type:        oauth2.InvalidGrant,
		Description: "The session this refresh token belongs to has ended.",
		Status:      http.StatusBadRequest,
	}
}

// refreshScopes resolves the scopes for this refresh. Per RFC 6749 §6 the client
// may omit them (defaulting to the originally authorized scopes) but may not
// widen them.
func (g *refresh) refreshScopes(req *Request, refreshToken *storage.RefreshToken) ([]string, *oauth2.Error) {
	if len(req.Scopes) == 0 {
		return refreshToken.Scopes, nil
	}

	var unauthorized []string
	for _, scope := range req.Scopes {
		if !slices.Contains(refreshToken.Scopes, scope) {
			unauthorized = append(unauthorized, scope)
		}
	}
	if len(unauthorized) > 0 {
		return nil, oauth2.Errorf(oauth2.InvalidRequest, http.StatusBadRequest, "Requested scopes contain unauthorized scope(s): %q.", unauthorized)
	}
	return req.Scopes, nil
}

// refreshConnectorData returns the connector data for the upstream refresh: the
// token's own data for legacy tokens that still carry it, otherwise the value on
// the user's offline session.
func (g *refresh) refreshConnectorData(ctx context.Context, refreshToken *storage.RefreshToken) ([]byte, error) {
	if len(refreshToken.ConnectorData) > 0 {
		return refreshToken.ConnectorData, nil
	}

	session, err := g.storage.GetOfflineSessions(ctx, refreshToken.Claims.UserID, refreshToken.ConnectorID)
	if err != nil {
		if err != storage.ErrNotFound {
			g.logger.ErrorContext(ctx, "failed to get offline session", "err", err)
			return nil, err
		}
		return nil, nil
	}
	return session.ConnectorData, nil
}

// refreshWithConnector re-reads the identity from the upstream connector when it
// supports refreshing.
func (g *refresh) refreshWithConnector(ctx context.Context, conn connectors.Connector, connectorData []byte, scopes []string, ident connector.Identity) (connector.Identity, error) {
	refreshConn, ok := conn.Connector.(connector.RefreshConnector)
	if !ok {
		return ident, nil
	}

	ident.ConnectorData = connectorData
	g.logger.DebugContext(ctx, "connector data before refresh", "user_id", ident.UserID, "connector_data_bytes", len(ident.ConnectorData))

	newIdent, err := refreshConn.Refresh(ctx, tokens.ConnectorScopes(scopes, g.sessionsEnabled), ident)
	if err == nil && newIdent.UserID != ident.UserID {
		// Another account took the user's place upstream, for example under the same
		// LDAP DN. OpenID Connect Core section 12.2 requires the same subject.
		err = fmt.Errorf("user ID changed from %q to %q: %w", ident.UserID, newIdent.UserID, connector.ErrUserRevoked)
	}
	if err != nil {
		if upstreamRejected(err) {
			g.logger.InfoContext(ctx, "failed to refresh identity", "err", err)
		} else {
			g.logger.ErrorContext(ctx, "failed to refresh identity", "err", err)
		}
		return ident, err
	}
	return newIdent, nil
}

// parseRefreshToken decodes the refresh_token parameter, tolerating the legacy
// raw-ID form for backward compatibility.
func parseRefreshToken(code string) (*internal.RefreshToken, *oauth2.Error) {
	if code == "" {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "No refresh token is found in request.", Status: http.StatusBadRequest}
	}

	token := new(internal.RefreshToken)
	if err := internal.Unmarshal(code, token); err != nil {
		// Assume a raw refresh token ID generated by an older server that has no
		// Token value. Reuse is still rejected because Token stays empty.
		token = &internal.RefreshToken{RefreshId: code, Token: ""}
	}
	return token, nil
}

// refreshLookupError maps a tokens.LookupRefreshToken sentinel to the grant's
// OAuth2 error response. A rejected token is invalid_grant: RFC 6749 section 5.2
// uses it for a refresh token that is "invalid, expired, revoked ... or was
// issued to another client", and clients rely on it to start a new login.
// https://datatracker.ietf.org/doc/html/rfc6749#section-5.2
func refreshLookupError(err error) *oauth2.Error {
	const claimedDesc = "Refresh token is invalid or has already been claimed by another client."
	switch {
	case errors.Is(err, tokens.ErrRefreshTokenInvalid), errors.Is(err, tokens.ErrRefreshTokenClaimedByOtherClient):
		return &oauth2.Error{Type: oauth2.InvalidGrant, Description: claimedDesc, Status: http.StatusBadRequest}
	case errors.Is(err, tokens.ErrRefreshTokenExpired):
		return &oauth2.Error{Type: oauth2.InvalidGrant, Description: "Refresh token expired.", Status: http.StatusBadRequest}
	default:
		return &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
}

// rotateError maps a failed rotation to the grant's OAuth2 error response. An
// upstream that answers the connector's refresh with invalid_grant has ended the
// user's session there, so it is passed on as invalid_grant: clients rely on it
// to start a new login, and a 500 would only have them retry. Any other failure
// is a server error.
// https://datatracker.ietf.org/doc/html/rfc6749#section-5.2
func rotateError(err error) *oauth2.Error {
	if errors.Is(err, tokens.ErrRefreshTokenInvalid) || errors.Is(err, tokens.ErrRefreshTokenExpired) {
		return refreshLookupError(err)
	}
	if upstreamRejected(err) {
		return &oauth2.Error{Type: oauth2.InvalidGrant, Description: "The upstream identity provider rejected the refresh token.", Status: http.StatusBadRequest}
	}
	return &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
}

// upstreamRejected reports whether the upstream answered the connector's refresh
// with invalid_grant or never issued a refresh token, or the connector found the
// user deleted or disabled. That is the expected end of the user's session there,
// not a server fault, so it is logged at info rather than error.
func upstreamRejected(err error) bool {
	if errors.Is(err, connector.ErrUserRevoked) || errors.Is(err, connector.ErrNoRefreshToken) {
		return true
	}
	var retrieveErr *xoauth2.RetrieveError
	return errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == oauth2.InvalidGrant
}
