package anyoauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
)

const (
	testClientID     = "test-client-id"
	testClientSecret = "test-client-secret"
	testCallbackURL  = "https://dex.example.com/callback"
	testState        = "state-0123456789abcdef"
	testCode         = "test-authorization-code"
	testAccessToken  = "aop_test_access_token"
)

const defaultProfileJSON = `{
	"subject": "usr_subject_123",
	"provider": "google",
	"providerSubject": "google-subject-123",
	"name": "Ada Lovelace",
	"username": "ada",
	"email": "ada@example.com",
	"emailVerified": true,
	"avatarUrl": "https://example.com/avatar.png"
}`

const defaultTokenJSON = `{
	"access_token": "` + testAccessToken + `",
	"token_type": "Bearer",
	"expires_in": 900,
	"scope": "profile"
}`

type mockAnyOAuth struct {
	mu sync.Mutex

	tokenStatus   int
	tokenBody     string
	profileStatus int
	profileBody   string

	tokenRequest  url.Values
	profileAuth   string
	profileAccept string
	profileCalls  int
}

func newMockAnyOAuth(t *testing.T, profileJSON string) (*httptest.Server, *mockAnyOAuth) {
	t.Helper()
	m := &mockAnyOAuth{
		tokenStatus:   http.StatusOK,
		tokenBody:     defaultTokenJSON,
		profileStatus: http.StatusOK,
		profileBody:   profileJSON,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}

		m.mu.Lock()
		m.tokenRequest = r.PostForm
		status, body := m.tokenStatus, m.tokenBody
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("/v1/profile", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.profileCalls++
		m.profileAuth = r.Header.Get("Authorization")
		m.profileAccept = r.Header.Get("Accept")
		status, body := m.profileStatus, m.profileBody
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, m
}

func (m *mockAnyOAuth) setTokenResponse(status int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokenStatus = status
	m.tokenBody = body
}

func (m *mockAnyOAuth) setProfileResponse(status int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.profileStatus = status
	m.profileBody = body
}

func (m *mockAnyOAuth) tokenForm() url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokenRequest
}

func (m *mockAnyOAuth) profileRequest() (auth, accept string, calls int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.profileAuth, m.profileAccept, m.profileCalls
}

