package tokens

import (
	"slices"
	"strings"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/oauth2"
)

// HasOpenID reports whether the openid scope was requested, i.e. whether an
// ID token should be issued.
func HasOpenID(scopes []string) bool {
	return slices.Contains(scopes, oauth2.ScopeOpenID)
}

// ParseCrossClientScope extracts the peer client ID from a cross-client audience
// scope, reporting whether the scope was one.
func ParseCrossClientScope(scope string) (string, bool) {
	if !strings.HasPrefix(scope, oauth2.ScopeCrossClientPrefix) {
		return "", false
	}
	return scope[len(oauth2.ScopeCrossClientPrefix):], true
}

// ParseScopes translates the requested OIDC scopes into the connector.Scopes a
// connector needs when authenticating or refreshing a user.
func ParseScopes(scopes []string) connector.Scopes {
	var s connector.Scopes
	for _, scope := range scopes {
		switch scope {
		case oauth2.ScopeOfflineAccess:
			s.OfflineAccess = true
		case oauth2.ScopeGroups:
			s.Groups = true
		}
	}
	return s
}
