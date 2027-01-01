package google

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	admin "google.golang.org/api/admin/directory/v1"
	"google.golang.org/api/option"

	"github.com/dexidp/dex/connector"
)

var (
	//			groups_0
	//		┌───────┤
	//  groups_2 groups_1
	//		│		├────────┐
	//		└──	 user_1	  user_2
	testGroups = map[string][]*admin.Group{
		"user_1@dexidp.com":   {{Email: "groups_2@dexidp.com"}, {Email: "groups_1@dexidp.com"}},
		"user_2@dexidp.com":   {{Email: "groups_1@dexidp.com"}},
		"groups_1@dexidp.com": {{Email: "groups_0@dexidp.com"}},
		"groups_2@dexidp.com": {{Email: "groups_0@dexidp.com"}},
		"groups_0@dexidp.com": {},
	}
	// callCounterMu guards callCounter and domainParams, groups are looked up concurrently
	callCounterMu sync.Mutex
	callCounter   = make(map[string]int)
	// domain query parameter of the last groups.list call per userKey
	domainParams = make(map[string]string)
)

func testSetup() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/admin/directory/v1/groups", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		userKey := r.URL.Query().Get("userKey")
		callCounterMu.Lock()
		domainParams[userKey] = r.URL.Query().Get("domain")
		callCounterMu.Unlock()
		if groups, ok := testGroups[userKey]; ok {
			json.NewEncoder(w).Encode(admin.Groups{Groups: groups})
			callCounterMu.Lock()
			callCounter[userKey]++
			callCounterMu.Unlock()
		}
	})

	return httptest.NewServer(mux)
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

	conn.adminSrv[wildcardDomainToAdminEmail], err = admin.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	assert.Nil(t, err)
	type testCase struct {
		userKey                        string
		fetchTransitiveGroupMembership bool
		shouldErr                      bool
		expectedGroups                 []string
	}

	for name, testCase := range map[string]testCase{
		"user1_non_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: false,
			shouldErr:                      false,
			expectedGroups:                 []string{"groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user1_transitive_lookup": {
			userKey:                        "user_1@dexidp.com",
			fetchTransitiveGroupMembership: true,
			shouldErr:                      false,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com", "groups_2@dexidp.com"},
		},
		"user2_non_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: false,
			shouldErr:                      false,
			expectedGroups:                 []string{"groups_1@dexidp.com"},
		},
		"user2_transitive_lookup": {
			userKey:                        "user_2@dexidp.com",
			fetchTransitiveGroupMembership: true,
			shouldErr:                      false,
			expectedGroups:                 []string{"groups_0@dexidp.com", "groups_1@dexidp.com"},
		},
	} {
		testCase := testCase
		callCounterMu.Lock()
		callCounter = make(map[string]int)
		callCounterMu.Unlock()
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			groups, err := conn.getGroups(context.Background(), testCase.userKey, testCase.fetchTransitiveGroupMembership)
			if testCase.shouldErr {
				assert.NotNil(err)
			} else {
				assert.Nil(err)
			}
			assert.ElementsMatch(testCase.expectedGroups, groups)
			callCounterMu.Lock()
			s := fmt.Sprintf("%+v", callCounter)
			callCounterMu.Unlock()
			t.Logf("[%s] Amount of API calls per userKey: %s\n", t.Name(), s)
		})
	}
}

// Regression test for MaxConcurrentGroupLookups=1 with a user -> A -> B membership chain.
func TestGetGroups_transitiveNoDeadlockAtConcurrentLimitOne(t *testing.T) {
	chain := map[string][]*admin.Group{
		"user_chain@dexidp.com": {{Email: "group_a@dexidp.com"}},
		"group_a@dexidp.com":    {{Email: "group_b@dexidp.com"}},
		"group_b@dexidp.com":    {},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/admin/directory/v1/groups", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		userKey := r.URL.Query().Get("userKey")
		if groups, ok := chain[userKey]; ok {
			_ = json.NewEncoder(w).Encode(admin.Groups{Groups: groups})
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccountFilePath)
	conn, err := newConnector(&Config{
		ClientID:                  "testClient",
		ClientSecret:              "testSecret",
		RedirectURI:               ts.URL + "/callback",
		Scopes:                    []string{"openid", "groups"},
		DomainToAdminEmail:        map[string]string{"*": "admin@dexidp.com"},
		MaxConcurrentGroupLookups: 1,
	})
	assert.Nil(t, err)

	conn.adminSrv[wildcardDomainToAdminEmail], err = admin.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	assert.Nil(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	groups, err := conn.getGroups(ctx, "user_chain@dexidp.com", true)
	assert.Nil(t, err)
	assert.Equal(t, []string{"group_a@dexidp.com", "group_b@dexidp.com"}, groups)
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

	conn.adminSrv["dexidp.com"], err = admin.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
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
		callCounterMu.Lock()
		callCounter = make(map[string]int)
		callCounterMu.Unlock()
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			_, err := conn.getGroups(context.Background(), testCase.userKey, true)
			if testCase.expectedErr != "" {
				assert.ErrorContains(err, testCase.expectedErr)
			} else {
				assert.Nil(err)
			}
			callCounterMu.Lock()
			s := fmt.Sprintf("%+v", callCounter)
			callCounterMu.Unlock()
			t.Logf("[%s] Amount of API calls per userKey: %s\n", t.Name(), s)
		})
	}
}

