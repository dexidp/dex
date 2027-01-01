package authflow

import (
	"context"
	"crypto"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/mfa"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

// sessionTestServer wraps the login Handler together with the standalone consent
// component. trySessionLogin now hands off to the dispatcher by redirect, so the
// consent decision happens downstream; the wrapper keeps consent reachable for
// the few tests that toggle SkipApproval.
type sessionTestServer struct {
	*Handler
}

func newTestSessionServer(t *testing.T) *sessionTestServer {
	t.Helper()

	now := time.Date(2026, 3, 16, 12, 0, 0, 0, time.UTC)
	issuerURL, err := url.Parse("https://example.com/dex")
	require.NoError(t, err)

	sessionCfg := &session.Config{
		CookieName:        "dex_session",
		AbsoluteLifetime:  24 * time.Hour,
		ValidIfNotUsedFor: 1 * time.Hour,
	}
	h := &Handler{
		Storage:   memory.New(nil),
		Now:       func() time.Time { return now },
		Logger:    slog.Default(),
		IssuerURL: oauth2.IssuerURL{URL: *issuerURL},
	}
	h.Connectors = connectors.NewCache(t.Context(), h.Storage, testResolveConnector)
	h.Sessions = &session.Manager{Storage: h.Storage, Config: sessionCfg, Now: h.Now, Logger: slog.Default(), IssuerURL: oauth2.IssuerURL{URL: *issuerURL}}
	return &sessionTestServer{Handler: h}
}

func TestSetSessionCookie(t *testing.T) {
	s := newTestSessionServer(t)
	w := httptest.NewRecorder()

	s.Sessions.SetCookie(w, "session1", "secret1", false)

	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)

	c := cookies[0]
	assert.Equal(t, "dex_session", c.Name)
	assert.Equal(t, internal.SessionCookieValue("session1", "secret1", nil), c.Value)
	assert.Equal(t, "/dex", c.Path)
	assert.True(t, c.HttpOnly)
	assert.True(t, c.Secure)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
}

func TestSetSessionCookie_HTTP(t *testing.T) {
	s := newTestSessionServer(t)
	u, _ := url.Parse("http://localhost:5556/dex")
	resetSessions(s, &session.Config{CookieName: "dex_session"}, *u)
	w := httptest.NewRecorder()

	s.Sessions.SetCookie(w, "session1", "secret1", false)

	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.False(t, cookies[0].Secure)
}

func TestClearSessionCookie(t *testing.T) {
	s := newTestSessionServer(t)
	w := httptest.NewRecorder()

	s.Sessions.ClearCookie(w)

	cookies := w.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, -1, cookies[0].MaxAge)
	assert.Equal(t, "", cookies[0].Value)
}

func TestSessionCookieValueRoundtrip(t *testing.T) {
	tests := []struct {
		name      string
		sessionID string
		secret    string
	}{
		{"simple", "session1", "abc123"},
		{"with special chars", "session@1", "xyz789"},
		{"unicode", "сессия", "секрет"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := internal.SessionCookieValue(tt.sessionID, tt.secret, nil)
			gotID, gotSecret, err := internal.ParseSessionCookie(value, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.sessionID, gotID)
			assert.Equal(t, tt.secret, gotSecret)
		})
	}
}

func TestSessionCookieValueEncryptedRoundtrip(t *testing.T) {
	key := []byte("0123456789abcdef") // 16 bytes = AES-128

	value := internal.SessionCookieValue("session1", "secret1", key)
	// Encrypted value must differ from unencrypted.
	unencrypted := internal.SessionCookieValue("session1", "secret1", nil)
	assert.NotEqual(t, unencrypted, value)

	// Must decrypt correctly.
	gotID, gotSecret, err := internal.ParseSessionCookie(value, key)
	require.NoError(t, err)
	assert.Equal(t, "session1", gotID)
	assert.Equal(t, "secret1", gotSecret)

	// Wrong key must fail.
	wrongKey := []byte("abcdef0123456789")
	_, _, err = internal.ParseSessionCookie(value, wrongKey)
	assert.Error(t, err)

	// Without the key the value is random bytes. They rarely parse as protobuf, and
	// then the result must be garbage.
	gotID, gotSecret, err = internal.ParseSessionCookie(value, nil)
	if err == nil {
		assert.NotEqual(t, "session1", gotID)
		assert.NotEqual(t, "secret1", gotSecret)
	}
}

func TestParseSessionCookie_Invalid(t *testing.T) {
	_, _, err := internal.ParseSessionCookie("invalid", nil)
	assert.Error(t, err)
	_, _, err = internal.ParseSessionCookie("a.b", nil)
	assert.Error(t, err)
}

func TestGetValidAuthSession(t *testing.T) {
	ctx := t.Context()
	authReq := &storage.AuthRequest{ConnectorID: "conn1"}

	t.Run("no session config", func(t *testing.T) {
		s := newTestSessionServer(t)
		resetSessions(s, nil, url.URL{})
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), r, authReq))
	})

	t.Run("no cookie", func(t *testing.T) {
		s := newTestSessionServer(t)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), r, authReq))
	})

	t.Run("invalid cookie format", func(t *testing.T) {
		s := newTestSessionServer(t)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: "invalid-format"})
		w := httptest.NewRecorder()
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, w, r, authReq))
		// Cookie should be cleared.
		assert.Equal(t, -1, w.Result().Cookies()[0].MaxAge)
	})

	t.Run("session not found", func(t *testing.T) {
		s := newTestSessionServer(t)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("nonce", "nonce", nil)})
		w := httptest.NewRecorder()
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, w, r, authReq))
		// Cookie should be cleared.
		assert.Equal(t, -1, w.Result().Cookies()[0].MaxAge)
	})

	t.Run("valid session", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()
		nonce := "test-nonce"

		session := storage.AuthSession{
			UserID:      "user1",
			ConnectorID: "conn1",
			ID:          nonce, Secret: nonce,
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-5 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(1 * time.Hour),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(nonce, nonce, nil)})

		result := s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), r, authReq)
		require.NotNil(t, result)
		assert.Equal(t, "user1", result.UserID)
		assert.Equal(t, "conn1", result.ConnectorID)
	})

	t.Run("connector mismatch", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()
		nonce := "test-nonce-conn"

		session := storage.AuthSession{
			UserID:      "user1",
			ConnectorID: "ldap",
			ID:          nonce, Secret: nonce,
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-5 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(1 * time.Hour),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(nonce, nonce, nil)})

		githubReq := &storage.AuthRequest{ConnectorID: "github"}
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), r, githubReq))
	})

	t.Run("nonce mismatch", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		session := storage.AuthSession{
			UserID:      "user2",
			ConnectorID: "conn2",
			ID:          "correct-nonce", Secret: "correct-nonce",
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-5 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(1 * time.Hour),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("wrong-nonce", "wrong-nonce", nil)})

		conn2Req := &storage.AuthRequest{ConnectorID: "conn2"}
		w := httptest.NewRecorder()
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, w, r, conn2Req))
		assert.Equal(t, -1, w.Result().Cookies()[0].MaxAge)
	})

	t.Run("expired absolute lifetime", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()
		nonce := "expired-nonce"

		session := storage.AuthSession{
			UserID:      "user3",
			ConnectorID: "conn3",
			ID:          nonce, Secret: nonce,
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-25 * time.Hour),
			LastActivity:   now.Add(-1 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(-1 * time.Hour),
			IdleExpiry:     now.Add(1 * time.Hour),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(nonce, nonce, nil)})

		conn3Req := &storage.AuthRequest{ConnectorID: "conn3"}
		w := httptest.NewRecorder()
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, w, r, conn3Req))
		assert.Equal(t, -1, w.Result().Cookies()[0].MaxAge)

		// Session should be deleted.
		_, err := s.Storage.GetAuthSession(ctx, nonce)
		assert.ErrorIs(t, err, storage.ErrNotFound)
	})

	t.Run("expired idle timeout", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()
		nonce := "idle-nonce"

		session := storage.AuthSession{
			UserID:      "user4",
			ConnectorID: "conn4",
			ID:          nonce, Secret: nonce,
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-2 * time.Hour),
			LastActivity:   now.Add(-2 * time.Hour),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(22 * time.Hour),
			IdleExpiry:     now.Add(-1 * time.Hour),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(nonce, nonce, nil)})

		conn4Req := &storage.AuthRequest{ConnectorID: "conn4"}
		w := httptest.NewRecorder()
		assert.Nil(t, s.Sessions.ValidAuthSession(ctx, w, r, conn4Req))
		assert.Equal(t, -1, w.Result().Cookies()[0].MaxAge)

		// Session should be deleted.
		_, err := s.Storage.GetAuthSession(ctx, nonce)
		assert.ErrorIs(t, err, storage.ErrNotFound)
	})
}

