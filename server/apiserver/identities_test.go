package apiserver

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/server/useridentity"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

// The GDPR purge cascades over several stores with no transaction across them,
// so the one step that fails for a predictable reason has to be settled before
// anything is destroyed. A password that comes from the config file cannot be
// deleted through the API: reaching it halfway through leaves the user signed
// out everywhere and their account still standing, with no way to finish.
func TestPurgeRefusesBeforeTouchingAnythingWhenThePasswordIsConfigBacked(t *testing.T) {
	t.Setenv("DEX_"+strings.ToUpper(featureflags.APISessionsIdentitiesCRUD.Name), "true")

	const userID, connID, sessionID = "u1", "local", "s1"

	tests := []struct {
		name        string
		email       string
		staticEmail string
		wantRefused bool
	}{
		{
			name:        "config-backed password",
			email:       "jane@example.com",
			staticEmail: "jane@example.com",
			wantRefused: true,
		},
		{
			// The same address in a different case is the same account to dex,
			// so it has to be the same answer here.
			name:        "config-backed password, different case",
			email:       "Jane@Example.com",
			staticEmail: "jane@example.com",
			wantRefused: true,
		},
		{
			name:        "password lives in storage",
			email:       "jane@example.com",
			staticEmail: "someone-else@example.com",
			wantRefused: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			logger := newLogger(t)

			// Wrapped the way serve.go wraps it. Nesting is the whole difficulty:
			// the wrappers embed Storage as an interface, so a check that only
			// works when the password wrapper is outermost passes here and does
			// nothing in a real dex.
			var s storage.Storage = memory.New(logger)
			s = storage.WithStaticClients(s, nil)
			s = storage.WithStaticPasswords(s, []storage.Password{{
				Email: tc.staticEmail, UserID: "static-user", Hash: []byte("hash"),
			}}, logger)
			s = storage.WithStaticConnectors(s, nil)

			require.NoError(t, s.CreateUserIdentity(ctx, storage.UserIdentity{
				UserID: userID, ConnectorID: connID,
				Claims:    storage.Claims{UserID: userID, Email: tc.email},
				CreatedAt: time.Now(), LastLogin: time.Now(),
			}))
			require.NoError(t, s.CreateAuthSession(ctx, storage.AuthSession{
				ID: sessionID, Secret: "session-secret",
				UserID: userID, ConnectorID: connID,
				CreatedAt: time.Now(), LastActivity: time.Now(),
			}))

			d := NewAPI(s, logger, "test", nil, nil, nil, nil, nil)
			_, err := d.DeleteUserIdentity(ctx, &api.DeleteUserIdentityReq{
				UserId: userID, ConnectorId: connID,
			})

			if !tc.wantRefused {
				require.NoError(t, err)
				_, err = s.GetAuthSession(ctx, sessionID)
				require.ErrorIs(t, err, storage.ErrNotFound, "a purge that succeeds takes the sessions with it")
				return
			}

			require.Error(t, err)
			message := err.Error()

			// Asserted before the wording, because this is the actual defect:
			// the cascade must never have started.
			_, err = s.GetAuthSession(ctx, sessionID)
			require.NoError(t, err, "the session was ended by a purge that could not finish")
			_, err = s.GetUserIdentity(ctx, userID, connID)
			require.NoError(t, err, "the identity was deleted by a purge that could not finish")

			// And the caller has to be told what to do about it, not handed the
			// storage layer's own words.
			require.Contains(t, message, "configuration file")
			require.Contains(t, message, "Nothing was deleted")
		})
	}
}

