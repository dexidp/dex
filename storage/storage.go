package storage

import (
	"context"
	"crypto"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/go-jose/go-jose/v4"

	"github.com/dexidp/dex/server/oauth2"
)

var (
	// ErrNotFound is the error returned by storages if a resource cannot be found.
	ErrNotFound = errors.New("not found")

	// ErrAlreadyExists is the error returned by storages if a resource ID is taken during a create.
	ErrAlreadyExists = errors.New("ID already exists")
)

// Kubernetes only allows lower case letters for names.
//
// TODO(ericchiang): refactor ID creation onto the storage.
var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567")

// Valid characters for user codes
const validUserCharacters = "BCDFGHJKLMNPQRSTVWXZ"

// NewDeviceCode returns a 32 char alphanumeric cryptographically secure string
func NewDeviceCode() string {
	return newSecureID(32)
}

// NewID returns a random string which can be used as an ID for objects.
func NewID() string {
	return newSecureID(16)
}

func newSecureID(len int) string {
	buff := make([]byte, len) // random ID.
	if _, err := io.ReadFull(rand.Reader, buff); err != nil {
		panic(err)
	}
	// Avoid the identifier to begin with number and trim padding
	return string(buff[0]%26+'a') + strings.TrimRight(encoding.EncodeToString(buff[1:]), "=")
}

// NewHMACKey returns a random key which can be used in the computation of an HMAC
func NewHMACKey(h crypto.Hash) []byte {
	return []byte(newSecureID(h.Size()))
}

// GCResult returns the number of objects deleted by garbage collection.
type GCResult struct {
	AuthRequests   int64
	AuthCodes      int64
	DeviceRequests int64
	DeviceTokens   int64
	AuthSessions   int64

	// Due is when the GCDueCount-th of the auth requests left after the
	// collection expires, or zero when fewer are left. The server runs the next
	// collection by then, so that expired auth requests do not pile up between
	// collections.
	Due time.Time
}

// GCDueCount is how many live auth requests GCResult.Due waits for.
const GCDueCount = 300

// GCDue returns GCResult.Due for the expiries of the live auth requests: the
// GCDueCount-th earliest of them, or zero when there are fewer. It sorts
// expiries in place.
func GCDue(expiries []time.Time) time.Time {
	if len(expiries) < GCDueCount {
		return time.Time{}
	}
	slices.SortFunc(expiries, time.Time.Compare)
	return expiries[GCDueCount-1]
}

// IsEmpty returns whether the garbage collection result is empty or not.
func (g *GCResult) IsEmpty() bool {
	return g.AuthRequests == 0 &&
		g.AuthCodes == 0 &&
		g.DeviceRequests == 0 &&
		g.DeviceTokens == 0 &&
		g.AuthSessions == 0
}

