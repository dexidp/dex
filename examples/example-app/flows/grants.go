package flows

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Grant type identifiers, as they appear in the provider's metadata.
const (
	grantRefreshToken      = "refresh_token"
	grantDeviceCode        = "urn:ietf:params:oauth:grant-type:device_code"
	grantTokenExchange     = "urn:ietf:params:oauth:grant-type:token-exchange"
	grantClientCredentials = "client_credentials"
	grantPassword          = "password"
)

// Token type URNs from RFC 8693.
const (
	tokenTypeAccess = "urn:ietf:params:oauth:token-type:access_token"
	tokenTypeID     = "urn:ietf:params:oauth:token-type:id_token"
	tokenTypeIDJAG  = "urn:ietf:params:oauth:token-type:id-jag"
)

// Grant is a grant that needs no browser redirect: a form of parameters and the
// token request they make. Running one never signs the browser in.
type Grant struct {
	ID        string // URL segment: /grant/{id}
	GrantType string // in grant_types_supported; hidden when not advertised
	Title     string // also names the flow on its result
	// Description and Note are on the form.
	Description string
	Note        string
	Tag         string // e.g. "deprecated"
	Submit      string
	Fields      formFields
	// NeedsSecret hides the grant from a public client.
	NeedsSecret bool
	// Available, if set, further narrows when the provider offers the grant.
	Available func(c *Client) bool
	// Run makes the token request. The required fields are already checked.
	Run func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error)
}

// grants are the direct grants, in the order the navigation lists them.
var grants = []Grant{
	{
		ID:          "client-credentials",
		GrantType:   grantClientCredentials,
		Title:       "Client credentials",
		Description: "A token for this app itself, with no user.",
		Submit:      "Request token",
		NeedsSecret: true,
		Fields: func(c *Client, _ session.State) []web.Field {
			return []web.Field{c.scopeField(oidc.ScopeOpenID)}
		},
		Run: func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error) {
			req := url.Values{"grant_type": {grantClientCredentials}}
			setScopes(req, form)
			return c.requestToken(ctx, req)
		},
	},
	{
		ID:          "refresh",
		GrantType:   grantRefreshToken,
		Title:       "Refresh token",
		Description: "Trades a refresh token for new tokens.",
		Submit:      "Redeem",
		Fields: func(_ *Client, st session.State) []web.Field {
			value := heldTokens(st).RefreshToken
			if value == "" && st.Token != nil {
				value = st.Token.RefreshToken
			}
			return []web.Field{
				{Name: "refresh_token", Label: "refresh_token", Type: "textarea", Required: true, Wide: true, Value: value},
			}
		},
		Run: func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error) {
			return c.requestToken(ctx, url.Values{
				"grant_type":    {grantRefreshToken},
				"refresh_token": {form.Get("refresh_token")},
			})
		},
	},
	{
		ID:          "token-exchange",
		GrantType:   grantTokenExchange,
		Title:       "Token exchange",
		Description: "Trades a token from elsewhere for a dex token.",
		Submit:      "Exchange",
		Fields: func(c *Client, _ session.State) []web.Field {
			return []web.Field{
				{Name: "subject_token", Label: "subject_token", Type: "textarea", Required: true, Wide: true},
				{Name: "connector_id", Label: "connector_id", Type: "text", Placeholder: "mock", Required: true, Hint: "Verifies the subject token."},
				{
					Name: "subject_token_type", Label: "subject_token_type", Type: "select",
					Options: []web.Option{
						{Value: tokenTypeAccess, Label: "Access token"},
						{Value: tokenTypeID, Label: "ID token"},
					},
				},
				{
					Name: "requested_token_type", Label: "requested_token_type", Type: "select",
					Options: []web.Option{
						{Value: "", Label: "Default (access token)"},
						{Value: tokenTypeID, Label: "ID token"},
						{Value: tokenTypeAccess, Label: "Access token"},
					},
				},
				c.scopeField(oidc.ScopeOpenID),
			}
		},
		Run: func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error) {
			subjectTokenType := form.Get("subject_token_type")
			if subjectTokenType == "" {
				subjectTokenType = tokenTypeAccess
			}
			req := url.Values{
				"grant_type":         {grantTokenExchange},
				"subject_token":      {form.Get("subject_token")},
				"subject_token_type": {subjectTokenType},
				"connector_id":       {form.Get("connector_id")},
			}
			if v := form.Get("requested_token_type"); v != "" {
				req.Set("requested_token_type", v)
			}
			setScopes(req, form)
			return c.requestToken(ctx, req)
		},
	},
	{
		ID:          "id-jag",
		GrantType:   grantTokenExchange,
		Title:       "Identity assertion (ID-JAG)",
		Description: "A short-lived JWT naming the user for another authorization server.",
		Note:        "Needs an idJAGPolicies entry for the audience.",
		Submit:      "Request ID-JAG",
		NeedsSecret: true,
		Available: func(c *Client) bool {
			return slices.Contains(c.chainingTokenTypes, tokenTypeIDJAG)
		},
		Fields: func(_ *Client, st session.State) []web.Field {
			subject := heldIDToken(st)
			return []web.Field{
				{Name: "subject_token", Label: "subject_token", Type: "textarea", Required: true, Wide: true, Value: subject, Hint: "An ID token of this client."},
				{Name: "audience", Label: "audience", Type: "text", Placeholder: "https://chat.example/", Required: true, Hint: "Issuer of the redeeming server."},
				{Name: "resource", Label: "resource", Type: "text", Hint: "Absolute URI of the API."},
				{Name: "scope", Label: "scope", Type: "text", Placeholder: "chat.read chat.history", Hint: "Separated by spaces."},
				{Name: "connector_id", Label: "connector_id", Type: "text", Hint: "Read from the token if empty."},
			}
		},
		Run: func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error) {
			req := url.Values{
				"grant_type":           {grantTokenExchange},
				"requested_token_type": {tokenTypeIDJAG},
				"subject_token":        {form.Get("subject_token")},
				"subject_token_type":   {tokenTypeID},
			}
			for _, name := range []string{"audience", "resource", "scope", "connector_id"} {
				if v := strings.TrimSpace(form.Get(name)); v != "" {
					req.Set(name, v)
				}
			}
			return c.requestToken(ctx, req)
		},
	},
	{
		ID:          "password",
		GrantType:   grantPassword,
		Title:       "Password",
		Description: "Sends a username and password to dex through this app.",
		Note:        "Needs oauth2.passwordConnector in dex.",
		Tag:         "deprecated",
		Submit:      "Request token",
		Fields: func(c *Client, _ session.State) []web.Field {
			return []web.Field{
				{Name: "username", Label: "username", Type: "text", Placeholder: "user@example.com", Required: true},
				{Name: "password", Label: "password", Type: "password", Required: true},
				c.scopeField(oidc.ScopeOpenID, "profile", "email", oidc.ScopeOfflineAccess),
			}
		},
		Run: func(ctx context.Context, c *Client, form url.Values) (*TokenResult, error) {
			req := url.Values{
				"grant_type": {grantPassword},
				"username":   {form.Get("username")},
				"password":   {form.Get("password")},
			}
			setScopes(req, form)
			return c.requestToken(ctx, req)
		},
	},
}

