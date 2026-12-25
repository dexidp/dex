package authflow

// callback.go implements the connector callback mechanism: the return leg of
// redirect-based connectors (OAuth2 callback and SAML POST binding).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gorilla/mux"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

func (h *Handler) handleConnectorCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var authID string
	switch r.Method {
	case http.MethodGet: // OAuth2 callback
		if authID = r.URL.Query().Get("state"); authID == "" {
			h.renderError(r, w, http.StatusBadRequest, "The identity provider didn't return the state parameter.")
			return
		}
	case http.MethodPost: // SAML POST binding
		if authID = r.PostFormValue("RelayState"); authID == "" {
			h.renderError(r, w, http.StatusBadRequest, "The identity provider didn't return the RelayState parameter.")
			return
		}
	}

	authReq, err := h.Storage.GetAuthRequest(ctx, authID)
	if err != nil {
		if err == storage.ErrNotFound {
			if r.Method == http.MethodPost && r.PostFormValue("SAMLResponse") != "" {
				h.handleUnsolicitedSAMLResponse(w, r, authID)
				return
			}
			h.renderLoginExpired(r, w)
			return
		}
		h.Logger.ErrorContext(r.Context(), "failed to get auth request", "err", err)
		h.renderError(r, w, http.StatusInternalServerError, "Database error.")
		return
	}
	if h.Now().After(authReq.Expiry) {
		h.renderLoginExpired(r, w)
		return
	}

	connID, err := url.PathUnescape(mux.Vars(r)["connector"])
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to parse connector", "err", err)
		h.renderError(r, w, http.StatusBadRequest, "Requested resource does not exist.")
		return
	} else if connID != "" && connID != authReq.ConnectorID {
		h.Logger.ErrorContext(r.Context(), "connector mismatch: callback triggered for different connector than authentication start", "authentication_start_connector_id", authReq.ConnectorID, "connector_id", connID)
		h.renderError(r, w, http.StatusBadRequest, "Requested resource does not exist.")
		return
	}

	conn, err := h.Connectors.Get(ctx, authReq.ConnectorID)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to get connector", "connector_id", authReq.ConnectorID, "err", err)
		h.renderError(r, w, http.StatusInternalServerError, "Requested resource does not exist.")
		return
	}

	var identity connector.Identity
	switch conn := conn.Connector.(type) {
	case connector.CallbackConnector:
		if r.Method != http.MethodGet {
			h.Logger.ErrorContext(r.Context(), "SAML request mapped to OAuth2 connector")
			h.renderError(r, w, http.StatusBadRequest, "Invalid request")
			return
		}
		identity, err = conn.HandleCallback(tokens.ParseScopes(authReq.Scopes), authReq.ConnectorData, r)
	case connector.SAMLConnector:
		if r.Method != http.MethodPost {
			h.Logger.ErrorContext(r.Context(), "OAuth2 request mapped to SAML connector")
			h.renderError(r, w, http.StatusBadRequest, "Invalid request")
			return
		}
		identity, err = conn.HandlePOST(tokens.ParseScopes(authReq.Scopes), r.PostFormValue("SAMLResponse"), authReq.ID)
	default:
		h.renderError(r, w, http.StatusInternalServerError, "Requested resource does not exist.")
		return
	}

	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to authenticate", "err", err)
		var (
			groupsErr          *connector.UserNotInRequiredGroupsError
			accessDeniedErr    *connector.AccessDeniedError
			noVerifiedEmailErr *connector.NoVerifiedEmailError
			invalidGrantErr    *connector.InvalidGrantError
			unavailableErr     *connector.UpstreamUnavailableError
		)
		switch {
		case errors.As(err, &groupsErr):
			h.renderError(r, w, http.StatusForbidden, ErrMsgNotInRequiredGroups)
		case errors.As(err, &accessDeniedErr):
			h.renderError(r, w, http.StatusForbidden, ErrMsgAccessDenied)
		case errors.As(err, &noVerifiedEmailErr):
			h.renderError(r, w, http.StatusForbidden, ErrMsgNoVerifiedEmail)
		case errors.As(err, &invalidGrantErr):
			h.renderError(r, w, http.StatusBadRequest, ErrMsgInvalidGrant)
		case errors.As(err, &unavailableErr):
			h.renderError(r, w, http.StatusBadGateway, ErrMsgUpstreamUnavailable)
		default:
			h.renderError(r, w, http.StatusInternalServerError, ErrMsgAuthenticationFailed)
		}
		return
	}

	authReq, err = h.finalizeLogin(ctx, identity, authReq, conn.Connector)
	if err != nil {
		h.Logger.ErrorContext(r.Context(), "failed to finalize login", "err", err)
		h.renderError(r, w, http.StatusInternalServerError, "Login error.")
		return
	}

	// Connector callbacks don't render the remember_me checkbox, so we use the server default.
	// The password login handler reads r.FormValue("remember_me") from the submitted form instead.
	rememberMe := h.Sessions.RememberMeDefault()
	if err := h.Sessions.CreateOrUpdateAuthSession(ctx, r, w, h.sessionAuthRequest(ctx, authReq, conn.Connector), rememberMe != nil && *rememberMe); err != nil {
		h.Logger.ErrorContext(ctx, "failed to create/update auth session", "err", err)
	}

	http.Redirect(w, r, h.buildContinueURL(authReq), http.StatusSeeOther)
}

