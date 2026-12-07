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
		basicAuth     bool
		oerr          *oauth2.Error
		wantChallenge string
	}{
		{"basic auth, invalid client", true, invalidClient, `Basic realm="dex"`},
		{"form auth, invalid client", false, invalidClient, ""},
		{"basic auth, invalid client answered with 400", true, &oauth2.Error{Type: oauth2.InvalidClient, Status: http.StatusBadRequest}, ""},
		{"basic auth, invalid grant", true, &oauth2.Error{Type: oauth2.InvalidGrant, Status: http.StatusBadRequest}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader("client_id=c&client_secret=s"))
			if tc.basicAuth {
				r.SetBasicAuth("c", "s")
			}
			w := httptest.NewRecorder()
			SetClientChallenge(w, r, tc.oerr)
			require.Equal(t, tc.wantChallenge, w.Header().Get("WWW-Authenticate"))
		})
	}
}