func newTestConnector(t *testing.T, baseURL string, configure ...func(*Config)) *anyoauthConnector {
	t.Helper()
	cfg := Config{
		ClientID:     testClientID,
		ClientSecret: testClientSecret,
		RedirectURI:  testCallbackURL,
		BaseURL:      baseURL,
	}
	for _, fn := range configure {
		fn(&cfg)
	}

	conn, err := cfg.Open("anyoauth-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	c, ok := conn.(*anyoauthConnector)
	require.True(t, ok)
	return c
}

func newCallbackRequest(query string) *http.Request {
	return httptest.NewRequest(http.MethodGet, testCallbackURL+"?"+query, nil)
}

func TestOpen(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		c := newTestConnector(t, "")
		assert.Equal(t, defaultBaseURL, c.baseURL)
		assert.Equal(t, defaultProvider, c.provider)
		assert.Equal(t, testClientID, c.clientID)
		assert.Equal(t, testClientSecret, c.clientSecret)
		assert.Equal(t, testCallbackURL, c.redirectURI)
		assert.NotNil(t, c.httpClient)
		assert.NotNil(t, c.logger)
	})

	t.Run("explicit provider and base URL", func(t *testing.T) {
		c := newTestConnector(t, "https://auth.example.com/", func(cfg *Config) {
			cfg.Provider = "github"
		})
		assert.Equal(t, "https://auth.example.com", c.baseURL)
		assert.Equal(t, "github", c.provider)
	})

	for _, provider := range []string{"google", "github", "email"} {
		t.Run("accepts provider "+provider, func(t *testing.T) {
			c := newTestConnector(t, "https://api.anyoauth.com", func(cfg *Config) {
				cfg.Provider = provider
			})
			assert.Equal(t, provider, c.provider)
		})
	}

	t.Run("rejects unsupported provider", func(t *testing.T) {
		cfg := Config{
			ClientID:     testClientID,
			ClientSecret: testClientSecret,
			RedirectURI:  testCallbackURL,
			Provider:     "gitlab",
		}
		_, err := cfg.Open("anyoauth-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported provider")
	})

	tests := []struct {
		name    string
		baseURL string
		want    string
		wantErr string
	}{
		{
			name:    "https",
			baseURL: "https://api.anyoauth.com/",
			want:    "https://api.anyoauth.com",
		},
		{
			name:    "https with path",
			baseURL: "https://internal.example.com/anyoauth/",
			want:    "https://internal.example.com/anyoauth",
		},
		{
			name:    "http loopback ipv4",
			baseURL: "http://127.0.0.1:8080",
			want:    "http://127.0.0.1:8080",
		},
		{
			name:    "http loopback localhost",
			baseURL: "http://localhost:8080/",
			want:    "http://localhost:8080",
		},
		{
			name:    "http loopback ipv6",
			baseURL: "http://[::1]:8080",
			want:    "http://[::1]:8080",
		},
		{
			name:    "http non-loopback rejected",
			baseURL: "http://api.anyoauth.com",
			wantErr: "must use https",
		},
		{
			name:    "unsupported scheme rejected",
			baseURL: "ftp://api.anyoauth.com",
			wantErr: "must use https",
		},
		{
			name:    "missing host rejected",
			baseURL: "https://",
			wantErr: "must include a host",
		},
		{
			name:    "query rejected",
			baseURL: "https://api.anyoauth.com?foo=bar",
			wantErr: "must not include",
		},
		{
			name:    "fragment rejected",
			baseURL: "https://api.anyoauth.com#fragment",
			wantErr: "must not include",
		},
		{
			name:    "userinfo rejected",
			baseURL: "https://user:pass@api.anyoauth.com",
			wantErr: "must not include",
		},
	}
	for _, tt := range tests {
		t.Run("baseURL "+tt.name, func(t *testing.T) {
			cfg := Config{
				ClientID:     testClientID,
				ClientSecret: testClientSecret,
				RedirectURI:  testCallbackURL,
				BaseURL:      tt.baseURL,
			}
			conn, err := cfg.Open("anyoauth-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, conn)
				return
			}
			require.NoError(t, err)
			c, ok := conn.(*anyoauthConnector)
			require.True(t, ok)
			assert.Equal(t, tt.want, c.baseURL)
		})
	}
}

func TestLoginURL(t *testing.T) {
	srv, _ := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	loginURL, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
	require.NoError(t, err)

	u, err := url.Parse(loginURL)
	require.NoError(t, err)
	assert.Equal(t, srv.URL+"/authorize", u.Scheme+"://"+u.Host+u.Path)

	q := u.Query()
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, testClientID, q.Get("client_id"))
	assert.Equal(t, testCallbackURL, q.Get("redirect_uri"))
	assert.Equal(t, testState, q.Get("state"))
	assert.Equal(t, "google", q.Get("provider"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.Empty(t, q.Get("scope"))

	challenge := q.Get("code_challenge")
	assert.Regexp(t, regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`), challenge)

	var data connectorData
	require.NoError(t, json.Unmarshal(connData, &data))
	assert.Regexp(t, regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`), data.CodeVerifier)

	sum := sha256.Sum256([]byte(data.CodeVerifier))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
	assert.NotEqual(t, data.CodeVerifier, challenge)
}

func TestLoginURLUsesConfiguredProvider(t *testing.T) {
	srv, _ := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL, func(cfg *Config) {
		cfg.Provider = "github"
	})

	loginURL, _, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
	require.NoError(t, err)

	u, err := url.Parse(loginURL)
	require.NoError(t, err)
	assert.Equal(t, "github", u.Query().Get("provider"))
	assert.Equal(t, "S256", u.Query().Get("code_challenge_method"))
}

func TestLoginURLRejectsRedirectURIMismatch(t *testing.T) {
	srv, _ := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	loginURL, connData, err := c.LoginURL(connector.Scopes{}, "https://dex.example.com/other", testState)
	require.Error(t, err)
	assert.Empty(t, loginURL)
	assert.Nil(t, connData)
	assert.Contains(t, err.Error(), "expected callback URL")
}

