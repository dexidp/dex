package admin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	api "github.com/dexidp/dex/api/v2"
)

// action is one form of the console: a POST that makes one gRPC call.
type action struct {
	path string
	// run returns the notice to show, or an error whose message is what the
	// page shows.
	run func(ctx context.Context, dex api.DexClient, form url.Values) (notice string, err error)
}

var actions = []action{
	{path: "/admin/client/create", run: createClient},
	{path: "/admin/client/update", run: updateClient},
	{path: "/admin/client/delete", run: deleteClient},
	{path: "/admin/password/create", run: createPassword},
	{path: "/admin/password/update", run: updatePassword},
	{path: "/admin/password/verify", run: verifyPassword},
	{path: "/admin/password/delete", run: deletePassword},
	{path: "/admin/connector/create", run: createConnector},
	{path: "/admin/connector/update", run: updateConnector},
	{path: "/admin/connector/delete", run: deleteConnector},
	{path: "/admin/identity/delete", run: deleteIdentity},
	{path: "/admin/identity/lock", run: lockIdentity},
	{path: "/admin/identity/unlock", run: unlockIdentity},
	{path: "/admin/session/delete", run: deleteSession},
	{path: "/admin/session/terminate", run: terminateSessions},
	{path: "/admin/session/terminate-connector", run: terminateByConnector},
	{path: "/admin/consent/revoke", run: revokeConsent},
	{path: "/admin/webauthn/delete", run: deleteWebAuthn},
	{path: "/admin/mfa/reset", run: resetMFA},
	{path: "/admin/mfa/secret/delete", run: deleteMFASecret},
	{path: "/admin/refresh/revoke", run: revokeRefresh},
}

// handleAction runs one action and redirects with its outcome, so a reload does
// not repeat it.
func (s *Console) handleAction(a action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			redirect(w, r, "", err)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
		defer cancel()

		notice, err := a.run(ctx, s.api, r.Form)
		redirect(w, r, notice, err)
	}
}

// redirect returns to the page a form was submitted from, carrying the outcome:
// the form's "back" address if it has one, else the list page as its "section"
// and "list_*" fields describe it.
func redirect(w http.ResponseWriter, r *http.Request, notice string, err error) {
	target := r.FormValue("back")
	// A create form asks to be shown again when creating fails.
	if again := r.FormValue("on_error"); err != nil && again != "" {
		target = again
	}
	switch {
	case target == "":
		q := url.Values{}
		for param, field := range map[string]string{
			"section":      "section",
			"user_id":      "list_user_id",
			"connector_id": "list_connector_id",
		} {
			if v := r.FormValue(field); v != "" {
				q.Set(param, v)
			}
		}
		target = "/admin"
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
	case !localPath(target):
		// Anything else would make the actions an open redirect.
		target = "/admin"
	}

	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	switch {
	case err != nil:
		target += sep + "error=" + url.QueryEscape(message(err))
	case notice != "":
		target += sep + "notice=" + url.QueryEscape(notice)
	}

	http.Redirect(w, r, target, http.StatusSeeOther)
}

