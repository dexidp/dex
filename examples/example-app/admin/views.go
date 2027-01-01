package admin

import "github.com/dexidp/dex/examples/example-app/web"

// AdminConnector is one connector as the API reports it.
type AdminConnector struct {
	ID         string
	Type       string
	Name       string
	GrantTypes []string
	Config     string
}

// AdminIdentity is one user identity as the API reports it.
type AdminIdentity struct {
	UserID        string
	ConnectorID   string
	Email         string
	EmailVerified bool
	Username      string
	Groups        []string
	MFADevices    []AdminMFADevice
	Consents      []AdminConsent
	Created       string
	LastLogin     string
	LockedUntil   string // empty when the account is not locked
}

// AdminConsent is one client a user has approved, and for what.
type AdminConsent struct {
	ClientID string
	Scopes   []string
}

// AdminMFADevice is one enrolled authenticator.
type AdminMFADevice struct {
	AuthenticatorID string
	HasSecret       bool
	Credentials     []AdminWebAuthnCredential
}

// AdminWebAuthnCredential is one registered key.
type AdminWebAuthnCredential struct {
	ID          string
	DisplayName string
	Transport   []string
	SignCount   uint32
	Created     string
}

// AdminDetailPageData is one object with everything the API knows about it.
// The lists say what a thing is; this says what it holds.
type AdminDetailPageData struct {
	web.Page
	Kind    string // client, connector, user
	BackURL string
	Notice  string
	Error   string
	Missing bool // dex has no such object

	Client    *AdminClient
	Connector *AdminConnector
	Identity  *AdminIdentity

	// ConnectorGrantTypes are the grants a connector can be restricted to, and
	// ConnectorTypes the types it can be, its own included.
	ConnectorGrantTypes []web.Option
	ConnectorTypes      []string
	// LockDurations are the lengths an account can be locked for.
	LockDurations []lockDuration
}

// DiscoveryEntry is one metadata field worth reading without scrolling.
type DiscoveryEntry struct {
	Name   string
	Value  string
	Values []string
}

// AdminSession is one of dex's own sessions as the API reports it.
type AdminSession struct {
	ID          string
	UserID      string
	ConnectorID string
	IPAddress   string
	UserAgent   string
	Created     string
	Expires     string
}

// AdminRefreshToken is one refresh token as the API reports it.
type AdminRefreshToken struct {
	ID       string
	ClientID string
	Created  string
	LastUsed string
}

// AdminClient is one OAuth2 client as the API reports it — every field it has,
// since a list that shows three of nine invites you to guess the rest.
type AdminClient struct {
	ID                     string
	Name                   string
	Secret                 string
	RedirectURIs           []string
	TrustedPeers           []string
	Public                 bool
	LogoURL                string
	AllowedConnectors      []string
	SSOSharedWith          []string
	BackchannelLogoutURI   string
	PostLogoutRedirectURIs []string
	RefreshTokenLifetime   string
	GrantTypes             []string
	InitiateLoginURI       string
	DefaultScopes          []string
}

// AdminPassword is one local password entry as the API reports it.
type AdminPassword struct {
	Email    string
	Username string
	UserID   string
}

// AdminPageData holds data for the console's list page. Configured is false
// when the app was started without --grpc-addr.
type AdminPageData struct {
	web.Page
	Configured bool
	Notice     string
	Error      string

	OwnClientID string // the client this app runs as

	// Section is which part of the API the page is showing.
	Section string

	Clients       []AdminClient
	Passwords     []AdminPassword
	Connectors    []AdminConnector
	Identities    []AdminIdentity
	Sessions      []AdminSession
	RefreshTokens []AdminRefreshToken
	// UserID and ConnectorID are who the sessions section is about. The refresh
	// listing needs the sub claim, which the app derives from the pair rather
	// than asking for a value nobody has to hand.
	UserID      string
	ConnectorID string

	// Form is which form the section is showing, if any: create, edit, verify.
	Form string

	// ConnectorTypes are the types dex accepts, and ConnectorGrantTypes the
	// grants a connector can be restricted to, both for the create form.
	ConnectorTypes      []string
	ConnectorGrantTypes []web.Option
	// ClientGrantTypes are the grants a client can be restricted to, for the
	// create and edit forms.
	ClientGrantTypes []web.Option

	// Endpoints and Capabilities are what GetDiscovery reports.
	Endpoints    []DiscoveryEntry
	Capabilities []DiscoveryEntry

	// EditClient and EditPassword are prefilled from the row an edit was
	// started from, so updating is something you do to a thing you can see.
	EditClient   *AdminClient
	EditPassword *AdminPassword
}
