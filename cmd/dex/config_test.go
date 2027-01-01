package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/ghodss/yaml"
	"github.com/go-jose/go-jose/v4"
	"github.com/kylelemons/godebug/pretty"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/connector/mock"
	"github.com/dexidp/dex/connector/oidc"
	"github.com/dexidp/dex/server"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/sql"
)

var _ = yaml.YAMLToJSON

func boolPtr(v bool) *bool {
	return &v
}

func TestValidConfiguration(t *testing.T) {
	configuration := Config{
		Issuer: "http://127.0.0.1:5556/dex",
		Storage: Storage{
			Type: "sqlite3",
			Config: &sql.SQLite3{
				File: "examples/dex.db",
			},
		},
		Web: Web{
			HTTP: "127.0.0.1:5556",
		},
		StaticConnectors: []Connector{
			{
				Type:   "mockCallback",
				ID:     "mock",
				Name:   "Example",
				Config: &mock.CallbackConfig{},
			},
		},
	}

	if err := configuration.Validate(); err != nil {
		t.Fatalf("this configuration should have been valid: %v", err)
	}
}

func TestInvalidConfiguration(t *testing.T) {
	configuration := Config{}
	err := configuration.Validate()
	if err == nil {
		t.Fatal("this configuration should be invalid")
	}
	got := err.Error()
	wanted := `invalid Config:
	-	no issuer specified in config file
	-	no storage supplied in config file
	-	must supply a HTTP/HTTPS  address to listen on`
	if got != wanted {
		t.Fatalf("Expected error message to be %q, got %q", wanted, got)
	}
}

func TestWebTLSClientCARequiresHTTPS(t *testing.T) {
	configuration := Config{
		Issuer:  "http://127.0.0.1:5556/dex",
		Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
		Web:     Web{HTTP: "127.0.0.1:5556", TLSClientCA: "/etc/dex/client-ca.crt"},
	}
	err := configuration.Validate()
	if err == nil || !strings.Contains(err.Error(), "cannot specify a TLS client CA without HTTPS") {
		t.Fatalf("expected a TLS client CA without HTTPS to be invalid, got %v", err)
	}

	configuration.Web = Web{
		HTTPS:       "127.0.0.1:5554",
		TLSCert:     "/etc/dex/tls.crt",
		TLSKey:      "/etc/dex/tls.key",
		TLSClientCA: "/etc/dex/client-ca.crt",
	}
	if err := configuration.Validate(); err != nil {
		t.Fatalf("this configuration should have been valid: %v", err)
	}
}

// TestInvalidRefreshTokenLifetime: a misspelled lifetime must not read as the
// default, leaving tokens the client wanted bound outliving the session.
func TestInvalidRefreshTokenLifetime(t *testing.T) {
	configuration := Config{
		Issuer:  "http://127.0.0.1:5556/dex",
		Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
		Web:     Web{HTTP: "127.0.0.1:5556"},
		StaticClients: []staticClient{
			{Client: storage.Client{ID: "proxy", RefreshTokenLifetime: "sessions"}},
		},
	}

	err := configuration.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), `client "proxy"`)
}

// TestStaticClientGrantTypes: a misspelled grant must fail at load instead of
// refusing every request the client makes.
func TestStaticClientGrantTypes(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		grantTypes string
		wantErr    string
	}{
		{name: "omitted"},
		{name: "known", grantTypes: "grantTypes: [client_credentials]"},
		{name: "unknown", grantTypes: "grantTypes: [client_credential]", wantErr: `client "application": unknown grant type "client_credential"`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			configuration := Config{
				Issuer:  "http://127.0.0.1:5556/dex",
				Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
				Web:     Web{HTTP: "127.0.0.1:5556"},
			}
			require.NoError(t, yaml.Unmarshal([]byte("staticClients:\n- id: application\n  "+testCase.grantTypes+"\n"), &configuration))
			err := configuration.Validate()
			if testCase.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, testCase.wantErr)
		})
	}
}