func TestGetGroupsDomainParam(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	serviceAccountFilePath, err := tempServiceAccountKey()
	assert.Nil(t, err)

	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccountFilePath)

	type testCase struct {
		domainToAdminEmail map[string]string
		userKey            string
		expectedDomains    map[string]string
	}

	for name, testCase := range map[string]testCase{
		"impersonation_omits_domain": {
			domainToAdminEmail: map[string]string{"*": "admin@dexidp.com"},
			userKey:            "user_1@dexidp.com",
			expectedDomains: map[string]string{
				"user_1@dexidp.com":   "",
				"groups_1@dexidp.com": "",
				"groups_2@dexidp.com": "",
				"groups_0@dexidp.com": "",
			},
		},
		"no_impersonation_sets_domain": {
			domainToAdminEmail: map[string]string{"*": ""},
			userKey:            "user_1@dexidp.com",
			expectedDomains: map[string]string{
				"user_1@dexidp.com":   "dexidp.com",
				"groups_1@dexidp.com": "dexidp.com",
				"groups_2@dexidp.com": "dexidp.com",
				"groups_0@dexidp.com": "dexidp.com",
			},
		},
		"no_impersonation_invalid_email_omits_domain": {
			domainToAdminEmail: map[string]string{"*": ""},
			userKey:            "user_1_foo.bar",
			expectedDomains: map[string]string{
				"user_1_foo.bar": "",
			},
		},
		"exact_domain_without_impersonation_overrides_wildcard": {
			domainToAdminEmail: map[string]string{"dexidp.com": "", "*": "admin@dexidp.com"},
			userKey:            "user_2@dexidp.com",
			expectedDomains: map[string]string{
				"user_2@dexidp.com":   "dexidp.com",
				"groups_1@dexidp.com": "dexidp.com",
				"groups_0@dexidp.com": "dexidp.com",
			},
		},
		"exact_domain_with_impersonation_overrides_wildcard": {
			domainToAdminEmail: map[string]string{"dexidp.com": "admin@dexidp.com", "*": ""},
			userKey:            "user_2@dexidp.com",
			expectedDomains: map[string]string{
				"user_2@dexidp.com":   "",
				"groups_1@dexidp.com": "",
				"groups_0@dexidp.com": "",
			},
		},
	} {
		testCase := testCase
		domainParams = map[string]string{}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			conn, err := newConnector(&Config{
				ClientID:           "testClient",
				ClientSecret:       "testSecret",
				RedirectURI:        ts.URL + "/callback",
				Scopes:             []string{"openid", "groups"},
				DomainToAdminEmail: testCase.domainToAdminEmail,
			})
			assert.Nil(err)

			for domain := range testCase.domainToAdminEmail {
				conn.adminSrv[domain], err = admin.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
				assert.Nil(err)
			}

			// The mock returns no body for unknown keys, so only the request matters here.
			_, _ = conn.getGroups(context.Background(), testCase.userKey, true)
			assert.Equal(testCase.expectedDomains, domainParams)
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

	os.Setenv("GCE_METADATA_HOST", metadataServerHost)
	os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	os.Setenv("HOME", "/tmp")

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

	conn.adminSrv["dexidp.com"], err = admin.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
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

			_, err := conn.getGroups(context.Background(), testCase.userKey, true)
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
		httpClient: ts.Client(),
		logger:     slog.New(slog.DiscardHandler),
	}

	_, err := conn.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{
		ConnectorData: []byte("refresh-token"),
	})

	var retrieveErr *oauth2.RetrieveError
	require.ErrorAs(t, err, &retrieveErr)
	require.Equal(t, "invalid_grant", retrieveErr.ErrorCode)
}

// TestRefreshWithoutRefreshToken verifies that a refresh is refused with
// connector.ErrNoRefreshToken when Google issued no refresh token at login.
func TestRefreshWithoutRefreshToken(t *testing.T) {
	conn := &googleConnector{oauth2Config: &oauth2.Config{}, logger: slog.New(slog.DiscardHandler)}

	_, err := conn.Refresh(t.Context(), connector.Scopes{OfflineAccess: true}, connector.Identity{})
	require.ErrorIs(t, err, connector.ErrNoRefreshToken)
}

