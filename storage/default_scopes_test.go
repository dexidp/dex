package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateDefaultScopes(t *testing.T) {
	require.NoError(t, ValidateDefaultScopes(nil))
	require.NoError(t, ValidateDefaultScopes([]string{"openid", "offline_access", "email", "profile", "groups", "federated:id"}))
	require.ErrorContains(t, ValidateDefaultScopes([]string{"openid", "audience:server:client_id:peer"}),
		`invalid default scope "audience:server:client_id:peer": cross-client audience scopes must be requested explicitly`)
}
