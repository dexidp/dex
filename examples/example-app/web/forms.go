package web

// Field is one input of a form.
type Field struct {
	Name        string
	Label       string
	Hint        string
	Type        string // text, password, textarea, select, scopes
	Placeholder string
	Value       string
	Options     []Option
	Required    bool
	Wide        bool // full-width control, for tokens rather than identifiers
}

// Option is one choice in a select or scope field.
type Option struct {
	Value    string
	Label    string
	Selected bool
}

// FormPageData is a page that asks for parameters and posts them somewhere.
type FormPageData struct {
	Page
	Description string
	Note        string
	Action      string
	Submit      string
	Fields      []Field
}

// ResultPageData holds the output of a tool.
type ResultPageData struct {
	Page
	Verdict string
	Body    string
	// LastGrant names the flow whose tokens are still on the session, so the
	// result page can link back to them.
	LastGrant string
}
