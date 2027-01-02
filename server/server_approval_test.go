package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

func TestSkipApprovalWithExistingConsent(t *testing.T) {
	ctx := t.Context()
	setSessionsEnabled(t, true)

	connID := "mock"
	authReqID := "test-consent-skip"
	expiry := time.Now().Add(100 * time.Second)

	tests := []struct {
		name        string
		consents    map[string][]string
		scopes      []string
		clientID    string
		forcePrompt bool
		wantPath    string
	}{
		{
			name:     "Existing consent covers requested scopes",
			consents: map[string][]string{"test": {"email", "profile"}},
			scopes:   []string{"openid", "email", "profile"},
			clientID: "test",
			wantPath: "/cb",
		},
		{
			name:     "Existing consent missing a scope",
			consents: map[string][]string{"test": {"email"}},
			scopes:   []string{"openid", "email", "profile"},
			clientID: "test",
			wantPath: "/approval",
		},
		{
			name:        "Force approval overrides consent",
			consents:    map[string][]string{"test": {"email", "profile"}},
			scopes:      []string{"openid", "email", "profile"},
			clientID:    "test",
			forcePrompt: true,
			wantPath:    "/approval",
		},
		{
			name:     "No consent for this client",
			consents: map[string][]string{"other-client": {"email"}},
			scopes:   []string{"openid", "email"},
			clientID: "test",
			wantPath: "/approval",
		},
		{
			name:     "Only openid scope - skip with empty consent",
			consents: map[string][]string{"test": {}},
			scopes:   []string{"openid"},
			clientID: "test",
			wantPath: "/cb",
		},
		{
			name:     "offline_access requires consent",
			consents: map[string][]string{"test": {}},
			scopes:   []string{"openid", "offline_access"},
			clientID: "test",
			wantPath: "/approval",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, s := newTestServer(t, func(c *Config) {
				c.SkipApprovalScreen = false
				c.Now = time.Now
			})
			defer httpServer.Close()

			require.NoError(t, s.storage.CreateClient(t.Context(), storage.Client{ID: tc.clientID}))

			// Pre-create UserIdentity with consents
			require.NoError(t, s.storage.CreateUserIdentity(ctx, storage.UserIdentity{
				UserID:      "0-385-28089-0",
				ConnectorID: connID,
				Claims: storage.Claims{
					UserID:        "0-385-28089-0",
					Username:      "Kilgore Trout",
					Email:         "kilgore@kilgore.trout",
					EmailVerified: true,
				},
				Consents:  tc.consents,
				CreatedAt: time.Now(),
				LastLogin: time.Now(),
			}))

			authReq := storage.AuthRequest{
				ID:                  authReqID,
				ConnectorID:         connID,
				ClientID:            tc.clientID,
				RedirectURI:         "cb",
				Expiry:              expiry,
				ResponseTypes:       []string{oauth2.ResponseTypeCode},
				Scopes:              tc.scopes,
				ForceApprovalPrompt: tc.forcePrompt,
			}
			require.NoError(t, s.storage.CreateAuthRequest(ctx, authReq))

			rr := httptest.NewRecorder()
			reqPath := fmt.Sprintf("/callback/%s?state=%s", connID, authReqID)
			s.ServeHTTP(rr, httptest.NewRequest("GET", reqPath, nil))

			require.Equal(t, 303, rr.Code)
			_, restPath := followFlow(t, s, rr)
			require.Equal(t, tc.wantPath, restPath)
		})
	}
}

