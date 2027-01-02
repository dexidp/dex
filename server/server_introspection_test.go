package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/backchannel"
	"github.com/dexidp/dex/server/grants"
	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/introspection"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func toJSON(a interface{}) string {
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}

	return string(b)
}

func mockTestStorage(t *testing.T, s storage.Storage, now time.Time) {
	ctx := t.Context()
	c := storage.Client{
		ID:           "test",
		Secret:       "barfoo",
		RedirectURIs: []string{"foo://bar.com/", "https://auth.example.com"},
		Name:         "dex client",
		LogoURL:      "https://goo.gl/JIyzIC",
	}

	err := s.CreateClient(ctx, c)
	require.NoError(t, err)

	c1 := storage.Connector{
		ID:   "test",
		Type: "mockPassword",
		Name: "mockPassword",
		Config: []byte(`{
"username": "test",
"password": "test"
}`),
	}

	err = s.CreateConnector(ctx, c1)
	require.NoError(t, err)

	err = s.CreateRefresh(ctx, storage.RefreshToken{
		ID:            "test",
		Token:         "bar",
		ObsoleteToken: "",
		Nonce:         "foo",
		ClientID:      "test",
		ConnectorID:   "test",
		Scopes:        []string{"openid", "email", "profile"},
		CreatedAt:     now.UTC().Truncate(time.Millisecond),
		LastUsed:      now.UTC().Truncate(time.Millisecond),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		ConnectorData: []byte(`{"some":"data"}`),
	})
	require.NoError(t, err)

	err = s.CreateRefresh(ctx, storage.RefreshToken{
		ID:            "expired",
		Token:         "bar",
		ObsoleteToken: "",
		Nonce:         "foo",
		ClientID:      "test",
		ConnectorID:   "test",
		Scopes:        []string{"openid", "email", "profile"},
		CreatedAt:     now.AddDate(-1, 0, 0).UTC().Truncate(time.Millisecond),
		LastUsed:      now.AddDate(-1, 0, 0).UTC().Truncate(time.Millisecond),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		ConnectorData: []byte(`{"some":"data"}`),
	})
	require.NoError(t, err)

	err = s.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "1",
		ConnID: "test",
		Refresh: map[string]*storage.RefreshTokenRef{
			"test":    {ID: "test", ClientID: "test"},
			"expired": {ID: "expired", ClientID: "test"},
		},
		ConnectorData: nil,
	})
	require.NoError(t, err)
}

func getIntrospectionValue(issuerURL url.URL, issuedAt time.Time, expiry time.Time, tokenUse string) *introspection.Introspection {
	trueValue := true
	return &introspection.Introspection{
		Active:    true,
		ClientID:  "test",
		Subject:   "CgExEgR0ZXN0",
		Expiry:    expiry.Unix(),
		IssuedAt:  issuedAt.Unix(),
		NotBefore: issuedAt.Unix(),
		Audience: []string{
			"test",
		},
		Issuer:    issuerURL.String(),
		TokenType: "Bearer",
		TokenUse:  tokenUse,
		Extra: introspection.IntrospectionExtra{
			Email:         "jane.doe@example.com",
			EmailVerified: &trueValue,
			Groups: []string{
				"a",
				"b",
			},
			Name: "jane",
		},
	}
}

