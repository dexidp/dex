package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/internal"
	"github.com/dexidp/dex/server/mfa"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/storage"
)

// syncBuffer is a bytes.Buffer safe for concurrent writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()

	var lines []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var l map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &l))
		lines = append(lines, l)
	}
	return lines
}

// TestLoginExpired checks that every step of a login whose auth request is gone
// or has expired answers 400 with the same page and logs a warning, instead of
// "Requested resource does not exist.", "User session error." or a 500.
func TestLoginExpired(t *testing.T) {
	hmacKey := []byte("0123456789abcdef0123456789abcdef")
	gone := storage.AuthRequest{ID: "gone", HMACKey: hmacKey}

	tests := []struct {
		name   string
		method string
		target string
		form   url.Values
		// expired stores the auth request, started with connectorID, with an
		// expiry in the past instead of leaving it out of the storage.
		expired     bool
		connectorID string
	}{
		{name: "login form", method: http.MethodGet, target: "/auth/test/login?state=gone"},
		{name: "login form submit", method: http.MethodPost, target: "/auth/test/login?state=gone", form: url.Values{"login": {"test"}, "password": {"test"}}},
		{name: "expired login form submit", method: http.MethodPost, target: "/auth/test/login?state=gone", form: url.Values{"login": {"test"}, "password": {"test"}}, expired: true, connectorID: "test"},
		{name: "connector callback", method: http.MethodGet, target: "/callback?state=gone&code=x"},
		{name: "expired connector callback", method: http.MethodGet, target: "/callback?state=gone&code=x", expired: true, connectorID: "mock"},
		{name: "approval", method: http.MethodPost, target: internal.StepURL("/approval", gone, internal.StepApproval, nil), form: url.Values{"approval": {"approve"}}},
		{name: "dispatcher", method: http.MethodGet, target: internal.StepURL("/auth", gone, internal.StepContinue, nil)},
		{name: "expired dispatcher", method: http.MethodGet, target: internal.StepURL("/auth", gone, internal.StepContinue, nil), expired: true, connectorID: "mock"},
		{name: "second factor entry", method: http.MethodGet, target: internal.StepURL("/mfa", gone, internal.StepMFA, nil)},
		{
			name:   "second factor",
			method: http.MethodPost,
			target: internal.StepURL("/mfa/totp", gone, internal.Authenticator("totp"), url.Values{"authenticator": {"totp"}}),
			form:   url.Values{"totp": {"000000"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			httpServer, s := newTestServer(t, func(c *Config) {
				c.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
				c.MFAProviders = map[string]mfa.Provider{"totp": mfa.NewTOTPProvider("dex", nil)}
			})
			defer httpServer.Close()
			mockConnectorDataTestStorage(t, s.storage)

			if tt.expired {
				require.NoError(t, s.storage.CreateAuthRequest(t.Context(), storage.AuthRequest{
					ID:            gone.ID,
					ClientID:      "test",
					ConnectorID:   tt.connectorID,
					ResponseTypes: []string{oauth2.ResponseTypeCode},
					RedirectURI:   "https://auth.example.com",
					Expiry:        time.Now().Add(-time.Minute),
					LoggedIn:      true,
					MFAValidated:  true,
					HMACKey:       hmacKey,
				}))
			}

			var body *strings.Reader
			if tt.form != nil {
				body = strings.NewReader(tt.form.Encode())
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tt.method, tt.target, body)
			if tt.form != nil {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)

			assert.Equal(t, http.StatusBadRequest, rr.Code)
			assert.Contains(t, rr.Body.String(), "Your login request has expired. Go back to the application and sign in again.")

			var warned bool
			for _, l := range logs.lines(t) {
				assert.NotEqual(t, "ERROR", l["level"], "%v", l)
				if l["msg"] == "login request expired or not found" {
					warned = true
					assert.Equal(t, "WARN", l["level"], "%v", l)
					assert.Equal(t, req.URL.Path, l["path"], "%v", l)
				}
			}
			assert.True(t, warned, "the expired login must be logged")
		})
	}
}
