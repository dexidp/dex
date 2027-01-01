package flows

import (
	"net/http"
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
	navTools  = "/tools" // the prefix of the tool pages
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
		web.NavItem{Group: groupResults, Label: "Tokens", URL: navTokens})
	for _, t := range tools {
		items = append(items, web.NavItem{Group: groupResults, Label: t.Title, URL: navTools + "/" + t.ID})
	}
	return items
}

// page builds the layout data of a flow tester page. Call it after anything the
// request does to the sign-in, which the card has to show.
func (s *Tester) page(r *http.Request, current, title string) web.Page {
	page := web.NewPage(web.ModeFlows, title, current, s.nav())

	st := s.sessionState(r)
	card := sessionCard{Ended: st.Ended, NoSessions: !s.providerSessions()}
	if st.SignedIn() {
		card.User, card.Token, card.Ended = st.Claims, tokenSummary(st.Token), ""
	}
	page.Card = card
	return page
}

// sessionCard is who is signed in to this app.
type sessionCard struct {
	User       *session.UserClaims // nil when not signed in
	Token      *TokenSummary
	Ended      string // why the last sign-in ended
	NoSessions bool   // the provider has no session to check
}

// TokenSummary is what the sign-in card says about the tokens this browser holds.
type TokenSummary struct {
	AccessToken  string
	RefreshToken bool
	Expiry       string
	Expired      bool
}

// tokenSummary describes a token set without printing it in full.
func tokenSummary(token *oauth2.Token) *TokenSummary {
	if token == nil {
		return nil
	}
	s := &TokenSummary{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken != "",
	}
	// Shorter than elsewhere, so that the card's facts fit in one row.
	if t := token.AccessToken; len(t) > 15 {
		s.AccessToken = t[:8] + "…" + t[len(t)-6:]
	}
	if !token.Expiry.IsZero() {
		s.Expiry = token.Expiry.UTC().Format("2 Jan 2006, 15:04 UTC") // as the admin pages write times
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
	Scopes    []web.Option
	Audiences []string
	Form      url.Values // the values to fill in, else nil
	Filled    bool       // the form holds submitted values, not the defaults

	// The authorization request options.
	PromptValues  []string
	ResponseTypes []string
	PKCEChoices   []string
	DefaultPKCE   string
	IDToken       string // prefills id_token_hint

	ClientID string
	Public   bool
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
