package authflow

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/connector/mock"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

func TestAuthorizationClientGrantTypes(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		responseType string
		grantTypes   []string
		device       bool
		redirectURI  string
		refused      bool
	}{
		{name: "legacy code", responseType: "code"},
		{name: "allowed code", responseType: "code", grantTypes: []string{"authorization_code"}},
		{name: "refused code", responseType: "code", grantTypes: []string{"client_credentials"}, refused: true},
		{name: "allowed implicit", responseType: "id_token token", grantTypes: []string{"implicit"}},
		{name: "refused implicit", responseType: "id_token token", grantTypes: []string{"authorization_code"}, refused: true},
		{name: "allowed hybrid", responseType: "code id_token", grantTypes: []string{"authorization_code", "implicit"}},
		{name: "hybrid ID token requires implicit", responseType: "code id_token", grantTypes: []string{"authorization_code"}, refused: true},
		{name: "hybrid access token requires implicit", responseType: "code token", grantTypes: []string{"authorization_code"}, refused: true},
		{name: "allowed device", responseType: "code", device: true, grantTypes: []string{oauth2.GrantTypeDeviceCode}},
		{name: "refused device", responseType: "code", device: true, grantTypes: []string{oauth2.GrantTypeAuthorizationCode}, refused: true},
		{name: "device tokens require implicit", responseType: "id_token token", device: true, grantTypes: []string{oauth2.GrantTypeDeviceCode}, refused: true},
		{name: "device callback path on a client redirect", responseType: "code", redirectURI: "https://app.example/device/callback", grantTypes: []string{oauth2.GrantTypeAuthorizationCode}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			httpServer, handler := newTestHandler(t, func(configuration *testFlowConfig) {
				configuration.SupportedResponseTypes = toResponseTypeSet([]string{"code", "id_token", "token"})
				configuration.Storage = storage.WithStaticClients(configuration.Storage, []storage.Client{{
					ID: "application", Public: true, GrantTypes: testCase.grantTypes,
					RedirectURIs: []string{"https://app.example/callback", "https://app.example/device/callback", oauth2.DeviceCallbackURI},
				}})
			})
			t.Cleanup(httpServer.Close)
			redirectURI := "https://app.example/callback"
			if testCase.device {
				redirectURI = handler.IssuerURL.AbsPath(oauth2.DeviceCallbackURI)
			}
			if testCase.redirectURI != "" {
				redirectURI = testCase.redirectURI
			}
			query := url.Values{
				"client_id": {"application"}, "redirect_uri": {redirectURI},
				"response_type": {testCase.responseType}, "scope": {"openid"}, "nonce": {"nonce"},
			}
			_, _, err := handler.parseAuthorizationRequest(httptest.NewRequest("GET", httpServer.URL+"/auth?"+query.Encode(), nil))
			if testCase.refused {
				var refusal *redirectedAuthErr
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, oauth2.UnauthorizedClient, refusal.Type)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAuthorizationRechecksClientGrantsBeforeIssuingTokens(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		grants     []string
		response   []string
		wantStatus int
	}{
		{name: "implicit remains allowed", grants: []string{oauth2.GrantTypeImplicit}, response: []string{"id_token"}, wantStatus: http.StatusSeeOther},
		{name: "implicit revoked", grants: []string{oauth2.GrantTypeAuthorizationCode}, response: []string{"id_token"}, wantStatus: http.StatusBadRequest},
		{name: "hybrid implicit revoked", grants: []string{oauth2.GrantTypeAuthorizationCode}, response: []string{"code", "token"}, wantStatus: http.StatusBadRequest},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, handler := newTestHandler(t, nil)
			require.NoError(t, handler.Storage.CreateClient(t.Context(), storage.Client{ID: "application", GrantTypes: testCase.grants}))
			authorization := storage.AuthRequest{ID: "authorization", ClientID: "application", RedirectURI: "https://app.example/callback", ResponseTypes: testCase.response, Scopes: []string{"openid"}, Nonce: "nonce", Expiry: time.Now().Add(time.Minute), Claims: storage.Claims{UserID: "user"}}
			require.NoError(t, handler.Storage.CreateAuthRequest(t.Context(), authorization))
			response := httptest.NewRecorder()
			handler.writeResponse(response, httptest.NewRequest(http.MethodGet, "/auth", nil).WithContext(t.Context()), authorization)
			require.Equal(t, testCase.wantStatus, response.Code)
			if testCase.wantStatus == http.StatusBadRequest {
				require.Empty(t, response.Header().Get("Location"))
				_, err := handler.Storage.GetAuthRequest(t.Context(), authorization.ID)
				require.NoError(t, err)
			}
		})
	}
}

func TestFinalizeLoginDoesNotCreateDisallowedOfflineSession(t *testing.T) {
	_, handler := newTestHandler(t, nil)
	require.NoError(t, handler.Storage.CreateClient(t.Context(), storage.Client{ID: "application", GrantTypes: []string{oauth2.GrantTypeAuthorizationCode}}))
	authorization := storage.AuthRequest{ID: "authorization", ClientID: "application", ConnectorID: "mock", Scopes: []string{"openid", "offline_access"}}
	require.NoError(t, handler.Storage.CreateAuthRequest(t.Context(), authorization))
	_, err := handler.finalizeLogin(t.Context(), connector.Identity{UserID: "user"}, authorization, mock.NewCallbackConnector(handler.Logger))
	require.NoError(t, err)
	_, err = handler.Storage.GetOfflineSessions(t.Context(), "user", "mock")
	require.ErrorIs(t, err, storage.ErrNotFound)
}

func TestAuthorizationDropsOfflineAccessWithoutRefreshGrant(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		grantTypes  []string
		wantOffline bool
	}{
		{name: "unrestricted", wantOffline: true},
		{name: "refresh allowed", grantTypes: []string{oauth2.GrantTypeAuthorizationCode, oauth2.GrantTypeRefreshToken}, wantOffline: true},
		{name: "refresh not allowed", grantTypes: []string{oauth2.GrantTypeAuthorizationCode}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			httpServer, handler := newTestHandler(t, func(configuration *testFlowConfig) {
				configuration.Storage = storage.WithStaticClients(configuration.Storage, []storage.Client{{
					ID: "application", Public: true, GrantTypes: testCase.grantTypes,
					RedirectURIs: []string{"https://app.example/callback"},
				}})
			})
			t.Cleanup(httpServer.Close)
			query := url.Values{
				"client_id": {"application"}, "redirect_uri": {"https://app.example/callback"},
				"response_type": {"code"}, "scope": {"openid offline_access"},
			}
			authorization, _, err := handler.parseAuthorizationRequest(httptest.NewRequest("GET", httpServer.URL+"/auth?"+query.Encode(), nil))
			require.NoError(t, err)
			require.Equal(t, testCase.wantOffline, slices.Contains(authorization.Scopes, "offline_access"))
		})
	}
}
