package server_test

import (
	"bufio"
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dexidp/dex/examples/example-app/internal/fakeidp"
	"github.com/dexidp/dex/examples/example-app/server"
	"github.com/dexidp/dex/examples/example-app/session"
)

var alice = fakeidp.User{Subject: "alice-sub", Name: "Alice", Email: "alice@example.com", SessionID: "alice-sid"}

// signedInMarker is on the home page only when the browser is signed in.
const signedInMarker = `id="signed-in-card"`

// testApp is the example app running against a fake provider.
type testApp struct {
	t   *testing.T
	idp *fakeidp.Provider
	url string
}

func newApp(t *testing.T, configure ...func(*server.Options)) *testApp {
	t.Helper()
	return newAppFor(t, fakeidp.New(t), configure...)
}

// newAppFor is newApp for a provider the test has already set up.
func newAppFor(t *testing.T, idp *fakeidp.Provider, configure ...func(*server.Options)) *testApp {
	t.Helper()

	// The redirect URI is needed before the app exists, so take the address first.
	srv := httptest.NewUnstartedServer(nil)
	appURL := "http://" + srv.Listener.Addr().String()

	opts := server.Options{
		ClientID:     fakeidp.ClientID,
		ClientSecret: fakeidp.ClientSecret,
		ListenAddr:   appURL,
		RedirectURI:  appURL + "/callback",
		IssuerURL:    idp.URL(),
		PKCE:         true,
	}
	for _, c := range configure {
		c(&opts)
	}

	app, err := server.New(opts)
	if err != nil {
		srv.Close()
		t.Fatalf("new server: %v", err)
	}
	srv.Config.Handler = app.Handler()
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(app.Close)

	return &testApp{t: t, idp: idp, url: appURL}
}

// browser is an HTTP client with its own cookies. Redirects are followed by hand.
type browser struct {
	app    *testApp
	client *http.Client
}

type response struct {
	status   int
	header   http.Header
	location string
	body     string // HTML entities decoded
	raw      string
}

