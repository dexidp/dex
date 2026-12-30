package authflow

import (
	"net/http"

	"github.com/dexidp/dex/server/templates"
)

// renderError renders a user-facing HTML error page.
func (h *Handler) renderError(r *http.Request, w http.ResponseWriter, status int, description string) {
	templates.RenderError(h.Templates, h.Logger, r, w, status, description)
}

// renderLoginExpired renders the error page for a step of a login whose auth
// request has expired or is gone.
func (h *Handler) renderLoginExpired(r *http.Request, w http.ResponseWriter) {
	templates.RenderLoginExpired(h.Templates, h.Logger, r, w)
}