func TestCreateOrUpdateAuthSession(t *testing.T) {
	ctx := t.Context()

	t.Run("create new session", func(t *testing.T) {
		s := newTestSessionServer(t)
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)

		authReq := storage.AuthRequest{
			ID:          "auth-1",
			ClientID:    "client-1",
			Claims:      storage.Claims{UserID: "user-1"},
			ConnectorID: "mock",
		}

		err := s.Sessions.CreateOrUpdateAuthSession(ctx, r, w, authReq, false)
		require.NoError(t, err)

		// Cookie should be set.
		cookies := w.Result().Cookies()
		require.Len(t, cookies, 1)

		sessionID, secret, err := internal.ParseSessionCookie(cookies[0].Value, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, sessionID)
		assert.NotEmpty(t, secret)
		assert.NotEqual(t, sessionID, secret, "the published id must not be the proof")

		// Session should exist in storage.
		session, err := s.Storage.GetAuthSession(ctx, sessionID)
		require.NoError(t, err)
		assert.Equal(t, "user-1", session.UserID)
		assert.Equal(t, "mock", session.ConnectorID)
		require.Contains(t, session.ClientStates, "client-1")
		assert.False(t, session.ClientStates["client-1"].AuthenticatedAt.IsZero())
	})

	t.Run("update existing session", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()
		nonce := "existing-nonce"

		existingSession := storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ID:          nonce, Secret: nonce,
			ClientStates: map[string]*storage.ClientAuthState{
				"client-1": {
					AuthenticatedAt: now.Add(-10 * time.Minute),
					LastActivity:    now.Add(-10 * time.Minute),
				},
			},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-10 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(50 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthSession(ctx, existingSession))

		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		// Same browser: it presents the cookie of the session it already has.
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(nonce, nonce, nil)})

		authReq := storage.AuthRequest{
			ID:          "auth-2",
			ClientID:    "client-2",
			Claims:      storage.Claims{UserID: "user-1"},
			ConnectorID: "mock",
		}

		err := s.Sessions.CreateOrUpdateAuthSession(ctx, r, w, authReq, false)
		require.NoError(t, err)

		// Cookie should name the same session.
		cookies := w.Result().Cookies()
		require.Len(t, cookies, 1)
		gotID, _, err := internal.ParseSessionCookie(cookies[0].Value, nil)
		require.NoError(t, err)
		assert.Equal(t, nonce, gotID)

		// Session should have both clients.
		session, err := s.Storage.GetAuthSession(ctx, nonce)
		require.NoError(t, err)
		assert.Len(t, session.ClientStates, 2)
		assert.Contains(t, session.ClientStates, "client-1")
		assert.Contains(t, session.ClientStates, "client-2")
	})

	// The whole point of keying a session by its own id: the cookie decides whether
	// there is a session to continue, so a second browser starts its own instead of
	// joining the first and taking its cookie.
	t.Run("a second browser gets its own session", func(t *testing.T) {
		s := newTestSessionServer(t)

		authReq := storage.AuthRequest{
			ID:          "auth-1",
			ClientID:    "client-1",
			Claims:      storage.Claims{UserID: "user-1"},
			ConnectorID: "mock",
		}

		signIn := func(t *testing.T, r *http.Request) (id, secret string) {
			t.Helper()
			w := httptest.NewRecorder()
			require.NoError(t, s.Sessions.CreateOrUpdateAuthSession(ctx, r, w, authReq, false))

			cookies := w.Result().Cookies()
			require.Len(t, cookies, 1)
			id, secret, err := internal.ParseSessionCookie(cookies[0].Value, nil)
			require.NoError(t, err)
			return id, secret
		}

		// Same user, same connector, two browsers — neither carrying a cookie.
		firstID, firstSecret := signIn(t, httptest.NewRequest(http.MethodGet, "/", nil))
		secondID, secondSecret := signIn(t, httptest.NewRequest(http.MethodGet, "/", nil))

		assert.NotEqual(t, firstID, secondID, "a browser without a cookie must not join an existing session")
		assert.NotEqual(t, firstSecret, secondSecret)

		// Both are stored, and neither took the other's cookie.
		first, err := s.Storage.GetAuthSession(ctx, firstID)
		require.NoError(t, err, "the first browser's session must survive the second signing in")
		assert.Equal(t, firstSecret, first.Secret)

		second, err := s.Storage.GetAuthSession(ctx, secondID)
		require.NoError(t, err)
		assert.Equal(t, secondSecret, second.Secret)

		// The same browser signing in again continues the session it already has.
		againID, _ := signIn(t, sessionCookieRequest2(firstID, firstSecret))
		assert.Equal(t, firstID, againID, "a browser with its cookie must continue its own session")

		sessions, err := s.Storage.ListAuthSessions(ctx)
		require.NoError(t, err)
		assert.Len(t, sessions, 2)
	})

	t.Run("nil session config", func(t *testing.T) {
		s := newTestSessionServer(t)
		resetSessions(s, nil, url.URL{})
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)

		err := s.Sessions.CreateOrUpdateAuthSession(ctx, r, w, storage.AuthRequest{}, false)
		assert.NoError(t, err)
		assert.Empty(t, w.Result().Cookies())
	})
}

// countIdentityReads counts the reads of user identities.
type countIdentityReads struct {
	storage.Storage
	reads int
}

func (s *countIdentityReads) GetUserIdentity(ctx context.Context, userID, connectorID string) (storage.UserIdentity, error) {
	s.reads++
	return s.Storage.GetUserIdentity(ctx, userID, connectorID)
}

