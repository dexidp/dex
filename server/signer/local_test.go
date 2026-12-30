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

func TestLocalSignerRotateKeys(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		name := "keep old keys"
		if revoke {
			name = "revoke old keys"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			s := memory.New(slog.New(slog.DiscardHandler))
			ls := newTestLocalSigner(t, LocalConfig{Algorithm: jose.ES256}, s, func() time.Time { return now })
			keySet := &KeySet{Signer: ls}
			payload := []byte(`{"sub":"foo"}`)

			// One token signed with a key that was already rotated on schedule, and
			// one signed with the current key.
			require.NoError(t, ls.rotator.rotate(false))
			firstKey := signingKeyID(t, s)
			firstToken, err := ls.Sign(ctx, payload)
			require.NoError(t, err)

			now = now.Add(time.Hour)
			require.NoError(t, ls.rotator.rotate(false))
			secondKey := signingKeyID(t, s)
			secondToken, err := ls.Sign(ctx, payload)
			require.NoError(t, err)

			now = now.Add(time.Minute)
			require.NoError(t, ls.RotateKeys(ctx, revoke))

			keys, err := s.GetKeys(ctx)
			require.NoError(t, err)
			newKey := keys.SigningKey.KeyID
			require.NotContains(t, []string{firstKey, secondKey}, newKey)
			require.Equal(t, newKey, keys.SigningKeyPub.KeyID)
			require.Equal(t, now.Add(time.Hour), keys.NextRotation)

			// The new key signs right away, although the old one was cached.
			token, err := ls.Sign(ctx, payload)
			require.NoError(t, err)
			jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
			require.NoError(t, err)
			require.Equal(t, newKey, jws.Signatures[0].Header.KeyID)
			_, err = keySet.VerifySignature(ctx, token)
			require.NoError(t, err)

			published, err := ls.ValidationKeys(ctx)
			require.NoError(t, err)

			if revoke {
				require.Len(t, published, 1)
				require.Equal(t, newKey, published[0].KeyID)
				for _, old := range []string{firstToken, secondToken} {
					_, err = keySet.VerifySignature(ctx, old)
					require.Error(t, err)
				}
				return
			}

			require.Len(t, published, 3)
			require.Equal(t, []string{firstKey, secondKey}, verificationKeyIDs(t, s))
			require.Equal(t, now.Add(time.Hour), keys.VerificationKeys[1].Expiry)
			for _, old := range []string{firstToken, secondToken} {
				_, err = keySet.VerifySignature(ctx, old)
				require.NoError(t, err)
			}
		})
	}
}

func TestLocalSignerRotateKeysError(t *testing.T) {
	ctx := t.Context()
	s := &countingStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
	ls := newTestLocalSigner(t, LocalConfig{Algorithm: jose.ES256}, s, nil)
	require.NoError(t, ls.rotator.rotate(false))
	oldKey := signingKeyID(t, s)

	s.failWrites.Store(1)
	require.ErrorContains(t, ls.RotateKeys(ctx, true), "try again")
	require.Equal(t, oldKey, signingKeyID(t, s))
}

// racingStorage runs a function between the read and the update of a rotation,
// as another instance would.
type racingStorage struct {
	storage.Storage
	beforeUpdate func()
}

func (s *racingStorage) UpdateKeys(ctx context.Context, updater func(storage.Keys) (storage.Keys, error)) error {
	s.beforeUpdate()
	return s.Storage.UpdateKeys(ctx, updater)
}

func TestLocalSignerRotateKeysRace(t *testing.T) {
	ctx := t.Context()

	setup := func(t *testing.T) (racing, other *localSigner, s *racingStorage) {
		now := time.Now()
		clock := func() time.Time { return now }
		s = &racingStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
		other = newTestLocalSigner(t, LocalConfig{Algorithm: jose.ES256}, s.Storage, clock)
		racing = newTestLocalSigner(t, LocalConfig{Algorithm: jose.ES256}, s, clock)

		// The next scheduled rotation is due.
		require.NoError(t, other.rotator.rotate(false))
		now = now.Add(time.Hour)
		return racing, other, s
	}

	t.Run("scheduled rotation during revocation", func(t *testing.T) {
		racing, other, s := setup(t)
		var scheduledKey string
		s.beforeUpdate = func() {
			require.NoError(t, other.rotator.rotate(false))
			scheduledKey = signingKeyID(t, s)
		}

		require.NoError(t, racing.RotateKeys(ctx, true))
		require.NotEqual(t, scheduledKey, signingKeyID(t, s))
		require.Empty(t, verificationKeyIDs(t, s))
	})

	t.Run("revocation during scheduled rotation", func(t *testing.T) {
		racing, other, s := setup(t)
		var newKey string
		s.beforeUpdate = func() {
			require.NoError(t, other.RotateKeys(ctx, true))
			newKey = signingKeyID(t, s)
		}

		require.ErrorIs(t, racing.rotator.rotate(false), errAlreadyRotated)
		require.Equal(t, newKey, signingKeyID(t, s))
		require.Empty(t, verificationKeyIDs(t, s))
	})
}