func TestHandleIntrospect(t *testing.T) {
	t0 := time.Now()

	ctx := t.Context()

	// Setup a dex server.
	now := func() time.Time { return t0 }

	refreshTokenPolicy := tokens.NewRefreshStrategy(true, 24*time.Hour, 0, 0, now)

	httpServer, s := newTestServer(t, func(c *Config) {
		c.Issuer += "/non-root-path"
		c.RefreshTokenPolicy = refreshTokenPolicy
		c.Now = now
	})
	defer httpServer.Close()

	mockTestStorage(t, s.storage, t0)
	require.NoError(t, s.storage.UpdateRefreshToken(ctx, "test", func(old storage.RefreshToken) (storage.RefreshToken, error) {
		old.Scopes = append(old.Scopes, "groups")
		return old, nil
	}))

	activeAccessToken, expiry, err := s.issuer.SignIDToken(ctx, tokens.Authorization{
		Client: storage.Client{ID: "test"},
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		Scopes:      []string{"openid", "email", "profile", "groups"},
		Nonce:       "foo",
		ConnectorID: "test",
	}, "", "")
	require.NoError(t, err)

	activeRefreshToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: "test", Token: "bar"})
	require.NoError(t, err)
	expiredRefreshToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: "expired", Token: "bar"})
	require.NoError(t, err)

	inactiveResponse := "{\"active\":false}\n"
	badRequestResponse := `{"error":"invalid_request","error_description":"The POST body can not be empty."}`

	tests := []struct {
		testName           string
		token              string
		tokenType          string
		response           string
		responseStatusCode int
	}{
		// No token
		{
			testName:           "No token",
			response:           badRequestResponse,
			responseStatusCode: 400,
		},
		// Access token tests
		{
			testName:           "Access Token: active",
			token:              activeAccessToken,
			response:           toJSON(getIntrospectionValue(s.issuerURL.URL, t0, expiry, "access_token")),
			responseStatusCode: 200,
		},
		{
			testName:           "Access Token: wrong",
			token:              "fake-token",
			response:           inactiveResponse,
			responseStatusCode: 200,
		},
		// Refresh token tests
		{
			testName:           "Refresh Token: active",
			token:              activeRefreshToken,
			response:           toJSON(getIntrospectionValue(s.issuerURL.URL, t0, t0.Add(refreshTokenPolicy.AbsoluteLifetime()), "refresh_token")),
			responseStatusCode: 200,
		},
		{
			testName:           "Refresh Token: expired",
			token:              expiredRefreshToken,
			response:           inactiveResponse,
			responseStatusCode: 200,
		},
		{
			testName:           "Refresh Token: active => false (wrong)",
			token:              "fake-token",
			response:           inactiveResponse,
			responseStatusCode: 200,
		},
	}

	for _, tc := range tests {
		t.Run(tc.testName, func(t *testing.T) {
			data := url.Values{}
			if tc.token != "" {
				data.Set("token", tc.token)
			}
			if tc.tokenType != "" {
				data.Set("token_type_hint", tc.tokenType)
			}

			u, err := url.Parse(s.issuerURL.String())
			if err != nil {
				t.Fatalf("Could not parse issuer URL %v", err)
			}
			u.Path = path.Join(u.Path, "token", "introspect")

			req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(data.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)

			if rr.Code != tc.responseStatusCode {
				t.Errorf("%s: Unexpected Response Type.  Expected %v got %v", tc.testName, tc.responseStatusCode, rr.Code)
			}

			result, _ := io.ReadAll(rr.Body)
			if string(result) != tc.response {
				t.Errorf("%s: Unexpected Response.  Expected %q got %q", tc.testName, tc.response, result)
			}
		})
	}
}

func TestHandleIntrospectAccessTokenDeletedClient(t *testing.T) {
	ctx := t.Context()
	now := time.Now

	httpServer, s := newTestServer(t, func(c *Config) {
		c.Now = now
	})
	defer httpServer.Close()

	mockTestStorage(t, s.storage, time.Now())

	accessToken, _, err := s.issuer.SignIDToken(ctx, tokens.Authorization{
		Client: storage.Client{ID: "test"},
		Claims: storage.Claims{
			UserID:   "1",
			Username: "jane",
			Email:    "jane.doe@example.com",
		},
		Scopes:      []string{"openid", "email", "profile"},
		ConnectorID: "test",
	}, "", "")
	require.NoError(t, err)

	// Delete the client the token was issued for. The access token itself stays
	// a valid JWT, but its client can no longer be resolved from storage.
	require.NoError(t, s.storage.DeleteClient(ctx, "test"))

	data := url.Values{}
	data.Set("token", accessToken)

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "token", "introspect")

	req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)

	// RFC 7662 §2.2: a token that does not resolve on this server is reported as
	// inactive with a 200, not as a server error.
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "{\"active\":false}\n", rr.Body.String())
}

func TestHandleIntrospectRefreshTokenWithoutAbsoluteLifetime(t *testing.T) {
	// The test server's default refresh policy has no absolute lifetime, so the
	// refresh token never expires on a fixed date.
	httpServer, s := newTestServer(t, nil)
	defer httpServer.Close()

	mockTestStorage(t, s.storage, time.Now())

	refreshToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: "test", Token: "bar"})
	require.NoError(t, err)

	data := url.Values{}
	data.Set("token", refreshToken)

	req := httptest.NewRequest(http.MethodPost, s.issuerURL.JoinPath("token", "introspect").String(), bytes.NewBufferString(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Equal(t, true, resp["active"])
	require.Equal(t, "refresh_token", resp["token_use"])
	require.Contains(t, resp, "iat")
	require.NotContains(t, resp, "exp", "a refresh token without an absolute lifetime must not report an expiry")
}

func TestHandleIntrospectRefreshTokenGroupsScope(t *testing.T) {
	for _, tc := range []struct {
		scopes []string
		want   any
	}{
		{scopes: []string{"openid", "offline_access"}},
		{scopes: []string{"openid", "offline_access", "groups"}, want: []any{"admins"}},
	} {
		t.Run(strings.Join(tc.scopes, " "), func(t *testing.T) {
			httpServer, s := newTestServerWithSessions(t, nil)
			defer httpServer.Close()

			mockTestStorage(t, s.storage, time.Now())
			require.NoError(t, s.storage.UpdateRefreshToken(t.Context(), "test", func(old storage.RefreshToken) (storage.RefreshToken, error) {
				old.Scopes = tc.scopes
				old.Claims.Groups = []string{"admins"}
				return old, nil
			}))
			refreshToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: "test", Token: "bar"})
			require.NoError(t, err)

			data := url.Values{"token": {refreshToken}}
			req := httptest.NewRequest(http.MethodPost, s.issuerURL.JoinPath("token", "introspect").String(), strings.NewReader(data.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)

			var resp map[string]any
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
			require.Equal(t, true, resp["active"])
			require.Equal(t, tc.want, resp["ext"].(map[string]any)["groups"])
		})
	}
}