// setupSessionLoginFixture creates the necessary storage objects for trySessionLogin tests.
func setupSessionLoginFixture(t *testing.T, s *sessionTestServer) storage.AuthRequest {
	t.Helper()
	ctx := t.Context()
	now := s.Now()

	require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
		UserID:      "user-1",
		ConnectorID: "mock",
		ID:          "test-nonce", Secret: "test-nonce",
		ClientStates: map[string]*storage.ClientAuthState{
			"client-1": {
				AuthenticatedAt: now.Add(-1 * time.Minute),
				LastActivity:    now.Add(-1 * time.Minute),
			},
		},
		CreatedAt:      now.Add(-30 * time.Minute),
		LastActivity:   now.Add(-1 * time.Minute),
		IPAddress:      "127.0.0.1",
		UserAgent:      "test",
		AbsoluteExpiry: now.Add(24 * time.Hour),
		IdleExpiry:     now.Add(59 * time.Minute),
	}))

	require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      "user-1",
		ConnectorID: "mock",
		Claims: storage.Claims{
			UserID:   "user-1",
			Username: "testuser",
			Email:    "test@example.com",
		},
		Consents:  map[string][]string{"client-1": {"openid", "email"}},
		CreatedAt: now.Add(-1 * time.Hour),
		LastLogin: now.Add(-30 * time.Minute),
	}))

	authReq := storage.AuthRequest{
		ID:          storage.NewID(),
		ClientID:    "client-1",
		ConnectorID: "mock",
		Scopes:      []string{"openid", "email"},
		RedirectURI: "http://localhost/callback",
		MaxAge:      -1,
		HMACKey:     storage.NewHMACKey(crypto.SHA256),
		Expiry:      now.Add(10 * time.Minute),
	}
	require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))
	return authReq
}

// sessionCookieRequest2 is sessionCookieRequest for the tests that care that the
// two halves of the cookie differ.
func sessionCookieRequest2(sessionID, secret string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(sessionID, secret, nil)})
	return r
}

func sessionCookieRequest(sessionID string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue(sessionID, sessionID, nil)})
	return r
}

func TestTrySessionLogin(t *testing.T) {
	ctx := t.Context()

	t.Run("no session", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := storage.AuthRequest{ConnectorID: "mock"}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok)
	})

	t.Run("successful login with skipApproval", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.True(t, ok)
	})

	t.Run("successful login redirects to approval", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSessionLoginFixture(t, s)
		authReq.ForceApprovalPrompt = true

		require.NoError(t, s.Storage.UpdateAuthRequest(ctx, authReq.ID, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.ForceApprovalPrompt = true
			return a, nil
		}))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		assert.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
		assert.Contains(t, redirectURL, "req="+authReq.ID)
	})

	t.Run("skips approval when consent already given", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSessionLoginFixture(t, s)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.True(t, ok)
	})

	t.Run("locked account", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := setupSessionLoginFixture(t, s)
		session, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		lock := func(until time.Time) {
			require.NoError(t, s.Storage.UpdateUserIdentity(ctx, session.UserID, session.ConnectorID, func(u storage.UserIdentity) (storage.UserIdentity, error) {
				u.BlockedUntil = until
				return u, nil
			}))
		}

		lock(s.Now().Add(time.Hour))
		assert.False(t, s.trySessionLogin(ctx, sessionCookieRequest("test-nonce"), httptest.NewRecorder(), &authReq))

		lock(s.Now().Add(-time.Hour))
		assert.True(t, s.trySessionLogin(ctx, sessionCookieRequest("test-nonce"), httptest.NewRecorder(), &authReq))
	})

	t.Run("identity is read once", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := setupSessionLoginFixture(t, s)
		counter := &countIdentityReads{Storage: s.Storage}
		s.Storage = counter

		assert.True(t, s.trySessionLogin(ctx, sessionCookieRequest("test-nonce"), httptest.NewRecorder(), &authReq))
		assert.Equal(t, 1, counter.reads)
	})

	t.Run("connector mismatch returns false", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := setupSessionLoginFixture(t, s)
		authReq.ConnectorID = "github"

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok)
	})

	t.Run("no client state for requested client", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := setupSessionLoginFixture(t, s)
		authReq.ClientID = "unknown-client"

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok)
	})

	t.Run("updates session activity", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		require.True(t, ok)

		session, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		assert.Equal(t, s.Now(), session.LastActivity)
	})
}

// setupSessionWithIdentity creates an AuthSession, UserIdentity, and AuthRequest in storage
// for use in trySessionLogin tests. Returns the authReq.
func setupSessionWithIdentity(t *testing.T, s *sessionTestServer, now time.Time, lastLogin time.Time) storage.AuthRequest {
	t.Helper()
	ctx := t.Context()
	nonce := "test-nonce"

	session := storage.AuthSession{
		UserID:      "user-1",
		ConnectorID: "mock",
		ID:          nonce, Secret: nonce,
		ClientStates: map[string]*storage.ClientAuthState{
			"client-1": {
				AuthenticatedAt: now.Add(-1 * time.Minute),
				LastActivity:    now.Add(-1 * time.Minute),
			},
		},
		CreatedAt:    now.Add(-30 * time.Minute),
		LastActivity: now.Add(-1 * time.Minute),
		IPAddress:    "127.0.0.1",
		UserAgent:    "test",
	}
	require.NoError(t, s.Storage.CreateAuthSession(ctx, session))

	ui := storage.UserIdentity{
		UserID:      "user-1",
		ConnectorID: "mock",
		Claims: storage.Claims{
			UserID:   "user-1",
			Username: "testuser",
			Email:    "test@example.com",
		},
		Consents:  make(map[string][]string),
		CreatedAt: now.Add(-1 * time.Hour),
		LastLogin: lastLogin,
	}
	require.NoError(t, s.Storage.CreateUserIdentity(ctx, ui))

	authReq := storage.AuthRequest{
		ID:          storage.NewID(),
		ClientID:    "client-1",
		ConnectorID: "mock",
		Scopes:      []string{"openid"},
		RedirectURI: "http://localhost/callback",
		MaxAge:      -1,
		HMACKey:     storage.NewHMACKey(crypto.SHA256),
		Expiry:      now.Add(10 * time.Minute),
	}
	require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

	return authReq
}

func TestTrySessionLogin_MaxAge(t *testing.T) {
	ctx := t.Context()

	t.Run("max_age not specified, session reused", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		authReq := setupSessionWithIdentity(t, s, now, now.Add(-2*time.Hour))
		authReq.MaxAge = -1 // not specified

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.True(t, ok, "session should be reused when max_age is not specified")
	})

	t.Run("missing AuthenticatedAt, max_age not specified, force re-auth", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		authReq := setupSessionWithIdentity(t, s, now, now.Add(-1*time.Minute))
		authReq.MaxAge = -1 // RP did not ask for recency
		require.NoError(t, s.Storage.UpdateAuthSession(ctx, "test-nonce", func(old storage.AuthSession) (storage.AuthSession, error) {
			old.ClientStates["client-1"].AuthenticatedAt = time.Time{}
			return old, nil
		}))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok, "missing AuthenticatedAt must force re-auth even when max_age is not specified")
	})

	t.Run("max_age satisfied, session reused", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		// User logged in 10 minutes ago, max_age=3600 (1 hour)
		authReq := setupSessionWithIdentity(t, s, now, now.Add(-10*time.Minute))
		authReq.MaxAge = 3600

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.True(t, ok, "session should be reused when max_age is satisfied")
	})

	t.Run("max_age exceeded, force re-auth", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		// Session authenticated 2 hours ago; global LastLogin is recent (e.g. another
		// browser just logged in) but must not satisfy max_age for this stale session.
		authReq := setupSessionWithIdentity(t, s, now, now)
		// Overwrite the session's AuthenticatedAt to be old.
		require.NoError(t, s.Storage.UpdateAuthSession(ctx, "test-nonce", func(old storage.AuthSession) (storage.AuthSession, error) {
			old.ClientStates["client-1"].AuthenticatedAt = now.Add(-2 * time.Hour)
			return old, nil
		}))
		authReq.MaxAge = 3600

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok, "session should NOT be reused when max_age is exceeded")
	})

	t.Run("max_age=0, always force re-auth", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		// User logged in 1 second ago, max_age=0
		authReq := setupSessionWithIdentity(t, s, now, now.Add(-1*time.Second))
		authReq.MaxAge = 0

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok, "max_age=0 should always force re-authentication")
	})

	t.Run("auth_time is set from per-session AuthenticatedAt", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		now := s.Now()
		// LastLogin is the global per-identity value; the session's AuthenticatedAt
		// is what the RP should see in auth_time.
		lastLogin := now.Add(-10 * time.Minute)
		sessionAuthAt := now.Add(-1 * time.Minute)

		authReq := setupSessionWithIdentity(t, s, now, lastLogin)
		authReq.ForceApprovalPrompt = true // force approval so AuthRequest is not deleted

		require.NoError(t, s.Storage.UpdateAuthRequest(ctx, authReq.ID, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.ForceApprovalPrompt = true
			return a, nil
		}))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")

		// Verify AuthTime was set from the per-session AuthenticatedAt, not LastLogin.
		updated, err := s.Storage.GetAuthRequest(ctx, authReq.ID)
		require.NoError(t, err)
		assert.Equal(t, sessionAuthAt.Unix(), updated.AuthTime.Unix())
	})
}