// localPath reports whether a redirect target stays inside this app.
//
// A leading slash is not enough: a browser reads "//host" as another host, and
// so does it read "/\host", because it turns backslashes into slashes before
// resolving. Normalising first and then insisting the parsed URL carries
// neither scheme nor host covers both spellings.
func localPath(target string) bool {
	if !strings.HasPrefix(target, "/") {
		return false
	}

	u, err := url.Parse(strings.ReplaceAll(target, `\`, "/"))
	if err != nil {
		return false
	}

	return u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//")
}

func createClient(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	public := form.Get("public") != ""
	secret := form.Get("secret")
	if public {
		secret = ""
	}
	resp, err := dex.CreateClient(ctx, &api.CreateClientReq{
		Client: &api.Client{
			Id:                     id,
			Name:                   form.Get("name"),
			Secret:                 secret,
			LogoUrl:                form.Get("logo_url"),
			RedirectUris:           form["redirect_uris"],
			TrustedPeers:           form["trusted_peers"],
			AllowedConnectors:      form["allowed_connectors"],
			SsoSharedWith:          form["sso_shared_with"],
			BackchannelLogoutUri:   form.Get("backchannel_logout_uri"),
			PostLogoutRedirectUris: form["post_logout_redirect_uris"],
			RefreshTokenLifetime:   form.Get("refresh_token_lifetime"),
			GrantTypes:             form["grant_types"],
			InitiateLoginUri:       form.Get("initiate_login_uri"),
			DefaultScopes:          form["default_scopes"],
			Public:                 public,
		},
	})
	switch {
	case err != nil:
		return "", err
	case resp.AlreadyExists:
		return "", fmt.Errorf("client %q already exists", id)
	}
	// The new client's page is where its secret is shown.
	form.Set("back", "/admin/client/"+url.PathEscape(id))
	return fmt.Sprintf("created client %q", id), nil
}

// updateClient changes a client. The form shows every field it can change, so
// each is sent with explicit presence: an emptied one is cleared. Only an empty
// name is left as it is, which the API has no other way to say.
func updateClient(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	logoURL := form.Get("logo_url")
	backchannelLogoutURI := form.Get("backchannel_logout_uri")
	refreshTokenLifetime := form.Get("refresh_token_lifetime")
	initiateLoginURI := form.Get("initiate_login_uri")
	list := func(name string) *api.StringList { return &api.StringList{Values: form[name]} }

	resp, err := dex.UpdateClient(ctx, &api.UpdateClientReq{
		Id:                        id,
		Name:                      form.Get("name"),
		NewLogoUrl:                &logoURL,
		NewRedirectUris:           list("redirect_uris"),
		NewTrustedPeers:           list("trusted_peers"),
		NewAllowedConnectors:      list("allowed_connectors"),
		NewSsoSharedWith:          list("sso_shared_with"),
		BackchannelLogoutUri:      &backchannelLogoutURI,
		NewPostLogoutRedirectUris: list("post_logout_redirect_uris"),
		RefreshTokenLifetime:      &refreshTokenLifetime,
		InitiateLoginUri:          &initiateLoginURI,
		NewDefaultScopes:          list("default_scopes"),
		// Nothing ticked lifts the restriction.
		GrantTypes: &api.GrantTypes{GrantTypes: form["grant_types"]},
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("client %q not found", id)
	}
	return fmt.Sprintf("updated client %q", id), nil
}

func deleteClient(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	resp, err := dex.DeleteClient(ctx, &api.DeleteClientReq{Id: id})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("client %q not found", id)
	}
	return fmt.Sprintf("deleted client %q", id), nil
}

// createPassword adds a user to dex's local password database. The API takes a
// bcrypt hash rather than a password, so the hashing happens here.
func createPassword(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	password := form.Get("password")
	if password == "" {
		return "", errors.New("password is required")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}

	email := form.Get("email")
	resp, err := dex.CreatePassword(ctx, &api.CreatePasswordReq{
		Password: &api.Password{
			Email:    email,
			Username: form.Get("username"),
			UserId:   form.Get("user_id"),
			Hash:     hash,
		},
	})
	switch {
	case err != nil:
		return "", err
	case resp.AlreadyExists:
		return "", fmt.Errorf("password for %q already exists", email)
	}
	return fmt.Sprintf("created password for %q", email), nil
}

func updatePassword(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	req := &api.UpdatePasswordReq{
		Email:       form.Get("email"),
		NewUsername: form.Get("username"),
	}
	if password := form.Get("password"); password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return "", err
		}
		req.NewHash = hash
	}

	resp, err := dex.UpdatePassword(ctx, req)
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("password for %q not found", req.Email)
	}
	return fmt.Sprintf("updated password for %q", req.Email), nil
}

// verifyPassword checks a password without issuing anything, which is how a
// service with its own login screen would use dex's user store.
func verifyPassword(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	email := form.Get("email")
	resp, err := dex.VerifyPassword(ctx, &api.VerifyPasswordReq{Email: email, Password: form.Get("password")})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no password for %q", email)
	case !resp.Verified:
		return "", fmt.Errorf("password for %q does not match", email)
	}
	return fmt.Sprintf("password for %q verified", email), nil
}

func deletePassword(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	email := form.Get("email")
	resp, err := dex.DeletePassword(ctx, &api.DeletePasswordReq{Email: email})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("password for %q not found", email)
	}
	return fmt.Sprintf("deleted password for %q", email), nil
}

func createConnector(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	resp, err := dex.CreateConnector(ctx, &api.CreateConnectorReq{
		Connector: &api.Connector{
			Id:         id,
			Type:       form.Get("type"),
			Name:       form.Get("name"),
			Config:     []byte(form.Get("config")),
			GrantTypes: form["grant_types"],
		},
	})
	switch {
	case err != nil:
		return "", err
	case resp.AlreadyExists:
		return "", fmt.Errorf("connector %q already exists", id)
	}
	return fmt.Sprintf("created connector %q", id), nil
}

func updateConnector(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	req := &api.UpdateConnectorReq{
		Id:      id,
		NewType: form.Get("type"),
		NewName: form.Get("name"),
	}
	if config := form.Get("config"); config != "" {
		req.NewConfig = []byte(config)
	}
	// The form shows the whole restriction, so nothing ticked lifts it.
	req.NewGrantTypes = &api.GrantTypes{GrantTypes: form["grant_types"]}

	resp, err := dex.UpdateConnector(ctx, req)
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("connector %q not found", id)
	}
	return fmt.Sprintf("updated connector %q", id), nil
}

func deleteConnector(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	id := form.Get("id")
	resp, err := dex.DeleteConnector(ctx, &api.DeleteConnectorReq{Id: id})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("connector %q not found", id)
	}
	return fmt.Sprintf("deleted connector %q", id), nil
}

// deleteIdentity forgets what dex recorded about a user from one connector. The
// next sign-in records it again.
func deleteIdentity(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID := form.Get("user_id")
	resp, err := dex.DeleteUserIdentity(ctx, &api.DeleteUserIdentityReq{
		UserId:      userID,
		ConnectorId: form.Get("connector_id"),
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no identity for user %q", userID)
	}
	return fmt.Sprintf("deleted identity for user %q", userID), nil
}

// lockDuration is one of the lengths an account can be locked for.
type lockDuration struct {
	Value string // as time.ParseDuration reads it
	Label string
}

var lockDurations = []lockDuration{
	{Value: "15m", Label: "15 minutes"},
	{Value: "1h", Label: "1 hour"},
	{Value: "24h", Label: "24 hours"},
	{Value: "720h", Label: "30 days"},
}

// lockIdentity refuses an account new logins, token exchange and refreshes for
// a while. Its current sessions carry on.
func lockIdentity(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	i := slices.IndexFunc(lockDurations, func(d lockDuration) bool { return d.Value == form.Get("duration") })
	if i < 0 {
		return "", fmt.Errorf("unknown lock duration %q", form.Get("duration"))
	}
	duration, err := time.ParseDuration(lockDurations[i].Value)
	if err != nil {
		return "", err
	}

	userID := form.Get("user_id")
	resp, err := dex.LockUserIdentity(ctx, &api.LockUserIdentityReq{
		UserId:       userID,
		ConnectorId:  form.Get("connector_id"),
		BlockedUntil: time.Now().Add(duration).Unix(),
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no identity for user %q", userID)
	}
	return fmt.Sprintf("locked user %q for %s", userID, lockDurations[i].Label), nil
}

func unlockIdentity(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID := form.Get("user_id")
	resp, err := dex.UnlockUserIdentity(ctx, &api.UnlockUserIdentityReq{
		UserId:      userID,
		ConnectorId: form.Get("connector_id"),
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no identity for user %q", userID)
	}
	return fmt.Sprintf("unlocked user %q", userID), nil
}

// deleteSession ends one of dex's sessions, which is one signed-in browser.
func deleteSession(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	sessionID := form.Get("session_id")
	resp, err := dex.DeleteAuthSession(ctx, &api.DeleteAuthSessionReq{Id: sessionID})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no session %q", sessionID)
	}
	return fmt.Sprintf("deleted session %q", sessionID), nil
}

func terminateSessions(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID := form.Get("user_id")
	resp, err := dex.TerminateSessionsByUser(ctx, &api.TerminateSessionsByUserReq{UserId: userID})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("terminated %d session(s) for user %q", resp.SessionsTerminated, userID), nil
}

// terminateByConnector ends every session that came through one connector, for
// one that is compromised or retired.
func terminateByConnector(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	connectorID := form.Get("connector_id")
	resp, err := dex.TerminateSessionsByConnector(ctx, &api.TerminateSessionsByConnectorReq{ConnectorId: connectorID})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("terminated %d session(s) from connector %q", resp.SessionsTerminated, connectorID), nil
}

// revokeConsent withdraws a user's approval for one client, which puts the
// consent screen back in front of them next time.
func revokeConsent(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	clientID := form.Get("client_id")
	resp, err := dex.RevokeConsent(ctx, &api.RevokeConsentReq{
		UserId:      form.Get("user_id"),
		ConnectorId: form.Get("connector_id"),
		ClientId:    clientID,
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no consent for client %q", clientID)
	}
	return fmt.Sprintf("revoked consent for client %q", clientID), nil
}

func deleteWebAuthn(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	credentialID, err := base64.RawURLEncoding.DecodeString(form.Get("credential_id"))
	if err != nil {
		return "", fmt.Errorf("credential id is not base64: %v", err)
	}

	resp, err := dex.DeleteWebAuthnCredential(ctx, &api.DeleteWebAuthnCredentialReq{
		UserId:       form.Get("user_id"),
		ConnectorId:  form.Get("connector_id"),
		CredentialId: credentialID,
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", errors.New("credential not found")
	}
	return "deleted the credential", nil
}

// resetMFA clears a user's second factors so they enrol again.
func resetMFA(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID := form.Get("user_id")
	resp, err := dex.ResetMFA(ctx, &api.ResetMFAReq{UserId: userID, ConnectorId: form.Get("connector_id")})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no MFA enrolment for user %q", userID)
	}
	return fmt.Sprintf("reset MFA for user %q", userID), nil
}

// deleteMFASecret removes one authenticator's secret, leaving the user's other
// factors alone.
func deleteMFASecret(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID, authenticator := form.Get("user_id"), form.Get("authenticator_id")
	resp, err := dex.DeleteMFASecret(ctx, &api.DeleteMFASecretReq{
		UserId:          userID,
		ConnectorId:     form.Get("connector_id"),
		AuthenticatorId: authenticator,
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no %q secret for user %q", authenticator, userID)
	}
	return fmt.Sprintf("deleted %q secret for user %q", authenticator, userID), nil
}

// revokeRefresh revokes a user's refresh token for one client, so a sign-in
// stops working before its token expires.
func revokeRefresh(ctx context.Context, dex api.DexClient, form url.Values) (string, error) {
	userID, clientID := form.Get("user_id"), form.Get("client_id")
	resp, err := dex.RevokeRefresh(ctx, &api.RevokeRefreshReq{
		// The API keys refresh tokens by the sub claim.
		UserId:   idTokenSubject(userID, form.Get("connector_id")),
		ClientId: clientID,
	})
	switch {
	case err != nil:
		return "", err
	case resp.NotFound:
		return "", fmt.Errorf("no refresh token for user %q and client %q", userID, clientID)
	}
	return fmt.Sprintf("revoked refresh token for user %q", userID), nil
}
