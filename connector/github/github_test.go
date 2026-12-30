package github

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/connector"
)

type testResponse struct {
	data     interface{}
	nextLink string
	lastLink string
}

func TestUserGroups(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user/orgs": {
			data:     []org{{Login: "org-1"}, {Login: "org-2"}},
			nextLink: "/user/orgs?since=2",
			lastLink: "/user/orgs?since=2",
		},
		"/user/orgs?since=2": {data: []org{{Login: "org-3"}}},
		"/user/teams": {
			data: []team{
				{Name: "team-1", Org: org{Login: "org-1"}},
				{Name: "team-2", Org: org{Login: "org-1"}},
			},
			nextLink: "/user/teams?since=2",
			lastLink: "/user/teams?since=2",
		},
		"/user/teams?since=2": {
			data: []team{
				{Name: "team-3", Org: org{Login: "org-1"}},
				{Name: "team-4", Org: org{Login: "org-2"}},
			},
			nextLink: "/user/teams?since=2",
			lastLink: "/user/teams?since=2",
		},
	})
	defer s.Close()

	c := githubConnector{apiURL: s.URL}
	groups, err := c.userGroups(context.Background(), newClient())

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"org-1",
		"org-1:team-1",
		"org-1:team-2",
		"org-1:team-3",
		"org-2",
		"org-2:team-4",
		"org-3",
	})
}

func TestUserGroupsWithoutOrgs(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user/orgs":  {data: []org{}},
		"/user/teams": {data: []team{}},
	})
	defer s.Close()

	c := githubConnector{apiURL: s.URL}
	groups, err := c.userGroups(context.Background(), newClient())

	expectNil(t, err)
	expectEquals(t, len(groups), 0)
}

func TestUserGroupsWithTeamNameFieldConfig(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user/orgs": {
			data: []org{{Login: "org-1"}},
		},
		"/user/teams": {
			data: []team{
				{Name: "Team 1", Slug: "team-1", Org: org{Login: "org-1"}},
			},
		},
	})
	defer s.Close()

	c := githubConnector{apiURL: s.URL, teamNameField: "slug"}
	groups, err := c.userGroups(context.Background(), newClient())

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"org-1",
		"org-1:team-1",
	})
}

func TestUserGroupsWithTeamNameAndSlugFieldConfig(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user/orgs": {
			data: []org{{Login: "org-1"}},
		},
		"/user/teams": {
			data: []team{
				{Name: "Team 1", Slug: "team-1", Org: org{Login: "org-1"}},
			},
		},
	})
	defer s.Close()

	c := githubConnector{apiURL: s.URL, teamNameField: "both"}
	groups, err := c.userGroups(context.Background(), newClient())

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"org-1",
		"org-1:Team 1",
		"org-1:team-1",
	})
}

// tests case-insensitive org matching and the warn log on case mismatch
func TestTeamsForOrgCaseInsensitive(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user/teams": {
			data: []team{
				{Name: "team-1", Org: org{Login: "myorg"}},
				{Name: "team-2", Org: org{Login: "myorg"}},
				{Name: "team-3", Org: org{Login: "otherorg"}},
			},
		},
	})
	defer s.Close()

	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	c := githubConnector{apiURL: s.URL, logger: logger}

	for _, configOrg := range []string{"MyOrg", "MYORG", "myOrg"} {
		groups, err := c.teamsForOrg(context.Background(), newClient(), configOrg)
		expectNil(t, err)
		expectEquals(t, groups, []string{"team-1", "team-2"})
	}

	expectEquals(t, strings.Count(logBuf.String(), "level=WARN"), 3)
}

// tests that the users login is used as their username when they have no username set
func TestUsernameIncludedInFederatedIdentity(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678}},
		"/user/emails": {data: []userEmail{{
			Email:    "some@email.com",
			Verified: true,
			Primary:  true,
		}}},
		"/login/oauth/access_token": {data: map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		}},
		"/user/orgs": {
			data: []org{{Login: "org-1"}},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.Username, "some-login")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, 0, len(identity.Groups))

	c = githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient(), loadAllGroups: true}
	identity, err = c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.Username, "some-login")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, identity.Groups, []string{"org-1"})
}

