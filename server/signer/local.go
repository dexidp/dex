package signer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/dexidp/dex/storage"
)

// LocalConfig holds configuration for the local signer.
type LocalConfig struct {
	// KeysRotationPeriod defines the duration of time after which the signing keys will be rotated.
	KeysRotationPeriod string `json:"keysRotationPeriod"`
	// Algorithm defines the signing algorithm used for newly generated local keys.
	// If the stored signing key uses a different algorithm when Dex starts, it is
	// rotated right away so that the new algorithm takes effect on restart.
	// Supported values are RS256 (default), RS384, RS512, ES256, ES384, ES512,
	// EdDSA (Ed25519), ML-DSA-44, ML-DSA-65 and ML-DSA-87.
	Algorithm jose.SignatureAlgorithm `json:"algorithm"`
}

// SigningAlgorithm returns the configured signing algorithm, RS256 if none is
// set, or an error if the algorithm is not supported for local keys.
func (c *LocalConfig) SigningAlgorithm() (jose.SignatureAlgorithm, error) {
	if c.Algorithm == "" {
		return jose.RS256, nil
	}
	if _, ok := localKeyGenerators[c.Algorithm]; ok {
		return c.Algorithm, nil
	}
	return "", fmt.Errorf("unsupported local signer algorithm %q", c.Algorithm)
}

// Open creates a new local signer.
func (c *LocalConfig) Open(_ context.Context, s storage.Storage, idTokenValidFor time.Duration, now func() time.Time, logger *slog.Logger) (Signer, error) {
	rotateKeysAfter, err := time.ParseDuration(c.KeysRotationPeriod)
	if err != nil {
		return nil, fmt.Errorf("invalid config value %q for local signer rotation period: %v", c.KeysRotationPeriod, err)
	}

	alg, err := c.SigningAlgorithm()
	if err != nil {
		return nil, fmt.Errorf("invalid config value %q for local signer algorithm: %v", c.Algorithm, err)
	}

	strategy, err := rotationStrategyForAlgorithm(rotateKeysAfter, idTokenValidFor, alg)
	if err != nil {
		return nil, err
	}
	r := &keyRotator{s, strategy, now, logger}
	return &localSigner{
		keys:    newKeyCache(s, idTokenValidFor, now),
		rotator: r,
		logger:  logger,
	}, nil
}

// localSigner signs payloads using keys stored in the Dex storage.
// It manages key rotation and storage using the existing keyRotator logic.
type localSigner struct {
	keys    *keyCache
	rotator *keyRotator
	logger  *slog.Logger
}

// Start begins key rotation in a new goroutine, closing once the context is canceled.
//
// The method blocks until after the first attempt to rotate keys has completed. That way
// healthy storages will return from this call with valid keys.
func (l *localSigner) Start(ctx context.Context) {
	// Try to rotate immediately so properly configured storages will have a
	// signing key for the configured algorithm.
	if err := l.rotator.rotate(true); err != nil {
		l.logRotateError(err)
	}
	l.refreshKeys(ctx)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second * 30):
				if err := l.rotator.rotate(false); err != nil {
					l.logRotateError(err)
				}
				l.refreshKeys(ctx)
			}
		}
	}()
}

// refreshKeys reloads the cached keys after a rotation check, which may have
// replaced them.
func (l *localSigner) refreshKeys(ctx context.Context) {
	if _, err := l.keys.refresh(ctx); err != nil && !errors.Is(err, storage.ErrNotFound) {
		l.logger.Error("failed to refresh signing keys", "err", err)
	}
}

func (l *localSigner) logRotateError(err error) {
	if errors.Is(err, errAlreadyRotated) {
		l.logger.Info("key rotation not needed", "err", err)
		return
	}
	l.logger.Error("failed to rotate keys", "err", err)
}

func (l *localSigner) Sign(ctx context.Context, payload []byte) (string, error) {
	return l.SignWithType(ctx, payload, "")
}

func (l *localSigner) SignWithType(ctx context.Context, payload []byte, typ string) (string, error) {
	keys, err := l.keys.get(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get keys: %v", err)
	}

	signingKey := keys.SigningKey
	if signingKey == nil {
		return "", fmt.Errorf("no key to sign payload with")
	}
	signingAlg, err := signatureAlgorithm(signingKey)
	if err != nil {
		return "", err
	}

	return signPayload(signingKey, signingAlg, payload, typ)
}

// ValidationKeys reads the keys from the storage, bypassing the cache, so that
// the key set served on /keys and used to verify tokens includes a key that
// another instance has just rotated in.
func (l *localSigner) ValidationKeys(ctx context.Context) ([]*jose.JSONWebKey, error) {
	keys, err := l.keys.storage.GetKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get keys: %v", err)
	}

	if keys.SigningKeyPub == nil {
		return nil, fmt.Errorf("no public keys found")
	}

	jwks := make([]*jose.JSONWebKey, len(keys.VerificationKeys)+1)
	jwks[0] = keys.SigningKeyPub
	for i, verificationKey := range keys.VerificationKeys {
		jwks[i+1] = verificationKey.PublicKey
	}
	return jwks, nil
}

func (l *localSigner) NextRotation(ctx context.Context) (time.Time, error) {
	keys, err := l.keys.storage.GetKeys(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to get keys: %v", err)
	}
	return keys.NextRotation, nil
}

func (l *localSigner) RotateKeys(_ context.Context, revokeOldKeys bool) error {
	if err := l.rotator.rotateNow(revokeOldKeys); err != nil {
		// Some storages report a conflict with another instance as "already
		// rotated", but that rotation did not revoke the old keys.
		return fmt.Errorf("requested rotation failed, try again: %v", err)
	}
	// Drop the cached keys so that the next token is signed with the new one.
	l.keys.keys.Store(nil)
	return nil
}

func (l *localSigner) Algorithm(ctx context.Context) (jose.SignatureAlgorithm, error) {
	keys, err := l.keys.get(ctx)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", fmt.Errorf("failed to get keys: %v", err)
	}
	if keys.SigningKey == nil {
		return l.rotator.strategy.algorithm, nil
	}
	return signatureAlgorithm(keys.SigningKey)
}
