package signer

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/dexidp/dex/storage"
)

var errAlreadyRotated = errors.New("keys already rotated by another server instance")

// rotationStrategy describes a strategy for generating cryptographic keys, how
// often to rotate them, and how long they can validate signatures after rotation.
type rotationStrategy struct {
	// Time between rotations.
	rotationFrequency time.Duration

	// After being rotated how long should the key be kept around for validating
	// signatures?
	idTokenValidFor time.Duration

	// Algorithm used for newly generated signing keys.
	algorithm jose.SignatureAlgorithm

	// Local signer keys can be RSA, ECDSA, Ed25519 or ML-DSA depending on the configured algorithm.
	key func() (crypto.Signer, error)
}

// localKeyGenerators maps each algorithm supported for local key rotation to a
// function generating a new key for it. RSA key sizes grow with the hash size so
// that the key strength matches the strength of the digest.
var localKeyGenerators = map[jose.SignatureAlgorithm]func() (crypto.Signer, error){
	jose.RS256:   rsaKeyGenerator(2048),
	jose.RS384:   rsaKeyGenerator(3072),
	jose.RS512:   rsaKeyGenerator(4096),
	jose.ES256:   ecdsaKeyGenerator(elliptic.P256()),
	jose.ES384:   ecdsaKeyGenerator(elliptic.P384()),
	jose.ES512:   ecdsaKeyGenerator(elliptic.P521()),
	jose.EdDSA:   ed25519Key,
	jose.MLDSA44: mldsaKeyGenerator(mldsa.MLDSA44()),
	jose.MLDSA65: mldsaKeyGenerator(mldsa.MLDSA65()),
	jose.MLDSA87: mldsaKeyGenerator(mldsa.MLDSA87()),
}

func rsaKeyGenerator(bits int) func() (crypto.Signer, error) {
	return func() (crypto.Signer, error) {
		return rsa.GenerateKey(rand.Reader, bits)
	}
}

func ecdsaKeyGenerator(curve elliptic.Curve) func() (crypto.Signer, error) {
	return func() (crypto.Signer, error) {
		return ecdsa.GenerateKey(curve, rand.Reader)
	}
}

func ed25519Key() (crypto.Signer, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	return key, err
}

func mldsaKeyGenerator(params mldsa.Parameters) func() (crypto.Signer, error) {
	return func() (crypto.Signer, error) {
		return mldsa.GenerateKey(params)
	}
}

// rotationStrategyForAlgorithm builds a key rotation strategy for the provided
// local signer algorithm.
func rotationStrategyForAlgorithm(rotationFrequency, idTokenValidFor time.Duration, algorithm jose.SignatureAlgorithm) (rotationStrategy, error) {
	key, ok := localKeyGenerators[algorithm]
	if !ok {
		return rotationStrategy{}, fmt.Errorf("unsupported local signer algorithm %q", algorithm)
	}
	return rotationStrategy{
		rotationFrequency: rotationFrequency,
		idTokenValidFor:   idTokenValidFor,
		algorithm:         algorithm,
		key:               key,
	}, nil
}

func newJWKPair(key crypto.Signer, algorithm jose.SignatureAlgorithm) (priv, pub *jose.JSONWebKey, err error) {
	b := make([]byte, 20)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return nil, nil, fmt.Errorf("generate key id: %v", err)
	}
	keyID := hex.EncodeToString(b)

	priv = &jose.JSONWebKey{
		Key:       key,
		KeyID:     keyID,
		Algorithm: string(algorithm),
		Use:       "sig",
	}
	pub = &jose.JSONWebKey{
		Key:       key.Public(),
		KeyID:     keyID,
		Algorithm: string(algorithm),
		Use:       "sig",
	}
	return priv, pub, nil
}

type keyRotator struct {
	storage.Storage

	strategy rotationStrategy
	now      func() time.Time

	logger *slog.Logger
}