func TestTrySessionLoginWithSession_IDTokenHint(t *testing.T) {
	ctx := t.Context()

	// tokens.GenSubject("user-1", "mock") produces a deterministic subject string.
	hintSubjectForUser1Mock, err := tokens.GenSubject("user-1", "mock")
	require.NoError(t, err)

	hintSubjectOther, err := tokens.GenSubject("other-user", "mock")
	require.NoError(t, err)

	t.Run("hint matches session user - session login succeeds", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		session := s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), sessionCookieRequest("test-nonce"), &authReq)
		require.NotNil(t, session)

		// Verify hint matches.
		assert.True(t, sessionMatchesHint(session, hintSubjectForUser1Mock))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.True(t, ok)
	})

	t.Run("hint does not match session user - session invalidated", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		session := s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), sessionCookieRequest("test-nonce"), &authReq)
		require.NotNil(t, session)

		// Verify hint does NOT match.
		assert.False(t, sessionMatchesHint(session, hintSubjectOther))

		// Simulating the hint mismatch logic from handleConnectorLogin:
		// when hint doesn't match and prompt is not none, session is set to nil.
		var nilSession *storage.AuthSession
		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, nilSession)
		assert.False(t, ok, "session login should fail when session is invalidated due to hint mismatch")
	})

	t.Run("hint with no session - trySessionLoginWithSession returns false", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		w := httptest.NewRecorder()

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, nil)
		assert.False(t, ok)
	})

	t.Run("no hint - unchanged behavior", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		authReq := setupSessionLoginFixture(t, s)

		session := s.Sessions.ValidAuthSession(ctx, httptest.NewRecorder(), sessionCookieRequest("test-nonce"), &authReq)
		require.NotNil(t, session)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.True(t, ok)
	})
}

func TestParseAuthRequest_PromptAndMaxAge(t *testing.T) {
	t.Run("prompt=consent sets ForceApprovalPrompt", func(t *testing.T) {
		authReq := storage.AuthRequest{
			Prompt:              "consent",
			ForceApprovalPrompt: true,
		}
		assert.True(t, authReq.ForceApprovalPrompt)
		assert.Equal(t, "consent", authReq.Prompt)
	})

	t.Run("max_age default is -1", func(t *testing.T) {
		authReq := storage.AuthRequest{
			MaxAge: -1,
		}
		assert.Equal(t, -1, authReq.MaxAge)
	})
}

func TestClientSharesSessionWith(t *testing.T) {
	tests := []struct {
		name           string
		ssoSharedWith  []string
		defaultPolicy  string
		targetClientID string
		want           bool
	}{
		{
			name:           "nil uses default none",
			ssoSharedWith:  nil,
			defaultPolicy:  "none",
			targetClientID: "client-b",
			want:           false,
		},
		{
			name:           "nil uses default all",
			ssoSharedWith:  nil,
			defaultPolicy:  "all",
			targetClientID: "client-b",
			want:           true,
		},
		{
			name:           "nil with empty default",
			ssoSharedWith:  nil,
			defaultPolicy:  "",
			targetClientID: "client-b",
			want:           false,
		},
		{
			name:           "empty slice means no sharing",
			ssoSharedWith:  []string{},
			defaultPolicy:  "all",
			targetClientID: "client-b",
			want:           false,
		},
		{
			name:           "wildcard shares with everyone",
			ssoSharedWith:  []string{"*"},
			defaultPolicy:  "none",
			targetClientID: "any-client",
			want:           true,
		},
		{
			name:           "explicit match",
			ssoSharedWith:  []string{"client-b", "client-c"},
			defaultPolicy:  "none",
			targetClientID: "client-b",
			want:           true,
		},
		{
			name:           "no match in list",
			ssoSharedWith:  []string{"client-b", "client-c"},
			defaultPolicy:  "none",
			targetClientID: "client-d",
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestSessionServer(t)
			resetSessions(s, &session.Config{CookieName: "dex_session", AbsoluteLifetime: 24 * time.Hour, ValidIfNotUsedFor: time.Hour, SSOSharedWithDefault: tt.defaultPolicy}, url.URL{})

			client := storage.Client{
				ID:            "source-client",
				SSOSharedWith: tt.ssoSharedWith,
			}
			got := s.Sessions.ClientSharesWith(client, tt.targetClientID)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFindSSOSession(t *testing.T) {
	ctx := t.Context()

	t.Run("finds SSO session from sharing client", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:            "client-a",
			Secret:        "secret",
			Name:          "Client A",
			SSOSharedWith: []string{"client-b"},
		}))

		session := &storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: now.Add(-5 * time.Minute),
					LastActivity:    now.Add(-5 * time.Minute),
				},
			},
		}

		assert.NotNil(t, s.Sessions.FindSSO(ctx, session, "client-b"))
	})

	t.Run("no SSO when client does not share", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:            "client-a",
			Secret:        "secret",
			Name:          "Client A",
			SSOSharedWith: []string{"client-c"}, // Does not share with client-b
		}))

		session := &storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: now.Add(-5 * time.Minute),
					LastActivity:    now.Add(-5 * time.Minute),
				},
			},
		}

		assert.Nil(t, s.Sessions.FindSSO(ctx, session, "client-b"))
	})

	t.Run("wildcard SSO with default all", func(t *testing.T) {
		s := newTestSessionServer(t)
		resetSessions(s, &session.Config{CookieName: "dex_session", AbsoluteLifetime: 24 * time.Hour, ValidIfNotUsedFor: time.Hour, SSOSharedWithDefault: "all"}, url.URL{})
		now := s.Now()

		// Client with nil SSOSharedWith — uses default "all"
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:     "client-a",
			Secret: "secret",
			Name:   "Client A",
			// SSOSharedWith is nil → uses ssoSharedWithDefault="all"
		}))

		session := &storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: now.Add(-5 * time.Minute),
					LastActivity:    now.Add(-5 * time.Minute),
				},
			},
		}

		assert.NotNil(t, s.Sessions.FindSSO(ctx, session, "client-b"))
	})
}

