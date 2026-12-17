package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/ent"
	"github.com/dexidp/dex/storage/memory"
)

// The clients the SSH token exchange tests register. sshTestClient performs the
// exchange; trustedPeerClient lists it as a trusted peer and so may be named as
// an audience; untrustedClient does not.
const (
	sshTestClient      = "ssh-test-client"
	sshTestSecret      = "ssh-test-secret"
	trustedPeerClient  = "k8s-api"
	untrustedClient    = "other-app"
	sshTestUser        = "testuser"
	sshTestIssuer      = "test-ssh-client"
	sshTargetAudience  = "ssh-test-client"
	sshTestConnectorID = "ssh"
)

// sshSigningMethodTest implements jwt.SigningMethod for creating test SSH-signed JWTs.
type sshSigningMethodTest struct{}

func (m *sshSigningMethodTest) Alg() (algorithm string) {
	algorithm = "SSH"
	return algorithm
}

func (m *sshSigningMethodTest) Verify(signingString string, signature []byte, key any) (err error) {
	err = fmt.Errorf("verify not used in test signing")
	return err
}

func (m *sshSigningMethodTest) Sign(signingString string, key any) (signature []byte, err error) {
	signer, ok := key.(ssh.Signer)
	if !ok {
		err = fmt.Errorf("expected ssh.Signer, got %T", key)
		return signature, err
	}

	sig, signErr := signer.Sign(rand.Reader, []byte(signingString))
	if signErr != nil {
		err = fmt.Errorf("SSH signing failed: %w", signErr)
		return signature, err
	}

	// Encode just the blob as base64; the server reconstructs the ssh.Signature.
	encoded := base64.StdEncoding.EncodeToString(sig.Blob)
	signature = []byte(encoded)
	return signature, err
}

// generateTestSSHJWT creates a JWT signed with an SSH private key for testing.
// The JWT uses the dual-audience model: aud=dexInstanceID, target_audience=final audience.
func generateTestSSHJWT(t *testing.T, signer ssh.Signer, username, issuer, dexInstanceID, targetAudience string) (tokenString string) {
	t.Helper()

	signingMethod := &sshSigningMethodTest{}
	jwt.RegisterSigningMethod("SSH", func() (m jwt.SigningMethod) {
		m = signingMethod
		return m
	})

	now := time.Now()
	claims := jwt.MapClaims{
		"sub":             username,
		"iss":             issuer,
		"aud":             dexInstanceID,
		"target_audience": targetAudience,
		"exp":             now.Add(time.Hour).Unix(),
		"iat":             now.Unix(),
		"nbf":             now.Add(-time.Minute).Unix(),
	}

	token := jwt.NewWithClaims(signingMethod, claims)
	var err error
	tokenString, err = token.SignedString(signer)
	require.NoError(t, err, "failed to sign test JWT")
	return tokenString
}

// sshConnectorJSON returns JSON config for the SSH connector with the given public key.
func sshConnectorJSON(t *testing.T, pubKeyStr, serverURL string) (configJSON []byte) {
	t.Helper()

	config := map[string]any{
		"users": map[string]any{
			sshTestUser: map[string]any{
				"keys":     []string{strings.TrimSpace(pubKeyStr)},
				"username": sshTestUser,
				"email":    "testuser@example.com",
				"groups":   []string{"developers", "ssh-users"},
			},
		},
		"allowed_issuers":          []string{sshTestIssuer},
		"dex_instance_id":          serverURL,
		"allowed_target_audiences": []string{sshTargetAudience, "kubectl"},
		"default_groups":           []string{"authenticated"},
		"token_ttl":                3600,
		"challenge_ttl":            300,
	}

	var err error
	configJSON, err = json.Marshal(config)
	require.NoError(t, err, "failed to marshal SSH connector config")
	return configJSON
}

