package flows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Tool looks at a token you already hold.
type Tool struct {
	ID          string // URL segment: /tools/{id}
	Title       string
	Summary     string // on the tools page
	Description string // on the form
	Submit      string
	Fields      formFields
	// Run does the work. The required fields are already checked. An error
	// means there is no result to show.
	Run func(ctx context.Context, c *Client, form url.Values) (*web.Result, error)
}

// tools are the token tools, in the order the tools page lists them.
var tools = []Tool{
	{
		ID:          "introspect",
		Title:       "Introspection",
		Summary:     "Ask dex whether a token is still active.",
		Description: "Asks dex what it makes of a token — access, ID or refresh. This is the only way to learn that one has been revoked: a revoked token still has a valid signature.",
		Submit:      "Introspect",
		Fields: func(_ *Client, st session.State) []web.Field {
			tokens := heldTokens(st)

			// Introspection takes any of the three, so offer each one held.
			var held []web.Option
			for _, o := range []web.Option{
				{Value: tokens.AccessToken, Label: "access token"},
				{Value: tokens.IDToken, Label: "ID token"},
				{Value: tokens.RefreshToken, Label: "refresh token"},
			} {
				if o.Value != "" {
					held = append(held, o)
				}
			}

			return []web.Field{
				{
					Name: "token", Label: "Token", Type: "textarea", Required: true, Wide: true, Value: tokens.AccessToken, Options: held,
					Hint: "Any token dex issued.",
				},
				{
					Name: "token_type_hint", Label: "Type hint", Type: "select",
					Hint: "Optional — dex works the type out from the token itself and only logs a mismatch.",
					Options: []web.Option{
						{Value: "", Label: "no hint"},
						{Value: "access_token", Label: "access_token"},
						{Value: "id_token", Label: "id_token"},
						{Value: "refresh_token", Label: "refresh_token"},
					},
				},
			}
		},
		Run: introspect,
	},
	{
		ID:          "verify",
		Title:       "Local verification",
		Summary:     "Check a JWT's signature and claims against the issuer's keys.",
		Description: "Checks the signature against the issuer's published keys and reads the claims, the way a resource server would. It says nothing about revocation.",
		Submit:      "Verify",
		Fields: func(_ *Client, st session.State) []web.Field {
			return []web.Field{
				{Name: "token", Label: "JWT", Type: "textarea", Required: true, Wide: true, Value: heldTokens(st).IDToken},
			}
		},
		Run: verify,
	},
	{
		ID:          "userinfo",
		Title:       "UserInfo",
		Summary:     "Fetch claims with an access token.",
		Description: "Calls the provider's UserInfo endpoint with an access token, which is how a client gets claims it did not ask to have in the ID token.",
		Submit:      "Call UserInfo",
		Fields: func(_ *Client, st session.State) []web.Field {
			return []web.Field{
				{Name: "access_token", Label: "Access token", Type: "textarea", Required: true, Wide: true, Value: heldTokens(st).AccessToken},
			}
		},
		Run: userInfo,
	},
}

// introspect asks the provider what it thinks of a token. An access token can
// look perfectly valid and still have been revoked, and only the issuer knows.
func introspect(ctx context.Context, c *Client, form url.Values) (*web.Result, error) {
	req := url.Values{"token": {form.Get("token")}}
	if hint := form.Get("token_type_hint"); hint != "" {
		req.Set("token_type_hint", hint)
	}

	resp, body, err := c.postForm(ctx, c.introspectURL, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return &web.Result{Body: resp.Status + ": " + string(body)}, nil
	}

	var result struct {
		Active bool `json:"active"`
	}
	_ = json.Unmarshal(body, &result) // an unreadable answer is not an active token

	verdict := "The provider says this token is active."
	if !result.Active {
		verdict = "The provider says this token is not active — expired, revoked, or never issued by it."
	}
	return &web.Result{Verdict: verdict, Body: web.IndentJSON(body)}, nil
}

// verify checks a token's signature and claims locally, as a resource server
// would. It does not ask whether the issuer still honours the token.
func verify(ctx context.Context, c *Client, form url.Values) (*web.Result, error) {
	raw := form.Get("token")
	claims, _ := decodeJWTClaims(raw)

	// Skipping the audience check keeps the tool useful for tokens issued to
	// another client — the verdict still says who the audience is.
	verifier := c.provider.Verifier(&oidc.Config{SkipClientIDCheck: true})
	idToken, err := verifier.Verify(oidc.ClientContext(ctx, c.http), raw)
	if err != nil {
		return &web.Result{Verdict: "Signature or claims rejected: " + err.Error(), Body: claims}, nil
	}

	verdict := fmt.Sprintf("Signature valid. Issued by %s for %v, expires %s.",
		idToken.Issuer, idToken.Audience, idToken.Expiry.Format(time.RFC3339))
	if idToken.Audience != nil && !slices.Contains(idToken.Audience, c.clientID) {
		verdict += " Note: this application is not in the audience."
	}
	return &web.Result{Verdict: verdict, Body: claims}, nil
}

// userInfo calls the provider's UserInfo endpoint with an access token.
func userInfo(ctx context.Context, c *Client, form url.Values) (*web.Result, error) {
	if c.userInfoURL == "" {
		return nil, errors.New("the provider does not advertise a userinfo endpoint")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.userInfoURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+form.Get("access_token"))

	resp, body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return &web.Result{Body: resp.Status + ": " + string(body)}, nil
	}
	return &web.Result{Body: web.IndentJSON(body)}, nil
}

func findTool(id string) (Tool, bool) {
	for _, t := range tools {
		if t.ID == id {
			return t, true
		}
	}
	return Tool{}, false
}

// handleTools lists the token tools.
func (s *Tester) handleTools(w http.ResponseWriter, _ *http.Request) {
	s.web.Render(w, "tools", ToolsPageData{Page: page(navTools, "Token tools"), Tools: tools})
}

// handleToolForm serves the parameters of one tool.
func (s *Tester) handleToolForm(w http.ResponseWriter, r *http.Request) {
	t, ok := findTool(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	s.web.Render(w, "form", web.FormPageData{
		Page:        page(navTools, t.Title),
		Description: t.Description,
		Action:      "/tools/" + t.ID,
		Submit:      t.Submit,
		Fields:      t.Fields(s.Client, s.sessionState(r)),
	})
}

// handleTool runs one tool and shows its result.
func (s *Tester) handleTool(w http.ResponseWriter, r *http.Request) {
	t, ok := findTool(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, fmt.Sprintf("failed to parse form: %v", err), http.StatusBadRequest)
		return
	}
	if err := checkForm(t.Fields(s.Client, session.State{}), r.PostForm); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	result, err := t.Run(r.Context(), s.Client, r.PostForm)
	if err != nil {
		http.Error(w, fmt.Sprintf("%s failed: %v", t.Title, err), http.StatusBadGateway)
		return
	}

	data := web.ResultPageData{Page: page(navTools, t.Title), Result: *result}
	if last := s.sessionState(r).Last; last != nil {
		data.LastGrant = last.Grant
	}
	s.web.Render(w, "result", data)
}
