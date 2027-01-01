package authflow

// response.go writes the authorization response once the dispatcher determines
// the request is fully authorized: it mints the auth code and, for
// implicit/hybrid flows, the access and ID tokens, then redirects the browser
// back to the client (or renders the out-of-band page). This is the issuance
// half of the authorize endpoint — fosite's WriteAuthorizeResponse. It also writes
// the error response when the user declines.

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// writeResponse issues the authorization response for a completed auth request:
// it mints the code (and, for implicit/hybrid flows, the tokens) and redirects
// the browser back to the client, or renders the out-of-band page.
func (h *Handler) writeResponse(w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest) {
	// Only the implicit and hybrid flows sign tokens here, and only they need the
	// client. The code flow reads it again at the token endpoint.
	client := storage.Client{ID: authReq.ClientID}
	if slices.Contains(authReq.ResponseTypes, oauth2.ResponseTypeIDToken) || slices.Contains(authReq.ResponseTypes, oauth2.ResponseTypeToken) {
		c, authError := h.getClientWithAuthError(r.Context(), authReq.ClientID)
		if authError != nil {
			h.renderError(r, w, authError.Status, authError.Error())
			return
		}
		client = c
		if !oauth2.GrantTypesAllowed(client.GrantTypes, oauth2.AuthorizationGrantTypes(h.IssuerURL.IsDeviceCallback(authReq.RedirectURI), authReq.ResponseTypes)) {
			h.renderError(r, w, http.StatusBadRequest, "Grant type is not allowed for this client.")
			return
		}
	}
	h.Sessions.UpdateTokenIssuedAt(r, authReq.ClientID)

	if !h.consumeAuthRequest(w, r, authReq) {
		return
	}

	ctx := r.Context()
	u, err := url.Parse(authReq.RedirectURI)
	if err != nil {
		h.renderError(r, w, http.StatusInternalServerError, "Invalid redirect URI.")
		return
	}

	// Resolved once for the whole response. Every artifact below has to name the
	// same session, and resolving it is a storage read that can clear a stale
	// cookie — not something to repeat two or three times while writing one
	// response.
	resp := &authResponse{client: client, sessionID: h.sessionID(ctx, w, r)}
	for _, handle := range []responseTypeHandler{
		h.issueCode,
		h.issueAccessToken,
		h.issueIDToken,
	} {
		if !handle(ctx, w, r, authReq, resp) {
			return // the handler already wrote the response (error or OOB)
		}
	}

	// "state" is returned only if the client sent one (RFC 6749 sections
	// 4.1.2 and 4.2.2). A client that sent none rejects an empty one.
	if resp.implicitOrHybrid {
		v := url.Values{}
		if resp.accessToken != "" {
			v.Set("access_token", resp.accessToken)
			v.Set("token_type", "bearer")
			v.Set("scope", strings.Join(authReq.Scopes, " "))
			// The hybrid flow with "code token" or "code id_token token" doesn't return an
			// "expires_in" value. If "code" wasn't provided, indicating the implicit flow,
			// don't add it.
			//
			// https://openid.net/specs/openid-connect-core-1_0.html#HybridAuthResponse
			if resp.code.ID == "" {
				v.Set("expires_in", strconv.Itoa(int(resp.idTokenExpiry.Sub(h.Now()).Seconds())))
			}
		}
		if authReq.State != "" {
			v.Set("state", authReq.State)
		}
		if resp.idToken != "" {
			v.Set("id_token", resp.idToken)
		}
		if resp.code.ID != "" {
			v.Set("code", resp.code.ID)
		}

		// Implicit and hybrid flows return their values as part of the fragment.
		//
		//   HTTP/1.1 303 See Other
		//   Location: https://client.example.org/cb#
		//     access_token=SlAV32hkKG
		//     &token_type=bearer
		//     &scope=openid+profile
		//     &id_token=eyJ0 ... NiJ9.eyJ1c ... I6IjIifX0.DeWt4Qu ... ZXso
		//     &expires_in=3600
		//     &state=af0ifjsldkj
		//
		// u.Fragment holds the decoded form, so the encoded values go in
		// u.RawFragment to avoid percent-encoding them a second time.
		u.RawFragment = v.Encode()
		u.Fragment, _ = url.PathUnescape(u.RawFragment)
	} else {
		// The code flow add values to the URL query.
		//
		//   HTTP/1.1 303 See Other
		//   Location: https://client.example.org/cb?
		//     code=SplxlOBeZQQYbYS6WxSbIA
		//     &state=af0ifjsldkj
		//
		q := u.Query()
		q.Set("code", resp.code.ID)
		if authReq.State != "" {
			q.Set("state", authReq.State)
		}
		u.RawQuery = q.Encode()
	}

	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// writeRejection ends an auth request the user declined on the consent screen. The
// client learns about it through an "access_denied" error (RFC 6749 sections
// 4.1.2.1 and 4.2.2.1); an out-of-band client has nowhere to be redirected to, so
// the user gets a page instead.
func (h *Handler) writeRejection(w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest) {
	if !h.consumeAuthRequest(w, r, authReq) {
		return
	}
	if authReq.RedirectURI == oauth2.RedirectURIOOB {
		h.renderError(r, w, http.StatusForbidden, "Approval rejected.")
		return
	}
	h.redirectWithError(w, r, &authReq, oauth2.AccessDenied, "User denied the request")
}

// consumeAuthRequest deletes the auth request before it is answered, so that it is
// answered only once. It returns false, after rendering the error page itself, if
// the request expired or is already gone.
func (h *Handler) consumeAuthRequest(w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest) bool {
	if h.Now().After(authReq.Expiry) {
		h.renderLoginExpired(r, w)
		return false
	}
	if err := h.Storage.DeleteAuthRequest(r.Context(), authReq.ID); err != nil {
		if err != storage.ErrNotFound {
			h.Logger.ErrorContext(r.Context(), "Failed to delete authorization request", "err", err)
			h.renderError(r, w, http.StatusInternalServerError, "Internal server error.")
		} else {
			// Another request completed this auth request, or garbage collection removed it.
			h.renderLoginExpired(r, w)
		}
		return false
	}
	return true
}

// authResponse accumulates the artifacts each response-type handler produces
// for the authorization response.
type authResponse struct {
	// Was the initial request using the implicit or hybrid flow instead of the
	// "normal" code flow?
	implicitOrHybrid bool

	// Only present in hybrid or code flow. code.ID == "" if this is not set.
	code storage.AuthCode

	// Access token, present when response_type includes "token".
	accessToken string

	// ID token, present when response_type includes "id_token". Only valid for
	// implicit and hybrid flows.
	idToken       string
	idTokenExpiry time.Time

	// sessionID is the browser session everything in this response comes from.
	sessionID string

	// client the tokens are issued to; its expiry override applies to them.
	client storage.Client
}

// responseTypeHandler produces the response for a single OAuth2 response_type.
// It self-selects on authReq.ResponseTypes, populates resp, and returns false
// (after writing an error or OOB page itself) to abort the response.
type responseTypeHandler func(ctx context.Context, w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest, resp *authResponse) bool

// sessionID names the browser session this response is issued from, or "" when there
// is none. The browser is on the other end of this request, so its cookie is the
// answer — a lookup by user would pick whichever session that user has open, which on
// a second device is somebody else's.
func (h *Handler) sessionID(ctx context.Context, w http.ResponseWriter, r *http.Request) string {
	if s := h.Sessions.ValidSession(ctx, w, r); s != nil {
		return s.ID
	}
	return ""
}

// issueCode handles the "code" response_type: it mints and stores an auth code.
func (h *Handler) issueCode(ctx context.Context, w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest, resp *authResponse) bool {
	if !slices.Contains(authReq.ResponseTypes, oauth2.ResponseTypeCode) {
		return true
	}
	resp.code = storage.AuthCode{
		ID:            storage.NewID(),
		SessionID:     resp.sessionID,
		ClientID:      authReq.ClientID,
		ConnectorID:   authReq.ConnectorID,
		Nonce:         authReq.Nonce,
		Scopes:        authReq.Scopes,
		Claims:        authReq.Claims,
		Expiry:        h.Now().Add(time.Minute * 30),
		RedirectURI:   authReq.RedirectURI,
		ConnectorData: authReq.ConnectorData,
		PKCE:          authReq.PKCE,
		AuthTime:      authReq.AuthTime,
	}
	if err := h.Storage.CreateAuthCode(ctx, resp.code); err != nil {
		h.Logger.ErrorContext(r.Context(), "Failed to create auth code", "err", err)
		h.renderError(r, w, http.StatusInternalServerError, "Internal server error.")
		return false
	}

	// Implicit and hybrid flows that try to use the OOB redirect URI are
	// rejected earlier. If we got here we're using the code flow.
	if authReq.RedirectURI == oauth2.RedirectURIOOB {
		if err := h.Templates.OOB(r, w, resp.code.ID); err != nil {
			h.Logger.ErrorContext(r.Context(), "server template error", "err", err)
		}
		return false // OOB fully rendered the response
	}
	return true
}

// issueAccessToken handles the "token" response_type: it signs an access token.
func (h *Handler) issueAccessToken(ctx context.Context, w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest, resp *authResponse) bool {
	if !slices.Contains(authReq.ResponseTypes, oauth2.ResponseTypeToken) {
		return true
	}
	resp.implicitOrHybrid = true
	accessToken, _, err := h.Issuer.SignAccessToken(ctx, tokens.Authorization{
		Client:      resp.client,
		Claims:      authReq.Claims,
		Scopes:      authReq.Scopes,
		ConnectorID: authReq.ConnectorID,
		Nonce:       authReq.Nonce,
		AuthTime:    authReq.AuthTime,
		SessionID:   resp.sessionID,
	})
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to create new access token", "err", err)
		h.writeError(w, oauth2.ServerError, "", http.StatusInternalServerError)
		return false
	}
	resp.accessToken = accessToken
	return true
}

