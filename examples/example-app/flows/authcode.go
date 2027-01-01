package flows

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
)

// settleTime is how long after a check the app takes its own answer for
// granted. It only has to outlast the redirect the check itself causes.
const settleTime = 2 * time.Second

// handleIndex renders the app's own view of who is signed in.
//
// Before rendering it makes sure that view is still true. An access token that
// has expired is refreshed; if the refresh fails the sign-in is over. And every
// so often the app asks the provider directly, with prompt=none, whether the
// session there still exists — otherwise signing out of dex in another tab
// would leave this app showing the user indefinitely.
func (s *Tester) handleIndex(w http.ResponseWriter, r *http.Request) {
	sess := s.session(w, r)

	st := sess.State()
	if st.SignedIn() {
		s.refreshIfExpired(r, sess, st)
		st = sess.State()
	}

	if s.shouldCheckProvider(st) {
		s.startAuth(w, r, sess, nil, "", true)
		return
	}

	data := IndexPageData{
		Page:            page(navFlows, ""),
		ScopesSupported: s.scopesSupported,
		PKCE:            s.pkce,
		SessionCheck:    s.sessionCheckInterval,

		DeviceSupported: s.provider.Endpoint().DeviceAuthURL != "" && s.supportsGrant(grantDeviceCode),
	}
	for _, g := range grants {
		if s.supportsGrant(g.GrantType) {
			data.Grants = append(data.Grants, g)
		}
	}
	if st.SignedIn() {
		data.User = st.Claims
		data.Token = tokenSummary(st.Token, st.IDToken)
	}

	s.web.Render(w, "index", data)
}

// shouldCheckProvider decides whether to spend a redirect confirming the
// session with the provider: for a signed-in browser once the app's answer has
// gone stale, and for a browser that has not asked at all, which is how the app
// picks up a session someone already has with dex.
func (s *Tester) shouldCheckProvider(st session.State) bool {
	if s.sessionCheckInterval <= 0 {
		return false
	}
	if st.LastProviderCheck.IsZero() {
		return true
	}

	// A check redirects out and back, and the page it comes back to is this one.
	// Without a floor it would ask again on that render, and again on the next:
	// a browser bouncing through the provider forever.
	if time.Since(st.LastProviderCheck) < settleTime {
		return false
	}

	// Past that, a signed-in browser is confirmed on every load. The interval
	// only paces the check for a browser that is not signed in, where it is
	// looking for a session rather than confirming one — a session dex has been
	// told to end should not outlive the page it is shown on.
	if st.SignedIn() {
		return true
	}
	return time.Since(st.LastProviderCheck) > s.sessionCheckInterval
}

// refreshIfExpired renews an expired access token, and ends the app's session
// if the provider will not renew it: a refresh token dex has revoked is as good
// an answer as a failed session check.
//
// dex rotates refresh tokens, so concurrent page loads take turns, and the
// result is dropped if the session signed in or out while the request ran.
func (s *Tester) refreshIfExpired(r *http.Request, sess *session.Session, st session.State) {
	if st.Token == nil || st.Token.Valid() {
		return
	}

	unlock := sess.LockRefresh()
	defer unlock()

	st = sess.State()
	if st.Token == nil || st.Token.Valid() {
		return
	}
	if st.Token.RefreshToken == "" {
		sess.SignOutGeneration(st.Generation)
		return
	}

	// A browser that gives up on the page must not abort the request: dex may
	// already have rotated the refresh token.
	ctx := oidc.ClientContext(context.WithoutCancel(r.Context()), s.http)
	token, err := s.oauth2Config(nil).TokenSource(ctx, st.Token).Token()
	if err != nil {
		slog.Error("refreshing expired token", "err", err)
		sess.SignOutGeneration(st.Generation)
		return
	}

	claims, rawIDToken, err := s.claimsFromToken(ctx, token)
	if err != nil {
		slog.Error("verifying refreshed token", "err", err)
		sess.SignOutGeneration(st.Generation)
		return
	}
	sess.ApplyRefresh(st.Generation, claims, token, rawIDToken)
}

// handleLogin starts the authorization code flow.
func (s *Tester) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("failed to parse form: %v", err), http.StatusBadRequest)
		return
	}

	sess := s.session(w, r)
	scopes := buildScopes(r.Form["extra_scopes"], r.Form["cross_client"])
	s.startAuth(w, r, sess, scopes, r.FormValue("connector_id"), false)
}

// startAuth sends the browser to the provider. Each call gets its own state,
// nonce and PKCE verifier, kept on this browser's session: they are what ties
// the callback back to the request that started it, and reusing them across
// requests would leave nothing to check.
func (s *Tester) startAuth(w http.ResponseWriter, r *http.Request, sess *session.Session, scopes []string, connectorID string, silent bool) {
	if silent {
		// A silent check needs only enough scope to identify the user.
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}

	pending := sess.StartAuth(silent)

	opts := []oauth2.AuthCodeOption{oidc.Nonce(pending.Nonce)}
	if s.pkce {
		opts = append(opts,
			oauth2.SetAuthURLParam("code_challenge", oauth2.S256ChallengeFromVerifier(pending.CodeVerifier)),
			oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		)
	}
	if silent {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "none"))
	}
	if connectorID != "" {
		opts = append(opts, oauth2.SetAuthURLParam("connector_id", connectorID))
	}

	// Providers that do not take offline_access as a scope want a parameter.
	if !s.offlineAsScope && slices.Contains(scopes, oidc.ScopeOfflineAccess) {
		opts = append(opts, oauth2.AccessTypeOffline)
		scopes = withoutScope(scopes, oidc.ScopeOfflineAccess)
	}

	http.Redirect(w, r, s.oauth2Config(scopes).AuthCodeURL(pending.State, opts...), http.StatusSeeOther)
}

