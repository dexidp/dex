package authflow

import (
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/storage"
)

// failingCallbackConnector is a CallbackConnector whose HandleCallback always
// returns the same error.
type failingCallbackConnector struct{ err error }

func (c failingCallbackConnector) LoginURL(connector.Scopes, string, string) (string, []byte, error) {
	return "", nil, nil
}

func (c failingCallbackConnector) HandleCallback(connector.Scopes, []byte, *http.Request) (connector.Identity, error) {
	return connector.Identity{}, c.err
}

// The callback renders a status that matches the cause a connector reports, so
// user outcomes and upstream failures do not read as internal faults.
func TestConnectorCallbackErrorStatus(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantInBody string
	}{
		{
			name:       "access denied renders 403",
			err:        &connector.AccessDeniedError{Description: "the user denied the request"},
			wantStatus: http.StatusForbidden,
			wantInBody: "denied",
		},
		{
			name:       "wrapped access denied still renders 403",
			err:        fmt.Errorf("oidc: %w", &connector.AccessDeniedError{}),
			wantStatus: http.StatusForbidden,
			wantInBody: "denied",
		},
		{
			name:       "rejected authorization code renders 400",
			err:        &connector.InvalidGrantError{Err: errors.New("code expired")},
			wantStatus: http.StatusBadRequest,
			wantInBody: "expired",
		},
		{
			name:       "no verified email renders 403",
			err:        &connector.NoVerifiedEmailError{UserID: "user-1"},
			wantStatus: http.StatusForbidden,
			wantInBody: "verified primary email",
		},
		{
			name:       "missing required groups renders 403",
			err:        &connector.UserNotInRequiredGroupsError{UserID: "user-1", Groups: []string{"g1"}},
			wantStatus: http.StatusForbidden,
			wantInBody: "required groups",
		},
		{
			name:       "unreachable provider renders 502",
			err:        &connector.UpstreamUnavailableError{Err: errors.New("connect: connection refused")},
			wantStatus: http.StatusBadGateway,
			wantInBody: "unavailable",
		},
		{
			name:       "unclassified provider error renders 500",
			err:        &connector.OAuth2Error{Code: "invalid_request", Description: "bad request"},
			wantStatus: http.StatusInternalServerError,
			wantInBody: "Authentication failed",
		},
		{
			name:       "internal error still renders 500",
			err:        errors.New("boom"),
			wantStatus: http.StatusInternalServerError,
			wantInBody: "Authentication failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, s := newTestHandler(t, func(c *testFlowConfig) {
				c.Connectors = connectors.NewCache(t.Context(), c.Storage, func(storage.Connector) (connector.Connector, error) {
					return failingCallbackConnector{err: tc.err}, nil
				})
			})

			require.NoError(t, s.Storage.CreateAuthRequest(t.Context(), storage.AuthRequest{
				ID:          "login-req",
				ClientID:    "example-app",
				Expiry:      time.Now().Add(time.Hour),
				ConnectorID: "mock",
			}))

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/callback/mock?state=login-req", nil))

			resp := rr.Result()
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			require.Equal(t, tc.wantStatus, resp.StatusCode)
			require.Contains(t, string(body), tc.wantInBody)
		})
	}
}

// The callback page names the parameter the identity provider didn't send back.
func TestConnectorCallbackMissingState(t *testing.T) {
	tests := []struct {
		method     string
		wantInBody string
	}{
		{method: http.MethodGet, wantInBody: "The identity provider didn't return the state parameter."},
		{method: http.MethodPost, wantInBody: "The identity provider didn't return the RelayState parameter."},
	}

	httpServer, s := newTestHandler(t, nil)
	defer httpServer.Close()

	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(tc.method, "/callback", nil))

			require.Equal(t, http.StatusBadRequest, rr.Code)
			require.Contains(t, html.UnescapeString(rr.Body.String()), tc.wantInBody)
		})
	}
}

