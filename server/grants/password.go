package grants

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/server/useridentity"
	"github.com/dexidp/dex/storage"
)

// password serves the Resource Owner Password Credentials grant: the client
// exchanges a username and password for tokens via a password-capable connector.
type password struct {
	issuer          *tokens.Issuer
	logger          *slog.Logger
	connectorID     string
	storage         storage.Storage
	sessionsEnabled bool
	now             func() time.Time
}

func (g *password) GrantType() string {
	return oauth2.GrantTypePassword
}

func (g *password) RequiresClientAuth() bool {
	return true
}

var passwordScopePolicy = ScopePolicy{
	Standard: map[string]bool{
		tokens.ScopeOpenID:        true,
		tokens.ScopeOfflineAccess: true,
		tokens.ScopeEmail:         true,
		tokens.ScopeProfile:       true,
		tokens.ScopeGroups:        true,
		tokens.ScopeFederatedID:   true,
	},
	RequireOpenID: true,
	ErrorType:     oauth2.InvalidRequest,
}

func (g *password) ScopePolicy() ScopePolicy {
	return passwordScopePolicy
}

// ConnectorID is the connector the password grant is configured to use. Without
// one the grant is open to all connectors, and the request names it in the
// connector_id parameter (a Dex extension).
func (g *password) ConnectorID(ctx context.Context, req *Request, client storage.Client) (string, *oauth2.Error) {
	if g.connectorID == "" && req.ConnectorID == "" {
		return "", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Missing required parameter connector_id.", Status: http.StatusBadRequest}
	}
	if featureflags.PasswordGrantAllConnectors.Enabled() && g.connectorID != "" && req.ConnectorID != "" && req.ConnectorID != g.connectorID {
		return "", &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested connector does not support this grant type.", Status: http.StatusBadRequest}
	}
	return cmp.Or(g.connectorID, req.ConnectorID), nil
}

func (g *password) Authorize(ctx context.Context, req *Request, client storage.Client, conn connectors.Connector) (Responder, error) {
	connectorID := cmp.Or(g.connectorID, req.ConnectorID)
	passwordConnector, ok := conn.Connector.(connector.PasswordConnector)
	if !ok {
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Requested password connector does not correct type.", Status: http.StatusBadRequest}
	}

	identity, ok, err := passwordConnector.Login(ctx, tokens.ParseScopes(req.Scopes), req.Username, req.Password)
	if err != nil {
		g.logger.ErrorContext(ctx, "failed to login user", "err", err)
		return nil, &oauth2.Error{Type: oauth2.InvalidRequest, Description: "Could not login user", Status: http.StatusBadRequest}
	}
	if !ok {
		// RFC 6749 §5.2: rejected resource owner credentials are an invalid
		// grant. access_denied is not a token endpoint error code, and 401 is
		// reserved for failed client authentication.
		return nil, &oauth2.Error{Type: oauth2.InvalidGrant, Description: "Invalid username or password", Status: http.StatusBadRequest}
	}

	// Enforce the account lock and persist the user identity the same way the
	// browser flow's finalize step does, so a refresh under sessions can
	// resolve the cached claims instead of failing on a missing identity, and
	// a locked account cannot mint tokens. Without the identity row a
	// password-grant refresh token can never be used while sessions are enabled.
	if g.sessionsEnabled {
		err := useridentity.RecordLogin(ctx, g.storage, g.logger, g.now, identity, connectorID)
		var locked *useridentity.LockedError
		switch {
		case errors.As(err, &locked):
			return nil, &oauth2.Error{Type: oauth2.InvalidGrant, Description: fmt.Sprintf("Account is locked until %s.", locked.Until.Format(time.RFC3339)), Status: http.StatusBadRequest}
		case err != nil:
			return nil, &oauth2.Error{Type: oauth2.ServerError, Status: http.StatusInternalServerError}
		}
	}

	email := identity.Email
	if !identity.EmailVerified {
		email += " (unverified)"
	}
	g.logger.InfoContext(ctx, "password grant successful",
		"connector_id", connectorID, "client_id", client.ID,
		"user_id", identity.UserID,
		"username", identity.Username, "preferred_username", identity.PreferredUsername,
		"email", email, "groups", identity.Groups)

	auth := tokens.Authorization{
		Client:        client,
		Claims:        tokens.ClaimsFromIdentity(identity),
		Scopes:        req.Scopes,
		ConnectorID:   connectorID,
		Nonce:         req.Nonce,
		ConnectorData: identity.ConnectorData,
	}
	return issueTokens(ctx, g.logger, g.issuer, auth, "", shouldIssueRefreshToken(conn, client, req.Scopes))
}
