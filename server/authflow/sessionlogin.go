package authflow

import (
	"context"
	"net/http"
	"time"

	"github.com/dexidp/dex/server/useridentity"
	"github.com/dexidp/dex/storage"
)

func (h *Handler) trySessionLogin(ctx context.Context, r *http.Request, w http.ResponseWriter, authReq *storage.AuthRequest) bool {
	session := h.Sessions.ValidAuthSession(ctx, w, r, authReq)
	return h.trySessionLoginWithSession(ctx, r, w, authReq, session)
}

// trySessionLoginWithSession completes the login from an existing session: a
// direct session for the client, or, failing that, an SSO session shared by
// another client. SSO sharing is unidirectional — a source sharing with a target
// does not mean the target shares back. Returns false when no session applies.
func (h *Handler) trySessionLoginWithSession(ctx context.Context, r *http.Request, w http.ResponseWriter, authReq *storage.AuthRequest, session *storage.AuthSession) bool {
	if session == nil {
		return false
	}

	now := h.Now()

	_, directLogin := session.ClientStates[authReq.ClientID]
	var sourceState *storage.ClientAuthState
	if !directLogin {
		// No direct session for this client — try SSO from a sharing client.
		sourceState = h.Sessions.FindSSO(ctx, session, authReq.ClientID)
		if sourceState == nil {
			return false
		}
	}

	// Load identity from storage (same path for direct and SSO login).
	ui, err := h.Storage.GetUserIdentity(ctx, session.UserID, session.ConnectorID)
	if err != nil {
		h.Logger.ErrorContext(ctx, "session: failed to get user identity", "err", err)
		return false
	}

	// Falling back to the connector login is enough: it rejects a locked account too.
	if err := useridentity.CheckIdentityLock(ctx, h.Logger, h.Now, ui); err != nil {
		return false
	}

	if !directLogin {
		// Create a new client state for the target client via SSO. It carries the
		// source's authentication time: the user did not authenticate again here.
		var newState *storage.ClientAuthState
		if err := h.Storage.UpdateAuthSession(ctx, session.ID, func(old storage.AuthSession) (storage.AuthSession, error) {
			if old.ClientStates == nil {
				old.ClientStates = make(map[string]*storage.ClientAuthState)
			}
			newState = &storage.ClientAuthState{
				AuthenticatedAt: sourceState.AuthenticatedAt,
				LastActivity:    now,
				ViaSSO:          true,
			}
			old.ClientStates[authReq.ClientID] = newState
			old.LastActivity = now
			old.IdleExpiry = h.Sessions.IdleExpiry(now)
			return old, nil
		}); err != nil {
			h.Logger.ErrorContext(ctx, "session: failed to create SSO client state", "err", err)
			return false
		}
		// Keep the caller's session in sync for storage backends that work on a
		// deserialized copy (SQL, ent, Kubernetes, etcd) rather than the shared
		// in-memory map.
		if session.ClientStates == nil {
			session.ClientStates = make(map[string]*storage.ClientAuthState)
		}
		session.ClientStates[authReq.ClientID] = newState

		h.Logger.DebugContext(ctx, "session: SSO login from sharing client",
			"user_id", session.UserID, "connector_id", session.ConnectorID, "client_id", authReq.ClientID)
	}

	// Check max_age against THIS session's authentication time for this client,
	// not the global per-identity LastLogin. ui.LastLogin is a single global row
	// rewritten to now() by EVERY interactive login from ANY browser/device, so a
	// fresh login on a second device would otherwise satisfy an RP's max_age
	// re-authentication demand for a stale session on the first.
	//
	// Prefer ClientAuthState.AuthenticatedAt (direct login or SSO-carried above).
	// If it is missing, force re-authentication rather than falling back to LastLogin.
	cs := session.ClientStates[authReq.ClientID]
	if cs == nil || cs.AuthenticatedAt.IsZero() {
		return false
	}
	authenticatedAt := cs.AuthenticatedAt
	if authReq.MaxAge >= 0 {
		if now.Sub(authenticatedAt) > time.Duration(authReq.MaxAge)*time.Second {
			return false
		}
	}

	if directLogin {
		h.Logger.DebugContext(ctx, "session: re-authenticated from session",
			"session_id", session.ID, "user_id", session.UserID)
	}

	return h.finishSessionLogin(ctx, r, w, authReq, session, &ui, authenticatedAt, now)
}

// finishSessionLogin completes a session-based login (direct or SSO) by updating the auth request
// with the user's identity, refreshing session activity, and returning the appropriate redirect URL.
// authenticatedAt is the per-session, per-client authentication time used for both max_age gating
// and the auth_time claim the RP sees.
func (h *Handler) finishSessionLogin(ctx context.Context, r *http.Request, w http.ResponseWriter, authReq *storage.AuthRequest, session *storage.AuthSession, ui *storage.UserIdentity, authenticatedAt time.Time, now time.Time) bool {
	claims := storage.Claims{
		UserID:            ui.Claims.UserID,
		Username:          ui.Claims.Username,
		PreferredUsername: ui.Claims.PreferredUsername,
		Email:             ui.Claims.Email,
		EmailVerified:     ui.Claims.EmailVerified,
		Groups:            ui.Claims.Groups,
	}

	// Update AuthRequest with stored identity and auth_time from the per-session login.
	if err := h.Storage.UpdateAuthRequest(ctx, authReq.ID, func(a storage.AuthRequest) (storage.AuthRequest, error) {
		a.LoggedIn = true
		a.Claims = claims
		a.ConnectorID = session.ConnectorID
		a.AuthTime = authenticatedAt
		return a, nil
	}); err != nil {
		h.Logger.ErrorContext(ctx, "session: failed to update auth request", "err", err)
		return false
	}

	// Update session activity.
	_ = h.Storage.UpdateAuthSession(ctx, session.ID, func(old storage.AuthSession) (storage.AuthSession, error) {
		old.LastActivity = now
		old.IdleExpiry = h.Sessions.IdleExpiry(now)
		if cs, ok := old.ClientStates[authReq.ClientID]; ok {
			cs.LastActivity = now
		}
		return old, nil
	})

	// Re-read to get the updated AuthRequest (LoggedIn, Claims, ConnectorID set above),
	// then let the shared decision pick the next step.
	updated, err := h.Storage.GetAuthRequest(ctx, authReq.ID)
	if err != nil {
		h.Logger.ErrorContext(ctx, "session: failed to get auth request", "err", err)
		return false
	}
	http.Redirect(w, r, h.buildContinueURL(updated), http.StatusSeeOther)
	return true
}
