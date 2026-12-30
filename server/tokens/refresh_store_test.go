package tokens

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func newTestStore(t *testing.T) (*RefreshStore, storage.Storage) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	store := memory.New(logger)
	return NewRefreshStore(store, time.Now, logger), store
}

func TestRefreshStoreCreate(t *testing.T) {
	ctx := context.Background()
	rt, store := newTestStore(t)
	auth := testAuthorization()

	first, err := rt.Create(ctx, auth)
	require.NoError(t, err)
	var firstTok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(first, &firstTok))

	stored, err := store.GetRefresh(ctx, firstTok.RefreshId)
	require.NoError(t, err)
	require.Equal(t, "client-1", stored.ClientID)
	require.Equal(t, auth.ConnectorData, stored.ConnectorData)

	sess, err := store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.Contains(t, sess.Refresh, "client-1")

	// A second create for the same client replaces the old token.
	second, err := rt.Create(ctx, auth)
	require.NoError(t, err)
	var secondTok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(second, &secondTok))
	require.NotEqual(t, firstTok.RefreshId, secondTok.RefreshId)

	_, err = store.GetRefresh(ctx, firstTok.RefreshId)
	require.ErrorIs(t, err, storage.ErrNotFound)

	sess, err = store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.Equal(t, secondTok.RefreshId, sess.Refresh["client-1"].ID)
}

func TestRefreshStoreRotate(t *testing.T) {
	ctx := context.Background()
	rt, store := newTestStore(t)

	require.NoError(t, store.CreateRefresh(ctx, storage.RefreshToken{
		ID: "r1", Token: "t1", ClientID: "client-1", ConnectorID: "mock",
		Claims: storage.Claims{UserID: "u1", Username: "alice"}, CreatedAt: time.Now(), LastUsed: time.Now(),
	}))
	require.NoError(t, store.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "u1", ConnID: "mock",
		Refresh: map[string]*storage.RefreshTokenRef{"client-1": {ID: "r1", ClientID: "client-1"}},
	}))
	stored, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)

	strategy := NewRefreshStrategy(true, 0, 0, 0, nil) // rotation on, no reuse
	ident := connector.Identity{UserID: "u1", Username: "bob", Email: "bob@example.com"}
	freshIdentity := func(context.Context) (connector.Identity, error) { return ident, nil }

	raw, gotIdent, err := rt.Rotate(ctx, &stored, &internal.RefreshToken{RefreshId: "r1", Token: "t1"}, strategy, freshIdentity)
	require.NoError(t, err)
	require.Equal(t, ident, gotIdent)

	var newTok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &newTok))
	require.Equal(t, "r1", newTok.RefreshId)
	require.NotEqual(t, "t1", newTok.Token, "token should have rotated")

	after, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, newTok.Token, after.Token)
	require.Equal(t, "t1", after.ObsoleteToken)
	require.Equal(t, "bob", after.Claims.Username, "claims refreshed from the identity")

	// Claiming with a token that is neither current nor obsolete is rejected.
	_, _, err = rt.Rotate(ctx, &after, &internal.RefreshToken{RefreshId: "r1", Token: "wrong"}, strategy, freshIdentity)
	require.Error(t, err)
}

func TestRefreshStoreRevoke(t *testing.T) {
	ctx := context.Background()
	rt, store := newTestStore(t)

	for _, tc := range []struct{ id, client string }{{"r1", "c1"}, {"r2", "c2"}} {
		require.NoError(t, store.CreateRefresh(ctx, storage.RefreshToken{
			ID: tc.id, ClientID: tc.client, ConnectorID: "mock", Claims: storage.Claims{UserID: "u1"},
		}))
	}
	require.NoError(t, store.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "u1", ConnID: "mock", ConnectorData: []byte("cd"),
		Refresh: map[string]*storage.RefreshTokenRef{
			"c1": {ID: "r1", ClientID: "c1"},
			"c2": {ID: "r2", ClientID: "c2"},
		},
	}))

	// RevokeClients is scoped to the named clients and leaves the rest of the user's
	// tokens alone.
	rt.RevokeClients(ctx, "u1", "mock", "", []string{"c1", "unknown"})

	_, err := store.GetRefresh(ctx, "r1")
	require.ErrorIs(t, err, storage.ErrNotFound)
	_, err = store.GetRefresh(ctx, "r2")
	require.NoError(t, err)

	sess, err := store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.NotContains(t, sess.Refresh, "c1")
	require.Contains(t, sess.Refresh, "c2")

	// RevokeAll is the unscoped variant. The offline session survives with its refs
	// cleared and its connector data intact.
	rt.RevokeAll(ctx, "u1", "mock")

	_, err = store.GetRefresh(ctx, "r2")
	require.ErrorIs(t, err, storage.ErrNotFound)

	sess, err = store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.Empty(t, sess.Refresh)
	require.Equal(t, []byte("cd"), sess.ConnectorData)
}