func TestCreateIdentityNotInRequiredGroups(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]any{
		"iss":   "https://accounts.google.com",
		"aud":   "testClient",
		"sub":   "user_2",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"email": "user_2@dexidp.com",
		"name":  "User Two",
	})
	require.NoError(t, err)
	jws, err := signer.Sign(payload)
	require.NoError(t, err)
	rawIDToken, err := jws.CompactSerialize()
	require.NoError(t, err)

	adminSrv, err := admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
	require.NoError(t, err)

	conn := &googleConnector{
		verifier: oidc.NewVerifier("https://accounts.google.com",
			&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{key.Public()}},
			&oidc.Config{ClientID: "testClient"}),
		groups:   []string{"groups_0@dexidp.com"},
		adminSrv: map[string]*admin.Service{wildcardDomainToAdminEmail: adminSrv},
		logger:   slog.New(slog.DiscardHandler),
	}
	token := (&oauth2.Token{}).WithExtra(map[string]any{"id_token": rawIDToken})

	_, err = conn.createIdentity(t.Context(), connector.Identity{}, connector.Scopes{Groups: true}, token)

	var groupsErr *connector.UserNotInRequiredGroupsError
	require.ErrorAs(t, err, &groupsErr)
	require.Equal(t, "user_2@dexidp.com", groupsErr.UserID)
	require.Equal(t, []string{"groups_0@dexidp.com"}, groupsErr.Groups)
}

// silentServer accepts connections and never answers. It returns a client with a
// short timeout, so only a request that goes through it ends in time.
func silentServer(t *testing.T) (string, *http.Client) {
	t.Helper()

	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(stop) })

	return ts.URL, &http.Client{Timeout: 100 * time.Millisecond}
}

// requireTimeout fails the test if call doesn't end with a client timeout.
func requireTimeout(t *testing.T, call func() error) {
	t.Helper()

	errCh := make(chan error, 1)
	go func() { errCh <- call() }()

	select {
	case err := <-errCh:
		// The client doesn't always add "Client.Timeout exceeded" to the message.
		require.ErrorContains(t, err, "context deadline exceeded")
	case <-time.After(5 * time.Second):
		t.Fatal("the request has no timeout")
	}
}

func TestSilentTokenEndpoint(t *testing.T) {
	url, client := silentServer(t)
	conn := &googleConnector{
		oauth2Config: &oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: url}},
		httpClient:   client,
		logger:       slog.New(slog.DiscardHandler),
	}

	t.Run("callback", func(t *testing.T) {
		requireTimeout(t, func() error {
			req := httptest.NewRequest(http.MethodGet, "/callback?code=code", nil)
			_, err := conn.HandleCallback(connector.Scopes{}, nil, req)
			return err
		})
	})

	t.Run("refresh", func(t *testing.T) {
		requireTimeout(t, func() error {
			_, err := conn.Refresh(t.Context(), connector.Scopes{}, connector.Identity{ConnectorData: []byte("refresh-token")})
			return err
		})
	})
}

func TestSilentDirectoryAPI(t *testing.T) {
	url, client := silentServer(t)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	credentials, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "dex@example.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    url,
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "service-account.json")
	require.NoError(t, os.WriteFile(path, credentials, 0o600))

	srv, err := createDirectoryService(client, path, "admin@example.com", slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	requireTimeout(t, func() error {
		_, err := srv.Groups.List().UserKey("user@example.com").Do()
		return err
	})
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
			require.NoError(t, err)

			c := &googleConnector{}
			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			require.Error(t, err)
			require.ErrorAs(t, err, tc.target)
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
		body       map[string]string
		target     any // nil means the error must stay unclassified
	}{
		{"invalid grant", http.StatusBadRequest, map[string]string{"error": "invalid_grant"}, new(*connector.InvalidGrantError)},
		{"provider server error", http.StatusBadRequest, map[string]string{"error": "server_error"}, new(*connector.UpstreamUnavailableError)},
		{"provider 5xx", http.StatusBadGateway, nil, new(*connector.UpstreamUnavailableError)},
		{"unclassified provider rejection", http.StatusUnauthorized, map[string]string{"error": "invalid_client"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				json.NewEncoder(w).Encode(tc.body)
			}))
			defer s.Close()

			c := &googleConnector{
				oauth2Config: &oauth2.Config{
					ClientID:     "client-id",
					ClientSecret: "client-secret",
					Endpoint:     oauth2.Endpoint{TokenURL: s.URL},
				},
				httpClient: s.Client(),
			}

			req, err := http.NewRequest("GET", "/?code=some-code", nil)
			require.NoError(t, err)

			_, err = c.HandleCallback(connector.Scopes{}, nil, req)
			require.Error(t, err)

			if tc.target == nil {
				var grantErr *connector.InvalidGrantError
				var unavailableErr *connector.UpstreamUnavailableError
				require.False(t, errors.As(err, &grantErr))
				require.False(t, errors.As(err, &unavailableErr))
				return
			}
			require.ErrorAs(t, err, tc.target)
		})
	}
}

