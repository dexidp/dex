package templates

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/web"
)

// Kubernetes mounts a ConfigMap as links to files in "..data", itself a link to a directory.
func TestLoadTemplatesFromConfigMap(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, web.FS()))

	templates := filepath.Join(dir, "templates")
	files, err := fs.Glob(os.DirFS(templates), "*.html")
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(templates, "..2026_12_25"), 0o755))
	require.NoError(t, os.Symlink("..2026_12_25", filepath.Join(templates, "..data")))
	for _, name := range files {
		require.NoError(t, os.Rename(filepath.Join(templates, name), filepath.Join(templates, "..2026_12_25", name)))
		require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(templates, name)))
	}

	_, err = loadTemplates(Config{WebFS: os.DirFS(dir), IssuerURL: "https://dex.example.com"}, "templates", "")
	require.NoError(t, err)
}
