package signer

import (
	"context"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Signer is an interface for signing payloads and retrieving validation keys.
type Signer interface {
	// Sign signs the provided payload.
	Sign(ctx context.Context, payload []byte) (string, error)
	// SignWithType signs the provided payload with the given JWT "typ" header,
	// omitted when typ is empty.
	SignWithType(ctx context.Context, payload []byte, typ string) (string, error)
	// ValidationKeys returns the current public keys used for signature validation.
	ValidationKeys(ctx context.Context) ([]*jose.JSONWebKey, error)
	// Algorithm returns the signing algorithm used by this signer.
	Algorithm(ctx context.Context) (jose.SignatureAlgorithm, error)
	// Start starts any background tasks required by the signer (e.g., key rotation).
	Start(ctx context.Context)
}

// RotationScheduler is implemented by signers that rotate their own keys on a
// schedule. The keys endpoint uses it to shorten how long clients cache the key
// set before a scheduled rotation.
type RotationScheduler interface {
	// NextRotation returns the time of the next scheduled rotation of the
	// signing key. A key can still be rotated earlier, for example when the
	// configured algorithm changes on restart.
	NextRotation(ctx context.Context) (time.Time, error)
}

// Rotator is implemented by signers that can rotate their keys on request.
type Rotator interface {
	// RotateKeys replaces the signing key right away. The old public keys are
	// kept until the tokens they signed expire, unless revokeOldKeys is set: then
	// they are removed and those tokens stop passing verification.
	RotateKeys(ctx context.Context, revokeOldKeys bool) error
}
