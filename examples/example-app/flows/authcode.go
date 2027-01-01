package flows

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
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
		// A silent check needs only enough scope to identify the user.
		s.startAuth(w, r, sess, authOptions{
			Scopes:       []string{"profile", "email"},
			Prompt:       "none",
			ResponseType: responseTypeCode,
			PKCE:         s.defaultPKCE(),
			silent:       true,
		})
		return
	}

	data := IndexPageData{
		Page:            page(navFlows, ""),
		ScopesSupported: s.scopesSupported,
		PKCE:            s.defaultPKCE() != pkceOff,
		SessionCheck:    s.sessionCheckInterval,

		ProviderSessions: s.providerSessions(),

		PromptValues:  promptValues,
		ResponseTypes: s.responseTypeChoices(),
		PKCEChoices:   s.pkceChoices(),
		DefaultPKCE:   s.defaultPKCE(),

		DeviceSupported: s.provider.Endpoint().DeviceAuthURL != "" && s.supportsGrant(grantDeviceCode),

		ClientID: s.clientID,
		Public:   s.public(),
	}
	for _, g := range grants {
		switch {
		case !g.offered(s.Client):
		case g.refusal(s.Client) != "":
			data.Hidden = append(data.Hidden, g.refusal(s.Client))
		default:
			data.Grants = append(data.Grants, g)
		}
	}
	if st.SignedIn() {
		data.User = st.Claims
		data.HasIDToken = st.IDToken != ""
		data.Token = tokenSummary(st.Token, st.IDToken)
	}

	s.web.Render(w, "index", data)
}

// shouldCheckProvider decides whether to spend a redirect confirming the
// session with the provider: for a signed-in browser once the app's answer has
// gone stale, and for a browser that has not asked at all, which is how the app
// picks up a session someone already has with dex.
//
// A provider without sessions, which advertises no end_session_endpoint, refuses
// every prompt=none request, so it is never asked.
func (s *Tester) shouldCheckProvider(st session.State) bool {
	if s.sessionCheckInterval <= 0 || !s.providerSessions() {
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

// expired reports whether a sign-in's token is due for renewal. A sign-in from
// the implicit flow may hold no access token, so only the expiry counts.
func expired(token *oauth2.Token) bool {
	return token != nil && !token.Expiry.IsZero() && time.Until(token.Expiry) < 10*time.Second
}

// refreshIfExpired renews an expired access token, and ends the app's session
// if the provider will not renew it: a refresh token dex has revoked is as good
// an answer as a failed session check.
//
// dex rotates refresh tokens, so concurrent page loads take turns, and the
// result is dropped if the session signed in or out while the request ran.
func (s *Tester) refreshIfExpired(r *http.Request, sess *session.Session, st session.State) {
	if !expired(st.Token) {
		return
	}

	unlock := sess.LockRefresh()
	defer unlock()

	st = sess.State()
	if !expired(st.Token) {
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

// handleLogin starts an authorization with the options of the front page.
func (s *Tester) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("failed to parse form: %v", err), http.StatusBadRequest)
		return
	}

	sess := s.session(w, r)
	o, err := s.parseAuthOptions(r.PostForm, sess.State().IDToken)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.startAuth(w, r, sess, o)
}

// takeAuth returns the authorization a response's state belongs to. When there
// is none it writes the response and reports false.
func (s *Tester) takeAuth(w http.ResponseWriter, r *http.Request, state string) (*session.Session, *session.PendingAuth, bool) {
	// A browser without a session started nothing. Not creating one here also
	// keeps a stray callback from replacing the browser's cookie.
	sess := s.existingSession(r)
	if sess != nil {
		if pending, ok := sess.TakeAuth(state); ok {
			return sess, pending, true
		}
	}

	// A state is good for one callback, so coming back to this URL (the
	// browser's Back button, a reload, a bookmark) finds nothing pending.
	// For a browser that already holds what the callback produced that is
	// not an error, it is the page it is looking for.
	if s.sessionState(r).Last != nil {
		http.Redirect(w, r, "/tokens", http.StatusSeeOther)
	} else {
		http.Error(w, "no authorization in progress for this state: a callback is good once, so start the flow again", http.StatusBadRequest)
	}
	return nil, nil, false
}

// handleAuthCallback finishes an authorization this browser started.
func (s *Tester) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	// With neither, the answer is in the fragment, which only the page can read.
	if q := r.URL.Query(); !q.Has("code") && !q.Has("error") {
		s.web.Render(w, "fragment", FragmentPageData{Page: page(navFlows, "Response"), Action: s.fragmentPath()})
		return
	}

	sess, pending, ok := s.takeAuth(w, r, r.FormValue("state"))
	if !ok {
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

		if err := s.completeSilent(w, r, sess, pending); err != nil {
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

	result, claims, err := s.exchange(r.Context(), r.FormValue("code"), pending)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.signIn(w, sess, claims, result)

	// The result lives at its own address rather than at the callback: a page
	// rendered on a URL that carries a one-use code is a page that cannot be
	// reloaded or come back to.
	result.Grant = "Authorization code"
	result.AuthURL = pending.URL
	sess.RememberTokens(result)
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}

// completeSilent finishes the app's own session check. For a signed-in browser
// it confirms who is signed in and keeps the tokens: the check asks for fewer
// scopes, so its token set has no refresh token.
func (s *Tester) completeSilent(w http.ResponseWriter, r *http.Request, sess *session.Session, pending *session.PendingAuth) error {
	result, claims, err := s.exchange(r.Context(), r.FormValue("code"), pending)
	if err != nil {
		return err
	}
	if sess.State().SignedIn() {
		sess.Confirm(claims)
		return nil
	}
	s.signIn(w, sess, claims, result)
	return nil
}

// exchange redeems an authorization code and verifies the ID token it returns.
func (s *Tester) exchange(ctx context.Context, code string, pending *session.PendingAuth) (*TokenResult, *session.UserClaims, error) {
	if code == "" {
		return nil, nil, fmt.Errorf("no code in callback")
	}

	form := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {s.redirectURI},
	}
	if pending.ChallengeMethod != "" {
		form.Set("code_verifier", pending.CodeVerifier)
	}
	result, err := s.requestToken(ctx, form)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get token: %v", err)
	}
	if result.IDToken == "" {
		return nil, nil, fmt.Errorf("no id_token in token response")
	}
	_, claims, err := s.verifyIDToken(ctx, result.IDToken, pending.Nonce)
	if err != nil {
		return nil, nil, err
	}
	return result, claims, nil
}

