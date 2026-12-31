package microsoft

import (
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
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/connector"
)

type testResponse struct {
	data interface{}
}

const (
	tenant   = "9b1c3439-a67e-4e92-bb0d-0571d44ca965"
	clientID = "a115ebf3-6020-4384-8eb1-c0c42e667b6f"
)

var dummyToken = testResponse{data: map[string]interface{}{
	"access_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
	"expires_in":   "30",
}}

func TestLoginURL(t *testing.T) {
	testURL := "https://test.com"
	testState := "some-state"

	conn := microsoftConnector{
		apiURL:      testURL,
		graphURL:    testURL,
		redirectURI: testURL,
		clientID:    clientID,
		tenant:      tenant,
	}

	loginURL, _, _ := conn.LoginURL(connector.Scopes{}, conn.redirectURI, testState)

	parsedLoginURL, _ := url.Parse(loginURL)
	queryParams := parsedLoginURL.Query()

	expectEquals(t, parsedLoginURL.Path, "/"+tenant+"/oauth2/v2.0/authorize")
	expectEquals(t, queryParams.Get("client_id"), clientID)
	expectEquals(t, queryParams.Get("redirect_uri"), testURL)
	expectEquals(t, queryParams.Get("response_type"), "code")
	expectEquals(t, queryParams.Get("scope"), "user.read")
	expectEquals(t, queryParams.Get("state"), testState)
	expectEquals(t, queryParams.Get("prompt"), "")
	expectEquals(t, queryParams.Get("domain_hint"), "")
}

func TestLoginURLWithOptions(t *testing.T) {
	testURL := "https://test.com"
	promptType := "consent"
	domainHint := "domain.hint"

	conn := microsoftConnector{
		apiURL:      testURL,
		graphURL:    testURL,
		redirectURI: testURL,
		clientID:    clientID,
		tenant:      tenant,

		promptType: promptType,
		domainHint: domainHint,
	}

	loginURL, _, _ := conn.LoginURL(connector.Scopes{}, conn.redirectURI, "some-state")

	parsedLoginURL, _ := url.Parse(loginURL)
	queryParams := parsedLoginURL.Query()

	expectEquals(t, queryParams.Get("prompt"), promptType)
	expectEquals(t, queryParams.Get("domain_hint"), domainHint)
}

func TestUserIdentityFromGraphAPI(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {
			data: user{ID: "S56767889", Name: "Jane Doe", Email: "jane.doe@example.com"},
		},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	req, _ := http.NewRequest("GET", s.URL, nil)

	c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant}
	identity, err := c.HandleCallback(connector.Scopes{Groups: false}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Username, "Jane Doe")
	expectEquals(t, identity.UserID, "S56767889")
	expectEquals(t, identity.PreferredUsername, "")
	expectEquals(t, identity.Email, "jane.doe@example.com")
	expectEquals(t, identity.EmailVerified, true)
	expectEquals(t, len(identity.Groups), 0)
}

func TestPreferredUsernameField(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {
			data: user{ID: "S56767889", Name: "Jane Doe", Email: "jane.doe@example.com", MailNickname: "janedoe", OnPremisesSamAccountName: "DOMAIN\\janedoe"},
		},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	tests := []struct {
		field    string
		expected string
	}{
		{"", ""},
		{"name", "Jane Doe"},
		{"email", "jane.doe@example.com"},
		{"mailNickname", "janedoe"},
		{"onPremisesSamAccountName", "DOMAIN\\janedoe"},
		{"invalidstring", ""},
	}

	for _, tt := range tests {
		req, _ := http.NewRequest("GET", s.URL, nil)
		c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant, preferredUsernameField: tt.field, logger: slog.Default()}
		identity, err := c.HandleCallback(connector.Scopes{Groups: false}, nil, req)
		expectNil(t, err)
		expectEquals(t, identity.PreferredUsername, tt.expected)
	}
}

func TestUserGroupsFromGraphAPI(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {data: user{}},
		"/v1.0/me/getMemberGroups": {data: map[string]interface{}{
			"value": []string{"a", "b"},
		}},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	req, _ := http.NewRequest("GET", s.URL, nil)

	c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Groups, []string{"a", "b"})
}

func TestUserGroupsFromGraphAPIWithFilter(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {data: user{}},
		"/v1.0/me/getMemberGroups": {data: map[string]interface{}{
			"value": []string{"alloweda", "allowedb", "filteredc", "filteredd"},
		}},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	req, _ := http.NewRequest("GET", s.URL, nil)

	c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant, groupsFilter: regexp.MustCompile("^allowed")}
	identity, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Groups, []string{"alloweda", "allowedb"})
}