// Storage is the storage interface used by the server. Implementations are
// required to be able to perform atomic compare-and-swap updates and either
// support timezones or standardize on UTC.
type Storage interface {
	Close() error

	// TODO(ericchiang): Let the storages set the IDs of these objects.
	CreateAuthRequest(ctx context.Context, a AuthRequest) error
	CreateClient(ctx context.Context, c Client) error
	CreateAuthCode(ctx context.Context, c AuthCode) error
	CreateRefresh(ctx context.Context, r RefreshToken) error
	CreatePassword(ctx context.Context, p Password) error
	CreateOfflineSessions(ctx context.Context, s OfflineSessions) error
	CreateUserIdentity(ctx context.Context, u UserIdentity) error
	CreateAuthSession(ctx context.Context, s AuthSession) error
	CreateConnector(ctx context.Context, c Connector) error
	CreateDeviceRequest(ctx context.Context, d DeviceRequest) error
	CreateDeviceToken(ctx context.Context, d DeviceToken) error

	// TODO(ericchiang): return (T, bool, error) so we can indicate not found
	// requests that way instead of using ErrNotFound.
	GetAuthRequest(ctx context.Context, id string) (AuthRequest, error)
	GetAuthCode(ctx context.Context, id string) (AuthCode, error)
	GetClient(ctx context.Context, id string) (Client, error)
	GetKeys(ctx context.Context) (Keys, error)
	GetRefresh(ctx context.Context, id string) (RefreshToken, error)
	GetPassword(ctx context.Context, email string) (Password, error)
	GetOfflineSessions(ctx context.Context, userID string, connID string) (OfflineSessions, error)
	GetUserIdentity(ctx context.Context, userID, connectorID string) (UserIdentity, error)
	GetAuthSession(ctx context.Context, id string) (AuthSession, error)
	GetConnector(ctx context.Context, id string) (Connector, error)
	GetDeviceRequest(ctx context.Context, userCode string) (DeviceRequest, error)
	GetDeviceToken(ctx context.Context, deviceCode string) (DeviceToken, error)

	ListClients(ctx context.Context) ([]Client, error)
	ListRefreshTokens(ctx context.Context) ([]RefreshToken, error)
	ListPasswords(ctx context.Context) ([]Password, error)
	ListConnectors(ctx context.Context) ([]Connector, error)
	ListUserIdentities(ctx context.Context) ([]UserIdentity, error)
	ListAuthSessions(ctx context.Context) ([]AuthSession, error)

	// Delete methods MUST be atomic.
	DeleteAuthRequest(ctx context.Context, id string) error
	DeleteAuthCode(ctx context.Context, code string) error
	DeleteDeviceToken(ctx context.Context, deviceCode string) error
	DeleteClient(ctx context.Context, id string) error
	DeleteRefresh(ctx context.Context, id string) error
	DeletePassword(ctx context.Context, email string) error
	DeleteOfflineSessions(ctx context.Context, userID string, connID string) error
	DeleteUserIdentity(ctx context.Context, userID, connectorID string) error
	DeleteAuthSession(ctx context.Context, id string) error
	DeleteConnector(ctx context.Context, id string) error

	// Update methods take a function for updating an object then performs that update within
	// a transaction. "updater" functions may be called multiple times by a single update call.
	//
	// Because new fields may be added to resources, updaters should only modify existing
	// fields on the old object rather then creating new structs. For example:
	//
	//		updater := func(old storage.Client) (storage.Client, error) {
	//			old.Secret = newSecret
	//			return old, nil
	//		}
	//		if err := s.UpdateClient(clientID, updater); err != nil {
	//			// update failed, handle error
	//		}
	//
	UpdateClient(ctx context.Context, id string, updater func(old Client) (Client, error)) error
	UpdateKeys(ctx context.Context, updater func(old Keys) (Keys, error)) error
	UpdateAuthRequest(ctx context.Context, id string, updater func(a AuthRequest) (AuthRequest, error)) error
	UpdateRefreshToken(ctx context.Context, id string, updater func(r RefreshToken) (RefreshToken, error)) error
	UpdatePassword(ctx context.Context, email string, updater func(p Password) (Password, error)) error
	UpdateOfflineSessions(ctx context.Context, userID string, connID string, updater func(s OfflineSessions) (OfflineSessions, error)) error
	UpdateUserIdentity(ctx context.Context, userID, connectorID string, updater func(u UserIdentity) (UserIdentity, error)) error
	UpdateAuthSession(ctx context.Context, id string, updater func(s AuthSession) (AuthSession, error)) error
	UpdateConnector(ctx context.Context, id string, updater func(c Connector) (Connector, error)) error
	UpdateDeviceToken(ctx context.Context, deviceCode string, updater func(t DeviceToken) (DeviceToken, error)) error

	// GarbageCollect deletes all expired AuthCodes,
	// AuthRequests, DeviceRequests, and DeviceTokens.
	GarbageCollect(ctx context.Context, now time.Time) (GCResult, error)
}

