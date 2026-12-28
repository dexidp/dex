package oauth2

import (
	"slices"
)

// Error codes returned in OAuth2/OIDC error responses (RFC 6749 §5.2, the OIDC
// Core spec, RFC 6750 for bearer token use, RFC 7009 for token revocation,
// RFC 7662 for token introspection, and RFC 9396 for authorization details).
const (
	InvalidRequest              = "invalid_request"
	UnauthorizedClient          = "unauthorized_client"
	AccessDenied                = "access_denied"
	UnsupportedResponseType     = "unsupported_response_type"
	RequestNotSupported         = "request_not_supported"
	InvalidScope                = "invalid_scope"
	ServerError                 = "server_error"
	TemporarilyUnavailable      = "temporarily_unavailable"
	UnsupportedGrantType        = "unsupported_grant_type"
	UnsupportedTokenType        = "unsupported_token_type"
	InvalidGrant                = "invalid_grant"
	InvalidClient               = "invalid_client"
	InvalidTarget               = "invalid_target"
	InvalidAuthorizationDetails = "invalid_authorization_details"
	InactiveToken               = "inactive_token"
	InvalidToken                = "invalid_token"
	LoginRequired               = "login_required"
	InteractionRequired         = "interaction_required"
	ConsentRequired             = "consent_required"
)

// Grant types supported at the token endpoint.
const (
	GrantTypeAuthorizationCode = "authorization_code"
	GrantTypeRefreshToken      = "refresh_token"
	GrantTypeImplicit          = "implicit"
	GrantTypePassword          = "password"
	GrantTypeDeviceCode        = "urn:ietf:params:oauth:grant-type:device_code"
	GrantTypeTokenExchange     = "urn:ietf:params:oauth:grant-type:token-exchange"
	GrantTypeClientCredentials = "client_credentials"
)

// ClientGrantTypes are the grant types a client's grantTypes may list.
var ClientGrantTypes = map[string]bool{
	GrantTypeAuthorizationCode: true,
	GrantTypeRefreshToken:      true,
	GrantTypeImplicit:          true,
	GrantTypePassword:          true,
	GrantTypeDeviceCode:        true,
	GrantTypeTokenExchange:     true,
	GrantTypeClientCredentials: true,
}

// GrantTypeAllowed treats an empty restriction as unrestricted.
func GrantTypeAllowed(configured []string, grantType string) bool {
	return len(configured) == 0 || slices.Contains(configured, grantType)
}

// AuthorizationGrantTypes identifies the grants used by an authorization response
// (OpenID Connect Dynamic Client Registration 1.0 §2). On Dex's device callback the
// code is redeemed by the device grant instead of the authorization code grant.
func AuthorizationGrantTypes(deviceCallback bool, responseTypes []string) []string {
	grants := []string{}
	if slices.Contains(responseTypes, ResponseTypeCode) {
		if deviceCallback {
			grants = append(grants, GrantTypeDeviceCode)
		} else {
			grants = append(grants, GrantTypeAuthorizationCode)
		}
	}
	if slices.Contains(responseTypes, ResponseTypeToken) || slices.Contains(responseTypes, ResponseTypeIDToken) {
		grants = append(grants, GrantTypeImplicit)
	}
	return grants
}

// GrantTypesAllowed requires every requested grant to be permitted.
func GrantTypesAllowed(configured, requested []string) bool {
	for _, grantType := range requested {
		if !GrantTypeAllowed(configured, grantType) {
			return false
		}
	}
	return true
}

// Token-exchange token types (RFC 8693 §3).
const (
	TokenTypeAccess  = "urn:ietf:params:oauth:token-type:access_token"
	TokenTypeRefresh = "urn:ietf:params:oauth:token-type:refresh_token"
	TokenTypeID      = "urn:ietf:params:oauth:token-type:id_token"
	TokenTypeSAML1   = "urn:ietf:params:oauth:token-type:saml1"
	TokenTypeSAML2   = "urn:ietf:params:oauth:token-type:saml2"
	TokenTypeJWT     = "urn:ietf:params:oauth:token-type:jwt"
	// TokenTypeIDJAG is the Identity Assertion JWT Authorization Grant
	// (draft-ietf-oauth-identity-assertion-authz-grant).
	TokenTypeIDJAG = "urn:ietf:params:oauth:token-type:id-jag"
)

// JWTTypeIDJAG is the JWT "typ" header of an ID-JAG.
const JWTTypeIDJAG = "oauth-id-jag+jwt"

// Response types for the authorization endpoint.
const (
	ResponseTypeCode             = "code"                // "Regular" flow
	ResponseTypeToken            = "token"               // Implicit flow for frontend apps.
	ResponseTypeIDToken          = "id_token"            // ID Token in url fragment
	ResponseTypeCodeToken        = "code token"          // "Regular" flow + Implicit flow
	ResponseTypeCodeIDToken      = "code id_token"       // "Regular" flow + ID Token
	ResponseTypeIDTokenToken     = "id_token token"      // ID Token + Implicit flow
	ResponseTypeCodeIDTokenToken = "code id_token token" // "Regular" flow + ID Token + Implicit flow
)

// Device authorization grant poll statuses returned at the token endpoint.
const (
	DeviceTokenPending  = "authorization_pending"
	DeviceTokenComplete = "complete"
	DeviceTokenSlowDown = "slow_down"
	DeviceTokenExpired  = "expired_token"
)

// Special redirect URIs for native and device clients.
const (
	// RedirectURIOOB is the out-of-band redirect for clients without a browser.
	RedirectURIOOB = "urn:ietf:wg:oauth:2.0:oob"
	// DeviceCallbackURI is the callback path used by the device authorization grant.
	DeviceCallbackURI = "/device/callback"
)

// PKCE code challenge methods (RFC 7636 §4.2).
const (
	PKCEMethodPlain = "plain"
	PKCEMethodS256  = "S256"
)