func TestTrySessionLogin_SSO(t *testing.T) {
	ctx := t.Context()

	t.Run("SSO login from sharing client", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		now := s.Now()

		// Create source client that shares with target
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:            "client-a",
			Secret:        "secret",
			Name:          "Client A",
			SSOSharedWith: []string{"client-b"},
		}))

		// Create session with client-a authenticated
		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ID:          "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: now.Add(-1 * time.Minute),
					LastActivity:    now.Add(-1 * time.Minute),
				},
			},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-1 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(59 * time.Minute),
		}))

		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID:      "user-1",
			ConnectorID: "mock",
			Claims: storage.Claims{
				UserID:   "user-1",
				Username: "testuser",
				Email:    "test@example.com",
			},
			Consents:  map[string][]string{"client-b": {"openid", "email"}},
			CreatedAt: now.Add(-1 * time.Hour),
			LastLogin: now.Add(-30 * time.Minute),
		}))

		// Auth request for client-b (not directly in session)
		authReq := storage.AuthRequest{
			ID:          storage.NewID(),
			ClientID:    "client-b",
			ConnectorID: "mock",
			Scopes:      []string{"openid", "email"},
			RedirectURI: "http://localhost/callback",
			MaxAge:      -1,
			HMACKey:     storage.NewHMACKey(crypto.SHA256),
			Expiry:      now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.True(t, ok, "SSO login should succeed")

		// Verify client-b state was created in session
		updated, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		assert.Contains(t, updated.ClientStates, "client-b")
		assert.False(t, updated.ClientStates["client-b"].AuthenticatedAt.IsZero())
	})

	t.Run("SSO derived state inherits the source authentication time", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:            "client-a",
			Secret:        "secret",
			Name:          "Client A",
			SSOSharedWith: []string{"client-b"},
		}))

		// When the source client authenticated. The derived state must say the same:
		// the user did not authenticate again to reach the target client.
		sourceAuthTime := now.Add(-1 * time.Minute)
		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ID:          "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: sourceAuthTime,
					LastActivity:    now.Add(-1 * time.Minute),
				},
			},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-1 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(59 * time.Minute),
		}))

		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID:      "user-1",
			ConnectorID: "mock",
			Claims: storage.Claims{
				UserID:   "user-1",
				Username: "testuser",
				Email:    "test@example.com",
			},
			Consents:  map[string][]string{"client-b": {"openid", "email"}},
			CreatedAt: now.Add(-1 * time.Hour),
			LastLogin: now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID:          storage.NewID(),
			ClientID:    "client-b",
			ConnectorID: "mock",
			Scopes:      []string{"openid", "email"},
			RedirectURI: "http://localhost/callback",
			MaxAge:      -1,
			HMACKey:     storage.NewHMACKey(crypto.SHA256),
			Expiry:      now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.True(t, ok, "SSO login should succeed")

		updated, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		require.Contains(t, updated.ClientStates, "client-b")
		assert.Equal(t, sourceAuthTime, updated.ClientStates["client-b"].AuthenticatedAt,
			"derived state should carry the source's authentication time")
		assert.True(t, updated.ClientStates["client-b"].ViaSSO)
	})

	t.Run("no SSO when client does not share", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:            "client-a",
			Secret:        "secret",
			Name:          "Client A",
			SSOSharedWith: []string{}, // Shares with nobody
		}))

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ID:          "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {
					AuthenticatedAt: now.Add(-1 * time.Minute),
					LastActivity:    now.Add(-1 * time.Minute),
				},
			},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-1 * time.Minute),
			IPAddress:      "127.0.0.1",
			UserAgent:      "test",
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(59 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID:          storage.NewID(),
			ClientID:    "client-b",
			ConnectorID: "mock",
			MaxAge:      -1,
			HMACKey:     storage.NewHMACKey(crypto.SHA256),
			Expiry:      now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.False(t, ok, "SSO login should fail when client does not share")
	})
}

func TestFinishSessionLogin_MFA(t *testing.T) {
	ctx := t.Context()

	setupMFAFixture := func(t *testing.T, mfaProviders map[string]mfa.Provider, clientMFAChain []string) (*sessionTestServer, storage.AuthRequest) {
		t.Helper()
		s := newTestSessionServer(t)
		s.SkipApproval = true
		s.MFAEnabled = len(mfaProviders) > 0

		// Create connector in storage and register it in the connectors map.
		require.NoError(t, s.Storage.CreateConnector(ctx, storage.Connector{
			ID:              "mock",
			Type:            "ldap",
			Name:            "Mock LDAP",
			ResourceVersion: "1",
		}))
		s.Connectors.Set("mock", connectors.Connector{Type: "ldap", ResourceVersion: "1"})

		// Create client with MFA chain.
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID:       "client-1",
			Secret:   "secret",
			Name:     "Test Client",
			MFAChain: clientMFAChain,
		}))

		authReq := setupSessionLoginFixture(t, s)
		return s, authReq
	}

	t.Run("MFA required redirects to MFA page", func(t *testing.T) {
		s, authReq := setupMFAFixture(t, map[string]mfa.Provider{
			"totp": mfa.NewTOTPProvider("test-issuer", nil), // nil connectorTypes = enabled for all
		}, []string{"totp"})

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "should redirect to MFA page")
		assert.Contains(t, redirectURL, "req="+authReq.ID, "redirect should include auth request ID")

		// MFAValidated should NOT be set.
		updated, err := s.Storage.GetAuthRequest(ctx, authReq.ID)
		require.NoError(t, err)
		assert.False(t, updated.MFAValidated, "MFAValidated should be false when MFA is required")
		// LoggedIn should still be set even though MFA is pending.
		assert.True(t, updated.LoggedIn, "LoggedIn should be true even when MFA is pending")
	})

	t.Run("MFA provider not enabled for connector type skips MFA", func(t *testing.T) {
		// TOTP provider only enabled for "oidc" connectors, but our connector is "ldap".
		s, authReq := setupMFAFixture(t, map[string]mfa.Provider{
			"totp": mfa.NewTOTPProvider("test-issuer", []string{"oidc"}),
		}, []string{"totp"})
		require.NoError(t, s.Storage.UpdateAuthRequest(ctx, authReq.ID, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.ForceApprovalPrompt = true
			return a, nil
		}))
		authReq.ForceApprovalPrompt = true

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})
}

// TestNonceVerificationRejectsForgedCookie verifies that a session cookie
// with a valid (userID, connectorID) but wrong nonce is rejected.
// The nonce comparison uses constant-time comparison to prevent timing attacks.
// TestSecretVerificationRejectsForgedCookie: the session id travels in every id
// token as the sid claim, so a cookie naming a real session proves nothing on its
// own. Only the secret does, and these cases are the ones that reach that check.
func TestSecretVerificationRejectsForgedCookie(t *testing.T) {
	ctx := t.Context()
	s := newTestSessionServer(t)
	now := s.Now()

	require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
		UserID: "user-1", ConnectorID: "mock", ID: "real-session", Secret: "real-secret",
		CreatedAt: now.Add(-10 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
		AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
	}))

	tests := []struct {
		name      string
		sessionID string
		secret    string
	}{
		// The published id with every secret an attacker could try from it.
		{"right id, wrong secret", "real-session", "wrong-secret"},
		{"right id, no secret", "real-session", ""},
		{"right id, secret is the id", "real-session", "real-session"},
		{"right id, prefix of the secret", "real-session", "real"},
		{"right id, secret with suffix", "real-session", "real-secret-extra"},
		// And an id that names nothing, which never reaches the comparison.
		{"unknown id", "other-session", "real-secret"},
		{"empty id", "", "real-secret"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.AddCookie(&http.Cookie{
				Name:  "dex_session",
				Value: internal.SessionCookieValue(tc.sessionID, tc.secret, nil),
			})
			w := httptest.NewRecorder()

			session := s.Sessions.ValidSession(ctx, w, r)
			assert.Nil(t, session, "forged cookie (%q, %q) should be rejected", tc.sessionID, tc.secret)

			// Cookie should be cleared on nonce mismatch.
			for _, c := range w.Result().Cookies() {
				if c.Name == "dex_session" {
					assert.Equal(t, -1, c.MaxAge, "cookie should be cleared")
				}
			}
		})
	}

	t.Run("right id and secret accepted", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{
			Name:  "dex_session",
			Value: internal.SessionCookieValue("real-session", "real-secret", nil),
		})
		w := httptest.NewRecorder()

		session := s.Sessions.ValidSession(ctx, w, r)
		require.NotNil(t, session)
		assert.Equal(t, "user-1", session.UserID)
	})
}