func TestStaticClientDefaultScopes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    []string
		wantErr string
	}{
		{
			name:  "supported scopes",
			value: "[openid, offline_access, email, profile, groups, federated:id]",
			want:  []string{"openid", "offline_access", "email", "profile", "groups", "federated:id"},
		},
		{name: "unknown scope", value: "[unrecognized]", wantErr: "unsupported authorization scope"},
		{name: "empty scope", value: `['']`, wantErr: "expected a non-empty scope without whitespace"},
		{name: "whitespace", value: `["open\u00a0id"]`, wantErr: "expected a non-empty scope without whitespace"},
		{
			name:    "cross-client audience",
			value:   "[audience:server:client_id:peer]",
			wantErr: "cross-client audience scopes must be requested explicitly",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configuration := Config{
				Issuer:  "http://127.0.0.1:5556/dex",
				Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
				Web:     Web{HTTP: "127.0.0.1:5556"},
			}
			require.NoError(t, yaml.Unmarshal([]byte("staticClients:\n- id: application\n  defaultScopes: "+tc.value+"\n"), &configuration))
			err := configuration.Validate()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, `staticClients: client "application": invalid default scope`)
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, configuration.StaticClients[0].DefaultScopes)
		})
	}
}

func TestStaticClientInitiateLoginURI(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		uri     string
		wantErr bool
	}{
		{name: "omitted"},
		{name: "https", uri: "https://app.example.com/login?tenant=a"},
		{name: "http on localhost", uri: "http://localhost:5555/login"},
		{name: "http on a loopback address", uri: "http://[::1]:5555/login"},
		{name: "http on an IPv4 loopback address", uri: "http://127.0.0.1:5555/login"},
		{name: "http", uri: "http://app.example.com/login", wantErr: true},
		{name: "http on a host that starts with localhost", uri: "http://localhost.example.com/login", wantErr: true},
		{name: "http on a host that ends with localhost", uri: "http://applocalhost/login", wantErr: true},
		{name: "http on another address", uri: "http://192.0.2.1/login", wantErr: true},
		{name: "ftp", uri: "ftp://app.example.com/login", wantErr: true},
		{name: "user info", uri: "https://app.example.com@example.org/login", wantErr: true},
		{name: "malformed query", uri: "https://app.example.com/login?a=1;b=2", wantErr: true},
		{name: "other scheme", uri: "javascript://localhost/%0aalert(1)", wantErr: true},
		{name: "relative", uri: "/login", wantErr: true},
		{name: "no host", uri: "https:///login", wantErr: true},
		{name: "fragment", uri: "https://app.example.com/#login", wantErr: true},
		{name: "empty fragment", uri: "https://app.example.com/login#", wantErr: true},
		{name: "malformed", uri: "https://app.example.com/%zz", wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			configuration := Config{
				Issuer:  "http://127.0.0.1:5556/dex",
				Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
				Web:     Web{HTTP: "127.0.0.1:5556"},
			}
			require.NoError(t, yaml.Unmarshal([]byte("staticClients:\n- id: application\n  initiateLoginURI: \""+testCase.uri+"\"\n"), &configuration))
			err := configuration.Validate()
			if testCase.wantErr {
				require.ErrorContains(t, err, `client "application": invalid initiate login URI`)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestStaticClientURIs(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		client  string
		wantErr string
	}{
		{name: "valid", client: `{"id": "app", "redirectURIs": ["/device/callback", "https://app.example.com/#/callback"]}`},
		{name: "redirect", client: `{"id": "app", "redirectURIs": ["https://app.example.com/?state=1"]}`, wantErr: "invalid redirect URI"},
		{name: "post-logout", client: `{"id": "app", "postLogoutRedirectURIs": ["ftp://app.example.com/"]}`, wantErr: "invalid post-logout redirect URI"},
		{name: "back-channel", client: `{"id": "app", "backchannelLogoutURI": "/logout"}`, wantErr: "invalid back-channel logout URI"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			configuration := Config{
				Issuer:  "http://127.0.0.1:5556/dex",
				Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
				Web:     Web{HTTP: "127.0.0.1:5556"},
			}
			require.NoError(t, yaml.Unmarshal([]byte(`{"staticClients": [`+testCase.client+`]}`), &configuration))
			err := configuration.Validate()
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, `client "app": `+testCase.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestInvalidTLSPreferences: bad cipher suite and curve names must be reported
// alongside the other config errors instead of hiding them.
func TestInvalidTLSPreferences(t *testing.T) {
	configuration := Config{
		Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
		Web: Web{
			HTTP:                "127.0.0.1:5556",
			TLSCiphers:          []string{"TLS_FAKE_CIPHER"},
			TLSCurvePreferences: []string{"UnknownCurve"},
		},
	}

	err := configuration.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "no issuer specified in config file")
	require.Contains(t, err.Error(), `invalid TLS cipher suites: unsupported cipher suite "TLS_FAKE_CIPHER"`)
	require.Contains(t, err.Error(), `invalid TLS curve preferences: unknown curve: "UnknownCurve"`)
}

func TestUnmarshalConfig(t *testing.T) {
	rawConfig := []byte(`
issuer: http://127.0.0.1:5556/dex
storage:
  type: postgres
  config:
    host: 10.0.0.1
    port: 65432
    maxOpenConns: 5
    maxIdleConns: 3
    connMaxLifetime: 30
    connectionTimeout: 3
web:
  https: 127.0.0.1:5556
  tlsMinVersion: 1.3
  tlsMaxVersion: 1.2
  headers:
    Strict-Transport-Security: "max-age=31536000; includeSubDomains"

frontend:
  dir: ./web
  extra:
    foo: bar

staticClients:
- id: example-app
  redirectURIs:
  - 'http://127.0.0.1:5555/callback'
  name: 'Example App'
  secret: ZXhhbXBsZS1hcHAtc2VjcmV0

oauth2:
  alwaysShowLoginScreen: true
  grantTypes:
  - refresh_token
  - "urn:ietf:params:oauth:grant-type:token-exchange"

connectors:
- type: mockCallback
  id: mock
  name: Example
  grantTypes:
  - authorization_code
  - "urn:ietf:params:oauth:grant-type:token-exchange"
  expiry:
    idTokens: "15m"
    refreshTokens:
      absoluteLifetime: "24h"
- type: oidc
  id: google
  name: Google
  config:
    issuer: https://accounts.google.com
    clientID: foo
    clientSecret: bar
    redirectURI: http://127.0.0.1:5556/dex/callback/google

enablePasswordDB: true
staticPasswords:
- email: "admin@example.com"
  # bcrypt hash of the string "password"
  hash: "$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"
  username: "admin"
  name: "Admin User"
  emailVerified: false
  preferredUsername: "admin-public"
  groups:
  - "team-a"
  - "team-a/admins"
  userID: "08a8684b-db88-4b73-90a9-3cd1661f5466"
- email: "foo@example.com"
  # base64'd value of the same bcrypt hash above. We want to be able to parse both of these
  hash: "JDJhJDEwJDMzRU1UMGNWWVZsUHk2V0FNQ0xzY2VMWWpXaHVIcGJ6NXl1Wnh1L0dBRmowM0o5THl0anV5"
  username: "foo"
  userID: "41331323-6f44-45e6-b3b9-2c4b60c02be5"

expiry:
  signingKeys: "7h"
  idTokens: "25h"
  authRequests: "25h"
  deviceRequests: "10m"

logger:
  level: "debug"
  format: "json"

additionalFeatures: [
	"ConnectorsCRUD"
]
`)

	want := Config{
		Issuer: "http://127.0.0.1:5556/dex",
		Storage: Storage{
			Type: "postgres",
			Config: &sql.Postgres{
				NetworkDB: sql.NetworkDB{
					Host:              "10.0.0.1",
					Port:              65432,
					MaxOpenConns:      5,
					MaxIdleConns:      3,
					ConnMaxLifetime:   30,
					ConnectionTimeout: 3,
				},
			},
		},
		Web: Web{
			HTTPS:         "127.0.0.1:5556",
			TLSMinVersion: "1.3",
			TLSMaxVersion: "1.2",
			Headers: Headers{
				StrictTransportSecurity: "max-age=31536000; includeSubDomains",
			},
		},
		Frontend: server.WebConfig{
			Dir: "./web",
			Extra: map[string]string{
				"foo": "bar",
			},
		},
		StaticClients: []staticClient{
			{Client: storage.Client{
				ID:     "example-app",
				Secret: "ZXhhbXBsZS1hcHAtc2VjcmV0",
				Name:   "Example App",
				RedirectURIs: []string{
					"http://127.0.0.1:5555/callback",
				},
			}},
		},
		OAuth2: OAuth2{
			AlwaysShowLoginScreen: true,
			GrantTypes: []string{
				"refresh_token",
				"urn:ietf:params:oauth:grant-type:token-exchange",
			},
		},
		StaticConnectors: []Connector{
			{
				Type:   "mockCallback",
				ID:     "mock",
				Name:   "Example",
				Config: &mock.CallbackConfig{},
				Expiry: &storage.ConnectorExpiry{
					IDTokens: "15m",
					RefreshTokens: &storage.ConnectorRefreshExpiry{
						AbsoluteLifetime: "24h",
					},
				},
				GrantTypes: []string{
					"authorization_code",
					"urn:ietf:params:oauth:grant-type:token-exchange",
				},
			},
			{
				Type: "oidc",
				ID:   "google",
				Name: "Google",
				Config: &oidc.Config{
					Issuer:       "https://accounts.google.com",
					ClientID:     "foo",
					ClientSecret: "bar",
					RedirectURI:  "http://127.0.0.1:5556/dex/callback/google",
				},
			},
		},
		EnablePasswordDB: true,
		StaticPasswords: []password{
			{
				Email:             "admin@example.com",
				Hash:              []byte("$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"),
				Username:          "admin",
				Name:              "Admin User",
				EmailVerified:     boolPtr(false),
				PreferredUsername: "admin-public",
				UserID:            "08a8684b-db88-4b73-90a9-3cd1661f5466",
				Groups: []string{
					"team-a",
					"team-a/admins",
				},
			},
			{
				Email:    "foo@example.com",
				Hash:     []byte("$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"),
				Username: "foo",
				UserID:   "41331323-6f44-45e6-b3b9-2c4b60c02be5",
			},
		},
		Expiry: Expiry{
			SigningKeys:    "7h",
			IDTokens:       "25h",
			AuthRequests:   "25h",
			DeviceRequests: "10m",
		},
		Logger: Logger{
			Level:  slog.LevelDebug,
			Format: "json",
		},
	}

	var c Config
	if err := yaml.Unmarshal(rawConfig, &c); err != nil {
		t.Fatalf("failed to decode config: %v", err)
	}

	if diff := pretty.Compare(c, want); diff != "" {
		t.Errorf("got!=want: %s", diff)
	}
}

func TestUnmarshalConfigIDJAG(t *testing.T) {
	rawConfig := []byte(`
oauth2:
  tokenExchange:
    tokenTypes:
      - urn:ietf:params:oauth:token-type:id_token
      - urn:ietf:params:oauth:token-type:id-jag
expiry:
  idJAGTokens: "10m"
staticClients:
- id: wiki-app
  secret: wiki-secret
  name: 'Wiki Application'
  idJAGPolicies:
    audiences:
      https://chat.example/:
        clientID: f53f191f9311af35
        scopes:
        - chat.read
        claims: [groups]
      https://calendar.example/: {}
- id: other-app
  secret: other-secret
  name: 'Other Application'
`)

	var c Config
	require.NoError(t, yaml.Unmarshal(rawConfig, &c))
	require.True(t, c.OAuth2.TokenExchange.idJAGEnabled())
	require.Equal(t, "10m", c.Expiry.IDJAGTokens)
	require.Equal(t, []staticClient{
		{
			Client: storage.Client{ID: "wiki-app", Secret: "wiki-secret", Name: "Wiki Application"},
			IDJAGPolicy: &IDJAGPolicy{
				Audiences: map[string]IDJAGAudience{
					"https://chat.example/":     {ClientID: "f53f191f9311af35", Scopes: []string{"chat.read"}, Claims: []string{"groups"}},
					"https://calendar.example/": {},
				},
			},
		},
		{Client: storage.Client{ID: "other-app", Secret: "other-secret", Name: "Other Application"}},
	}, c.StaticClients)
}

func TestInvalidIDJAGConfiguration(t *testing.T) {
	base := func() Config {
		return Config{
			Issuer:  "http://127.0.0.1:5556/dex",
			Storage: Storage{Type: "sqlite3", Config: &sql.SQLite3{File: "examples/dex.db"}},
			Web:     Web{HTTP: "127.0.0.1:5556"},
		}
	}

	t.Run("policy without ID-JAG enabled", func(t *testing.T) {
		c := base()
		c.StaticClients = []staticClient{{
			Client:      storage.Client{ID: "wiki-app"},
			IDJAGPolicy: &IDJAGPolicy{Audiences: map[string]IDJAGAudience{"https://chat.example/": {}}},
		}}
		err := c.Validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), `client "wiki-app" has idJAGPolicies`)
	})

	t.Run("policy on a public client", func(t *testing.T) {
		c := base()
		c.OAuth2.TokenExchange.TokenTypes = []string{oauth2.TokenTypeIDJAG}
		c.StaticClients = []staticClient{{
			Client:      storage.Client{ID: "cli", Public: true},
			IDJAGPolicy: &IDJAGPolicy{Audiences: map[string]IDJAGAudience{"https://chat.example/": {}}},
		}}
		err := c.Validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), `client "cli" is public`)
	})

	t.Run("unsupported audience claim", func(t *testing.T) {
		c := base()
		c.OAuth2.TokenExchange.TokenTypes = []string{oauth2.TokenTypeIDJAG}
		c.StaticClients = []staticClient{{
			Client:      storage.Client{ID: "wiki-app"},
			IDJAGPolicy: &IDJAGPolicy{Audiences: map[string]IDJAGAudience{"https://chat.example/": {Claims: []string{"email"}}}},
		}}
		err := c.Validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), `unsupported claim "email"`)
	})

	t.Run("unknown token type", func(t *testing.T) {
		c := base()
		c.OAuth2.TokenExchange.TokenTypes = []string{"urn:ietf:params:oauth:token-type:id_jag"}
		err := c.Validate()
		require.Error(t, err)
		require.Contains(t, err.Error(), "unsupported token type")
	})
}

