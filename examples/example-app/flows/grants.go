package flows

import (
	"context"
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
	Summary   string // on the front page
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

// grants are the direct grants, in the order the front page lists them.
var grants = []Grant{
	{
		ID:          "client-credentials",
		GrantType:   grantClientCredentials,
		Title:       "Client credentials",
		Summary:     "A token for this application itself, with no user involved.",
		Description: "A token for this application itself. There is no user in this flow, and so no ID token — what comes back says only which client it belongs to.",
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
		Summary:     "Redeems a refresh token for a new set.",
		Description: "Redeems a refresh token for a new set of tokens. dex rotates the refresh token, so the one that comes back replaces the one you sent.",
		Submit:      "Redeem",
		Fields: func(_ *Client, st session.State) []web.Field {
			value := heldTokens(st).RefreshToken
			if value == "" && st.Token != nil {
				value = st.Token.RefreshToken
			}
			return []web.Field{
				{Name: "refresh_token", Label: "Refresh token", Type: "textarea", Required: true, Wide: true, Value: value},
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
		Summary:     "RFC 8693. Trades a token from a connector for one issued by dex.",
		Description: "RFC 8693. Trades a token issued elsewhere for one issued by dex.",
		// connector_id is dex's extension to the RFC.
		Note:   "dex requires connector_id, which is an extension to the RFC: the connector is what verifies the subject token, so it must be one that can.",
		Submit: "Exchange",
		Fields: func(c *Client, _ session.State) []web.Field {
			return []web.Field{
				{Name: "subject_token", Label: "Subject token", Type: "textarea", Required: true, Wide: true, Hint: "The token you are trading in."},
				{Name: "connector_id", Label: "Connector", Type: "text", Placeholder: "mock", Required: true, Hint: "Which connector verifies the subject token."},
				{
					Name: "subject_token_type", Label: "Subject token type", Type: "select",
					Options: []web.Option{
						{Value: tokenTypeAccess, Label: "Access token"},
						{Value: tokenTypeID, Label: "ID token"},
					},
				},
				{
					Name: "requested_token_type", Label: "Requested token type", Type: "select",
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
		Summary:     "Trades your ID token for a grant another authorization server accepts.",
		Description: "Token exchange that returns an Identity Assertion JWT Authorization Grant: a short-lived JWT naming the user, addressed to another authorization server, which redeems it for an access token of its own.",
		Note:        "dex issues one only to a confidential client with an idJAGPolicies entry for the audience. The subject token must be an ID token dex issued to this client.",
		Submit:      "Request ID-JAG",
		NeedsSecret: true,
		Available: func(c *Client) bool {
			return slices.Contains(c.chainingTokenTypes, tokenTypeIDJAG)
		},
		Fields: func(_ *Client, st session.State) []web.Field {
			subject := st.IDToken
			if subject == "" {
				subject = heldTokens(st).IDToken
			}
			return []web.Field{
				{Name: "subject_token", Label: "Subject token", Type: "textarea", Required: true, Wide: true, Value: subject, Hint: "An ID token. Yours is filled in once you sign in."},
				{Name: "audience", Label: "Audience", Type: "text", Placeholder: "https://chat.example/", Required: true, Hint: "The issuer of the authorization server that will redeem the grant."},
				{Name: "resource", Label: "Resource", Type: "text", Hint: "Optional. An absolute URI of the API the grant is for."},
				{Name: "scope", Label: "Scopes", Type: "text", Placeholder: "chat.read chat.history", Hint: "Optional, separated by spaces. dex grants those the policy allows."},
				{Name: "connector_id", Label: "Connector", Type: "text", Hint: "Optional. dex reads it from the subject token."},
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
		Summary:     "Sends a username and password to the token endpoint.",
		Description: "Exchanges a username and password for tokens directly.",
		Note:        "Deprecated. The password passes through this application instead of staying at the provider, which is the thing OAuth exists to avoid. dex allows it only when oauth2.passwordConnector names a connector.",
		Tag:         "deprecated",
		Submit:      "Request token",
		Fields: func(c *Client, _ session.State) []web.Field {
			return []web.Field{
				{Name: "username", Label: "Username", Type: "text", Placeholder: "user@example.com", Required: true},
				{Name: "password", Label: "Password", Type: "password", Required: true},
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
		http.NotFound(w, r)
		return
	}
	if reason := g.refusal(s.Client); reason != "" {
		http.Error(w, reason, http.StatusBadRequest)
		return
	}

	s.web.Render(w, "form", web.FormPageData{
		Page:        page(navFlows, g.Title),
		Description: g.Description,
		Note:        g.Note,
		Action:      "/grant/" + g.ID,
		Submit:      g.Submit,
		Fields:      g.Fields(s.Client, s.sessionState(r)),
	})
}

// handleGrant runs one grant and shows what came back.
func (s *Tester) handleGrant(w http.ResponseWriter, r *http.Request) {
	g, ok := findGrant(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if reason := g.refusal(s.Client); reason != "" {
		http.Error(w, reason, http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("failed to parse form: %v", err), http.StatusBadRequest)
		return
	}
	if err := checkForm(g.Fields(s.Client, session.State{}), r.PostForm); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	result, err := g.Run(r.Context(), s.Client, r.PostForm)
	if err != nil {
		http.Error(w, fmt.Sprintf("%s grant failed: %v", g.Title, err), http.StatusBadRequest)
		return
	}
	result.Grant = g.Title

	sess := s.session(w, r)
	sess.RememberTokens(result)
	// If the token redeemed was the signed-in session's own, dex has just
	// rotated it; keep the session's copy usable.
	sess.ReplaceRefreshToken(r.PostForm.Get("refresh_token"), result.RefreshToken)
	s.renderTokens(w, result)
}
