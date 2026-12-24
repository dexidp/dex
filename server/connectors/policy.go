package connectors

import (
	"maps"
	"slices"

	"github.com/dexidp/dex/server/oauth2"
)

// ConnectorGrantTypes is the set of grant types that can be restricted per connector.
var ConnectorGrantTypes = func() map[string]bool {
	grantTypes := maps.Clone(oauth2.ClientGrantTypes)
	delete(grantTypes, oauth2.GrantTypeClientCredentials)
	return grantTypes
}()

// ConnectorAllowed reports whether connectorID is in a client's allowed
// connectors list. If the list is empty, all connectors are allowed.
func ConnectorAllowed(allowedConnectors []string, connectorID string) bool {
	if len(allowedConnectors) == 0 {
		return true
	}
	return slices.Contains(allowedConnectors, connectorID)
}