// sshConnector is the storage record for the SSH connector under test.
func sshConnector(t *testing.T, pubKeyStr, serverURL string) (conn storage.Connector) {
	t.Helper()
	conn = storage.Connector{
		ID:              sshTestConnectorID,
		Type:            "ssh",
		Name:            "SSH",
		ResourceVersion: "1",
		Config:          sshConnectorJSON(t, pubKeyStr, serverURL),
	}
	return conn
}

// createTestClients registers the exchanging client, a peer that trusts it and
// a client that does not.
func createTestClients(t *testing.T, s storage.Storage) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, s.CreateClient(ctx, storage.Client{
		ID:      sshTestClient,
		Secret:  sshTestSecret,
		Name:    "SSH Test Client",
		LogoURL: "https://example.com/logo.png",
	}), "failed to create test client")
	require.NoError(t, s.CreateClient(ctx, storage.Client{
		ID:           trustedPeerClient,
		Secret:       "k8s-api-secret",
		Name:         "Trusted Peer",
		LogoURL:      "https://example.com/logo.png",
		TrustedPeers: []string{sshTestClient},
	}), "failed to create trusted peer client")
	require.NoError(t, s.CreateClient(ctx, storage.Client{
		ID:      untrustedClient,
		Secret:  "other-app-secret",
		Name:    "Untrusted Client",
		LogoURL: "https://example.com/logo.png",
	}), "failed to create untrusted client")
}

// newSSHTestServer builds a server over s with the SSH connector and the test
// clients registered. The connector's dex_instance_id is the issuer URL, which
// the harness has assigned by the time the config hook runs.
func newSSHTestServer(t *testing.T, s storage.Storage, pubKeyStr string, extra ...storage.Connector) (httpServer *httptest.Server, server *Server) {
	t.Helper()

	httpServer, server = newTestServerWith(t, extra, func(c *Config) {
		c.Storage = s
		c.AllowedGrantTypes = []string{
			oauth2.GrantTypeAuthorizationCode,
			oauth2.GrantTypeRefreshToken,
			oauth2.GrantTypeTokenExchange,
		}
		createTestClients(t, c.Storage)
		require.NoError(t, c.Storage.CreateConnector(t.Context(), sshConnector(t, pubKeyStr, c.Issuer)), "failed to create SSH connector")
	})
	return httpServer, server
}

// doTokenExchange performs an RFC 8693 token exchange request against the server.
func doTokenExchange(
	t *testing.T,
	server *Server,
	serverURL string,
	subjectToken string,
	connectorID string,
	clientID string,
	clientSecret string,
	subjectTokenType string,
	requestedTokenType string,
	scope string,
	audience []string,
) (rr *httptest.ResponseRecorder) {
	t.Helper()

	vals := make(url.Values)
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	setNonEmpty(vals, "connector_id", connectorID)
	setNonEmpty(vals, "scope", scope)
	setNonEmpty(vals, "requested_token_type", requestedTokenType)
	setNonEmpty(vals, "subject_token_type", subjectTokenType)
	setNonEmpty(vals, "subject_token", subjectToken)
	setNonEmpty(vals, "client_id", clientID)
	setNonEmpty(vals, "client_secret", clientSecret)
	if audience != nil {
		vals["audience"] = audience
	}

	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, serverURL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	server.ServeHTTP(rr, req)
	return rr
}

// generateTestSSHKeyPair creates an ed25519 SSH key pair for testing.
func generateTestSSHKeyPair(t *testing.T) (pubKeyStr string, signer ssh.Signer) {
	t.Helper()

	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err, "failed to generate ed25519 key")

	pubKey, err := ssh.NewPublicKey(privKey.Public().(ed25519.PublicKey))
	require.NoError(t, err, "failed to create SSH public key")

	signer, err = ssh.NewSignerFromKey(privKey)
	require.NoError(t, err, "failed to create SSH signer")

	pubKeyStr = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pubKey)))
	return pubKeyStr, signer
}

// issuedClaims decodes the payload of a token Dex issued, without verifying it;
// the tests only inspect claims.
func issuedClaims(t *testing.T, token string) (claims map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3, "issued token is not a JWS")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err, "decoding token payload")
	require.NoError(t, json.Unmarshal(payload, &claims), "parsing token claims")
	return claims
}

