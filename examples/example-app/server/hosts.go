package server

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// knownHosts refuses requests whose Host header is not one the app is reached
// by. The admin console has no authentication, and under DNS rebinding another
// site's name resolves to this app and passes for the same origin.
//
// With neither a listen address nor a redirect URI there is nothing to compare
// against, and every host is accepted.
func knownHosts(listenAddr, redirectURI string, next http.Handler) (http.Handler, error) {
	if listenAddr == "" && redirectURI == "" {
		return next, nil
	}

	known := make(map[string]bool)
	// A browser leaves the scheme's default port out of Host, so both spellings
	// of it are added.
	add := func(scheme, host, port string) {
		defaultPort := "80"
		if scheme == "https" {
			defaultPort = "443"
		}
		if port == "" {
			port = defaultPort
		}
		withPort := net.JoinHostPort(host, port)
		known[strings.ToLower(withPort)] = true
		if port == defaultPort {
			known[strings.ToLower(strings.TrimSuffix(withPort, ":"+port))] = true
		}
	}

	for i, address := range []string{listenAddr, redirectURI} {
		if address == "" {
			continue
		}
		u, err := url.Parse(address)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %v", address, err)
		}
		add(u.Scheme, u.Hostname(), u.Port())

		listening := i == 0
		if ip := net.ParseIP(u.Hostname()); listening && (strings.EqualFold(u.Hostname(), "localhost") || ip.IsLoopback()) {
			for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
				add(u.Scheme, host, u.Port())
			}
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !known[strings.ToLower(r.Host)] {
			http.Error(w, "misdirected request: this app is not served under that host name", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	}), nil
}
