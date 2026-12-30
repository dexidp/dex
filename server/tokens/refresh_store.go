package tokens

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
)

// RefreshStore creates, rotates, and revokes refresh tokens, keeping the
// offline-session references in sync. It is the single owner of refresh-token
// persistence.
type RefreshStore struct {
	storage storage.Storage
	now     func() time.Time
	logger  *slog.Logger

	// identityTimeout bounds the identity resolution of a rotation, which may
	// call the upstream provider.
	identityTimeout time.Duration
}

// defaultIdentityTimeout bounds the identity resolution of a rotation. It runs
// detached from the request, so it needs a bound of its own.
const defaultIdentityTimeout = 30 * time.Second

// tokenWriteTimeout bounds the storage calls that create or revoke tokens. They
// run detached from the request, so they need a bound of their own.
const tokenWriteTimeout = 30 * time.Second

// detachWrites returns a context for storage calls that change both a token and
// the offline session that refers to it. If the client disconnects in between,
// they still have to agree: a write can be applied even if it is canceled.
func detachWrites(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), tokenWriteTimeout)
}

// NewRefreshStore returns a store backed by the given storage.
func NewRefreshStore(storage storage.Storage, now func() time.Time, logger *slog.Logger) *RefreshStore {
	return &RefreshStore{storage: storage, now: now, logger: logger, identityTimeout: defaultIdentityTimeout}
}

// Create issues a new refresh token for the authorization and records it in the
// user's offline session. On any offline-session failure the refresh token is
// rolled back so no orphaned token is left behind.
func (rt *RefreshStore) Create(ctx context.Context, auth Authorization) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := detachWrites(ctx)
	defer cancel()

	refresh := storage.RefreshToken{
		ID:            storage.NewID(),
		Token:         storage.NewID(),
		ClientID:      auth.Client.ID,
		ConnectorID:   auth.ConnectorID,
		Scopes:        auth.Scopes,
		Claims:        auth.Claims,
		Nonce:         auth.Nonce,
		ConnectorData: auth.ConnectorData,
		CreatedAt:     rt.now(),
		LastUsed:      rt.now(),
	}

	rawToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: refresh.ID, Token: refresh.Token})
	if err != nil {
		return "", fmt.Errorf("marshal refresh token: %w", err)
	}

	if err := rt.storage.CreateRefresh(ctx, refresh); err != nil {
		return "", fmt.Errorf("create refresh token: %w", err)
	}

	// Roll back the just-created refresh token if wiring it into the offline
	// session fails, so we never leave an orphaned token. The failure can be a
	// timeout, so this gets a time limit of its own.
	rollback := func() {
		ctx, cancel := detachWrites(ctx)
		defer cancel()
		if err := rt.storage.DeleteRefresh(ctx, refresh.ID); err != nil && err != storage.ErrNotFound {
			rt.logger.ErrorContext(ctx, "failed to roll back refresh token", "err", err)
		}
	}

	tokenRef := storage.RefreshTokenRef{
		ID:        refresh.ID,
		ClientID:  refresh.ClientID,
		CreatedAt: refresh.CreatedAt,
		LastUsed:  refresh.LastUsed,
		SessionID: auth.SessionID,
	}

	session, err := rt.storage.GetOfflineSessions(ctx, refresh.Claims.UserID, refresh.ConnectorID)
	switch {
	case err != nil && err != storage.ErrNotFound:
		rollback()
		return "", fmt.Errorf("get offline session: %w", err)
	case err != nil: // ErrNotFound: create a fresh offline session.
		offlineSessions := storage.OfflineSessions{
			UserID:        refresh.Claims.UserID,
			ConnID:        refresh.ConnectorID,
			Refresh:       map[string]*storage.RefreshTokenRef{tokenRef.ClientID: &tokenRef},
			ConnectorData: auth.ConnectorData,
		}
		if err := rt.storage.CreateOfflineSessions(ctx, offlineSessions); err != nil {
			rollback()
			return "", fmt.Errorf("create offline session: %w", err)
		}
	default:
		var replaced *storage.RefreshTokenRef
		if err := rt.storage.UpdateOfflineSessions(ctx, session.UserID, session.ConnID, func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
			replaced = old.Refresh[tokenRef.ClientID]
			old.Refresh[tokenRef.ClientID] = &tokenRef
			if len(auth.ConnectorData) > 0 {
				old.ConnectorData = auth.ConnectorData
			}
			return old, nil
		}); err != nil {
			rollback()
			return "", fmt.Errorf("update offline session: %w", err)
		}

		if replaced != nil {
			if err := rt.storage.DeleteRefresh(ctx, replaced.ID); err != nil && !errors.Is(err, storage.ErrNotFound) {
				rt.logger.ErrorContext(ctx, "failed to delete the replaced refresh token", "err", err)
			}
		}
	}

	return rawToken, nil
}