func TestConsentPersistedOnApproval(t *testing.T) {
	ctx := t.Context()
	setSessionsEnabled(t, true)

	httpServer, s := newTestServer(t, nil)
	defer httpServer.Close()

	userID := "test-user"
	connectorID := "mock"
	clientID := "test"

	// Pre-create UserIdentity (would have been created during login)
	require.NoError(t, s.storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      userID,
		ConnectorID: connectorID,
		Claims:      storage.Claims{UserID: userID},
		Consents:    make(map[string][]string),
		CreatedAt:   time.Now(),
		LastLogin:   time.Now(),
	}))

	authReq := storage.AuthRequest{
		ID:            "approval-consent-test",
		ClientID:      clientID,
		ConnectorID:   connectorID,
		ResponseTypes: []string{oauth2.ResponseTypeCode},
		RedirectURI:   "https://client.example/callback",
		Expiry:        time.Now().Add(time.Minute),
		LoggedIn:      true,
		Claims:        storage.Claims{UserID: userID},
		Scopes:        []string{"openid", "email", "profile"},
		HMACKey:       []byte("consent-test-key"),
	}
	require.NoError(t, s.storage.CreateAuthRequest(ctx, authReq))

	mac := internal.SignStep(authReq, internal.StepApproval)

	form := url.Values{
		"approval": {"approve"},
		"req":      {authReq.ID},
		"hmac":     {mac},
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/approval", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.ServeHTTP(rr, req)

	require.Equal(t, http.StatusSeeOther, rr.Code, "approval should redirect")

	ui, err := s.storage.GetUserIdentity(ctx, userID, connectorID)
	require.NoError(t, err, "UserIdentity should exist")
	require.Equal(t, []string{"openid", "email", "profile"}, ui.Consents[clientID], "approved scopes should be persisted")
}

// TestConsentSurvivesSessionDeletion verifies that UserIdentity.Consents
// persists independently from AuthSession lifecycle (logout should not
// clear consent decisions).
func TestConsentSurvivesSessionDeletion(t *testing.T) {
	ctx := t.Context()

	httpServer, s := newTestServerWithSessions(t, nil)
	defer httpServer.Close()

	userID := "test-user"
	connectorID := "mock"
	clientID := "test-client"

	// Create UserIdentity with existing consents.
	require.NoError(t, s.storage.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:      userID,
		ConnectorID: connectorID,
		Claims:      storage.Claims{UserID: userID, Username: "testuser"},
		Consents:    map[string][]string{clientID: {"openid", "email", "profile"}},
		CreatedAt:   time.Now(),
		LastLogin:   time.Now(),
	}))

	// Create and then delete the session (simulating logout).
	require.NoError(t, s.storage.CreateAuthSession(ctx, storage.AuthSession{
		ID: "nonce", Secret: testSessionSecret("nonce"),
		UserID: userID, ConnectorID: connectorID,
		CreatedAt: time.Now(), LastActivity: time.Now(),
	}))
	require.NoError(t, s.storage.DeleteAuthSession(ctx, "nonce"))

	// Session is gone.
	_, err := s.storage.GetAuthSession(ctx, "nonce")
	require.ErrorIs(t, err, storage.ErrNotFound)

	// Consent survives.
	ui, err := s.storage.GetUserIdentity(ctx, userID, connectorID)
	require.NoError(t, err)
	require.Equal(t, []string{"openid", "email", "profile"}, ui.Consents[clientID],
		"consent should survive session deletion")
}

type getAuthRequestErrorStorage struct {
	storage.Storage
	err error
}

func (s *getAuthRequestErrorStorage) GetAuthRequest(context.Context, string) (storage.AuthRequest, error) {
	return storage.AuthRequest{}, s.err
}

func TestHandleApprovalGetAuthRequestErrorGET(t *testing.T) {
	httpServer, server := newTestServer(t, func(c *Config) {
		c.Storage = &getAuthRequestErrorStorage{Storage: c.Storage, err: errors.New("storage unavailable")}
	})
	defer httpServer.Close()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/approval?req=any&hmac=AQ", nil)

	server.ServeHTTP(rr, req)

	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Contains(t, rr.Body.String(), "Database error.")
}

func TestHandleApprovalGetAuthRequestNotFoundGET(t *testing.T) {
	httpServer, server := newTestServer(t, nil)
	defer httpServer.Close()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/approval?req=does-not-exist&hmac=AQ", nil)

	server.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "Your login request has expired.")
	require.NotContains(t, rr.Body.String(), "Database error.")
}