// A token endpoint Dex cannot reach is an upstream outage, not an internal
// fault.
func TestHandleCallbackExchangeUnreachable(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tokenURL := s.URL
	s.Close()

	c := &googleConnector{
		oauth2Config: &oauth2.Config{
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Endpoint:     oauth2.Endpoint{TokenURL: tokenURL},
		},
		httpClient: http.DefaultClient,
	}

	req, err := http.NewRequest("GET", "/?code=some-code", nil)
	require.NoError(t, err)

	_, err = c.HandleCallback(connector.Scopes{}, nil, req)
	require.Error(t, err)

	var unavailableErr *connector.UpstreamUnavailableError
	require.ErrorAs(t, err, &unavailableErr)
}

// tokenExchangeSetup returns a googleConnector whose ID token verification and
// userinfo calls go to local test doubles, a function to sign ID tokens with the
// test key, and the test server.
func tokenExchangeSetup(t *testing.T) (*googleConnector, func(claims map[string]any) string, *httptest.Server) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	require.NoError(t, err)

	sign := func(claims map[string]any) string {
		payload, err := json.Marshal(claims)
		require.NoError(t, err)
		jws, err := signer.Sign(payload)
		require.NoError(t, err)
		raw, err := jws.CompactSerialize()
		require.NoError(t, err)
		return raw
	}

	mux := http.NewServeMux()
	// tokeninfo knows two access tokens: one issued to the connector's client
	// and one issued to some other client. "tokeninfo-down" makes it fail and
	// "userinfo-down" is a valid token that makes userinfo fail.
	mux.HandleFunc("/tokeninfo", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("access_token") == "tokeninfo-down" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		aud := map[string]string{
			"valid-access-token":        "testClient",
			"other-client-access-token": "other-client",
			"userinfo-down":             "testClient",
		}[r.PostFormValue("access_token")]
		if r.Method != http.MethodPost || aud == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"aud": aud, "azp": aud, "sub": "userinfo-subject"})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer userinfo-down" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer valid-access-token" && auth != "Bearer other-client-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"sub":            "userinfo-subject",
			"name":           "User One",
			"email":          "user_1@dexidp.com",
			"email_verified": true,
			"hd":             "dexidp.com",
		})
	})
	mux.HandleFunc("/admin/directory/v1/groups", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(admin.Groups{Groups: testGroups[r.URL.Query().Get("userKey")]})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	keySet := &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{key.Public()}}
	provider := (&oidc.ProviderConfig{
		IssuerURL:   issuerURL,
		UserInfoURL: ts.URL + "/userinfo",
	}).NewProvider(t.Context())

	conn := &googleConnector{
		clientID:     "testClient",
		provider:     provider,
		verifier:     oidc.NewVerifier(issuerURL, keySet, &oidc.Config{ClientID: "testClient"}),
		tokenInfoURL: ts.URL + "/tokeninfo",
		httpClient:   ts.Client(),
		logger:       slog.New(slog.DiscardHandler),
		adminSrv:     map[string]*admin.Service{},
	}
	return conn, sign, ts
}