// TestHandleIntrospectTypedAccessToken checks that introspection and userinfo
// accept the at+jwt access token of a client with an ID-JAG policy.
func TestHandleIntrospectTypedAccessToken(t *testing.T) {
	httpServer, s := newTestServer(t, func(c *Config) {
		// Exercise both endpoints with an algorithm other than go-oidc's default RS256.
		localConfig := signer.LocalConfig{KeysRotationPeriod: "1h", Algorithm: jose.ES256}
		sig, err := localConfig.Open(t.Context(), c.Storage, time.Hour, time.Now, c.Logger)
		require.NoError(t, err)
		c.Signer = sig
		c.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{"test": {}}}
	})
	defer httpServer.Close()

	mockTestStorage(t, s.storage, time.Now())

	accessToken, _, err := s.issuer.SignAccessToken(t.Context(), tokens.Authorization{
		Client: storage.Client{ID: "test"},
		Claims: storage.Claims{
			UserID:   "1",
			Username: "jane",
			Email:    "jane.doe@example.com",
		},
		Scopes:      []string{"openid", "email", "profile"},
		ConnectorID: "test",
	})
	require.NoError(t, err)
	require.Equal(t, "at+jwt", tokenTyp(t, accessToken))

	userinfoURL, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	userinfoURL.Path = path.Join(userinfoURL.Path, "userinfo")
	userinfoReq, _ := http.NewRequest("GET", userinfoURL.String(), nil)
	userinfoReq.Header.Set("Authorization", "Bearer "+accessToken)
	userinfoRR := httptest.NewRecorder()
	s.ServeHTTP(userinfoRR, userinfoReq)
	require.Equal(t, http.StatusOK, userinfoRR.Code, "userinfo: %s", userinfoRR.Body.String())

	data := url.Values{}
	data.Set("token", accessToken)

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "token", "introspect")

	req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Equal(t, true, resp["active"], "body: %s", rr.Body.String())
	require.Equal(t, "access_token", resp["token_use"])
}

// A session-bound client's refresh token must introspect as inactive once the
// session it was issued under has ended, the same judgment the refresh grant
// makes. A standalone client's token outlives the session by design.
func TestHandleIntrospectRefreshTokenSessionBinding(t *testing.T) {
	ctx := t.Context()

	httpServer, s := newTestServerWithSessions(t, nil)
	defer httpServer.Close()

	mockTestStorage(t, s.storage, time.Now())

	// The refresh token was issued under a browser session.
	require.NoError(t, s.storage.UpdateOfflineSessions(ctx, "1", "test",
		func(old storage.OfflineSessions) (storage.OfflineSessions, error) {
			old.Refresh["test"].SessionID = "sid"
			return old, nil
		}))

	// That session has since ended by timeout: the row is still stored, but both
	// expiries are in the past.
	past := time.Now().Add(-time.Hour)
	require.NoError(t, s.storage.CreateAuthSession(ctx, storage.AuthSession{
		ID: "sid", Secret: testSessionSecret("sid"),
		UserID: "1", ConnectorID: "test",
		CreatedAt: past, LastActivity: past,
		AbsoluteExpiry: past, IdleExpiry: past,
	}))

	refreshToken, err := internal.Marshal(&internal.RefreshToken{RefreshId: "test", Token: "bar"})
	require.NoError(t, err)

	introspect := func() string {
		data := url.Values{}
		data.Set("token", refreshToken)

		u, err := url.Parse(s.issuerURL.String())
		require.NoError(t, err)
		u.Path = path.Join(u.Path, "token", "introspect")

		req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(data.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)

		result, err := io.ReadAll(rr.Body)
		require.NoError(t, err)
		return string(result)
	}

	// Standalone client: the ended session changes nothing.
	require.Contains(t, introspect(), `"active":true`)

	require.NoError(t, s.storage.UpdateClient(ctx, "test",
		func(old storage.Client) (storage.Client, error) {
			old.RefreshTokenLifetime = storage.RefreshTokenLifetimeSession
			return old, nil
		}))

	// Session-bound client: the token ended with the session.
	require.Equal(t, "{\"active\":false}\n", introspect())

	// Bound client whose offline-session row is gone: grant refuses; introspection
	// must report inactive (not 500).
	require.NoError(t, s.storage.DeleteOfflineSessions(ctx, "1", "test"))
	require.Equal(t, "{\"active\":false}\n", introspect())

	// Bound client with a reference that carries no sid (minted outside a browser
	// flow): there is no session to judge, so the token stays active.
	require.NoError(t, s.storage.CreateOfflineSessions(ctx, storage.OfflineSessions{
		UserID: "1",
		ConnID: "test",
		Refresh: map[string]*storage.RefreshTokenRef{
			"test": {ID: "test", ClientID: "test"},
		},
	}))
	require.Contains(t, introspect(), `"active":true`)
}

