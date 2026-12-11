package google

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	admin "google.golang.org/api/admin/directory/v1"
	cloudidentity "google.golang.org/api/cloudidentity/v1"
	"google.golang.org/api/option"

	"github.com/dexidp/dex/connector"
)

var (
	//			groups_0
	//		┌───────┤
	//  groups_2 groups_1
	//		│		├────────┐
	//		└──	 user_1	  user_2
	adminTestGroups = map[string][]*admin.Group{
		"user_1@dexidp.com":   {{Email: "groups_2@dexidp.com"}, {Email: "groups_1@dexidp.com"}},
		"user_2@dexidp.com":   {{Email: "groups_1@dexidp.com"}},
		"o'connor@dexidp.com": {{Email: "groups_1@dexidp.com"}},
		"groups_1@dexidp.com": {{Email: "groups_0@dexidp.com"}},
		"groups_2@dexidp.com": {{Email: "groups_0@dexidp.com"}},
		"groups_0@dexidp.com": {},
	}
	adminCallCounter = make(map[string]int)

	cloudIdentityTestGroups  = adminGroupsToMemberships(adminTestGroups)
	cloudIdentityCallCounter = make(map[string]int)
)

func adminGroupsToMemberships(testGroups map[string][]*admin.Group) map[string][]*cloudidentity.MembershipRelation {
	mapped := make(map[string][]*cloudidentity.MembershipRelation)
	for key, groups := range testGroups {
		mapped[key] = make([]*cloudidentity.MembershipRelation, 0, len(groups))
		for _, g := range groups {
			mapped[key] = append(mapped[key], &cloudidentity.MembershipRelation{
				GroupKey: &cloudidentity.EntityKey{Id: g.Email},
			})
		}
	}
	return mapped
}

