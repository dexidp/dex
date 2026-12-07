package google

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	admin "google.golang.org/api/admin/directory/v1"
	"google.golang.org/api/option"

	"github.com/dexidp/dex/connector"
)

func TestAdminGroupAllowlist(t *testing.T) {
	const (
		clientID      = "test-client"
		subject       = "test-subject"
		email         = "reader@example.com"
		requiredGroup = "maintainers@example.com"
	)
	idToken, verifier := newGoogleTestIDToken(t, clientID, subject, email)

	for _, tt := range []struct {
		name           string
		directoryGroup string
		requestGroups  bool
		wantDenied     bool
		wantGroups     []string
	}{
		{
			name:           "member can sign in without group claims",
			directoryGroup: requiredGroup,
		},
		{
			name:           "member gets requested group claims",
			directoryGroup: requiredGroup,
			requestGroups:  true,
			wantGroups:     []string{requiredGroup},
		},
		{
			name:           "sign-in is denied without required membership",
			directoryGroup: "readers@example.com",
			wantDenied:     true,
		},
		{
			name:       "sign-in is denied without a directory service",
			wantDenied: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]string{
					"access_token": "test-access-token",
					"token_type":   "Bearer",
					"id_token":     idToken,
				})
			})
			mux.HandleFunc("GET /admin/directory/v1/groups", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("userKey") != email {
					http.Error(w, "unexpected member", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(admin.Groups{Groups: []*admin.Group{{Email: tt.directoryGroup}}})
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			c := &googleConnector{
				oauth2Config: &oauth2.Config{
					ClientID:     clientID,
					ClientSecret: "test-client-secret",
					Endpoint:     oauth2.Endpoint{TokenURL: server.URL + "/token"},
				},
				verifier:   verifier,
				httpClient: server.Client(),
				groups:     []string{requiredGroup},
			}
			if tt.directoryGroup != "" {
				svc, err := admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(server.URL))
				require.NoError(t, err)
				c.adminSrv = map[string]*admin.Service{"example.com": svc}
				c.domainToAdminEmail = map[string]string{"example.com": "admin@example.com"}
			}

			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/callback?code=test-code", nil)
			identity, err := c.HandleCallback(connector.Scopes{Groups: tt.requestGroups}, nil, request)
			if tt.wantDenied {
				var groupError *connector.UserNotInRequiredGroupsError
				require.ErrorAs(t, err, &groupError)
				require.Equal(t, email, groupError.UserID)
				return
			}
			require.NoError(t, err)
			require.Equal(t, subject, identity.UserID)
			require.ElementsMatch(t, tt.wantGroups, identity.Groups)
		})
	}
}

func newGoogleTestIDToken(t *testing.T, clientID, subject, email string) (string, *oidc.IDTokenVerifier) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	require.NoError(t, err)
	idToken, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   issuerURL,
		Subject:  subject,
		Audience: jwt.Audience{clientID},
		Expiry:   jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).Claims(map[string]any{"email": email, "email_verified": true}).Serialize()
	require.NoError(t, err)
	verifier := oidc.NewVerifier(issuerURL, &oidc.StaticKeySet{
		PublicKeys: []crypto.PublicKey{&key.PublicKey},
	}, &oidc.Config{ClientID: clientID})
	return idToken, verifier
}