func TestUnmarshalConfigWithEnvNoExpand(t *testing.T) {
	// If the env variable DEX_EXPAND_ENV is set and has a "falsy" value, os.ExpandEnv is disabled.
	// ParseBool: "It accepts 1, t, T, TRUE, true, True, 0, f, F, FALSE, false, False."
	checkUnmarshalConfigWithEnv(t, "0", false)
	checkUnmarshalConfigWithEnv(t, "f", false)
	checkUnmarshalConfigWithEnv(t, "F", false)
	checkUnmarshalConfigWithEnv(t, "FALSE", false)
	checkUnmarshalConfigWithEnv(t, "false", false)
	checkUnmarshalConfigWithEnv(t, "False", false)
	os.Unsetenv("DEX_EXPAND_ENV")
}

func TestUnmarshalConfigWithEnvExpand(t *testing.T) {
	// If the env variable DEX_EXPAND_ENV is unset or has a "truthy" or unknown value, os.ExpandEnv is enabled.
	// ParseBool: "It accepts 1, t, T, TRUE, true, True, 0, f, F, FALSE, false, False."
	checkUnmarshalConfigWithEnv(t, "1", true)
	checkUnmarshalConfigWithEnv(t, "t", true)
	checkUnmarshalConfigWithEnv(t, "T", true)
	checkUnmarshalConfigWithEnv(t, "TRUE", true)
	checkUnmarshalConfigWithEnv(t, "true", true)
	checkUnmarshalConfigWithEnv(t, "True", true)
	// Values that can't be parsed as bool:
	checkUnmarshalConfigWithEnv(t, "UNSET", true)
	checkUnmarshalConfigWithEnv(t, "", true)
	checkUnmarshalConfigWithEnv(t, "whatever - true is default", true)
	os.Unsetenv("DEX_EXPAND_ENV")
}