// A client's token is deleted only with the session it was issued under. A token
// without a session goes with any of them.
func TestRefreshStoreRevokeClientsSession(t *testing.T) {
	tests := []struct {
		name         string
		tokenSession string
		wantRevoked  bool
	}{
		{name: "same session", tokenSession: "laptop", wantRevoked: true},
		{name: "another session", tokenSession: "phone", wantRevoked: false},
		{name: "no session", tokenSession: "", wantRevoked: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, store := newTestStore(t)
			auth := testAuthorization()
			auth.SessionID = tc.tokenSession
			raw, err := rt.Create(ctx, auth)
			require.NoError(t, err)
			var token internal.RefreshToken
			require.NoError(t, internal.Unmarshal(raw, &token))

			rt.RevokeClients(ctx, "u1", "mock", "laptop", []string{"client-1"})

			_, err = store.GetRefresh(ctx, token.RefreshId)
			session, sessionErr := store.GetOfflineSessions(ctx, "u1", "mock")
			require.NoError(t, sessionErr)
			if tc.wantRevoked {
				require.ErrorIs(t, err, storage.ErrNotFound)
				require.Empty(t, session.Refresh)
				return
			}
			require.NoError(t, err)
			require.Contains(t, session.Refresh, "client-1")
		})
	}
}

// seedRefreshToken stores a refresh token and its offline session with the
// given last-used time, aged past the reuse window by the caller.
func seedRefreshToken(t *testing.T, store storage.Storage, lastUsed time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.CreateRefresh(ctx, storage.RefreshToken{
		ID: "r1", Token: "t1", ObsoleteToken: "t0", ClientID: "client-1", ConnectorID: "mock",
		Claims: storage.Claims{UserID: "u1", Username: "alice", Groups: []string{"kept", "removed"}}, CreatedAt: lastUsed, LastUsed: lastUsed,
	}))
	require.NoError(t, store.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "u1", ConnID: "mock",
		Refresh: map[string]*storage.RefreshTokenRef{"client-1": {ID: "r1", ClientID: "client-1"}},
	}))
}

// blockingStorage parks the second UpdateRefreshToken call, when the first
// rotation saves its identity. Every other call passes through.
type blockingStorage struct {
	storage.Storage
	inGap   chan struct{}
	release chan struct{}
	updates atomic.Int32
}

// waitInGap waits until a rotation is parked between its claim and finalize.
func (b *blockingStorage) waitInGap(t *testing.T) {
	t.Helper()
	select {
	case <-b.inGap:
	case <-time.After(5 * time.Second):
		t.Fatal("rotation never reached the gap between claim and finalize")
	}
}

func (b *blockingStorage) UpdateRefreshToken(ctx context.Context, id string, updater func(r storage.RefreshToken) (storage.RefreshToken, error)) error {
	if b.updates.Add(1) == 2 {
		close(b.inGap)
		<-b.release
	}
	return b.Storage.UpdateRefreshToken(ctx, id, updater)
}

// failingFinalizeStorage fails the second UpdateRefreshToken call, the finalize
// of the first rotation, once.
type failingFinalizeStorage struct {
	storage.Storage
	failNow atomic.Bool
	updates atomic.Int32
}

func (f *failingFinalizeStorage) UpdateRefreshToken(ctx context.Context, id string, updater func(r storage.RefreshToken) (storage.RefreshToken, error)) error {
	if f.updates.Add(1) == 2 && f.failNow.CompareAndSwap(true, false) {
		return errors.New("injected finalize failure")
	}
	return f.Storage.UpdateRefreshToken(ctx, id, updater)
}

// failingOfflineSessionStorage fails the next UpdateOfflineSessions call once
// and counts UpdateRefreshToken calls.
type failingOfflineSessionStorage struct {
	storage.Storage
	failNow atomic.Bool
	updates atomic.Int32
}

