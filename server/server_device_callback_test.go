package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/device"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

func TestDeviceCallback(t *testing.T) {
	t0 := time.Now()

	now := func() time.Time { return t0 }

	type formValues struct {
		state string
		code  string
		error string
	}

	// Base "Control" test values
	baseFormValues := formValues{
		state: "XXXX-XXXX",
		code:  "somecode",
	}
	baseAuthCode := storage.AuthCode{
		ID:            "somecode",
		ClientID:      "testclient",
		RedirectURI:   oauth2.DeviceCallbackURI,
		Nonce:         "",
		Scopes:        []string{"openid", "profile", "email"},
		ConnectorID:   "mock",
		ConnectorData: nil,
		Claims:        storage.Claims{},
		Expiry:        now().Add(5 * time.Minute),
	}
	baseDeviceRequest := storage.DeviceRequest{
		UserCode:     "XXXX-XXXX",
		DeviceCode:   "devicecode",
		ClientID:     "testclient",
		ClientSecret: "",
		Scopes:       []string{"openid", "profile"},
		Expiry:       now().Add(5 * time.Minute),
	}
	baseDeviceToken := storage.DeviceToken{
		DeviceCode:          "devicecode",
		Status:              oauth2.DeviceTokenPending,
		Token:               "",
		Expiry:              now().Add(5 * time.Minute),
		LastRequestTime:     time.Time{},
		PollIntervalSeconds: 0,
	}

	tests := []struct {
		testName               string
		expectedResponseCode   int
		expectedServerResponse string
		values                 formValues
		testAuthCode           storage.AuthCode
		testDeviceRequest      storage.DeviceRequest
		testDeviceToken        storage.DeviceToken
	}{
		{
			testName: "Missing State",
			values: formValues{
				state: "",
				code:  "somecode",
				error: "",
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName: "Missing Code",
			values: formValues{
				state: "XXXX-XXXX",
				code:  "",
				error: "",
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName: "Error During Authorization",
			// An error response carries no code (RFC 6749 section 4.1.2.1).
			values: formValues{
				state: "XXXX-XXXX",
				code:  "",
				error: "Error Condition",
			},
			expectedResponseCode: http.StatusBadRequest,
			// Note: Error details should NOT be displayed to user anymore.
			// Instead, a safe generic message is shown.
		},
		{
			testName: "Expired Auth Code",
			values:   baseFormValues,
			testAuthCode: storage.AuthCode{
				ID:            "somecode",
				ClientID:      "testclient",
				RedirectURI:   oauth2.DeviceCallbackURI,
				Nonce:         "",
				Scopes:        []string{"openid", "profile", "email"},
				ConnectorID:   "pic",
				ConnectorData: nil,
				Claims:        storage.Claims{},
				Expiry:        now().Add(-5 * time.Minute),
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName: "Invalid Auth Code",
			values:   baseFormValues,
			testAuthCode: storage.AuthCode{
				ID:            "somecode",
				ClientID:      "testclient",
				RedirectURI:   oauth2.DeviceCallbackURI,
				Nonce:         "",
				Scopes:        []string{"openid", "profile", "email"},
				ConnectorID:   "pic",
				ConnectorData: nil,
				Claims:        storage.Claims{},
				Expiry:        now().Add(5 * time.Minute),
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName:     "Expired Device Request",
			values:       baseFormValues,
			testAuthCode: baseAuthCode,
			testDeviceRequest: storage.DeviceRequest{
				UserCode:   "XXXX-XXXX",
				DeviceCode: "devicecode",
				ClientID:   "testclient",
				Scopes:     []string{"openid", "profile", "email"},
				Expiry:     now().Add(-5 * time.Minute),
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName:     "Non-Existent User Code",
			values:       baseFormValues,
			testAuthCode: baseAuthCode,
			testDeviceRequest: storage.DeviceRequest{
				UserCode:   "ZZZZ-ZZZZ",
				DeviceCode: "devicecode",
				Scopes:     []string{"openid", "profile", "email"},
				Expiry:     now().Add(5 * time.Minute),
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			// The device request names a different client than the auth code was
			// minted for: the client/redirect binding must reject it (cross-client
			// auth code injection guard) before any client lookup.
			testName:     "Cross-client auth code injection",
			values:       baseFormValues,
			testAuthCode: baseAuthCode,
			testDeviceRequest: storage.DeviceRequest{
				UserCode:   "XXXX-XXXX",
				DeviceCode: "devicecode",
				ClientID:   "otherclient",
				Scopes:     []string{"openid", "profile", "email"},
				Expiry:     now().Add(5 * time.Minute),
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			// Same client, but the code was minted for a non-device-callback
			// redirect: the redirect binding must reject it.
			testName: "Auth code from a different redirect",
			values:   baseFormValues,
			testAuthCode: storage.AuthCode{
				ID:          "somecode",
				ClientID:    "testclient",
				RedirectURI: "https://example.com/callback",
				Scopes:      []string{"openid", "profile", "email"},
				ConnectorID: "mock",
				Expiry:      now().Add(5 * time.Minute),
			},
			testDeviceRequest:    baseDeviceRequest,
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			// The redirect path is not the device callback; only the query string
			// ends with "/device/callback". Matching on the raw string would be
			// spoofed here, so the path is what must be checked.
			testName: "Auth code redirect spoofed via query string",
			values:   baseFormValues,
			testAuthCode: storage.AuthCode{
				ID:          "somecode",
				ClientID:    "testclient",
				RedirectURI: "https://example.com/callback?next=/device/callback",
				Scopes:      []string{"openid", "profile", "email"},
				ConnectorID: "mock",
				Expiry:      now().Add(5 * time.Minute),
			},
			testDeviceRequest:    baseDeviceRequest,
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName:     "Bad Device Request Secret",
			values:       baseFormValues,
			testAuthCode: baseAuthCode,
			testDeviceRequest: storage.DeviceRequest{
				UserCode:     "XXXX-XXXX",
				DeviceCode:   "devicecode",
				ClientID:     "testclient",
				ClientSecret: "foobar",
				Scopes:       []string{"openid", "profile", "email"},
				Expiry:       now().Add(5 * time.Minute),
			},
			expectedResponseCode: http.StatusUnauthorized,
		},
		{
			testName:          "Expired Device Token",
			values:            baseFormValues,
			testAuthCode:      baseAuthCode,
			testDeviceRequest: baseDeviceRequest,
			testDeviceToken: storage.DeviceToken{
				DeviceCode:          "devicecode",
				Status:              oauth2.DeviceTokenPending,
				Token:               "",
				Expiry:              now().Add(-5 * time.Minute),
				LastRequestTime:     time.Time{},
				PollIntervalSeconds: 0,
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName:          "Device Code Already Redeemed",
			values:            baseFormValues,
			testAuthCode:      baseAuthCode,
			testDeviceRequest: baseDeviceRequest,
			testDeviceToken: storage.DeviceToken{
				DeviceCode:          "devicecode",
				Status:              oauth2.DeviceTokenComplete,
				Token:               "",
				Expiry:              now().Add(5 * time.Minute),
				LastRequestTime:     time.Time{},
				PollIntervalSeconds: 0,
			},
			expectedResponseCode: http.StatusBadRequest,
		},
		{
			testName:             "Successful Exchange",
			values:               baseFormValues,
			testAuthCode:         baseAuthCode,
			testDeviceRequest:    baseDeviceRequest,
			testDeviceToken:      baseDeviceToken,
			expectedResponseCode: http.StatusOK,
		},
		{
			testName: "Prevent cross-site scripting",
			values: formValues{
				state: "XXXX-XXXX",
				code:  "somecode",
				error: "<script>console.log(window);</script>",
			},
			expectedResponseCode: http.StatusBadRequest,
			// Note: XSS data should NOT be displayed to user anymore.
			// Instead, a safe generic message is shown.
		},
	}
	for _, tc := range tests {
		t.Run(tc.testName, func(t *testing.T) {
			ctx := t.Context()

			// Setup a dex server.
			httpServer, s := newTestServer(t, func(c *Config) {
				c.Issuer = c.Issuer + "/non-root-path"
				c.Now = now
			})
			defer httpServer.Close()

			if err := s.storage.CreateAuthCode(ctx, tc.testAuthCode); err != nil {
				t.Fatalf("failed to create auth code: %v", err)
			}

			if err := s.storage.CreateDeviceRequest(ctx, tc.testDeviceRequest); err != nil {
				t.Fatalf("failed to create device request: %v", err)
			}

			if err := s.storage.CreateDeviceToken(ctx, tc.testDeviceToken); err != nil {
				t.Fatalf("failed to create device token: %v", err)
			}

			client := storage.Client{
				ID:           "testclient",
				Secret:       "",
				RedirectURIs: []string{oauth2.DeviceCallbackURI},
			}
			if err := s.storage.CreateClient(ctx, client); err != nil {
				t.Fatalf("failed to create client: %v", err)
			}

			u, err := url.Parse(s.issuerURL.String())
			if err != nil {
				t.Fatalf("Could not parse issuer URL %v", err)
			}
			u.Path = path.Join(u.Path, "device/callback")
			q := u.Query()
			q.Set("state", tc.values.state)
			q.Set("code", tc.values.code)
			q.Set("error", tc.values.error)
			u.RawQuery = q.Encode()
			req, _ := http.NewRequest("GET", u.String(), nil)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded; param=value")

			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			if rr.Code != tc.expectedResponseCode {
				t.Errorf("%s: Unexpected Response Type.  Expected %v got %v", tc.testName, tc.expectedResponseCode, rr.Code)
			}

			if tc.expectedResponseCode == http.StatusOK {
				form := url.Values{
					"grant_type":  {oauth2.GrantTypeDeviceCode},
					"device_code": {tc.testDeviceRequest.DeviceCode},
				}
				poll := httptest.NewRequest(http.MethodPost, s.issuerURL.AbsURL("/token"), strings.NewReader(form.Encode()))
				poll.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				w := httptest.NewRecorder()
				s.ServeHTTP(w, poll)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var response tokens.Response
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
				require.Equal(t, strings.Join(tc.testAuthCode.Scopes, " "), response.Scope)
			}

			if len(tc.expectedServerResponse) > 0 {
				result, _ := io.ReadAll(rr.Body)
				if string(result) != tc.expectedServerResponse {
					t.Errorf("%s: Unexpected Response.  Expected %q got %q", tc.testName, tc.expectedServerResponse, result)
				}
			}

			// Special check for error message safety tests
			if tc.testName == "Prevent cross-site scripting" || tc.testName == "Error During Authorization" {
				result, _ := io.ReadAll(rr.Body)
				responseBody := string(result)

				// Error details should NOT be present in the response (for security)
				if tc.testName == "Prevent cross-site scripting" {
					if strings.Contains(responseBody, "<script>") || strings.Contains(responseBody, "console.log(window)") {
						t.Errorf("%s: XSS script found in response, but should be blocked: %q", tc.testName, responseBody)
					}
				}
				if tc.testName == "Error During Authorization" {
					if strings.Contains(responseBody, "Error Condition") {
						t.Errorf("%s: Error details found in response, but should be hidden: %q", tc.testName, responseBody)
					}
				}

				// Safe message should be present
				if !strings.Contains(responseBody, "Authorization failed. Please try again.") {
					t.Errorf("%s: Safe error message not found in response: %q", tc.testName, responseBody)
				}
			}
		})
	}
}

func TestDeviceFlowWithPKCEEnforced(t *testing.T) {
	ctx := t.Context()

	httpServer, s := newTestServer(t, func(c *Config) {
		c.PKCE.Enforce = true
	})
	defer httpServer.Close()

	client := storage.Client{
		ID:           "testclient",
		RedirectURIs: []string{s.issuerURL.AbsPath(oauth2.DeviceCallbackURI), "http://example.com/callback"},
		Public:       true,
	}
	if err := s.storage.CreateClient(ctx, client); err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	resp, err := http.PostForm(httpServer.URL+"/device/code", url.Values{
		"client_id": {"testclient"},
		"scope":     {"openid email"},
	})
	if err != nil {
		t.Fatalf("device code request failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read device code response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("device code: expected 200, got %d: %s", resp.StatusCode, body)
	}
	var deviceCode device.DeviceCodeResponse
	if err := json.Unmarshal(body, &deviceCode); err != nil {
		t.Fatalf("unexpected device code response %q: %v", body, err)
	}

	resp, err = http.PostForm(httpServer.URL+"/device/auth/verify_code", url.Values{"user_code": {deviceCode.UserCode}})
	if err != nil {
		t.Fatalf("verify_code request failed: %v", err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read verify_code response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify_code with PKCE enforced: expected 200, got %d: %s", resp.StatusCode, body)
	}

	resp, err = http.PostForm(httpServer.URL+"/token", url.Values{
		"grant_type":  {oauth2.GrantTypeDeviceCode},
		"device_code": {deviceCode.DeviceCode},
	})
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read token response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("device token: expected 200, got %d: %s", resp.StatusCode, body)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authURL := httpServer.URL + "/auth?response_type=code&client_id=testclient&redirect_uri=http://example.com/callback&scope=openid"
	resp, err = noRedirect.Get(authURL)
	if err != nil {
		t.Fatalf("auth request failed: %v", err)
	}
	defer resp.Body.Close()
	loc, err := resp.Location()
	if err != nil {
		t.Fatalf("/auth did not redirect to the connector: %v", err)
	}
	resp, err = noRedirect.Get(loc.String())
	if err != nil {
		t.Fatalf("connector login request failed: %v", err)
	}
	defer resp.Body.Close()
	errLoc, err := resp.Location()
	if err != nil {
		t.Fatalf("login without code_challenge did not redirect with an error: status %d: %v", resp.StatusCode, err)
	}
	if errLoc.Query().Get("error") != "invalid_request" || !strings.Contains(errLoc.Query().Get("error_description"), "PKCE is required") {
		t.Fatalf("login without code_challenge: expected invalid_request PKCE required, got %s", errLoc)
	}
}

// The auth endpoint reports a failed authorization to the device callback with
// "error" and "state" but no "code". The callback has to treat it as a failed
// authorization, not as a request with missing parameters.
func TestDeviceCallbackAuthorizationError(t *testing.T) {
	ctx := t.Context()

	httpServer, s := newTestServer(t, nil)
	defer httpServer.Close()

	client := storage.Client{
		ID:           "testclient",
		RedirectURIs: []string{s.issuerURL.AbsPath(oauth2.DeviceCallbackURI)},
		Public:       true,
	}
	if err := s.storage.CreateClient(ctx, client); err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	// The device endpoint does not validate scopes, the auth endpoint does.
	resp, err := http.PostForm(httpServer.URL+"/device/code", url.Values{
		"client_id": {"testclient"},
		"scope":     {"openid unknown-scope"},
	})
	if err != nil {
		t.Fatalf("device code request failed: %v", err)
	}
	defer resp.Body.Close()
	var deviceCode device.DeviceCodeResponse
	if err := json.NewDecoder(resp.Body).Decode(&deviceCode); err != nil {
		t.Fatalf("failed to decode device code response: %v", err)
	}

	// Follows the redirects to the auth endpoint and back to the device callback.
	resp, err = http.PostForm(httpServer.URL+"/device/auth/verify_code", url.Values{"user_code": {deviceCode.UserCode}})
	if err != nil {
		t.Fatalf("verify_code request failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read verify_code response: %v", err)
	}

	q := resp.Request.URL.Query()
	if !strings.HasSuffix(resp.Request.URL.Path, oauth2.DeviceCallbackURI) || q.Get("error") != oauth2.InvalidScope || q.Has("code") {
		t.Fatalf("expected an invalid_scope error redirect to the device callback, got %s", resp.Request.URL)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, resp.StatusCode)
	}
	if !strings.Contains(string(body), "Authorization failed. Please try again.") {
		t.Errorf("expected the authorization failure message, got %q", body)
	}
}

// startDeviceFlow requests a device code for clientID and logs the user in with
// the user code, up to the consent screen.
func startDeviceFlow(t *testing.T, s *Server, serverURL, clientID string) (device.DeviceCodeResponse, storage.AuthRequest) {
	t.Helper()
	resp, err := http.PostForm(serverURL+"/device/code", url.Values{"client_id": {clientID}, "scope": {"openid"}})
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var deviceCode device.DeviceCodeResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&deviceCode))

	resp, err = http.PostForm(serverURL+"/device/auth/verify_code", url.Values{"user_code": {deviceCode.UserCode}})
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Contains(t, resp.Request.URL.Path, "/approval")

	authReq, err := s.storage.GetAuthRequest(t.Context(), resp.Request.URL.Query().Get("req"))
	require.NoError(t, err)
	return deviceCode, authReq
}

// pollDeviceToken polls the token endpoint and returns the status and the error.
func pollDeviceToken(t *testing.T, serverURL, deviceCode string) (int, string) {
	t.Helper()
	resp, err := http.PostForm(serverURL+"/token", url.Values{
		"grant_type":  {oauth2.GrantTypeDeviceCode},
		"device_code": {deviceCode},
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return resp.StatusCode, body.Error
}

// Declining on the consent screen ends the device's polling with "access_denied"
// (RFC 8628 section 3.5), and approving afterwards does not undo it.
func TestDeviceFlowDenied(t *testing.T) {
	httpServer, s := newTestServer(t, func(c *Config) { c.SkipApprovalScreen = false })
	defer httpServer.Close()
	require.NoError(t, s.storage.CreateClient(t.Context(), storage.Client{
		ID: "tv", Public: true, RedirectURIs: []string{s.issuerURL.AbsPath(oauth2.DeviceCallbackURI)},
	}))

	deviceCode, authReq := startDeviceFlow(t, s, httpServer.URL, "tv")
	// The user opens the same code in a second tab before declining in the first.
	resp, err := http.PostForm(httpServer.URL+"/device/auth/verify_code", url.Values{"user_code": {deviceCode.UserCode}})
	require.NoError(t, err)
	defer resp.Body.Close()
	secondTab, err := s.storage.GetAuthRequest(t.Context(), resp.Request.URL.Query().Get("req"))
	require.NoError(t, err)

	rr, _ := submitApproval(t, s, authReq, "rejected")
	require.Equal(t, http.StatusSeeOther, rr.Code)
	page := httptest.NewRecorder()
	s.ServeHTTP(page, httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil))
	require.Equal(t, http.StatusForbidden, page.Code)
	require.Contains(t, page.Body.String(), "Approval rejected.")

	status, errType := pollDeviceToken(t, httpServer.URL, deviceCode.DeviceCode)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, oauth2.AccessDenied, errType)

	// Approving in the second tab does not bring the device code back.
	rr, _ = submitApproval(t, s, secondTab, "approve")
	page = httptest.NewRecorder()
	s.ServeHTTP(page, httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil))
	require.Equal(t, http.StatusBadRequest, page.Code)
	require.Contains(t, page.Body.String(), "Invalid or expired device code.")
	callback, err := url.Parse(rr.Header().Get("Location"))
	require.NoError(t, err)
	_, err = s.storage.GetAuthCode(t.Context(), callback.Query().Get("code"))
	require.ErrorIs(t, err, storage.ErrNotFound, "the unused auth code should be gone")
	_, errType = pollDeviceToken(t, httpServer.URL, deviceCode.DeviceCode)
	require.Equal(t, oauth2.AccessDenied, errType)
}

// Only a user who went through the consent screen of the same client can deny a
// device code, and only while it is pending.
func TestDeviceFlowNotDenied(t *testing.T) {
	setup := func(t *testing.T) (*Server, string, device.DeviceCodeResponse, storage.AuthRequest) {
		httpServer, s := newTestServer(t, func(c *Config) { c.SkipApprovalScreen = false })
		t.Cleanup(httpServer.Close)
		for _, id := range []string{"tv", "other"} {
			require.NoError(t, s.storage.CreateClient(t.Context(), storage.Client{
				ID: id, Public: true,
				RedirectURIs: []string{s.issuerURL.AbsPath(oauth2.DeviceCallbackURI), "https://client.example/callback"},
			}))
		}
		deviceCode, authReq := startDeviceFlow(t, s, httpServer.URL, "tv")
		return s, httpServer.URL, deviceCode, authReq
	}

	t.Run("callback opened directly", func(t *testing.T) {
		s, serverURL, deviceCode, _ := setup(t)
		q := url.Values{"error": {oauth2.AccessDenied}, "state": {deviceCode.UserCode}}
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/device/callback?"+q.Encode(), nil))
		_, errType := pollDeviceToken(t, serverURL, deviceCode.DeviceCode)
		require.Equal(t, oauth2.DeviceTokenPending, errType)
	})

	for _, tc := range []struct {
		name   string
		change func(*storage.AuthRequest)
	}{
		{"auth request of another client", func(a *storage.AuthRequest) { a.ClientID = "other" }},
		{"auth request with another redirect URI", func(a *storage.AuthRequest) { a.RedirectURI = "https://client.example/callback" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, serverURL, deviceCode, authReq := setup(t)
			authReq.ID = "changed"
			tc.change(&authReq)
			require.NoError(t, s.storage.CreateAuthRequest(t.Context(), authReq))
			rr, _ := submitApproval(t, s, authReq, "rejected")
			require.Equal(t, http.StatusSeeOther, rr.Code)
			_, errType := pollDeviceToken(t, serverURL, deviceCode.DeviceCode)
			require.Equal(t, oauth2.DeviceTokenPending, errType)
		})
	}

	t.Run("already completed", func(t *testing.T) {
		s, serverURL, deviceCode, authReq := setup(t)
		second := authReq
		second.ID = "second-tab"
		require.NoError(t, s.storage.CreateAuthRequest(t.Context(), second))
		rr, _ := submitApproval(t, s, authReq, "approve")
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil))
		rr, _ = submitApproval(t, s, second, "rejected")
		require.Equal(t, http.StatusSeeOther, rr.Code)
		status, _ := pollDeviceToken(t, serverURL, deviceCode.DeviceCode)
		require.Equal(t, http.StatusOK, status)
	})
}
