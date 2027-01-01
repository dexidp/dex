package server_test

import (
	"net"
	"net/http"
	"testing"
)

func TestKnownHosts(t *testing.T) {
	app := newApp(t)
	_, port, err := net.SplitHostPort(app.url[len("http://"):])
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]bool{
		"127.0.0.1:" + port:    true,
		"localhost:" + port:    true,
		"LocalHost:" + port:    true,
		"[::1]:" + port:        true,
		"evil.example:5555":    false,
		"evil.example:" + port: false,
		"localhost:1":          false,
		"localhost":            false,
	}
	for host, allowed := range tests {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			path := "/admin"
			if method == http.MethodPost {
				path = "/logout"
			}
			req, err := http.NewRequest(method, app.url+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			resp, err := app.browser().client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if got := resp.StatusCode != http.StatusMisdirectedRequest; got != allowed {
				t.Errorf("%s with Host %q: status %d, want allowed=%v", method, host, resp.StatusCode, allowed)
			}
		}
	}
}
