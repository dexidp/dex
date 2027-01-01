package mfa

import (
	"html"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/storage"
)

func totpOpts() totp.ValidateOpts {
	return totp.ValidateOpts{Period: totpPeriod, Skew: totpSkew, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}
}

// TestValidateTOTPCode covers replay protection: a code is single-use per
// time-step, while a code from a later step is still accepted.
func TestValidateTOTPCode(t *testing.T) {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "dex", AccountName: "user@example.com"})
	require.NoError(t, err)
	secret := key.Secret()

	now := time.Unix(1700000000, 0)
	code, err := totp.GenerateCodeCustom(secret, now, totpOpts())
	require.NoError(t, err)

	// First use is accepted and reports the matched counter.
	ok, counter := validateTOTPCode(secret, code, now, 0)
	require.True(t, ok)
	require.Equal(t, now.Unix()/totpPeriod, counter)

	// Replaying the same code with that counter recorded is rejected.
	ok, _ = validateTOTPCode(secret, code, now, counter)
	require.False(t, ok, "replayed code must be rejected")

	// A wrong code is rejected.
	ok, _ = validateTOTPCode(secret, "000000", now, 0)
	require.False(t, ok)

	// A code from the next step is accepted and advances the counter.
	next := now.Add(totpPeriod * time.Second)
	nextCode, err := totp.GenerateCodeCustom(secret, next, totpOpts())
	require.NoError(t, err)
	ok, nextCounter := validateTOTPCode(secret, nextCode, next, counter)
	require.True(t, ok)
	require.Greater(t, nextCounter, counter)
}

// TestTOTPEnrollmentSecretStoredMeanwhile checks that opening the enrollment page
// keeps a secret that another request has stored since the identity was read, and
// that the page shows the stored secret.
func TestTOTPEnrollmentSecretStoredMeanwhile(t *testing.T) {
	provider := NewTOTPProvider("test-issuer", nil)
	key, err := provider.generate("mock", "user@example.com")
	require.NoError(t, err)

	unconfirmed := storage.MFASecret{AuthenticatorID: "totp", Type: "TOTP", Secret: key.String()}
	confirmed := unconfirmed
	confirmed.Confirmed = true
	confirmed.LastUsedCounter = 42

	tests := []struct {
		name string
		// stored is the secret another request stores, nil if there is none.
		stored *storage.MFASecret
		wantQR bool
	}{
		{name: "no other request", wantQR: true},
		{name: "unconfirmed secret stored", stored: &unconfirmed, wantQR: true},
		{name: "confirmed secret stored", stored: &confirmed},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, router, store := newTestHandler(t, map[string]Provider{"totp": provider}, []string{"totp"})
			// A UTC time keeps the time zone data out of the failure output.
			h.Now = func() time.Time { return time.Unix(1700000000, 0).UTC() }

			ctx := t.Context()
			authReq := storage.AuthRequest{
				ID:          "test-totp-enrollment",
				ClientID:    "example-app",
				Expiry:      time.Now().Add(time.Hour),
				HMACKey:     randomHMACKey(t),
				LoggedIn:    true,
				Claims:      storage.Claims{UserID: "user-1", Email: "user@example.com"},
				ConnectorID: "mock",
			}
			require.NoError(t, store.CreateAuthRequest(ctx, authReq))
			require.NoError(t, store.CreateUserIdentity(ctx, storage.UserIdentity{
				UserID:      "user-1",
				ConnectorID: "mock",
				Claims:      authReq.Claims,
			}))

			if tc.stored != nil {
				h.Storage = &identityChangeStorage{Storage: store, change: func(u *storage.UserIdentity) {
					stored := *tc.stored
					u.MFASecrets = map[string]*storage.MFASecret{"totp": &stored}
				}}
			}

			hmacVal := internal.SignStep(authReq, internal.Authenticator("totp"))
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet,
				"/mfa/totp?req="+authReq.ID+"&hmac="+hmacVal+"&authenticator=totp", nil))
			require.Equal(t, http.StatusOK, rr.Code)

			identity, err := store.GetUserIdentity(ctx, "user-1", "mock")
			require.NoError(t, err)
			got := identity.MFASecrets["totp"]
			require.NotNil(t, got)
			if tc.stored != nil {
				require.Equal(t, tc.stored, got, "the stored secret must be kept")
			}

			body := html.UnescapeString(rr.Body.String())
			if !tc.wantQR {
				require.NotContains(t, body, "data:image/png;base64,", "a confirmed secret must not be shown")
				return
			}
			qrCode, err := generateTOTPQRCode(got.Secret)
			require.NoError(t, err)
			require.Contains(t, body, qrCode, "the page must show the stored secret")
		})
	}
}