// offered reports whether the provider has this grant, whoever the client is.
func (g Grant) offered(c *Client) bool {
	return c.supportsGrant(g.GrantType) && (g.Available == nil || g.Available(c))
}

// refusal says why this client cannot run the grant, or "" when it can.
func (g Grant) refusal(c *Client) string {
	if g.NeedsSecret && c.public() {
		return g.Title + " needs a client secret, and this app runs as a public client."
	}
	return ""
}

// setScopes copies the scopes ticked in form into a token request.
func setScopes(req, form url.Values) {
	if scopes := form["scopes"]; len(scopes) > 0 {
		req.Set("scope", strings.Join(scopes, " "))
	}
}

func findGrant(id string) (Grant, bool) {
	for _, g := range grants {
		if g.ID == id {
			return g, true
		}
	}
	return Grant{}, false
}

// handleGrantForm serves the parameters of one grant.
func (s *Tester) handleGrantForm(w http.ResponseWriter, r *http.Request) {
	g, ok := findGrant(r.PathValue("id"))
	if !ok {
		s.handleNotFound(w, r)
		return
	}
	if reason := g.refusal(s.Client); reason != "" {
		s.fail(w, r, failure{status: http.StatusBadRequest, what: g.Title, back: navCode, err: errors.New(reason)})
		return
	}

	st := s.sessionState(r)
	s.web.Render(w, "form", web.FormPageData{
		Page:        s.page(r, "/grant/"+g.ID, g.Title),
		Description: g.Description,
		Note:        g.Note,
		Action:      "/grant/" + g.ID,
		Submit:      g.Submit,
		Fields:      refill(g.Fields(s.Client, st), retryForm(r, st, "/grant/"+g.ID)),
	})
}

// handleGrant runs one grant and shows what came back.
func (s *Tester) handleGrant(w http.ResponseWriter, r *http.Request) {
	g, ok := findGrant(r.PathValue("id"))
	if !ok {
		s.handleNotFound(w, r)
		return
	}
	failed := failure{status: http.StatusBadRequest, what: g.Title, back: "/grant/" + g.ID}
	if reason := g.refusal(s.Client); reason != "" {
		failed.back, failed.err = navCode, errors.New(reason)
		s.fail(w, r, failed)
		return
	}
	if err := r.ParseForm(); err != nil {
		failed.err = fmt.Errorf("failed to parse form: %v", err)
		s.fail(w, r, failed)
		return
	}
	failed.form = r.PostForm
	if err := checkForm(g.Fields(s.Client, session.State{}), r.PostForm); err != nil {
		failed.err = err
		s.fail(w, r, failed)
		return
	}

	result, err := g.Run(r.Context(), s.Client, r.PostForm)
	if err != nil {
		failed.err = fmt.Errorf("%s grant failed: %w", g.Title, err)
		s.fail(w, r, failed)
		return
	}
	result.Grant = g.Title

	sess := s.session(w, r)
	sess.RememberTokens(result)
	// If the token redeemed was the signed-in session's own, dex has just
	// rotated it; keep the session's copy usable.
	sess.ReplaceRefreshToken(r.PostForm.Get("refresh_token"), result.RefreshToken)
	s.renderTokens(w, r, result)
}
