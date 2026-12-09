package grants

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/oauth2"
)

func TestSetClientChallenge(t *testing.T) {
	invalidClient := &oauth2.Error{Type: oauth2.InvalidClient, Status: http.StatusUnauthorized}
	tests := []struct {
		name          string
		authorization string
		oerr          *oauth2.Error
		wantChallenge string
	}{
		{"basic auth, invalid client", "Basic Yzpz", invalidClient, `Basic realm="dex"`},
		{"basic auth with lowercase scheme, invalid client", "basic Yzpz", invalidClient, `Basic realm="dex"`},
		{"malformed basic auth, invalid client", "Basic not-valid-base64", invalidClient, `Basic realm="dex"`},
		{"basic scheme without credentials, invalid client", "Basic", invalidClient, `Basic realm="dex"`},
		{"form auth, invalid client", "", invalidClient, ""},
		{"bearer auth, invalid client", "Bearer token", invalidClient, ""},
		{"basic auth, invalid client answered with 400", "Basic Yzpz", &oauth2.Error{Type: oauth2.InvalidClient, Status: http.StatusBadRequest}, ""},
		{"basic auth, invalid grant", "Basic Yzpz", &oauth2.Error{Type: oauth2.InvalidGrant, Status: http.StatusBadRequest}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader("client_id=c&client_secret=s"))
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			w := httptest.NewRecorder()
			SetClientChallenge(w, r, tc.oerr)
			require.Equal(t, tc.wantChallenge, w.Header().Get("WWW-Authenticate"))
		})
	}
}