func TestHandleApprovalGetAuthRequestNotFoundPOST(t *testing.T) {
	httpServer, server := newTestServer(t, nil)
	defer httpServer.Close()

	body := strings.NewReader("approval=approve&req=does-not-exist&hmac=AQ")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/approval", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	server.ServeHTTP(rr, req)

	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "Your login request has expired.")
	require.NotContains(t, rr.Body.String(), "Database error.")
}

func TestHandleApprovalDoubleSubmitPOST(t *testing.T) {
	ctx := t.Context()
	httpServer, server := newTestServer(t, nil)
	defer httpServer.Close()

	authReq := storage.AuthRequest{
		ID:            "approval-double-submit",
		ClientID:      "test",
		ResponseTypes: []string{oauth2.ResponseTypeCode},
		RedirectURI:   "https://client.example/callback",
		Expiry:        time.Now().Add(time.Minute),
		LoggedIn:      true,
		MFAValidated:  true,
		HMACKey:       []byte("approval-double-submit-key"),
	}
	require.NoError(t, server.storage.CreateAuthRequest(ctx, authReq))

	mac := internal.SignStep(authReq, internal.StepApproval)

	form := url.Values{
		"approval": {"approve"},
		"req":      {authReq.ID},
		"hmac":     {mac},
	}

	firstRR := httptest.NewRecorder()
	firstReq := httptest.NewRequest(http.MethodPost, "/approval", strings.NewReader(form.Encode()))
	firstReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	server.ServeHTTP(firstRR, firstReq)

	require.Equal(t, http.StatusSeeOther, firstRR.Code)
	// Approval hands off to issuance; following the chain issues the code and
	// consumes the auth request.
	finalRR, _ := followFlow(t, server, firstRR)
	require.Contains(t, finalRR.Header().Get("Location"), "https://client.example/callback")

	secondRR := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodPost, "/approval", strings.NewReader(form.Encode()))
	secondReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	server.ServeHTTP(secondRR, secondReq)

	require.Equal(t, http.StatusBadRequest, secondRR.Code)
	require.Contains(t, secondRR.Body.String(), "Your login request has expired.")
	require.NotContains(t, secondRR.Body.String(), "Database error.")
}

