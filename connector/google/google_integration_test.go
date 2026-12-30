package google

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	admin "google.golang.org/api/admin/directory/v1"
	cloudidentity "google.golang.org/api/cloudidentity/v1"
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

func TestCloudIdentityLoginAndRefresh(t *testing.T) {
	const (
		clientID      = "test-client"
		subject       = "test-subject"
		requiredGroup = "maintainers@example.com"
	)
	server, verifier := newCloudIdentityTestServer(t, clientID, subject)

	for _, tt := range []struct {
		name              string
		scopes            connector.Scopes
		requiredGroups    []string
		wantLoginGroups   []string
		wantRefreshGroups []string
	}{
		{
			name:              "group claims reflect changed membership on refresh",
			scopes:            connector.Scopes{Groups: true, OfflineAccess: true},
			wantLoginGroups:   []string{"readers@example.com", "writers@example.com", requiredGroup},
			wantRefreshGroups: []string{"readers@example.com"},
		},
		{
			name:           "allowlist-only login omits groups and enforces membership on refresh",
			scopes:         connector.Scopes{OfflineAccess: true},
			requiredGroups: []string{requiredGroup},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			c := &googleConnector{
				oauth2Config: &oauth2.Config{
					ClientID:     clientID,
					ClientSecret: "test-client-secret",
					Endpoint:     oauth2.Endpoint{TokenURL: server.URL + "/token"},
					Scopes:       []string{"openid", "email", cloudidentity.CloudIdentityGroupsReadonlyScope},
				},
				verifier:                       verifier,
				httpClient:                     newCloudIdentityTestClient(t, server),
				groups:                         tt.requiredGroups,
				fetchTransitiveGroupMembership: true,
			}
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/callback?code=test-code", nil)
			identity, err := c.HandleCallback(tt.scopes, nil, request)
			require.NoError(t, err)
			require.Equal(t, subject, identity.UserID)
			require.ElementsMatch(t, tt.wantLoginGroups, identity.Groups)
			require.Equal(t, "test-refresh-token", string(identity.ConnectorData))

			refreshed, err := c.Refresh(ctx, tt.scopes, identity)
			if len(tt.requiredGroups) > 0 {
				var groupError *connector.UserNotInRequiredGroupsError
				require.ErrorAs(t, err, &groupError)
				require.Equal(t, identity.Email, groupError.UserID)
				require.Equal(t, tt.requiredGroups, groupError.Groups)
				return
			}
			require.NoError(t, err)
			require.ElementsMatch(t, tt.wantRefreshGroups, refreshed.Groups)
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

type cloudIdentityTestTransport struct {
	endpoint  *url.URL
	transport http.RoundTripper
}

func (t cloudIdentityTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Host {
	case "cloudidentity.googleapis.com":
		req = req.Clone(req.Context())
		req.URL.Scheme = t.endpoint.Scheme
		req.URL.Host = t.endpoint.Host
		req.Host = t.endpoint.Host
	case t.endpoint.Host:
	default:
		return nil, fmt.Errorf("unexpected upstream host %q", req.URL.Host)
	}
	return t.transport.RoundTrip(req)
}

func newCloudIdentityTestClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "never")
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "googleapis.com")

	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)

	return &http.Client{Transport: cloudIdentityTestTransport{
		endpoint:  endpoint,
		transport: server.Client().Transport,
	}}
}

func newCloudIdentityTestServer(t *testing.T, clientID, subject string) (*httptest.Server, *oidc.IDTokenVerifier) {
	t.Helper()
	const (
		email             = "reader@example.com"
		directGroup       = "readers@example.com"
		childGroup        = "writers@example.com"
		requiredGroup     = "maintainers@example.com"
		authorizationCode = "test-code"
		refreshToken      = "test-refresh-token"
		loginAccessToken  = "test-login-access"
		newAccessToken    = "test-refresh-access"
	)

	idToken, verifier := newGoogleTestIDToken(t, clientID, subject, email)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		var accessToken string
		switch {
		case r.FormValue("grant_type") == "authorization_code" && r.FormValue("code") == authorizationCode:
			accessToken = loginAccessToken
		case r.FormValue("grant_type") == "refresh_token" && r.FormValue("refresh_token") == refreshToken:
			accessToken = newAccessToken
		default:
			http.Error(w, "unexpected token request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": refreshToken,
			"id_token":      idToken,
		})
	})

	type groupRequest struct {
		bearer string
		member string
		page   string
	}
	group := func(email string) []*cloudidentity.MembershipRelation {
		return []*cloudidentity.MembershipRelation{{GroupKey: &cloudidentity.EntityKey{Id: email}}}
	}
	membershipPages := map[groupRequest]cloudidentity.SearchDirectGroupsResponse{
		{bearer: loginAccessToken, member: email}: {
			Memberships:   group(directGroup),
			NextPageToken: "next",
		},
		{bearer: loginAccessToken, member: email, page: "next"}: {Memberships: group(childGroup)},
		{bearer: loginAccessToken, member: childGroup}:          {Memberships: group(requiredGroup)},
		{bearer: loginAccessToken, member: directGroup}:         {},
		{bearer: loginAccessToken, member: requiredGroup}:       {},
		{bearer: newAccessToken, member: email}:                 {Memberships: group(directGroup)},
		{bearer: newAccessToken, member: directGroup}:           {},
	}
	mux.HandleFunc("GET /v1/groups/-/memberships:searchDirectGroups", func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		member, ok := testCloudIdentityMemberKey(r.URL.Query().Get("query"))
		if !ok {
			http.Error(w, "invalid member query", http.StatusBadRequest)
			return
		}
		result, ok := membershipPages[groupRequest{bearer: bearer, member: member, page: r.URL.Query().Get("pageToken")}]
		if !ok {
			http.Error(w, "unexpected membership request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(result)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, verifier
}