// IdentityFromClaims projects stored claims into a connector identity. The
// refresh flow intentionally leaves UserID untouched by later updates.
func IdentityFromClaims(claims storage.Claims) connector.Identity {
	return connector.Identity{
		UserID:            claims.UserID,
		Username:          claims.Username,
		PreferredUsername: claims.PreferredUsername,
		Email:             claims.Email,
		EmailVerified:     claims.EmailVerified,
		Groups:            claims.Groups,
	}
}

// ClaimsFromIdentity maps a freshly authenticated connector identity to ID token
// claims. It is the inverse of IdentityFromClaims and the single place grants
// turn an identity into claims.
func ClaimsFromIdentity(identity connector.Identity) storage.Claims {
	return storage.Claims{
		UserID:            identity.UserID,
		Username:          identity.Username,
		PreferredUsername: identity.PreferredUsername,
		Email:             identity.Email,
		EmailVerified:     identity.EmailVerified,
		Groups:            identity.Groups,
	}
}

// The lease outlives both the provider call and the bounded storage writes.
// A crashed replica cannot hold a refresh indefinitely. A late writer must
// still match the operation ID, even after the lease has expired.
const (
	rotationWriteTimeout = 5 * time.Second
	rotationLease        = defaultIdentityTimeout + 2*rotationWriteTimeout
	rotationPollInterval = 10 * time.Millisecond
)

var (
	errRotationPending = errors.New("refresh in progress")
	errRotationLost    = errors.New("refresh rotation is no longer current")
)

// Rotate reserves a refresh without making its replacement visible. Only the
// owner calls the connector. Other replicas can reuse the completed result
// within the configured window, but must never return the pending token.
func (rt *RefreshStore) Rotate(ctx context.Context, stored *storage.RefreshToken, request *internal.RefreshToken, strategy *RefreshStrategy, freshIdentity func(context.Context) (connector.Identity, error)) (string, connector.Identity, error) {
	var empty connector.Identity
	row, owned, err := rt.reserve(ctx, stored.ID, request.Token, strategy)
	if err != nil {
		return "", empty, err
	}
	if !owned {
		return rt.reuse(ctx, row, strategy)
	}

	// The provider may already have consumed its input when the client
	// disconnects. Finish this one call and persist its result independently.
	detached := context.WithoutCancel(ctx)
	call, cancel := context.WithTimeout(detached, rt.identityTimeout)
	ident, err := freshIdentity(call)
	callErr := call.Err()
	cancel()
	if err != nil {
		rt.releaseRotation(detached, row, nil)
		return "", empty, err
	}
	if callErr != nil {
		// A connector can finish after its deadline and still return new data.
		rt.releaseRotation(detached, row, ident.ConnectorData)
		return "", empty, callErr
	}
	write, stop := context.WithTimeout(detached, rotationWriteTimeout)
	defer stop()
	if err := rt.saveRotation(write, row, ident); err != nil {
		rt.releaseRotation(detached, row, ident.ConnectorData)
		return "", empty, err
	}

	// Publication is the point of no return. An ambiguous write failure must
	// not roll a completed token back: cleanup also checks the operation ID.
	var result storage.RefreshToken
	publish := func(old storage.RefreshToken) (storage.RefreshToken, error) {
		if !rt.ownsRotation(old, row) {
			return old, errRotationLost
		}
		if strategy.CompletelyExpired(old.CreatedAt) || strategy.ExpiredBecauseUnused(old.LastUsed) {
			return old, ErrRefreshTokenExpired
		}
		old.ConnectorData = nil // the offline session now has the updated data
		if ctx.Err() != nil {
			// The client still has its original token. A waiter can use the saved
			// identity without sending a second request to the provider.
			old.Rotation = &storage.RefreshRotation{ID: row.Rotation.ID, StartedAt: row.Rotation.StartedAt, Ready: true}
		} else {
			old = publishRotation(old, strategy)
		}
		result = old
		return old, nil
	}
	if err := rt.storage.UpdateRefreshToken(write, row.ID, publish); err != nil {
		rt.releaseRotation(detached, row, ident.ConnectorData)
		return "", empty, err
	}
	if result.Rotation != nil {
		return "", empty, ctx.Err()
	}
	return marshalRefresh(result, ident)
}

