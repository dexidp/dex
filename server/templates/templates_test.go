package templates

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/web"
)

func TestRelativeURL(t *testing.T) {
	tests := []struct {
		name       string
		serverPath string
		reqPath    string
		assetPath  string
		expected   string
	}{
		{
			name:       "server-root-req-one-level-asset-two-level",
			serverPath: "/",
			reqPath:    "/auth",
			assetPath:  "/theme/main.css",
			expected:   "theme/main.css",
		},
		{
			name:       "server-one-level-req-one-level-asset-two-level",
			serverPath: "/dex",
			reqPath:    "/dex/auth",
			assetPath:  "/theme/main.css",
			expected:   "theme/main.css",
		},
		{
			name:       "server-root-req-two-level-asset-three-level",
			serverPath: "/dex",
			reqPath:    "/dex/auth/connector",
			assetPath:  "assets/css/main.css",
			expected:   "../assets/css/main.css",
		},
		{
			name:       "server-root-page",
			serverPath: "/dex",
			reqPath:    "/dex",
			assetPath:  "static/main.css",
			expected:   "dex/static/main.css",
		},
		{
			// A browser at "/dex/idp" resolves against "/dex/", so the asset
			// sits one segment below that.
			name:       "server-root-page-nested",
			serverPath: "/dex/idp",
			reqPath:    "/dex/idp",
			assetPath:  "theme/styles.css",
			expected:   "idp/theme/styles.css",
		},
		{
			name:       "server-root-no-subpath",
			serverPath: "/",
			reqPath:    "/",
			assetPath:  "static/main.css",
			expected:   "static/main.css",
		},
		{
			name:       "external-url",
			serverPath: "/dex",
			reqPath:    "/dex/auth/connector",
			assetPath:  "https://kubernetes.io/images/favicon.png",
			expected:   "https://kubernetes.io/images/favicon.png",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := relativeURL(test.serverPath, test.reqPath, test.assetPath)
			if actual != test.expected {
				t.Fatalf("Got '%s'. Expected '%s'", actual, test.expected)
			}
		})
	}
}

func TestSortConnectors(t *testing.T) {
	connectors := []ConnectorInfo{
		{ID: "keycloak", Name: "keycloak"},
		{ID: "okta", Name: "Okta"},
		{ID: "azure", Name: "azure ad"},
		{ID: "google", Name: "Google"},
	}

	sortConnectors(connectors)

	// Byte order would have put both lowercase names below both capitalised
	// ones, which is a property of ASCII rather than of anything the operator
	// meant by naming a connector.
	expected := []string{"azure ad", "Google", "keycloak", "Okta"}
	for i, name := range expected {
		if connectors[i].Name != name {
			t.Fatalf("position %d: got %q, expected %q", i, connectors[i].Name, name)
		}
	}
}

func TestSortConnectorsKeepsCaseVariantsStable(t *testing.T) {
	connectors := []ConnectorInfo{
		{ID: "second", Name: "SSO"},
		{ID: "first", Name: "sso"},
	}

	sortConnectors(connectors)

	if connectors[0].ID != "second" || connectors[1].ID != "first" {
		t.Fatalf("names differing only in case were reordered: %q, %q", connectors[0].ID, connectors[1].ID)
	}
}

func TestAssetsVersion(t *testing.T) {
	assets := fstest.MapFS{
		"static/main.css":        {Data: []byte("body {}")},
		"themes/light/style.css": {Data: []byte("a {}")},
		"templates/header.html":  {Data: []byte("<html>")},
	}
	version := assetsVersion(assets)
	assert.Len(t, version, 16)
	assert.Equal(t, version, assetsVersion(assets), "the same assets must give the same version")

	changed := fstest.MapFS{
		"static/main.css":        {Data: []byte("body { margin: 0 }")},
		"themes/light/style.css": assets["themes/light/style.css"],
		"templates/header.html":  assets["templates/header.html"],
	}
	assert.NotEqual(t, version, assetsVersion(changed), "a changed file must change the version")

	renamed := fstest.MapFS{
		"static/other.css":       assets["static/main.css"],
		"themes/light/style.css": assets["themes/light/style.css"],
		"templates/header.html":  assets["templates/header.html"],
	}
	assert.NotEqual(t, version, assetsVersion(renamed), "a renamed file must change the version")
}