func TestUserNotInRequiredGroupFromGraphAPI(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {
			data: user{ID: "user-id-123", Name: "Jane Doe", Email: "jane.doe@example.com"},
		},
		// The user is a member of groups "c" and "d", but the connector only
		// allows group "a" — so the user should be denied.
		"/v1.0/me/getMemberGroups": {data: map[string]interface{}{
			"value": []string{"c", "d"},
		}},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	req, _ := http.NewRequest("GET", s.URL, nil)

	c := microsoftConnector{
		apiURL:   s.URL,
		graphURL: s.URL,
		tenant:   tenant,
		groups:   []string{"a"},
	}
	_, err := c.HandleCallback(connector.Scopes{Groups: true}, nil, req)
	if err == nil {
		t.Fatal("expected error when user is not in any required group, got nil")
	}

	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Errorf("expected *connector.UserNotInRequiredGroupsError, got %T: %v", err, err)
	}
}

// newGetByIdsBatchServer starts a test server simulating the Graph API's
// /directoryObjects/getByIds endpoint, which rejects requests with more than
// 1000 IDs — the same error Graph returns in production.
func newGetByIdsBatchServer(batchCalls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/directoryObjects/getByIds" {
			http.NotFound(w, r)
			return
		}
		batchCalls.Add(1)

		var body struct {
			IDs   []string `json:"ids"`
			Types []string `json:"types"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if len(body.IDs) > 1000 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"code":"Request_BadRequest","message":"Number of included identifiers cannot exceed '1000'."}}`)
			return
		}

		out := make([]group, len(body.IDs))
		for i, id := range body.IDs {
			out[i] = group{Name: "name-for-" + id}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"value": out})
	}))
}

// TestGetGroupNamesBatchLimit verifies that, when BatchGroupLookups is
// enabled, getGroupNames splits large ID lists into batches of ≤1000,
// matching the Graph API limit.
func TestGetGroupNamesBatchLimit(t *testing.T) {
	const totalGroups = 1500

	ids := make([]string, totalGroups)
	for i := range ids {
		ids[i] = fmt.Sprintf("group-id-%d", i)
	}

	var batchCalls atomic.Int32
	s := newGetByIdsBatchServer(&batchCalls)
	defer s.Close()

	c := microsoftConnector{graphURL: s.URL, logger: slog.Default(), batchGroupLookups: true}
	names, err := c.getGroupNames(t.Context(), s.Client(), ids)
	if err != nil {
		t.Fatalf("getGroupNames returned error: %v", err)
	}
	expected := make([]string, totalGroups)
	for i, id := range ids {
		expected[i] = "name-for-" + id
	}
	if !reflect.DeepEqual(names, expected) {
		t.Errorf("got %d names %v, want %d names matching input IDs", len(names), names, totalGroups)
	}
	// ceil(1500 / 1000) = 2 batches
	if batchCalls.Load() != 2 {
		t.Errorf("expected 2 batch calls, got %d", batchCalls.Load())
	}
}

// TestGetGroupNamesSingleRequestByDefault verifies that, without
// BatchGroupLookups enabled, getGroupNames sends all IDs in a single request
// — preserving pre-existing behavior — and that a user in more than 1000
// groups gets the same Graph API error as before this feature existed.
func TestGetGroupNamesSingleRequestByDefault(t *testing.T) {
	const totalGroups = 1500

	ids := make([]string, totalGroups)
	for i := range ids {
		ids[i] = fmt.Sprintf("group-id-%d", i)
	}

	var batchCalls atomic.Int32
	s := newGetByIdsBatchServer(&batchCalls)
	defer s.Close()

	c := microsoftConnector{graphURL: s.URL, logger: slog.Default()}
	_, err := c.getGroupNames(t.Context(), s.Client(), ids)
	if err == nil {
		t.Fatal("expected error for >1000 groups when BatchGroupLookups is disabled, got nil")
	}
	if batchCalls.Load() != 1 {
		t.Errorf("expected exactly 1 request, got %d", batchCalls.Load())
	}
}

