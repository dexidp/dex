package admin

import (
	"encoding/base64"
	"time"

	api "github.com/dexidp/dex/api/v2"
)

// protoClient is what api.Client and api.ClientInfo, which lacks the secret,
// have in common.
type protoClient interface {
	GetId() string
	GetName() string
	GetRedirectUris() []string
	GetTrustedPeers() []string
	GetPublic() bool
	GetLogoUrl() string
	GetAllowedConnectors() []string
	GetSsoSharedWith() []string
	GetBackchannelLogoutUri() string
	GetPostLogoutRedirectUris() []string
	GetRefreshTokenLifetime() string
	GetGrantTypes() []string
	GetInitiateLoginUri() string
	GetDefaultScopes() []string
}

// clientView converts a client, leaving its secret to the caller.
func clientView(c protoClient) AdminClient {
	return AdminClient{
		ID:                     c.GetId(),
		Name:                   c.GetName(),
		RedirectURIs:           c.GetRedirectUris(),
		TrustedPeers:           c.GetTrustedPeers(),
		Public:                 c.GetPublic(),
		LogoURL:                c.GetLogoUrl(),
		AllowedConnectors:      c.GetAllowedConnectors(),
		SSOSharedWith:          c.GetSsoSharedWith(),
		BackchannelLogoutURI:   c.GetBackchannelLogoutUri(),
		PostLogoutRedirectURIs: c.GetPostLogoutRedirectUris(),
		RefreshTokenLifetime:   c.GetRefreshTokenLifetime(),
		GrantTypes:             c.GetGrantTypes(),
		InitiateLoginURI:       c.GetInitiateLoginUri(),
		DefaultScopes:          c.GetDefaultScopes(),
	}
}

// connectorView converts a connector, leaving its config to the caller.
func connectorView(c *api.Connector) AdminConnector {
	return AdminConnector{ID: c.Id, Type: c.Type, Name: c.Name, GrantTypes: c.GrantTypes}
}

// identityView converts an identity, keeping everything the API returned.
func identityView(u *api.UserIdentity) AdminIdentity {
	identity := AdminIdentity{
		UserID:        u.UserId,
		ConnectorID:   u.ConnectorId,
		Email:         u.Email,
		EmailVerified: u.EmailVerified,
		Username:      u.Username,
		Groups:        u.Groups,
		Created:       epochText(u.CreatedAt),
		LastLogin:     epochText(u.LastLogin),
	}
	// A lock that has run out stays stored.
	if u.BlockedUntil > time.Now().Unix() {
		identity.LockedUntil = epochText(u.BlockedUntil)
	}

	for _, c := range u.Consents {
		identity.Consents = append(identity.Consents, AdminConsent{ClientID: c.ClientId, Scopes: c.Scopes})
	}

	for _, d := range u.MfaDevices {
		device := AdminMFADevice{
			AuthenticatorID: d.AuthenticatorId,
			HasSecret:       d.MfaSecret != nil,
		}
		for _, cred := range d.WebauthnCredentials {
			device.Credentials = append(device.Credentials, AdminWebAuthnCredential{
				ID:          base64.RawURLEncoding.EncodeToString(cred.CredentialId),
				DisplayName: cred.DisplayName,
				Transport:   cred.Transport,
				SignCount:   cred.SignCount,
				Created:     epochText(cred.CreatedAt),
			})
		}
		identity.MFADevices = append(identity.MFADevices, device)
	}

	return identity
}

// epochText renders one of the API's Unix timestamps, which are zero when the
// field was never set.
func epochText(epoch int64) string {
	if epoch == 0 {
		return ""
	}
	return time.Unix(epoch, 0).UTC().Format("2 Jan 2006, 15:04 UTC")
}