func marshalRefresh(row storage.RefreshToken, ident connector.Identity) (string, connector.Identity, error) {
	raw, err := internal.Marshal(&internal.RefreshToken{RefreshId: row.ID, Token: row.Token})
	if err != nil {
		return "", connector.Identity{}, fmt.Errorf("marshal refresh token: %w", err)
	}
	return raw, ident, nil
}

func publishRotation(row storage.RefreshToken, strategy *RefreshStrategy) storage.RefreshToken {
	if strategy.RotationEnabled() {
		row.ObsoleteToken = row.Token
		row.Token = storage.NewID()
	}
	row.LastUsed = row.Rotation.StartedAt
	row.Rotation = nil
	return row
}

func (rt *RefreshStore) ownsRotation(old, claim storage.RefreshToken) bool {
	return old.ID == claim.ID && old.Token == claim.Token && old.Rotation != nil &&
		!old.Rotation.Ready && old.Rotation.ID == claim.Rotation.ID &&
		rt.now().Before(old.Rotation.StartedAt.Add(rotationLease))
}

// reserve performs no network or nested storage operations inside an updater.
// On a retry the decision must always be based on the latest row.
func (rt *RefreshStore) reserve(ctx context.Context, id, token string, strategy *RefreshStrategy) (storage.RefreshToken, bool, error) {
	var row storage.RefreshToken
	var owner bool
	claim := func(old storage.RefreshToken) (storage.RefreshToken, error) {
		row, owner = old, false
		if err := ctx.Err(); err != nil {
			return old, err
		}
		if old.ID != id {
			return old, ErrRefreshTokenInvalid
		}
		if strategy.CompletelyExpired(old.CreatedAt) || strategy.ExpiredBecauseUnused(old.LastUsed) {
			return old, ErrRefreshTokenExpired
		}
		if strategy.AllowedToReuse(old.LastUsed) && old.Rotation == nil {
			if subtle.ConstantTimeCompare([]byte(old.Token), []byte(token)) != 1 && (old.ObsoleteToken == "" || subtle.ConstantTimeCompare([]byte(old.ObsoleteToken), []byte(token)) != 1) {
				return old, ErrRefreshTokenInvalid
			}
			return old, nil
		}
		if subtle.ConstantTimeCompare([]byte(old.Token), []byte(token)) != 1 {
			return old, ErrRefreshTokenInvalid
		}
		if op := old.Rotation; op != nil {
			if op.Ready && strategy.AllowedToReuse(op.StartedAt) {
				return old, nil
			}
			if !op.Ready && rt.now().Before(op.StartedAt.Add(rotationLease)) {
				if !strategy.AllowedToReuse(op.StartedAt) {
					// The caller cannot join this rotation, but the token
					// is still current until the replacement is published.
					return old, errors.New("refresh already in progress outside the reuse window")
				}
				return old, errRotationPending
			}
		}
		row.Rotation = &storage.RefreshRotation{ID: storage.NewID(), StartedAt: rt.now().UTC()}
		owner = true
		return row, nil
	}
	err := rt.storage.UpdateRefreshToken(ctx, id, claim)
	if err != nil && owner && strategy.AllowedToReuse(row.Rotation.StartedAt) {
		// Two transactions may both read an idle row and only one commit.
		// Join a proven winner, without retrying an ambiguous write or
		// invoking the provider on behalf of a failed transaction.
		return rt.joinAfterConflict(ctx, row, strategy, err)
	}
	if !errors.Is(err, errRotationPending) {
		return row, owner, err
	}
	// This caller was admitted within the reuse window. Waiting must not
	// extend that window for subsequent requests or issue a second refresh.
	row, err = rt.waitForRotation(ctx, row, strategy)
	return row, false, err
}