// handleAuthCallback finishes an authorization this browser started.
func (s *Tester) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	// A browser without a session started nothing. Not creating one here also
	// keeps a stray callback from replacing the browser's cookie.
	sess := s.existingSession(r)

	var pending *session.PendingAuth
	var ok bool
	if sess != nil {
		pending, ok = sess.TakeAuth(r.FormValue("state"))
	}
	if !ok {
		// A state is good for one callback, so coming back to this URL — the
		// browser's Back button, a reload, a bookmark — finds nothing pending.
		// For a browser that already holds what the callback produced that is
		// not an error, it is the page it is looking for.
		if s.sessionState(r).Last != nil {
			http.Redirect(w, r, "/tokens", http.StatusSeeOther)
			return
		}
		http.Error(w, "no authorization in progress for this state — a callback is good once, so start the flow again", http.StatusBadRequest)
		return
	}

	// A silent check answers a question, so its failure is a result: the
	// provider has no session for this browser, and neither should the app.
	if pending.Silent {
		sess.MarkChecked()

		if r.FormValue("error") != "" {
			// The provider has no session for this browser. Whether it never had
			// one or has just been told to end it, the app has no business
			// showing a signed-in user either way.
			sess.SignOut()
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}

		if err := s.completeAuth(w, r, sess, pending); err != nil {
			slog.Error("silent session check", "err", err)
			sess.SignOut()
		}
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	if errMsg := r.FormValue("error"); errMsg != "" {
		http.Error(w, errMsg+": "+r.FormValue("error_description"), http.StatusBadRequest)
		return
	}

	if err := s.completeAuth(w, r, sess, pending); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// The result lives at its own address rather than at the callback: a page
	// rendered on a URL that carries a one-use code is a page that cannot be
	// reloaded or come back to.
	st := sess.State()
	sess.RememberTokens(fromOAuth2("Authorization code", st.Token, st.IDToken))
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}

// completeAuth exchanges the code and records the sign-in.
func (s *Tester) completeAuth(w http.ResponseWriter, r *http.Request, sess *session.Session, pending *session.PendingAuth) error {
	code := r.FormValue("code")
	if code == "" {
		return fmt.Errorf("no code in callback: %q", r.URL.RawQuery)
	}

	ctx := oidc.ClientContext(r.Context(), s.http)

	var opts []oauth2.AuthCodeOption
	if s.pkce {
		opts = append(opts, oauth2.VerifierOption(pending.CodeVerifier))
	}

	token, err := s.oauth2Config(nil).Exchange(ctx, code, opts...)
	if err != nil {
		return fmt.Errorf("failed to get token: %v", err)
	}

	claims, rawIDToken, err := s.claimsFromToken(r.Context(), token)
	if err != nil {
		return err
	}

	// The nonce ties the ID token to the authorization this browser started.
	idToken, err := s.verifier.Verify(r.Context(), rawIDToken)
	if err == nil && idToken.Nonce != pending.Nonce {
		return fmt.Errorf("id token nonce does not match the authorization request")
	}

	// A silent check confirms who is signed in; it does not re-issue the
	// sign-in. Its token set is narrower than the one the flow asked for — no
	// offline_access, so no refresh token — and storing it would quietly cost
	// the app the refresh token it already had.
	if pending.Silent && sess.State().SignedIn() {
		sess.Confirm(claims)
		return nil
	}

	sess.SignIn(claims, token, rawIDToken)
	// A new ID on sign-in, silent or not, keeps a cookie planted beforehand from
	// following the user into the signed-in session.
	s.sessions.Rotate(w, sess, s.secureCookies())
	return nil
}

// claimsFromToken verifies the ID token in a token response and returns its
// claims. A response without one is not an error for every grant, so callers
// that can live without it check the returned raw token instead.
func (s *Tester) claimsFromToken(ctx context.Context, token *oauth2.Token) (*session.UserClaims, string, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, "", fmt.Errorf("no id_token in token response")
	}

	idToken, err := s.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, "", fmt.Errorf("failed to verify ID token: %v", err)
	}

	var claims session.UserClaims
	if err := idToken.Claims(&claims); err != nil {
		return nil, "", fmt.Errorf("failed to decode ID token claims: %v", err)
	}
	return &claims, rawIDToken, nil
}

// handleLogout ends the app's session and, when the provider supports it, the
// provider's session too.
func (s *Tester) handleLogout(w http.ResponseWriter, r *http.Request) {
	var idToken string
	if sess := s.existingSession(r); sess != nil {
		idToken = sess.SignOut()
	}

	if s.endSessionEndpoint == "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	logoutURL, err := url.Parse(s.endSessionEndpoint)
	if err != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	q := logoutURL.Query()
	if idToken != "" {
		q.Set("id_token_hint", idToken)
	}
	if appURL, err := url.Parse(s.redirectURI); err == nil {
		appURL.Path = "/"
		appURL.RawQuery = ""
		q.Set("post_logout_redirect_uri", appURL.String())
	}
	logoutURL.RawQuery = q.Encode()

	http.Redirect(w, r, logoutURL.String(), http.StatusFound)
}

func withoutScope(scopes []string, drop string) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

// buildScopes assembles the scope list for an authorization request.
func buildScopes(extraScopes, crossClients []string) []string {
	scopes := []string{oidc.ScopeOpenID}
	seen := map[string]bool{oidc.ScopeOpenID: true}

	for _, scope := range extraScopes {
		if scope != "" && !seen[scope] {
			scopes = append(scopes, scope)
			seen[scope] = true
		}
	}
	for _, client := range crossClients {
		if client != "" {
			scopes = append(scopes, "audience:server:client_id:"+client)
		}
	}
	return scopes
}