func (f *failingOfflineSessionStorage) UpdateRefreshToken(ctx context.Context, id string, updater func(r storage.RefreshToken) (storage.RefreshToken, error)) error {
	f.updates.Add(1)
	return f.Storage.UpdateRefreshToken(ctx, id, updater)
}

func (f *failingOfflineSessionStorage) UpdateOfflineSessions(ctx context.Context, userID, connID string, updater func(s storage.OfflineSessions) (storage.OfflineSessions, error)) error {
	if f.failNow.CompareAndSwap(true, false) {
		return errors.New("injected offline session failure")
	}
	return f.Storage.UpdateOfflineSessions(ctx, userID, connID, updater)
}

func TestRefreshStoreRotateConcurrentRefreshReusesClaimedToken(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	blocked := &blockingStorage{
		Storage: memory.New(slog.New(slog.DiscardHandler)),
		inGap:   make(chan struct{}),
		release: make(chan struct{}),
	}
	rt := NewRefreshStore(blocked, clock, slog.New(slog.DiscardHandler))
	seedRefreshToken(t, blocked.Storage, now.Add(-31*time.Second))
	strategy := NewRefreshStrategy(true, 0, 0, 30*time.Second, clock)

	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := blocked.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	var winnerRaw string
	var winnerErr error
	winnerDone := make(chan struct{})
	go func() {
		defer close(winnerDone)
		winnerRaw, _, winnerErr = rt.Rotate(ctx, &stored, req, strategy, fresh)
	}()
	blocked.waitInGap(t)

	// A concurrent refresh can only return once the identity is final.
	var racerRaw string
	var racerErr error
	racerDone := make(chan struct{})
	go func() {
		defer close(racerDone)
		racerRaw, _, racerErr = rt.Rotate(ctx, &stored, req, strategy, fresh)
	}()

	close(blocked.release)
	<-winnerDone
	<-racerDone

	require.NoError(t, winnerErr)
	require.NoError(t, racerErr)
	var winnerTok, racerTok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(winnerRaw, &winnerTok))
	require.NoError(t, internal.Unmarshal(racerRaw, &racerTok))
	require.NotEqual(t, "t1", winnerTok.Token, "token should have rotated")
	require.Equal(t, winnerTok.Token, racerTok.Token, "concurrent refresh must receive the same new token")
	require.Equal(t, int32(1), resolves.Load(), "the connector must be resolved once")
}

func TestRefreshStoreRotateConcurrentRefreshWithoutReuseWindow(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	blocked := &blockingStorage{
		Storage: memory.New(slog.New(slog.DiscardHandler)),
		inGap:   make(chan struct{}),
		release: make(chan struct{}),
	}
	rt := NewRefreshStore(blocked, clock, slog.New(slog.DiscardHandler))
	seedRefreshToken(t, blocked.Storage, now.Add(-31*time.Second))
	strategy := NewRefreshStrategy(true, 0, 0, 0, clock)

	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := blocked.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	var winnerErr error
	winnerDone := make(chan struct{})
	go func() {
		defer close(winnerDone)
		_, _, winnerErr = rt.Rotate(ctx, &stored, req, strategy, fresh)
	}()
	blocked.waitInGap(t)

	// Without a reuse window, a concurrent caller cannot join the rotation.
	_, _, racerErr := rt.Rotate(ctx, &stored, req, strategy, fresh)

	close(blocked.release)
	<-winnerDone

	require.NoError(t, winnerErr)
	require.Error(t, racerErr, "without a reuse window the concurrent refresh must be denied")
	require.Equal(t, int32(1), resolves.Load(), "only the winner resolves the connector")
}

func TestRefreshStoreRotateResolveFailureUndoesClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	store := memory.New(slog.New(slog.DiscardHandler))
	rt := NewRefreshStore(store, clock, slog.New(slog.DiscardHandler))
	aged := now.Add(-31 * time.Second)
	seedRefreshToken(t, store, aged)
	strategy := NewRefreshStrategy(true, 0, 0, 30*time.Second, clock)

	resolveErr := errors.New("user deleted")
	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		if resolveErr != nil {
			return connector.Identity{}, resolveErr
		}
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	_, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.ErrorIs(t, err, resolveErr)

	after, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token, "a failed rotation must restore the token")
	require.Equal(t, "t0", after.ObsoleteToken, "a failed rotation must restore the obsolete token")
	require.Equal(t, aged, after.LastUsed, "a failed rotation must restore last-used")

	// The undo closed the reuse window, so a retry rotates again and fails
	// while the user is still gone instead of minting from stale claims.
	_, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.ErrorIs(t, err, resolveErr)

	resolveErr = nil
	raw, ident, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	require.Equal(t, "bob", ident.Username)

	var tok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &tok))
	require.NotEqual(t, "t1", tok.Token)

	after, err = store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, tok.Token, after.Token)
	require.Equal(t, "t1", after.ObsoleteToken)
	require.Equal(t, "bob", after.Claims.Username)
	require.Equal(t, int32(3), resolves.Load())
}

