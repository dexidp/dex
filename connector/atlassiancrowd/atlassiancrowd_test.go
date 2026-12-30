// Package atlassiancrowd provides authentication strategies using Atlassian Crowd.
package atlassiancrowd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector"
)

func TestUserGroups(t *testing.T) {
	s := newTestServer(map[string]TestServerResponse{
		"/rest/usermanagement/1/user/group/nested?username=testuser": {
			Body: crowdGroups{Groups: []struct{ Name string }{{Name: "group1"}, {Name: "group2"}}},
			Code: 200,
		},
	})
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	groups, err := c.getGroups(context.Background(), newClient(), true, "testuser")

	expectNil(t, err)
	expectEquals(t, groups, []string{"group1", "group2"})
}

func TestUserGroupsWithFiltering(t *testing.T) {
	s := newTestServer(map[string]TestServerResponse{
		"/rest/usermanagement/1/user/group/nested?username=testuser": {
			Body: crowdGroups{Groups: []struct{ Name string }{{Name: "group1"}, {Name: "group2"}}},
			Code: 200,
		},
	})
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	c.Groups = []string{"group1"}
	groups, err := c.getGroups(context.Background(), newClient(), true, "testuser")

	expectNil(t, err)
	expectEquals(t, groups, []string{"group1"})
}

func TestUserLoginFlow(t *testing.T) {
	s := newTestServer(map[string]TestServerResponse{
		"/rest/usermanagement/1/session?validate-password=false": {
			Body: crowdAuthentication{},
			Code: 201,
		},
		"/rest/usermanagement/1/user?username=testuser": {
			Body: crowdUser{Active: true, Name: "testuser", Email: "testuser@example.com"},
			Code: 200,
		},
		"/rest/usermanagement/1/user?username=testuser2": {
			Body: `<html>The server understood the request but refuses to authorize it.</html>`,
			Code: 403,
		},
	})
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	user, err := c.user(context.Background(), newClient(), "testuser")
	expectNil(t, err)
	expectEquals(t, user.Name, "testuser")
	expectEquals(t, user.Email, "testuser@example.com")

	err = c.authenticateUser(context.Background(), newClient(), "testuser")
	expectNil(t, err)

	_, err = c.user(context.Background(), newClient(), "testuser2")
	expectEquals(t, err, fmt.Errorf("dex is forbidden from making requests to the Atlassian Crowd application by URL %q", s.URL))
}

// A user deleted or deactivated in Crowd ends the refresh with ErrUserRevoked,
// which the refresh grant answers with invalid_grant.
func TestRefreshUserRevoked(t *testing.T) {
	// Refresh uses the connector's own client, which doesn't trust the TLS test server.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/rest/usermanagement/1/user?username=deleted":
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"reason": "USER_NOT_FOUND"})
		case "/rest/usermanagement/1/user?username=wrongpath":
			w.WriteHeader(http.StatusNotFound)
		case "/rest/usermanagement/1/user?username=inactive":
			json.NewEncoder(w).Encode(crowdUser{Active: false, Name: "inactive"})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	for _, username := range []string{"deleted", "inactive"} {
		t.Run(username, func(t *testing.T) {
			data, err := json.Marshal(refreshData{Username: username})
			require.NoError(t, err)
			_, err = c.Refresh(context.Background(), connector.Scopes{}, connector.Identity{ConnectorData: data})
			require.ErrorIs(t, err, connector.ErrUserRevoked)
		})
	}

	// A 404 without Crowd's reason, e.g. from a wrong base URL, is a server error.
	data, err := json.Marshal(refreshData{Username: "wrongpath"})
	require.NoError(t, err)
	_, err = c.Refresh(context.Background(), connector.Scopes{}, connector.Identity{ConnectorData: data})
	require.Error(t, err)
	require.NotErrorIs(t, err, connector.ErrUserRevoked)
}

func TestUserPassword(t *testing.T) {
	s := newTestServer(map[string]TestServerResponse{
		"/rest/usermanagement/1/session": {
			Body: crowdAuthenticationError{Reason: "INVALID_USER_AUTHENTICATION", Message: "test"},
			Code: 401,
		},
		"/rest/usermanagement/1/session?validate-password=false": {
			Body: crowdAuthentication{},
			Code: 201,
		},
	})
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	invalidPassword, err := c.authenticateWithPassword(context.Background(), newClient(), "testuser", "testpassword")

	expectNil(t, err)
	expectEquals(t, invalidPassword, true)

	err = c.authenticateUser(context.Background(), newClient(), "testuser")
	expectNil(t, err)
}

