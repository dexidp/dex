package gitlab

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/connector"
)

func readValidRootCAData(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/rootCA.pem")
	if err != nil {
		t.Fatalf("failed to read rootCA.pem testdata: %v", err)
	}
	return b
}

func newLocalHTTPSTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	ts := httptest.NewUnstartedServer(handler)
	cert, err := tls.LoadX509KeyPair("testdata/server.crt", "testdata/server.key")
	if err != nil {
		t.Fatalf("failed to load TLS test cert/key: %v", err)
	}
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	return ts
}

func TestOpenWithRootCADataCreatesHTTPClient(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := &Config{
		RootCAData: readValidRootCAData(t),
	}

	conn, err := cfg.Open("test", logger)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	gc, ok := conn.(*gitlabConnector)
	if !ok {
		t.Fatalf("expected *gitlabConnector, got %T", conn)
	}
	if gc.httpClient == nil {
		t.Fatalf("expected httpClient to be non-nil")
	}
	if gc.httpClient.Timeout != 30*time.Second {
		t.Fatalf("expected httpClient timeout %v, got %v", 30*time.Second, gc.httpClient.Timeout)
	}
	tr, ok := gc.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected transport to be *http.Transport, got %T", gc.httpClient.Transport)
	}
	// ProxyFromEnvironment is expected to be enabled (non-nil proxy func).
	if tr.Proxy == nil {
		t.Fatalf("expected transport.Proxy to be set (ProxyFromEnvironment)")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatalf("expected transport TLS root CAs to be configured")
	}
}

func TestOpenWithInvalidRootCADataReturnsError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := &Config{
		RootCAData: []byte("not a pem"),
	}

	_, err := cfg.Open("test", logger)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid rootCAData") {
		t.Fatalf("expected error to contain %q, got %q", "invalid rootCAData", err.Error())
	}
}

func TestHandleCallbackCustomRootCADataEnablesTLSRequests(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ts := newLocalHTTPSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			// oauth2.Exchange expects an access token in response.
			fmt.Fprint(w, `{"access_token":"abc","token_type":"bearer","expires_in":30}`)
		case "/api/v4/user":
			json.NewEncoder(w).Encode(gitlabUser{Email: "some@email.com", ID: 12345678})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := &Config{
		BaseURL:      ts.URL,
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RedirectURI:  "https://example.invalid/callback",
		RootCAData:   readValidRootCAData(t),
	}

	conn, err := cfg.Open("test", logger)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	hostURL, err := url.Parse(ts.URL)
	expectNil(t, err)
	req, err := http.NewRequest("GET", hostURL.String()+"?code=testcode", nil)
	expectNil(t, err)

	identity, err := conn.(connector.CallbackConnector).HandleCallback(connector.Scopes{Groups: false}, nil, req)
	if err != nil {
		t.Fatalf("HandleCallback() error: %v", err)
	}
	if identity.Email != "some@email.com" || identity.UserID != "12345678" {
		t.Fatalf("unexpected identity: %#v", identity)
	}
}

