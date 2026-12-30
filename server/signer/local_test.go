package signer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func newTestLocalSigner(t *testing.T, config LocalConfig, s storage.Storage, now func() time.Time) *localSigner {
	t.Helper()

	logger := slog.New(slog.DiscardHandler)
	if s == nil {
		s = memory.New(logger)
	}
	if config.KeysRotationPeriod == "" {
		config.KeysRotationPeriod = time.Hour.String()
	}
	if now == nil {
		now = time.Now
	}

	sig, err := config.Open(context.Background(), s, time.Hour, now, logger)
	require.NoError(t, err)

	ls, ok := sig.(*localSigner)
	require.True(t, ok)
	return ls
}

func newTestRSAJWKPair(t *testing.T) (*jose.JSONWebKey, *jose.JSONWebKey) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	priv, pub, err := newJWKPair(key, jose.RS256)
	require.NoError(t, err)

	return priv, pub
}

func newTestES256JWKPair(t *testing.T) (*jose.JSONWebKey, *jose.JSONWebKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	priv, pub, err := newJWKPair(key, jose.ES256)
	require.NoError(t, err)

	return priv, pub
}

func requireVerifiedByAnyKey(t *testing.T, token string, alg jose.SignatureAlgorithm, keys []*jose.JSONWebKey, wantPayload []byte) {
	t.Helper()

	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{alg})
	require.NoError(t, err)

	for _, key := range keys {
		payload, err := jws.Verify(key)
		if err == nil {
			require.Equal(t, wantPayload, payload)
			return
		}
	}

	t.Fatalf("token did not verify with any key for algorithm %s", alg)
}

func TestLocalSignerAlgorithm(t *testing.T) {
	tests := []struct {
		name string
		cfg  LocalConfig
		want jose.SignatureAlgorithm
	}{
		{
			name: "default RS256 before first rotation",
			cfg:  LocalConfig{KeysRotationPeriod: time.Hour.String()},
			want: jose.RS256,
		},
		{
			name: "ES256 before first rotation",
			cfg:  LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.ES256},
			want: jose.ES256,
		},
		{
			name: "ML-DSA-65 before first rotation",
			cfg:  LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.MLDSA65},
			want: jose.MLDSA65,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ls := newTestLocalSigner(t, tt.cfg, nil, nil)

			alg, err := ls.Algorithm(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tt.want, alg)
		})
	}
}

func TestLocalSignerSignAndValidate(t *testing.T) {
	// An empty algorithm selects the RS256 default.
	for _, alg := range []jose.SignatureAlgorithm{
		"",
		jose.RS256, jose.RS384, jose.RS512,
		jose.ES256, jose.ES384, jose.ES512,
		jose.EdDSA,
		jose.MLDSA44, jose.MLDSA65, jose.MLDSA87,
	} {
		want := alg
		if want == "" {
			want = jose.RS256
		}
		t.Run("algorithm="+string(alg), func(t *testing.T) {
			ls := newTestLocalSigner(t, LocalConfig{Algorithm: alg}, nil, nil)
			ctx := context.Background()

			require.NoError(t, ls.rotator.rotate(false))

			payload := []byte(`{"sub":"test-user"}`)
			signed, err := ls.Sign(ctx, payload)
			require.NoError(t, err)
			assert.NotEmpty(t, signed)

			keys, err := ls.ValidationKeys(ctx)
			require.NoError(t, err)
			require.Len(t, keys, 1)
			assert.Equal(t, string(want), keys[0].Algorithm)

			got, err := ls.Algorithm(ctx)
			require.NoError(t, err)
			assert.Equal(t, want, got)

			requireVerifiedByAnyKey(t, signed, want, keys, payload)

			verified, err := (&KeySet{Signer: ls}).VerifySignature(ctx, signed)
			require.NoError(t, err)
			assert.Equal(t, payload, verified)
		})
	}
}

func TestLocalSignerMLDSAPublishedKey(t *testing.T) {
	ls := newTestLocalSigner(t, LocalConfig{Algorithm: jose.MLDSA65}, nil, nil)
	ctx := context.Background()
	require.NoError(t, ls.rotator.rotate(false))

	keys, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 1)

	data, err := json.Marshal(keys[0])
	require.NoError(t, err)
	var jwk map[string]any
	require.NoError(t, json.Unmarshal(data, &jwk))

	// RFC 9964: alg and pub are REQUIRED for AKP keys and priv MUST NOT be
	// present in public keys.
	assert.Equal(t, "AKP", jwk["kty"])
	assert.Equal(t, string(jose.MLDSA65), jwk["alg"])
	assert.NotEmpty(t, jwk["pub"])
	assert.NotContains(t, jwk, "priv")
}

func TestLocalSignerKeySizes(t *testing.T) {
	tests := []struct {
		alg  jose.SignatureAlgorithm
		want int
	}{
		{jose.RS256, 2048},
		{jose.RS384, 3072},
		{jose.RS512, 4096},
		{jose.ES256, 256},
		{jose.ES384, 384},
		{jose.ES512, 521},
	}
	for _, tt := range tests {
		t.Run(string(tt.alg), func(t *testing.T) {
			ls := newTestLocalSigner(t, LocalConfig{Algorithm: tt.alg}, nil, nil)
			key, err := ls.rotator.strategy.key()
			require.NoError(t, err)

			switch key := key.(type) {
			case *rsa.PrivateKey:
				assert.Equal(t, tt.want, key.N.BitLen())
			case *ecdsa.PrivateKey:
				assert.Equal(t, tt.want, key.Curve.Params().BitSize)
			default:
				t.Fatalf("unexpected key type %T", key)
			}
		})
	}
}