func testSetup() *httptest.Server {
	mux := http.NewServeMux()

	// https://developers.google.com/workspace/admin/directory/reference/rest
	mux.HandleFunc("/admin/directory/v1/groups/", func(w http.ResponseWriter, r *http.Request) {
		resp := admin.Groups{}

		userKey := r.URL.Query().Get("userKey")
		adminCallCounter[userKey]++
		if groups, ok := adminTestGroups[userKey]; ok {
			resp.Groups = groups
		}

		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})
	// https://cloud.google.com/identity/docs/reference/rest
	mux.HandleFunc("/v1/groups/-/memberships:searchDirectGroups", func(w http.ResponseWriter, r *http.Request) {
		userKey, ok := testCloudIdentityMemberKey(r.URL.Query().Get("query"))
		if !ok {
			http.Error(w, "invalid member query", http.StatusBadRequest)
			return
		}
		cloudIdentityCallCounter[userKey]++
		resp := cloudidentity.SearchDirectGroupsResponse{Memberships: cloudIdentityTestGroups[userKey]}

		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	return httptest.NewServer(mux)
}

func testCloudIdentityMemberKey(query string) (string, bool) {
	literal, ok := strings.CutPrefix(query, "member_key_id==")
	member, err := strconv.Unquote(literal)
	return member, ok && err == nil
}

func newConnector(config *Config) (*googleConnector, error) {
	log := slog.New(slog.DiscardHandler)
	conn, err := config.Open("id", log)
	if err != nil {
		return nil, err
	}

	googleConn, ok := conn.(*googleConnector)
	if !ok {
		return nil, fmt.Errorf("failed to convert to googleConnector")
	}
	return googleConn, nil
}

func tempServiceAccountKey() (string, error) {
	fd, err := os.CreateTemp("", "google_service_account_key")
	if err != nil {
		return "", err
	}
	defer fd.Close()
	err = json.NewEncoder(fd).Encode(map[string]string{
		"type":                 "service_account",
		"project_id":           "sample-project",
		"private_key_id":       "sample-key-id",
		"private_key":          "-----BEGIN PRIVATE KEY-----\nsample-key\n-----END PRIVATE KEY-----\n",
		"client_id":            "sample-client-id",
		"client_x509_cert_url": "localhost",
	})
	return fd.Name(), err
}

func TestOpen(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	type testCase struct {
		config      *Config
		expectedErr string

		// string to set in GOOGLE_APPLICATION_CREDENTIALS. As local development environments can
		// already contain ADC, test cases will be built upon this setting this env variable
		adc string
	}

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	for name, reference := range map[string]testCase{
		"missing_admin_email": {
			config: &Config{
				ClientID:               "testClient",
				ClientSecret:           "testSecret",
				RedirectURI:            ts.URL + "/callback",
				Scopes:                 []string{"openid", "groups"},
				ServiceAccountFilePath: serviceAccountFilePath,
			},
			expectedErr: "requires the domainToAdminEmail",
		},
		"service_account_key_not_found": {
			config: &Config{
				ClientID:               "testClient",
				ClientSecret:           "testSecret",
				RedirectURI:            ts.URL + "/callback",
				Scopes:                 []string{"openid", "groups"},
				DomainToAdminEmail:     map[string]string{"*": "foo@bar.com"},
				ServiceAccountFilePath: "not_found.json",
			},
			expectedErr: "error reading credentials",
		},
		"service_account_key_valid": {
			config: &Config{
				ClientID:               "testClient",
				ClientSecret:           "testSecret",
				RedirectURI:            ts.URL + "/callback",
				Scopes:                 []string{"openid", "groups"},
				DomainToAdminEmail:     map[string]string{"bar.com": "foo@bar.com"},
				ServiceAccountFilePath: serviceAccountFilePath,
			},
			expectedErr: "",
		},
		"adc": {
			config: &Config{
				ClientID:           "testClient",
				ClientSecret:       "testSecret",
				RedirectURI:        ts.URL + "/callback",
				Scopes:             []string{"openid", "groups"},
				DomainToAdminEmail: map[string]string{"*": "foo@bar.com"},
			},
			adc:         serviceAccountFilePath,
			expectedErr: "",
		},
		"adc_priority": {
			config: &Config{
				ClientID:               "testClient",
				ClientSecret:           "testSecret",
				RedirectURI:            ts.URL + "/callback",
				Scopes:                 []string{"openid", "groups"},
				DomainToAdminEmail:     map[string]string{"*": "foo@bar.com"},
				ServiceAccountFilePath: serviceAccountFilePath,
			},
			adc:         "/dev/null",
			expectedErr: "",
		},
	} {
		reference := reference
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", reference.adc)
			conn, err := newConnector(reference.config)

			if reference.expectedErr == "" {
				assert.Nil(err)
				assert.NotNil(conn)
			} else {
				assert.ErrorContains(err, reference.expectedErr)
			}
		})
	}
}

