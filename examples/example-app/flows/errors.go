package flows

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// failure is a request that could not be carried out.
type failure struct {
	status  int
	what    string // what was being run
	back    string // the page it was started from
	err     error
	authURL string     // the authorization request, if there was one
	form    url.Values // what that page posted, to fill it in again
}

// ErrorPageData is the page every flow, grant and tool fails on.
type ErrorPageData struct {
	web.Page
	Code        string
	Description string
	Status      string // of the provider's answer, if it gave one
	Redirected  bool   // the provider sent the error back on the redirect
	Raw         string // the provider's answer
	Request     []session.Param
	Back        string
	Retry       bool // Back fills the form in again
}

// fail shows a failure in the app's layout.
func (s *Tester) fail(w http.ResponseWriter, r *http.Request, f failure) {
	data := ErrorPageData{
		Page:        s.page(r, f.back, f.what),
		Description: f.err.Error(),
		Back:        f.back,
	}
	if f.status == http.StatusNotFound {
		data.Page = s.page(r, "", f.what) // an unknown address is no item's page
	}
	var answered *tokenError
	if errors.As(f.err, &answered) && answered.code != "" {
		data.Code, data.Description = answered.code, answered.description
	}
	if errors.As(f.err, &answered) {
		// Only an error from a redirect comes without a status.
		data.Status, data.Redirected = answered.status, answered.status == ""
		data.Raw = web.IndentJSON([]byte(answered.body))
	}
	if u, err := url.Parse(f.authURL); err == nil && f.authURL != "" {
		q := u.Query()
		// A plain PKCE challenge is the verifier itself.
		if q.Get("code_challenge_method") == pkcePlain {
			q.Set("code_challenge", "(hidden)")
		}
		data.Request = sortedParams(q)
	}
	if f.form != nil {
		s.session(w, r).SetRetry(&session.Retry{Path: f.back, Form: withoutSecrets(f.form)})
		data.Back, data.Retry = f.back+"?retry=1", true
	}
	s.web.RenderStatus(w, f.status, "error", data)
}

// handleNotFound answers any other address.
func (s *Tester) handleNotFound(w http.ResponseWriter, r *http.Request) {
	s.fail(w, r, failure{status: http.StatusNotFound, what: "Not found", back: navCode, err: errors.New("there is no page at " + r.URL.Path)})
}

// withoutSecrets drops the passwords and client secrets of a form.
func withoutSecrets(form url.Values) url.Values {
	kept := url.Values{}
	for name, values := range form {
		if !strings.Contains(name, "password") && !strings.Contains(name, "secret") {
			kept[name] = values
		}
	}
	return kept
}

// retryForm is the failed request's form for the page at path, when the address
// asks for it.
func retryForm(r *http.Request, st session.State, path string) url.Values {
	if kept := st.Retry[path]; kept != nil && r.URL.Query().Get("retry") != "" {
		return kept.Form
	}
	return nil
}

// rememberLogin keeps the front page's form once it has signed in or returned
// tokens.
func rememberLogin(sess *session.Session, form url.Values) {
	sess.SetRetry(&session.Retry{Path: navCode, Form: withoutSecrets(form), Remembered: true})
}

// defaultScopes are ticked on a browser flow's page until the user says
// otherwise.
var defaultScopes = []string{"openid", "profile", "email", "offline_access"}

// scopeOptions is the scope picker: the advertised scopes and, on a retry, what
// was ticked and added.
func scopeOptions(supported []string, form url.Values) []web.Option {
	ticked := defaultScopes
	if form != nil {
		ticked = form["extra_scopes"]
	}
	var options []web.Option
	for _, scope := range supported {
		options = append(options, web.Option{Value: scope, Selected: slices.Contains(ticked, scope)})
	}
	if form != nil {
		for _, scope := range ticked {
			if !slices.Contains(supported, scope) {
				options = append(options, web.Option{Value: scope, Selected: true})
			}
		}
	}
	return options
}

// refill puts a failed request's values back into a form's fields.
func refill(fields []web.Field, form url.Values) []web.Field {
	if form == nil {
		return fields
	}
	for i, f := range fields {
		switch f.Type {
		case "password":
		case "scopes":
			fields[i].Options = slices.Clone(f.Options)
			for j, o := range fields[i].Options {
				fields[i].Options[j].Selected = slices.Contains(form[f.Name], o.Value)
			}
			for _, v := range form[f.Name] {
				if !slices.ContainsFunc(f.Options, func(o web.Option) bool { return o.Value == v }) {
					fields[i].Options = append(fields[i].Options, web.Option{Value: v, Selected: true})
				}
			}
		case "select":
			fields[i].Options = slices.Clone(f.Options)
			for j, o := range fields[i].Options {
				fields[i].Options[j].Selected = o.Value == form.Get(f.Name)
			}
		default:
			if form.Has(f.Name) {
				fields[i].Value = form.Get(f.Name)
			}
		}
	}
	return fields
}