func TestHandleCallbackWithoutRootCADataFailsTLS(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ts := newLocalHTTPSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"abc","token_type":"bearer","expires_in":30}`)
		case "/api/v4/user":
			json.NewEncoder(w).Encode(gitlabUser{Email: "some@email.com", ID: 12345678})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := &Config{
		BaseURL:      ts.URL,
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RedirectURI:  "https://example.invalid/callback",
		// RootCAData intentionally omitted: should fail TLS verification against our custom server cert.
	}

	conn, err := cfg.Open("test", logger)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	hostURL, err := url.Parse(ts.URL)
	expectNil(t, err)
	req, err := http.NewRequest("GET", hostURL.String()+"?code=testcode", nil)
	expectNil(t, err)

	_, err = conn.(connector.CallbackConnector).HandleCallback(connector.Scopes{Groups: false}, nil, req)
	if err == nil {
		t.Fatalf("expected TLS error, got nil")
	}
}

func TestOAuth2ConfigScopesForInheritedGroups(t *testing.T) {
	c := gitlabConnector{inheritedGroups: true}

	cfg := c.oauth2Config(connector.Scopes{})
	expectEquals(t, cfg.Scopes, []string{scopeUser})

	cfg = c.oauth2Config(connector.Scopes{Groups: true})
	expectEquals(t, cfg.Scopes, []string{scopeUser, scopeOpenID, scopeReadAPI})

	c.groups = []string{"team-1"}
	cfg = c.oauth2Config(connector.Scopes{})
	expectEquals(t, cfg.Scopes, []string{scopeUser, scopeOpenID, scopeReadAPI})

	c.getGroupsPermission = true
	cfg = c.oauth2Config(connector.Scopes{Groups: true})
	expectEquals(t, cfg.Scopes, []string{scopeUser, scopeOpenID, scopeReadAPI})
}

func TestUserGroups(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1", "team-2"},
		},
	})
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"team-1",
		"team-2",
	})
}

func TestUserGroupsWithInheritedGroups(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-legacy"},
		},
		"/api/v4/groups?all_available=false&page=1&per_page=100": []gitlabGroup{
			{FullPath: "team-1"},
			{FullPath: "team-2/sub"},
		},
	})
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL, inheritedGroups: true}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"team-1",
		"team-2/sub",
	})
}

func TestUserGroupsWithInheritedGroupsPagination(t *testing.T) {
	pageOneGroups := make([]gitlabGroup, 0, inheritedGroupsPerPage)
	expectedGroups := make([]string, 0, inheritedGroupsPerPage+1)
	for i := 0; i < inheritedGroupsPerPage; i++ {
		group := fmt.Sprintf("team-%03d", i)
		pageOneGroups = append(pageOneGroups, gitlabGroup{FullPath: group})
		expectedGroups = append(expectedGroups, group)
	}
	expectedGroups = append(expectedGroups, "team-100")

	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{},
		},
		"/api/v4/groups?all_available=false&page=1&per_page=100": pageOneGroups,
		"/api/v4/groups?all_available=false&page=2&per_page=100": []gitlabGroup{
			{FullPath: "team-100"},
		},
	})
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL, inheritedGroups: true}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, groups, expectedGroups)
}

func TestUserGroupsWithFiltering(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1", "team-2"},
		},
	})
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL, groups: []string{"team-1"}}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"team-1",
	})
}

func TestUserGroupsWithInheritedGroupsFiltering(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-legacy"},
		},
		"/api/v4/groups?all_available=false&page=1&per_page=100": []gitlabGroup{
			{FullPath: "team-1"},
			{FullPath: "team-2/sub"},
		},
	})
	defer s.Close()

	c := gitlabConnector{
		baseURL:         s.URL,
		groups:          []string{"team-2/sub"},
		inheritedGroups: true,
	}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, groups, []string{
		"team-2/sub",
	})
}

func TestUserGroupsWithoutOrgs(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/oauth/userinfo": userInfo{
			Groups: []string{},
		},
	})
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL}
	groups, err := c.resolveIdentityGroups(context.Background(), newClient(), true, "joebloggs", 12345678)

	expectNil(t, err)
	expectEquals(t, len(groups), 0)
}

// tests that the email is used as their username when they have no username set
func TestUsernameIncludedInFederatedIdentity(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678},
		"/oauth/token": map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient()}
	identity, err := c.HandleCallback(connector.Scopes{Groups: false}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.Username, "some@email.com")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, 0, len(identity.Groups))

	c = gitlabConnector{baseURL: s.URL, httpClient: newClient()}
	identity, err = c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.Username, "some@email.com")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, identity.Groups, []string{"team-1"})
}

func TestLoginUsedAsIDWhenConfigured(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs", Username: "joebloggs"},
		"/oauth/token": map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient(), useLoginAsID: true}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.UserID, "joebloggs")
	expectEquals(t, identity.Username, "Joe Bloggs")
}

func TestLoginWithTeamWhitelisted(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs"},
		"/oauth/token": map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient(), groups: []string{"team-1"}}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNil(t, err)
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, identity.Username, "Joe Bloggs")
}

func TestLoginWithTeamNonWhitelisted(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs", Username: "joebloggs"},
		"/oauth/token": map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient(), groups: []string{"team-2"}}
	_, err = c.HandleCallback(connector.Scopes{Groups: true}, nil, req)

	expectNotNil(t, err, "HandleCallback error")
	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Fatalf("expected *connector.UserNotInRequiredGroupsError, got %T: %v", err, err)
	}
	expectEquals(t, groupsErr.UserID, "joebloggs")
	expectEquals(t, groupsErr.Groups, []string{"team-2"})
	expectEquals(t, err.Error(), "gitlab: get groups: user \"joebloggs\" is not in any of the required groups [team-2]")
}

func TestRefresh(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678},
		"/oauth/token": map[string]interface{}{
			"access_token":  "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"refresh_token": "oRzxVjCnohYRHEYEhZshkmakKmoyVoTjfUGC",
			"expires_in":    "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient()}

	expectedConnectorData, err := json.Marshal(connectorData{
		RefreshToken: "oRzxVjCnohYRHEYEhZshkmakKmoyVoTjfUGC",
		AccessToken:  "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
	})
	expectNil(t, err)

	identity, err := c.HandleCallback(connector.Scopes{OfflineAccess: true}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Username, "some@email.com")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, identity.ConnectorData, expectedConnectorData)

	identity, err = c.Refresh(context.Background(), connector.Scopes{OfflineAccess: true}, identity)
	expectNil(t, err)
	expectEquals(t, identity.Username, "some@email.com")
	expectEquals(t, identity.UserID, "12345678")
	expectEquals(t, identity.ConnectorData, expectedConnectorData)
}

func TestRefreshWithEmptyConnectorData(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678},
		"/oauth/token": map[string]interface{}{
			"access_token":  "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"refresh_token": "oRzxVjCnohYRHEYEhZshkmakKmoyVoTjfUGC",
			"expires_in":    "30",
		},
		"/oauth/userinfo": userInfo{
			Groups: []string{"team-1"},
		},
	})
	defer s.Close()

	emptyConnectorData, err := json.Marshal(connectorData{
		RefreshToken: "",
		AccessToken:  "",
	})
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient()}
	emptyIdentity := connector.Identity{ConnectorData: emptyConnectorData}

	identity, err := c.Refresh(context.Background(), connector.Scopes{OfflineAccess: true}, emptyIdentity)
	expectNotNil(t, err, "Refresh error")
	expectEquals(t, emptyIdentity, identity)
}

func TestGroupsWithPermission(t *testing.T) {
	s := newTestServer(map[string]interface{}{
		"/api/v4/user": gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs", Username: "joebloggs"},
		"/oauth/token": map[string]interface{}{
			"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"expires_in":   "30",
		},
		"/oauth/userinfo": userInfo{
			Groups:               []string{"ops", "dev", "ops-test", "ops/project", "dev/project1", "dev/project2"},
			OwnerPermission:      []string{"ops"},
			DeveloperPermission:  []string{"dev"},
			MaintainerPermission: []string{"dev/project1"},
		},
	})
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient(), getGroupsPermission: true}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	expectNil(t, err)

	expectEquals(t, identity.Groups, []string{
		"ops",
		"dev",
		"ops-test",
		"ops/project",
		"dev/project1",
		"dev/project2",
		"ops:owner",
		"dev:developer",
		"ops/project:owner",
		"dev/project1:maintainer",
		"dev/project2:developer",
	})
}

func TestGroupsWithPermissionAndInheritedGroups(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")

		switch r.RequestURI {
		case "/api/v4/user":
			json.NewEncoder(w).Encode(gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs", Username: "joebloggs"})
		case "/oauth/token":
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
				"expires_in":   "30",
			})
		case "/oauth/userinfo":
			json.NewEncoder(w).Encode(userInfo{
				Groups:          []string{"ignored-direct-group"},
				OwnerPermission: []string{"ops"},
			})
		case "/api/v4/groups?all_available=false&page=1&per_page=100":
			json.NewEncoder(w).Encode([]gitlabGroup{
				{ID: 1, FullPath: "ops"},
				{ID: 2, FullPath: "ops/project"},
				{ID: 3, FullPath: "analytics"},
			})
		case "/api/v4/groups/3/members/all/12345678":
			json.NewEncoder(w).Encode(gitlabGroupMember{AccessLevel: accessLevelReporter})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{
		baseURL:             s.URL,
		httpClient:          newClient(),
		getGroupsPermission: true,
		inheritedGroups:     true,
	}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	expectNil(t, err)

	expectEquals(t, identity.Groups, []string{
		"ops",
		"ops/project",
		"analytics",
		"ops:owner",
		"ops/project:owner",
		"analytics:reporter",
	})
}

func TestGroupsWithPermissionAndInheritedGroupsSkipsForbiddenPermissionLookup(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")

		switch r.RequestURI {
		case "/api/v4/user":
			json.NewEncoder(w).Encode(gitlabUser{Email: "some@email.com", ID: 12345678, Name: "Joe Bloggs", Username: "joebloggs"})
		case "/oauth/token":
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
				"expires_in":   "30",
			})
		case "/oauth/userinfo":
			json.NewEncoder(w).Encode(userInfo{
				Groups:          []string{"ignored-direct-group"},
				OwnerPermission: []string{"ops"},
			})
		case "/api/v4/groups?all_available=false&page=1&per_page=100":
			json.NewEncoder(w).Encode([]gitlabGroup{
				{ID: 1, FullPath: "ops"},
				{ID: 2, FullPath: "private/analytics"},
			})
		case "/api/v4/groups/2/members/all/12345678":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"403 Forbidden"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	hostURL, err := url.Parse(s.URL)
	expectNil(t, err)

	req, err := http.NewRequest("GET", hostURL.String(), nil)
	expectNil(t, err)

	c := gitlabConnector{
		baseURL:             s.URL,
		httpClient:          newClient(),
		getGroupsPermission: true,
		inheritedGroups:     true,
	}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	expectNil(t, err)

	expectEquals(t, identity.Groups, []string{
		"ops",
		"private/analytics",
		"ops:owner",
	})
}

func newTestServer(responses map[string]interface{}) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := responses[r.RequestURI]
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	}))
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

func TestTokenIdentity(t *testing.T) {
	// Note: These tests verify that the connector returns groups based on its configuration.
	// The actual inclusion of groups in the final Dex token depends on the 'groups' scope
	// in the token exchange request, which is handled by the Dex server, not the connector.
	tests := []struct {
		name                string
		userInfo            userInfo
		groups              []string
		getGroupsPermission bool
		useLoginAsID        bool
		expectUserID        string
		expectGroups        []string
	}{
		{
			name:         "without groups config",
			expectUserID: "12345678",
			expectGroups: nil,
		},
		{
			name: "with groups filter",
			userInfo: userInfo{
				Groups: []string{"team-1", "team-2"},
			},
			groups:       []string{"team-1"},
			expectUserID: "12345678",
			expectGroups: []string{"team-1"},
		},
		{
			name: "with groups permission",
			userInfo: userInfo{
				Groups:               []string{"ops", "dev"},
				OwnerPermission:      []string{"ops"},
				DeveloperPermission:  []string{"dev"},
				MaintainerPermission: []string{},
			},
			getGroupsPermission: true,
			expectUserID:        "12345678",
			expectGroups:        []string{"ops", "dev", "ops:owner", "dev:developer"},
		},
		{
			name:         "with useLoginAsID",
			useLoginAsID: true,
			expectUserID: "joebloggs",
			expectGroups: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			responses := map[string]interface{}{
				"/api/v4/user": gitlabUser{
					Email:    "some@email.com",
					ID:       12345678,
					Name:     "Joe Bloggs",
					Username: "joebloggs",
				},
				"/oauth/userinfo": tc.userInfo,
			}

			s := newTestServer(responses)
			defer s.Close()

			c := gitlabConnector{
				baseURL:             s.URL,
				httpClient:          newClient(),
				groups:              tc.groups,
				getGroupsPermission: tc.getGroupsPermission,
				useLoginAsID:        tc.useLoginAsID,
			}

			accessToken := "test-access-token"
			ctx := context.Background()
			identity, err := c.TokenIdentity(ctx, "urn:ietf:params:oauth:token-type:access_token", accessToken)

			expectNil(t, err)
			expectEquals(t, identity.UserID, tc.expectUserID)
			expectEquals(t, identity.Username, "Joe Bloggs")
			expectEquals(t, identity.PreferredUsername, "joebloggs")
			expectEquals(t, identity.Email, "some@email.com")
			expectEquals(t, identity.EmailVerified, true)
			expectEquals(t, identity.Groups, tc.expectGroups)
		})
	}
}

// TestRefreshUpstreamRejection verifies that a refresh GitLab refuses keeps
// the upstream's OAuth2 error, so the server can tell a rejected refresh
// token apart from other failures.
func TestRefreshUpstreamRejection(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer s.Close()

	c := gitlabConnector{baseURL: s.URL, httpClient: newClient()}
	connData, err := json.Marshal(connectorData{RefreshToken: "refresh-token"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{ConnectorData: connData})

	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) || retrieveErr.ErrorCode != "invalid_grant" {
		t.Fatalf("expected the upstream invalid_grant in the error chain, got %v", err)
	}
}

func TestOpenWithoutRootCADataSetsHTTPTimeout(t *testing.T) {
	conn, err := (&Config{}).Open("test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	gc := conn.(*gitlabConnector)
	if gc.httpClient == nil {
		t.Fatal("expected an HTTP client without root CA data")
	}
	if gc.httpClient.Timeout != 30*time.Second {
		t.Fatalf("expected httpClient timeout %v, got %v", 30*time.Second, gc.httpClient.Timeout)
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

			c := gitlabConnector{}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			expectNotNil(t, err, "expected HandleCallback to fail")
			if !errors.As(err, tc.target) {
				t.Fatalf("expected error matching %T, got %T: %v", tc.target, err, err)
			}
		})
	}
}

// A failed code exchange keeps its upstream error classified: a rejected
// authorization code is an InvalidGrantError and a provider outage is an
// UpstreamUnavailableError.
func TestHandleCallbackExchangeErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       interface{}
		target     any
	}{
		{"invalid grant", http.StatusBadRequest, map[string]string{"error": "invalid_grant"}, new(*connector.InvalidGrantError)},
		{"provider 5xx", http.StatusBadGateway, nil, new(*connector.UpstreamUnavailableError)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				json.NewEncoder(w).Encode(tc.body)
			}))
			defer s.Close()

			req, err := http.NewRequest("GET", "/?code=some-code", nil)
			expectNil(t, err)

			c := gitlabConnector{baseURL: s.URL}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			expectNotNil(t, err, "expected HandleCallback to fail")
			if !errors.As(err, tc.target) {
				t.Fatalf("expected error matching %T, got %T: %v", tc.target, err, err)
			}
		})
	}
}
