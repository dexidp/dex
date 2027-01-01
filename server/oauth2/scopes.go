package oauth2

// Scope values supported by Dex.
const (
	ScopeOpenID        = "openid"
	ScopeOfflineAccess = "offline_access" // Request a refresh token.
	ScopeGroups        = "groups"
	ScopeEmail         = "email"
	ScopeProfile       = "profile"
	ScopeFederatedID   = "federated:id"

	ScopeCrossClientPrefix = "audience:server:client_id:"
)
