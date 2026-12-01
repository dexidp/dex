package oauth2

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorizationGrantTypes(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		redirect string
		response []string
		want     []string
	}{
		{name: "code", redirect: "https://app.example/callback", response: []string{"code"}, want: []string{GrantTypeAuthorizationCode}},
		{name: "hybrid ID token", redirect: "https://app.example/callback", response: []string{"code", "id_token"}, want: []string{GrantTypeAuthorizationCode}},
		{name: "hybrid access token", redirect: "https://app.example/callback", response: []string{"code", "token"}, want: []string{GrantTypeAuthorizationCode, GrantTypeImplicit}},
		{name: "implicit", redirect: "https://app.example/callback", response: []string{"id_token"}, want: []string{GrantTypeImplicit}},
		{name: "device path", redirect: "/device/callback", response: []string{"code"}, want: []string{GrantTypeDeviceCode}},
		{name: "device issuer prefix", redirect: "https://dex.example/dex/device/callback", response: []string{"code"}, want: []string{GrantTypeDeviceCode}},
		{name: "device query is not a path", redirect: "https://app.example/callback?next=/device/callback", response: []string{"code"}, want: []string{GrantTypeAuthorizationCode}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, AuthorizationGrantTypes(testCase.redirect, testCase.response))
		})
	}
}