// handleUnsolicitedSAMLResponse lets the client named by RelayState start a normal login; the response is not read.
func (h *Handler) handleUnsolicitedSAMLResponse(w http.ResponseWriter, r *http.Request, clientID string) {
	ctx := r.Context()
	client, err := h.Storage.GetClient(ctx, clientID)
	if err != nil {
		if err == storage.ErrNotFound {
			h.renderLoginExpired(r, w)
			return
		}
		h.Logger.ErrorContext(ctx, "failed to get client", "client_id", clientID, "err", err)
		h.renderError(r, w, http.StatusInternalServerError, "Database error.")
		return
	}

	loginURL, err := h.initiateLoginURL(ctx, client, mux.Vars(r)["connector"])
	if err != nil {
		h.Logger.WarnContext(ctx, "cannot start the login a SAML provider asked for", "client_id", client.ID, "err", err)
		h.renderLoginExpired(r, w)
		return
	}
	http.Redirect(w, r, loginURL, http.StatusSeeOther)
}

func (h *Handler) initiateLoginURL(ctx context.Context, client storage.Client, escapedConnID string) (string, error) {
	if client.InitiateLoginURI == "" {
		return "", errors.New("client has no initiateLoginURI")
	}
	// A client can come into the storage without this check, for example as a Kubernetes object.
	if err := storage.ValidateInitiateLoginURI(client.InitiateLoginURI); err != nil {
		return "", err
	}

	connID, err := url.PathUnescape(escapedConnID)
	if err != nil {
		return "", fmt.Errorf("parse connector: %w", err)
	}
	// The bare /callback names no connector, and only the unread response could.
	if connID != "" {
		conn, err := h.Connectors.Get(ctx, connID)
		if err != nil {
			return "", err
		}
		if _, ok := conn.Connector.(connector.SAMLConnector); !ok {
			return "", fmt.Errorf("connector %q is not a SAML connector", connID)
		}
		if !connectors.ConnectorAllowed(client.AllowedConnectors, connID) {
			return "", fmt.Errorf("connector %q is not allowed for this client", connID)
		}
	}

	loginURL, err := url.Parse(client.InitiateLoginURI)
	if err != nil {
		return "", err
	}
	query := loginURL.Query()
	query.Set("iss", h.IssuerURL.String())
	loginURL.RawQuery = query.Encode()
	return loginURL.String(), nil
}
