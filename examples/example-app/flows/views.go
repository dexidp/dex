package flows

import (
	"net/url"
	"time"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// Addresses the navigation marks as current.
const (
	navCode   = "/"
	navDevice = "/device/new"
	navTokens = "/tokens"
	navTools  = "/tools"
)

// Groups of the flow tester's navigation.
const (
	groupBrowser = "Browser flows"
	groupDirect  = "Direct grants"
	groupResults = "Results and tools"
)

// nav lists the flows this provider and client can run, then the tools.
func (s *Tester) nav() []web.NavItem {
	items := []web.NavItem{{Group: groupBrowser, Label: "Authorization code", URL: navCode}}
	if s.deviceSupported() {
		items = append(items, web.NavItem{Group: groupBrowser, Label: "Device code", URL: navDevice})
	}

	offered := false
	for _, g := range grants {
		if !g.offered(s.Client) {
			continue
		}
		offered = true
		item := web.NavItem{Group: groupDirect, Label: g.Title, Tag: g.Tag, URL: "/grant/" + g.ID}
		if reason := g.refusal(s.Client); reason != "" {
			item.URL, item.Tag, item.Note = "", "", reason
		}
		items = append(items, item)
	}
	if !offered {
		items = append(items, web.NavItem{Group: groupDirect, Note: "The provider advertises none of these grants. oauth2.grantTypes in dex's config decides."})
	}

	items = append(items,
		web.NavItem{Group: groupResults, Label: "Tokens", URL: navTokens},
		web.NavItem{Group: groupResults, Label: "All tools", URL: navTools})
	for _, t := range tools {
		items = append(items, web.NavItem{Group: groupResults, Label: t.Title, URL: navTools + "/" + t.ID})
	}
	return items
}

// page builds the layout data of a flow tester page.
func (s *Tester) page(current, title string) web.Page {
	return web.NewPage(web.ModeFlows, title, current, s.nav())
}

// TokenSummary is what the index page says about the tokens this browser holds.
type TokenSummary struct {
	AccessToken  string
	IDToken      string
	RefreshToken bool
	Expiry       string
	Expired      bool
}

// tokenSummary describes a token set without printing it in full.
func tokenSummary(token *oauth2.Token, rawIDToken string) *TokenSummary {
	if token == nil {
		return nil
	}
	s := &TokenSummary{
		AccessToken:  abbreviate(token.AccessToken),
		IDToken:      abbreviate(rawIDToken),
		RefreshToken: token.RefreshToken != "",
	}
	if !token.Expiry.IsZero() {
		s.Expiry = token.Expiry.Format(time.RFC3339)
		s.Expired = time.Now().After(token.Expiry)
	}
	return s
}

func abbreviate(token string) string {
	const keep = 12
	if len(token) <= keep*2+1 {
		return token
	}
	return token[:keep] + "…" + token[len(token)-keep:]
}

// IndexPageData holds data for the index page template.
type IndexPageData struct {
	web.Page
	Scopes       []web.Option
	Audiences    []string
	Form         url.Values // a failed request's values, else nil
	Ended        string     // why the last sign-in ended
	Filled       bool       // the form holds submitted values, not the defaults
	PKCE         bool
	SessionCheck time.Duration
	// ProviderSessions is false when there is no session to check.
	ProviderSessions bool

	// The authorization request options.
	PromptValues  []string
	ResponseTypes []string
	PKCEChoices   []string
	DefaultPKCE   string
	IDToken       string // prefills id_token_hint

	ClientID string
	Public   bool

	User  *session.UserClaims
	Token *TokenSummary
}

// TokenPageData holds data for the token display template.
type TokenPageData struct {
	web.Page
	*TokenResult
	IDTokenJWTLink     string
	AccessTokenJWTLink string
	ExpiresIn          string
	Claims             string
	RawResponse        string
	AuthParams         []session.Param // the query of AuthURL
	IssuedHeader       string          // the JWT header of an issued token
}

// FragmentPageData holds data for the page that reads the URL fragment.
type FragmentPageData struct {
	web.Page
	Action string // where the fragment's parameters are posted
}

// DeviceFormPageData is the page that starts the device flow.
type DeviceFormPageData struct {
	web.Page
	Scopes    []web.Option
	Audiences []string
}

// DevicePageData holds data for the device flow template.
type DevicePageData struct {
	web.Page
	UserCode        string
	VerificationURI string
	PollInterval    int
}

// ToolsPageData holds data for the token tools page.
type ToolsPageData struct {
	web.Page
	Tools []Tool
}