func TestRefreshStoreRotateFinalizeFailureUndoesClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	failing := &failingFinalizeStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
	failing.failNow.Store(true)
	rt := NewRefreshStore(failing, clock, slog.New(slog.DiscardHandler))
	aged := now.Add(-31 * time.Second)
	seedRefreshToken(t, failing.Storage, aged)
	strategy := NewRefreshStrategy(true, 0, 0, 30*time.Second, clock)

	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	_, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.Error(t, err, "the injected finalize failure must fail the grant")

	after, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token, "a failed finalize must restore the token")
	require.Equal(t, "t0", after.ObsoleteToken, "a failed finalize must restore the obsolete token")
	require.Equal(t, aged, after.LastUsed, "a failed finalize must restore last-used")

	// Within the window the retry would have taken the reuse path had the claim
	// stood; with it undone the retry re-rotates.
	now = now.Add(time.Second)
	raw, _, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	var tok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &tok))
	require.NotEqual(t, "t1", tok.Token, "in-window retry must re-rotate, not reuse the un-rotated token")

	after, err = failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "bob", after.Claims.Username)
	require.Equal(t, int32(2), resolves.Load())
}

func TestRefreshStoreRotateOfflineSessionFailureUndoesClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	failing := &failingOfflineSessionStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
	failing.failNow.Store(true)
	rt := NewRefreshStore(failing, clock, slog.New(slog.DiscardHandler))
	aged := now.Add(-31 * time.Second)
	seedRefreshToken(t, failing.Storage, aged)
	strategy := NewRefreshStrategy(true, 0, 0, 0, clock)

	fresh := func(context.Context) (connector.Identity, error) {
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	raw, _, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.Error(t, err, "the injected offline session failure must fail the grant")
	require.Empty(t, raw)

	after, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token, "a failed offline session update must restore the token")
	require.Equal(t, "t0", after.ObsoleteToken, "a failed offline session update must restore the obsolete token")
	require.Equal(t, aged, after.LastUsed, "a failed offline session update must restore last-used")

	// With reuse disabled the retry only succeeds if the claim was undone.
	raw, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err, "retry with the original token must succeed")
	var tok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &tok))
	require.NotEqual(t, "t1", tok.Token)
}

func TestRefreshStoreRotateOfflineSessionFailureOnReusePathLeavesRow(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	failing := &failingOfflineSessionStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
	rt := NewRefreshStore(failing, clock, slog.New(slog.DiscardHandler))
	seedRefreshToken(t, failing.Storage, now.Add(-31*time.Second))
	strategy := NewRefreshStrategy(true, 0, 0, 30*time.Second, clock)

	fresh := func(context.Context) (connector.Identity, error) {
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	raw, _, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	var rotated internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &rotated))

	before, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, rotated.Token, before.Token)
	require.Equal(t, "t1", before.ObsoleteToken)

	// Within the window the obsolete token takes the reuse path, which mints
	// nothing. A failed offline session update there must not roll back the
	// rotated token the client already holds.
	failing.failNow.Store(true)
	failing.updates.Store(0)
	now = now.Add(time.Second)
	_, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.Error(t, err, "the injected offline session failure must fail the grant")

	after, err := failing.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, before.Token, after.Token, "reuse path must leave the rotated token in place")
	require.Equal(t, before.ObsoleteToken, after.ObsoleteToken, "reuse path must leave the obsolete token in place")
	require.Equal(t, before.LastUsed, after.LastUsed, "reuse path must leave last-used in place")
	require.Equal(t, int32(1), failing.updates.Load(), "reuse path must write the claim only, no undo")
}

