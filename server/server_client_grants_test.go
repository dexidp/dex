package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

func TestClientGrantRestrictions(t *testing.T) {
	for _, grantType := range []string{
		oauth2.GrantTypeAuthorizationCode,
		oauth2.GrantTypeRefreshToken,
		oauth2.GrantTypePassword,
		oauth2.GrantTypeTokenExchange,
		oauth2.GrantTypeClientCredentials,
	} {
		t.Run(grantType, func(t *testing.T) {
			httpServer, server := newTestServer(t, func(configuration *Config) {
				configuration.PasswordConnector = "mock"
			})
			t.Cleanup(httpServer.Close)
			require.NoError(t, server.storage.CreateClient(t.Context(), storage.Client{
				ID: "restricted", Secret: "test-secret", GrantTypes: []string{oauth2.GrantTypeImplicit},
			}))
			form := url.Values{
				"grant_type": {grantType}, "scope": {"openid"},
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/token", strings.NewReader(form.Encode()))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.SetBasicAuth("restricted", "test-secret")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { response.Body.Close() })
			require.Equal(t, http.StatusBadRequest, response.StatusCode)
			var refusal struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&refusal))
			require.Equal(t, oauth2.UnauthorizedClient, refusal.Error)
		})
	}
}

func TestClientCredentialsGrantPolicy(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		grantTypes   []string
		serverGrants []string
		secret       string
		wantStatus   int
		wantError    string
	}{
		{name: "legacy", secret: "test-secret", wantStatus: http.StatusOK},
		{name: "empty", grantTypes: []string{}, secret: "test-secret", wantStatus: http.StatusOK},
		{name: "allowed", grantTypes: []string{oauth2.GrantTypeClientCredentials}, secret: "test-secret", wantStatus: http.StatusOK},
		{name: "restricted", grantTypes: []string{oauth2.GrantTypeAuthorizationCode}, secret: "test-secret", wantStatus: http.StatusBadRequest, wantError: oauth2.UnauthorizedClient},
		{name: "server disabled", grantTypes: []string{oauth2.GrantTypeClientCredentials}, serverGrants: []string{oauth2.GrantTypeAuthorizationCode}, secret: "test-secret", wantStatus: http.StatusBadRequest, wantError: oauth2.UnsupportedGrantType},
		{name: "authenticate first", grantTypes: []string{oauth2.GrantTypeAuthorizationCode}, secret: "wrong-secret", wantStatus: http.StatusUnauthorized, wantError: oauth2.InvalidClient},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			httpServer, server := newTestServer(t, func(configuration *Config) {
				if testCase.serverGrants != nil {
					configuration.AllowedGrantTypes = testCase.serverGrants
				}
			})
			t.Cleanup(httpServer.Close)
			require.NoError(t, server.storage.CreateClient(t.Context(), storage.Client{
				ID: "application", Secret: "test-secret", GrantTypes: testCase.grantTypes,
			}))
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/token", strings.NewReader("grant_type=client_credentials&scope=openid"))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.SetBasicAuth("application", testCase.secret)
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { response.Body.Close() })
			require.Equal(t, testCase.wantStatus, response.StatusCode)
			var result struct {
				Error       string `json:"error"`
				AccessToken string `json:"access_token"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			require.Equal(t, testCase.wantError, result.Error)
			if testCase.wantError == "" {
				require.NotEmpty(t, result.AccessToken)
			} else {
				require.Empty(t, result.AccessToken)
			}
		})
	}
}

func TestClientGrantTypesRefreshTokenIssuance(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		grantTypes  []string
		wantRefresh bool
	}{
		{name: "legacy", wantRefresh: true},
		{name: "allowed", grantTypes: []string{oauth2.GrantTypePassword, oauth2.GrantTypeRefreshToken}, wantRefresh: true},
		{name: "refused", grantTypes: []string{oauth2.GrantTypePassword}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			httpServer, server := newTestServer(t, func(configuration *Config) {
				configuration.PasswordConnector = "test"
			})
			t.Cleanup(httpServer.Close)
			mockConnectorDataTestStorage(t, server.storage)
			require.NoError(t, server.storage.UpdateClient(t.Context(), "test", func(old storage.Client) (storage.Client, error) {
				old.GrantTypes = testCase.grantTypes
				return old, nil
			}))
			form := url.Values{
				"grant_type": {oauth2.GrantTypePassword}, "scope": {"openid offline_access"},
				"username": {"test"}, "password": {"test"},
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/token", strings.NewReader(form.Encode()))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.SetBasicAuth("test", "barfoo")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { response.Body.Close() })
			require.Equal(t, http.StatusOK, response.StatusCode)
			var result struct {
				RefreshToken string `json:"refresh_token"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			require.Equal(t, testCase.wantRefresh, result.RefreshToken != "")
		})
	}
}

func TestDeviceCodeClientGrantTypes(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		grantTypes []string
		wantStatus int
		wantError  string
	}{
		{name: "legacy", wantStatus: http.StatusOK},
		{name: "allowed", grantTypes: []string{oauth2.GrantTypeDeviceCode}, wantStatus: http.StatusOK},
		{name: "refused", grantTypes: []string{oauth2.GrantTypeAuthorizationCode}, wantStatus: http.StatusBadRequest, wantError: oauth2.UnauthorizedClient},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			httpServer, server := newTestServer(t, nil)
			t.Cleanup(httpServer.Close)
			require.NoError(t, server.storage.CreateClient(t.Context(), storage.Client{
				ID: "device", Public: true, GrantTypes: testCase.grantTypes,
				RedirectURIs: []string{server.issuerURL.AbsPath(oauth2.DeviceCallbackURI)},
			}))
			form := url.Values{"client_id": {"device"}, "scope": {"openid"}}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/device/code", strings.NewReader(form.Encode()))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { response.Body.Close() })
			require.Equal(t, testCase.wantStatus, response.StatusCode)
			var result struct {
				Error      string `json:"error"`
				DeviceCode string `json:"device_code"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			require.Equal(t, testCase.wantError, result.Error)
			require.Equal(t, testCase.wantError == "", result.DeviceCode != "")
		})
	}
}