func TestGetGroups(t *testing.T) {
	ts := testSetup()
	t.Cleanup(ts.Close)

	adminService, err := admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	require.NoError(t, err)

	const user = "user_2@dexidp.com"
	membership := []string{"groups_1@dexidp.com"}
	for _, tc := range []struct {
		name            string
		requestGroups   bool
		requiredGroups  []string
		adminConfigured bool
		cloudConfigured bool
		wantGroups      []string
		wantAdminCalls  int
		wantCloudCalls  int
	}{
		{
			name:          "groups claim without a backend",
			requestGroups: true,
		},
		{
			name:            "skip unused Admin SDK lookup",
			adminConfigured: true,
		},
		{
			name:            "skip unused Cloud Identity lookup",
			cloudConfigured: true,
		},
		{
			name:            "groups claim from Cloud Identity",
			requestGroups:   true,
			cloudConfigured: true,
			wantGroups:      membership,
			wantCloudCalls:  1,
		},
		{
			name:            "Admin SDK takes precedence over Cloud Identity",
			requestGroups:   true,
			adminConfigured: true,
			cloudConfigured: true,
			wantGroups:      membership,
			wantAdminCalls:  1,
		},
		{
			name:            "required groups from Admin SDK without a groups claim",
			requiredGroups:  membership,
			adminConfigured: true,
			wantGroups:      membership,
			wantAdminCalls:  1,
		},
		{
			name:            "required groups from Cloud Identity without a groups claim",
			requiredGroups:  membership,
			cloudConfigured: true,
			wantGroups:      membership,
			wantCloudCalls:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adminCallCounter = make(map[string]int)
			cloudIdentityCallCounter = make(map[string]int)
			conn := &googleConnector{
				logger:       slog.New(slog.DiscardHandler),
				oauth2Config: &oauth2.Config{},
				groups:       tc.requiredGroups,
				adminSrv:     make(map[string]*admin.Service),
			}
			if tc.adminConfigured {
				conn.adminSrv["dexidp.com"] = adminService
			}
			if tc.cloudConfigured {
				conn.oauth2Config.Scopes = []string{cloudidentity.CloudIdentityGroupsReadonlyScope}
			}

			ctx := cloudIdentityTestContext(t, ts)
			token := &oauth2.Token{AccessToken: "test-access-token"}
			groups, err := conn.getGroups(ctx, connector.Scopes{Groups: tc.requestGroups}, token, user, false)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.wantGroups, groups)
			assert.Equal(t, tc.wantAdminCalls, adminCallCounter[user])
			assert.Equal(t, tc.wantCloudCalls, cloudIdentityCallCounter[user])
		})
	}
}

func TestGetGroupsUsingUser(t *testing.T) {
	ts := testSetup()
	t.Cleanup(ts.Close)

	conn := &googleConnector{oauth2Config: &oauth2.Config{}}
	token := &oauth2.Token{AccessToken: "test-access-token"}
	type testCase struct {
		userKey                        string
		fetchTransitiveGroupMembership bool
		expectedGroups                 []string
	}

	for name, testCase := range map[string]testCase{
		"user1_non_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: false,
			expectedGroups:                 []string{"groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user1_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: true,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user2_non_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: false,
			expectedGroups:                 []string{"groups_1@dexidp.com"},
		},
		"user2_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: true,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com"},
		},
		"user_not_found": {
			userKey: "user_3@dexidp.com",
		},
		"user_with_apostrophe": {
			userKey:        "o'connor@dexidp.com",
			expectedGroups: []string{"groups_1@dexidp.com"},
		},
	} {
		cloudIdentityCallCounter = map[string]int{}
		t.Run(name, func(t *testing.T) {
			ctx := cloudIdentityTestContext(t, ts)
			groups, err := conn.getGroupsUsingUser(ctx, token, testCase.userKey, testCase.fetchTransitiveGroupMembership)
			require.NoError(t, err)
			assert.ElementsMatch(t, testCase.expectedGroups, groups)
			t.Logf("[%s] Amount of API calls per userKey: %+v\n", t.Name(), cloudIdentityCallCounter)
		})
	}
}

func TestGetGroupsUsingAdmin(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccountFilePath)
	conn, err := newConnector(&Config{
		ClientID:           "testClient",
		ClientSecret:       "testSecret",
		RedirectURI:        ts.URL + "/callback",
		Scopes:             []string{"openid", "groups"},
		DomainToAdminEmail: map[string]string{"*": "admin@dexidp.com"},
	})
	assert.Nil(t, err)

	conn.adminSrv[wildcardDomainToAdminEmail], err = admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	assert.Nil(t, err)
	type testCase struct {
		userKey                        string
		fetchTransitiveGroupMembership bool
		expectedGroups                 []string
	}

	for name, testCase := range map[string]testCase{
		"user1_non_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: false,
			expectedGroups:                 []string{"groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user1_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: true,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user2_non_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: false,
			expectedGroups:                 []string{"groups_1@dexidp.com"},
		},
		"user2_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: true,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com"},
		},
	} {
		testCase := testCase
		adminCallCounter = map[string]int{}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			groups, err := conn.getGroupsUsingAdmin(t.Context(), testCase.userKey, testCase.fetchTransitiveGroupMembership)
			assert.Nil(err)
			assert.ElementsMatch(testCase.expectedGroups, groups)
			t.Logf("[%s] Amount of API calls per userKey: %+v\n", t.Name(), adminCallCounter)
		})
	}
}

