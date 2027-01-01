package flows

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// formFields describes the inputs of a grant's or a tool's form.
type formFields func(c *Client, st session.State) []web.Field

// checkForm trims the pasted tokens in form and reports the required fields
// left empty.
func checkForm(fields []web.Field, form url.Values) error {
	var missing []string
	for _, f := range fields {
		if f.Type == "textarea" {
			form.Set(f.Name, strings.TrimSpace(form.Get(f.Name)))
		}
		if f.Required && form.Get(f.Name) == "" {
			missing = append(missing, f.Name)
		}
	}
	switch len(missing) {
	case 0:
		return nil
	case 1:
		return errors.New(missing[0] + " is required")
	default:
		return fmt.Errorf("%s are required", strings.Join(missing, " and "))
	}
}