// Client represents an OAuth2 client.
//
// For further reading see:
//   - Trusted peers: https://developers.google.com/identity/protocols/CrossClientAuth
//   - Public clients: https://developers.google.com/api-client-library/python/auth/installed-app
type Client struct {
	// Client ID and secret used to identify the client.
	ID        string `json:"id"`
	IDEnv     string `json:"idEnv"`
	Secret    string `json:"secret"`
	SecretEnv string `json:"secretEnv"`

	// A registered set of redirect URIs. When redirecting from dex to the client, the URI
	// requested to redirect to MUST match one of these values, unless the client is "public".
	RedirectURIs []string `json:"redirectURIs"`

	// PostLogoutRedirectURIs is a registered set of URIs that the client can redirect to
	// after logout. Per OIDC RP-Initiated Logout Section 2, the post_logout_redirect_uri
	// parameter MUST match one of these values.
	PostLogoutRedirectURIs []string `json:"postLogoutRedirectURIs"`

	// BackchannelLogoutURI is where dex POSTs a logout token when the user's session
	// ends, per OIDC Back-Channel Logout 1.0. Empty means the client does not
	// participate: it simply will not be told, and its own session outlives dex's.
	BackchannelLogoutURI string `json:"backchannelLogoutURI"`

	// InitiateLoginURI is where the client starts a login that a SAML provider asked for (OIDC Core 1.0 Section 4).
	InitiateLoginURI string `json:"initiateLoginURI"`

	// RefreshTokenLifetime says whether this client's refresh tokens outlive the
	// session that issued them. See the constants below; empty means Standalone.
	RefreshTokenLifetime string `json:"refreshTokenLifetime"`

	// TrustedPeers are a list of peers which can issue tokens on this client's behalf using
	// the dynamic "oauth2:server:client_id:(client_id)" scope. If a peer makes such a request,
	// this client's ID will appear as the ID Token's audience.
	//
	// Clients inherently trust themselves.
	TrustedPeers []string `json:"trustedPeers"`

	// Public clients must use either use a redirectURL 127.0.0.1:X or "urn:ietf:wg:oauth:2.0:oob"
	Public bool `json:"public"`

	// Name and LogoURL used when displaying this client to the end user.
	Name    string `json:"name"`
	LogoURL string `json:"logoURL"`

	// AllowedConnectors is a list of connector IDs that the client is allowed to use for authentication.
	// If empty, all connectors are allowed.
	AllowedConnectors []string `json:"allowedConnectors"`

	// GrantTypes restricts the grants this client may use. Empty permits any
	// grant enabled by the server.
	GrantTypes []string `json:"grantTypes,omitempty"`

	// DefaultScopes are the missing scopes Dex adds on /auth for code, implicit,
	// hybrid, and the device flow's browser step. Token-endpoint grants (password,
	// client_credentials, token exchange, and refresh) use their own scope rules.
	DefaultScopes []string `json:"defaultScopes"`

	// MFAChain is an ordered list of MFA authenticator IDs that a user must complete
	// during login. Empty means no MFA required.
	MFAChain []string `json:"mfaChain"`

	// SSOSharedWith defines which other clients can reuse this client's authentication session.
	// When a user is authenticated for this client, clients listed here can skip authentication.
	// Special value "*" means share with all clients (Keycloak-like realm-wide SSO).
	// nil means use ssoSharedWithDefault from sessions config.
	// Empty slice [] means explicitly share with no one.
	SSOSharedWith []string `json:"ssoSharedWith" yaml:"ssoSharedWith"`

	// ClientCredentialsClaims holds identity claims used when issuing tokens via the
	// client_credentials grant. Kept separate from core Client fields to avoid mixing
	// application identity (ID, secret, redirect URIs) with user-like identity attributes.
	ClientCredentialsClaims *ClientCredentialsClaims `json:"clientCredentialsClaims,omitempty"`
}

// Refresh token lifetimes, the values Client.RefreshTokenLifetime accepts.
const (
	// RefreshTokenLifetimeStandalone, the default, lets a refresh token live out its
	// configured expiry whatever happens to the session that issued it. This is what
	// keeps a kubectl credential working after the user signs out of a web app.
	RefreshTokenLifetimeStandalone = "standalone"

	// RefreshTokenLifetimeSession ends the token with that session: redeeming it then
	// fails and deletes it. For clients that are a browser session and nothing else,
	// such as an authenticating proxy, where a token outliving the session is a way
	// back in after logout. Dex requires offline_access for every refresh token, so
	// nothing in the request tells the two apart — the client has to say so.
	RefreshTokenLifetimeSession = "session"
)