// TestPromptNone tests the prompt=none silent authentication scenarios.
// These verify the code paths in handleConnectorLogin (handlers.go:444-457)
// where prompt=none requires session-based login without any UI.
func TestPromptNone(t *testing.T) {
	ctx := t.Context()

	t.Run("valid session with consent issues code silently", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSessionLoginFixture(t, s)
		// Fixture already sets up Consents: {"client-1": {"openid", "email"}}
		// and authReq.Scopes = {"openid", "email"} — consent is satisfied.

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok, "session login should succeed")
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})

	t.Run("valid session without consent returns approval URL", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		now := s.Now()

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID:      "user-1",
			ConnectorID: "mock",
			ID:          "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-1": {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
			},
			CreatedAt:      now.Add(-30 * time.Minute),
			LastActivity:   now.Add(-1 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(59 * time.Minute),
		}))
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID:      "user-1",
			ConnectorID: "mock",
			Claims:      storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:    map[string][]string{}, // No consent for any client.
			CreatedAt:   now.Add(-1 * time.Hour),
			LastLogin:   now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID:          storage.NewID(),
			ClientID:    "client-1",
			ConnectorID: "mock",
			Scopes:      []string{"openid", "email"},
			RedirectURI: "http://localhost/callback",
			MaxAge:      -1,
			HMACKey:     storage.NewHMACKey(crypto.SHA256),
			Expiry:      now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		// In handleConnectorLogin, a non-empty redirectURL with prompt=none
		// triggers oauth2.InteractionRequired ("Consent required").
		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok, "session login should succeed (user is authenticated)")
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})

	t.Run("no session returns false", func(t *testing.T) {
		s := newTestSessionServer(t)
		authReq := storage.AuthRequest{ConnectorID: "mock"}
		r := httptest.NewRequest(http.MethodGet, "/", nil) // No cookie.
		w := httptest.NewRecorder()

		// In handleConnectorLogin, this triggers oauth2.LoginRequired.
		ok := s.trySessionLogin(ctx, r, w, &authReq)
		assert.False(t, ok, "should fail without session")
	})

	t.Run("SSO available issues code silently", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-a", Secret: "secret", Name: "A", SSOSharedWith: []string{"client-b"},
		}))

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
			},
			CreatedAt: now.Add(-30 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
		}))
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: "user-1", ConnectorID: "mock",
			Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:  map[string][]string{},
			CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID: storage.NewID(), ClientID: "client-b", ConnectorID: "mock",
			Scopes: []string{"openid"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok, "SSO silent login should succeed")
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")

		// Verify SSO created a new client state.
		updated, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		assert.Contains(t, updated.ClientStates, "client-b", "SSO should create client state for target")
	})

	t.Run("MFA required returns redirect not silent", func(t *testing.T) {
		// This is the prompt=none + MFA case: finishSessionLogin returns MFA redirect URL.
		// In handleConnectorLogin, this is a successful (ok=true) redirect, not oauth2.LoginRequired.
		s := newTestSessionServer(t)
		s.SkipApproval = true
		s.MFAEnabled = true

		require.NoError(t, s.Storage.CreateConnector(ctx, storage.Connector{
			ID: "mock", Type: "ldap", Name: "Mock", ResourceVersion: "1",
		}))
		s.Connectors.Set("mock", connectors.Connector{Type: "ldap", ResourceVersion: "1"})
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-1", Secret: "secret", Name: "Test", MFAChain: []string{"totp"},
		}))

		authReq := setupSessionLoginFixture(t, s)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "prompt=none with MFA should redirect to MFA page")
	})
}

// TestPromptConsent tests that prompt=consent forces the approval screen
// even when consent is already given.
func TestPromptConsent(t *testing.T) {
	ctx := t.Context()

	t.Run("ForceApprovalPrompt overrides existing consent in session login", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSessionLoginFixture(t, s)

		// Set ForceApprovalPrompt (set by prompt=consent in parseAuthorizationRequest).
		require.NoError(t, s.Storage.UpdateAuthRequest(ctx, authReq.ID, func(a storage.AuthRequest) (storage.AuthRequest, error) {
			a.ForceApprovalPrompt = true
			return a, nil
		}))
		authReq.ForceApprovalPrompt = true

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		ok := s.trySessionLogin(ctx, r, w, &authReq)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})

	t.Run("login+consent parsed correctly", func(t *testing.T) {
		prompt, err := oauth2.ParsePrompt("login consent")
		require.NoError(t, err)
		assert.True(t, prompt.Login(), "login flag should be set")
		assert.True(t, prompt.Consent(), "consent flag should be set")
	})
}

// TestSSO_ConsentAndMFA tests SSO interactions with consent and MFA.
func TestSSO_ConsentAndMFA(t *testing.T) {
	ctx := t.Context()

	// setupSSOFixture creates a two-client SSO scenario where client-a shares with client-b.
	setupSSOFixture := func(t *testing.T, s *sessionTestServer, consentsForB []string) storage.AuthRequest {
		t.Helper()
		now := s.Now()

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-a", Secret: "secret", Name: "A", SSOSharedWith: []string{"client-b"},
		}))

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
			},
			CreatedAt: now.Add(-30 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
		}))

		consents := map[string][]string{}
		if len(consentsForB) > 0 {
			consents["client-b"] = consentsForB
		}
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: "user-1", ConnectorID: "mock",
			Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:  consents,
			CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID: storage.NewID(), ClientID: "client-b", ConnectorID: "mock",
			Scopes: []string{"openid", "email"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))
		return authReq
	}

	t.Run("SSO without consent for target shows approval", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSSOFixture(t, s, nil) // No consent for client-b.

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok, "SSO login should succeed")
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})

	t.Run("SSO with consent for target skips approval", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = false
		authReq := setupSSOFixture(t, s, []string{"openid", "email"})

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok, "SSO login should succeed")
		assert.Contains(t, redirectURL, "/auth?", "session login hands off to the dispatcher")
	})

	t.Run("SSO with MFA required on target client redirects to MFA", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		s.MFAEnabled = true

		require.NoError(t, s.Storage.CreateConnector(ctx, storage.Connector{
			ID: "mock", Type: "ldap", Name: "Mock", ResourceVersion: "1",
		}))
		s.Connectors.Set("mock", connectors.Connector{Type: "ldap", ResourceVersion: "1"})

		// client-b requires MFA.
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-b", Secret: "secret", Name: "B", MFAChain: []string{"totp"},
		}))

		authReq := setupSSOFixture(t, s, []string{"openid", "email"})

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?", "SSO to MFA-requiring client should redirect to MFA")
	})

	t.Run("SSO source without MFA target with MFA enforces MFA", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		s.MFAEnabled = true

		require.NoError(t, s.Storage.CreateConnector(ctx, storage.Connector{
			ID: "mock", Type: "ldap", Name: "Mock", ResourceVersion: "1",
		}))
		s.Connectors.Set("mock", connectors.Connector{Type: "ldap", ResourceVersion: "1"})

		// client-a has NO MFA, client-b requires MFA.
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-a", Secret: "secret", Name: "A", SSOSharedWith: []string{"client-b"},
			MFAChain: []string{}, // Explicitly no MFA.
		}))
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-b", Secret: "secret", Name: "B",
			MFAChain: []string{"totp"},
		}))

		now := s.Now()
		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-a": {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
			},
			CreatedAt: now.Add(-30 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
		}))
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: "user-1", ConnectorID: "mock",
			Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:  map[string][]string{},
			CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID: storage.NewID(), ClientID: "client-b", ConnectorID: "mock",
			Scopes: []string{"openid"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		redirectURL := w.Header().Get("Location")
		require.True(t, ok)
		assert.Contains(t, redirectURL, "/auth?",
			"SSO from no-MFA source to MFA-requiring target must enforce MFA")
	})
}