func TestLoginUsedAsIDWhenConfigured(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {data: []userEmail{{
			Email:    "some@email.com",
			Verified: true,
			Primary:  true,
		}}},
		"/login/oauth/access_token": {data: map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		}},
		"/user/orgs": {
			data: []org{{Login: "org-1"}},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient(), useLoginAsID: true}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.UserID, "some-login")
	expectEquals(t, identity.Username, "Joe Bloggs")
}

func TestHandleCallbackStoresRefreshToken(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs", Email: "some@email.com"}},
		"/login/oauth/access_token": {data: map[string]interface{}{
			"access_token":  "access-token",
			"refresh_token": "refresh-token",
			"expires_in":    28800,
		}},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
	identity, err := c.HandleCallback(connector.Scopes{OfflineAccess: true}, nil, req)
	expectNil(t, err)

	var data connectorData
	if err := json.Unmarshal(identity.ConnectorData, &data); err != nil {
		t.Fatalf("failed to unmarshal connector data: %v", err)
	}
	expectEquals(t, data.AccessToken, "access-token")
	expectEquals(t, data.RefreshToken, "refresh-token")
	if data.Expiry.IsZero() || !data.Expiry.After(time.Now()) {
		t.Fatalf("expected future token expiry, got %v", data.Expiry)
	}
}