// ValidateRefreshTokenLifetime rejects unknown values, so that a typo fails at
// configuration time instead of silently leaving the tokens standalone.
func ValidateRefreshTokenLifetime(lifetime string) error {
	switch lifetime {
	case "", RefreshTokenLifetimeStandalone, RefreshTokenLifetimeSession:
		return nil
	default:
		return fmt.Errorf("invalid refresh token lifetime %q: want %q or %q",
			lifetime, RefreshTokenLifetimeStandalone, RefreshTokenLifetimeSession)
	}
}

// ValidateInitiateLoginURI requires https, as OIDC Dynamic Client Registration 1.0 does, except on a loopback host.
func ValidateInitiateLoginURI(uri string) error {
	if uri == "" {
		return nil
	}
	u, err := url.Parse(uri)
	if err == nil {
		_, err = url.ParseQuery(u.RawQuery)
	}
	if err != nil {
		return fmt.Errorf("invalid initiate login URI: %w", err)
	}
	host := u.Hostname()
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	if host == "" || u.User != nil || strings.Contains(uri, "#") || (u.Scheme != "https" && (u.Scheme != "http" || !loopback)) {
		return fmt.Errorf("invalid initiate login URI %q: want an absolute https URI without user info and fragment, or http for a loopback host", uri)
	}
	return nil
}

// RefreshBoundToSession reports whether this client's refresh tokens end with the
// browser session that issued them.
func (c Client) RefreshBoundToSession() bool {
	return c.RefreshTokenLifetime == RefreshTokenLifetimeSession
}

// AllowsGrantType reports whether the client's grant restrictions permit grantType.
func (c Client) AllowsGrantType(grantType string) bool {
	return oauth2.GrantTypeAllowed(c.GrantTypes, grantType)
}

// ValidateGrantTypes rejects grant names the server cannot enforce.
func ValidateGrantTypes(grantTypes []string) error {
	for _, grantType := range grantTypes {
		if !oauth2.ClientGrantTypes[grantType] {
			return fmt.Errorf("unknown grant type %q", grantType)
		}
	}
	return nil
}

// ValidateDefaultScopes accepts only the standard scopes supported by /auth.
// Clients must request cross-client audience scopes explicitly.
func ValidateDefaultScopes(scopes []string) error {
	const crossClientPrefix = "audience:server:client_id:"
	for _, scope := range scopes {
		if scope == "" || strings.ContainsFunc(scope, unicode.IsSpace) {
			return fmt.Errorf("invalid default scope %q: expected a non-empty scope without whitespace", scope)
		}
		// Keep these values in sync with the standard scopes in server/tokens.
		switch scope {
		case "openid", "offline_access", "email", "profile", "groups", "federated:id":
		default:
			if strings.HasPrefix(scope, crossClientPrefix) {
				return fmt.Errorf("invalid default scope %q: cross-client audience scopes must be requested explicitly", scope)
			}
			return fmt.Errorf("invalid default scope %q: unsupported authorization scope", scope)
		}
	}
	return nil
}

// ClientCredentialsClaims contains claims that are included in tokens issued via
// the client_credentials grant. This is scoped to client_credentials to keep the
// Client struct focused on application-level concerns.
type ClientCredentialsClaims struct {
	Groups []string `json:"groups,omitempty"`
}

// Claims represents the ID Token claims supported by the server.
type Claims struct {
	UserID            string
	Username          string
	PreferredUsername string
	Email             string
	EmailVerified     bool

	Groups []string
}

// PKCE is a container for the data needed to perform Proof Key for Code Exchange (RFC 7636) auth flow
type PKCE struct {
	CodeChallenge       string
	CodeChallengeMethod string
}

