package flows

import (
	"time"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// The flow tester's navigation.
const (
	navFlows  = "/"
	navTokens = "/tokens"
	navTools  = "/tools"
)

var nav = []web.NavItem{
	{Label: "Flows", URL: navFlows},
	{Label: "Tokens", URL: navTokens},
	{Label: "Tools", URL: navTools},
}

// page builds the layout data of a flow tester page.
func page(current, title string) web.Page {
	return web.NewPage(web.ModeFlows, title, current, nav)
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
	ScopesSupported []string
	PKCE            bool
	SessionCheck    time.Duration
	// ProviderSessions is false when there is no session to check.
	ProviderSessions bool

	// The authorization request options.
	PromptValues  []string
	ResponseTypes []string
	PKCEChoices   []string
	DefaultPKCE   string
	HasIDToken    bool

	// Only what the provider says it supports is offered.
	DeviceSupported bool
	Grants          []Grant
	Hidden          []string // why grants are missing from the list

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
