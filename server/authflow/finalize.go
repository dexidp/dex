package authflow

// finalize.go implements the post-authentication step shared by every login
// mechanism: it persists the identity onto the AuthRequest, records the offline
// session and the user identity, then returns the finalized request.

import (
	"context"
	"fmt"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/server/useridentity"
	"github.com/dexidp/dex/storage"
)

// sessionAuthRequest returns authReq as the browser session should record it.
// The session keeps only what the connector's upstream logout needs
// (connector.StatefulLogoutCallbackConnector.LogoutSessionData). The rest of the
// connector data is upstream credentials, such as refresh tokens, or claims, and
// the session has no use for them, so for every other connector it is dropped.
func (h *Handler) sessionAuthRequest(ctx context.Context, authReq storage.AuthRequest, conn connector.Connector) storage.AuthRequest {
	logoutConn, ok := conn.(connector.StatefulLogoutCallbackConnector)
	if !ok {
		authReq.ConnectorData = nil
		return authReq
	}

	data, err := logoutConn.LogoutSessionData(authReq.ConnectorData)
	if err != nil {
		h.Logger.WarnContext(ctx, "failed to derive upstream logout data for the auth session, upstream logout will be skipped",
			"connector_id", authReq.ConnectorID, "err", err)
		data = nil
	}
	authReq.ConnectorData = data
	return authReq
}

// finalizeLogin associates the user's identity with the current AuthRequest, then returns
// the approval page's path.
func (h *Handler) finalizeLogin(ctx context.Context, identity connector.Identity, authReq storage.AuthRequest, conn connector.Connector) (storage.AuthRequest, error) {
	// Enforce the account lock and persist the user's identity the same way
	// every login path must. The UserIdentity row only exists when the
	// sessions feature is on; a first-time login cannot be blocked.
	if h.Sessions.Enabled() {
		if err := useridentity.RecordLogin(ctx, h.Storage, h.Logger, h.Now, identity, authReq.ConnectorID); err != nil {
			return storage.AuthRequest{}, err
		}
	}

	claims := storage.Claims{
		UserID:            identity.UserID,
		Username:          identity.Username,
		PreferredUsername: identity.PreferredUsername,
		Email:             identity.Email,
		EmailVerified:     identity.EmailVerified,
		Groups:            identity.Groups,
	}

	updater := func(a storage.AuthRequest) (storage.AuthRequest, error) {
		a.LoggedIn = true
		a.Claims = claims
		a.ConnectorData = identity.ConnectorData
		a.AuthTime = h.Now()
		return a, nil
	}
	if err := h.Storage.UpdateAuthRequest(ctx, authReq.ID, updater); err != nil {
		return storage.AuthRequest{}, fmt.Errorf("failed to update auth request: %v", err)
	}
	// Keep the in-memory copy in sync with what was persisted so later reads
	// (the next-step decision below) see the identity we just stored.
	authReq, _ = updater(authReq)

	email := claims.Email
	if !claims.EmailVerified {
		email += " (unverified)"
	}

	h.Logger.InfoContext(ctx, "login successful",
		"connector_id", authReq.ConnectorID, "client_id", authReq.ClientID,
		"user_id", claims.UserID,
		"username", claims.Username, "preferred_username", claims.PreferredUsername,
		"email", email, "groups", claims.Groups)

	offlineAccessRequested := false
	for _, scope := range authReq.Scopes {
		if scope == tokens.ScopeOfflineAccess {
			offlineAccessRequested = true
			break
		}
	}
	_, canRefresh := conn.(connector.RefreshConnector)
	if offlineAccessRequested && canRefresh {
		client, err := h.Storage.GetClient(ctx, authReq.ClientID)
		if err != nil {
			return storage.AuthRequest{}, fmt.Errorf("failed to get client: %w", err)
		}
		canRefresh = client.AllowsGrantType(oauth2.GrantTypeRefreshToken)
	}

	if offlineAccessRequested && canRefresh {
		// Try to retrieve an existing OfflineSession object for the corresponding user.
		session, err := h.Storage.GetOfflineSessions(ctx, identity.UserID, authReq.ConnectorID)
		switch {
		case err != nil && err == storage.ErrNotFound:
			offlineSessions := storage.OfflineSessions{
				UserID:        identity.UserID,
				ConnID:        authReq.ConnectorID,
				Refresh:       make(map[string]*storage.RefreshTokenRef),
				ConnectorData: identity.ConnectorData,
			}

			// Create a new OfflineSession object for the user and add a reference object for
			// the newly received refreshtoken.
			if err := h.Storage.CreateOfflineSessions(ctx, offlineSessions); err != nil {
				h.Logger.ErrorContext(ctx, "failed to create offline session", "err", err)
				return storage.AuthRequest{}, err
			}
		case err == nil:
			// Update existing OfflineSession obj with new RefreshTokenRef.
			if err := h.Storage.UpdateOfflineSessions(ctx, session.UserID, session.ConnID, func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
				if len(identity.ConnectorData) > 0 {
					old.ConnectorData = identity.ConnectorData
				}
				return old, nil
			}); err != nil {
				h.Logger.ErrorContext(ctx, "failed to update offline session", "err", err)
				return storage.AuthRequest{}, err
			}
		default:
			h.Logger.ErrorContext(ctx, "failed to get offline session", "err", err)
			return storage.AuthRequest{}, err
		}
	}

	// The identity is persisted; return the finalized request so the caller can
	// create the session and advance the flow.
	return h.Storage.GetAuthRequest(ctx, authReq.ID)
}

// connectorScopes translates the scopes of an authorization request into the
// scopes a connector gets for the login.
//
// With sessions enabled the identity of a login is stored and reused for other
// clients of the session, which may request other scopes. So it has to be
// complete: the connector is asked for groups whatever this client requested.
// The groups claim still goes only into tokens issued with the groups scope.
func (h *Handler) connectorScopes(scopes []string) connector.Scopes {
	s := tokens.ParseScopes(scopes)
	if h.Sessions.Enabled() {
		s.Groups = true
	}
	return s
}