// AuthRequest represents a OAuth2 client authorization request. It holds the state
// of a single auth flow up to the point that the user authorizes the client.
type AuthRequest struct {
	// ID used to identify the authorization request.
	ID string

	// ID of the client requesting authorization from a user.
	ClientID string

	// Values parsed from the initial request. These describe the resources the client is
	// requesting as well as values describing the form of the response.
	ResponseTypes []string
	Scopes        []string
	RedirectURI   string
	Nonce         string
	State         string

	// The client has indicated that the end user must be shown an approval prompt
	// on all requests. The server cannot cache their initial action for subsequent
	// attempts.
	ForceApprovalPrompt bool

	// OIDC prompt parameter. Controls authentication and consent UI behavior.
	// Values: "none", "login", "consent", "select_account".
	Prompt string

	// MaxAge is the OIDC max_age parameter — maximum allowable elapsed time
	// in seconds since the user last actively authenticated.
	// -1 means not specified.
	MaxAge int

	// AuthTime is when the user last actively authenticated (entered credentials).
	// Set during finalizeLogin (= now) or trySessionLogin (= UserIdentity.LastLogin).
	// Used in ID token as "auth_time" claim.
	AuthTime time.Time

	Expiry time.Time

	// Has the user proved their identity through a backing identity provider?
	//
	// If false, the following fields are invalid.
	LoggedIn bool

	// The identity of the end user. Generally nil until the user authenticates
	// with a backend.
	Claims Claims

	// The connector used to login the user and any data the connector wishes to persists.
	// Set when the user authenticates.
	ConnectorID   string
	ConnectorData []byte

	// PKCE CodeChallenge and CodeChallengeMethod
	PKCE PKCE

	// HMACKey is used when generating an AuthRequest-specific HMAC
	HMACKey []byte

	// MFAValidated is set to true if the user has completed multi-factor authentication.
	MFAValidated bool

	// WebAuthnSessionData stores temporary WebAuthn ceremony data (challenge, etc.)
	// between Begin and Finish calls. JSON-encoded webauthn.SessionData.
	WebAuthnSessionData []byte
}

// AuthCode represents a code which can be exchanged for an OAuth2 token response.
//
// This value is created once an end user has authorized a client, the server has
// redirect the end user back to the client, but the client hasn't exchanged the
// code for an access_token and id_token.
type AuthCode struct {
	// Actual string returned as the "code" value.
	ID string

	// The client this code value is valid for. When exchanging the code for a
	// token response, the client must use its client_secret to authenticate.
	ClientID string

	// As part of the OAuth2 spec when a client makes a token request it MUST
	// present the same redirect_uri as the initial redirect. This values is saved
	// to make this check.
	//
	// https://tools.ietf.org/html/rfc6749#section-4.1.3
	RedirectURI string

	// If provided by the client in the initial request, the provider MUST create
	// a ID Token with this nonce in the JWT payload.
	Nonce string

	// Scopes authorized by the end user for the client.
	Scopes []string

	// Authentication data provided by an upstream source.
	ConnectorID   string
	ConnectorData []byte
	Claims        Claims

	Expiry time.Time

	// SessionID is the browser session this code was issued from, carried into the
	// tokens as their "sid" claim. Empty when sessions are off, or when the flow
	// had no browser session behind it.
	SessionID string

	// AuthTime is when the user last actively authenticated.
	// Carried over from AuthRequest to include in ID tokens.
	AuthTime time.Time

	// PKCE CodeChallenge and CodeChallengeMethod
	PKCE PKCE
}

// RefreshRotation coordinates a single connector refresh across replicas.
// A ready result belongs to a caller that disconnected before publication.
type RefreshRotation struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
	Ready     bool      `json:"ready,omitempty"`
}

// RefreshToken is an OAuth2 refresh token which allows a client to request new
// tokens on the end user's behalf.
type RefreshToken struct {
	ID string

	// A single token that's rotated every time the refresh token is refreshed.
	//
	// May be empty.
	Token         string
	ObsoleteToken string
	Rotation      *RefreshRotation

	CreatedAt time.Time
	LastUsed  time.Time

	// Client this refresh token is valid for.
	ClientID string

	// Authentication data provided by an upstream source.
	ConnectorID   string
	ConnectorData []byte
	Claims        Claims

	// Scopes present in the initial request. Refresh requests may specify a set
	// of scopes different from the initial request when refreshing a token,
	// however those scopes must be encompassed by this set.
	Scopes []string

	// Nonce value supplied during the initial redirect. This is required to be part
	// of the claims of any future id_token generated by the client.
	Nonce string
}