// Passwords belong to the local connector, so purging an identity from another
// connector must ignore a password that only shares its email.
func TestPurgeLeavesTheLocalPasswordOfAnotherConnectorsIdentity(t *testing.T) {
	t.Setenv("DEX_"+strings.ToUpper(featureflags.APISessionsIdentitiesCRUD.Name), "true")

	const userID, connID, email = "u1", "github", "jane@example.com"
	password := storage.Password{Email: email, UserID: "local-user", Hash: []byte("hash")}

	for _, static := range []bool{true, false} {
		t.Run(fmt.Sprintf("static=%t", static), func(t *testing.T) {
			ctx := t.Context()
			logger := newLogger(t)

			var s storage.Storage = memory.New(logger)
			if static {
				s = storage.WithStaticPasswords(s, []storage.Password{password}, logger)
			} else {
				require.NoError(t, s.CreatePassword(ctx, password))
			}
			require.NoError(t, s.CreateUserIdentity(ctx, storage.UserIdentity{
				UserID: userID, ConnectorID: connID,
				Claims:    storage.Claims{UserID: userID, Email: email},
				CreatedAt: time.Now(), LastLogin: time.Now(),
			}))

			d := NewAPI(s, logger, "test", nil, nil, nil, nil, nil)
			_, err := d.DeleteUserIdentity(ctx, &api.DeleteUserIdentityReq{
				UserId: userID, ConnectorId: connID,
			})
			require.NoError(t, err)

			_, err = s.GetUserIdentity(ctx, userID, connID)
			require.ErrorIs(t, err, storage.ErrNotFound)
			_, err = s.GetPassword(ctx, email)
			require.NoError(t, err, "the purge deleted the local user's password")
		})
	}
}

func TestUserIdentityLock(t *testing.T) {
	t.Setenv("DEX_API_SESSIONS_IDENTITIES_CRUD", "true")

	ctx := t.Context()
	logger := newLogger(t)
	s := memory.New(logger)
	client := newAPI(t, s, logger)
	defer client.Close()

	const userID, connID = "u1", "ldap"
	require.NoError(t, s.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      userID,
		ConnectorID: connID,
		Claims:      storage.Claims{Email: "jane@example.com"},
	}))

	// checkLock is what the login paths call.
	checkLock := func() error {
		return useridentity.CheckLock(ctx, s, logger, time.Now, userID, connID)
	}
	until := time.Now().Add(time.Hour).Unix()

	lock, err := client.LockUserIdentity(ctx, &api.LockUserIdentityReq{UserId: userID, ConnectorId: connID, BlockedUntil: until})
	require.NoError(t, err)
	require.False(t, lock.NotFound)

	var locked *useridentity.LockedError
	require.ErrorAs(t, checkLock(), &locked)
	require.Equal(t, until, locked.Until.Unix())

	for name, req := range map[string]*api.LockUserIdentityReq{
		"no user":      {ConnectorId: connID, BlockedUntil: until},
		"no connector": {UserId: userID, BlockedUntil: until},
		"no time":      {UserId: userID, ConnectorId: connID},
		"past time":    {UserId: userID, ConnectorId: connID, BlockedUntil: time.Now().Add(-time.Minute).Unix()},
		"milliseconds": {UserId: userID, ConnectorId: connID, BlockedUntil: time.Now().Add(time.Hour).UnixMilli()},
	} {
		_, err := client.LockUserIdentity(ctx, req)
		require.Error(t, err, name)
	}
	require.Error(t, checkLock(), "a refused request must not remove the lock")

	// The second call finds no lock and still succeeds.
	for range 2 {
		unlock, err := client.UnlockUserIdentity(ctx, &api.UnlockUserIdentityReq{UserId: userID, ConnectorId: connID})
		require.NoError(t, err)
		require.False(t, unlock.NotFound)
		require.NoError(t, checkLock())
	}

	_, err = client.UnlockUserIdentity(ctx, &api.UnlockUserIdentityReq{ConnectorId: connID})
	require.Error(t, err)
	_, err = client.UnlockUserIdentity(ctx, &api.UnlockUserIdentityReq{UserId: userID})
	require.Error(t, err)

	stored, err := s.GetUserIdentity(ctx, userID, connID)
	require.NoError(t, err)
	require.Equal(t, "jane@example.com", stored.Claims.Email)

	lock, err = client.LockUserIdentity(ctx, &api.LockUserIdentityReq{UserId: "nobody", ConnectorId: connID, BlockedUntil: until})
	require.NoError(t, err)
	require.True(t, lock.NotFound)
	unlock, err := client.UnlockUserIdentity(ctx, &api.UnlockUserIdentityReq{UserId: "nobody", ConnectorId: connID})
	require.NoError(t, err)
	require.True(t, unlock.NotFound)
}
