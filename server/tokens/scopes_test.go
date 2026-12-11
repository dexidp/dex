package tokens

import (
	"testing"

	"github.com/stretchr/testify/require"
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

func TestCrossClientScope(t *testing.T) {
	scope := CrossClientScope("peer-1")
	require.Equal(t, "audience:server:client_id:peer-1", scope)

	peer, ok := ParseCrossClientScope(scope)
	require.True(t, ok)
	require.Equal(t, "peer-1", peer)
}

func TestWithCrossClientScope(t *testing.T) {
	in := []string{"openid", "email"}

	out := WithCrossClientScope(in, "peer-1")
	require.Equal(t, []string{"openid", "email", "audience:server:client_id:peer-1"}, out)
	require.Equal(t, []string{"openid", "email"}, in, "input slice is left alone")

	again := WithCrossClientScope(out, "peer-1")
	require.Equal(t, out, again, "an already requested peer is not duplicated")

	require.Equal(t, []string{"audience:server:client_id:peer-1"}, WithCrossClientScope(nil, "peer-1"))
}
