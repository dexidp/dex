package tokens

import (
	"slices"
	"strings"

	"github.com/dexidp/dex/connector"
)

// OIDC scope values. They all live here so scope handling stays in one place.
const (
	ScopeOpenID        = "openid"
	ScopeOfflineAccess = "offline_access" // Request a refresh token.
	ScopeGroups        = "groups"
	ScopeEmail         = "email"
	ScopeProfile       = "profile"
	ScopeFederatedID   = "federated:id"

	scopeCrossClientPrefix = "audience:server:client_id:"
)

// HasOpenID reports whether the openid scope was requested, i.e. whether an
// ID token should be issued.
func HasOpenID(scopes []string) bool {
	return slices.Contains(scopes, ScopeOpenID)
}

// ParseCrossClientScope extracts the peer client ID from a cross-client audience
// scope, reporting whether the scope was one.
func ParseCrossClientScope(scope string) (string, bool) {
	if !strings.HasPrefix(scope, scopeCrossClientPrefix) {
		return "", false
	}
	return scope[len(scopeCrossClientPrefix):], true
}

// ConnectorScopes returns what Dex asks a connector for when a client
// requested clientScopes. It is the only place that builds connector.Scopes
// from a request, and the result is not the client's scopes: do not use it to
// decide what goes into a token.
//
// Without sessions the connector is asked for groups only when the client
// requested the groups scope. With sessions the identity a connector returns is
// stored and reused for other clients of the user, which may request other
// scopes, so the connector is always asked for groups. The groups claim still
// goes only into tokens issued with the groups scope.
func ConnectorScopes(clientScopes []string, sessionsEnabled bool) connector.Scopes {
	s := connector.Scopes{Groups: sessionsEnabled}
	for _, scope := range clientScopes {
		switch scope {
		case ScopeOfflineAccess:
			s.OfflineAccess = true
		case ScopeGroups:
			s.Groups = true
		}
	}
	return s
}