func (rt *RefreshStore) joinAfterConflict(ctx context.Context, attempted storage.RefreshToken, strategy *RefreshStrategy, conflict error) (storage.RefreshToken, bool, error) {
	// SQLite may report a busy writer just before it commits.
	select {
	case <-ctx.Done():
		return storage.RefreshToken{}, false, ctx.Err()
	case <-time.After(rotationPollInterval):
	}
	current, err := rt.storage.GetRefresh(ctx, attempted.ID)
	if err != nil || strategy.CompletelyExpired(current.CreatedAt) || strategy.ExpiredBecauseUnused(current.LastUsed) {
		return storage.RefreshToken{}, false, conflict
	}
	if op := current.Rotation; op != nil {
		if op.ID == attempted.Rotation.ID || subtle.ConstantTimeCompare([]byte(current.Token), []byte(attempted.Token)) != 1 || !strategy.AllowedToReuse(op.StartedAt) {
			return storage.RefreshToken{}, false, conflict
		}
		if op.Ready {
			return current, false, nil
		}
		current, err = rt.waitForRotation(ctx, current, strategy)
		return current, false, err
	}
	if completedRotation(current, attempted, strategy) && strategy.AllowedToReuse(current.LastUsed) {
		return current, false, nil
	}
	return storage.RefreshToken{}, false, conflict
}

// waitForRotation only polls the shared store. Never hold a transaction or
// process-local lock while a connector call is in flight.
func (rt *RefreshStore) waitForRotation(ctx context.Context, claim storage.RefreshToken, strategy *RefreshStrategy) (storage.RefreshToken, error) {
	ctx, cancel := context.WithTimeout(ctx, rotationLease)
	defer cancel()
	delay := rotationPollInterval
	for {
		select {
		case <-ctx.Done():
			return storage.RefreshToken{}, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, 250*time.Millisecond)
		row, err := rt.storage.GetRefresh(ctx, claim.ID)
		if err != nil {
			return row, err
		}
		if strategy.CompletelyExpired(row.CreatedAt) || strategy.ExpiredBecauseUnused(row.LastUsed) {
			return row, ErrRefreshTokenExpired
		}
		if row.Rotation == nil {
			if completedRotation(row, claim, strategy) {
				return row, nil
			}
			return row, errRotationLost
		}
		if row.Rotation.ID != claim.Rotation.ID {
			return row, errRotationLost
		}
		if row.Rotation.Ready {
			return row, nil
		}
		if !rt.now().Before(row.Rotation.StartedAt.Add(rotationLease)) {
			return row, errRotationLost
		}
	}
}