func TestGetGroupsUsingAdminAcrossDomains(t *testing.T) {
	const (
		user   = "user@example.com"
		child  = "child@example.org"
		parent = "parent@example.org"
	)
	newAdminService := func(memberships map[string][]*admin.Group) *admin.Service {
		t.Helper()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			groups, ok := memberships[r.URL.Query().Get("userKey")]
			if !ok {
				http.Error(w, "member is outside the domain", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(admin.Groups{Groups: groups})
		}))
		t.Cleanup(ts.Close)
		svc, err := admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
		require.NoError(t, err)
		return svc
	}
	conn := &googleConnector{
		adminSrv: map[string]*admin.Service{
			"example.com": newAdminService(map[string][]*admin.Group{user: {{Email: child}}}),
			"example.org": newAdminService(map[string][]*admin.Group{
				child:  {{Email: parent}},
				parent: nil,
			}),
		},
	}

	groups, err := conn.getGroupsUsingAdmin(t.Context(), user, true)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{child, parent}, groups)
}

func TestDomainToAdminEmailConfig(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccountFilePath)
	conn, err := newConnector(&Config{
		ClientID:           "testClient",
		ClientSecret:       "testSecret",
		RedirectURI:        ts.URL + "/callback",
		Scopes:             []string{"openid", "groups"},
		DomainToAdminEmail: map[string]string{"dexidp.com": "admin@dexidp.com"},
	})
	assert.Nil(t, err)

	conn.adminSrv["dexidp.com"], err = admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	assert.Nil(t, err)
	type testCase struct {
		userKey     string
		expectedErr string
	}

	for name, testCase := range map[string]testCase{
		"correct_user_request": {
			userKey:     "user_1@dexidp.com",
			expectedErr: "",
		},
		"wrong_user_request": {
			userKey:     "user_1@foo.bar",
			expectedErr: "unable to find super admin email",
		},
		"wrong_connector_response": {
			userKey:     "user_1_foo.bar",
			expectedErr: "unable to find super admin email",
		},
	} {
		testCase := testCase
		adminCallCounter = map[string]int{}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			_, err := conn.getGroupsUsingAdmin(t.Context(), testCase.userKey, true)
			if testCase.expectedErr != "" {
				assert.ErrorContains(err, testCase.expectedErr)
			} else {
				assert.Nil(err)
			}
			t.Logf("[%s] Amount of API calls per userKey: %+v\n", t.Name(), adminCallCounter)
		})
	}
}

var gceMetadataFlags = map[string]bool{
	"failOnEmailRequest": false,
}

func mockGCEMetadataServer() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/computeMetadata/v1/instance/service-accounts/default/email", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		if gceMetadataFlags["failOnEmailRequest"] {
			w.WriteHeader(http.StatusBadRequest)
		}
		json.NewEncoder(w).Encode("my-service-account@example-project.iam.gserviceaccount.com")
	})
	mux.HandleFunc("/computeMetadata/v1/instance/service-accounts/default/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			AccessToken  string `json:"access_token"`
			ExpiresInSec int    `json:"expires_in"`
			TokenType    string `json:"token_type"`
		}{
			AccessToken:  "my-example.token",
			ExpiresInSec: 3600,
			TokenType:    "Bearer",
		})
	})

	return httptest.NewServer(mux)
}

