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
}

// NavItem is one link of a mode's navigation.
type NavItem struct {
	Label   string
	URL     string
	Current bool
}

// NewPage builds a Page, marking the nav item whose URL is current. The items
// are copied, so callers can pass a shared list.
func NewPage(mode, title, current string, items []NavItem) Page {
	nav := make([]NavItem, len(items))
	for i, item := range items {
		item.Current = item.URL == current
		nav[i] = item
	}
	return Page{Mode: mode, Title: title, Nav: nav}
}