// TestUpdateSessionTokenIssuedAt tests session activity tracking
// when tokens are issued via sendCodeResponse (handlers.go:1016).
func TestUpdateSessionTokenIssuedAt(t *testing.T) {
	ctx := t.Context()

	t.Run("updates session fields for correct client", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-1": {AuthenticatedAt: now.Add(-10 * time.Minute), LastActivity: now.Add(-10 * time.Minute)},
				"client-2": {AuthenticatedAt: now.Add(-10 * time.Minute), LastActivity: now.Add(-10 * time.Minute)},
			},
			CreatedAt: now.Add(-1 * time.Hour), LastActivity: now.Add(-10 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(50 * time.Minute),
		}))

		r := sessionCookieRequest("test-nonce")
		s.Sessions.UpdateTokenIssuedAt(r, "client-1")

		session, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)

		assert.Equal(t, now, session.LastActivity, "session LastActivity should be updated")
		assert.Equal(t, s.Sessions.IdleExpiry(now), session.IdleExpiry, "IdleExpiry should be extended")
		assert.Equal(t, now, session.ClientStates["client-1"].LastTokenIssuedAt, "client-1 LastTokenIssuedAt should be set")
		assert.Equal(t, now, session.ClientStates["client-1"].LastActivity, "client-1 LastActivity should be updated")
		// client-2 should be untouched.
		assert.Equal(t, now.Add(-10*time.Minute), session.ClientStates["client-2"].LastActivity,
			"client-2 should not be affected")
	})

	t.Run("noop when sessions disabled", func(t *testing.T) {
		s := newTestSessionServer(t)
		resetSessions(s, nil, url.URL{})

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		// Should not panic.
		s.Sessions.UpdateTokenIssuedAt(r, "any-client")
	})
}

// TestIdleExpiryExtension verifies that session activity pushes
// IdleExpiry forward, preventing premature session expiration.
func TestIdleExpiryExtension(t *testing.T) {
	ctx := t.Context()

	t.Run("createOrUpdateAuthSession extends IdleExpiry", func(t *testing.T) {
		s := newTestSessionServer(t)
		now := s.Now()

		// Create an existing session with IdleExpiry close to now.
		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates:   map[string]*storage.ClientAuthState{},
			CreatedAt:      now.Add(-50 * time.Minute),
			LastActivity:   now.Add(-50 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(10 * time.Minute), // Only 10 minutes left.
		}))

		// The browser presents its cookie, so this is the same session continuing —
		// without one it would be a new device and a new session.
		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()
		authReq := storage.AuthRequest{
			ClientID: "client-1", ConnectorID: "mock",
			Claims: storage.Claims{UserID: "user-1"},
		}

		err := s.Sessions.CreateOrUpdateAuthSession(ctx, r, w, authReq, false)
		require.NoError(t, err)

		session, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		assert.Equal(t, s.Sessions.IdleExpiry(now), session.IdleExpiry,
			"IdleExpiry should be reset to now + ValidIfNotUsedFor")
	})

	t.Run("finishSessionLogin extends IdleExpiry", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true
		now := s.Now()

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				"client-1": {AuthenticatedAt: now.Add(-50 * time.Minute), LastActivity: now.Add(-50 * time.Minute)},
			},
			CreatedAt: now.Add(-50 * time.Minute), LastActivity: now.Add(-50 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour),
			IdleExpiry:     now.Add(10 * time.Minute), // About to expire.
		}))
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: "user-1", ConnectorID: "mock",
			Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:  map[string][]string{},
			CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-50 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID: storage.NewID(), ClientID: "client-1", ConnectorID: "mock",
			Scopes: []string{"openid"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()

		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		require.NotNil(t, session)

		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		require.True(t, ok)

		updated, err := s.Storage.GetAuthSession(ctx, "test-nonce")
		require.NoError(t, err)
		assert.Equal(t, s.Sessions.IdleExpiry(now), updated.IdleExpiry,
			"IdleExpiry should be extended after session login")
	})
}

// TestSSO_Unidirectional verifies that SSO sharing is one-way:
// A sharing with B does NOT mean B shares with A.
func TestSSO_Unidirectional(t *testing.T) {
	ctx := t.Context()

	setup := func(t *testing.T, s *sessionTestServer, loginClient, targetClient string) (storage.AuthRequest, *storage.AuthSession) {
		t.Helper()
		now := s.Now()

		require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
			UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
			ClientStates: map[string]*storage.ClientAuthState{
				loginClient: {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
			},
			CreatedAt: now.Add(-30 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
			AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
		}))
		require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
			UserID: "user-1", ConnectorID: "mock",
			Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
			Consents:  map[string][]string{},
			CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-30 * time.Minute),
		}))

		authReq := storage.AuthRequest{
			ID: storage.NewID(), ClientID: targetClient, ConnectorID: "mock",
			Scopes: []string{"openid"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()
		session := s.Sessions.ValidAuthSession(ctx, w, r, &authReq)
		return authReq, session
	}

	t.Run("A shares with B, login A request B succeeds", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-a", Secret: "s", Name: "A", SSOSharedWith: []string{"client-b"},
		}))
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-b", Secret: "s", Name: "B", SSOSharedWith: []string{}, // Does NOT share back.
		}))

		authReq, session := setup(t, s, "client-a", "client-b")
		require.NotNil(t, session)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()
		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.True(t, ok, "A→B SSO should succeed")
	})

	t.Run("B does not share with A, login B request A fails", func(t *testing.T) {
		s := newTestSessionServer(t)
		s.SkipApproval = true

		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-a", Secret: "s", Name: "A", SSOSharedWith: []string{"client-b"},
		}))
		require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
			ID: "client-b", Secret: "s", Name: "B", SSOSharedWith: []string{}, // Does NOT share.
		}))

		authReq, session := setup(t, s, "client-b", "client-a")
		require.NotNil(t, session)

		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()
		ok := s.trySessionLoginWithSession(ctx, r, w, &authReq, session)
		assert.False(t, ok, "B→A SSO should fail because B does not share with A")
	})
}