func TestGCEWorkloadIdentity(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	metadataServer := mockGCEMetadataServer()
	defer metadataServer.Close()
	metadataServerHost := strings.Replace(metadataServer.URL, "http://", "", 1)

	credentialsDir := t.TempDir()
	t.Setenv("GCE_METADATA_HOST", metadataServerHost)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("HOME", credentialsDir)
	t.Setenv("APPDATA", credentialsDir)

	gceMetadataFlags["failOnEmailRequest"] = true
	_, err := newConnector(&Config{
		ClientID:           "testClient",
		ClientSecret:       "testSecret",
		RedirectURI:        ts.URL + "/callback",
		Scopes:             []string{"openid", "groups"},
		DomainToAdminEmail: map[string]string{"dexidp.com": "admin@dexidp.com"},
	})
	assert.Error(t, err)

	gceMetadataFlags["failOnEmailRequest"] = false
	conn, err := newConnector(&Config{
		ClientID:           "testClient",
		ClientSecret:       "testSecret",
		RedirectURI:        ts.URL + "/callback",
		Scopes:             []string{"openid", "groups"},
		DomainToAdminEmail: map[string]string{"dexidp.com": "admin@dexidp.com"},
	})
	assert.Nil(t, err)

	conn.adminSrv["dexidp.com"], err = admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	assert.Nil(t, err)
	type testCase struct {
		userKey     string
		expectedErr string
	}

	for name, testCase := range map[string]testCase{
		"correct_user_request": {
			userKey:     "user_1@dexidp.com",
			expectedErr: "",
		},
		"wrong_user_request": {
			userKey:     "user_1@foo.bar",
			expectedErr: "unable to find super admin email",
		},
		"wrong_connector_response": {
			userKey:     "user_1_foo.bar",
			expectedErr: "unable to find super admin email",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			_, err := conn.getGroupsUsingAdmin(t.Context(), testCase.userKey, true)
			if testCase.expectedErr != "" {
				assert.ErrorContains(err, testCase.expectedErr)
			} else {
				assert.Nil(err)
			}
		})
	}
}

func TestPromptTypeConfig(t *testing.T) {
	promptTypeLogin := "login"
	cases := []struct {
		name                    string
		promptType              *string
		expectedPromptTypeValue string
	}{
		{
			name:                    "prompt type is nil",
			promptType:              nil,
			expectedPromptTypeValue: "consent",
		},
		{
			name:                    "prompt type is empty",
			promptType:              new(string),
			expectedPromptTypeValue: "",
		},
		{
			name:                    "prompt type is set",
			promptType:              &promptTypeLogin,
			expectedPromptTypeValue: "login",
		},
	}

	ts := testSetup()
	defer ts.Close()

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccountFilePath)

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			conn, err := newConnector(&Config{
				ClientID:           "testClient",
				ClientSecret:       "testSecret",
				RedirectURI:        ts.URL + "/callback",
				Scopes:             []string{"openid", "groups", "offline_access"},
				DomainToAdminEmail: map[string]string{"dexidp.com": "admin@dexidp.com"},
				PromptType:         test.promptType,
			})

			assert.Nil(t, err)
			assert.Equal(t, test.expectedPromptTypeValue, conn.promptType)

			loginURL, _, err := conn.LoginURL(connector.Scopes{OfflineAccess: true}, ts.URL+"/callback", "state")
			assert.Nil(t, err)

			urlp, err := url.Parse(loginURL)
			assert.Nil(t, err)

			assert.Equal(t, test.expectedPromptTypeValue, urlp.Query().Get("prompt"))
		})
	}
}

// TestRefreshUpstreamRejection verifies that a refresh Google refuses, as it
// does for a suspended or deleted user, keeps Google's OAuth2 error, so the
// server can tell a rejected refresh token apart from other failures.
func TestRefreshUpstreamRejection(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "Bad Request",
		})
	}))
	defer ts.Close()

	conn := &googleConnector{
		oauth2Config: &oauth2.Config{
			ClientID:     "testClient",
			ClientSecret: "testSecret",
			Endpoint:     oauth2.Endpoint{TokenURL: ts.URL + "/token"},
		},
		logger: slog.New(slog.DiscardHandler),
	}

	_, err := conn.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{
		ConnectorData: []byte("refresh-token"),
	})

	var retrieveErr *oauth2.RetrieveError
	require.ErrorAs(t, err, &retrieveErr)
	require.Equal(t, "invalid_grant", retrieveErr.ErrorCode)
}
