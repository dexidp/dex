package apiserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/storage"
)

func storageUserIdentityToAPI(u storage.UserIdentity) *api.UserIdentity {
	consents := make([]*api.ConsentEntry, 0, len(u.Consents))
	for clientID, scopes := range u.Consents {
		consents = append(consents, &api.ConsentEntry{
			ClientId: clientID,
			Scopes:   scopes,
		})
	}

	identity := &api.UserIdentity{
		UserId:        u.UserID,
		ConnectorId:   u.ConnectorID,
		Email:         u.Claims.Email,
		EmailVerified: u.Claims.EmailVerified,
		Username:      u.Claims.Username,
		Groups:        u.Claims.Groups,
		Consents:      consents,
		MfaDevices:    storageMFADevicesToAPI(u.MFASecrets, u.WebAuthnCredentials),
		CreatedAt:     unixOrZero(u.CreatedAt),
		LastLogin:     unixOrZero(u.LastLogin),
		BlockedUntil:  unixOrZero(u.BlockedUntil),
	}

	return identity
}

func (d dexAPI) GetUserIdentity(ctx context.Context, req *api.GetUserIdentityReq) (*api.GetUserIdentityResp, error) {
	if !featureflags.APISessionsIdentitiesCRUD.Enabled() {
		return nil, fmt.Errorf("%s feature flag is not enabled", featureflags.APISessionsIdentitiesCRUD.Name)
	}

	if req.UserId == "" {
		return nil, errors.New("no user_id supplied")
	}
	if req.ConnectorId == "" {
		return nil, errors.New("no connector_id supplied")
	}

	identity, err := d.s.GetUserIdentity(ctx, req.UserId, req.ConnectorId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, storage.ErrNotFound
		}
		d.logger.Error("api: failed to get user identity", "err", err)
		return nil, fmt.Errorf("get user identity: %v", err)
	}

	return &api.GetUserIdentityResp{
		Identity: storageUserIdentityToAPI(identity),
	}, nil
}

func (d dexAPI) ListUserIdentities(ctx context.Context, req *api.ListUserIdentitiesReq) (*api.ListUserIdentitiesResp, error) {
	if !featureflags.APISessionsIdentitiesCRUD.Enabled() {
		return nil, fmt.Errorf("%s feature flag is not enabled", featureflags.APISessionsIdentitiesCRUD.Name)
	}

	identityList, err := d.s.ListUserIdentities(ctx)
	if err != nil {
		d.logger.Error("api: failed to list user identities", "err", err)
		return nil, fmt.Errorf("list user identities: %v", err)
	}

	identities := make([]*api.UserIdentity, 0, len(identityList))
	for _, u := range identityList {
		identities = append(identities, storageUserIdentityToAPI(u))
	}

	return &api.ListUserIdentitiesResp{
		Identities: identities,
	}, nil
}

// readOnlyPasswords is implemented by the storage wrapper that serves static
// passwords from the config file. It is an assertion rather than part of the
// Storage interface because only the purge needs to ask the question, and only
// to refuse rather than to act.
type readOnlyPasswords interface {
	IsStaticPassword(email string) bool
}

func (d dexAPI) DeleteUserIdentity(ctx context.Context, req *api.DeleteUserIdentityReq) (*api.DeleteUserIdentityResp, error) {
	if !featureflags.APISessionsIdentitiesCRUD.Enabled() {
		return nil, fmt.Errorf("%s feature flag is not enabled", featureflags.APISessionsIdentitiesCRUD.Name)
	}

	if req.UserId == "" {
		return nil, errors.New("no user_id supplied")
	}
	if req.ConnectorId == "" {
		return nil, errors.New("no connector_id supplied")
	}

	// Look up the identity first: report not-found cleanly without performing any
	// cascade, and capture the email needed to purge the linked password record.
	identity, err := d.s.GetUserIdentity(ctx, req.UserId, req.ConnectorId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return &api.DeleteUserIdentityResp{NotFound: true}, nil
		}
		d.logger.Error("api: failed to get user identity during purge", "err", err)
		return nil, fmt.Errorf("delete user identity: %v", err)
	}

	// Passwords belong to the local connector. An identity from any other
	// connector may share the email without owning the password.
	var passwordEmail string
	if req.ConnectorId == connectors.LocalConnector {
		passwordEmail = identity.Claims.Email
	}

	// The cascade spans several stores and dex has no transaction across them, so
	// the one step that fails for a predictable reason is checked before anything
	// is destroyed. A password served from the config file cannot be deleted
	// through the API; discovering that at the password step would leave the user
	// signed out everywhere, their tokens revoked, and their account still there,
	// with no way to finish from here.
	if passwordEmail != "" {
		if ro, ok := d.s.(readOnlyPasswords); ok && ro.IsStaticPassword(passwordEmail) {
			return nil, fmt.Errorf("purge user identity: the password for %q comes from dex's configuration file "+
				"and cannot be deleted through the API; remove the user from the config file first. Nothing was deleted", passwordEmail)
		}
	}

	// Cascade deletes. A real (non-not-found) failure aborts the purge and returns
	// an error so the caller is never told a GDPR purge succeeded while data was
	// left behind.

	// Cascade: delete every session this identity signed in with, telling each
	// session's relying parties on the way out.
	if _, err := d.terminateSessions(ctx, func(s storage.AuthSession) bool {
		return s.UserID == req.UserId && s.ConnectorID == req.ConnectorId
	}); err != nil {
		return nil, fmt.Errorf("purge auth sessions: %v", err)
	}

	// Cascade: revoke all refresh tokens (best-effort). A purge has to take every
	// credential with it, so the unscoped revoke is the right one here.
	d.revokeUserRefreshTokens(ctx, req.UserId, req.ConnectorId)

	// Cascade: delete offline sessions.
	if err := d.s.DeleteOfflineSessions(ctx, req.UserId, req.ConnectorId); err != nil && !errors.Is(err, storage.ErrNotFound) {
		d.logger.Error("api: failed to delete offline sessions during identity purge", "err", err)
		return nil, fmt.Errorf("purge offline sessions: %v", err)
	}

	// Cascade: delete the password record (keyed by email).
	if passwordEmail != "" {
		if err := d.s.DeletePassword(ctx, passwordEmail); err != nil && !errors.Is(err, storage.ErrNotFound) {
			d.logger.Error("api: failed to delete password during identity purge", "err", err)
			return nil, fmt.Errorf("purge password: %v", err)
		}
	}

	// Delete the user identity itself.
	if err := d.s.DeleteUserIdentity(ctx, req.UserId, req.ConnectorId); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return &api.DeleteUserIdentityResp{NotFound: true}, nil
		}
		d.logger.Error("api: failed to delete user identity", "err", err)
		return nil, fmt.Errorf("delete user identity: %v", err)
	}

	d.logger.Info("api: purged user identity", "user_id", req.UserId, "connector_id", req.ConnectorId)
	return &api.DeleteUserIdentityResp{}, nil
}

