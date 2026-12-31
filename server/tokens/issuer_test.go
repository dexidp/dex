package tokens

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"net/url"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func newTestIssuer(t *testing.T) (*Issuer, storage.Storage) {
	t.Helper()
	return newTestIssuerWithExpiry(t, NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler)), time.Now)
}

func newTestIssuerWithExpiry(t *testing.T, expiry *ExpiryPolicy, now func() time.Time) (*Issuer, storage.Storage) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	store := memory.New(logger)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	sig, err := signer.NewMockSigner(key)
	require.NoError(t, err)

	issuerURL, err := url.Parse("https://issuer.example.com")
	require.NoError(t, err)

	return NewIssuer(store, sig, *issuerURL, expiry, now, logger), store
}

func testAuthorization() Authorization {
	return Authorization{
		Client:        storage.Client{ID: "client-1"},
		Claims:        storage.Claims{UserID: "u1", Username: "alice", Email: "alice@example.com"},
		Scopes:        []string{"openid", "email", "offline_access"},
		ConnectorID:   "mock",
		Nonce:         "n",
		ConnectorData: []byte(`{"conn":"data"}`),
	}
}

func TestIssuerIssue(t *testing.T) {
	ctx := t.Context()
	iss, store := newTestIssuer(t)
	auth := testAuthorization()

	// With refresh requested: access + id + refresh, and the refresh token is persisted.
	ts, err := iss.Issue(ctx, auth, "", true)
	require.NoError(t, err)
	require.NotEmpty(t, ts.AccessToken)
	require.NotEmpty(t, ts.IDToken)
	require.NotEmpty(t, ts.RefreshToken)

	var rt internal.RefreshToken
	require.NoError(t, internal.Unmarshal(ts.RefreshToken, &rt))
	stored, err := store.GetRefresh(ctx, rt.RefreshId)
	require.NoError(t, err)
	require.Equal(t, "client-1", stored.ClientID)
	require.Equal(t, "mock", stored.ConnectorID)
	require.Equal(t, auth.ConnectorData, stored.ConnectorData)

	sess, err := store.GetOfflineSessions(ctx, "u1", "mock")
	require.NoError(t, err)
	require.Contains(t, sess.Refresh, "client-1")

	// Without refresh: access + id only.
	ts2, err := iss.Issue(ctx, auth, "", false)
	require.NoError(t, err)
	require.NotEmpty(t, ts2.AccessToken)
	require.NotEmpty(t, ts2.IDToken)
	require.Empty(t, ts2.RefreshToken)
}

// TestIssuerTokenTypes checks that only a client in TypedAccessTokenClients
// gets access tokens typed at+jwt, and that ID tokens never carry a typ.
func TestIssuerTokenTypes(t *testing.T) {
	headerType := func(token string) (any, bool) {
		jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
		require.NoError(t, err)
		typ, ok := jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType]
		return typ, ok
	}

	iss, _ := newTestIssuer(t)

	ts, err := iss.Issue(t.Context(), testAuthorization(), "", false)
	require.NoError(t, err)
	_, ok := headerType(ts.AccessToken)
	require.False(t, ok, "access token has a typ without TypedAccessTokenClients")
	_, ok = headerType(ts.IDToken)
	require.False(t, ok, "ID token has a typ")

	iss.TypedAccessTokenClients = map[string]bool{"client-1": true}

	ts, err = iss.Issue(t.Context(), testAuthorization(), "", false)
	require.NoError(t, err)
	typ, ok := headerType(ts.AccessToken)
	require.True(t, ok, "selected client's access token has no typ")
	require.Equal(t, "at+jwt", typ)
	_, ok = headerType(ts.IDToken)
	require.False(t, ok, "selected client's ID token has a typ")

	other := testAuthorization()
	other.Client = storage.Client{ID: "client-2"}
	ts, err = iss.Issue(t.Context(), other, "", false)
	require.NoError(t, err)
	_, ok = headerType(ts.AccessToken)
	require.False(t, ok, "another client's access token has a typ")
}

// TestIssuerAccessTokenOmitsAtHash checks that access tokens carry no at_hash:
// the claim is defined for ID tokens only, and the value an access token's
// at_hash would hash is never handed out, so nobody can verify it. The ID
// token's at_hash still verifies against the access token.
func TestIssuerAccessTokenOmitsAtHash(t *testing.T) {
	claims := func(token string) map[string]any {
		jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
		require.NoError(t, err)
		payload := jws.UnsafePayloadWithoutVerification()
		var c map[string]any
		require.NoError(t, json.Unmarshal(payload, &c))
		return c
	}

	iss, _ := newTestIssuer(t)
	ts, err := iss.Issue(t.Context(), testAuthorization(), "", false)
	require.NoError(t, err)

	accessClaims := claims(ts.AccessToken)
	require.NotContains(t, accessClaims, "at_hash", "access token carries an unverifiable at_hash")
	require.NotEmpty(t, accessClaims["jti"], "access token uniqueness comes from jti")

	wantAtHash, err := AccessTokenHash(jose.RS256, ts.AccessToken)
	require.NoError(t, err)
	require.Equal(t, wantAtHash, claims(ts.IDToken)["at_hash"], "ID token at_hash must verify against the access token")
}

func TestSignIDTokenUsesConnectorExpiryOverride(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()

	expiry := NewExpiryPolicy(time.Hour, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, expiry.Upsert("short", &storage.ConnectorExpiry{IDTokens: "5m"}))

	iss, _ := newTestIssuerWithExpiry(t, expiry, func() time.Time { return now })

	auth := testAuthorization()
	auth.ConnectorID = "short"
	_, expiryShort, err := iss.SignIDToken(ctx, auth, "", "")
	require.NoError(t, err)
	require.Equal(t, now.Add(5*time.Minute), expiryShort.UTC(),
		"per-connector override must apply")

	auth.ConnectorID = "unknown"
	_, expiryGlobal, err := iss.SignIDToken(ctx, auth, "", "")
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Hour), expiryGlobal.UTC(),
		"unknown connector must fall back to global")
}

func TestIssuerVerifyTypedAccessToken(t *testing.T) {
	issuer, store := newTestIssuer(t)
	authorization := testAuthorization()
	require.NoError(t, store.CreateClient(t.Context(), authorization.Client))
	issuer.TypedAccessTokenClients = map[string]bool{authorization.Client.ID: true}

	issued, err := issuer.Issue(t.Context(), authorization, "", false)
	require.NoError(t, err)
	for name, token := range map[string]string{
		"access token": issued.AccessToken,
		"ID token":     issued.IDToken,
	} {
		t.Run(name, func(t *testing.T) {
			verified, err := issuer.VerifyIssuedToken(t.Context(), token)
			require.NoError(t, err)
			require.Equal(t, authorization.Client.ID, verified.Client.ID)
		})
	}

	_, err = issuer.VerifyIDToken(t.Context(), issued.AccessToken, authorization.Client.ID)
	require.Error(t, err)
	_, err = issuer.VerifyIDToken(t.Context(), issued.IDToken, authorization.Client.ID)
	require.NoError(t, err)
}