func TestTokenIdentity(t *testing.T) {
	const (
		idTokenType     = "urn:ietf:params:oauth:token-type:id_token"
		accessTokenType = "urn:ietf:params:oauth:token-type:access_token"
	)

	idTokenClaims := func(overrides map[string]any) map[string]any {
		claims := map[string]any{
			"iss":            issuerURL,
			"sub":            "id-token-subject",
			"aud":            "testClient",
			"exp":            time.Now().Add(time.Hour).Unix(),
			"name":           "User One",
			"email":          "user_1@dexidp.com",
			"email_verified": true,
			"hd":             "dexidp.com",
		}
		for k, v := range overrides {
			claims[k] = v
		}
		return claims
	}

	tests := []struct {
		name          string
		hostedDomains []string
		groups        []string
		withGroups    bool
		tokenType     string
		token         func(sign func(map[string]any) string) string
		wantIdentity  connector.Identity
		wantErr       string
	}{
		{
			name:      "id token",
			tokenType: idTokenType,
			token:     func(sign func(map[string]any) string) string { return sign(idTokenClaims(nil)) },
			wantIdentity: connector.Identity{
				UserID:        "id-token-subject",
				Username:      "User One",
				Email:         "user_1@dexidp.com",
				EmailVerified: true,
				ConnectorData: []byte{},
			},
		},
		{
			name:       "id token with groups",
			tokenType:  idTokenType,
			withGroups: true,
			groups:     []string{"groups_1@dexidp.com"},
			token:      func(sign func(map[string]any) string) string { return sign(idTokenClaims(nil)) },
			wantIdentity: connector.Identity{
				UserID:        "id-token-subject",
				Username:      "User One",
				Email:         "user_1@dexidp.com",
				EmailVerified: true,
				ConnectorData: []byte{},
				Groups:        []string{"groups_1@dexidp.com"},
			},
		},
		{
			name:       "id token user not in required groups",
			tokenType:  idTokenType,
			withGroups: true,
			groups:     []string{"groups_0@dexidp.com"},
			token:      func(sign func(map[string]any) string) string { return sign(idTokenClaims(nil)) },
			wantErr:    "not in any of the required groups",
		},
		{
			name:      "id token issued to another client",
			tokenType: idTokenType,
			token: func(sign func(map[string]any) string) string {
				return sign(idTokenClaims(map[string]any{"aud": "other-client"}))
			},
			wantErr: "failed to verify token",
		},
		{
			name:      "id token from another issuer",
			tokenType: idTokenType,
			token: func(sign func(map[string]any) string) string {
				return sign(idTokenClaims(map[string]any{"iss": "https://example.com"}))
			},
			wantErr: "failed to verify token",
		},
		{
			name:      "expired id token",
			tokenType: idTokenType,
			token: func(sign func(map[string]any) string) string {
				return sign(idTokenClaims(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}))
			},
			wantErr: "failed to verify token",
		},
		{
			name:          "id token from unexpected hosted domain",
			hostedDomains: []string{"example.com"},
			tokenType:     idTokenType,
			token:         func(sign func(map[string]any) string) string { return sign(idTokenClaims(nil)) },
			wantErr:       "unexpected hd claim",
		},
		{
			name:          "access token",
			hostedDomains: []string{"dexidp.com"},
			tokenType:     accessTokenType,
			token:         func(func(map[string]any) string) string { return "valid-access-token" },
			wantIdentity: connector.Identity{
				UserID:        "userinfo-subject",
				Username:      "User One",
				Email:         "user_1@dexidp.com",
				EmailVerified: true,
				ConnectorData: []byte{},
			},
		},
		{
			name:      "access token issued to another client",
			tokenType: accessTokenType,
			token:     func(func(map[string]any) string) string { return "other-client-access-token" },
			wantErr:   "not issued to this client",
		},
		{
			name:      "access token rejected by tokeninfo",
			tokenType: accessTokenType,
			token:     func(func(map[string]any) string) string { return "bad-access-token" },
			wantErr:   "rejected by tokeninfo",
		},
		{
			name:      "unknown token type",
			tokenType: "urn:ietf:params:oauth:token-type:saml2",
			token:     func(func(map[string]any) string) string { return "token" },
			wantErr:   "unknown token type",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, sign, ts := tokenExchangeSetup(t)
			conn.hostedDomains = tc.hostedDomains
			conn.groups = tc.groups
			if tc.withGroups {
				srv, err := admin.NewService(t.Context(), option.WithoutAuthentication(), option.WithEndpoint(ts.URL))
				require.NoError(t, err)
				conn.adminSrv[wildcardDomainToAdminEmail] = srv
			}

			identity, err := conn.TokenIdentity(t.Context(), tc.tokenType, tc.token(sign))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantIdentity, identity)
		})
	}
}

func TestTokenIdentityUpstreamUnavailable(t *testing.T) {
	const accessTokenType = "urn:ietf:params:oauth:token-type:access_token"

	for _, token := range []string{"tokeninfo-down", "userinfo-down"} {
		t.Run(token, func(t *testing.T) {
			conn, _, _ := tokenExchangeSetup(t)
			_, err := conn.TokenIdentity(t.Context(), accessTokenType, token)
			var unavailableErr *connector.UpstreamUnavailableError
			require.ErrorAs(t, err, &unavailableErr)
		})
	}

	t.Run("silent tokeninfo", func(t *testing.T) {
		conn, _, _ := tokenExchangeSetup(t)
		conn.tokenInfoURL, conn.httpClient = silentServer(t)
		var err error
		requireTimeout(t, func() error {
			_, err = conn.TokenIdentity(t.Context(), accessTokenType, "valid-access-token")
			return err
		})
		var unavailableErr *connector.UpstreamUnavailableError
		require.ErrorAs(t, err, &unavailableErr)
	})
}