// RefreshTokenRef is a reference object that contains metadata about refresh tokens.
type RefreshTokenRef struct {
	ID string

	// Client the refresh token is valid for.
	ClientID string

	CreatedAt time.Time
	LastUsed  time.Time

	// SessionID is the browser session this token was issued under, empty for
	// tokens from flows that never touched a browser. It records origin, not
	// lifetime: the token outlives the session, but a token that was never part of
	// one must not start claiming a session on refresh.
	SessionID string
}

// MFASecret stores the enrollment state and secret for an MFA authenticator.
// Note: Secret is stored without encryption. Encrypting secrets at rest is the
// responsibility of the storage backend (e.g., encrypted etcd, disk encryption).
type MFASecret struct {
	AuthenticatorID string    `json:"authenticatorID"`
	Type            string    `json:"type"`
	Secret          string    `json:"secret"`
	Confirmed       bool      `json:"confirmed"`
	CreatedAt       time.Time `json:"createdAt"`

	// LastUsedCounter is the TOTP time-step counter of the most recently accepted
	// code. Codes whose counter is <= this value are rejected to make each code
	// single-use (replay protection). Zero means no code has been accepted yet.
	LastUsedCounter int64 `json:"lastUsedCounter,omitempty"`
}

// WebAuthnCredential stores a registered WebAuthn credential for a user.
type WebAuthnCredential struct {
	CredentialID    []byte    `json:"credentialID"`
	PublicKey       []byte    `json:"publicKey"`
	AttestationType string    `json:"attestationType"`
	AAGUID          []byte    `json:"aaguid"`
	SignCount       uint32    `json:"signCount"`
	CloneWarning    bool      `json:"cloneWarning"`
	Transport       []string  `json:"transport"`
	BackupEligible  bool      `json:"backupEligible"`
	BackupState     bool      `json:"backupState"`
	DisplayName     string    `json:"displayName"`
	CreatedAt       time.Time `json:"createdAt"`
}

// UserIdentity represents persistent per-user identity data.
type UserIdentity struct {
	UserID              string
	ConnectorID         string
	Claims              Claims
	Consents            map[string][]string             // clientID -> approved scopes
	MFASecrets          map[string]*MFASecret           // authenticatorID -> secret
	WebAuthnCredentials map[string][]WebAuthnCredential // authenticatorID -> credentials
	CreatedAt           time.Time
	LastLogin           time.Time
	BlockedUntil        time.Time
}

// ClientAuthState represents authentication state for a specific client within an auth session.
type ClientAuthState struct {
	AuthenticatedAt   time.Time
	LastActivity      time.Time
	LastTokenIssuedAt time.Time

	// ViaSSO is true when this state was derived from another client's session
	// via ssoSharedWith rather than a direct authentication. SSO-derived states
	// are not eligible as SSO sources themselves, which keeps sharing
	// unidirectional and prevents transitive A->B->C chains.
	ViaSSO bool
}

// LogoutState holds RP parameters saved in the auth session during logout.
// These are written before the upstream logout redirect and read back in the callback.
type LogoutState struct {
	PostLogoutRedirectURI string
	State                 string // RP's opaque state parameter
	ClientID              string
	ConnectorID           string

	// ConnectorState is opaque bytes returned by
	// StatefulLogoutCallbackConnector.LogoutURLWithState and handed back to
	// HandleLogoutCallbackWithState. The SAML connector keeps the outgoing
	// LogoutRequest ID and Dex's callback URL in it, so it can validate
	// InResponseTo and Destination against server-side values, and a captured
	// LogoutResponse cannot be replayed. Nil for connectors that don't need
	// correlation state.
	ConnectorState []byte
}

