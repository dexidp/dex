package tokens

import (
	"crypto/sha256"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/dexidp/dex/server/internal"
)

// digestForSigAlg maps signing algorithms to the digest used for at_hash and
// c_hash, as specified by the OpenID Connect Token Hash Algorithm Implementer's
// Guide 1.0: https://openid.net/specs/openid-connect-token-hash-algorithms-1_0.html
var digestForSigAlg = map[jose.SignatureAlgorithm]func([]byte) []byte{
	jose.RS256:   sha256Digest,
	jose.RS384:   sha384Digest,
	jose.RS512:   sha512Digest,
	jose.ES256:   sha256Digest,
	jose.ES384:   sha384Digest,
	jose.ES512:   sha512Digest,
	jose.EdDSA:   sha512Digest, // Ed25519 uses SHA-512
	jose.MLDSA44: shake256Digest64,
	jose.MLDSA65: shake256Digest64,
	jose.MLDSA87: shake256Digest64,
}

func sha256Digest(b []byte) []byte { sum := sha256.Sum256(b); return sum[:] }
func sha384Digest(b []byte) []byte { sum := sha512.Sum384(b); return sum[:] }
func sha512Digest(b []byte) []byte { sum := sha512.Sum512(b); return sum[:] }

// shake256Digest64 returns 64 bytes of SHAKE256 output, the fixed length the
// guide specifies for the ML-DSA algorithms.
func shake256Digest64(b []byte) []byte { return sha3.SumSHAKE256(b, 64) }

// AccessTokenHash computes the at_hash/c_hash value for the given signing
// algorithm: the left-most half of the digest of the token, base64url-encoded.
func AccessTokenHash(alg jose.SignatureAlgorithm, accessToken string) (string, error) {
	digest, ok := digestForSigAlg[alg]
	if !ok {
		return "", fmt.Errorf("unsupported signature algorithm: %s", alg)
	}

	sum := digest([]byte(accessToken))
	return base64.RawURLEncoding.EncodeToString(sum[:len(sum)/2]), nil
}

// Audience is an ID token's aud claim; it marshals to a single string when there
// is exactly one entry, otherwise to an array.
type Audience []string

func (a Audience) contains(aud string) bool {
	for _, e := range a {
		if aud == e {
			return true
		}
	}
	return false
}

func (a Audience) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]string(a))
}

type IDTokenClaims struct {
	Issuer           string   `json:"iss"`
	Subject          string   `json:"sub"`
	Audience         Audience `json:"aud"`
	Expiry           int64    `json:"exp"`
	IssuedAt         int64    `json:"iat"`
	JWTID            string   `json:"jti,omitempty"`
	AuthorizingParty string   `json:"azp,omitempty"`
	Nonce            string   `json:"nonce,omitempty"`
	AuthTime         int64    `json:"auth_time,omitempty"`

	// SessionID is the OIDC "sid" claim: the browser session this token was issued
	// under. Present only when sessions are enabled. It lets an RP correlate a
	// back-channel logout token with the session it holds, and lets dex tell a
	// current id_token_hint from a stale one at the logout endpoint.
	SessionID string `json:"sid,omitempty"`

	AccessTokenHash string `json:"at_hash,omitempty"`
	CodeHash        string `json:"c_hash,omitempty"`

	Email         string `json:"email,omitempty"`
	EmailVerified *bool  `json:"email_verified,omitempty"`

	Groups []string `json:"groups,omitempty"`

	Name              string `json:"name,omitempty"`
	PreferredUsername string `json:"preferred_username,omitempty"`

	FederatedIDClaims *FederatedIDClaims `json:"federated_claims,omitempty"`

	// Act names the party acting on behalf of the subject (RFC 8693 §4.1).
	// Only tokens minted by a delegated token exchange carry it.
	Act *ActorClaims `json:"act,omitempty"`

	// Scope lists the scopes granted to a delegated token (RFC 8693 §4.2),
	// space-separated. Only tokens minted by a delegated token exchange carry
	// it, and only when scopes were granted.
	Scope string `json:"scope,omitempty"`

	// ClientID names the client that requested a delegated token (RFC 8693
	// §4.3). Only tokens minted by a delegated token exchange carry it.
	ClientID string `json:"client_id,omitempty"`
}

// ActorClaims is the RFC 8693 "act" claim: the actor's issuer and subject, as
// the actor token's verified claims stated them. Act, when set, is the prior
// actor of a delegation chain.
type ActorClaims struct {
	Issuer  string       `json:"iss,omitempty"`
	Subject string       `json:"sub"`
	Act     *ActorClaims `json:"act,omitempty"`
}

// FederatedIDClaims carries the upstream connector's identity for the
// federated:id scope.
type FederatedIDClaims struct {
	ConnectorID string `json:"connector_id,omitempty"`
	UserID      string `json:"user_id,omitempty"`
}

// GetClientID resolves the requesting client from an audience and azp: the single
// audience entry, or the azp when the audience holds several clients.
func GetClientID(aud Audience, azp string) (string, error) {
	switch len(aud) {
	case 0:
		return "", fmt.Errorf("no audience is set, could not find ClientID")
	case 1:
		return aud[0], nil
	default:
		return azp, nil
	}
}

// GetAudience builds the aud claim for a client and its requested scopes,
// including any cross-client peers the scopes name.
func GetAudience(clientID string, scopes []string) Audience {
	var aud Audience

	for _, scope := range scopes {
		if peerID, ok := ParseCrossClientScope(scope); ok {
			aud = append(aud, peerID)
		}
	}

	if len(aud) == 0 {
		// Client didn't ask for cross client audience. Set the current
		// client as the audience.
		aud = Audience{clientID}
		// Client asked for cross client audience:
		// if the current client was not requested explicitly
	} else if !aud.contains(clientID) {
		// by default it becomes one of entries in Audience
		aud = append(aud, clientID)
	}

	return aud
}

// GenSubject encodes a (userID, connectorID) pair into an ID token subject.
func GenSubject(userID string, connID string) (string, error) {
	sub := &internal.IDTokenSubject{
		UserId: userID,
		ConnId: connID,
	}

	return internal.Marshal(sub)
}
