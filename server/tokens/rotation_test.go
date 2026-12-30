package tokens

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/internal"
)

// A provider response received after cancellation must be saved without
// spending the client's refresh token or extending its reuse window.
func TestCanceledRotationKeepsClientToken(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"unchanged", nil}, {"rotated", []byte("updated")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, store := newTestStore(t)
			last := time.Now().Add(-time.Minute)
			seedRefreshToken(t, store, last)
			policy := NewRefreshStrategy(true, 0, 0, 0, nil)
			before, err := store.GetRefresh(t.Context(), "r1")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := &internal.RefreshToken{RefreshId: before.ID, Token: before.Token}
			raw, _, err := rt.Rotate(ctx, &before, req, policy, func(c context.Context) (connector.Identity, error) {
				cancel()
				return connector.Identity{UserID: "u1", ConnectorData: tc.data}, c.Err()
			})
			after, readErr := store.GetRefresh(t.Context(), before.ID)
			require.NoError(t, readErr)
			require.True(t, before.Token == after.Token, "the unissued replacement must not become current")
			require.Equal(t, before.ObsoleteToken, after.ObsoleteToken)
			require.Equal(t, last, after.LastUsed)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, raw)
			offline, err := store.GetOfflineSessions(t.Context(), "u1", "mock")
			require.NoError(t, err)
			require.Equal(t, tc.data, offline.ConnectorData)
		})
	}
}

// A second store shares only storage with the first. A failed resolution must
// never undo a token already returned to the second caller.
func TestConcurrentRotationWaitsForProvider(t *testing.T) {
	for _, tc := range []struct {
		name             string
		fail, disconnect bool
	}{
		{"success", false, false}, {"failure", true, false}, {"disconnect", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt, store := newTestStore(t)
				peer := NewRefreshStore(store, time.Now, slog.New(slog.DiscardHandler))
				seedRefreshToken(t, store, time.Now().Add(-time.Minute))
				policy := NewRefreshStrategy(true, 0, 0, 3*time.Second, nil)
				before, err := store.GetRefresh(t.Context(), "r1")
				require.NoError(t, err)
				req := &internal.RefreshToken{RefreshId: before.ID, Token: before.Token}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				var first, retry string
				var firstErr, retryErr error
				var got connector.Identity
				go func() {
					first, _, firstErr = rt.Rotate(ctx, &before, req, policy, func(context.Context) (connector.Identity, error) {
						<-release
						if tc.fail {
							return connector.Identity{}, errors.New("provider unavailable")
						}
						return connector.Identity{UserID: "u1", Groups: []string{"current"}}, nil
					})
				}()
				synctest.Wait()
				retryDone := make(chan struct{})
				go func() {
					defer close(retryDone)
					retry, got, retryErr = peer.Rotate(t.Context(), &before, req, policy, func(context.Context) (connector.Identity, error) {
						return connector.Identity{}, errors.New("unexpected second provider call")
					})
				}()
				synctest.Wait()
				early := retry != "" || retryErr != nil
				if tc.disconnect {
					cancel()
				}
				close(release)
				<-retryDone
				synctest.Wait()
				require.False(t, early, "the second request returned before the provider")
				if tc.fail {
					require.Error(t, firstErr)
					require.Error(t, retryErr)
					require.Empty(t, retry)
					return
				}
				require.NoError(t, retryErr)
				require.NotEmpty(t, retry)
				require.Equal(t, []string{"current"}, got.Groups)
				if tc.disconnect {
					require.ErrorIs(t, firstErr, context.Canceled)
					require.Empty(t, first)
				} else {
					require.NoError(t, firstErr)
					require.Equal(t, first, retry)
				}
				var token internal.RefreshToken
				require.NoError(t, internal.Unmarshal(retry, &token))
				after, err := store.GetRefresh(t.Context(), before.ID)
				require.NoError(t, err)
				require.Equal(t, token.Token, after.Token)
			})
		})
	}
}