func TestTokenIdentityKeysUnavailable(t *testing.T) {
	defer func(timeout time.Duration) { jwksFetchTimeout = timeout }(jwksFetchTimeout)
	jwksFetchTimeout = 200 * time.Millisecond

	conn, sign, _ := tokenExchangeSetup(t)
	idToken := sign(map[string]any{
		"iss": issuerURL,
		"sub": "id-token-subject",
		"aud": "testClient",
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	// /hang accepts the connection and never answers, /error fails right away.
	// stop releases a hanging request when the test ends.
	stop := make(chan struct{})
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hang" {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer keys.Close()
	defer close(stop)

	for _, path := range []string{"/hang", "/error"} {
		t.Run(path, func(t *testing.T) {
			provider := (&oidc.ProviderConfig{
				IssuerURL: issuerURL,
				JWKSURL:   keys.URL + path,
			}).NewProvider(t.Context())
			conn.verifier = newVerifier(t.Context(), provider, "testClient")

			// Run the exchange in the background so the test fails instead of
			// hanging when the key fetch has no limit.
			errc := make(chan error, 1)
			go func() {
				_, err := conn.TokenIdentity(t.Context(), "urn:ietf:params:oauth:token-type:id_token", idToken)
				errc <- err
			}()
			select {
			case err := <-errc:
				var unavailableErr *connector.UpstreamUnavailableError
				require.ErrorAs(t, err, &unavailableErr)
			case <-time.After(jwksFetchTimeout + 2*time.Second):
				t.Fatal("token exchange hung, the key fetch is not bounded")
			}
		})
	}
}

func TestMatchHostedDomain(t *testing.T) {
	tests := []struct {
		name    string
		claim   string
		allowed []string
		want    bool
	}{
		{
			name:    "exact match",
			claim:   "example.com",
			allowed: []string{"example.com"},
			want:    true,
		},
		{
			name:    "exact match within multiple",
			claim:   "example.com",
			allowed: []string{"foo.com", "example.com", "bar.com"},
			want:    true,
		},
		{
			name:    "no match",
			claim:   "ferrix.ai",
			allowed: []string{"example.com"},
			want:    false,
		},
		{
			name:    "wildcard accepts any non-empty hd",
			claim:   "ferrix.ai",
			allowed: []string{"*"},
			want:    true,
		},
		{
			name:    "wildcard alongside explicit domains",
			claim:   "anything.dev",
			allowed: []string{"example.com", "*"},
			want:    true,
		},
		{
			name:    "wildcard rejects empty hd claim",
			claim:   "",
			allowed: []string{"*"},
			want:    false,
		},
		{
			name:    "empty claim with explicit domains",
			claim:   "",
			allowed: []string{"example.com"},
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, matchHostedDomain(tc.claim, tc.allowed))
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}, nil
}

func tempExternalAccountCredential(t *testing.T, impersonationURL string) string {
	t.Helper()

	dir := t.TempDir()
	subjectTokenPath := filepath.Join(dir, "subject-token")
	require.NoError(t, os.WriteFile(subjectTokenPath, []byte("fake-subject-token"), 0o600))

	cred := map[string]any{
		"type":                              "external_account",
		"audience":                          "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"service_account_impersonation_url": impersonationURL,
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"credential_source": map[string]any{
			"file": subjectTokenPath,
		},
	}
	b, err := json.Marshal(cred)
	require.NoError(t, err)

	credPath := filepath.Join(dir, "external-account.json")
	require.NoError(t, os.WriteFile(credPath, b, 0o600))
	return credPath
}

func TestExtractServiceAccountEmail(t *testing.T) {
	cases := []struct {
		name        string
		url         string
		expected    string
		expectedErr string
	}{
		{
			name:     "valid URL",
			url:      "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@my-project.iam.gserviceaccount.com:generateAccessToken",
			expected: "sa@my-project.iam.gserviceaccount.com",
		},
		{
			name:        "empty URL",
			url:         "",
			expectedErr: "service_account_impersonation_url is empty",
		},
		{
			name:        "URL without serviceAccounts segment",
			url:         "https://iamcredentials.googleapis.com/v1/projects/-/something/else",
			expectedErr: "unable to extract service account email",
		},
		{
			name:     "URL without generateAccessToken suffix",
			url:      "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@proj.iam.gserviceaccount.com",
			expected: "sa@proj.iam.gserviceaccount.com",
		},
		{
			name:     "URL with percent-encoded email",
			url:      "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa%40my-project.iam.gserviceaccount.com:generateAccessToken",
			expected: "sa@my-project.iam.gserviceaccount.com",
		},
		{
			name:     "URL with query string",
			url:      "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@proj.iam.gserviceaccount.com?alt=json",
			expected: "sa@proj.iam.gserviceaccount.com",
		},
		{
			name:        "URL with trailing path segment",
			url:         "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@proj.iam.gserviceaccount.com/extra",
			expectedErr: "unable to extract service account email",
		},
		{
			name:        "URL with empty service account before colon",
			url:         "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/:generateAccessToken",
			expectedErr: "unable to extract service account email",
		},
		{
			name:        "URL with trailing slash after serviceAccounts",
			url:         "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/",
			expectedErr: "unable to extract service account email",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			email, err := extractServiceAccountEmail(tc.url)
			if tc.expectedErr != "" {
				assert.ErrorContains(t, err, tc.expectedErr)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, email)
			}
		})
	}
}