// A canceled owner can leave a resolved identity without issuing a new
// token. Check the offline reference before one of the waiters publishes it.
func (rt *RefreshStore) reuse(ctx context.Context, row storage.RefreshToken, strategy *RefreshStrategy) (string, connector.Identity, error) {
	ident := IdentityFromClaims(row.Claims)
	lastUsed := row.LastUsed
	if row.Rotation != nil {
		lastUsed = row.Rotation.StartedAt
	}
	if err := rt.updateOfflineSession(ctx, &row, ident, lastUsed); err != nil {
		return "", connector.Identity{}, err
	}
	if row.Rotation == nil {
		return marshalRefresh(row, ident)
	}

	var result storage.RefreshToken
	err := rt.storage.UpdateRefreshToken(ctx, row.ID, func(old storage.RefreshToken) (storage.RefreshToken, error) {
		if err := ctx.Err(); err != nil {
			return old, err
		}
		if strategy.CompletelyExpired(old.CreatedAt) || strategy.ExpiredBecauseUnused(old.LastUsed) {
			return old, ErrRefreshTokenExpired
		}
		if old.Rotation == nil && completedRotation(old, row, strategy) {
			result = old
			return old, nil
		}
		if old.Token != row.Token || old.Rotation == nil || !old.Rotation.Ready || old.Rotation.ID != row.Rotation.ID {
			return old, errRotationLost
		}
		result = publishRotation(old, strategy)
		return result, nil
	})
	if err != nil {
		return "", connector.Identity{}, err
	}
	return marshalRefresh(result, IdentityFromClaims(result.Claims))
}

func completedRotation(row, claim storage.RefreshToken, strategy *RefreshStrategy) bool {
	if strategy.RotationEnabled() {
		return row.Token != claim.Token && row.ObsoleteToken == claim.Token
	}
	return row.Token == claim.Token && row.LastUsed.After(claim.LastUsed)
}

// saveRotation stages updated provider data on the reserved row first. If
// syncing the offline session fails, a subsequent request can still read it.
func (rt *RefreshStore) saveRotation(ctx context.Context, claim storage.RefreshToken, ident connector.Identity) error {
	err := rt.storage.UpdateRefreshToken(ctx, claim.ID, func(old storage.RefreshToken) (storage.RefreshToken, error) {
		if !rt.ownsRotation(old, claim) {
			return old, errRotationLost
		}
		claims := ClaimsFromIdentity(ident)
		claims.UserID = old.Claims.UserID
		old.Claims = claims
		if len(ident.ConnectorData) > 0 {
			old.ConnectorData = ident.ConnectorData
		}
		return old, nil
	})
	if err != nil {
		return err
	}
	return rt.updateOfflineSession(ctx, &claim, ident, claim.Rotation.StartedAt)
}

func (rt *RefreshStore) releaseRotation(ctx context.Context, claim storage.RefreshToken, data []byte) {
	ctx, cancel := context.WithTimeout(ctx, rotationWriteTimeout)
	defer cancel()
	err := rt.storage.UpdateRefreshToken(ctx, claim.ID, func(old storage.RefreshToken) (storage.RefreshToken, error) {
		if !rt.ownsRotation(old, claim) {
			return old, errRotationLost
		}
		if len(data) > 0 {
			old.ConnectorData = data
		}
		old.Rotation = nil
		return old, nil
	})
	if err != nil && !errors.Is(err, errRotationLost) && !errors.Is(err, storage.ErrNotFound) {
		rt.logger.ErrorContext(ctx, "failed to release refresh rotation", "err", err)
	}
}