func TestRefreshUsesRefreshToken(t *testing.T) {
	var tokenRefreshCalled atomic.Bool
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/login/oauth/access_token":
			tokenRefreshCalled.Store(true)
			if err := r.ParseForm(); err != nil {
				t.Fatalf("failed to parse token refresh form: %v", err)
			}
			if got := r.Form.Get("grant_type"); got != "refresh_token" {
				t.Fatalf("expected refresh_token grant type, got %q", got)
			}
			if got := r.Form.Get("refresh_token"); got != "old-refresh-token" {
				t.Fatalf("expected old refresh token, got %q", got)
			}
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "new-access-token",
				"refresh_token": "new-refresh-token",
				"expires_in":    28800,
			})
		case "/user":
			if got := r.Header.Get("Authorization"); got != "Bearer new-access-token" {
				t.Fatalf("expected refreshed access token, got %q", got)
			}
			json.NewEncoder(w).Encode(user{Login: "new-login", ID: 12345678, Name: "New User", Email: "new@email.com"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	connData, err := json.Marshal(connectorData{
		AccessToken:  "old-access-token",
		RefreshToken: "old-refresh-token",
		Expiry:       time.Now().Add(-time.Hour),
	})
	expectNil(t, err)

	c := githubConnector{
		apiURL:       s.URL,
		hostName:     hostURL.Host,
		httpClient:   newClient(),
		clientID:     "client-id",
		clientSecret: "client-secret",
	}
	identity, err := c.Refresh(context.Background(), connector.Scopes{OfflineAccess: true}, connector.Identity{ConnectorData: connData})
	expectNil(t, err)

	if !tokenRefreshCalled.Load() {
		t.Fatal("expected refresh token request")
	}
	expectEquals(t, identity.Username, "New User")
	expectEquals(t, identity.PreferredUsername, "new-login")
	expectEquals(t, identity.Email, "new@email.com")

	var data connectorData
	if err := json.Unmarshal(identity.ConnectorData, &data); err != nil {
		t.Fatalf("failed to unmarshal connector data: %v", err)
	}
	expectEquals(t, data.AccessToken, "new-access-token")
	expectEquals(t, data.RefreshToken, "new-refresh-token")
	if data.Expiry.IsZero() || !data.Expiry.After(time.Now()) {
		t.Fatalf("expected future token expiry, got %v", data.Expiry)
	}
}

func TestRefreshWithAccessTokenOnlyConnectorData(t *testing.T) {
	var tokenEndpointCalled atomic.Bool
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/login/oauth/access_token":
			tokenEndpointCalled.Store(true)
			http.Error(w, "unexpected token refresh", http.StatusInternalServerError)
		case "/user":
			if got := r.Header.Get("Authorization"); got != "Bearer old-access-token" {
				t.Fatalf("expected old access token, got %q", got)
			}
			json.NewEncoder(w).Encode(user{Login: "some-login", ID: 12345678, Name: "Some User", Email: "some@email.com"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	connData, err := json.Marshal(connectorData{AccessToken: "old-access-token"})
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
	identity, err := c.Refresh(context.Background(), connector.Scopes{}, connector.Identity{ConnectorData: connData})
	expectNil(t, err)

	if tokenEndpointCalled.Load() {
		t.Fatal("did not expect token refresh request")
	}
	expectEquals(t, identity.Username, "Some User")
	expectEquals(t, identity.PreferredUsername, "some-login")
	expectEquals(t, identity.Email, "some@email.com")
	expectEquals(t, identity.ConnectorData, connData)
}

func TestPreferredEmailDomainConfigured(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {
			data: []userEmail{
				{
					Email:    "some@email.com",
					Verified: true,
					Primary:  true,
				},
				{
					Email:    "another@email.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "some@preferred-domain.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "another@preferred-domain.com",
					Verified: true,
					Primary:  false,
				},
			},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	client := newClient()
	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: client, preferredEmailDomain: "preferred-domain.com"}

	u, err := c.user(ctx, client)
	expectNil(t, err)
	expectEquals(t, u.Email, "some@preferred-domain.com")
}

func TestPreferredEmailDomainConfiguredWithGlob(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {
			data: []userEmail{
				{
					Email:    "some@email.com",
					Verified: true,
					Primary:  true,
				},
				{
					Email:    "another@email.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "some@another.preferred-domain.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "some@sub-domain.preferred-domain.co",
					Verified: true,
					Primary:  false,
				},
			},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	client := newClient()
	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: client, preferredEmailDomain: "*.preferred-domain.co"}

	u, err := c.user(ctx, client)
	expectNil(t, err)
	expectEquals(t, u.Email, "some@sub-domain.preferred-domain.co")
}

func TestPreferredEmailDomainConfigured_UserHasNoPreferredDomainEmail(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {
			data: []userEmail{
				{
					Email:    "some@email.com",
					Verified: true,
					Primary:  true,
				},
				{
					Email:    "another@email.com",
					Verified: true,
					Primary:  false,
				},
			},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	client := newClient()
	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: client, preferredEmailDomain: "preferred-domain.com"}

	u, err := c.user(ctx, client)
	expectNil(t, err)
	expectEquals(t, u.Email, "some@email.com")
}

func TestPreferredEmailDomainNotConfigured(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {
			data: []userEmail{
				{
					Email:    "some@email.com",
					Verified: true,
					Primary:  true,
				},
				{
					Email:    "another@email.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "some@preferred-domain.com",
					Verified: true,
					Primary:  false,
				},
			},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	client := newClient()
	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: client}

	u, err := c.user(ctx, client)
	expectNil(t, err)
	expectEquals(t, u.Email, "some@email.com")
}

func TestPreferredEmailDomainConfigured_Error_BothPrimaryAndPreferredDomainEmailNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(map[string]testResponse{
		"/user": {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {
			data: []userEmail{
				{
					Email:    "some@email.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "another@email.com",
					Verified: true,
					Primary:  false,
				},
				{
					Email:    "some@preferred-domain.com",
					Verified: true,
					Primary:  false,
				},
			},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	client := newClient()
	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: client, preferredEmailDomain: "foo.bar"}

	_, err = c.user(ctx, client)
	expectNotNil(t, err, "Email not found error")
	var noEmailErr *connector.NoVerifiedEmailError
	if !errors.As(err, &noEmailErr) {
		t.Fatalf("expected NoVerifiedEmailError, got %T: %v", err, err)
	}
	expectEquals(t, noEmailErr.UserID, "some-login")
}

func Test_isPreferredEmailDomain(t *testing.T) {
	client := newClient()
	tests := []struct {
		preferredEmailDomain string
		email                string
		expected             bool
	}{
		{
			preferredEmailDomain: "example.com",
			email:                "test@example.com",
			expected:             true,
		},
		{
			preferredEmailDomain: "example.com",
			email:                "test@another.com",
			expected:             false,
		},
		{
			preferredEmailDomain: "*.example.com",
			email:                "test@my.example.com",
			expected:             true,
		},
		{
			preferredEmailDomain: "*.example.com",
			email:                "test@my.another.com",
			expected:             false,
		},
		{
			preferredEmailDomain: "*.example.com",
			email:                "test@my.domain.example.com",
			expected:             false,
		},
		{
			preferredEmailDomain: "*.example.com",
			email:                "test@sub.domain.com",
			expected:             false,
		},
		{
			preferredEmailDomain: "*.*.example.com",
			email:                "test@sub.my.example.com",
			expected:             true,
		},
		{
			preferredEmailDomain: "*.*.example.com",
			email:                "test@a.my.google.com",
			expected:             false,
		},
	}
	for _, test := range tests {
		t.Run(test.preferredEmailDomain, func(t *testing.T) {
			c := githubConnector{apiURL: "apiURL", hostName: "github.com", httpClient: client, preferredEmailDomain: test.preferredEmailDomain}
			_, domainPart, _ := strings.Cut(test.email, "@")
			res := c.isPreferredEmailDomain(domainPart)

			expectEquals(t, res, test.expected)
		})
	}
}

func Test_Open_PreferredDomainConfig(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	tests := []struct {
		preferredEmailDomain string
		email                string
		expected             error
	}{
		{
			preferredEmailDomain: "example.com",
			expected:             nil,
		},
		{
			preferredEmailDomain: "*.example.com",
			expected:             nil,
		},
		{
			preferredEmailDomain: "*.*.example.com",
			expected:             nil,
		},
		{
			preferredEmailDomain: "example.*",
			expected:             errors.New("invalid PreferredEmailDomain: glob pattern cannot end with \"*\""),
		},
	}
	for _, test := range tests {
		t.Run(test.preferredEmailDomain, func(t *testing.T) {
			c := Config{
				PreferredEmailDomain: test.preferredEmailDomain,
			}
			_, err := c.Open("id", log)

			expectEquals(t, err, test.expected)
		})
	}
}

func Test_Open_RootCA(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer s.Close()

	rootCA := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(rootCA, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		hostName   string
		wantAPIURL string
	}{
		{name: "github.com", hostName: "", wantAPIURL: "https://api.github.com"},
		{name: "enterprise", hostName: "github.example.com", wantAPIURL: "https://github.example.com/api/v3"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := Config{HostName: test.hostName, RootCA: rootCA}
			conn, err := c.Open("id", log)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			g := conn.(*githubConnector)
			expectEquals(t, g.apiURL, test.wantAPIURL)
			expectNotNil(t, g.httpClient, "expected an HTTP client that trusts rootCA")

			resp, err := g.httpClient.Get(s.URL)
			expectNil(t, err)
			resp.Body.Close()
		})
	}
}

func TestGetSendsAPIVersionHeader(t *testing.T) {
	var gotHeader string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-GitHub-Api-Version")
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]org{})
	}))
	defer s.Close()

	var result []org
	_, err := get(context.Background(), newClient(), s.URL+"/user/orgs", &result)
	expectNil(t, err)
	expectEquals(t, gotHeader, githubAPIVersion)
}