// AuthSession is one signed-in browser: a user, the connector they authenticated
// with, and the clients they have reached since.
//
// A session belongs to the browser holding its cookie and to no other. Dex does not
// identify devices — it cannot, since a user agent string and an IP address are both
// forgeable and both change under a user who has not moved — so the cookie is the
// device: a browser presenting one continues that session, and a browser without one
// starts another. Signing in from a phone therefore leaves the laptop's session
// alone, and signing out of the phone ends only the phone's.
type AuthSession struct {
	// ID identifies the session. It is random, it is what the cookie names, and it
	// is published as the "sid" claim in tokens and logout tokens.
	ID string

	// Secret proves the bearer of the cookie is the browser this session was issued
	// to. It is compared in constant time and never leaves dex except in that
	// cookie — ID alone cannot be trusted, precisely because dex publishes it.
	Secret string

	UserID       string
	ConnectorID  string
	ClientStates map[string]*ClientAuthState // clientID -> auth state

	// ConnectorData is what the connector that established this browser session
	// returned from LogoutSessionData, and nothing else of the login's connector
	// data. Stateful logout connectors use it to build an upstream logout request
	// for this exact session. It is empty for connectors without upstream logout.
	ConnectorData []byte

	CreatedAt    time.Time
	LastActivity time.Time

	// IPAddress and UserAgent are the last seen, refreshed at every authentication.
	// A session outlives the network and the browser build it started on, so the
	// values recorded at creation would describe a device that no longer exists.
	IPAddress string
	UserAgent string

	// AbsoluteExpiry is CreatedAt + AbsoluteLifetime, set once at creation.
	AbsoluteExpiry time.Time
	// IdleExpiry is LastActivity + ValidIfNotUsedFor, updated on every activity.
	IdleExpiry time.Time

	// LogoutState is set during RP-Initiated Logout before redirecting to the
	// upstream provider. The callback handler reads it back to complete the flow.
	// Nil when no logout is in progress.
	LogoutState *LogoutState
}

// OfflineSessions objects are sessions pertaining to users with refresh tokens.
type OfflineSessions struct {
	// UserID of an end user who has logged into the server.
	UserID string

	// The ID of the connector used to login the user.
	ConnID string

	// Refresh is a hash table of refresh token reference objects
	// indexed by the ClientID of the refresh token.
	Refresh map[string]*RefreshTokenRef

	// Authentication data provided by an upstream source.
	ConnectorData []byte
}

// Password is an email to password mapping managed by the storage.
type Password struct {
	// Email and identifying name of the password. Emails are assumed to be valid and
	// determining that an end-user controls the address is left to an outside application.
	//
	// Emails are case insensitive and should be standardized by the storage.
	//
	// Storages that don't support an extended character set for IDs, such as '.' and '@'
	// (cough cough, kubernetes), must map this value appropriately.
	Email string `json:"email"`

	// Bcrypt encoded hash of the password. This package enforces a min cost value of 10
	Hash []byte `json:"hash"`

	// Bcrypt encoded hash of the password set in environment variable of this name.
	HashFromEnv string `json:"hashFromEnv"`

	// Optional username to display. NOT used during login.
	Username string `json:"username"`

	// Optional full name for OIDC "name" claim.
	// Defaults to Username when empty.
	Name string `json:"name"`

	// Optional preferred username for OIDC "preferred_username" claim.
	PreferredUsername string `json:"preferredUsername"`

	// Optional value for OIDC "email_verified" claim.
	// Defaults to true for backwards compatibility when nil.
	EmailVerified *bool `json:"emailVerified,omitempty"`

	// Randomly generated user ID. This is NOT the primary ID of the Password object.
	UserID string `json:"userID"`

	// Groups assigned to the user
	Groups []string `json:"groups"`
}

