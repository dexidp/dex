package web

// The app's two modes, as the header toggle knows them.
const (
	ModeFlows = "flows"
	ModeAdmin = "admin"
)

// Page is what the layout needs from every page. Page data structs embed it.
type Page struct {
	Mode  string
	Nav   []NavItem
	Title string

	Footer Footer // at the bottom of the sidebar
	Card   any    // the flow tester's sign-in card; nil elsewhere
}

// Footer says which server the console is talking to.
type Footer struct {
	Version string
	Issuer  string
}

// NavItem is one entry of a mode's navigation.
type NavItem struct {
	Group   string // heading the item sits under, if any
	Label   string
	URL     string // empty for an entry that cannot be opened
	Tag     string // e.g. "deprecated"
	Note    string // why there is nothing to open
	Current bool
}

// NewPage builds a Page, marking the nav item whose URL is current. The items
// are copied, so callers can pass a shared list.
func NewPage(mode, title, current string, items []NavItem) Page {
	nav := make([]NavItem, len(items))
	for i, item := range items {
		item.Current = item.URL != "" && item.URL == current
		nav[i] = item
	}
	return Page{Mode: mode, Title: title, Nav: nav}
}