func TestGroupsForOrgs_NotInRequiredOrg(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/required-org/members/test-user":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	c := githubConnector{
		apiURL: s.URL,
		orgs: []Org{
			{Name: "required-org"},
		},
		logger: slog.Default(),
	}

	groups, err := c.groupsForOrgs(context.Background(), newClient(), "test-user")
	if groups != nil {
		t.Fatalf("expected nil groups, got %v", groups)
	}
	expectNotNil(t, err, "expected error when user not in org")

	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Fatalf("expected UserNotInRequiredGroupsError, got %T: %v", err, err)
	}
	expectEquals(t, groupsErr.UserID, "test-user")
	expectEquals(t, groupsErr.Groups, []string{"required-org"})
}

func TestGroupsForOrgs_NotInRequiredTeams(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/orgs/required-org/members/test-user":
			w.WriteHeader(http.StatusNoContent)
		case "/user/teams":
			json.NewEncoder(w).Encode([]team{
				{Name: "other-team", Slug: "other-team", Org: org{Login: "required-org"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	c := githubConnector{
		apiURL: s.URL,
		orgs: []Org{
			{
				Name:  "required-org",
				Teams: []string{"devs", "admins"},
			},
		},
		logger: slog.Default(),
	}

	groups, err := c.groupsForOrgs(context.Background(), newClient(), "test-user")
	if groups != nil {
		t.Fatalf("expected nil groups, got %v", groups)
	}
	expectNotNil(t, err, "expected error when user not in required teams")

	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Fatalf("expected UserNotInRequiredGroupsError, got %T: %v", err, err)
	}
	expectEquals(t, groupsErr.UserID, "test-user")
	expectEquals(t, groupsErr.Groups, []string{"required-org:devs", "required-org:admins"})
}

func TestGroupsForOrgs_InRequiredTeam(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/orgs/required-org/members/test-user":
			w.WriteHeader(http.StatusNoContent)
		case "/user/teams":
			json.NewEncoder(w).Encode([]team{
				{Name: "devs", Slug: "devs", Org: org{Login: "required-org"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	c := githubConnector{
		apiURL: s.URL,
		orgs: []Org{
			{
				Name:  "required-org",
				Teams: []string{"devs"},
			},
		},
		logger: slog.Default(),
	}

	groups, err := c.groupsForOrgs(context.Background(), newClient(), "test-user")
	expectNil(t, err)
	expectEquals(t, groups, []string{"required-org:devs"})
}

// The user's teams are fetched once, however many orgs are configured, and org
// names from the config still match regardless of case.
func TestGroupsForOrgs_FetchesTeamsOnce(t *testing.T) {
	var teamCalls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/teams" {
			// Org membership check.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		teamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]team{
			{Name: "team-1", Org: org{Login: "org-1"}},
			{Name: "team-2", Org: org{Login: "org-2"}},
			{Name: "team-3", Org: org{Login: "org-2"}},
		})
	}))
	defer s.Close()

	c := githubConnector{
		apiURL: s.URL,
		logger: slog.New(slog.DiscardHandler),
		orgs:   []Org{{Name: "org-1"}, {Name: "Org-2", Teams: []string{"team-2"}}, {Name: "org-3"}},
	}
	groups, err := c.groupsForOrgs(context.Background(), newClient(), "some-login")

	expectNil(t, err)
	expectEquals(t, groups, []string{"org-1:team-1", "Org-2:team-2"})
	expectEquals(t, teamCalls.Load(), int32(1))
}

// sre is nested as company > platform > sre, db is a second child of platform.
func newNestedTeamsServer(t *testing.T, requests map[string]int) *httptest.Server {
	org1, other := org{Login: "org-1"}, org{Login: "other"}
	responses := map[string]any{
		"/user/orgs": []org{org1, other},
		"/user/teams": []team{
			{Name: "SRE", Slug: "sre", Org: org1, Parent: &team{Name: "Platform", Slug: "platform"}},
			{Name: "DB", Slug: "db", Org: org1, Parent: &team{Name: "Platform", Slug: "platform"}},
			{Name: "Child", Slug: "child", Org: other, Parent: &team{Name: "Hidden", Slug: "hidden"}},
		},
		"/orgs/org-1/members/user":   nil,
		"/orgs/org-1/teams/platform": team{Name: "Platform", Slug: "platform", Parent: &team{Name: "Company", Slug: "company"}},
		"/orgs/org-1/teams/company":  team{Name: "Company", Slug: "company"},
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests[r.URL.Path]++
		response, ok := responses[r.URL.Path]
		switch {
		case !ok:
			w.WriteHeader(http.StatusForbidden)
		case response == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			json.NewEncoder(w).Encode(response)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestInheritedTeams(t *testing.T) {
	tests := []struct {
		name          string
		inherited     bool
		teams         []string
		teamNameField string
		want          []string
		wantDenied    bool
	}{
		{
			name: "off by default",
			want: []string{"org-1:SRE", "org-1:DB"},
		},
		{
			name:      "every level, each team once",
			inherited: true,
			want:      []string{"org-1:SRE", "org-1:DB", "org-1:Platform", "org-1:Company"},
		},
		{
			name:          "slug",
			inherited:     true,
			teamNameField: "slug",
			want:          []string{"org-1:sre", "org-1:db", "org-1:platform", "org-1:company"},
		},
		{
			name:      "filter by the top team",
			inherited: true,
			teams:     []string{"Company"},
			want:      []string{"org-1:Company"},
		},
		{
			name:       "filter by the top team, off",
			teams:      []string{"Company"},
			wantDenied: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := map[string]int{}
			s := newNestedTeamsServer(t, requests)
			c := githubConnector{
				apiURL:         s.URL,
				orgs:           []Org{{Name: "org-1", Teams: tc.teams}},
				teamNameField:  tc.teamNameField,
				inheritedTeams: tc.inherited,
				logger:         slog.New(slog.DiscardHandler),
			}

			groups, err := c.groupsForOrgs(t.Context(), http.DefaultClient, "user")
			if tc.wantDenied {
				var denied *connector.UserNotInRequiredGroupsError
				require.ErrorAs(t, err, &denied)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, groups)

			// One request per parent, and none for an org that isn't configured.
			wantRequests := 0
			if tc.inherited {
				wantRequests = 1
			}
			require.Equal(t, wantRequests, requests["/orgs/org-1/teams/platform"])
			require.Equal(t, wantRequests, requests["/orgs/org-1/teams/company"])
			require.Zero(t, requests["/orgs/other/teams/hidden"])
		})
	}
}

func TestOpenInheritedTeams(t *testing.T) {
	c, err := (&Config{InheritedTeams: true}).Open("github", slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.True(t, c.(*githubConnector).inheritedTeams)
}

func TestInheritedTeamsParentError(t *testing.T) {
	// Without configured orgs all teams count, and the parent in "other" returns 403.
	s := newNestedTeamsServer(t, map[string]int{})
	c := githubConnector{apiURL: s.URL, inheritedTeams: true, logger: slog.New(slog.DiscardHandler)}
	_, err := c.userGroups(t.Context(), http.DefaultClient)
	require.ErrorContains(t, err, `parent team "hidden"`)
}

func newTestServer(responses map[string]testResponse) *httptest.Server {
	var s *httptest.Server
	s = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := responses[r.RequestURI]
		linkParts := make([]string, 0)
		if response.nextLink != "" {
			linkParts = append(linkParts, fmt.Sprintf("<%s%s>; rel=\"next\"", s.URL, response.nextLink))
		}
		if response.lastLink != "" {
			linkParts = append(linkParts, fmt.Sprintf("<%s%s>; rel=\"last\"", s.URL, response.lastLink))
		}
		if len(linkParts) > 0 {
			w.Header().Add("Link", strings.Join(linkParts, ", "))
		}
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response.data)
	}))
	return s
}

func newClient() *http.Client {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	return &http.Client{Transport: tr}
}

func expectNil(t *testing.T, a interface{}) {
	if a != nil {
		t.Errorf("Expected %+v to equal nil", a)
	}
}

func expectNotNil(t *testing.T, a interface{}, msg string) {
	if a == nil {
		t.Errorf("Expected %+v to not to be nil", msg)
	}
}

func expectEquals(t *testing.T, a interface{}, b interface{}) {
	if !reflect.DeepEqual(a, b) {
		t.Errorf("Expected %+v to equal %+v", a, b)
	}
}

// TestRefreshUpstreamRejection verifies that a refresh GitHub refuses keeps
// the upstream's OAuth2 error, so the server can tell a rejected refresh
// token apart from other failures.
func TestRefreshUpstreamRejection(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := githubConnector{
		apiURL:       s.URL,
		hostName:     hostURL.Host,
		httpClient:   newClient(),
		clientID:     "client-id",
		clientSecret: "client-secret",
	}
	connData, err := json.Marshal(connectorData{
		AccessToken:  "access-token",
		RefreshToken: "refresh-token",
		Expiry:       time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{ConnectorData: connData})

	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) || retrieveErr.ErrorCode != "invalid_grant" {
		t.Fatalf("expected the upstream invalid_grant in the error chain, got %v", err)
	}
}

// TestRefreshWithoutRefreshToken verifies that a refresh is refused with
// connector.ErrNoRefreshToken when the stored access token has expired and GitHub
// issued no refresh token.
func TestRefreshWithoutRefreshToken(t *testing.T) {
	c := githubConnector{}
	connData, err := json.Marshal(connectorData{
		AccessToken: "access-token",
		Expiry:      time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{ConnectorData: connData})
	if !errors.Is(err, connector.ErrNoRefreshToken) {
		t.Fatalf("expected connector.ErrNoRefreshToken, got %v", err)
	}
}

func TestOpenWithoutRootCASetsHTTPTimeout(t *testing.T) {
	c, err := (&Config{}).Open("github", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	gc := c.(*githubConnector)
	if gc.httpClient == nil {
		t.Fatal("expected an HTTP client without a root CA")
	}
	if got := gc.httpClient.Timeout; got != 30*time.Second {
		t.Fatalf("github HTTP client timeout = %v, want %v", got, 30*time.Second)
	}
}

func TestOpenWithRootCASetsHTTPTimeout(t *testing.T) {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	defer ts.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := (&Config{HostName: "github.example.com", RootCA: caFile}).Open("github", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.(*githubConnector).httpClient.Timeout; got != 30*time.Second {
		t.Fatalf("github HTTP client timeout = %v, want %v", got, 30*time.Second)
	}
}

// The provider's error response on the callback redirect maps to the typed
// error the server renders with a matching status.
func TestHandleCallbackErrorParam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		query  string
		target any
	}{
		{"access denied", "error=access_denied&error_description=the+user+denied+access", new(*connector.AccessDeniedError)},
		{"provider server error", "error=server_error", new(*connector.UpstreamUnavailableError)},
		{"provider temporarily unavailable", "error=temporarily_unavailable", new(*connector.UpstreamUnavailableError)},
		{"other error code", "error=invalid_request", new(*connector.OAuth2Error)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest("GET", "/?"+tc.query, nil)
			expectNil(t, err)

			c := githubConnector{}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			expectNotNil(t, err, "expected HandleCallback to fail")

			if !errors.As(err, tc.target) {
				t.Fatalf("expected error matching %T, got %T: %v", tc.target, err, err)
			}
		})
	}
}

// A failed code exchange keeps its upstream error classified: a rejected
// authorization code is an InvalidGrantError, a provider outage is an
// UpstreamUnavailableError, and anything else stays a server fault.
func TestHandleCallbackExchangeErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       interface{}
		target     any // nil means the error must stay unclassified
	}{
		{"bad verification code", http.StatusBadRequest, map[string]string{"error": "bad_verification_code"}, new(*connector.InvalidGrantError)},
		{"invalid grant", http.StatusBadRequest, map[string]string{"error": "invalid_grant"}, new(*connector.InvalidGrantError)},
		{"provider server error", http.StatusBadRequest, map[string]string{"error": "server_error"}, new(*connector.UpstreamUnavailableError)},
		{"provider 5xx", http.StatusBadGateway, nil, new(*connector.UpstreamUnavailableError)},
		{"unclassified provider rejection", http.StatusUnauthorized, map[string]string{"error": "invalid_client"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				json.NewEncoder(w).Encode(tc.body)
			}))
			defer s.Close()

			hostURL, err := url.Parse(s.URL)
			expectNil(t, err)

			req, err := http.NewRequest("GET", hostURL.String()+"/?code=some-code", nil)
			expectNil(t, err)

			c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			expectNotNil(t, err, "expected HandleCallback to fail")

			if tc.target == nil {
				var grantErr *connector.InvalidGrantError
				var unavailableErr *connector.UpstreamUnavailableError
				if errors.As(err, &grantErr) || errors.As(err, &unavailableErr) {
					t.Fatalf("expected unclassified error, got %T: %v", err, err)
				}
				return
			}
			if !errors.As(err, tc.target) {
				t.Fatalf("expected error matching %T, got %T: %v", tc.target, err, err)
			}
		})
	}
}