// rotationReason reports why the signing key must be rotated now, or "" if it
// does not have to be. When checkAlgorithm is set, a signing key whose algorithm
// differs from the configured one is rotated as well.
func (k keyRotator) rotationReason(keys storage.Keys, tNow time.Time, checkAlgorithm bool) string {
	if keys.SigningKey == nil {
		return "missing signing key"
	}

	if checkAlgorithm {
		if alg, err := signatureAlgorithm(keys.SigningKey); err == nil && alg != k.strategy.algorithm {
			return "signing algorithm changed"
		}
	}

	if tNow.Before(keys.NextRotation) {
		return ""
	}
	return "expired"
}

// raiseIDTokensValidFor records the configured ID token lifetime if it is longer
// than the one stored with the signing key. A key without a stored lifetime is
// left as is, the next rotation records it.
func (k keyRotator) raiseIDTokensValidFor(keys storage.Keys) error {
	outdated := func(keys storage.Keys) bool {
		return keys.IDTokensValidFor != 0 && keys.IDTokensValidFor < k.strategy.idTokenValidFor
	}
	if !outdated(keys) {
		return nil
	}

	err := k.Storage.UpdateKeys(context.Background(), func(keys storage.Keys) (storage.Keys, error) {
		// Another instance may have raised the lifetime or rotated the keys.
		if outdated(keys) {
			keys.IDTokensValidFor = k.strategy.idTokenValidFor
		}
		return keys, nil
	})
	if err != nil {
		return fmt.Errorf("update ID token lifetime of the signing key: %v", err)
	}
	return nil
}

// rotate replaces the signing key if rotationReason requires it. checkAlgorithm
// is set only on startup: switching the configured algorithm and restarting
// then takes effect immediately, while instances that share storage but are
// configured with different algorithms do not keep rotating each other's keys.
func (k keyRotator) rotate(checkAlgorithm bool) error {
	keys, err := k.GetKeys(context.Background())
	if err != nil && err != storage.ErrNotFound {
		return fmt.Errorf("get keys: %v", err)
	}

	reason := k.rotationReason(keys, k.now(), checkAlgorithm)
	if reason == "" {
		return k.raiseIDTokensValidFor(keys)
	}
	k.logger.Info("rotating signing keys", "reason", reason)

	// Generate the key outside of a storage transaction.
	key, err := k.strategy.key()
	if err != nil {
		return fmt.Errorf("generate key: %v", err)
	}
	priv, pub, err := newJWKPair(key, k.strategy.algorithm)
	if err != nil {
		return fmt.Errorf("generate JWK pair: %v", err)
	}

	var nextRotation time.Time
	err = k.Storage.UpdateKeys(context.Background(), func(keys storage.Keys) (storage.Keys, error) {
		tNow := k.now()
		reason := k.rotationReason(keys, tNow, checkAlgorithm)

		// if you are running multiple instances of dex, another instance
		// could have already rotated the keys.
		if reason == "" {
			return storage.Keys{}, errAlreadyRotated
		}

		expired := func(key storage.VerificationKey) bool {
			return tNow.After(key.Expiry)
		}

		// Remove any verification keys that have expired.
		i := 0
		for _, key := range keys.VerificationKeys {
			if !expired(key) {
				keys.VerificationKeys[i] = key
				i++
			}
		}
		keys.VerificationKeys = keys.VerificationKeys[:i]

		if keys.SigningKeyPub != nil {
			// Move current signing key to a verification only key, throwing
			// away the private part.
			verificationKey := storage.VerificationKey{
				PublicKey: keys.SigningKeyPub,
				// After demoting the signing key, keep the token around for at least
				// the amount of time an ID Token is valid for. This ensures the
				// verification key won't expire until all ID Tokens it's signed
				// expired as well, including those issued before the configured
				// lifetime was lowered.
				Expiry: tNow.Add(max(keys.IDTokensValidFor, k.strategy.idTokenValidFor)),
			}
			keys.VerificationKeys = append(keys.VerificationKeys, verificationKey)
		}

		nextRotation = k.now().Add(k.strategy.rotationFrequency)
		keys.SigningKey = priv
		keys.SigningKeyPub = pub
		keys.NextRotation = nextRotation
		keys.IDTokensValidFor = k.strategy.idTokenValidFor
		return keys, nil
	})
	if err != nil {
		return err
	}
	k.logger.Info("keys rotated", "reason", reason, "next_rotation", nextRotation)
	return nil
}
