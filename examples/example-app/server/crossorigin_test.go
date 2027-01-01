package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dexidp/dex/examples/example-app/session"
)

func TestCrossOriginProtection(t *testing.T) {
	handler := (&Server{sessions: session.NewStore()}).routes()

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
			r := httptest.NewRequest(http.MethodPost, tc.path, nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, r)

			if got := w.Code == http.StatusForbidden; got != tc.forbidden {
				t.Errorf("status %d, want forbidden=%v", w.Code, tc.forbidden)
			}
		})
	}
}