// scopesRecordingConnector is a CallbackConnector that records the scopes it
// was called with.
type scopesRecordingConnector struct {
	loginURL *connector.Scopes
	callback *connector.Scopes
}

func (c scopesRecordingConnector) LoginURL(s connector.Scopes, callbackURL, state string) (string, []byte, error) {
	*c.loginURL = s
	return callbackURL + "?state=" + state, nil, nil
}

func (c scopesRecordingConnector) HandleCallback(s connector.Scopes, _ []byte, _ *http.Request) (connector.Identity, error) {
	*c.callback = s
	identity := connector.Identity{UserID: "user-1", Username: "User", Email: "user@example.com", EmailVerified: true}
	if s.Groups {
		identity.Groups = []string{"admins"}
	}
	return identity, nil
}

// With sessions enabled the identity of a login is reused for other clients of
// the session, so the connector is asked for groups even when the client that
// started the login did not request them.
func TestLoginAsksForGroupsWithSessions(t *testing.T) {
	tests := []struct {
		name       string
		sessions   *session.Config
		scopes     []string
		wantGroups bool
	}{
		{
			name:       "sessions disabled, no groups scope",
			scopes:     []string{"openid", "email"},
			wantGroups: false,
		},
		{
			name:       "sessions disabled, groups scope",
			scopes:     []string{"openid", "groups"},
			wantGroups: true,
		},
		{
			name:       "sessions enabled, no groups scope",
			sessions:   &session.Config{CookieName: "dex_session", AbsoluteLifetime: 24 * time.Hour, ValidIfNotUsedFor: time.Hour},
			scopes:     []string{"openid", "email"},
			wantGroups: true,
		},
		{
			name:       "sessions enabled, groups scope",
			sessions:   &session.Config{CookieName: "dex_session", AbsoluteLifetime: 24 * time.Hour, ValidIfNotUsedFor: time.Hour},
			scopes:     []string{"openid", "groups"},
			wantGroups: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var loginURL, callback connector.Scopes
			_, s := newTestHandler(t, func(c *testFlowConfig) {
				c.SessionConfig = tc.sessions
				c.Connectors = connectors.NewCache(t.Context(), c.Storage, func(storage.Connector) (connector.Connector, error) {
					return scopesRecordingConnector{loginURL: &loginURL, callback: &callback}, nil
				})
			})

			require.NoError(t, s.Storage.CreateClient(t.Context(), storage.Client{
				ID: "cli", Secret: "secret", Name: "cli", RedirectURIs: []string{"https://example.com/cb"},
			}))

			q := url.Values{
				"client_id":     {"cli"},
				"redirect_uri":  {"https://example.com/cb"},
				"response_type": {"code"},
				"scope":         {strings.Join(tc.scopes, " ")},
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/auth/mock?"+q.Encode(), nil))
			require.Equal(t, http.StatusFound, rr.Code)
			require.Equal(t, tc.wantGroups, loginURL.Groups)

			location, err := url.Parse(rr.Header().Get("Location"))
			require.NoError(t, err)
			authReqID := location.Query().Get("state")
			require.NotEmpty(t, authReqID)

			rr = httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/callback/mock?state="+authReqID, nil))
			require.Equal(t, http.StatusSeeOther, rr.Code)
			require.Equal(t, tc.wantGroups, callback.Groups)

			// The identity that later logins of the session reuse.
			authReq, err := s.Storage.GetAuthRequest(t.Context(), authReqID)
			require.NoError(t, err)
			require.True(t, authReq.LoggedIn)
			if tc.wantGroups {
				require.Equal(t, []string{"admins"}, authReq.Claims.Groups)
			} else {
				require.Empty(t, authReq.Claims.Groups)
			}

			if tc.sessions != nil {
				ui, err := s.Storage.GetUserIdentity(t.Context(), "user-1", "mock")
				require.NoError(t, err)
				require.Equal(t, []string{"admins"}, ui.Claims.Groups)
			}
		})
	}
}