func checkUnmarshalConfigWithEnv(t *testing.T, dexExpandEnv string, wantExpandEnv bool) {
	// For hashFromEnv:
	os.Setenv("DEX_FOO_USER_PASSWORD", "$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy")
	// For os.ExpandEnv ($VAR -> value_of_VAR):
	os.Setenv("DEX_FOO_POSTGRES_HOST", "10.0.0.1")
	os.Setenv("DEX_FOO_POSTGRES_PASSWORD", `psql"test\pass`)
	os.Setenv("DEX_FOO_OIDC_CLIENT_SECRET", `abc"def\ghi`)
	if dexExpandEnv != "UNSET" {
		os.Setenv("DEX_EXPAND_ENV", dexExpandEnv)
	} else {
		os.Unsetenv("DEX_EXPAND_ENV")
	}

	rawConfig := []byte(`
issuer: http://127.0.0.1:5556/dex
storage:
  type: postgres
  config:
    # Env variables are expanded in raw YAML source.
    # Single quotes work fine, as long as the env variable doesn't contain any.
    host: '$DEX_FOO_POSTGRES_HOST'
    password: '$DEX_FOO_POSTGRES_PASSWORD'
    port: 65432
    maxOpenConns: 5
    maxIdleConns: 3
    connMaxLifetime: 30
    connectionTimeout: 3
web:
  http: 127.0.0.1:5556

frontend:
  dir: ./web
  extra:
    foo: bar

staticClients:
- id: example-app
  redirectURIs:
  - 'http://127.0.0.1:5555/callback'
  name: 'Example App'
  secret: ZXhhbXBsZS1hcHAtc2VjcmV0

oauth2:
  alwaysShowLoginScreen: true

connectors:
- type: mockCallback
  id: mock
  name: Example
- type: oidc
  id: google
  name: Google
  config:
    issuer: https://accounts.google.com
    clientID: foo
    # Env variables are expanded in raw YAML source.
    # Single quotes work fine, as long as the env variable doesn't contain any.
    clientSecret: '$DEX_FOO_OIDC_CLIENT_SECRET'
    redirectURI: http://127.0.0.1:5556/dex/callback/google

enablePasswordDB: true
staticPasswords:
- email: "admin@example.com"
  # bcrypt hash of the string "password"
  hash: "$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"
  username: "admin"
  userID: "08a8684b-db88-4b73-90a9-3cd1661f5466"
- email: "foo@example.com"
  hashFromEnv: "DEX_FOO_USER_PASSWORD"
  username: "foo"
  userID: "41331323-6f44-45e6-b3b9-2c4b60c02be5"

expiry:
  signingKeys: "7h"
  idTokens: "25h"
  authRequests: "25h"

logger:
  level: "debug"
  format: "json"
`)

	// This is not a valid hostname. It's only used to check whether os.ExpandEnv was applied or not.
	wantPostgresHost := "$DEX_FOO_POSTGRES_HOST"
	wantPostgresPassword := "$DEX_FOO_POSTGRES_PASSWORD"
	wantOidcClientSecret := "$DEX_FOO_OIDC_CLIENT_SECRET"
	if wantExpandEnv {
		wantPostgresHost = "10.0.0.1"
		wantPostgresPassword = `psql"test\pass`
		wantOidcClientSecret = `abc"def\ghi`
	}

	want := Config{
		Issuer: "http://127.0.0.1:5556/dex",
		Storage: Storage{
			Type: "postgres",
			Config: &sql.Postgres{
				NetworkDB: sql.NetworkDB{
					Host:              wantPostgresHost,
					Password:          wantPostgresPassword,
					Port:              65432,
					MaxOpenConns:      5,
					MaxIdleConns:      3,
					ConnMaxLifetime:   30,
					ConnectionTimeout: 3,
				},
			},
		},
		Web: Web{
			HTTP: "127.0.0.1:5556",
		},
		Frontend: server.WebConfig{
			Dir: "./web",
			Extra: map[string]string{
				"foo": "bar",
			},
		},
		StaticClients: []staticClient{
			{Client: storage.Client{
				ID:     "example-app",
				Secret: "ZXhhbXBsZS1hcHAtc2VjcmV0",
				Name:   "Example App",
				RedirectURIs: []string{
					"http://127.0.0.1:5555/callback",
				},
			}},
		},
		OAuth2: OAuth2{
			AlwaysShowLoginScreen: true,
		},
		StaticConnectors: []Connector{
			{
				Type:   "mockCallback",
				ID:     "mock",
				Name:   "Example",
				Config: &mock.CallbackConfig{},
			},
			{
				Type: "oidc",
				ID:   "google",
				Name: "Google",
				Config: &oidc.Config{
					Issuer:       "https://accounts.google.com",
					ClientID:     "foo",
					ClientSecret: wantOidcClientSecret,
					RedirectURI:  "http://127.0.0.1:5556/dex/callback/google",
				},
			},
		},
		EnablePasswordDB: true,
		StaticPasswords: []password{
			{
				Email:    "admin@example.com",
				Hash:     []byte("$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"),
				Username: "admin",
				UserID:   "08a8684b-db88-4b73-90a9-3cd1661f5466",
			},
			{
				Email:    "foo@example.com",
				Hash:     []byte("$2a$10$33EMT0cVYVlPy6WAMCLsceLYjWhuHpbz5yuZxu/GAFj03J9Lytjuy"),
				Username: "foo",
				UserID:   "41331323-6f44-45e6-b3b9-2c4b60c02be5",
			},
		},
		Expiry: Expiry{
			SigningKeys:  "7h",
			IDTokens:     "25h",
			AuthRequests: "25h",
		},
		Logger: Logger{
			Level:  slog.LevelDebug,
			Format: "json",
		},
	}

	var c Config
	if err := yaml.Unmarshal(rawConfig, &c); err != nil {
		t.Fatalf("failed to decode config: %v", err)
	}

	if diff := pretty.Compare(c, want); diff != "" {
		t.Errorf("got!=want: %s", diff)
	}
}