// updateOfflineSession records the refresh token's new last-used time, and any
// updated connector data, on the user's offline session.
func (rt *RefreshStore) updateOfflineSession(ctx context.Context, refresh *storage.RefreshToken, ident connector.Identity, lastUsed time.Time) error {
	offlineSessionUpdater := func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
		ref := old.Refresh[refresh.ClientID]
		if ref == nil || ref.ID != refresh.ID {
			return old, errors.New("refresh token invalid")
		}

		if refresh.Rotation != nil && !refresh.Rotation.Ready &&
			!rt.now().Before(refresh.Rotation.StartedAt.Add(rotationLease)) {
			return old, errRotationLost
		}
		if ref.LastUsed.After(lastUsed) {
			// A read-only reuse may see a timestamp rounded by the SQL
			// backend. Do not move the reference backwards.
			if len(ident.ConnectorData) > 0 {
				return old, errRotationLost
			}
			return old, nil
		}
		ref.LastUsed = lastUsed
		if len(ident.ConnectorData) > 0 {
			old.ConnectorData = ident.ConnectorData
		}

		rt.logger.DebugContext(ctx, "saved connector data", "user_id", ident.UserID, "connector_data_bytes", len(ident.ConnectorData))
		return old, nil
	}

	if err := rt.storage.UpdateOfflineSessions(ctx, refresh.Claims.UserID, refresh.ConnectorID, offlineSessionUpdater); err != nil {
		rt.logger.ErrorContext(ctx, "failed to update offline session", "err", err)
		return err
	}

	return nil
}

// RevokeClients deletes the refresh tokens issued to the named clients for the
// user/connector pair, in one pass over the offline session. Every other client's
// token is left alone, and so is a token issued under a session other than
// sessionID: it belongs to another browser of the same user. A token without a
// session is deleted. See RevokeAll for the unscoped variant.
func (rt *RefreshStore) RevokeClients(ctx context.Context, userID, connectorID, sessionID string, clientIDs []string) {
	if len(clientIDs) == 0 {
		return
	}

	revoking := make(map[string]struct{}, len(clientIDs))
	for _, id := range clientIDs {
		if id != "" {
			revoking[id] = struct{}{}
		}
	}

	rt.revoke(ctx, userID, connectorID, func(clientID string, ref *storage.RefreshTokenRef) bool {
		_, ok := revoking[clientID]
		return ok && (ref.SessionID == "" || ref.SessionID == sessionID)
	})
}

// RevokeAll deletes every refresh token for the user/connector pair. This is the
// administrative hammer, reached through the gRPC API when an operator terminates a
// user's sessions or deletes their identity — not something an ordinary RP-initiated
// logout does.
func (rt *RefreshStore) RevokeAll(ctx context.Context, userID, connectorID string) {
	rt.revoke(ctx, userID, connectorID, func(string, *storage.RefreshTokenRef) bool { return true })
}

// revoke deletes the refresh tokens whose references match the predicate and
// clears those references in the offline session, keeping the session object.
// Errors are logged but not returned: revocation is best-effort.
//
// To avoid a race where a token issued between the snapshot and the offline
// session update would have its reference wiped, we snapshot the token IDs,
// remove only those references (the updater sees the latest state, so a
// concurrently added reference survives), then delete the tokens.
func (rt *RefreshStore) revoke(ctx context.Context, userID, connectorID string, match func(clientID string, ref *storage.RefreshTokenRef) bool) {
	ctx, cancel := detachWrites(ctx)
	defer cancel()

	offlineSessions, err := rt.storage.GetOfflineSessions(ctx, userID, connectorID)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			rt.logger.ErrorContext(ctx, "failed to get offline sessions", "err", err)
		}
		return
	}

	tokenIDs := make(map[string]struct{}, len(offlineSessions.Refresh))
	for clientID, ref := range offlineSessions.Refresh {
		if match(clientID, ref) {
			tokenIDs[ref.ID] = struct{}{}
		}
	}

	if len(tokenIDs) == 0 {
		return
	}

	if err := rt.storage.UpdateOfflineSessions(ctx, userID, connectorID, func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
		for clientID, ref := range old.Refresh {
			if _, ok := tokenIDs[ref.ID]; ok {
				delete(old.Refresh, clientID)
			}
		}
		return old, nil
	}); err != nil {
		rt.logger.ErrorContext(ctx, "failed to update offline sessions", "err", err)
	}

	for id := range tokenIDs {
		if err := rt.storage.DeleteRefresh(ctx, id); err != nil && !errors.Is(err, storage.ErrNotFound) {
			rt.logger.ErrorContext(ctx, "failed to delete refresh token", "token_id", id, "err", err)
		}
	}
}