// submitApproval posts the consent screen's form with the given decision and
// follows the flow until it leaves dex or renders a page.
func submitApproval(t *testing.T, s *Server, authReq storage.AuthRequest, decision string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	form := url.Values{
		"approval": {decision},
		"req":      {authReq.ID},
		"hmac":     {internal.SignStep(authReq, internal.StepApproval)},
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/approval", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.ServeHTTP(rr, req)
	return followFlow(t, s, rr)
}

// Cancel on the consent screen ends the auth request and sends "access_denied"
// (RFC 6749 sections 4.1.2.1 and 4.2.2.1) to the client, in the query or the
// fragment as a successful response would be.
func TestApprovalRejected(t *testing.T) {
	tests := []struct {
		name          string
		responseTypes []string
		redirectURI   string
		state         string
		wantLocation  string
	}{
		{
			name:          "code flow",
			responseTypes: []string{oauth2.ResponseTypeCode},
			redirectURI:   "https://client.example/callback?tenant=a",
			state:         "xyz",
			wantLocation:  "https://client.example/callback?error=access_denied&error_description=User+denied+the+request&iss=ISSUER&state=xyz&tenant=a",
		},
		{
			name:          "code flow without state",
			responseTypes: []string{oauth2.ResponseTypeCode},
			redirectURI:   "https://client.example/callback",
			wantLocation:  "https://client.example/callback?error=access_denied&error_description=User+denied+the+request&iss=ISSUER",
		},
		{
			name:          "implicit flow",
			responseTypes: []string{oauth2.ResponseTypeIDToken, oauth2.ResponseTypeToken},
			redirectURI:   "https://client.example/callback",
			state:         "xyz",
			wantLocation:  "https://client.example/callback#error=access_denied&error_description=User+denied+the+request&iss=ISSUER&state=xyz",
		},
		{
			name:          "hybrid flow",
			responseTypes: []string{oauth2.ResponseTypeCode, oauth2.ResponseTypeIDToken},
			redirectURI:   "https://client.example/callback",
			state:         "xyz",
			wantLocation:  "https://client.example/callback#error=access_denied&error_description=User+denied+the+request&iss=ISSUER&state=xyz",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			httpServer, s := newTestServer(t, nil)
			defer httpServer.Close()

			authReq := storage.AuthRequest{
				ID:            "approval-rejected",
				ClientID:      "test",
				ResponseTypes: tc.responseTypes,
				RedirectURI:   tc.redirectURI,
				State:         tc.state,
				Expiry:        time.Now().Add(time.Minute),
				LoggedIn:      true,
				MFAValidated:  true,
				HMACKey:       []byte("approval-rejected-key"),
			}
			require.NoError(t, s.storage.CreateAuthRequest(ctx, authReq))

			rr, _ := submitApproval(t, s, authReq, "rejected")
			require.Equal(t, http.StatusSeeOther, rr.Code)
			require.Equal(t, strings.Replace(tc.wantLocation, "ISSUER", url.QueryEscape(httpServer.URL), 1), rr.Header().Get("Location"))

			_, err := s.storage.GetAuthRequest(ctx, authReq.ID)
			require.ErrorIs(t, err, storage.ErrNotFound, "a rejected auth request should be gone")

			// Going back and approving must not revive the request.
			rr, _ = submitApproval(t, s, authReq, "approve")
			require.Equal(t, http.StatusBadRequest, rr.Code)
			require.Contains(t, rr.Body.String(), "Your login request has expired.")
		})
	}
}

// An out-of-band client has no redirect URI to report to, so the user sees the
// outcome instead.
func TestApprovalRejectedOOB(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, nil)
	defer httpServer.Close()

	authReq := storage.AuthRequest{
		ID:            "approval-rejected-oob",
		ClientID:      "test",
		ResponseTypes: []string{oauth2.ResponseTypeCode},
		RedirectURI:   oauth2.RedirectURIOOB,
		Expiry:        time.Now().Add(time.Minute),
		LoggedIn:      true,
		MFAValidated:  true,
		HMACKey:       []byte("approval-rejected-oob-key"),
	}
	require.NoError(t, s.storage.CreateAuthRequest(ctx, authReq))

	rr, _ := submitApproval(t, s, authReq, "rejected")
	require.Equal(t, http.StatusForbidden, rr.Code)
	require.Empty(t, rr.Header().Get("Location"))
	require.Contains(t, rr.Body.String(), "Approval rejected.")

	_, err := s.storage.GetAuthRequest(ctx, authReq.ID)
	require.ErrorIs(t, err, storage.ErrNotFound, "a rejected auth request should be gone")
}

func TestApprovalRejectedExpired(t *testing.T) {
	httpServer, s := newTestServer(t, nil)
	defer httpServer.Close()

	authReq := storage.AuthRequest{
		ID:            "approval-rejected-expired",
		ClientID:      "test",
		ResponseTypes: []string{oauth2.ResponseTypeCode},
		RedirectURI:   "https://client.example/callback",
		Expiry:        time.Now().Add(-time.Minute),
		LoggedIn:      true,
		MFAValidated:  true,
		HMACKey:       []byte("approval-rejected-expired-key"),
	}
	require.NoError(t, s.storage.CreateAuthRequest(t.Context(), authReq))

	rr, _ := submitApproval(t, s, authReq, "rejected")
	require.Equal(t, http.StatusBadRequest, rr.Code)
	require.Contains(t, rr.Body.String(), "Your login request has expired.")
}