func TestHandleCallback(t *testing.T) {
	srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	loginURL, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
	require.NoError(t, err)
	u, err := url.Parse(loginURL)
	require.NoError(t, err)
	challenge := u.Query().Get("code_challenge")

	req := newCallbackRequest("code=" + testCode + "&state=" + testState)
	identity, err := c.HandleCallback(connector.Scopes{}, connData, req)
	require.NoError(t, err)

	assert.Equal(t, "usr_subject_123", identity.UserID)
	assert.Equal(t, "Ada Lovelace", identity.Username)
	assert.Equal(t, "ada", identity.PreferredUsername)
	assert.Equal(t, "ada@example.com", identity.Email)
	assert.True(t, identity.EmailVerified)
	assert.Empty(t, identity.Groups)
	assert.Nil(t, identity.ConnectorData)

	// The token exchange is form-encoded and carries the PKCE verifier matching
	// the challenge from the authorization URL.
	form := mock.tokenForm()
	assert.Equal(t, "authorization_code", form.Get("grant_type"))
	assert.Equal(t, testClientID, form.Get("client_id"))
	assert.Equal(t, testClientSecret, form.Get("client_secret"))
	assert.Equal(t, testCode, form.Get("code"))
	assert.Equal(t, testCallbackURL, form.Get("redirect_uri"))

	var data connectorData
	require.NoError(t, json.Unmarshal(connData, &data))
	assert.Equal(t, data.CodeVerifier, form.Get("code_verifier"))
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), challenge)

	auth, accept, calls := mock.profileRequest()
	assert.Equal(t, 1, calls)
	assert.Equal(t, "Bearer "+testAccessToken, auth)
	assert.Equal(t, "application/json", accept)
}

func TestHandleCallbackUsernameFallbacks(t *testing.T) {
	tests := []struct {
		name              string
		profileJSON       string
		wantUsername      string
		wantPref          string
		wantEmail         string
		wantEmailVerified bool
	}{
		{
			name:              "name",
			profileJSON:       `{"subject":"s1","name":"Ada Lovelace","username":"ada","email":"ada@example.com","emailVerified":true}`,
			wantUsername:      "Ada Lovelace",
			wantPref:          "ada",
			wantEmail:         "ada@example.com",
			wantEmailVerified: true,
		},
		{
			name:         "username when name is missing",
			profileJSON:  `{"subject":"s1","username":"ada","email":"ada@example.com"}`,
			wantUsername: "ada",
			wantPref:     "ada",
			wantEmail:    "ada@example.com",
		},
		{
			name:         "username when name is null",
			profileJSON:  `{"subject":"s1","name":null,"username":"ada","email":"ada@example.com"}`,
			wantUsername: "ada",
			wantPref:     "ada",
			wantEmail:    "ada@example.com",
		},
		{
			name:         "email when name and username are missing",
			profileJSON:  `{"subject":"s1","email":"ada@example.com"}`,
			wantUsername: "ada@example.com",
			wantPref:     "",
			wantEmail:    "ada@example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newMockAnyOAuth(t, tt.profileJSON)
			c := newTestConnector(t, srv.URL)

			_, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
			require.NoError(t, err)

			identity, err := c.HandleCallback(connector.Scopes{}, connData, newCallbackRequest("code="+testCode+"&state="+testState))
			require.NoError(t, err)

			assert.Equal(t, "s1", identity.UserID)
			assert.Equal(t, tt.wantUsername, identity.Username)
			assert.Equal(t, tt.wantPref, identity.PreferredUsername)
			assert.Equal(t, tt.wantEmail, identity.Email)
			assert.Equal(t, tt.wantEmailVerified, identity.EmailVerified)
		})
	}
}

func TestHandleCallbackProviderError(t *testing.T) {
	srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	req := newCallbackRequest("error=access_denied&error_description=user+cancelled&state=" + testState)
	_, err := c.HandleCallback(connector.Scopes{}, nil, req)
	require.Error(t, err)

	var accessDenied *connector.AccessDeniedError
	require.True(t, errors.As(err, &accessDenied))
	assert.Equal(t, "user cancelled", accessDenied.Description)

	_, _, calls := mock.profileRequest()
	assert.Zero(t, calls)
	assert.Empty(t, mock.tokenForm())

	req = newCallbackRequest("error=invalid_request&error_description=missing+parameters")
	_, err = c.HandleCallback(connector.Scopes{}, nil, req)
	var oauthErr *connector.OAuth2Error
	require.True(t, errors.As(err, &oauthErr))
	assert.Equal(t, "invalid_request", oauthErr.Code)
}

func TestHandleCallbackExchangeErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantTarget func(error) bool
	}{
		{
			name:   "invalid grant is classified",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_grant","error_description":"Invalid, expired, or already redeemed grant."}`,
			wantTarget: func(err error) bool {
				var target *connector.InvalidGrantError
				return errors.As(err, &target)
			},
		},
		{
			name:   "server error is classified as upstream unavailable",
			status: http.StatusBadRequest,
			body:   `{"error":"server_error"}`,
			wantTarget: func(err error) bool {
				var target *connector.UpstreamUnavailableError
				return errors.As(err, &target)
			},
		},
		{
			name:   "5xx is classified as upstream unavailable",
			status: http.StatusInternalServerError,
			body:   `{"error":"internal_error"}`,
			wantTarget: func(err error) bool {
				var target *connector.UpstreamUnavailableError
				return errors.As(err, &target)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
			mock.setTokenResponse(tt.status, tt.body)
			c := newTestConnector(t, srv.URL)

			_, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
			require.NoError(t, err)

			_, err = c.HandleCallback(connector.Scopes{}, connData, newCallbackRequest("code="+testCode+"&state="+testState))
			require.Error(t, err)
			assert.True(t, tt.wantTarget(err), "unexpected error type: %T (%v)", err, err)
			assert.Contains(t, err.Error(), "anyoauth: failed to get token")
		})
	}
}

func TestHandleCallbackConnDataErrors(t *testing.T) {
	srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	tests := []struct {
		name     string
		connData []byte
		wantErr  string
	}{
		{
			name:     "missing connector data",
			connData: nil,
			wantErr:  "missing connector data",
		},
		{
			name:     "invalid connector data",
			connData: []byte("{"),
			wantErr:  "unmarshal connector data",
		},
		{
			name:     "missing verifier",
			connData: []byte(`{}`),
			wantErr:  "missing the PKCE code verifier",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.HandleCallback(connector.Scopes{}, tt.connData, newCallbackRequest("code="+testCode+"&state="+testState))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	_, _, calls := mock.profileRequest()
	assert.Zero(t, calls)
	assert.Empty(t, mock.tokenForm())
}

func TestHandleCallbackProfileErrors(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantError string
	}{
		{
			name:      "non-200 status",
			status:    http.StatusUnauthorized,
			body:      `{"error":"invalid_token","message":"Profile token is invalid, expired, or revoked."}`,
			wantError: "anyoauth: get profile: unexpected status 401 Unauthorized",
		},
		{
			name:      "invalid JSON",
			status:    http.StatusOK,
			body:      `not-json`,
			wantError: "anyoauth: get profile: decode response",
		},
		{
			name:      "missing subject",
			status:    http.StatusOK,
			body:      `{"provider":"google","name":"Ada Lovelace","email":"ada@example.com"}`,
			wantError: "missing required subject",
		},
		{
			name:      "empty subject",
			status:    http.StatusOK,
			body:      `{"subject":"","provider":"google","name":"Ada Lovelace","email":"ada@example.com"}`,
			wantError: "missing required subject",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
			mock.setProfileResponse(tt.status, tt.body)
			c := newTestConnector(t, srv.URL)

			_, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
			require.NoError(t, err)

			identity, err := c.HandleCallback(connector.Scopes{}, connData, newCallbackRequest("code="+testCode+"&state="+testState))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
			assert.Equal(t, connector.Identity{}, identity)
		})
	}
}

func TestHandleCallbackTokenRequestDefaults(t *testing.T) {
	srv, mock := newMockAnyOAuth(t, defaultProfileJSON)
	c := newTestConnector(t, srv.URL)

	_, connData, err := c.LoginURL(connector.Scopes{}, testCallbackURL, testState)
	require.NoError(t, err)

	_, err = c.HandleCallback(connector.Scopes{}, connData, newCallbackRequest("code="+testCode+"&state="+testState))
	require.NoError(t, err)

	form := mock.tokenForm()
	assert.Equal(t, "authorization_code", form.Get("grant_type"))
	assert.NotEmpty(t, form.Get("code_verifier"))
	assert.NotContains(t, form, "refresh_token")
	assert.NotContains(t, form, "scope")
}
