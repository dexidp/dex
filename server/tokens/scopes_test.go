package tokens

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
)

func TestParseCrossClientScope(t *testing.T) {
	peer, ok := ParseCrossClientScope("audience:server:client_id:peer-1")
	require.True(t, ok)
	require.Equal(t, "peer-1", peer)

	// Empty peer is still a cross-client scope.
	peer, ok = ParseCrossClientScope("audience:server:client_id:")
	require.True(t, ok)
	require.Equal(t, "", peer)

	for _, scope := range []string{"openid", "email", "audience:other", ""} {
		peer, ok = ParseCrossClientScope(scope)
		require.False(t, ok, "scope %q", scope)
		require.Equal(t, "", peer)
	}
}

func TestConnectorScopes(t *testing.T) {
	tests := []struct {
		name            string
		clientScopes    []string
		sessionsEnabled bool
		want            connector.Scopes
	}{
		{name: "no groups scope", clientScopes: []string{"openid", "email"}, want: connector.Scopes{}},
		{name: "groups scope", clientScopes: []string{"openid", "groups"}, want: connector.Scopes{Groups: true}},
		{name: "offline access", clientScopes: []string{"openid", "offline_access"}, want: connector.Scopes{OfflineAccess: true}},
		{
			name:            "sessions ask for groups without the scope",
			clientScopes:    []string{"openid", "offline_access"},
			sessionsEnabled: true,
			want:            connector.Scopes{OfflineAccess: true, Groups: true},
		},
		{name: "sessions with the groups scope", clientScopes: []string{"groups"}, sessionsEnabled: true, want: connector.Scopes{Groups: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ConnectorScopes(tc.clientScopes, tc.sessionsEnabled))
		})
	}
}