func TestSignerConfigUnmarshal(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantErr     bool
		errContains string
		check       func(*Config) error
	}{
		{
			name: "local signer with rotation period",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: local
  config:
    keysRotationPeriod: 6h
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				if c.Signer.Type != "local" {
					t.Errorf("expected signer type 'local', got %q", c.Signer.Type)
				}
				if localConfig, ok := c.Signer.Config.(*signer.LocalConfig); !ok {
					t.Error("expected LocalConfig")
				} else {
					if localConfig.KeysRotationPeriod != "6h" {
						t.Errorf("expected keys rotation period '6h', got %q", localConfig.KeysRotationPeriod)
					}
					if localConfig.Algorithm != jose.RS256 {
						t.Errorf("expected default algorithm 'RS256', got %q", localConfig.Algorithm)
					}
				}
				return nil
			},
		},
		{
			name: "local signer with ES256 algorithm",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: local
  config:
    keysRotationPeriod: 6h
    algorithm: ES256
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				localConfig, ok := c.Signer.Config.(*signer.LocalConfig)
				if !ok {
					t.Error("expected LocalConfig")
					return nil
				}
				if localConfig.Algorithm != jose.ES256 {
					t.Errorf("expected algorithm 'ES256', got %q", localConfig.Algorithm)
				}
				return nil
			},
		},
		{
			name: "local signer with ML-DSA-65 algorithm",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: local
  config:
    keysRotationPeriod: 6h
    algorithm: ML-DSA-65
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				localConfig, ok := c.Signer.Config.(*signer.LocalConfig)
				if !ok {
					t.Error("expected LocalConfig")
					return nil
				}
				if localConfig.Algorithm != jose.MLDSA65 {
					t.Errorf("expected algorithm 'ML-DSA-65', got %q", localConfig.Algorithm)
				}
				return nil
			},
		},
		{
			name: "local signer with invalid algorithm",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: local
  config:
    keysRotationPeriod: 6h
    algorithm: PS256
enablePasswordDB: true
`,
			wantErr:     true,
			errContains: `parse signer config: unsupported local signer algorithm "PS256"`,
		},
		{
			name: "local signer without config",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: local
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				localConfig, ok := c.Signer.Config.(*signer.LocalConfig)
				if !ok {
					t.Error("expected LocalConfig")
					return nil
				}
				if localConfig.Algorithm != jose.RS256 {
					t.Errorf("expected default algorithm 'RS256', got %q", localConfig.Algorithm)
				}
				return nil
			},
		},
		{
			name: "vault signer",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
signer:
  type: vault
  config:
    addr: http://localhost:8200
    token: test-token
    keyName: test-key
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				if c.Signer.Type != "vault" {
					t.Errorf("expected signer type 'vault', got %q", c.Signer.Type)
				}
				if vaultConfig, ok := c.Signer.Config.(*signer.VaultConfig); !ok {
					t.Error("expected VaultConfig")
				} else {
					if vaultConfig.Addr != "http://localhost:8200" {
						t.Errorf("expected addr 'http://localhost:8200', got %q", vaultConfig.Addr)
					}
					if vaultConfig.Token != "test-token" {
						t.Errorf("expected token 'test-token', got %q", vaultConfig.Token)
					}
					if vaultConfig.KeyName != "test-key" {
						t.Errorf("expected keyName 'test-key', got %q", vaultConfig.KeyName)
					}
				}
				return nil
			},
		},
		{
			name: "default to local when no signer specified",
			config: `
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 0.0.0.0:5556
enablePasswordDB: true
`,
			wantErr: false,
			check: func(c *Config) error {
				if c.Signer.Type != "" {
					t.Errorf("expected signer type '', got %q", c.Signer.Type)
				}
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Config
			data, err := yaml.YAMLToJSON([]byte(tt.config))
			if err != nil {
				t.Fatalf("failed to convert yaml to json: %v", err)
			}

			err = json.Unmarshal(data, &c)
			if (err != nil) != tt.wantErr {
				t.Errorf("Unmarshal() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.errContains != "" && (err == nil || !strings.Contains(err.Error(), tt.errContains)) {
				t.Errorf("Unmarshal() error = %v, want substring %q", err, tt.errContains)
				return
			}

			if err == nil && tt.check != nil {
				if err := tt.check(&c); err != nil {
					t.Errorf("check failed: %v", err)
				}
			}
		})
	}
}

func TestToStorageConnectorCarriesExpiry(t *testing.T) {
	expiry := &storage.ConnectorExpiry{
		IDTokens: "15m",
		RefreshTokens: &storage.ConnectorRefreshExpiry{
			DisableRotation:   boolPtr(true),
			AbsoluteLifetime:  "24h",
			ValidIfNotUsedFor: "1h",
			ReuseInterval:     "3s",
		},
	}
	sc, err := ToStorageConnector(Connector{ID: "c1", Type: "mockCallback", Name: "c1", Expiry: expiry})
	require.NoError(t, err)
	require.Equal(t, expiry, sc.Expiry)

	sc, err = ToStorageConnector(Connector{ID: "c1", Type: "mockCallback", Name: "c1"})
	require.NoError(t, err)
	require.Nil(t, sc.Expiry)
}

func TestDelegationConfig(t *testing.T) {
	rawConfig := []byte(`
issuer: http://127.0.0.1:5556/dex
storage:
  type: memory
web:
  http: 127.0.0.1:5556
oauth2:
  tokenExchange:
    delegation:
      - clientID: gateway
        actorConnectors: [agent-runtime]
        allowedAudiences: [backend-api]
        allowedScopes: [tools:read]
connectors:
- type: mockCallback
  id: agent-runtime
  name: Agent runtime
  grantTypes:
  - "urn:ietf:params:oauth:grant-type:token-exchange"
`)
	var c Config
	require.NoError(t, yaml.Unmarshal(rawConfig, &c))
	require.Equal(t, []DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"agent-runtime"}, AllowedAudiences: []string{"backend-api"}, AllowedScopes: []string{"tools:read"}}}, c.OAuth2.TokenExchange.Delegation)
	require.NoError(t, c.Validate())

	tests := []struct {
		name     string
		policies []DelegationPolicy
		wantErr  string
	}{
		{"no client", []DelegationPolicy{{ActorConnectors: []string{"agent-runtime"}}}, "entry without clientID"},
		{"duplicate client", []DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"agent-runtime"}}, {ClientID: "gateway", ActorConnectors: []string{"agent-runtime"}}}, `client "gateway" listed twice`},
		{"no actor connectors", []DelegationPolicy{{ClientID: "gateway"}}, "actorConnectors is empty"},
		{"unknown actor connector", []DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"missing"}}}, `actor connector "missing" is not a configured connector`},
		{"cross-client scope", []DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"agent-runtime"}, AllowedScopes: []string{"audience:server:client_id:backend-api"}}}, `allowedScopes may not contain "audience:server:client_id:backend-api"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			invalid := c
			invalid.OAuth2.TokenExchange.Delegation = tc.policies
			err := invalid.Validate()
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("connectors from storage only", func(t *testing.T) {
		unchecked := c
		unchecked.StaticConnectors = nil
		unchecked.OAuth2.TokenExchange.Delegation = []DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"anything"}}}
		require.NoError(t, unchecked.Validate())
	})
}
