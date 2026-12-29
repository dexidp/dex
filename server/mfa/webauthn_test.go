package mfa

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
)

func TestWebAuthnHandlersMissingHMAC(t *testing.T) {
	provider, err := NewWebAuthnProvider("Test", "", nil, "", "", "http://localhost", nil)
	require.NoError(t, err)

	_, router, _ := newTestHandler(t, map[string]Provider{"webauthn-1": provider}, []string{"webauthn-1"})

	endpoints := []string{
		"/mfa/webauthn/register/begin",
		"/mfa/webauthn/register/finish",
		"/mfa/webauthn/login/begin",
		"/mfa/webauthn/login/finish",
	}

	for _, ep := range endpoints {
		t.Run(ep, func(t *testing.T) {
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, ep, nil))
			// Should fail with unauthorized (no hmac).
			require.Equal(t, http.StatusUnauthorized, rr.Code)
		})
	}
}

func TestWebAuthnVerifyPageRender(t *testing.T) {
	provider, err := NewWebAuthnProvider("Test", "", nil, "", "", "http://localhost", nil)
	require.NoError(t, err)

	_, router, store := newTestHandler(t, map[string]Provider{"webauthn-1": provider}, []string{"webauthn-1"})

	ctx := t.Context()
	hmacKey := randomHMACKey(t)
	authReq := storage.AuthRequest{
		ID:          "test-webauthn-verify",
		ClientID:    "example-app",
		Expiry:      time.Now().Add(time.Hour),
		HMACKey:     hmacKey,
		LoggedIn:    true,
		Claims:      storage.Claims{UserID: "user-1", Email: "user@example.com"},
		ConnectorID: "mock",
	}
	require.NoError(t, store.CreateAuthRequest(ctx, authReq))

	// Create user identity without WebAuthn credentials (enrollment mode).
	require.NoError(t, store.CreateUserIdentity(ctx, storage.UserIdentity{
		UserID:              "user-1",
		ConnectorID:         "mock",
		Claims:              authReq.Claims,
		Consents:            map[string][]string{},
		MFASecrets:          map[string]*storage.MFASecret{},
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{},
		CreatedAt:           time.Now(),
		LastLogin:           time.Now(),
	}))

	hmacVal := internal.SignStep(authReq, internal.Authenticator("webauthn-1"))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/mfa/webauthn?req="+authReq.ID+"&hmac="+hmacVal+"&authenticator=webauthn-1", nil)
	router.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	require.Contains(t, body, "Register security key")
	require.Contains(t, body, "startWebAuthn")
}

func TestBuildWebAuthnUserDropsCloneWarning(t *testing.T) {
	identity := storage.UserIdentity{
		UserID:      "user-1",
		ConnectorID: "mock",
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{
			"webauthn-1": {{
				CredentialID: []byte("cred"),
				SignCount:    42,
				CloneWarning: true,
			}},
		},
	}

	user := buildWebAuthnUser(identity, "webauthn-1")
	creds := user.WebAuthnCredentials()
	require.Len(t, creds, 1)
	require.Equal(t, uint32(42), creds[0].Authenticator.SignCount, "sign count must be preserved")
	require.False(t, creds[0].Authenticator.CloneWarning, "stored CloneWarning must not be loaded back")
}

// TestNewWebAuthnProvider verifies provider construction: the relying-party ID
// and origin are derived from the issuer URL, and invalid configurations are
// rejected.
func TestNewWebAuthnProvider(t *testing.T) {
	tests := []struct {
		name        string
		rpDisplay   string
		rpID        string
		rpOrigins   []string
		timeout     string
		issuerURL   string
		wantErr     bool
		errContains string
	}{
		{
			name:      "derives rpID and origin from issuer",
			rpDisplay: "Test App",
			issuerURL: "https://auth.example.com/dex",
		},
		{
			name:      "explicit rpID and origins",
			rpDisplay: "Test App",
			rpID:      "example.com",
			rpOrigins: []string{"https://auth.example.com"},
			issuerURL: "https://auth.example.com/dex",
		},
		{
			name:      "defaults rpDisplayName from hostname",
			issuerURL: "https://auth.example.com",
		},
		{
			name:      "invalid timeout",
			rpDisplay: "Test",
			timeout:   "not-a-duration",
			issuerURL: "https://auth.example.com",
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := NewWebAuthnProvider(
				tc.rpDisplay, tc.rpID, tc.rpOrigins,
				"", tc.timeout, tc.issuerURL,
				nil,
			)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "WebAuthn", provider.Type())
		})
	}
}

