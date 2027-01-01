// Package web holds the example app's templates and static files, and the view
// types its two modes share.
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Renderer renders the app's pages from templates parsed once at startup.
type Renderer struct {
	pages map[string]*template.Template
}

// NewRenderer parses the embedded templates.
func NewRenderer() (*Renderer, error) {
	r := &Renderer{pages: make(map[string]*template.Template)}
	for _, name := range []string{"index", "token", "device", "tools", "form", "result", "fragment", "admin", "detail"} {
		t, err := template.ParseFS(templatesFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %v", name, err)
		}
		r.pages[name] = t
	}
	return r, nil
}

// Render writes the named page.
func (r *Renderer) Render(w http.ResponseWriter, name string, data any) {
	err := r.pages[name].ExecuteTemplate(w, "page", data)
	if err == nil {
		return
	}

	// Any other error is from the underlying writer, e.g. a dropped connection.
	if _, ok := err.(*template.Error); ok {
		slog.Error(fmt.Sprintf("Error rendering template %s: %s", name, err))
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// Static serves the embedded static files, expecting the /static/ prefix to be
// stripped.
func Static() (http.Handler, error) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, fmt.Errorf("static files: %v", err)
	}
	return http.FileServer(http.FS(sub)), nil
}

// IndentJSON pretty-prints raw, returning it unchanged if it is not JSON.
func IndentJSON(raw []byte) string {
	buf := new(bytes.Buffer)
	if err := json.Indent(buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}