func TestOpenWithExternalAccount(t *testing.T) {
	ts := testSetup()
	defer ts.Close()

	impersonationURL := "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@my-project.iam.gserviceaccount.com:generateAccessToken"
	credPath := tempExternalAccountCredential(t, impersonationURL)

	t.Run("via ADC", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)
		conn, err := newConnector(&Config{
			ClientID:           "testClient",
			ClientSecret:       "testSecret",
			RedirectURI:        ts.URL + "/callback",
			Scopes:             []string{"openid", "groups"},
			DomainToAdminEmail: map[string]string{"*": "admin@example.com"},
		})
		require.NoError(t, err)
		require.NotNil(t, conn)
		defer conn.Close()
	})

	t.Run("via serviceAccountFilePath", func(t *testing.T) {
		conn, err := newConnector(&Config{
			ClientID:               "testClient",
			ClientSecret:           "testSecret",
			RedirectURI:            ts.URL + "/callback",
			Scopes:                 []string{"openid", "groups"},
			DomainToAdminEmail:     map[string]string{"*": "admin@example.com"},
			ServiceAccountFilePath: credPath,
		})
		require.NoError(t, err)
		require.NotNil(t, conn)
		defer conn.Close()
	})
}

func TestCreateDirectoryServiceUnsupportedCredentialType(t *testing.T) {
	cases := []struct {
		name     string
		credType string
	}{
		{name: "authorized_user", credType: "authorized_user"},
		{name: "unknown type", credType: "impersonated_service_account"},
		{name: "empty type", credType: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(map[string]string{"type": tc.credType})
			require.NoError(t, err)

			path := filepath.Join(t.TempDir(), "cred.json")
			require.NoError(t, os.WriteFile(path, b, 0o600))

			_, err = createDirectoryService(http.DefaultClient, path, "admin@example.com", slog.New(slog.DiscardHandler))
			require.ErrorContains(t, err, fmt.Sprintf("unsupported credential type %q", tc.credType))
		})
	}
}