func TestPagesLinkVersionedStylesheets(t *testing.T) {
	//nolint:dogsled // only the templates are needed here
	_, _, _, tmpls, err := LoadWebConfig(Config{WebFS: web.FS(), IssuerURL: "https://dex.example.com"})
	require.NoError(t, err)

	version := assetsVersion(web.FS())
	w := httptest.NewRecorder()
	require.NoError(t, tmpls.Login(httptest.NewRequest(http.MethodGet, "/auth", nil), w, []ConnectorInfo{{ID: "local", Name: "Email"}}))

	body := w.Body.String()
	assert.Contains(t, body, `href="static/main.css?v=`+version+`"`)
	assert.Contains(t, body, `href="theme/styles.css?v=`+version+`"`)
}

func TestAssetsCacheControl(t *testing.T) {
	static, theme, _, _, err := LoadWebConfig(Config{WebFS: web.FS(), IssuerURL: "https://dex.example.com"})
	require.NoError(t, err)
	current := "?v=" + assetsVersion(web.FS())

	tests := []struct {
		name             string
		handler          http.Handler
		target           string
		wantStatus       int
		wantCacheControl string
	}{
		{
			name:             "stylesheet of this version",
			handler:          static,
			target:           "/main.css" + current,
			wantStatus:       http.StatusOK,
			wantCacheControl: cacheImmutable,
		},
		{
			name:             "theme stylesheet of this version",
			handler:          theme,
			target:           "/styles.css" + current,
			wantStatus:       http.StatusOK,
			wantCacheControl: cacheImmutable,
		},
		{
			name:             "stylesheet of another version",
			handler:          static,
			target:           "/main.css?v=0123456789abcdef",
			wantStatus:       http.StatusOK,
			wantCacheControl: cacheNoStore,
		},
		{
			name:       "asset without a version",
			handler:    theme,
			target:     "/logo.svg",
			wantStatus: http.StatusOK,
		},
		{
			name:       "missing asset of this version",
			handler:    static,
			target:     "/missing.css" + current,
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tt.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.target, nil))
			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantCacheControl, w.Header().Get("Cache-Control"))
		})
	}
}

// webFSWithLogo returns a copy of the built-in web assets in which the logos of
// the theme are the given files only.
func webFSWithLogo(t *testing.T, theme string, logos ...string) fs.FS {
	t.Helper()

	files := fstest.MapFS{}
	err := fs.WalkDir(web.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(name, "themes/"+theme+"/logo.") {
			return err
		}
		data, err := fs.ReadFile(web.FS(), name)
		files[name] = &fstest.MapFile{Data: data}
		return err
	})
	require.NoError(t, err)
	for _, logo := range logos {
		files["themes/"+theme+"/"+logo] = &fstest.MapFile{Data: []byte("logo")}
	}

	return files
}

func TestDefaultLogo(t *testing.T) {
	tests := []struct {
		name    string
		webFS   fs.FS
		theme   string
		logoURL string
		want    string
	}{
		{name: "built-in light theme", webFS: web.FS(), theme: "light", want: "theme/logo.svg"},
		{name: "built-in dark theme", webFS: web.FS(), theme: "dark", want: "theme/logo.svg"},
		{name: "theme with a png logo only", webFS: webFSWithLogo(t, "light", "logo.png"), theme: "light", want: "theme/logo.png"},
		{name: "theme with both logos", webFS: webFSWithLogo(t, "light", "logo.png", "logo.svg"), theme: "light", want: "theme/logo.svg"},
		{name: "logo set in the config", webFS: web.FS(), theme: "light", logoURL: "https://example.com/logo.png", want: "https://example.com/logo.png"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, tmpls, err := LoadWebConfig(Config{WebFS: tc.webFS, Theme: tc.theme, LogoURL: tc.logoURL, IssuerURL: "https://dex.example.com"})
			require.NoError(t, err)

			w := httptest.NewRecorder()
			require.NoError(t, tmpls.Login(httptest.NewRequest(http.MethodGet, "/auth", nil), w, []ConnectorInfo{{ID: "local", Name: "Email"}}))

			assert.Contains(t, w.Body.String(), `<img class="theme-navbar__logo" src="`+tc.want+`">`)
		})
	}
}
