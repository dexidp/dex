package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClientValidateURIs(t *testing.T) {
	redirect := func(uri string) Client { return Client{RedirectURIs: []string{"https://app.example.com/ok", uri}} }
	postLogout := func(uri string) Client { return Client{PostLogoutRedirectURIs: []string{uri}} }
	backchannel := func(uri string) Client { return Client{BackchannelLogoutURI: uri} }
	initiate := func(uri string) Client { return Client{InitiateLoginURI: uri} }

	tests := []struct {
		name    string
		client  Client
		wantErr string
	}{
		{"no URIs", Client{}, ""},
		{"https", redirect("https://app.example.com/callback?tenant=a%26b"), ""},
		{"http", redirect("http://app.example.com:8080/callback"), ""},
		{"loopback", redirect("http://[::1]:5555/callback"), ""},
		{"device callback", redirect("/device/callback"), ""},
		{"relative path", redirect("/authservice/oidc/callback"), ""},
		{"out of band", redirect("urn:ietf:wg:oauth:2.0:oob"), ""},
		{"native app", redirect("com.example.app:/oauth2redirect"), ""},
		{"native app with a host", redirect("myapp://callback"), ""},
		{"fragment", redirect("https://app.example.com/#/callback"), ""},
		{"code in the fragment", redirect("https://app.example.com/#/callback?code=1"), ""},
		{"post-logout with code", postLogout("https://app.example.com/?code=1"), ""},
		{"back-channel over http", backchannel("http://app.default.svc/logout"), ""},

		{"not a URI", redirect("https://app.example.com/%zz"), `invalid redirect URI "https://app.example.com/%zz": invalid URL escape "%zz"`},
		{"address without a scheme", redirect("127.0.0.1:5555/callback"), "first path segment in URL cannot contain colon"},
		{"host without a scheme", redirect("localhost:5555/callback"), "no scheme"},
		{"no host", redirect("https:///callback"), "no host"},
		{"port without a host", redirect("http://:5555/callback"), "no host"},
		{"broken query", redirect("https://app.example.com/?a=1;b=2"), "invalid semicolon separator in query"},
		{"scheme in upper case", redirect("WSS://app.example.com/callback"), `unsupported scheme "wss"`},
		{"code", redirect("https://app.example.com/callback?code=1"), `query parameter "code" is reserved for the response`},
		{"state", redirect("https://app.example.com/callback?a=1&state="), `query parameter "state" is reserved for the response`},
		{"error", redirect("com.example.app:/callback?error=x"), `query parameter "error" is reserved for the response`},
		{"post-logout scheme", postLogout("ftp://app.example.com/"), "invalid post-logout redirect URI"},
		{"post-logout state", postLogout("https://app.example.com/?state=1"), `query parameter "state" is reserved for the response`},
		{"relative back-channel", backchannel("/logout"), "want an absolute http or https URI"},
		{"back-channel with a custom scheme", backchannel("myapp://logout"), "want an absolute http or https URI"},
		{"initiate login over http", initiate("http://app.example.com/login"), "invalid initiate login URI"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.client.ValidateURIs()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestClientUnsupportedURISchemes(t *testing.T) {
	for _, scheme := range unsupportedURISchemes {
		err := Client{RedirectURIs: []string{scheme + ":callback"}}.ValidateURIs()
		require.ErrorContains(t, err, "unsupported scheme")
	}
}

func TestClientURIsWithFragment(t *testing.T) {
	require.Empty(t, Client{RedirectURIs: []string{"https://app.example.com/callback"}}.URIsWithFragment())
	require.Equal(t, []string{"https://app.example.com/#/callback", "https://app.example.com/#/bye"}, Client{
		RedirectURIs:           []string{"https://app.example.com/#/callback", "https://app.example.com/callback"},
		PostLogoutRedirectURIs: []string{"https://app.example.com/#/bye"},
	}.URIsWithFragment())
}