func TestExternalAccountGetGroups(t *testing.T) {
	const (
		saEmail          = "sa@my-project.iam.gserviceaccount.com"
		impersonationURL = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" + saEmail + ":generateAccessToken"
		adminEmail       = "admin@dexidp.com"
	)

	t.Run("with admin impersonation", func(t *testing.T) {
		credPath := tempExternalAccountCredential(t, impersonationURL)

		var signJWTClaims struct {
			Iss   string `json:"iss"`
			Sub   string `json:"sub"`
			Scope string `json:"scope"`
			Aud   string `json:"aud"`
		}
		var signJWTCalled bool
		var generateAccessTokenScopes []string

		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "sts.googleapis.com" && r.URL.Path == "/v1/token":
					return jsonResponse(map[string]any{
						"access_token": "sts-access-token",
						"token_type":   "Bearer",
						"expires_in":   3600,
					})

				case r.URL.Host == "iamcredentials.googleapis.com" &&
					r.URL.Path == "/v1/projects/-/serviceAccounts/"+saEmail+":generateAccessToken":
					assert.Equal(t, "Bearer sts-access-token", r.Header.Get("Authorization"))
					var body struct {
						Scope []string `json:"scope"`
					}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					generateAccessTokenScopes = body.Scope
					return jsonResponse(map[string]any{
						"accessToken": "sa-access-token",
						"expireTime":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					})

				case r.URL.Host == "iamcredentials.googleapis.com" &&
					r.URL.Path == "/v1/projects/-/serviceAccounts/"+saEmail+":signJwt":
					assert.Equal(t, "Bearer sa-access-token", r.Header.Get("Authorization"))
					var body struct {
						Payload string `json:"payload"`
					}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					require.NoError(t, json.Unmarshal([]byte(body.Payload), &signJWTClaims))
					signJWTCalled = true
					return jsonResponse(map[string]any{
						"keyId":     "test-key-id",
						"signedJwt": "fake-signed-jwt",
					})

				case r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token":
					require.NoError(t, r.ParseForm())
					assert.Equal(t, "fake-signed-jwt", r.PostForm.Get("assertion"))
					return jsonResponse(map[string]any{
						"access_token": "dwd-access-token",
						"token_type":   "Bearer",
						"expires_in":   3600,
					})

				case r.URL.Host == "admin.googleapis.com" && r.URL.Path == "/admin/directory/v1/groups":
					assert.Equal(t, "Bearer dwd-access-token", r.Header.Get("Authorization"))
					userKey := r.URL.Query().Get("userKey")
					return jsonResponse(admin.Groups{Groups: testGroups[userKey]})

				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					return nil, fmt.Errorf("unexpected request: %s", r.URL.String())
				}
			}),
		}

		logger := slog.New(slog.DiscardHandler)
		srv, err := createDirectoryService(client, credPath, adminEmail, logger)
		require.NoError(t, err)

		conn := &googleConnector{
			adminSrv:           map[string]*admin.Service{wildcardDomainToAdminEmail: srv},
			domainToAdminEmail: map[string]string{wildcardDomainToAdminEmail: adminEmail},
			logger:             logger,
		}

		groups, err := conn.getGroups(context.Background(), "user_2@dexidp.com", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"groups_1@dexidp.com"}, groups)
		assert.Equal(t, []string{"https://www.googleapis.com/auth/cloud-platform"}, generateAccessTokenScopes)
		require.True(t, signJWTCalled, "expected IAM signJwt to be called")
		assert.Equal(t, adminEmail, signJWTClaims.Sub)
		assert.Equal(t, saEmail, signJWTClaims.Iss)
		assert.Equal(t, admin.AdminDirectoryGroupReadonlyScope, signJWTClaims.Scope)
		assert.Equal(t, "https://oauth2.googleapis.com/token", signJWTClaims.Aud)
	})

	t.Run("without admin impersonation", func(t *testing.T) {
		credPath := tempExternalAccountCredential(t, impersonationURL)

		var generateAccessTokenScopes []string

		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "sts.googleapis.com" && r.URL.Path == "/v1/token":
					return jsonResponse(map[string]any{
						"access_token": "sts-access-token",
						"token_type":   "Bearer",
						"expires_in":   3600,
					})

				case r.URL.Host == "iamcredentials.googleapis.com" &&
					r.URL.Path == "/v1/projects/-/serviceAccounts/"+saEmail+":generateAccessToken":
					assert.Equal(t, "Bearer sts-access-token", r.Header.Get("Authorization"))
					var body struct {
						Scope []string `json:"scope"`
					}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					generateAccessTokenScopes = body.Scope
					return jsonResponse(map[string]any{
						"accessToken": "direct-sa-token",
						"expireTime":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					})

				case r.URL.Host == "admin.googleapis.com" && r.URL.Path == "/admin/directory/v1/groups":
					assert.Equal(t, "Bearer direct-sa-token", r.Header.Get("Authorization"))
					assert.Equal(t, "dexidp.com", r.URL.Query().Get("domain"))
					userKey := r.URL.Query().Get("userKey")
					return jsonResponse(admin.Groups{Groups: testGroups[userKey]})

				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					return nil, fmt.Errorf("unexpected request: %s", r.URL.String())
				}
			}),
		}

		logger := slog.New(slog.DiscardHandler)
		srv, err := createDirectoryService(client, credPath, "", logger)
		require.NoError(t, err)

		conn := &googleConnector{
			adminSrv:           map[string]*admin.Service{wildcardDomainToAdminEmail: srv},
			domainToAdminEmail: map[string]string{wildcardDomainToAdminEmail: ""},
			logger:             logger,
		}

		groups, err := conn.getGroups(context.Background(), "user_2@dexidp.com", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"groups_1@dexidp.com"}, groups)
		assert.Equal(t, []string{admin.AdminDirectoryGroupReadonlyScope}, generateAccessTokenScopes)
	})
}

func TestSilentDirectoryAPIExternalAccount(t *testing.T) {
	const (
		saEmail          = "sa@my-project.iam.gserviceaccount.com"
		impersonationURL = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" + saEmail + ":generateAccessToken"
	)

	credPath := tempExternalAccountCredential(t, impersonationURL)
	var signJWTCalled atomic.Bool
	client := &http.Client{
		Timeout: 100 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "sts.googleapis.com" && r.URL.Path == "/v1/token":
				return jsonResponse(map[string]any{
					"access_token": "sts-access-token",
					"token_type":   "Bearer",
					"expires_in":   3600,
				})

			case r.URL.Host == "iamcredentials.googleapis.com" &&
				r.URL.Path == "/v1/projects/-/serviceAccounts/"+saEmail+":generateAccessToken":
				return jsonResponse(map[string]any{
					"accessToken": "sa-access-token",
					"expireTime":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})

			case r.URL.Host == "iamcredentials.googleapis.com" &&
				r.URL.Path == "/v1/projects/-/serviceAccounts/"+saEmail+":signJwt":
				signJWTCalled.Store(true)
				<-r.Context().Done()
				return nil, r.Context().Err()

			default:
				return nil, fmt.Errorf("unexpected request: %s", r.URL.String())
			}
		}),
	}

	srv, err := createDirectoryService(client, credPath, "admin@example.com", slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	requireTimeout(t, func() error {
		_, err := srv.Groups.List().UserKey("user@example.com").Do()
		return err
	})
	require.True(t, signJWTCalled.Load(), "expected IAM signJwt to be called")
}