func TestLocalSignerUnsupportedAlgorithm(t *testing.T) {
	cfg := LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.PS256}
	_, err := cfg.Open(context.Background(), memory.New(slog.New(slog.DiscardHandler)), time.Hour, time.Now, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, `unsupported local signer algorithm "PS256"`)
}

func TestLocalSignerSignWithType(t *testing.T) {
	ls := newTestLocalSigner(t, LocalConfig{}, nil, nil)
	ctx := context.Background()
	require.NoError(t, ls.rotator.rotate(false))

	keys, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)

	payload := []byte(`{"sub":"test-user"}`)
	signed, err := ls.SignWithType(ctx, payload, "oauth-id-jag+jwt")
	require.NoError(t, err)
	jws, err := jose.ParseSigned(signed, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	assert.Equal(t, "oauth-id-jag+jwt", jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType])
	requireVerifiedByAnyKey(t, signed, jose.RS256, keys, payload)

	signed, err = ls.Sign(ctx, payload)
	require.NoError(t, err)
	jws, err = jose.ParseSigned(signed, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	assert.NotContains(t, jws.Signatures[0].Protected.ExtraHeaders, jose.HeaderType)
}

func TestLocalSignerRotatesOnStartWhenAlgorithmChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := slog.New(slog.DiscardHandler)
	s := memory.New(logger)

	currentTime := time.Now().UTC()

	rsaPriv, rsaPub := newTestRSAJWKPair(t)
	err := s.UpdateKeys(ctx, func(keys storage.Keys) (storage.Keys, error) {
		keys.SigningKey = rsaPriv
		keys.SigningKeyPub = rsaPub
		keys.NextRotation = currentTime.Add(time.Hour)
		return keys, nil
	})
	require.NoError(t, err)

	ls := newTestLocalSigner(
		t,
		LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.ES256},
		s,
		func() time.Time { return currentTime },
	)

	beforeAlg, err := ls.Algorithm(ctx)
	require.NoError(t, err)
	assert.Equal(t, jose.RS256, beforeAlg)

	beforePayload := []byte(`{"sub":"before-rotation"}`)
	beforeToken, err := ls.Sign(ctx, beforePayload)
	require.NoError(t, err)

	// The stored RS256 key has not expired, but Start rotates it because the
	// configured algorithm is ES256.
	ls.Start(ctx)

	afterStartAlg, err := ls.Algorithm(ctx)
	require.NoError(t, err)
	assert.Equal(t, jose.ES256, afterStartAlg)

	afterPayload := []byte(`{"sub":"after-rotation"}`)
	afterToken, err := ls.Sign(ctx, afterPayload)
	require.NoError(t, err)

	keys, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	assert.Equal(t, string(jose.ES256), keys[0].Algorithm)
	assert.Equal(t, string(jose.RS256), keys[1].Algorithm)

	requireVerifiedByAnyKey(t, beforeToken, jose.RS256, keys, beforePayload)
	requireVerifiedByAnyKey(t, afterToken, jose.ES256, keys, afterPayload)
}

func TestLocalSignerDoesNotRevertSharedKeyAlgorithmBeforeNextRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := slog.New(slog.DiscardHandler)
	s := memory.New(logger)

	currentTime := time.Now().UTC()

	esPriv, esPub := newTestES256JWKPair(t)
	err := s.UpdateKeys(ctx, func(keys storage.Keys) (storage.Keys, error) {
		keys.SigningKey = esPriv
		keys.SigningKeyPub = esPub
		keys.NextRotation = currentTime.Add(time.Hour)
		return keys, nil
	})
	require.NoError(t, err)

	ls := newTestLocalSigner(
		t,
		LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.RS256},
		s,
		func() time.Time { return currentTime },
	)

	require.NoError(t, ls.rotator.rotate(false))

	alg, err := ls.Algorithm(ctx)
	require.NoError(t, err)
	assert.Equal(t, jose.ES256, alg)

	keys, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, string(jose.ES256), keys[0].Algorithm)
	assert.Equal(t, esPub.KeyID, keys[0].KeyID)

	payload := []byte(`{"sub":"shared-key"}`)
	token, err := ls.Sign(ctx, payload)
	require.NoError(t, err)
	requireVerifiedByAnyKey(t, token, jose.ES256, keys, payload)
}

func TestLocalSignerNextRotation(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.DiscardHandler)
	s := memory.New(logger)

	nextRotation := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	priv, pub := newTestRSAJWKPair(t)
	err := s.UpdateKeys(ctx, func(keys storage.Keys) (storage.Keys, error) {
		keys.SigningKey = priv
		keys.SigningKeyPub = pub
		keys.NextRotation = nextRotation
		return keys, nil
	})
	require.NoError(t, err)

	var sig Signer = newTestLocalSigner(t, LocalConfig{}, s, nil)
	rs, ok := sig.(RotationScheduler)
	require.True(t, ok, "local signer should report its next rotation")

	got, err := rs.NextRotation(ctx)
	require.NoError(t, err)
	assert.True(t, nextRotation.Equal(got), "got %v, want %v", got, nextRotation)
}