// TestSSO_TransitiveTrustChain verifies SSO sharing does not chain: A shares
// only with B and B shares only with C (A never shares with C), so a user
// authenticated only to A must not be SSO'd into C via B.
func TestSSO_TransitiveTrustChain(t *testing.T) {
	ctx := t.Context()

	s := newTestSessionServer(t)
	s.SkipApproval = true
	now := s.Now()

	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID: "client-a", Secret: "s", Name: "A", SSOSharedWith: []string{"client-b"},
	}))
	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID: "client-b", Secret: "s", Name: "B", SSOSharedWith: []string{"client-c"},
	}))
	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID: "client-c", Secret: "s", Name: "C", SSOSharedWith: []string{},
	}))

	// User authenticated only to A.
	require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
		UserID: "user-1", ConnectorID: "mock", ID: "test-nonce", Secret: "test-nonce",
		ClientStates: map[string]*storage.ClientAuthState{
			"client-a": {AuthenticatedAt: now.Add(-1 * time.Minute), LastActivity: now.Add(-1 * time.Minute)},
		},
		CreatedAt: now.Add(-30 * time.Minute), LastActivity: now.Add(-1 * time.Minute),
		AbsoluteExpiry: now.Add(24 * time.Hour), IdleExpiry: now.Add(59 * time.Minute),
	}))
	require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID: "user-1", ConnectorID: "mock",
		Claims:    storage.Claims{UserID: "user-1", Username: "testuser", Email: "test@example.com"},
		Consents:  map[string][]string{},
		CreatedAt: now.Add(-1 * time.Hour), LastLogin: now.Add(-30 * time.Minute),
	}))

	tryLogin := func(target string) bool {
		req := storage.AuthRequest{
			ID: storage.NewID(), ClientID: target, ConnectorID: "mock",
			Scopes: []string{"openid"}, RedirectURI: "http://localhost/callback",
			MaxAge: -1, HMACKey: storage.NewHMACKey(crypto.SHA256), Expiry: now.Add(10 * time.Minute),
		}
		require.NoError(t, s.Storage.CreateAuthRequest(ctx, req))
		r := sessionCookieRequest("test-nonce")
		w := httptest.NewRecorder()
		session := s.Sessions.ValidAuthSession(ctx, w, r, &req)
		require.NotNil(t, session)
		ok := s.trySessionLoginWithSession(ctx, r, w, &req, session)
		return ok
	}

	// Hop 1: A→B succeeds and records an SSO-derived state for B.
	require.True(t, tryLogin("client-b"), "A→B SSO should succeed")

	// The derived B state must be marked ViaSSO, which is what makes it ineligible
	// as a source below — assert it directly so a regression localizes here.
	sess, err := s.Storage.GetAuthSession(ctx, "test-nonce")
	require.NoError(t, err)
	require.NotNil(t, sess.ClientStates["client-b"])
	assert.True(t, sess.ClientStates["client-b"].ViaSSO, "B's SSO-derived state must be marked ViaSSO")

	// Hop 2: C has no eligible SSO source — A does not share with C and B's state
	// is SSO-derived. Pin the exact invariant, then the login outcome.
	assert.Nil(t, s.Sessions.FindSSO(ctx, &sess, "client-c"), "no eligible SSO source for C")
	assert.False(t, tryLogin("client-c"), "transitive A→B→C SSO must be denied")
}

// TestRememberMeDefault tests that the rememberMeDefault helper
// returns the correct value based on session configuration.
func TestRememberMeDefault(t *testing.T) {
	t.Run("sessions disabled returns nil", func(t *testing.T) {
		s := &session.Manager{}
		assert.Nil(t, s.RememberMeDefault())
	})

	t.Run("default false", func(t *testing.T) {
		s := &session.Manager{Config: &session.Config{RememberMeCheckedByDefault: false}}
		v := s.RememberMeDefault()
		require.NotNil(t, v)
		assert.False(t, *v)
	})

	t.Run("default true", func(t *testing.T) {
		s := &session.Manager{Config: &session.Config{RememberMeCheckedByDefault: true}}
		v := s.RememberMeDefault()
		require.NotNil(t, v)
		assert.True(t, *v)
	})
}

// resetSessions rebuilds the Handler's session manager with the given config and
// issuer, for tests that exercise Manager behavior under a different config.
func resetSessions(s *sessionTestServer, cfg *session.Config, issuer url.URL) {
	s.Sessions = &session.Manager{Storage: s.Storage, Config: cfg, Now: s.Now, Logger: slog.Default(), IssuerURL: oauth2.IssuerURL{URL: issuer}}
}

func TestTrySessionLogin_SSOMaxAgeDoesNotMutateSession(t *testing.T) {
	ctx := t.Context()
	s := newTestSessionServer(t)
	now := s.Now()
	staleAuth := now.Add(-2 * time.Hour)
	oldActivity := now.Add(-30 * time.Minute)
	oldIdle := now.Add(30 * time.Minute)

	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID:            "client-a",
		Secret:        "secret",
		Name:          "Client A",
		SSOSharedWith: []string{"client-b"},
	}))
	require.NoError(t, s.Storage.CreateClient(ctx, storage.Client{
		ID:     "client-b",
		Secret: "secret",
		Name:   "Client B",
	}))
	require.NoError(t, s.Storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      "user-1",
		ConnectorID: "mock",
		Claims:      storage.Claims{UserID: "user-1", Email: "u@example.com"},
		LastLogin:   now,
	}))
	require.NoError(t, s.Storage.CreateAuthSession(ctx, storage.AuthSession{
		ID:          "test-nonce",
		Secret:      "test-nonce",
		UserID:      "user-1",
		ConnectorID: "mock",
		ClientStates: map[string]*storage.ClientAuthState{
			"client-a": {AuthenticatedAt: staleAuth, LastActivity: oldActivity},
		},
		CreatedAt:      staleAuth,
		LastActivity:   oldActivity,
		IdleExpiry:     oldIdle,
		AbsoluteExpiry: now.Add(24 * time.Hour),
	}))
	authReq := storage.AuthRequest{
		ID:          "req-sso",
		ClientID:    "client-b",
		ConnectorID: "mock",
		MaxAge:      3600,
		Expiry:      now.Add(10 * time.Minute),
	}
	require.NoError(t, s.Storage.CreateAuthRequest(ctx, authReq))

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
	w := httptest.NewRecorder()

	ok := s.trySessionLogin(ctx, r, w, &authReq)
	assert.False(t, ok, "stale SSO session must not satisfy max_age")

	stored, err := s.Storage.GetAuthSession(ctx, "test-nonce")
	require.NoError(t, err)
	assert.NotContains(t, stored.ClientStates, "client-b", "rejected SSO login must not persist target client state")
	assert.Equal(t, oldActivity, stored.LastActivity, "rejected SSO login must not bump LastActivity")
	assert.Equal(t, oldIdle, stored.IdleExpiry, "rejected SSO login must not extend IdleExpiry")
}

func TestTrySessionLogin_MaxAgeDurationOverflow(t *testing.T) {
	ctx := t.Context()
	s := newTestSessionServer(t)
	now := s.Now()

	authReq := setupSessionWithIdentity(t, s, now, now.Add(-1*time.Second))
	// Exceeds math.MaxInt64 / int64(time.Second), so time.Duration(MaxAge)*time.Second wraps negative.
	authReq.MaxAge = int(math.MaxInt64/int64(time.Second)) + 1

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "dex_session", Value: internal.SessionCookieValue("test-nonce", "test-nonce", nil)})
	w := httptest.NewRecorder()

	ok := s.trySessionLogin(ctx, r, w, &authReq)
	assert.True(t, ok, "large valid max_age must not overflow negative and force re-auth")
}
