package oauth2

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorizationGrantTypes(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		device   bool
		response []string
		want     []string
	}{
		{name: "code", response: []string{"code"}, want: []string{GrantTypeAuthorizationCode}},
		{name: "hybrid ID token", response: []string{"code", "id_token"}, want: []string{GrantTypeAuthorizationCode, GrantTypeImplicit}},
		{name: "hybrid access token", response: []string{"code", "token"}, want: []string{GrantTypeAuthorizationCode, GrantTypeImplicit}},
		{name: "implicit", response: []string{"id_token"}, want: []string{GrantTypeImplicit}},
		{name: "device code", device: true, response: []string{"code"}, want: []string{GrantTypeDeviceCode}},
		{name: "device tokens", device: true, response: []string{"id_token", "token"}, want: []string{GrantTypeImplicit}},
		{name: "device hybrid", device: true, response: []string{"code", "id_token"}, want: []string{GrantTypeDeviceCode, GrantTypeImplicit}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, AuthorizationGrantTypes(testCase.device, testCase.response))
		})
	}
}

func TestIssuerURLIsDeviceCallback(t *testing.T) {
	issuer := IssuerURL{URL: url.URL{Scheme: "https", Host: "dex.example", Path: "/dex"}}
	for redirectURI, want := range map[string]bool{
		"/dex/device/callback":                         true,
		DeviceCallbackURI:                              true,
		"https://app.example/device/callback":          false,
		"https://app.example/dex/device/callback":      false,
		"/other/device/callback":                       false,
		"https://app.example/cb?next=/device/callback": false,
	} {
		require.Equal(t, want, issuer.IsDeviceCallback(redirectURI), redirectURI)
	}
}