func (a *testApp) browser() *browser {
	a.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		a.t.Fatal(err)
	}
	return &browser{app: a, client: &http.Client{
		Jar:     jar,
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// do sends a request to the app. target is a path or a full app URL.
func (b *browser) do(method, target string, body io.Reader, headers map[string]string) response {
	t := b.app.t
	t.Helper()

	if strings.HasPrefix(target, "/") {
		target = b.app.url + target
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, target, err)
	}
	return response{
		status:   resp.StatusCode,
		header:   resp.Header,
		location: resp.Header.Get("Location"),
		body:     html.UnescapeString(string(raw)),
		raw:      string(raw),
	}
}

func (b *browser) get(target string) response {
	b.app.t.Helper()
	return b.do(http.MethodGet, target, nil, nil)
}

func (b *browser) post(target string, form url.Values) response {
	b.app.t.Helper()
	return b.do(http.MethodPost, target, strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

// cookie returns the value of the app's session cookie, or "".
func (b *browser) cookie() string {
	u, err := url.Parse(b.app.url)
	if err != nil {
		b.app.t.Fatal(err)
	}
	for _, c := range b.client.Jar.Cookies(u) {
		if c.Name == session.CookieName {
			return c.Value
		}
	}
	return ""
}

// startLogin begins the authorization code flow and returns the provider URL.
func (b *browser) startLogin() string {
	b.app.t.Helper()
	resp := b.post("/login", url.Values{"extra_scopes": {"offline_access"}})
	expectStatus(b.app.t, resp, http.StatusSeeOther)
	return resp.location
}

func (b *browser) signIn(user fakeidp.User) {
	b.app.t.Helper()
	resp := b.get(b.app.idp.Authorize(b.startLogin(), user))
	expectRedirect(b.app.t, resp, http.StatusSeeOther, "/tokens")
}

func (b *browser) expectSignedIn(want bool) {
	t := b.app.t
	t.Helper()
	resp := b.get("/")
	expectStatus(t, resp, http.StatusOK)
	if got := strings.Contains(resp.body, signedInMarker); got != want {
		t.Fatalf("signed in = %v, want %v", got, want)
	}
}

// backchannel delivers a logout token the way the provider would: no cookies.
func (a *testApp) backchannel(token string) response {
	a.t.Helper()
	form := url.Values{}
	if token != "" {
		form.Set("logout_token", token)
	}
	return a.browser().post("/backchannel-logout", form)
}

func expectStatus(t *testing.T, resp response, want int) {
	t.Helper()
	if resp.status != want {
		t.Fatalf("status %d, want %d; body: %s", resp.status, want, resp.body)
	}
}

func expectRedirect(t *testing.T, resp response, status int, location string) {
	t.Helper()
	expectStatus(t, resp, status)
	if resp.location != location {
		t.Fatalf("redirect to %q, want %q", resp.location, location)
	}
}

func expectContains(t *testing.T, resp response, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(resp.body, w) {
			t.Fatalf("body does not contain %q: %s", w, resp.body)
		}
	}
}

func query(t *testing.T, rawURL string) url.Values {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestAuthorizationCode(t *testing.T) {
	app := newApp(t)
	b := app.browser()

	authURL := b.startLogin()
	q := query(t, authURL)
	for _, param := range []string{"state", "nonce", "code_challenge"} {
		if q.Get(param) == "" {
			t.Errorf("authorization request has no %s", param)
		}
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Errorf("code_challenge_method = %q", got)
	}
	if !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
		t.Errorf("scope = %q", q.Get("scope"))
	}

	before := b.cookie()
	expectRedirect(t, b.get(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")
	if after := b.cookie(); before == "" || after == before {
		t.Errorf("session cookie not rotated: %q then %q", before, after)
	}

	tokens := b.get("/tokens")
	expectStatus(t, tokens, http.StatusOK)
	expectContains(t, tokens, `"sub": "alice-sub"`, `"email": "alice@example.com"`, `"sid": "alice-sid"`)

	home := b.get("/")
	expectContains(t, home, signedInMarker, "alice@example.com")
}

func TestCallbackState(t *testing.T) {
	t.Run("unknown state", func(t *testing.T) {
		app := newApp(t)
		b := app.browser()
		b.startLogin()

		expectStatus(t, b.get("/callback?code=x&state=unknown"), http.StatusBadRequest)
		if n := len(app.idp.TokenRequests()); n != 0 {
			t.Errorf("%d token requests, want none", n)
		}
	})

	t.Run("replay", func(t *testing.T) {
		app := newApp(t)
		b := app.browser()
		callback := app.idp.Authorize(b.startLogin(), alice)

		expectRedirect(t, b.get(callback), http.StatusSeeOther, "/tokens")
		expectRedirect(t, b.get(callback), http.StatusSeeOther, "/tokens")
		if n := len(app.idp.TokenRequests()); n != 1 {
			t.Errorf("%d token requests, want 1", n)
		}
	})

	for name, prepare := range map[string]func(*browser){
		"another browser without a cookie": func(*browser) {},
		"another browser with a session":   func(b *browser) { b.startLogin() },
	} {
		t.Run(name, func(t *testing.T) {
			app := newApp(t)
			victim, other := app.browser(), app.browser()
			callback := app.idp.Authorize(victim.startLogin(), alice)
			prepare(other)

			expectStatus(t, other.get(callback), http.StatusBadRequest)
			other.expectSignedIn(false)
			if n := len(app.idp.TokenRequests()); n != 0 {
				t.Errorf("%d token requests, want none", n)
			}
		})
	}
}

func TestWrongNonce(t *testing.T) {
	app := newApp(t)
	app.idp.OverrideNonce("not-the-requested-one")
	b := app.browser()

	resp := b.get(app.idp.Authorize(b.startLogin(), alice))
	expectStatus(t, resp, http.StatusInternalServerError)
	expectContains(t, resp, "nonce")
	b.expectSignedIn(false)
}

// The fake provider refuses a code whose verifier does not match the challenge,
// so a completed sign-in shows the two agree.
func TestPKCE(t *testing.T) {
	for name, pkce := range map[string]bool{"on": true, "off": false} {
		t.Run(name, func(t *testing.T) {
			app := newApp(t, func(o *server.Options) { o.PKCE = pkce })
			b := app.browser()

			authURL := b.startLogin()
			if got := query(t, authURL).Has("code_challenge"); got != pkce {
				t.Errorf("code_challenge sent = %v, want %v", got, pkce)
			}
			expectRedirect(t, b.get(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")

			requests := app.idp.TokenRequests()
			if len(requests) != 1 {
				t.Fatalf("%d token requests, want 1", len(requests))
			}
			if got := requests[0].Has("code_verifier"); got != pkce {
				t.Errorf("code_verifier sent = %v, want %v", got, pkce)
			}
		})
	}
}

// signInExpiring signs in with an access token the app already counts as
// expired, so that the next page load refreshes it.
func (b *browser) signInExpiring(user fakeidp.User) {
	b.app.t.Helper()
	b.app.idp.SetTokenLifetime(1)
	b.signIn(user)
	b.app.idp.SetTokenLifetime(3600)
}

func refreshRequests(idp *fakeidp.Provider) int {
	n := 0
	for _, form := range idp.TokenRequests() {
		if form.Get("grant_type") == "refresh_token" {
			n++
		}
	}
	return n
}

// loadHome requests the home page in the background.
func (b *browser) loadHome() <-chan response {
	done := make(chan response, 1)
	go func() { done <- b.get("/") }()
	return done
}

func TestConcurrentRefresh(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signInExpiring(alice)
	held, release := app.idp.HoldRefreshes()

	first := b.loadHome()
	<-held
	second := b.loadHome()
	// Give the second load time to reach the point where it has to wait.
	time.Sleep(200 * time.Millisecond)
	release()

	for _, done := range []<-chan response{first, second} {
		expectContains(t, <-done, signedInMarker)
	}
	if n := refreshRequests(app.idp); n != 1 {
		t.Errorf("%d refresh requests, want 1", n)
	}
	b.expectSignedIn(true)
}

func TestBackchannelLogoutDuringRefresh(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signInExpiring(alice)
	held, release := app.idp.HoldRefreshes()

	load := b.loadHome()
	<-held
	expectStatus(t, app.backchannel(app.idp.LogoutToken(alice)), http.StatusOK)
	release()

	if resp := <-load; strings.Contains(resp.body, signedInMarker) {
		t.Error("the refresh signed the browser back in")
	}
	b.expectSignedIn(false)
}

// deliver plays the browser arriving at a callback URL. For a response in the
// fragment it does what the callback page's script does.
func (b *browser) deliver(callbackURL string) response {
	t := b.app.t
	t.Helper()
	u, err := url.Parse(callbackURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Fragment == "" {
		return b.get(callbackURL)
	}
	params, err := url.ParseQuery(u.EscapedFragment())
	if err != nil {
		t.Fatal(err)
	}
	u.Fragment, u.RawFragment = "", ""
	page := b.get(u.String())
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page, `data-action="/callback/fragment"`)
	return b.post("/callback/fragment", params)
}

// loginURL starts the flow with the given options and returns the provider URL.
func (b *browser) loginURL(options url.Values) string {
	b.app.t.Helper()
	resp := b.post("/login", options)
	expectStatus(b.app.t, resp, http.StatusSeeOther)
	return resp.location
}

func TestAuthorizationRequestOptions(t *testing.T) {
	app := newApp(t)
	b := app.browser()

	plain := query(t, b.loginURL(nil))
	for _, param := range []string{"prompt", "max_age", "login_hint", "id_token_hint", "connector_id"} {
		if plain.Has(param) {
			t.Errorf("%s sent without being set", param)
		}
	}
	if got := plain.Get("response_type"); got != "code" {
		t.Errorf("response_type = %q, want code", got)
	}

	b.signIn(alice)
	set := query(t, b.loginURL(url.Values{
		"prompt":        {"login"},
		"max_age":       {"60"},
		"login_hint":    {"bob@example.com"},
		"id_token_hint": {"  pasted.id.token  "},
		"connector_id":  {"mock"},
		"extra_scopes":  {"email"},
		"cross_client":  {"peer"},
	}))
	for param, want := range map[string]string{
		"prompt":       "login",
		"max_age":      "60",
		"login_hint":   "bob@example.com",
		"connector_id": "mock",
		"scope":        "openid email audience:server:client_id:peer",
	} {
		if got := set.Get(param); got != want {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
	if got := set.Get("id_token_hint"); got != "pasted.id.token" {
		t.Errorf("id_token_hint = %q, want the pasted value", got)
	}
	if query(t, b.loginURL(url.Values{"id_token_hint": {""}})).Has("id_token_hint") {
		t.Error("an empty id_token_hint was sent")
	}

	// The front page offers the token the app holds.
	if !regexp.MustCompile(`name="id_token_hint"[^>]*>[^<]+</textarea>`).MatchString(b.get("/").raw) {
		t.Error("id_token_hint is not prefilled")
	}

	bare := query(t, b.loginURL(url.Values{"no_scope": {"1"}, "extra_scopes": {"email", "offline_access"}}))
	if bare.Has("scope") {
		t.Errorf("scope = %q, want none sent", bare.Get("scope"))
	}

	expectStatus(t, b.post("/login", url.Values{"prompt": {"bogus"}}), http.StatusBadRequest)
}

func TestFragmentResponses(t *testing.T) {
	tests := []struct {
		responseType string
		grant        string
		signedIn     bool
		codeExchange bool
	}{
		{responseType: "id_token", grant: "Implicit (id_token)", signedIn: true},
		{responseType: "id_token token", grant: "Implicit (id_token token)", signedIn: true},
		{responseType: "code id_token", grant: "Hybrid (code id_token)", signedIn: true, codeExchange: true},
		{responseType: "token", grant: "Implicit (token)"},
	}

	for _, tc := range tests {
		t.Run(tc.responseType, func(t *testing.T) {
			app := newApp(t)
			b := app.browser()

			authURL := b.loginURL(url.Values{"response_type": {tc.responseType}})
			expectRedirect(t, b.deliver(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")

			tokens := b.get("/tokens")
			expectContains(t, tokens, tc.grant, "Fragment response", "Authorization request")
			if tc.codeExchange {
				expectContains(t, tokens, "Token endpoint response", "Token request")
			}
			if got := len(app.idp.TokenRequests()) == 1; got != tc.codeExchange {
				t.Errorf("code exchanged = %v, want %v", got, tc.codeExchange)
			}
			// The second load is past any refresh of a sign-in without an access token.
			b.expectSignedIn(tc.signedIn)
			b.expectSignedIn(tc.signedIn)
		})
	}
}

func TestFragmentRefused(t *testing.T) {
	t.Run("wrong state", func(t *testing.T) {
		app := newApp(t)
		b := app.browser()
		callback := app.idp.Authorize(b.loginURL(url.Values{"response_type": {"id_token"}}), alice)

		resp := b.deliver(strings.Replace(callback, "state=", "state=x", 1))
		expectStatus(t, resp, http.StatusBadRequest)
		b.expectSignedIn(false)
	})

	t.Run("another browser", func(t *testing.T) {
		app := newApp(t)
		victim, other := app.browser(), app.browser()
		callback := app.idp.Authorize(victim.loginURL(url.Values{"response_type": {"id_token"}}), alice)

		expectStatus(t, other.deliver(callback), http.StatusBadRequest)
		other.expectSignedIn(false)
	})

	t.Run("wrong nonce", func(t *testing.T) {
		app := newApp(t)
		app.idp.OverrideNonce("not-the-requested-one")
		b := app.browser()
		authURL := b.loginURL(url.Values{"response_type": {"id_token"}})

		resp := b.deliver(app.idp.Authorize(authURL, alice))
		expectStatus(t, resp, http.StatusBadRequest)
		expectContains(t, resp, "nonce")
		b.expectSignedIn(false)
	})

	t.Run("swapped access token", func(t *testing.T) {
		app := newApp(t)
		b := app.browser()
		authURL := b.loginURL(url.Values{"response_type": {"id_token token"}})
		callback := app.idp.Authorize(authURL, alice)

		resp := b.deliver(strings.Replace(callback, "access_token=", "access_token=x", 1))
		expectStatus(t, resp, http.StatusBadRequest)
		expectContains(t, resp, "access token does not match")
		b.expectSignedIn(false)
	})
}

func TestPKCEPerRequest(t *testing.T) {
	for _, method := range []string{"off", "plain", "S256"} {
		t.Run(method, func(t *testing.T) {
			app := newApp(t)
			b := app.browser()

			authURL := b.loginURL(url.Values{"pkce": {method}})
			q := query(t, authURL)
			expectRedirect(t, b.get(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")

			requests := app.idp.TokenRequests()
			if len(requests) != 1 {
				t.Fatalf("%d token requests, want 1", len(requests))
			}
			challenge, verifier := q.Get("code_challenge"), requests[0].Get("code_verifier")
			switch method {
			case "off":
				if challenge != "" || verifier != "" {
					t.Errorf("challenge %q, verifier %q, want neither", challenge, verifier)
				}
			case "plain":
				if challenge == "" || challenge != verifier || q.Get("code_challenge_method") != "plain" {
					t.Errorf("challenge %q, verifier %q", challenge, verifier)
				}
			case "S256":
				if challenge == "" || challenge == verifier {
					t.Errorf("challenge %q, verifier %q", challenge, verifier)
				}
			}
		})
	}
}

// The token page shows what a direct grant sent, without the secrets in it.
func TestTokenRequestIsRedacted(t *testing.T) {
	app := newApp(t)
	resp := app.browser().post("/grant/password", url.Values{"username": {"bob@example.com"}, "password": {fakeidp.Password}})
	expectStatus(t, resp, http.StatusOK)
	// The password is the same word as the grant type, so look at its own row.
	expectContains(t, resp, "Token request", "bob@example.com", `<div class="k">password</div><div class="v mono">(hidden)</div>`)
}

func TestPublicClient(t *testing.T) {
	idp := fakeidp.New(t)
	idp.MakePublic()
	app := newAppFor(t, idp, func(o *server.Options) { o.ClientSecret, o.PKCE = "", false })
	b := app.browser()

	home := b.get("/")
	expectContains(t, home, "public client", "needs a client secret")
	for _, link := range []string{`href="/grant/client-credentials"`, `href="/grant/id-jag"`} {
		if strings.Contains(home.raw, link) {
			t.Errorf("%s offered to a public client", link)
		}
	}
	expectStatus(t, b.post("/grant/client-credentials", nil), http.StatusBadRequest)

	// PKCE is not optional without a secret, whatever the flag and the form say.
	authURL := b.loginURL(url.Values{"pkce": {"off"}, "extra_scopes": {"offline_access"}})
	if got := query(t, authURL).Get("code_challenge_method"); got != "S256" {
		t.Errorf("code_challenge_method = %q, want S256", got)
	}
	idp.SetTokenLifetime(1)
	expectRedirect(t, b.get(idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")
	idp.SetTokenLifetime(3600)

	// The fake provider refuses a secret or an Authorization header.
	b.expectSignedIn(true)
	if n := refreshRequests(idp); n != 1 {
		t.Errorf("%d refresh requests, want 1", n)
	}
	expectContains(t, b.post("/tools/introspect", url.Values{"token": {"unknown"}}), "is not active")

	device := app.browser()
	idp.ApproveDevice(device.startDevice(), alice)
	device.pollDevice()
	expectRedirect(t, device.get("/device/result"), http.StatusSeeOther, "/tokens")

	for _, form := range idp.TokenRequests() {
		if form.Has("client_secret") {
			t.Errorf("client_secret sent with %s", form.Get("grant_type"))
		}
	}
}

func TestIDJAG(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	expectContains(t, b.get("/"), "Identity assertion (ID-JAG)")
	form := b.get("/grant/id-jag")
	match := regexp.MustCompile(`(?s)name="subject_token"[^>]*>([^<]+)</textarea>`).FindStringSubmatch(form.raw)
	if match == nil {
		t.Fatalf("the ID token is not filled in: %s", form.body)
	}

	resp := b.post("/grant/id-jag", url.Values{"subject_token": {match[1]}, "audience": {"https://chat.test/"}, "scope": {"chat.read"}})
	expectStatus(t, resp, http.StatusOK)
	expectContains(t, resp, "Issued token header", `"typ": "oauth-id-jag+jwt"`, `"aud": "https://chat.test/"`)

	requests := app.idp.TokenRequests()
	sent := requests[len(requests)-1]
	for param, want := range map[string]string{
		"requested_token_type": "urn:ietf:params:oauth:token-type:id-jag",
		"subject_token_type":   "urn:ietf:params:oauth:token-type:id_token",
		"audience":             "https://chat.test/",
		"scope":                "chat.read",
	} {
		if got := sent.Get(param); got != want {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
	if sent.Has("resource") || sent.Has("connector_id") {
		t.Errorf("empty fields were sent: %v", sent)
	}
}

func TestIDJAGNotAdvertised(t *testing.T) {
	idp := fakeidp.New(t)
	idp.DisableIDJAG()
	b := newAppFor(t, idp).browser()

	if strings.Contains(b.get("/").raw, `href="/grant/id-jag"`) {
		t.Error("ID-JAG offered without being advertised")
	}
}

func TestProviderTools(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	// A tool with nothing to ask answers on the first load.
	resp := b.get("/tools/discovery")
	expectStatus(t, resp, http.StatusOK)
	if strings.Contains(resp.raw, `action="/tools/discovery"`) {
		t.Error("discovery still asks before it answers")
	}
	expectContains(t, resp, "Sessions and end_session: on", "Back-channel logout: off", "ID-JAG: on", "jwks_uri")

	resp = b.post("/tools/keys", url.Values{"token": {app.idp.IDToken(alice, "")}})
	expectStatus(t, resp, http.StatusOK)
	expectContains(t, resp, "signed with key test-key", `"kty": "RSA"`)

	expectContains(t, b.post("/tools/keys", nil), "Keys in the set: 1.")
}

// recheck waits until a signed-in browser is sent to the provider again.
func recheck(t *testing.T, b *browser) string {
	t.Helper()
	// The app trusts a fresh answer for a moment.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if resp := b.get("/"); resp.status == http.StatusSeeOther {
			return resp.location
		}
		if time.Now().After(deadline) {
			t.Fatal("the app never re-checked the session")
		}
	}
}

func TestSilentCheckAnswers(t *testing.T) {
	checking := func(o *server.Options) { o.SessionCheckInterval = time.Hour }

	t.Run("an error other than login_required keeps the sign-in", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()
		b.signIn(alice)

		callback := app.idp.Refuse(recheck(t, b), "interaction_required")
		expectRedirect(t, b.get(callback), http.StatusFound, "/")
		expectContains(t, b.get("/"), signedInMarker)
	})

	t.Run("login_required ends it and says why", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()
		b.signIn(alice)

		callback := app.idp.LoginRequired(recheck(t, b))
		expectRedirect(t, b.get(callback), http.StatusFound, "/")
		expectContains(t, b.get("/"), "dex no longer has the session")
		expectContains(t, b.get("/tokens"), "No result yet")
	})

	t.Run("another user signed in at the provider", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()
		b.signIn(alice)

		bob := fakeidp.User{Subject: "bob-sub", Name: "Bob", Email: "bob@example.com", SessionID: "sid-bob"}
		expectRedirect(t, b.get(app.idp.Authorize(recheck(t, b), bob)), http.StatusFound, "/")
		expectContains(t, b.get("/"), signedInMarker, "bob@example.com")
		// alice's tokens are not shown beside bob's claims.
		expectContains(t, b.get("/tokens"), "No result yet")
	})

	t.Run("a browser that is not signed in keeps its last result", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()
		expectStatus(t, b.post("/grant/client-credentials", url.Values{"scopes": {"openid"}}), http.StatusOK)

		callback := app.idp.LoginRequired(silentCheck(t, b))
		expectRedirect(t, b.get(callback), http.StatusFound, "/")
		expectContains(t, b.get("/tokens"), "Last result: Client credentials")
	})
}

func TestSignOutReason(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)
	b.post("/logout", nil)
	expectContains(t, b.get("/"), "App session ended: you pressed Log out")

	b.signIn(alice)
	if strings.Contains(b.get("/").body, "App session ended") {
		t.Error("a reason is shown beside a sign-in")
	}
	expectStatus(t, app.backchannel(app.idp.LogoutToken(alice)), http.StatusOK)
	expectContains(t, b.get("/"), "back-channel logout", alice.SessionID)
}

func TestErrorPage(t *testing.T) {
	app := newApp(t)
	b := app.browser()

	t.Run("refused grant returns to the form as submitted", func(t *testing.T) {
		resp := b.post("/grant/password", url.Values{
			"username": {"typed@example.com"}, "password": {"not-the-password"}, "scopes": {"openid", "added:scope"},
		})
		expectStatus(t, resp, http.StatusBadRequest)
		expectContains(t, resp, "invalid_grant", "</html>", "HTTP status from dex", "400 Bad Request", `href="/grant/password?retry=1"`, "Change and retry")
		if strings.Contains(resp.body, "not-the-password") {
			t.Error("the error page shows the password")
		}
		form := b.get("/grant/password?retry=1")
		expectContains(t, form, `value="typed@example.com"`, `value="added:scope"`)
		if strings.Contains(form.body, "not-the-password") {
			t.Error("the password is put back")
		}
	})

	t.Run("refused authorization returns to the front page as submitted", func(t *testing.T) {
		authURL := b.loginURL(url.Values{
			"extra_scopes": {"added:scope"}, "cross_client": {"other-app"}, "connector_id": {"typed-connector"},
			"pkce": {"plain"},
		})
		q := query(t, authURL)
		resp := b.get("/callback?error=access_denied&error_description=nope&state=" + q.Get("state"))
		expectStatus(t, resp, http.StatusBadRequest)
		expectContains(t, resp, "access_denied", "nope", "typed-connector", `href="/?retry=1"`)
		expectOwnError(t, resp, true)
		if strings.Contains(resp.body, q.Get("code_challenge")) {
			t.Error("the error page shows the code verifier")
		}
		expectContains(t, b.get("/?retry=1"), `value="added:scope"`, `value="other-app"`, `value="typed-connector"`)
	})

	t.Run("not found", func(t *testing.T) {
		for _, path := range []string{"/grant/nope", "/tools/nope", "/no-such-page"} {
			resp := b.get(path)
			expectStatus(t, resp, http.StatusNotFound)
			expectContains(t, resp, "</html>")
			expectOwnError(t, resp, false)
			if strings.Contains(resp.raw, `href="/" aria-current="page">Authorization code`) {
				t.Errorf("GET %s marks a navigation item", path)
			}
		}
	})

	t.Run("redirect error in the fragment", func(t *testing.T) {
		state := query(t, b.loginURL(url.Values{"response_type": {"id_token"}})).Get("state")
		resp := b.deliver("/callback#error=access_denied&state=" + state)
		expectStatus(t, resp, http.StatusBadRequest)
		expectOwnError(t, resp, true)
	})

	t.Run("the app's own errors", func(t *testing.T) {
		for _, resp := range []response{
			b.get("/callback?code=x&state=unknown"),
			b.post("/login", url.Values{"prompt": {"nope"}}),
		} {
			expectStatus(t, resp, http.StatusBadRequest)
			expectOwnError(t, resp, false)
		}
	})

	t.Run("device page without a flow", func(t *testing.T) {
		expectRedirect(t, b.get("/device"), http.StatusSeeOther, "/device/new")
	})

	t.Run("reloading a failed callback does not show an earlier success", func(t *testing.T) {
		b := app.browser()
		b.signIn(alice)
		callback := "/callback?error=access_denied&state=" + query(t, b.startLogin()).Get("state")
		expectStatus(t, b.get(callback), http.StatusBadRequest)
		expectStatus(t, b.get(callback), http.StatusBadRequest)
	})
}

// expectOwnError checks an error page shows no status of the provider's, and
// says "redirect" only for an error that came back on one.
func expectOwnError(t *testing.T, resp response, redirected bool) {
	t.Helper()
	if strings.Contains(resp.body, "HTTP status") {
		t.Errorf("shows a status the provider did not send: %s", resp.body)
	}
	if got := strings.Contains(resp.body, "back on the redirect"); got != redirected {
		t.Errorf("says it came on the redirect: %v, want %v", got, redirected)
	}
}

func TestRememberedForm(t *testing.T) {
	app := newApp(t, func(o *server.Options) { o.SessionCheckInterval = time.Hour })
	b := app.browser()
	// The first load's session check, so that it is out of the way.
	expectRedirect(t, b.get(app.idp.LoginRequired(silentCheck(t, b))), http.StatusFound, "/")
	run := func(options url.Values) {
		t.Helper()
		authURL := b.loginURL(options)
		expectRedirect(t, b.deliver(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")
	}
	const reset, hint = `href="/?reset=1"`, `name="id_token_hint" rows="4">`
	options := url.Values{
		"extra_scopes": {"added:scope"}, "cross_client": {"other-app"}, "connector_id": {"typed-connector"},
		"id_token_hint": {"pasted.id.token"},
	}

	run(options)
	home := b.get("/")
	expectContains(t, home, `value="added:scope"`, `value="other-app"`, `value="typed-connector"`, reset)
	if strings.Contains(home.body, "pasted.id.token") || strings.Contains(home.raw, hint+"<") {
		t.Error("the hint is not the token held now")
	}

	// The silent check leaves the values alone.
	expectRedirect(t, b.get(app.idp.Authorize(recheck(t, b), alice)), http.StatusFound, "/")
	expectContains(t, b.get("/"), `value="typed-connector"`)

	// A failed run afterwards does not lose them.
	state := query(t, b.loginURL(options)).Get("state")
	expectStatus(t, b.get("/callback?error=access_denied&state="+state), http.StatusBadRequest)
	expectContains(t, b.get("/"), `value="typed-connector"`)

	options.Set("id_token_hint", "")
	run(options)
	expectContains(t, b.get("/"), hint+"</textarea>")

	expectRedirect(t, b.get("/?reset=1"), http.StatusSeeOther, "/")
	if home := b.get("/"); strings.Contains(home.body, "typed-connector") || strings.Contains(home.raw, reset) {
		t.Error("reset kept the values")
	}

	run(options)
	b.post("/logout", nil)
	if strings.Contains(b.get("/?retry=1").body, "typed-connector") {
		t.Error("sign-out kept the values")
	}
}

func TestRetryIsNotInterrupted(t *testing.T) {
	app := newApp(t, func(o *server.Options) { o.SessionCheckInterval = time.Hour })
	b := app.browser()
	b.signIn(alice)
	recheck(t, b) // a check is due

	state := query(t, b.loginURL(url.Values{"connector_id": {"typed-connector"}})).Get("state")
	expectStatus(t, b.get("/callback?error=access_denied&state="+state), http.StatusBadRequest)
	page := b.get("/?retry=1")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page, `value="typed-connector"`)
}

func TestRememberedHint(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	run := func() {
		t.Helper()
		authURL := b.loginURL(url.Values{"id_token_hint": {""}})
		expectRedirect(t, b.get(app.idp.Authorize(authURL, alice)), http.StatusSeeOther, "/tokens")
	}
	empty := `name="id_token_hint" rows="4"></textarea>`

	// Sent with no token to clear: the one held now is filled in.
	run()
	if strings.Contains(b.get("/").raw, empty) {
		t.Error("an empty hint was remembered, though there was no token to clear")
	}
	// Sent empty while a token was held: cleared on purpose.
	run()
	expectContains(t, b.get("/"), empty)
}

func TestSessionCard(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	expectContains(t, b.get("/grant/password"), "Not signed in")
	b.signIn(alice)

	pages := []response{
		b.get("/"), b.get("/device/new"), b.get("/grant/refresh"), b.get("/tokens"),
		b.get("/tools/introspect"), b.post("/tools/keys", nil), b.get("/no-such-page"), b.get("/callback"),
		b.post("/grant/client-credentials", url.Values{"scopes": {"openid"}}),
	}
	for i, page := range pages {
		if !strings.Contains(page.body, signedInMarker) || !strings.Contains(page.body, alice.Email) {
			t.Errorf("page %d has no sign-in card", i)
		}
	}
	if strings.Contains(b.get("/admin").body, "signed-out-card") {
		t.Error("an admin page has the card")
	}
}

// A page that connects after the logout, having been hidden or still loading,
// is told at once. A new sign-in is owed nothing.
func TestEventStreamAfterLogout(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)
	expectStatus(t, app.backchannel(app.idp.LogoutToken(alice)), http.StatusOK)

	told := func(wait time.Duration) bool {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, app.url+"/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := b.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
			if lines.Text() == "event: backchannel-logout" {
				return true
			}
		}
		return false
	}
	if !told(5 * time.Second) {
		t.Error("a late stream was not told of the logout")
	}
	b.signIn(alice)
	if told(300 * time.Millisecond) {
		t.Error("a signed-in browser was told of an earlier logout")
	}
}

// silentCheck loads the home page and expects to be sent to the provider.
func silentCheck(t *testing.T, b *browser) string {
	t.Helper()
	resp := b.get("/")
	expectStatus(t, resp, http.StatusSeeOther)
	if got := query(t, resp.location).Get("prompt"); got != "none" {
		t.Fatalf("prompt = %q, want none", got)
	}
	return resp.location
}

func TestSilentCheck(t *testing.T) {
	checking := func(o *server.Options) { o.SessionCheckInterval = time.Hour }

	t.Run("no provider session", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()

		callback := app.idp.LoginRequired(silentCheck(t, b))
		expectRedirect(t, b.get(callback), http.StatusFound, "/")
		// A second redirect here would be a loop.
		b.expectSignedIn(false)
		b.expectSignedIn(false)
	})

	t.Run("provider session", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()

		authURL := silentCheck(t, b)
		before := b.cookie()
		expectRedirect(t, b.get(app.idp.Authorize(authURL, alice)), http.StatusFound, "/")
		if after := b.cookie(); after == before {
			t.Error("session cookie not rotated when the check signed the browser in")
		}
		b.expectSignedIn(true)
	})

	t.Run("already signed in", func(t *testing.T) {
		app := newApp(t, checking)
		b := app.browser()
		b.signIn(alice)
		before := b.cookie()

		// The app trusts a fresh answer for a moment, so wait for it to ask again.
		var resp response
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			resp = b.get("/")
			if resp.status == http.StatusSeeOther {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the app never re-checked the session")
			}
		}

		expectRedirect(t, b.get(app.idp.Authorize(resp.location, alice)), http.StatusFound, "/")
		if after := b.cookie(); after != before {
			t.Error("session cookie rotated by a check of a signed-in browser")
		}
		home := b.get("/")
		expectContains(t, home, signedInMarker, "held") // the refresh token survives
	})
}

func TestProviderWithoutSessions(t *testing.T) {
	idp := fakeidp.New(t)
	idp.DisableSessions()
	app := newAppFor(t, idp, func(o *server.Options) { o.SessionCheckInterval = time.Hour })
	b := app.browser()

	expectStatus(t, b.get("/"), http.StatusOK)

	b.signIn(alice)
	// Past the time a fresh answer is taken for granted, when a check would run.
	time.Sleep(2500 * time.Millisecond)
	for range 2 {
		home := b.get("/")
		expectStatus(t, home, http.StatusOK)
		expectContains(t, home, signedInMarker, "The provider has no sessions")
	}
}

func TestBackchannelLogout(t *testing.T) {
	without := func(claim string) func(*fakeidp.Provider) string {
		return func(idp *fakeidp.Provider) string {
			claims := idp.LogoutClaims(alice)
			delete(claims, claim)
			return idp.Sign(claims)
		}
	}
	with := func(claim string, value any) func(*fakeidp.Provider) string {
		return func(idp *fakeidp.Provider) string {
			claims := idp.LogoutClaims(alice)
			claims[claim] = value
			return idp.Sign(claims)
		}
	}

	tests := []struct {
		name     string
		token    func(*fakeidp.Provider) string
		status   int
		signedIn bool
	}{
		{name: "valid", token: func(p *fakeidp.Provider) string { return p.LogoutToken(alice) }, status: http.StatusOK},
		{name: "subject only", token: without("sid"), status: http.StatusOK},
		{name: "another session", token: with("sid", "other-sid"), status: http.StatusOK, signedIn: true},
		{name: "ID token", token: func(p *fakeidp.Provider) string { return p.IDToken(alice, "") }, status: http.StatusBadRequest, signedIn: true},
		{name: "no events", token: without("events"), status: http.StatusBadRequest, signedIn: true},
		{name: "nonce", token: with("nonce", "n"), status: http.StatusBadRequest, signedIn: true},
		{name: "wrong audience", token: with("aud", "someone-else"), status: http.StatusBadRequest, signedIn: true},
		{name: "bad signature", token: func(p *fakeidp.Provider) string { return p.SignWithUnknownKey(p.LogoutClaims(alice)) }, status: http.StatusBadRequest, signedIn: true},
		{name: "missing token", token: func(*fakeidp.Provider) string { return "" }, status: http.StatusBadRequest, signedIn: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(t)
			b := app.browser()
			b.signIn(alice)

			expectStatus(t, app.backchannel(tc.token(app.idp)), tc.status)
			b.expectSignedIn(tc.signedIn)
		})
	}
}

func TestEventStream(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, app.url+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The response headers arrive once the app is watching the session.
	resp, err := b.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type %q", got)
	}

	expectStatus(t, app.backchannel(app.idp.LogoutToken(alice)), http.StatusOK)

	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if lines.Text() == "event: backchannel-logout" {
			return
		}
	}
	t.Fatalf("no logout event: %v", lines.Err())
}

func TestLogout(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	if status := b.get("/logout").status; status != http.StatusMethodNotAllowed && status != http.StatusNotFound {
		t.Errorf("GET /logout: status %d", status)
	}
	b.expectSignedIn(true)

	resp := b.post("/logout", nil)
	expectStatus(t, resp, http.StatusFound)
	if !strings.HasPrefix(resp.location, app.idp.URL()+"/logout?") {
		t.Fatalf("redirect to %q, want the end session endpoint", resp.location)
	}
	q := query(t, resp.location)
	if q.Get("id_token_hint") == "" {
		t.Error("no id_token_hint")
	}
	if got := q.Get("post_logout_redirect_uri"); got != app.url+"/" {
		t.Errorf("post_logout_redirect_uri = %q", got)
	}
	b.expectSignedIn(false)
}

func TestCrossSiteLogin(t *testing.T) {
	app := newApp(t)
	resp := app.browser().do(http.MethodPost, "/login", nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	expectStatus(t, resp, http.StatusForbidden)
}

var refreshTokenField = regexp.MustCompile(`name="refresh_token" value="([^"]+)"`)

func TestDirectGrants(t *testing.T) {
	password := url.Values{"username": {"bob@example.com"}, "password": {fakeidp.Password}, "scopes": {"openid", "offline_access"}}

	tests := []struct {
		name string
		path string
		form func(*browser) url.Values
		want string // on the token page, or empty for a failure
	}{
		{
			name: "client credentials",
			path: "/grant/client-credentials",
			form: func(*browser) url.Values { return url.Values{"scopes": {"openid"}} },
			want: "Client credentials grant",
		},
		{
			name: "password",
			path: "/grant/password",
			form: func(*browser) url.Values { return password },
			want: "Password grant",
		},
		{
			name: "refresh",
			path: "/grant/refresh",
			form: func(b *browser) url.Values {
				resp := b.post("/grant/password", password)
				match := refreshTokenField.FindStringSubmatch(resp.raw)
				if match == nil {
					b.app.t.Fatalf("no refresh token on the page: %s", resp.body)
				}
				return url.Values{"refresh_token": {match[1]}}
			},
			want: "Refresh token grant",
		},
		{
			name: "token exchange",
			path: "/grant/token-exchange",
			form: func(*browser) url.Values {
				return url.Values{"subject_token": {"upstream"}, "connector_id": {"mock"}}
			},
			want: "Token exchange grant",
		},
		{
			name: "wrong password",
			path: "/grant/password",
			form: func(*browser) url.Values {
				return url.Values{"username": {"bob@example.com"}, "password": {"wrong"}}
			},
		},
		{
			name: "unknown refresh token",
			path: "/grant/refresh",
			form: func(*browser) url.Values { return url.Values{"refresh_token": {"unknown"}} },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(t)
			b := app.browser()

			resp := b.post(tc.path, tc.form(b))
			if tc.want == "" {
				expectStatus(t, resp, http.StatusBadRequest)
				expectContains(t, resp, "invalid_grant")
				return
			}
			expectStatus(t, resp, http.StatusOK)
			expectContains(t, resp, tc.want)
			expectStatus(t, b.get("/tokens"), http.StatusOK)
			// A direct grant produces tokens; it does not sign the browser in.
			b.expectSignedIn(false)
		})
	}
}

func TestTools(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	// The tool forms come filled in with what this browser holds.
	field := func(tool, name string) string {
		t.Helper()
		resp := b.get("/tools/" + tool)
		expectStatus(t, resp, http.StatusOK)
		match := regexp.MustCompile(`(?s)name="` + name + `"[^>]*>([^<]+)</textarea>`).FindStringSubmatch(resp.raw)
		if match == nil {
			t.Fatalf("%s: no %s filled in: %s", tool, name, resp.body)
		}
		return match[1]
	}
	accessToken := field("userinfo", "access_token")
	idToken := field("verify", "token")

	parts := strings.Split(idToken, ".")
	other := strings.Split(app.idp.IDToken(fakeidp.User{Subject: "mallory"}, ""), ".")
	tampered := parts[0] + "." + other[1] + "." + parts[2]

	tests := []struct {
		name string
		path string
		form url.Values
		want string
	}{
		{"introspect active", "/tools/introspect", url.Values{"token": {accessToken}}, "says this token is active"},
		{"introspect inactive", "/tools/introspect", url.Values{"token": {"unknown"}}, "is not active"},
		{"verify valid", "/tools/verify", url.Values{"token": {idToken}}, "Signature valid."},
		{"verify tampered", "/tools/verify", url.Values{"token": {tampered}}, "Signature or claims rejected"},
		{"userinfo", "/tools/userinfo", url.Values{"access_token": {accessToken}}, `"email": "alice@example.com"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := b.post(tc.path, tc.form)
			expectStatus(t, resp, http.StatusOK)
			expectContains(t, resp, tc.want)
		})
	}
}

var userCodeField = regexp.MustCompile(`id="user-code">([^<]+)<`)

// startDevice begins the device flow and returns the code the user would type.
func (b *browser) startDevice() string {
	t := b.app.t
	t.Helper()

	start := b.do(http.MethodPost, "/device/login",
		strings.NewReader(`{"scopes":["openid","offline_access"],"cross_clients":[],"connector_id":""}`),
		map[string]string{"Content-Type": "application/json"})
	expectStatus(t, start, http.StatusOK)

	page := b.get("/device")
	expectStatus(t, page, http.StatusOK)
	match := userCodeField.FindStringSubmatch(page.raw)
	if match == nil {
		t.Fatalf("no user code on the page: %s", page.body)
	}
	return match[1]
}

// pollDevice asks the app where the device flow stands until it says complete.
func (b *browser) pollDevice() {
	t := b.app.t
	t.Helper()

	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		resp := b.post("/device/poll", nil)
		expectStatus(t, resp, http.StatusOK)
		if strings.Contains(resp.body, `"status":"complete"`) {
			return
		}
		expectContains(t, resp, `"status":"pending"`)
		if time.Now().After(deadline) {
			t.Fatal("the device flow never completed")
		}
	}
}

func TestNavigation(t *testing.T) {
	app := newApp(t)
	b := app.browser()

	home := b.get("/")
	expectContains(t, home, `href="/device/new"`, `href="/grant/password"`, `href="/grant/id-jag"`)
	page := b.get("/device/new")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page, "Run device code", `name="extra_scopes"`, `href="/device/new" aria-current="page"`)

	idp := fakeidp.New(t)
	idp.DisableIDJAG()
	if strings.Contains(newAppFor(t, idp).browser().get("/").raw, `href="/grant/id-jag"`) {
		t.Error("a grant the provider does not offer is listed")
	}
}

func TestDeviceFlow(t *testing.T) {
	app := newApp(t)
	b := app.browser()

	userCode := b.startDevice()
	expectContains(t, b.post("/device/poll", nil), `"status":"pending"`)
	app.idp.ApproveDevice(userCode, alice)
	b.pollDevice()

	before := b.cookie()
	expectRedirect(t, b.get("/device/result"), http.StatusSeeOther, "/tokens")
	if after := b.cookie(); after == before {
		t.Error("session cookie not rotated")
	}
	b.expectSignedIn(true)
}

// Takes several seconds: slow_down raises the poll interval by five.
func TestDeviceFlowSlowDown(t *testing.T) {
	app := newApp(t)
	app.idp.SlowDown(1)
	b := app.browser()

	app.idp.ApproveDevice(b.startDevice(), alice)
	b.pollDevice()

	// One refused poll and one successful one: nothing is sent twice.
	if n := len(app.idp.TokenRequests()); n != 2 {
		t.Errorf("%d token requests, want 2", n)
	}
}

// Page loads, grants and back-channel logouts for one session run on separate
// goroutines; the race detector is what judges this test.
func TestConcurrentSessionAccess(t *testing.T) {
	app := newApp(t)
	b := app.browser()
	b.signIn(alice)

	var cookie atomic.Value
	cookie.Store(b.cookie())

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var loads atomic.Int64
	stop := func() {
		cancel()
		wg.Wait()
	}
	defer stop()

	// The readers send the cookie by hand, so that a page load racing a sign-in
	// cannot replace the cookie of the browser signing in.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	load := func(method, path string) {
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("scopes=openid")
		}
		req, err := http.NewRequestWithContext(ctx, method, app.url+path, body)
		if err != nil {
			t.Error(err)
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: session.CookieName, Value: cookie.Load().(string)})
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				t.Error(err)
			}
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode >= http.StatusInternalServerError {
			t.Errorf("%s %s: %s", method, path, resp.Status)
		}
		loads.Add(1)
	}

	requests := []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/"},
		{http.MethodGet, "/tokens"},
		{http.MethodGet, "/tools/introspect"},
		{http.MethodGet, "/grant/refresh"},
		{http.MethodPost, "/grant/client-credentials"},
	}
	for _, r := range requests {
		wg.Go(func() {
			for ctx.Err() == nil {
				load(r.method, r.path)
			}
		})
	}

	for range 20 {
		expectStatus(t, app.backchannel(app.idp.LogoutToken(alice)), http.StatusOK)
		b.signIn(alice)
		cookie.Store(b.cookie())
	}
	stop()

	if loads.Load() == 0 {
		t.Error("no page was loaded")
	}
}

func TestReadingPagesCreatesNoSession(t *testing.T) {
	app := newApp(t)

	for _, path := range []string{
		"/tools/introspect", "/tools/verify", "/tools/userinfo",
		"/grant/refresh", "/tokens", "/device", "/device/new", "/device/result", "/events",
		"/callback?state=unknown",
	} {
		resp := app.browser().get(path)
		if got := resp.header.Get("Set-Cookie"); got != "" {
			t.Errorf("GET %s set a cookie: %s", path, got)
		}
	}

	for path, form := range map[string]url.Values{
		"/tools/verify":     {"token": {"x"}},
		"/tools/introspect": {"token": {"x"}},
		"/device/poll":      nil,
		"/logout":           nil,
	} {
		resp := app.browser().post(path, form)
		if got := resp.header.Get("Set-Cookie"); got != "" {
			t.Errorf("POST %s set a cookie: %s", path, got)
		}
	}
}
