package tokens

import (
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

func TestGetClientID(t *testing.T) {
	cid, err := GetClientID(Audience{}, "")
	require.Equal(t, "", cid)
	require.Equal(t, "no audience is set, could not find ClientID", err.Error())

	cid, err = GetClientID(Audience{"a"}, "")
	require.Equal(t, "a", cid)
	require.NoError(t, err)

	cid, err = GetClientID(Audience{"a", "b"}, "azp")
	require.Equal(t, "azp", cid)
	require.NoError(t, err)
}

func TestGetAudience(t *testing.T) {
	require.Equal(t, Audience{"client-id"}, GetAudience("client-id", []string{}))
	require.Equal(t, Audience{"client-id"}, GetAudience("client-id", []string{"ascope"}))
	require.Equal(t, Audience{"aa", "bb", "client-id"},
		GetAudience("client-id", []string{"ascope", "audience:server:client_id:aa", "audience:server:client_id:bb"}))
}

func TestGenSubject(t *testing.T) {
	sub, err := GenSubject("foo", "bar")
	require.NoError(t, err)
	require.Equal(t, "CgNmb28SA2Jhcg", sub)
}

func TestAccessTokenHash(t *testing.T) {
	// at_hash value and access_token returned by Google.
	const (
		googleAccessTokenHash = "piwt8oCH-K2D9pXlaS1Y-w"
		googleAccessToken     = "ya29.CjHSA1l5WUn8xZ6HanHFzzdHdbXm-14rxnC7JHch9eFIsZkQEGoWzaYG4o7k5f6BnPLj"
	)

	atHash, err := AccessTokenHash(jose.RS256, googleAccessToken)
	require.NoError(t, err)
	require.Equal(t, googleAccessTokenHash, atHash)
}

func TestAccessTokenHashKnownAnswers(t *testing.T) {
	// Test vectors from Section 3 of the OpenID Connect Token Hash Algorithm
	// Implementer's Guide 1.0.
	const accessToken = "YmJiZTAwYmYtMzgyOC00NzhkLTkyOTItNjJjNDM3MGYzOWIy9sFhvH8K_x8UIHj1osisS57f5DduL"

	tests := map[jose.SignatureAlgorithm]string{
		jose.RS256:   "xsZZrUssMXjL3FBlzoSh2g",
		jose.ES256:   "xsZZrUssMXjL3FBlzoSh2g",
		jose.RS384:   "adt46pcdiB-l6eTNifgoVM-5AIJAxq84",
		jose.ES384:   "adt46pcdiB-l6eTNifgoVM-5AIJAxq84",
		jose.RS512:   "p2LHG4H-8pYDc0hyVOo3iIHvZJUqe9tbj3jESOuXbkY",
		jose.ES512:   "p2LHG4H-8pYDc0hyVOo3iIHvZJUqe9tbj3jESOuXbkY",
		jose.EdDSA:   "p2LHG4H-8pYDc0hyVOo3iIHvZJUqe9tbj3jESOuXbkY",
		jose.MLDSA44: "sB_U72jyb0WgtX8TsVoqJnm6CD295W9gfSDRxkilB3I",
		jose.MLDSA65: "sB_U72jyb0WgtX8TsVoqJnm6CD295W9gfSDRxkilB3I",
		jose.MLDSA87: "sB_U72jyb0WgtX8TsVoqJnm6CD295W9gfSDRxkilB3I",
	}
	for alg, want := range tests {
		t.Run(string(alg), func(t *testing.T) {
			atHash, err := AccessTokenHash(alg, accessToken)
			require.NoError(t, err)
			require.Equal(t, want, atHash)
		})
	}
}
