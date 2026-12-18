package grants

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// clientCredentials serves the client_credentials grant: a confidential client
// obtains tokens for itself, with no user involved.
type clientCredentials struct {
	issuer *tokens.Issuer
	logger *slog.Logger
	// connectorID authenticates clients that are not registered in Dex.
	connectorID string
}

func (g *clientCredentials) GrantType() string {
	return oauth2.GrantTypeClientCredentials
}

func (g *clientCredentials) RequiresClientAuth() bool {
	return true
}

var clientCredentialsScopePolicy = ScopePolicy{
	Standard: map[string]bool{
		tokens.ScopeOpenID:  true,
		tokens.ScopeEmail:   true,
		tokens.ScopeProfile: true,
		tokens.ScopeGroups:  true,
	},
	Rejected: map[string]string{
		tokens.ScopeOfflineAccess: "client_credentials grant does not support offline_access scope.",
		tokens.ScopeFederatedID:   "client_credentials grant does not support federated:id scope.",
	},
	ErrorType: oauth2.InvalidScope,
}

func (g *clientCredentials) ScopePolicy() ScopePolicy {
	return clientCredentialsScopePolicy
}

// ConnectorID is empty for registered clients; clients that are not registered
// use the configured client_credentials connector.
func (g *clientCredentials) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	if req.DirectoryClient {
		return g.connectorID, nil
	}
	return "", nil
}

func (g *clientCredentials) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	// client_credentials requires a confidential client.
	if client.Public {
		return nil, &oauth2.Error{Type: oauth2.UnauthorizedClient, Description: "Public clients cannot use client_credentials grant.", Status: http.StatusBadRequest}
	}

	if req.DirectoryClient {
		return g.authorizeDirectoryClient(ctx, req, client, conn)
	}

	// Build claims from the client itself — no user involved.
	claims := storage.Claims{UserID: client.ID}
	for _, scope := range req.Scopes {
		switch scope {
		case tokens.ScopeProfile:
			claims.Username = client.Name
			claims.PreferredUsername = client.Name
		case tokens.ScopeGroups:
			if client.ClientCredentialsClaims != nil {
				claims.Groups = client.ClientCredentialsClaims.Groups
			}
		}
	}

	auth := tokens.Authorization{
		Client: client,
		Claims: claims,
		Scopes: req.Scopes,
		// Empty connector ID is unique for client credentials grant. Creating
		// connectors with an empty ID via the config and API is prohibited.
		ConnectorID: "",
		Nonce:       req.Nonce,
	}
	return issueTokens(ctx, g.logger, g.issuer, auth, "", false)
}

// authorizeDirectoryClient authenticates a client that lives in a directory
// (for example an LDAP entry) through the configured password connector, and
// takes its claims, including groups, from that connector.
func (g *clientCredentials) authorizeDirectoryClient(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	pc, ok := conn.Connector.(connector.PasswordConnector)
	if !ok {
		return nil, &oauth2.Error{Type: oauth2.ServerError, Description: "client_credentials connector is not a password connector.", Status: http.StatusInternalServerError}
	}
	identity, ok, err := pc.Login(ctx, tokens.ParseScopes(req.Scopes), req.ClientID, req.ClientSecret)
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to authenticate client with connector", "client_id", req.ClientID, "err", err)
		return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
	}
	if !ok {
		g.logger.InfoContext(ctx, "invalid client credentials for connector client", "client_id", req.ClientID)
		return nil, &oauth2.Error{Type: oauth2.InvalidClient, Description: "Invalid client credentials.", Status: http.StatusUnauthorized}
	}
	auth := tokens.Authorization{
		Client:      client,
		Claims:      tokens.ClaimsFromIdentity(identity),
		Scopes:      req.Scopes,
		ConnectorID: g.connectorID,
		Nonce:       req.Nonce,
	}
	return issueTokens(ctx, g.logger, g.issuer, auth, "", false)
}