// tokenExchangeSubtest defines a table-driven subtest for token exchange.
type tokenExchangeSubtest struct {
	name               string
	subjectTokenType   string
	requestedTokenType string
	scope              string
	audience           []string
	connectorID        string
	useValidToken      bool
	useBadSignature    bool
	omitSubjectToken   bool
	expectedCode       int
	expectedTokenType  string
	expectedError      string
	// expectedAud is the aud claim of the issued token: a string when it holds
	// one entry, a list otherwise. expectedAzp is the azp claim, "" when absent.
	expectedAud any
	expectedAzp string
}

// standardTokenExchangeSubtests returns the common set of subtests run against each storage backend.
func standardTokenExchangeSubtests() (subtests []tokenExchangeSubtest) {
	subtests = []tokenExchangeSubtest{
		{
			name:               "access-token-exchange",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeAccess,
			expectedAud:        sshTestClient,
		},
		{
			name:               "id-token-exchange",
			subjectTokenType:   oauth2.TokenTypeID,
			requestedTokenType: oauth2.TokenTypeID,
			scope:              "openid",
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeID,
			expectedAud:        sshTestClient,
		},
		{
			name:               "default-token-type",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: "",
			scope:              "openid",
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeAccess,
			expectedAud:        sshTestClient,
		},
		{
			name:               "audience-is-the-client",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			audience:           []string{sshTestClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeAccess,
			expectedAud:        sshTestClient,
		},
		{
			name:               "audience-is-a-trusted-peer",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeID,
			scope:              "openid",
			audience:           []string{trustedPeerClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeID,
			expectedAud:        []any{trustedPeerClient, sshTestClient},
			expectedAzp:        sshTestClient,
		},
		{
			name:               "audience-lists-the-client-and-a-trusted-peer",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeID,
			scope:              "openid",
			audience:           []string{sshTestClient, trustedPeerClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeID,
			expectedAud:        []any{trustedPeerClient, sshTestClient},
			expectedAzp:        sshTestClient,
		},
		{
			name:               "audience-repeats-a-trusted-peer",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeID,
			scope:              "openid",
			audience:           []string{trustedPeerClient, trustedPeerClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusOK,
			expectedTokenType:  oauth2.TokenTypeID,
			expectedAud:        []any{trustedPeerClient, sshTestClient},
			expectedAzp:        sshTestClient,
		},
		{
			name:               "audience-does-not-trust-the-client",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			audience:           []string{untrustedClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusBadRequest,
			expectedError:      oauth2.InvalidTarget,
		},
		{
			name:               "audience-lists-a-trusted-peer-and-an-untrusted-client",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			audience:           []string{trustedPeerClient, untrustedClient},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusBadRequest,
			expectedError:      oauth2.InvalidTarget,
		},
		{
			name:               "audience-is-empty",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			audience:           []string{""},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusBadRequest,
			expectedError:      oauth2.InvalidRequest,
		},
		{
			name:               "audience-is-not-a-client",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			audience:           []string{"nonexistent"},
			connectorID:        sshTestConnectorID,
			useValidToken:      true,
			expectedCode:       http.StatusBadRequest,
			expectedError:      oauth2.InvalidTarget,
		},
		{
			name:               "missing-subject-token",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			connectorID:        sshTestConnectorID,
			omitSubjectToken:   true,
			expectedCode:       http.StatusBadRequest,
		},
		{
			name:               "invalid-connector",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			connectorID:        "nonexistent",
			useValidToken:      true,
			expectedCode:       http.StatusBadRequest,
		},
		{
			name:               "invalid-signature",
			subjectTokenType:   oauth2.TokenTypeAccess,
			requestedTokenType: oauth2.TokenTypeAccess,
			scope:              "openid",
			connectorID:        sshTestConnectorID,
			useBadSignature:    true,
			expectedCode:       http.StatusUnauthorized,
		},
	}
	return subtests
}

// runTokenExchangeSubtests runs the standard set of token exchange subtests
// against a server backed by the given storage.
func runTokenExchangeSubtests(
	t *testing.T,
	s storage.Storage,
	pubKeyStr string,
	validSigner ssh.Signer,
	badSigner ssh.Signer,
) {
	t.Helper()

	httpServer, server := newSSHTestServer(t, s, pubKeyStr)
	defer httpServer.Close()

	for _, tc := range standardTokenExchangeSubtests() {
		t.Run(tc.name, func(t *testing.T) {
			var subjectToken string
			switch {
			case tc.omitSubjectToken:
				subjectToken = ""
			case tc.useBadSignature:
				subjectToken = generateTestSSHJWT(t, badSigner, sshTestUser, sshTestIssuer, httpServer.URL, sshTargetAudience)
			case tc.useValidToken:
				subjectToken = generateTestSSHJWT(t, validSigner, sshTestUser, sshTestIssuer, httpServer.URL, sshTargetAudience)
			}

			rr := doTokenExchange(
				t, server, httpServer.URL,
				subjectToken, tc.connectorID,
				sshTestClient, sshTestSecret,
				tc.subjectTokenType, tc.requestedTokenType,
				tc.scope, tc.audience,
			)

			require.Equal(t, tc.expectedCode, rr.Code, "unexpected status code: %s", rr.Body.String())
			require.Equal(t, "application/json", rr.Result().Header.Get("Content-Type"))

			if tc.expectedError != "" {
				var oerr struct {
					Error string `json:"error"`
				}
				require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&oerr), "failed to decode error")
				require.Equal(t, tc.expectedError, oerr.Error)
			}

			if tc.expectedCode == http.StatusOK {
				var res tokens.Response
				err := json.NewDecoder(rr.Result().Body).Decode(&res)
				require.NoError(t, err, "failed to decode response")
				require.Equal(t, tc.expectedTokenType, res.IssuedTokenType)
				require.NotEmpty(t, res.AccessToken, "access_token should not be empty")
				require.Equal(t, "bearer", res.TokenType)
				require.Greater(t, res.ExpiresIn, 0, "expires_in should be positive")

				claims := issuedClaims(t, res.AccessToken)
				require.Equal(t, tc.expectedAud, claims["aud"], "aud claim")
				if tc.expectedAzp == "" {
					require.NotContains(t, claims, "azp", "azp is only set for a multi-valued aud")
				} else {
					require.Equal(t, tc.expectedAzp, claims["azp"], "azp claim")
				}
				require.Equal(t, httpServer.URL, claims["iss"], "iss claim")
			}
		})
	}
}

// TestTokenExchangeSSH_SQLite tests the full SSH token exchange flow using SQLite in-memory storage.
// This test always runs (no env vars required).
func TestTokenExchangeSSH_SQLite(t *testing.T) {
	pubKeyStr, validSigner := generateTestSSHKeyPair(t)
	_, badSigner := generateTestSSHKeyPair(t)

	cfg := ent.SQLite3{File: ":memory:"}
	s, err := cfg.Open(newLogger(t))
	require.NoError(t, err, "failed to open SQLite storage")

	runTokenExchangeSubtests(t, s, pubKeyStr, validSigner, badSigner)
}

// TestTokenExchangeSSH_Postgres tests the full SSH token exchange flow using PostgreSQL storage.
// Gated by DEX_POSTGRES_ENT_HOST environment variable.
func TestTokenExchangeSSH_Postgres(t *testing.T) {
	host := os.Getenv("DEX_POSTGRES_ENT_HOST")
	if host == "" {
		t.Skipf("test environment variable DEX_POSTGRES_ENT_HOST not set, skipping")
	}

	port := uint64(5432)
	if rawPort := os.Getenv("DEX_POSTGRES_ENT_PORT"); rawPort != "" {
		var parseErr error
		port, parseErr = strconv.ParseUint(rawPort, 10, 32)
		require.NoError(t, parseErr, "invalid postgres port %q", rawPort)
	}

	db := ent.NetworkDB{
		Database: envOrDefault("DEX_POSTGRES_ENT_DATABASE", "postgres"),
		User:     envOrDefault("DEX_POSTGRES_ENT_USER", "postgres"),
		Password: envOrDefault("DEX_POSTGRES_ENT_PASSWORD", "postgres"),
		Host:     host,
		Port:     uint16(port),
	}
	adminDSN := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		db.Host, db.Port, db.User, db.Password, db.Database)
	db.Database = createTestDatabase(t, "postgres", adminDSN)

	cfg := ent.Postgres{NetworkDB: db, SSL: ent.SSL{Mode: "disable"}}
	s, err := cfg.Open(newLogger(t))
	require.NoError(t, err, "failed to open Postgres storage")
	t.Cleanup(func() { require.NoError(t, s.Close(), "failed to close Postgres storage") })

	pubKeyStr, validSigner := generateTestSSHKeyPair(t)
	_, badSigner := generateTestSSHKeyPair(t)

	runTokenExchangeSubtests(t, s, pubKeyStr, validSigner, badSigner)
}

// TestTokenExchangeSSH_MySQL tests the full SSH token exchange flow using MySQL storage.
// Gated by DEX_MYSQL_ENT_HOST environment variable.
func TestTokenExchangeSSH_MySQL(t *testing.T) {
	host := os.Getenv("DEX_MYSQL_ENT_HOST")
	if host == "" {
		t.Skipf("test environment variable DEX_MYSQL_ENT_HOST not set, skipping")
	}

	port := uint64(3306)
	if rawPort := os.Getenv("DEX_MYSQL_ENT_PORT"); rawPort != "" {
		var parseErr error
		port, parseErr = strconv.ParseUint(rawPort, 10, 32)
		require.NoError(t, parseErr, "invalid mysql port %q", rawPort)
	}

	db := ent.NetworkDB{
		Database: envOrDefault("DEX_MYSQL_ENT_DATABASE", "mysql"),
		User:     envOrDefault("DEX_MYSQL_ENT_USER", "mysql"),
		Password: envOrDefault("DEX_MYSQL_ENT_PASSWORD", "mysql"),
		Host:     host,
		Port:     uint16(port),
	}
	adminCfg := mysql.Config{
		User:                 db.User,
		Passwd:               db.Password,
		Net:                  "tcp",
		Addr:                 net.JoinHostPort(db.Host, strconv.Itoa(int(db.Port))),
		DBName:               db.Database,
		AllowNativePasswords: true,
	}
	db.Database = createTestDatabase(t, "mysql", adminCfg.FormatDSN())

	cfg := ent.MySQL{NetworkDB: db, SSL: ent.SSL{Mode: "false"}}
	s, err := cfg.Open(newLogger(t))
	require.NoError(t, err, "failed to open MySQL storage")
	t.Cleanup(func() { require.NoError(t, s.Close(), "failed to close MySQL storage") })

	pubKeyStr, validSigner := generateTestSSHKeyPair(t)
	_, badSigner := generateTestSSHKeyPair(t)

	runTokenExchangeSubtests(t, s, pubKeyStr, validSigner, badSigner)
}

// TestTokenExchangeSSH_InMemory tests the full SSH token exchange flow using in-memory storage.
// This verifies the SSH connector works through the full server stack with the default storage.
func TestTokenExchangeSSH_InMemory(t *testing.T) {
	pubKeyStr, validSigner := generateTestSSHKeyPair(t)
	_, badSigner := generateTestSSHKeyPair(t)

	runTokenExchangeSubtests(t, memory.New(newLogger(t)), pubKeyStr, validSigner, badSigner)
}

// TestTokenExchangeSSH_LDAPCoexistence tests that the SSH connector works correctly
// when an LDAP connector is also registered. This verifies that connector routing
// dispatches token exchange requests to the correct connector.
func TestTokenExchangeSSH_LDAPCoexistence(t *testing.T) {
	pubKeyStr, validSigner := generateTestSSHKeyPair(t)

	// A minimal LDAP connector; it only needs to exist in storage for routing.
	ldapConfig, err := json.Marshal(map[string]any{
		"host":          "ldap.example.com:389",
		"insecureNoSSL": true,
		"bindDN":        "cn=admin,dc=example,dc=org",
		"bindPW":        "admin",
		"userSearch": map[string]any{
			"baseDN":    "ou=People,dc=example,dc=org",
			"username":  "cn",
			"idAttr":    "DN",
			"emailAttr": "mail",
			"nameAttr":  "cn",
		},
	})
	require.NoError(t, err, "failed to marshal LDAP config")
	ldap := storage.Connector{
		ID:              "ldap",
		Type:            "ldap",
		Name:            "LDAP",
		ResourceVersion: "1",
		Config:          ldapConfig,
	}

	httpServer, srv := newSSHTestServer(t, memory.New(newLogger(t)), pubKeyStr, ldap)
	defer httpServer.Close()

	exchange := func(t *testing.T, connectorID string) (rr *httptest.ResponseRecorder) {
		t.Helper()
		subjectToken := generateTestSSHJWT(t, validSigner, sshTestUser, sshTestIssuer, httpServer.URL, sshTargetAudience)
		rr = doTokenExchange(
			t, srv, httpServer.URL,
			subjectToken, connectorID,
			sshTestClient, sshTestSecret,
			oauth2.TokenTypeAccess, oauth2.TokenTypeAccess,
			"openid", nil,
		)
		return rr
	}

	t.Run("ssh-connector-routes-correctly", func(t *testing.T) {
		rr := exchange(t, sshTestConnectorID)
		require.Equal(t, http.StatusOK, rr.Code, "SSH token exchange should succeed: %s", rr.Body.String())

		var res tokens.Response
		require.NoError(t, json.NewDecoder(rr.Result().Body).Decode(&res))
		require.NotEmpty(t, res.AccessToken)
		require.Equal(t, oauth2.TokenTypeAccess, res.IssuedTokenType)
	})

	t.Run("ldap-connector-rejects-token-exchange", func(t *testing.T) {
		// LDAP connector does not implement TokenIdentityConnector, so token exchange should fail.
		rr := exchange(t, "ldap")
		require.Equal(t, http.StatusBadRequest, rr.Code, "LDAP connector should reject token exchange")
	})

	t.Run("nonexistent-connector-returns-error", func(t *testing.T) {
		rr := exchange(t, "nonexistent")
		require.Equal(t, http.StatusBadRequest, rr.Code, "nonexistent connector should return error")
	})
}

// createTestDatabase creates a uniquely named database on the server adminDSN
// points at and drops it when the test finishes. The storage conformance tests
// in other packages use the database named in the environment, and go test runs
// packages concurrently, so the token exchange tests keep their rows out of it.
// Cleanups run last-in-first-out, so callers must open their storage after this
// call and close it in their own cleanup for the drop to succeed.
func createTestDatabase(t *testing.T, driver, adminDSN string) (name string) {
	t.Helper()

	suffix := make([]byte, 4)
	_, err := rand.Read(suffix)
	require.NoError(t, err, "failed to generate database name")
	name = fmt.Sprintf("dex_ssh_%x", suffix)

	admin, err := sql.Open(driver, adminDSN)
	require.NoError(t, err, "failed to open admin connection")

	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoError(t, err, "failed to create database %s", name)

	t.Cleanup(func() {
		// t.Context is canceled before cleanups run, so the drop needs its own context.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_, dropErr := admin.ExecContext(ctx, "DROP DATABASE "+name)
		require.NoError(t, dropErr, "failed to drop database %s", name)
		require.NoError(t, admin.Close(), "failed to close admin connection")
	})

	return name
}

// envOrDefault returns the environment variable value or a default.
func envOrDefault(key, defaultVal string) (val string) {
	val = os.Getenv(key)
	if val == "" {
		val = defaultVal
	}
	return val
}