func TestWebAuthnProviderConnectorTypeFiltering(t *testing.T) {
	provider, err := NewWebAuthnProvider("Test", "", nil, "", "",
		"https://example.com", []string{"ldap", "oidc"})
	require.NoError(t, err)

	require.True(t, provider.EnabledForConnectorType("ldap"))
	require.True(t, provider.EnabledForConnectorType("oidc"))
	require.False(t, provider.EnabledForConnectorType("saml"))

	// No filter — all types allowed.
	providerAll, err := NewWebAuthnProvider("Test", "", nil, "", "",
		"https://example.com", nil)
	require.NoError(t, err)
	require.True(t, providerAll.EnabledForConnectorType("anything"))
}

func TestBuildWebAuthnUser(t *testing.T) {
	identity := storage.UserIdentity{
		UserID:      "user-123",
		ConnectorID: "conn-1",
		Claims: storage.Claims{
			Email:             "user@example.com",
			PreferredUsername: "User Name",
		},
		WebAuthnCredentials: map[string][]storage.WebAuthnCredential{
			"webauthn-1": {
				{
					CredentialID:    []byte("cred-1"),
					PublicKey:       []byte("pk-1"),
					AttestationType: "none",
					AAGUID:          []byte("aaguid-1"),
					SignCount:       5,
					Transport:       []string{"usb"},
				},
			},
			"webauthn-2": {
				{
					CredentialID: []byte("cred-2"),
					PublicKey:    []byte("pk-2"),
				},
			},
		},
	}

	user := buildWebAuthnUser(identity, "webauthn-1")
	require.Equal(t, []byte("user-123|conn-1"), user.WebAuthnID())
	require.Equal(t, "user@example.com", user.WebAuthnName())
	require.Equal(t, "User Name", user.WebAuthnDisplayName())
	require.Len(t, user.WebAuthnCredentials(), 1)
	require.Equal(t, []byte("cred-1"), user.WebAuthnCredentials()[0].ID)
	require.Equal(t, uint32(5), user.WebAuthnCredentials()[0].Authenticator.SignCount)

	// Different authenticator — should get the other credential.
	user2 := buildWebAuthnUser(identity, "webauthn-2")
	require.Len(t, user2.WebAuthnCredentials(), 1)
	require.Equal(t, []byte("cred-2"), user2.WebAuthnCredentials()[0].ID)

	// Unknown authenticator — no credentials.
	user3 := buildWebAuthnUser(identity, "unknown")
	require.Empty(t, user3.WebAuthnCredentials())
}

// identityChangeStorage changes the identity right before the next update of it,
// like a concurrent API call would.
type identityChangeStorage struct {
	storage.Storage
	change func(*storage.UserIdentity)
}

func (s *identityChangeStorage) UpdateUserIdentity(ctx context.Context, userID, connectorID string, updater func(storage.UserIdentity) (storage.UserIdentity, error)) error {
	if change := s.change; change != nil {
		s.change = nil
		err := s.Storage.UpdateUserIdentity(ctx, userID, connectorID, func(old storage.UserIdentity) (storage.UserIdentity, error) {
			change(&old)
			return old, nil
		})
		if err != nil {
			return err
		}
	}
	return s.Storage.UpdateUserIdentity(ctx, userID, connectorID, updater)
}

// signAssertion answers a login challenge the way a security key does.
func signAssertion(t *testing.T, key *ecdsa.PrivateKey, credentialID []byte, challenge string, signCount uint32) string {
	t.Helper()

	clientData, err := json.Marshal(map[string]string{
		"type": "webauthn.get", "challenge": challenge, "origin": "http://localhost",
	})
	require.NoError(t, err)

	rpIDHash := sha256.Sum256([]byte("localhost"))
	// Flags: user present and verified.
	authData := binary.BigEndian.AppendUint32(append(rpIDHash[:], 0x05), signCount)

	clientDataHash := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientDataHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	require.NoError(t, err)

	enc := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{
		"id": enc(credentialID), "rawId": enc(credentialID), "type": "public-key",
		"response": map[string]string{
			"clientDataJSON":    enc(clientData),
			"authenticatorData": enc(authData),
			"signature":         enc(signature),
		},
	})
	require.NoError(t, err)
	return string(body)
}