// LockUserIdentity sets the identity's BlockedUntil, the field the login paths
// check: RecordLogin refuses a locked account for the browser flow and the
// password grant, and, when sessions are enabled, the refresh grant answers
// invalid_grant. That refresh check lives inside the sessions branch, so a
// deployment without sessions cannot retire an existing refresh token this way.
// Until this call existed the only way to set BlockedUntil was to edit storage
// directly.
func (d dexAPI) LockUserIdentity(ctx context.Context, req *api.LockUserIdentityReq) (*api.LockUserIdentityResp, error) {
	if !featureflags.APISessionsIdentitiesCRUD.Enabled() {
		return nil, fmt.Errorf("%s feature flag is not enabled", featureflags.APISessionsIdentitiesCRUD.Name)
	}

	if req.UserId == "" {
		return nil, errors.New("no user_id supplied")
	}
	if req.ConnectorId == "" {
		return nil, errors.New("no connector_id supplied")
	}
	if req.BlockedUntil == 0 {
		return nil, errors.New("no blocked_until supplied")
	}

	// A lock in the past is not a lock: the login paths compare BlockedUntil
	// against the current time, so storing it would report success and change
	// nothing. Unlocking is the way to clear a lock.
	blockedUntil := time.Unix(req.BlockedUntil, 0)
	if !blockedUntil.After(time.Now()) {
		return nil, errors.New("blocked_until must be in the future")
	}

	if err := d.s.UpdateUserIdentity(ctx, req.UserId, req.ConnectorId, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		old.BlockedUntil = blockedUntil
		return old, nil
	}); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return &api.LockUserIdentityResp{NotFound: true}, nil
		}
		d.logger.Error("api: failed to lock user identity", "err", err)
		return nil, fmt.Errorf("lock user identity: %v", err)
	}

	d.logger.Info("api: locked user identity", "user_id", req.UserId, "connector_id", req.ConnectorId, "blocked_until", blockedUntil)
	return &api.LockUserIdentityResp{}, nil
}

// UnlockUserIdentity clears BlockedUntil. Like LockUserIdentity it only touches
// the stored identity: sessions the user already holds are unaffected, and
// refresh tokens keep working only if they resolve their identity (sessions
// enabled).
func (d dexAPI) UnlockUserIdentity(ctx context.Context, req *api.UnlockUserIdentityReq) (*api.UnlockUserIdentityResp, error) {
	if !featureflags.APISessionsIdentitiesCRUD.Enabled() {
		return nil, fmt.Errorf("%s feature flag is not enabled", featureflags.APISessionsIdentitiesCRUD.Name)
	}

	if req.UserId == "" {
		return nil, errors.New("no user_id supplied")
	}
	if req.ConnectorId == "" {
		return nil, errors.New("no connector_id supplied")
	}

	if err := d.s.UpdateUserIdentity(ctx, req.UserId, req.ConnectorId, func(old storage.UserIdentity) (storage.UserIdentity, error) {
		if old.BlockedUntil.IsZero() {
			// Already unlocked: skip the write (and its resource-version bump).
			return old, errIdentityUnchanged
		}
		old.BlockedUntil = time.Time{}
		return old, nil
	}); err != nil {
		if errors.Is(err, errIdentityUnchanged) || errors.Is(err, storage.ErrNotFound) {
			return &api.UnlockUserIdentityResp{NotFound: errors.Is(err, storage.ErrNotFound)}, nil
		}
		d.logger.Error("api: failed to unlock user identity", "err", err)
		return nil, fmt.Errorf("unlock user identity: %v", err)
	}

	d.logger.Info("api: unlocked user identity", "user_id", req.UserId, "connector_id", req.ConnectorId)
	return &api.UnlockUserIdentityResp{}, nil
}
