package grants

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
)

// RevokePath is the path of the token revocation endpoint (RFC 7009).
const RevokePath = "/token/revoke"

// jwtAlgorithms are the algorithms the server can sign its tokens with.
var jwtAlgorithms = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.ES256, jose.ES384, jose.ES512}

// handleRevoke serves the token revocation endpoint, OAuth 2.0 Token Revocation
// (RFC 7009), for refresh tokens.
//
// The client authenticates as it does at the token endpoint. Revoking a refresh
// token deletes it, which ends the grant: the access and ID tokens issued with it
// stay valid until they expire. Access and ID tokens are JWTs the server keeps no
// state for, so they cannot be revoked and get unsupported_token_type.
// token_type_hint is ignored: the form of the token tells its type, and the
// server has to look beyond the hint anyway (RFC 7009 §2.1).
//
// The token is looked up, which checks its secret, before its client is
// compared, so a client learns nothing about a token it does not hold. A token
// the server does not know or no longer honors needs no revocation, which is not
// an error (RFC 7009 §2.2). A storage failure answers 503: the client must
// assume that the token still exists and may retry (RFC 7009 §2.2.1).
func (h *Handler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		h.writeError(ctx, w, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Method not allowed.", Status: http.StatusBadRequest})
		return
	}

	req, oerr := parseRequest(r)
	if oerr != nil {
		h.writeError(ctx, w, oerr)
		return
	}
	client, ok := h.authenticateClient(ctx, w, req)
	if !ok {
		return
	}

	token := r.PostFormValue("token")
	if token == "" {
		h.writeError(ctx, w, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Required param: token.", Status: http.StatusBadRequest})
		return
	}
	if isJWT(token) {
		h.writeError(ctx, w, &oauth2.Error{Type: oauth2.UnsupportedTokenType, Description: "Only refresh tokens can be revoked.", Status: http.StatusBadRequest})
		return
	}
	requestToken, oerr := parseRefreshToken(token)
	if oerr != nil {
		h.writeError(ctx, w, oerr)
		return
	}

	refresh, err := tokens.LookupRefreshToken(ctx, h.Storage, h.RefreshPolicy, h.Logger, nil, requestToken)
	switch {
	case errors.Is(err, tokens.ErrRefreshTokenInvalid), errors.Is(err, tokens.ErrRefreshTokenExpired):
		writeRevoked(w)
		return
	case err != nil:
		// Logged by the lookup.
		h.writeError(ctx, w, revocationUnavailable())
		return
	}

	if refresh.ClientID != client.ID {
		h.Logger.WarnContext(ctx, "token revocation refused: the token was issued to another client",
			"client_id", client.ID, "token_client_id", refresh.ClientID)
		h.writeError(ctx, w, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "The token was issued to another client.", Status: http.StatusBadRequest})
		return
	}

	if err := h.Issuer.Refresh.RevokeGrant(ctx, refresh); err != nil {
		h.Logger.ErrorContext(ctx, "failed to revoke refresh token", "client_id", client.ID, "token_id", refresh.ID, "err", err)
		h.writeError(ctx, w, revocationUnavailable())
		return
	}

	h.Logger.InfoContext(ctx, "refresh token revoked", "client_id", client.ID, "connector_id", refresh.ConnectorID, "user_id", refresh.Claims.UserID)
	writeRevoked(w)
}

// revocationUnavailable is the answer to a revocation that failed for a reason
// on the side of the server.
func revocationUnavailable() *oauth2.Error {
	return &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusServiceUnavailable, RetryAfter: 5 * time.Second}
}

// writeRevoked answers a revocation that is done: 200 with an empty body.
func writeRevoked(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
}

// isJWT reports whether token is a signed JWT, the form of the access and ID
// tokens of the server. Its refresh tokens are base64url without dots.
func isJWT(token string) bool {
	_, err := jose.ParseSigned(token, jwtAlgorithms)
	return err == nil
}