// Connector is an object that contains the metadata about connectors used to login to Dex.
type Connector struct {
	// ID that will uniquely identify the connector object.
	ID string `json:"id"`
	// The Type of the connector. E.g. 'oidc' or 'ldap'
	Type string `json:"type"`
	// The Name of the connector that is used when displaying it to the end user.
	Name string `json:"name"`
	// ResourceVersion is the static versioning used to keep track of dynamic configuration
	// changes to the connector object made by the API calls.
	ResourceVersion string `json:"resourceVersion"`
	// Config holds all the configuration information specific to the connector type. Since there
	// no generic struct we can use for this purpose, it is stored as a byte stream.
	//
	// NOTE: This is a bug. The JSON tag should be `config`.
	// However, fixing this requires migrating Kubernetes objects for all previously created connectors,
	// or making Dex reading both tags and act accordingly.
	Config []byte `json:"email"`

	// GrantTypes is a list of grant types that this connector is allowed to be used with.
	// If empty, all grant types are allowed.
	GrantTypes []string `json:"grantTypes,omitempty"`

	// Expiry, when set, overrides the corresponding fields of the top-level
	// expiry config for tokens issued through this connector. Any field left
	// unset falls back to the global value. Overrides must be at least as
	// strict as their global counterpart.
	Expiry *ConnectorExpiry `json:"expiry,omitempty"`
}

// ConnectorExpiry holds per-connector overrides for token lifetimes.
// The string fields use the same duration format as the top-level expiry
// config (e.g. "5m", "24h"). An empty string means "inherit the global value".
type ConnectorExpiry struct {
	IDTokens      string                  `json:"idTokens,omitempty"`
	RefreshTokens *ConnectorRefreshExpiry `json:"refreshTokens,omitempty"`
}

// ConnectorRefreshExpiry holds per-connector refresh-token policy overrides.
// DisableRotation is a *bool so "unset" (inherit) can be distinguished from
// false. The duration strings inherit the global value when empty.
type ConnectorRefreshExpiry struct {
	DisableRotation   *bool  `json:"disableRotation,omitempty"`
	ReuseInterval     string `json:"reuseInterval,omitempty"`
	AbsoluteLifetime  string `json:"absoluteLifetime,omitempty"`
	ValidIfNotUsedFor string `json:"validIfNotUsedFor,omitempty"`
}

// VerificationKey is a rotated signing key which can still be used to verify
// signatures.
type VerificationKey struct {
	PublicKey *jose.JSONWebKey `json:"publicKey"`
	Expiry    time.Time        `json:"expiry"`
}

// Keys hold encryption and signing keys.
type Keys struct {
	// Key for creating and verifying signatures. These may be nil.
	SigningKey    *jose.JSONWebKey
	SigningKeyPub *jose.JSONWebKey

	// Old signing keys which have been rotated but can still be used to validate
	// existing signatures.
	VerificationKeys []VerificationKey

	// The next time the signing key will rotate.
	//
	// For caching purposes, implementations MUST NOT update keys before this time.
	NextRotation time.Time
}

// NewUserCode returns a randomized 8 character user code for the device flow.
// No vowels are included to prevent accidental generation of words
func NewUserCode() string {
	code := randomString(8)
	return code[:4] + "-" + code[4:]
}

func randomString(n int) string {
	v := big.NewInt(int64(len(validUserCharacters)))
	bytes := make([]byte, n)
	for i := 0; i < n; i++ {
		c, _ := rand.Int(rand.Reader, v)
		bytes[i] = validUserCharacters[c.Int64()]
	}
	return string(bytes)
}

// DeviceRequest represents an OIDC device authorization request. It holds the state of a device request until the user
// authenticates using their user code or the expiry time passes.
type DeviceRequest struct {
	// The code the user will enter in a browser
	UserCode string
	// The unique device code for device authentication
	DeviceCode string
	// The client ID the code is for
	ClientID string
	// The Client Secret
	ClientSecret string
	// The scopes the device requests
	Scopes []string
	// The expire time
	Expiry time.Time
}

// DeviceToken is a structure which represents the actual token of an authorized device and its rotation parameters
type DeviceToken struct {
	DeviceCode          string
	Status              string
	Token               string
	Expiry              time.Time
	LastRequestTime     time.Time
	PollIntervalSeconds int
	PKCE                PKCE
}