func TestRefreshStoreRotateReuseWindowSkipsConnector(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	store := memory.New(slog.New(slog.DiscardHandler))
	rt := NewRefreshStore(store, clock, slog.New(slog.DiscardHandler))
	seedRefreshToken(t, store, now.Add(-31*time.Second))
	strategy := NewRefreshStrategy(true, 0, 0, 30*time.Second, clock)

	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		return connector.Identity{UserID: "u1", Username: "bob", Groups: []string{"kept"}, ConnectorData: []byte("cd")}, nil
	}

	stored, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	raw, _, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	var rotated internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &rotated))

	// Within the window the obsolete token redeems the rotated one without
	// consulting the connector, so the retry works even if the user is gone,
	// while still returning the refreshed claims rather than the pre-rotation snapshot.
	now = now.Add(time.Second)
	retried, retriedIdent, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	var redeemed internal.RefreshToken
	require.NoError(t, internal.Unmarshal(retried, &redeemed))
	require.Equal(t, rotated.Token, redeemed.Token, "obsolete token did not redeem the rotated one")
	require.Equal(t, "bob", retriedIdent.Username, "reused refresh must return the refreshed username")
	require.Equal(t, []string{"kept"}, retriedIdent.Groups, "reused refresh must return the refreshed groups")
	require.Equal(t, int32(1), resolves.Load())

	// The refreshed identity's connector data lands on the offline session.
	sess, err := store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.Equal(t, []byte("cd"), sess.ConnectorData)
}

func TestRefreshStoreRotateDisabledRotationReuseReturnsRefreshedClaims(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	store := memory.New(slog.New(slog.DiscardHandler))
	rt := NewRefreshStore(store, clock, slog.New(slog.DiscardHandler))
	seedRefreshToken(t, store, now.Add(-31*time.Second))
	strategy := NewRefreshStrategy(false, 0, 0, 30*time.Second, clock)

	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		return connector.Identity{UserID: "u1", Username: "bob", Groups: []string{"kept"}}, nil
	}

	// Both calls receive the pre-refresh snapshot, simulating a concurrent
	// request that read the token before the first refresh finalized.
	stored, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	_, firstIdent, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	require.Equal(t, "bob", firstIdent.Username)
	require.Equal(t, []string{"kept"}, firstIdent.Groups)

	now = now.Add(time.Second)
	raw, reusedIdent, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)

	var tok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &tok))
	require.Equal(t, "t1", tok.Token)
	require.Equal(t, "bob", reusedIdent.Username, "reused refresh must return the refreshed username")
	require.Equal(t, []string{"kept"}, reusedIdent.Groups, "reused refresh must return the refreshed groups")
	require.Equal(t, int32(1), resolves.Load())
}

func TestRefreshStoreRotateDisabledRotationRefreshesClaims(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	store := memory.New(slog.New(slog.DiscardHandler))
	rt := NewRefreshStore(store, clock, slog.New(slog.DiscardHandler))
	aged := now.Add(-31 * time.Second)
	seedRefreshToken(t, store, aged)
	strategy := NewRefreshStrategy(false, 0, 0, 30*time.Second, clock)

	resolveErr := errors.New("user deleted")
	var resolves atomic.Int32
	fresh := func(context.Context) (connector.Identity, error) {
		resolves.Add(1)
		if resolveErr != nil {
			return connector.Identity{}, resolveErr
		}
		return connector.Identity{UserID: "u1", Username: "bob"}, nil
	}

	stored, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	req := &internal.RefreshToken{RefreshId: "r1", Token: "t1"}

	// A failed resolution undoes the in-place claim: last-used is restored and
	// the token row is untouched.
	_, _, err = rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.ErrorIs(t, err, resolveErr)
	after, err := store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token)
	require.Equal(t, "t0", after.ObsoleteToken)
	require.Equal(t, aged, after.LastUsed)

	resolveErr = nil
	raw, ident, err := rt.Rotate(ctx, &stored, req, strategy, fresh)
	require.NoError(t, err)
	require.Equal(t, "bob", ident.Username)

	// No rotation: the same token is returned, with refreshed claims.
	var tok internal.RefreshToken
	require.NoError(t, internal.Unmarshal(raw, &tok))
	require.Equal(t, "t1", tok.Token)
	after, err = store.GetRefresh(ctx, "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token)
	require.Equal(t, "bob", after.Claims.Username)
	require.Equal(t, int32(2), resolves.Load())
}

