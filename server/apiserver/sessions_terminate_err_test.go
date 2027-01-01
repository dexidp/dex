package apiserver

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

type failingDeleteSessionStorage struct {
	storage.Storage
	failID string
	err    error
}

func (f failingDeleteSessionStorage) DeleteAuthSession(ctx context.Context, id string) error {
	if id == f.failID {
		return f.err
	}
	return f.Storage.DeleteAuthSession(ctx, id)
}

func TestTerminateSessionsPropagatesDeleteErrors(t *testing.T) {
	t.Setenv("DEX_"+strings.ToUpper(featureflags.APISessionsIdentitiesCRUD.Name), "true")

	logger := slog.New(slog.DiscardHandler)
	base := memory.New(logger)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, base.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      "u1",
		ConnectorID: "ldap",
		Claims:      storage.Claims{Email: "jane@example.com"},
	}))
	for _, id := range []string{"s-fail", "s-ok", "s-gone"} {
		require.NoError(t, base.CreateAuthSession(ctx, storage.AuthSession{
			ID:             id,
			UserID:         "u1",
			ConnectorID:    "ldap",
			CreatedAt:      now,
			LastActivity:   now,
			AbsoluteExpiry: now.Add(time.Hour),
			IdleExpiry:     now.Add(time.Hour),
		}))
	}

	t.Run("delete_user_identity_aborts_on_real_error", func(t *testing.T) {
		boom := errors.New("db unavailable")
		wrapped := failingDeleteSessionStorage{Storage: base, failID: "s-fail", err: boom}
		client := newAPI(t, wrapped, logger)
		defer client.Close()

		_, err := client.DeleteUserIdentity(ctx, &api.DeleteUserIdentityReq{
			UserId:      "u1",
			ConnectorId: "ldap",
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "purge auth sessions")

		// Remaining deletable sessions were still cleaned up, and the identity itself was not purged.
		_, err = base.GetAuthSession(ctx, "s-fail")
		require.NoError(t, err)
		_, err = base.GetAuthSession(ctx, "s-ok")
		require.ErrorIs(t, err, storage.ErrNotFound)
		_, err = base.GetUserIdentity(ctx, "u1", "ldap")
		require.NoError(t, err)
	})

	t.Run("not_found_during_batch_terminate_is_ignored", func(t *testing.T) {
		require.NoError(t, base.CreateAuthSession(ctx, storage.AuthSession{
			ID:             "s-ok-2",
			UserID:         "u1",
			ConnectorID:    "ldap",
			CreatedAt:      now,
			LastActivity:   now,
			AbsoluteExpiry: now.Add(time.Hour),
			IdleExpiry:     now.Add(time.Hour),
		}))
		wrapped := failingDeleteSessionStorage{Storage: base, failID: "s-gone", err: storage.ErrNotFound}
		client := newAPI(t, wrapped, logger)
		defer client.Close()

		resp, err := client.TerminateSessionsByUser(ctx, &api.TerminateSessionsByUserReq{UserId: "u1"})
		require.NoError(t, err)
		// s-fail and s-ok-2 deleted; s-gone returned ErrNotFound so it is not counted.
		require.EqualValues(t, 2, resp.SessionsTerminated)
	})
}
