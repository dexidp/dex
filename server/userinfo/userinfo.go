package userinfo

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/router"
	"github.com/dexidp/dex/server/tokens"
)

// Handler serves the OIDC /userinfo endpoint.
type Handler struct {
	TokenIssuer *tokens.Issuer
	Logger      *slog.Logger
}

// Mount registers the userinfo route.
func (h *Handler) Mount(m router.Mux) {
	m.HandleCORS("/userinfo", h.handle, http.MethodGet, http.MethodHead, http.MethodPost)
}

func (h *Handler) handle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	const prefix = "Bearer "

	auth := r.Header.Get("authorization")
	if len(auth) < len(prefix) || !strings.EqualFold(prefix, auth[:len(prefix)]) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.writeError(w, oauth2.AccessDenied, "Invalid bearer token.", http.StatusUnauthorized)
		return
	}

	verified, err := h.TokenIssuer.VerifyIssuedToken(ctx, auth[len(prefix):])
	if err != nil {
		if !errors.Is(err, tokens.ErrInvalidToken) && !errors.Is(err, tokens.ErrSessionEnded) {
			h.Logger.ErrorContext(ctx, "failed to verify access token", "err", err)
			h.writeError(w, oauth2.ServerError, "", http.StatusInternalServerError)
			return
		}
		h.Logger.InfoContext(ctx, "refused access token", "err", err)
		// RFC 6750 §3.1, referenced by OIDC Core §5.3.3: an expired, revoked, malformed
		// or otherwise invalid access token is answered with 401 and invalid_token,
		// so that a client knows to refresh it rather than give up.
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		h.writeError(w, oauth2.InvalidToken, "Invalid bearer token.", http.StatusUnauthorized)
		return
	}

	var claims json.RawMessage
	if err := verified.Token.Claims(&claims); err != nil {
		h.Logger.ErrorContext(ctx, "failed to decode token claims", "err", err)
		h.writeError(w, oauth2.ServerError, "", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(claims)
}

func (h *Handler) writeError(w http.ResponseWriter, typ, description string, statusCode int) {
	oauth2.WriteErrorResponse(h.Logger, w, typ, description, statusCode)
}