func TestRefreshStoreUpdateOfflineSessionAfterRevoke(t *testing.T) {
	ctx := context.Background()
	rt, store := newTestStore(t)

	stored := storage.RefreshToken{
		ID: "r1", Token: "t1", ClientID: "client-1", ConnectorID: "mock",
		Claims: storage.Claims{UserID: "u1", Username: "alice"}, CreatedAt: time.Now(), LastUsed: time.Now(),
	}
	require.NoError(t, store.CreateRefresh(ctx, stored))
	require.NoError(t, store.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "u1", ConnID: "mock",
		Refresh: map[string]*storage.RefreshTokenRef{"client-1": {ID: "r1", ClientID: "client-1"}},
	}))

	// The token is revoked after the caller loaded it, e.g. while a rotation is in flight.
	rt.RevokeClients(ctx, "u1", "mock", "", []string{"client-1"})

	var err error
	require.NotPanics(t, func() {
		err = rt.updateOfflineSession(ctx, &stored, connector.Identity{UserID: "u1"}, time.Now())
	})
	require.Error(t, err)
}

// contextStorage fails the writes whose context is done, as storages that pass
// the context to their database do.
type contextStorage struct {
	storage.Storage
}

func (s *contextStorage) UpdateRefreshToken(ctx context.Context, id string, updater func(r storage.RefreshToken) (storage.RefreshToken, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Storage.UpdateRefreshToken(ctx, id, updater)
}

func (s *contextStorage) UpdateOfflineSessions(ctx context.Context, userID, connID string, updater func(s storage.OfflineSessions) (storage.OfflineSessions, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Storage.UpdateOfflineSessions(ctx, userID, connID, updater)
}

// TestRefreshStoreRotateOutlivesCanceledRequest checks that a client that goes
// away while the connector refreshes does not lose the upstream refresh token
// the provider rotated: the connector call and the writes after it are not
// canceled with the request.
func TestRefreshStoreRotateOutlivesCanceledRequest(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := &contextStorage{Storage: memory.New(logger)}
	rt := NewRefreshStore(store, time.Now, logger)
	seedRefreshToken(t, store.Storage, time.Now().Add(-time.Hour))
	strategy := NewRefreshStrategy(true, 0, 0, 0, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fresh := func(ctx context.Context) (connector.Identity, error) {
		// The provider has rotated its refresh token; then the client hangs up.
		cancel()
		if err := ctx.Err(); err != nil {
			return connector.Identity{}, err
		}
		return connector.Identity{UserID: "u1", Username: "bob", ConnectorData: []byte("rotated")}, nil
	}

	stored, err := store.GetRefresh(t.Context(), "r1")
	require.NoError(t, err)
	_, _, err = rt.Rotate(ctx, &stored, &internal.RefreshToken{RefreshId: "r1", Token: "t1"}, strategy, fresh)
	require.ErrorIs(t, err, context.Canceled)

	offline, err := store.GetOfflineSessions(t.Context(), "u1", "mock")
	require.NoError(t, err)
	require.Equal(t, []byte("rotated"), offline.ConnectorData, "the rotated upstream token must be stored")
	after, err := store.GetRefresh(t.Context(), "r1")
	require.NoError(t, err)
	require.Equal(t, "bob", after.Claims.Username)
}

// TestRefreshStoreRotateBoundsIdentityResolution checks that the identity
// resolution, detached from the request, still ends.
func TestRefreshStoreRotateBoundsIdentityResolution(t *testing.T) {
	rt, store := newTestStore(t)
	rt.identityTimeout = 50 * time.Millisecond
	seedRefreshToken(t, store, time.Now().Add(-time.Hour))
	strategy := NewRefreshStrategy(true, 0, 0, 0, nil)

	fresh := func(ctx context.Context) (connector.Identity, error) {
		<-ctx.Done()
		return connector.Identity{}, ctx.Err()
	}

	stored, err := store.GetRefresh(t.Context(), "r1")
	require.NoError(t, err)
	start := time.Now()
	_, _, err = rt.Rotate(t.Context(), &stored, &internal.RefreshToken{RefreshId: "r1", Token: "t1"}, strategy, fresh)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)

	after, err := store.GetRefresh(t.Context(), "r1")
	require.NoError(t, err)
	require.Equal(t, "t1", after.Token, "the claim must be undone")
}

// Concurrent logins of one user with the same client must leave only the
// refresh token that the offline session points to.
func TestRefreshStoreCreateConcurrent(t *testing.T) {
	ctx := t.Context()
	rt, store := newTestStore(t)
	auth := Authorization{
		Client:      storage.Client{ID: "client"},
		ConnectorID: "conn",
		Claims:      storage.Claims{UserID: "user"},
	}
	_, err := rt.Create(ctx, auth)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, err := rt.Create(ctx, auth); err != nil {
				t.Errorf("create refresh token: %v", err)
			}
		})
	}
	wg.Wait()

	refreshTokens, err := store.ListRefreshTokens(ctx)
	require.NoError(t, err)
	require.Len(t, refreshTokens, 1)

	session, err := store.GetOfflineSessions(ctx, "user", "conn")
	require.NoError(t, err)
	require.Equal(t, refreshTokens[0].ID, session.Refresh["client"].ID)
}