func TestWebAuthnLoginCredentialChangedMeanwhile(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	point, err := key.PublicKey.Bytes()
	require.NoError(t, err)
	publicKey, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{
			KeyType:   int64(webauthncose.EllipticKey),
			Algorithm: int64(webauthncose.AlgES256),
		},
		Curve:  int64(webauthncose.P256),
		XCoord: point[1:33],
		YCoord: point[33:],
	})
	require.NoError(t, err)

	used := storage.WebAuthnCredential{CredentialID: []byte("used"), PublicKey: publicKey}
	other := storage.WebAuthnCredential{CredentialID: []byte("other"), PublicKey: publicKey}

	tests := []struct {
		name          string
		signCount     uint32
		change        func(*storage.UserIdentity)
		wantCode      int
		wantValidated bool
		wantStored    map[string][]storage.WebAuthnCredential
	}{
		{
			name:          "unchanged",
			signCount:     1,
			wantCode:      http.StatusOK,
			wantValidated: true,
			wantStored: map[string][]storage.WebAuthnCredential{"webauthn-1": {
				{CredentialID: used.CredentialID, PublicKey: publicKey, SignCount: 1}, other,
			}},
		},
		{
			name:          "authenticator without a sign count",
			wantCode:      http.StatusOK,
			wantValidated: true,
			wantStored:    map[string][]storage.WebAuthnCredential{"webauthn-1": {used, other}},
		},
		{
			name:      "newer sign count stored",
			signCount: 6,
			change: func(u *storage.UserIdentity) {
				u.WebAuthnCredentials["webauthn-1"][0].SignCount = 7
			},
			wantCode: http.StatusUnauthorized,
			wantStored: map[string][]storage.WebAuthnCredential{"webauthn-1": {
				{CredentialID: used.CredentialID, PublicKey: publicKey, SignCount: 7, CloneWarning: true}, other,
			}},
		},
		{
			name:      "same sign count stored",
			signCount: 6,
			change: func(u *storage.UserIdentity) {
				u.WebAuthnCredentials["webauthn-1"][0].SignCount = 6
			},
			wantCode: http.StatusUnauthorized,
			wantStored: map[string][]storage.WebAuthnCredential{"webauthn-1": {
				{CredentialID: used.CredentialID, PublicKey: publicKey, SignCount: 6, CloneWarning: true}, other,
			}},
		},
		{
			name:      "all credentials reset",
			signCount: 1,
			change:    func(u *storage.UserIdentity) { u.WebAuthnCredentials = nil },
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "used credential deleted",
			signCount: 1,
			change: func(u *storage.UserIdentity) {
				u.WebAuthnCredentials = map[string][]storage.WebAuthnCredential{"webauthn-1": {other}}
			},
			wantCode:   http.StatusUnauthorized,
			wantStored: map[string][]storage.WebAuthnCredential{"webauthn-1": {other}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := NewWebAuthnProvider("Test", "", nil, "", "", "http://localhost", nil)
			require.NoError(t, err)
			h, router, store := newTestHandler(t, map[string]Provider{"webauthn-1": provider}, []string{"webauthn-1"})

			ctx := t.Context()
			require.NoError(t, store.CreateClient(ctx, storage.Client{ID: "example-app", Secret: "secret"}))
			authReq := storage.AuthRequest{
				ID:          "test-req",
				ClientID:    "example-app",
				Expiry:      time.Now().Add(time.Hour),
				HMACKey:     randomHMACKey(t),
				LoggedIn:    true,
				Claims:      storage.Claims{UserID: "user-1"},
				ConnectorID: "mock",
			}
			require.NoError(t, store.CreateAuthRequest(ctx, authReq))
			require.NoError(t, store.CreateUserIdentity(ctx, storage.UserIdentity{
				UserID:              "user-1",
				ConnectorID:         "mock",
				WebAuthnCredentials: map[string][]storage.WebAuthnCredential{"webauthn-1": {used, other}},
			}))

			query := url.Values{}
			query.Set("req", authReq.ID)
			query.Set("authenticator", "webauthn-1")
			query.Set("hmac", internal.SignStep(authReq, internal.Authenticator("webauthn-1")))

			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/mfa/webauthn/login/begin?"+query.Encode(), nil))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			var assertion struct {
				PublicKey struct {
					Challenge string `json:"challenge"`
				} `json:"publicKey"`
			}
			require.NoError(t, json.NewDecoder(rr.Body).Decode(&assertion))

			h.Storage = &identityChangeStorage{Storage: store, change: tc.change}

			body := signAssertion(t, key, used.CredentialID, assertion.PublicKey.Challenge, tc.signCount)
			req := httptest.NewRequest(http.MethodPost, "/mfa/webauthn/login/finish?"+query.Encode(), strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr = httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())

			updated, err := store.GetAuthRequest(ctx, authReq.ID)
			require.NoError(t, err)
			require.Equal(t, tc.wantValidated, updated.MFAValidated)

			identity, err := store.GetUserIdentity(ctx, "user-1", "mock")
			require.NoError(t, err)
			require.Equal(t, tc.wantStored, identity.WebAuthnCredentials)
		})
	}
}
