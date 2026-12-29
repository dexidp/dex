package storage

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// unsupportedURISchemes are schemes no client can be reached at. Everything
// else is allowed, because native apps register schemes of their own.
var unsupportedURISchemes = []string{"data", "file", "ftp", "javascript", "mailto", "vbscript", "ws", "wss"}

// portInsteadOfPath matches what follows the "scheme" in "localhost:5555/callback".
var portInsteadOfPath = regexp.MustCompile(`^[0-9]+(/|$)`)

// ValidateURIs refuses the URIs of the client that Dex can't use, so that a
// mistake shows up when the client is configured and not when a user logs in.
func (c Client) ValidateURIs() error {
	for _, uri := range c.RedirectURIs {
		// Dex adds these parameters itself.
		if err := validateURI(uri, "code", "state", "error"); err != nil {
			return fmt.Errorf("invalid redirect URI %q: %w", uri, err)
		}
	}
	for _, uri := range c.PostLogoutRedirectURIs {
		if err := validateURI(uri, "state"); err != nil {
			return fmt.Errorf("invalid post-logout redirect URI %q: %w", uri, err)
		}
	}
	if err := validateBackchannelLogoutURI(c.BackchannelLogoutURI); err != nil {
		return fmt.Errorf("invalid back-channel logout URI %q: %w", c.BackchannelLogoutURI, err)
	}
	return ValidateInitiateLoginURI(c.InitiateLoginURI)
}

// URIsWithFragment returns the URIs of the client that have a fragment. The
// specifications forbid it, but Dex has always accepted them, and single-page
// applications that route by the fragment work with the code flow.
func (c Client) URIsWithFragment() []string {
	var uris []string
	for _, uri := range slices.Concat(c.RedirectURIs, c.PostLogoutRedirectURIs, []string{c.BackchannelLogoutURI}) {
		if strings.Contains(uri, "#") {
			uris = append(uris, uri)
		}
	}
	return uris
}

// ValidateInitiateLoginURI requires https, as OIDC Dynamic Client Registration 1.0 does, except on a loopback host.
func ValidateInitiateLoginURI(uri string) error {
	if uri == "" {
		return nil
	}
	if err := validateURI(uri); err != nil {
		return fmt.Errorf("invalid initiate login URI %q: %w", uri, err)
	}
	u, err := url.Parse(uri)
	if err != nil {
		return err
	}
	host := u.Hostname()
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	if host == "" || u.User != nil || strings.Contains(uri, "#") || (u.Scheme != "https" && (u.Scheme != "http" || !loopback)) {
		return fmt.Errorf("invalid initiate login URI %q: want an absolute https URI without user info and fragment, or http for a loopback host", uri)
	}
	return nil
}

// validateBackchannelLogoutURI requires an absolute URI: Dex calls it itself.
func validateBackchannelLogoutURI(uri string) error {
	if uri == "" {
		return nil
	}
	if err := validateURI(uri); err != nil {
		return err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return errors.New("want an absolute http or https URI")
	}
	return nil
}

// validateURI is the check every URI of a client has to pass. A relative URI is
// fine here: the device callback and proxies in front of Dex use them.
func validateURI(uri string, reservedParams ...string) error {
	u, err := url.Parse(uri)
	if err != nil {
		// The error of url.Parse repeats the URI.
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			err = parseErr.Err
		}
		return err
	}
	if portInsteadOfPath.MatchString(u.Opaque) {
		return errors.New("no scheme")
	}
	if slices.Contains(unsupportedURISchemes, u.Scheme) {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() == "" {
		return errors.New("no host")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return err
	}
	for _, param := range reservedParams {
		if query.Has(param) {
			return fmt.Errorf("query parameter %q is reserved for the response", param)
		}
	}
	return nil
}