func TestClientAssertionTokenExchange(t *testing.T) {
	assertion := "dummy-jwt-assertion"
	file, err := os.CreateTemp("", "assertion.jwt")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(file.Name())
	file.WriteString(assertion + "\n")
	file.Close()

	tokenCalled := false
	var receivedAssertion, receivedClientID, receivedSecret, receivedAuthorization string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/testtenant/oauth2/v2.0/token" {
			receivedAuthorization = r.Header.Get("Authorization")
			bodyBytes, _ := io.ReadAll(r.Body)
			r.Body.Close()
			form, _ := url.ParseQuery(string(bodyBytes))
			receivedAssertion = form.Get("client_assertion")
			receivedClientID = form.Get("client_id")
			receivedSecret = form.Get("client_secret")
			tokenCalled = true
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"access_token": "token", "expires_in": 3600}`))
		}
	}))
	defer ts.Close()

	conn := microsoftConnector{
		apiURL:          ts.URL,
		graphURL:        ts.URL,
		redirectURI:     "https://test.com",
		clientID:        clientID,
		clientSecret:    "should-not-be-used",
		tenant:          "testtenant",
		clientAssertion: file.Name(),
	}

	req, _ := http.NewRequest("GET", ts.URL, nil)
	conn.HandleCallback(connector.Scopes{}, nil, req)

	if !tokenCalled {
		t.Errorf("Token endpoint was not called")
	}
	if receivedAssertion != assertion {
		t.Errorf("Expected client_assertion to be %q, got %q", assertion, receivedAssertion)
	}
	if receivedClientID != clientID {
		t.Errorf("Expected client_id to be %q, got %q", clientID, receivedClientID)
	}
	if receivedSecret != "" {
		t.Errorf("Expected client_secret to be empty, got %q", receivedSecret)
	}
	if receivedAuthorization != "" {
		t.Errorf("Expected Authorization header to be empty, got %q", receivedAuthorization)
	}
}

func newTestServer(responses map[string]testResponse) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, found := responses[r.RequestURI]
		if !found {
			fmt.Fprintf(os.Stderr, "Mock response for %q not found\n", r.RequestURI)
			http.NotFound(w, r)
			return
		}
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response.data)
	}))
	return s
}

func expectNil(t *testing.T, a interface{}) {
	if a != nil {
		t.Errorf("Expected %+v to equal nil", a)
	}
}

func expectEquals(t *testing.T, a interface{}, b interface{}) {
	if !reflect.DeepEqual(a, b) {
		t.Errorf("Expected %+v to equal %+v", a, b)
	}
}

// TestRefreshUpstreamRejection verifies that a refresh Microsoft refuses keeps
// the upstream's OAuth2 error, so the server can tell a rejected refresh
// token apart from other failures.
func TestRefreshUpstreamRejection(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer s.Close()

	c := microsoftConnector{
		apiURL:       s.URL,
		graphURL:     s.URL,
		tenant:       "testtenant",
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
// connector.ErrNoRefreshToken when the stored access token has expired and Microsoft
// issued no refresh token.
func TestRefreshWithoutRefreshToken(t *testing.T) {
	c := microsoftConnector{}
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

func TestHandleCallbackWithEmailToLowercase(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {
			data: user{ID: "S56767889", Name: "Jane Doe", Email: "Jane.Doe@example.com"},
		},
		"/" + tenant + "/oauth2/v2.0/token": dummyToken,
	})
	defer s.Close()

	req, _ := http.NewRequest("GET", s.URL, nil)

	c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant, emailToLowercase: true}
	identity, err := c.HandleCallback(connector.Scopes{Groups: false}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Username, "Jane Doe")
	expectEquals(t, identity.UserID, "S56767889")
	expectEquals(t, identity.PreferredUsername, "")
	expectEquals(t, identity.Email, "jane.doe@example.com")
	expectEquals(t, identity.EmailVerified, true)
	expectEquals(t, len(identity.Groups), 0)
}

func TestRefreshWithEmailToLowercase(t *testing.T) {
	s := newTestServer(map[string]testResponse{
		"/v1.0/me?$select=id,displayName,userPrincipalName,mailNickname,onPremisesSamAccountName": {
			data: user{ID: "S56767889", Name: "Jane Doe", Email: "Jane.Doe@example.com"},
		},
		"/" + tenant + "/oauth2/v2.0/token": {data: map[string]interface{}{
			"access_token":  "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
			"refresh_token": "oRzxVjCnohYRHEYEhZshkmakKmoyVoTjfUGC",
			"expires_in":    "30",
		}},
	})
	defer s.Close()

	req, err := http.NewRequest("GET", s.URL, nil)
	expectNil(t, err)

	c := microsoftConnector{apiURL: s.URL, graphURL: s.URL, tenant: tenant, emailToLowercase: true}

	expectNil(t, err)

	identity, err := c.HandleCallback(connector.Scopes{Groups: false, OfflineAccess: true}, nil, req)
	expectNil(t, err)
	expectEquals(t, identity.Username, "Jane Doe")
	expectEquals(t, identity.UserID, "S56767889")
	expectEquals(t, identity.PreferredUsername, "")
	expectEquals(t, identity.Email, "jane.doe@example.com")
	expectEquals(t, identity.EmailVerified, true)
	expectEquals(t, len(identity.Groups), 0)

	identity, err = c.Refresh(t.Context(), connector.Scopes{Groups: false, OfflineAccess: true}, identity)
	expectNil(t, err)
	expectEquals(t, identity.Username, "Jane Doe")
	expectEquals(t, identity.UserID, "S56767889")
	expectEquals(t, identity.PreferredUsername, "")
	expectEquals(t, identity.Email, "jane.doe@example.com")
	expectEquals(t, identity.EmailVerified, true)
	expectEquals(t, len(identity.Groups), 0)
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

			c := microsoftConnector{}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			if err == nil {
				t.Fatal("expected HandleCallback to fail")
			}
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

			c := microsoftConnector{apiURL: s.URL, tenant: "test-tenant"}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			if err == nil {
				t.Fatal("expected HandleCallback to fail")
			}
			if !errors.As(err, tc.target) {
				t.Fatalf("expected error matching %T, got %T: %v", tc.target, err, err)
			}
		})
	}
}