// verifyIDToken verifies an ID token answering an authorization request. The
// nonce ties it to the request this browser started.
func (s *Tester) verifyIDToken(ctx context.Context, raw, nonce string) (*oidc.IDToken, *session.UserClaims, error) {
	idToken, claims, err := s.parseIDToken(ctx, raw)
	if err != nil {
		return nil, nil, err
	}
	if idToken.Nonce != nonce {
		return nil, nil, fmt.Errorf("id token nonce does not match the authorization request")
	}
	return idToken, claims, nil
}

// signIn records the sign-in a verified authorization response amounts to.
func (s *Tester) signIn(w http.ResponseWriter, sess *session.Session, claims *session.UserClaims, result *TokenResult) {
	sess.SignIn(claims, toOAuth2(result), result.IDToken)
	// A new ID on sign-in, silent or not, keeps a cookie planted beforehand from
	// following the user into the signed-in session.
	s.sessions.Rotate(w, sess, s.secureCookies())
}

// claimsFromToken verifies the ID token in a token response and returns its
// claims. A response without one is not an error for every grant, so callers
// that can live without it check the returned raw token instead.
func (s *Tester) claimsFromToken(ctx context.Context, token *oauth2.Token) (*session.UserClaims, string, error) {
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, "", fmt.Errorf("no id_token in token response")
	}
	_, claims, err := s.parseIDToken(ctx, rawIDToken)
	if err != nil {
		return nil, "", err
	}
	return claims, rawIDToken, nil
}

// parseIDToken verifies an ID token's signature, issuer, audience and expiry.
func (s *Tester) parseIDToken(ctx context.Context, raw string) (*oidc.IDToken, *session.UserClaims, error) {
	idToken, err := s.verifier.Verify(oidc.ClientContext(ctx, s.http), raw)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to verify ID token: %v", err)
	}
	var claims session.UserClaims
	if err := idToken.Claims(&claims); err != nil {
		return nil, nil, fmt.Errorf("failed to decode ID token claims: %v", err)
	}
	return idToken, &claims, nil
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