// TestHandleIntrospectEdDSA drives the full introspection endpoint with an
// EdDSA-signed access token. It is a regression test for guessTokenType: without
// SupportedSigningAlgs on its verifier config, go-oidc defaults to RS256 only and
// rejects the EdDSA token, so the access token is mis-classified as a refresh
// token and introspection returns active: false.
func TestHandleIntrospectEdDSA(t *testing.T) {
	t0 := time.Now()

	ctx := t.Context()

	now := func() time.Time { return t0 }

	logger := newLogger(t)

	refreshTokenPolicy := tokens.NewRefreshStrategy(true, 24*time.Hour, 0, 0, now)

	localConfig := signer.LocalConfig{
		KeysRotationPeriod: time.Hour.String(),
		Algorithm:          jose.EdDSA,
	}
	eddsaSigner, err := localConfig.Open(ctx, memory.New(logger), time.Hour, now, logger)
	require.NoError(t, err)

	httpServer, s := newTestServer(t, func(c *Config) {
		c.Issuer += "/non-root-path"
		c.RefreshTokenPolicy = refreshTokenPolicy
		c.Now = now
		c.Signer = eddsaSigner
	})
	defer httpServer.Close()

	mockTestStorage(t, s.storage, t0)

	activeAccessToken, expiry, err := s.issuer.SignIDToken(ctx, tokens.Authorization{
		Client: storage.Client{ID: "test"},
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		Scopes:      []string{"openid", "email", "profile", "groups"},
		Nonce:       "foo",
		ConnectorID: "test",
	}, "", "")
	require.NoError(t, err)

	// The full /token/introspect endpoint must report the EdDSA access token as
	// active, which only happens if guessTokenType classified it as an access token.
	data := url.Values{}
	data.Set("token", activeAccessToken)

	u, err := url.Parse(s.issuerURL.String())
	require.NoError(t, err)
	u.Path = path.Join(u.Path, "token", "introspect")

	req, _ := http.NewRequest("POST", u.String(), bytes.NewBufferString(data.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)

	require.Equal(t, 200, rr.Code)
	require.JSONEq(t, toJSON(getIntrospectionValue(s.issuerURL.URL, t0, expiry, "access_token")), rr.Body.String())
}

// A logout token is signed with the same keys as an access token, but no
// endpoint may take it for one.
func TestLogoutTokenIsNotAnAccessToken(t *testing.T) {
	received := make(chan string, 1)
	rp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.PostFormValue("logout_token")
	}))
	defer rp.Close()

	var keys signer.Signer
	httpServer, s := newTestServer(t, func(c *Config) {
		keys = c.Signer
		require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: "client", Secret: "secret", BackchannelLogoutURI: rp.URL}))
	})
	defer httpServer.Close()

	notifier := &backchannel.Notifier{Storage: s.storage, Signer: keys, IssuerURL: s.issuerURL, Logger: s.logger}
	notifier.Notify(t.Context(), &storage.AuthSession{
		ID: "session", UserID: "1", ConnectorID: "mock",
		ClientStates: map[string]*storage.ClientAuthState{"client": {}},
	})
	var token string
	select {
	case token = <-received:
	case <-time.After(10 * time.Second):
		t.Fatal("no logout token delivered")
	}
	require.Equal(t, "logout+jwt", tokenTyp(t, token))

	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token/introspect", bytes.NewBufferString(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.JSONEq(t, `{"active":false}`, rr.Body.String())

	req = httptest.NewRequest(http.MethodGet, httpServer.URL+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())
}

// A token this server signed without an audience names no client. That is a
// server error, not an inactive token.
func TestHandleIntrospectAccessTokenWithoutAudience(t *testing.T) {
	var keys signer.Signer
	httpServer, s := newTestServer(t, func(c *Config) { keys = c.Signer })
	defer httpServer.Close()

	payload, err := json.Marshal(map[string]any{
		"iss": s.issuerURL.String(),
		"sub": "1",
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	token, err := keys.Sign(t.Context(), payload)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token/introspect", bytes.NewBufferString(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	require.Equal(t, http.StatusInternalServerError, rr.Code, rr.Body.String())
}