// A token endpoint Dex cannot reach is an upstream outage, not an internal
// fault.
func TestHandleCallbackExchangeUnreachable(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)
	s.Close()

	req, err := http.NewRequest("GET", hostURL.String()+"/?code=some-code", nil)
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
	_, err = c.HandleCallback(connector.Scopes{}, nil, req)
	expectNotNil(t, err, "expected HandleCallback to fail")

	var unavailableErr *connector.UpstreamUnavailableError
	if !errors.As(err, &unavailableErr) {
		t.Fatalf("expected UpstreamUnavailableError, got %T: %v", err, err)
	}
}

// An account without a verified email GitHub accepts authenticates but does
// not meet the connector's requirement: NoVerifiedEmailError renders 403.
func TestHandleCallbackNoVerifiedEmail(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/user":        {data: user{Login: "some-login", ID: 12345678, Name: "Joe Bloggs"}},
		"/user/emails": {data: []userEmail{{Email: "some@email.com", Verified: true, Primary: false}}},
		"/login/oauth/access_token": {data: map[string]interface{}{
			"access_token": "access-token",
			"expires_in":   28800,
		}},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String()+"/?code=some-code", nil)
	expectNil(t, err)

	c := githubConnector{apiURL: s.URL, hostName: hostURL.Host, httpClient: newClient()}
	_, err = c.HandleCallback(connector.Scopes{}, nil, req)

	var noEmailErr *connector.NoVerifiedEmailError
	if !errors.As(err, &noEmailErr) {
		t.Fatalf("expected NoVerifiedEmailError, got %T: %v", err, err)
	}
	expectEquals(t, noEmailErr.UserID, "some-login")
}