// canceledRequestStorage cancels the request during one storage call. Like an
// HTTP client, it applies the write but reports the cancellation of its context.
type canceledRequestStorage struct {
	storage.Storage
	cancel context.CancelFunc
	during string
}

func (s *canceledRequestStorage) call(ctx context.Context, name string, write func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	if s.during == name {
		s.cancel()
	}
	return ctx.Err()
}

func (s *canceledRequestStorage) CreateRefresh(ctx context.Context, r storage.RefreshToken) error {
	return s.call(ctx, "CreateRefresh", func() error { return s.Storage.CreateRefresh(ctx, r) })
}

func (s *canceledRequestStorage) CreateOfflineSessions(ctx context.Context, o storage.OfflineSessions) error {
	return s.call(ctx, "CreateOfflineSessions", func() error { return s.Storage.CreateOfflineSessions(ctx, o) })
}

func (s *canceledRequestStorage) UpdateOfflineSessions(ctx context.Context, userID, connID string, updater func(storage.OfflineSessions) (storage.OfflineSessions, error)) error {
	return s.call(ctx, "UpdateOfflineSessions", func() error { return s.Storage.UpdateOfflineSessions(ctx, userID, connID, updater) })
}

func (s *canceledRequestStorage) DeleteRefresh(ctx context.Context, id string) error {
	return s.call(ctx, "DeleteRefresh", func() error { return s.Storage.DeleteRefresh(ctx, id) })
}

func TestRefreshStoreCreateWhenCanceled(t *testing.T) {
	for _, tc := range []struct {
		during   string
		existing bool // the user already has a token for the client
	}{
		{during: "CreateRefresh"},
		{during: "CreateOfflineSessions"},
		{during: "CreateRefresh", existing: true},
		{during: "UpdateOfflineSessions", existing: true},
		{during: "DeleteRefresh", existing: true},
	} {
		t.Run(fmt.Sprintf("%s existing=%t", tc.during, tc.existing), func(t *testing.T) {
			rt, store := newTestStore(t)
			if tc.existing {
				_, err := rt.Create(t.Context(), testAuthorization())
				require.NoError(t, err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rt.storage = &canceledRequestStorage{Storage: store, cancel: cancel, during: tc.during}
			raw, err := rt.Create(ctx, testAuthorization())
			require.NoError(t, err)
			require.Error(t, ctx.Err())
			var token internal.RefreshToken
			require.NoError(t, internal.Unmarshal(raw, &token))

			refreshTokens, err := store.ListRefreshTokens(t.Context())
			require.NoError(t, err)
			require.Len(t, refreshTokens, 1)
			require.Equal(t, token.RefreshId, refreshTokens[0].ID)
			session, err := store.GetOfflineSessions(t.Context(), "u1", "mock")
			require.NoError(t, err)
			require.Equal(t, token.RefreshId, session.Refresh["client-1"].ID)

			_, err = rt.Create(ctx, testAuthorization())
			require.ErrorIs(t, err, context.Canceled, "nothing is written for a request that is already canceled")
		})
	}
}

func TestRefreshStoreRevokeWhenCanceled(t *testing.T) {
	rt, store := newTestStore(t)
	_, err := rt.Create(t.Context(), testAuthorization())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt.storage = &canceledRequestStorage{Storage: store, cancel: cancel, during: "UpdateOfflineSessions"}
	rt.RevokeAll(ctx, "u1", "mock")
	require.Error(t, ctx.Err())

	refreshTokens, err := store.ListRefreshTokens(t.Context())
	require.NoError(t, err)
	require.Empty(t, refreshTokens)
}