// issueIDToken handles the "id_token" response_type. It runs after issueCode and
// issueAccessToken because the id_token signature binds the code and access token.
func (h *Handler) issueIDToken(ctx context.Context, w http.ResponseWriter, r *http.Request, authReq storage.AuthRequest, resp *authResponse) bool {
	if !slices.Contains(authReq.ResponseTypes, oauth2.ResponseTypeIDToken) {
		return true
	}
	resp.implicitOrHybrid = true
	idToken, idTokenExpiry, err := h.Issuer.SignIDToken(ctx, tokens.Authorization{
		Client:      resp.client,
		Claims:      authReq.Claims,
		Scopes:      authReq.Scopes,
		ConnectorID: authReq.ConnectorID,
		Nonce:       authReq.Nonce,
		AuthTime:    authReq.AuthTime,
		SessionID:   resp.sessionID,
	}, resp.accessToken, resp.code.ID)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to create ID token", "err", err)
		h.writeError(w, oauth2.ServerError, "", http.StatusInternalServerError)
		return false
	}
	resp.idToken = idToken
	resp.idTokenExpiry = idTokenExpiry
	return true
}

// writeError writes an OAuth2 error response for the token-bearing flows.
func (h *Handler) writeError(w http.ResponseWriter, typ string, description string, statusCode int) {
	oauth2.WriteErrorResponse(h.Logger, w, typ, description, statusCode)
}
