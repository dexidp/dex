package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

func TestMethods(t *testing.T) {
	const origin = "https://app.example"

	r := mux.NewRouter()
	m := New(Config{
		Router:      r,
		Headers:     http.Header{"X-Common": {"yes"}},
		Instrument:  func(_ string, h http.Handler) http.HandlerFunc { return h.ServeHTTP },
		CORSOrigins: []string{origin},
		MethodNotAllowed: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusMethodNotAllowed)
		},
	})
	accept := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }
	m.HandleFunc("/any", accept)
	m.HandleFunc("/page", accept, http.MethodGet, http.MethodPost)
	m.HandleCORS("/api", accept, http.MethodPost)

	tests := []struct {
		method, path string
		want         int
		allow        string
	}{
		{http.MethodPut, "/any", http.StatusAccepted, ""},
		{http.MethodGet, "/page", http.StatusAccepted, ""},
		{http.MethodPost, "/page", http.StatusAccepted, ""},
		{http.MethodPut, "/page", http.StatusMethodNotAllowed, "GET, POST"},
		{http.MethodPost, "/api", http.StatusAccepted, ""},
		{http.MethodGet, "/api", http.StatusMethodNotAllowed, "POST"},
		{http.MethodOptions, "/api", http.StatusOK, ""}, // preflight, answered by the CORS handler
	}
	for _, tc := range tests {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)

			require.Equal(t, tc.want, rr.Code)
			require.Equal(t, tc.allow, rr.Header().Get("Allow"))
			require.Equal(t, "yes", rr.Header().Get("X-Common"))
			if tc.path == "/api" {
				require.Equal(t, origin, rr.Header().Get("Access-Control-Allow-Origin"))
			}
		})
	}
}

func TestHeadServedAsGet(t *testing.T) {
	r := mux.NewRouter()
	m := New(Config{
		Router:     r,
		Instrument: func(_ string, h http.Handler) http.HandlerFunc { return h.ServeHTTP },
		MethodNotAllowed: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusMethodNotAllowed)
		},
	})
	page := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Method", r.Method)
		io.WriteString(w, "page")
	}
	m.HandleFunc("/page", page, http.MethodGet, http.MethodHead)
	m.HandleFunc("/callback", page, http.MethodGet)

	s := httptest.NewServer(r)
	defer s.Close()

	resp, err := http.Head(s.URL + "/page")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.MethodGet, resp.Header.Get("X-Method"))
	require.Empty(t, body)

	resp, err = http.Head(s.URL + "/callback")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}