func TestIdentityFromCrowdUser(t *testing.T) {
	user := crowdUser{
		Key:    "12345",
		Name:   "testuser",
		Active: true,
		Email:  "testuser@example.com",
	}

	c := newTestCrowdConnector("/")

	// Sanity checks
	expectEquals(t, user.Name, "testuser")
	expectEquals(t, user.Email, "testuser@example.com")

	// Test unconfigured behavior
	i := c.identityFromCrowdUser(user)
	expectEquals(t, i.UserID, "12345")
	expectEquals(t, i.Username, "testuser")
	expectEquals(t, i.Email, "testuser@example.com")
	expectEquals(t, i.EmailVerified, true)

	// Test for various PreferredUsernameField settings
	// unset
	expectEquals(t, i.PreferredUsername, "")

	c.Config.PreferredUsernameField = "key"
	i = c.identityFromCrowdUser(user)
	expectEquals(t, i.PreferredUsername, "12345")

	c.Config.PreferredUsernameField = "name"
	i = c.identityFromCrowdUser(user)
	expectEquals(t, i.PreferredUsername, "testuser")

	c.Config.PreferredUsernameField = "email"
	i = c.identityFromCrowdUser(user)
	expectEquals(t, i.PreferredUsername, "testuser@example.com")

	c.Config.PreferredUsernameField = "invalidstring"
	i = c.identityFromCrowdUser(user)
	expectEquals(t, i.PreferredUsername, "")
}

func TestUsernameField(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/usermanagement/1/session":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(crowdAuthentication{})
		case "/rest/usermanagement/1/user":
			displayName := "Jane Doe"
			if r.URL.Query().Get("username") == "nodisplay" {
				displayName = ""
			}
			json.NewEncoder(w).Encode(map[string]any{
				"key": "12345", "name": r.URL.Query().Get("username"), "display-name": displayName, "active": true,
			})
		case "/rest/usermanagement/1/user/group/nested":
			// Groups are looked up by login, whatever the "name" claim holds.
			if r.URL.Query().Get("username") == "Jane Doe" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(crowdGroups{Groups: []struct{ Name string }{{Name: "group1"}}})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer s.Close()

	tests := []struct {
		name, field, login, want string
	}{
		{name: "unset", field: "", login: "jane", want: "jane"},
		{name: "login", field: "name", login: "jane", want: "jane"},
		{name: "display name", field: "display-name", login: "jane", want: "Jane Doe"},
		{name: "empty display name", field: "display-name", login: "nodisplay", want: "nodisplay"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCrowdConnector(s.URL)
			c.UsernameField = tc.field
			scopes := connector.Scopes{Groups: true, OfflineAccess: true}

			ident, ok, err := c.Login(t.Context(), scopes, tc.login, "password")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, tc.want, ident.Username)
			require.Equal(t, []string{"group1"}, ident.Groups)

			ident, err = c.Refresh(t.Context(), scopes, ident)
			require.NoError(t, err)
			require.Equal(t, tc.want, ident.Username)
			require.Equal(t, []string{"group1"}, ident.Groups)
		})
	}

	_, err := (&Config{BaseURL: s.URL, UsernameField: "email"}).Open("crowd", slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "usernameField")
}

type TestServerResponse struct {
	Body interface{}
	Code int
}

func newTestCrowdConnector(baseURL string) crowdConnector {
	connector := crowdConnector{}
	connector.BaseURL = baseURL
	connector.logger = slog.New(slog.DiscardHandler)
	return connector
}

func newTestServer(responses map[string]TestServerResponse) *httptest.Server {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := responses[r.RequestURI]
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(response.Code)
		json.NewEncoder(w).Encode(response.Body)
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

func expectEquals(t *testing.T, a interface{}, b interface{}) {
	if !reflect.DeepEqual(a, b) {
		t.Errorf("Expected %+v to equal %+v", a, b)
	}
}

func TestUsernameIsQueryEscaped(t *testing.T) {
	const username = "jane+doe&x@example.com"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("username"); got != username {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/rest/usermanagement/1/user":
			json.NewEncoder(w).Encode(crowdUser{Active: true, Name: username, Email: username})
		case "/rest/usermanagement/1/user/group/nested":
			json.NewEncoder(w).Encode(crowdGroups{Groups: []struct{ Name string }{{Name: "group1"}}})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer s.Close()

	c := newTestCrowdConnector(s.URL)
	user, err := c.user(context.Background(), http.DefaultClient, username)
	require.NoError(t, err)
	require.Equal(t, username, user.Name)

	groups, err := c.groups(context.Background(), http.DefaultClient, username)
	require.NoError(t, err)
	require.Equal(t, []string{"group1"}, groups)
}
