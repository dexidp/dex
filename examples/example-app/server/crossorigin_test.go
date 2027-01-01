package server_test

import (
	"net/http"
	"testing"
)

func TestCrossOriginProtection(t *testing.T) {
	app := newApp(t)

	tests := []struct {
		name      string
		path      string
		headers   map[string]string
		forbidden bool
	}{
		{
			name:      "cross-site logout",
			path:      "/logout",
			headers:   map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"},
			forbidden: true,
		},
		{
			name:      "foreign origin without fetch metadata",
			path:      "/logout",
			headers:   map[string]string{"Origin": "https://evil.example"},
			forbidden: true,
		},
		{
			name:    "same-origin logout",
			path:    "/logout",
			headers: map[string]string{"Sec-Fetch-Site": "same-origin"},
		},
		{
			name: "server-to-server back-channel logout",
			path: "/backchannel-logout",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := app.browser().do(http.MethodPost, tc.path, nil, tc.headers)
			if got := resp.status == http.StatusForbidden; got != tc.forbidden {
				t.Errorf("status %d, want forbidden=%v", resp.status, tc.forbidden)
			}
		})
	}
}
