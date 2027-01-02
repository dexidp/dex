package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/discovery"
	"github.com/dexidp/dex/server/signer"
)

func TestHandleDiscovery(t *testing.T) {
	httpServer, server := newTestServer(t, nil)
	defer httpServer.Close()

	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, httptest.NewRequest("GET", "/.well-known/openid-configuration", nil))
	if rr.Code != http.StatusOK {
		t.Errorf("expected 200 got %d", rr.Code)
	}

	var res discovery.Document
	err := json.NewDecoder(rr.Result().Body).Decode(&res)
	require.NoError(t, err)
	require.Equal(t, discovery.Document{
		Issuer:         httpServer.URL,
		Auth:           fmt.Sprintf("%s/auth", httpServer.URL),
		Token:          fmt.Sprintf("%s/token", httpServer.URL),
		Keys:           fmt.Sprintf("%s/keys", httpServer.URL),
		UserInfo:       fmt.Sprintf("%s/userinfo", httpServer.URL),
		DeviceEndpoint: fmt.Sprintf("%s/device/code", httpServer.URL),
		Introspect:     fmt.Sprintf("%s/token/introspect", httpServer.URL),
		GrantTypes: []string{
			"authorization_code",
			"client_credentials",
			"refresh_token",
			"urn:ietf:params:oauth:grant-type:device_code",
			"urn:ietf:params:oauth:grant-type:token-exchange",
		},
		ResponseTypes: []string{
			"code",
		},
		Subjects: []string{
			"public",
		},
		IDTokenAlgs: []string{
			"RS256",
		},
		CodeChallengeAlgs: []string{
			"S256",
			"plain",
		},
		Scopes: []string{
			"openid",
			"email",
			"groups",
			"profile",
			"offline_access",
		},
		AuthMethods: []string{
			"client_secret_basic",
			"client_secret_post",
		},
		Claims: []string{
			"iss",
			"sub",
			"aud",
			"iat",
			"exp",
			"email",
			"email_verified",
			"locale",
			"name",
			"preferred_username",
			"at_hash",
			"groups",
			"federated_claims",
		},
	}, res)
}

func TestHandleDiscoveryWithES256LocalSigner(t *testing.T) {
	httpServer, server := newTestServer(t, func(c *Config) {
		localConfig := signer.LocalConfig{
			KeysRotationPeriod: time.Hour.String(),
			Algorithm:          jose.ES256,
		}

		sig, err := localConfig.Open(context.Background(), c.Storage, time.Hour, time.Now, c.Logger)
		require.NoError(t, err)
		c.Signer = sig
	})
	defer httpServer.Close()

	rr := httptest.NewRecorder()
	server.ServeHTTP(rr, httptest.NewRequest("GET", "/.well-known/openid-configuration", nil))
	require.Equal(t, http.StatusOK, rr.Code)

	var res discovery.Document
	err := json.NewDecoder(rr.Result().Body).Decode(&res)
	require.NoError(t, err)
	require.Equal(t, []string{string(jose.ES256)}, res.IDTokenAlgs)
}

func TestHandleOAuthAuthorizationServerMetadata(t *testing.T) {
	const wellKnown = "/.well-known/oauth-authorization-server"

	for _, tc := range []struct {
		name       string
		issuerPath string
	}{
		{name: "no issuer path"},
		// RFC 8414 §3.1: the well-known segment goes between host and issuer path.
		{name: "issuer path", issuerPath: "/dex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, server := newTestServer(t, func(c *Config) {
				c.Issuer += tc.issuerPath
			})
			defer httpServer.Close()

			get := func(target string) *httptest.ResponseRecorder {
				rr := httptest.NewRecorder()
				server.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, target, nil))
				return rr
			}

			rr := get(wellKnown + tc.issuerPath)
			require.Equal(t, http.StatusOK, rr.Code)

			var oauth, oidc discovery.Document
			require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&oauth))
			require.Equal(t, httpServer.URL, oauth.Issuer)

			rr = get(tc.issuerPath + "/.well-known/openid-configuration")
			require.Equal(t, http.StatusOK, rr.Code)
			require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&oidc))
			require.Equal(t, oidc, oauth)

			if tc.issuerPath != "" {
				require.Equal(t, http.StatusNotFound, get(tc.issuerPath+wellKnown).Code)
			}
		})
	}
}
