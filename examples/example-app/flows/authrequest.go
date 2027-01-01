package flows

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
)

// PKCE choices of an authorization request.
const (
	pkceS256  = "S256"
	pkcePlain = "plain"
	pkceOff   = "off"
)

const responseTypeCode = "code"

// promptValues are the single values of "prompt" dex accepts.
var promptValues = []string{"none", "login", "consent", "select_account"}

// authOptions is what an authorization request asks for.
type authOptions struct {
	Scopes       []string
	CrossClients []string
	ConnectorID  string
	Prompt       string
	MaxAge       string // seconds; empty is not sent
	LoginHint    string
	IDTokenHint  string // the token itself
	ResponseType string
	PKCE         string
	// NoScope leaves the scope parameter out, whatever Scopes holds.
	NoScope bool

	// silent marks the app's own session check.
	silent bool
}

// parseAuthOptions reads the front page's authorization request options.
// idToken is the one the app holds for this browser, if any.
func (s *Tester) parseAuthOptions(form url.Values, idToken string) (authOptions, error) {
	o := authOptions{
		Scopes:       form["extra_scopes"],
		CrossClients: form["cross_client"],
		ConnectorID:  form.Get("connector_id"),
		Prompt:       form.Get("prompt"),
		MaxAge:       strings.TrimSpace(form.Get("max_age")),
		LoginHint:    strings.TrimSpace(form.Get("login_hint")),
		ResponseType: form.Get("response_type"),
		PKCE:         form.Get("pkce"),
		NoScope:      form.Get("no_scope") != "",
	}
	if form.Get("id_token_hint") != "" {
		o.IDTokenHint = idToken
	}
	if o.ResponseType == "" {
		o.ResponseType = responseTypeCode
	}

	if o.Prompt != "" && !slices.Contains(promptValues, o.Prompt) {
		return o, fmt.Errorf("unknown prompt %q", o.Prompt)
	}
	switch {
	case s.public() || o.PKCE == "":
		o.PKCE = s.defaultPKCE()
	case !slices.Contains(s.pkceChoices(), o.PKCE):
		return o, fmt.Errorf("PKCE method %q is not offered", o.PKCE)
	}
	return o, nil
}

// defaultPKCE is what the --pkce flag asks for. A public client has no secret to
// protect a code with, so it always sends S256.
func (s *Tester) defaultPKCE() string {
	if s.pkce || s.public() {
		return pkceS256
	}
	return pkceOff
}

// pkceChoices are the PKCE options a request can pick from.
func (s *Tester) pkceChoices() []string {
	choices := []string{pkceS256}
	if slices.Contains(s.challengeMethodsSupported, pkcePlain) {
		choices = append(choices, pkcePlain)
	}
	return append(choices, pkceOff)
}

// responseTypeChoices are the advertised response types and the combinations of
// the advertised single values: dex checks each word of a request on its own.
func (c *Client) responseTypeChoices() []string {
	choices := []string{responseTypeCode}
	add := func(responseType string) {
		if !slices.Contains(choices, responseType) {
			choices = append(choices, responseType)
		}
	}
	for _, responseType := range c.responseTypesSupported {
		add(responseType)
	}
	for _, combination := range []string{"code id_token", "code token", "id_token token", "code id_token token"} {
		advertised := func(word string) bool { return slices.Contains(c.responseTypesSupported, word) }
		if !slices.ContainsFunc(strings.Fields(combination), func(word string) bool { return !advertised(word) }) {
			add(combination)
		}
	}
	return choices
}

// asks reports whether a response type includes one of its words.
func asks(responseType, word string) bool {
	return slices.Contains(strings.Fields(responseType), word)
}

// inFragment reports whether the answer to a request comes in the URL fragment.
func inFragment(responseType string) bool {
	return asks(responseType, "token") || asks(responseType, "id_token")
}

// startAuth sends the browser to the provider. Each call gets its own state,
// nonce and PKCE verifier, kept on this browser's session: they are what ties
// the callback back to the request that started it.
func (s *Tester) startAuth(w http.ResponseWriter, r *http.Request, sess *session.Session, o authOptions) {
	pending := session.NewPendingAuth(o.silent)
	pending.ResponseType = o.ResponseType
	scopes := buildScopes(o.Scopes, o.CrossClients)
	if o.NoScope {
		scopes = nil
	}

	opts := []oauth2.AuthCodeOption{
		oidc.Nonce(pending.Nonce),
		oauth2.SetAuthURLParam("response_type", o.ResponseType),
	}
	param := func(name, value string) {
		if value != "" {
			opts = append(opts, oauth2.SetAuthURLParam(name, value))
		}
	}

	// A challenge protects a code, so it is sent only when one is asked for.
	if o.PKCE != pkceOff && asks(o.ResponseType, responseTypeCode) {
		challenge := pending.CodeVerifier
		if o.PKCE == pkceS256 {
			challenge = oauth2.S256ChallengeFromVerifier(pending.CodeVerifier)
		}
		pending.ChallengeMethod = o.PKCE
		param("code_challenge", challenge)
		param("code_challenge_method", o.PKCE)
	}
	param("prompt", o.Prompt)
	param("max_age", o.MaxAge)
	param("login_hint", o.LoginHint)
	param("id_token_hint", o.IDTokenHint)
	param("connector_id", o.ConnectorID)

	// Providers that do not take offline_access as a scope want a parameter.
	if !s.offlineAsScope && slices.Contains(scopes, oidc.ScopeOfflineAccess) {
		opts = append(opts, oauth2.AccessTypeOffline)
		scopes = withoutScope(scopes, oidc.ScopeOfflineAccess)
	}

	pending.URL = s.oauth2Config(scopes).AuthCodeURL(pending.State, opts...)
	sess.StartAuth(pending)
	http.Redirect(w, r, pending.URL, http.StatusSeeOther)
}
