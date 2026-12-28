package apiserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func TestClientURIsRejected(t *testing.T) {
	logger := newLogger(t)
	s := memory.New(logger)
	client := newAPI(t, s, logger)
	t.Cleanup(client.Close)

	bad := "ftp://app.example.com/"
	uris := []string{"https://app.example.com/ok", bad}

	for name, c := range map[string]*api.Client{
		"redirect":     {RedirectUris: uris},
		"post-logout":  {PostLogoutRedirectUris: uris},
		"back-channel": {BackchannelLogoutUri: bad},
	} {
		t.Run("create "+name, func(t *testing.T) {
			c.Id, c.Secret = "refused", "test-secret"
			_, err := client.CreateClient(t.Context(), &api.CreateClientReq{Client: c})
			require.ErrorContains(t, err, `unsupported scheme "ftp"`)
			_, err = s.GetClient(t.Context(), "refused")
			require.ErrorIs(t, err, storage.ErrNotFound)
		})
	}

	// Stored before the check existed.
	old := storage.Client{ID: "app", Secret: "test-secret", RedirectURIs: []string{"https://app.example.com/?state=1"}}
	require.NoError(t, s.CreateClient(t.Context(), old))

	for name, req := range map[string]*api.UpdateClientReq{
		"redirect":        {RedirectUris: uris},
		"new redirect":    {NewRedirectUris: &api.StringList{Values: uris}},
		"post-logout":     {PostLogoutRedirectUris: uris},
		"new post-logout": {NewPostLogoutRedirectUris: &api.StringList{Values: uris}},
		"back-channel":    {BackchannelLogoutUri: &bad},
	} {
		t.Run("update "+name, func(t *testing.T) {
			req.Id = "app"
			_, err := client.UpdateClient(t.Context(), req)
			require.ErrorContains(t, err, `unsupported scheme "ftp"`)
			stored, err := s.GetClient(t.Context(), "app")
			require.NoError(t, err)
			require.Equal(t, old, stored)
		})
	}

	_, err := client.UpdateClient(t.Context(), &api.UpdateClientReq{Id: "app", Name: "New name"})
	require.NoError(t, err)
	stored, err := s.GetClient(t.Context(), "app")
	require.NoError(t, err)
	require.Equal(t, "New name", stored.Name)

	// The new_* fields win, so the ignored plain ones are not checked.
	_, err = client.UpdateClient(t.Context(), &api.UpdateClientReq{
		Id:           "app",
		RedirectUris: uris, NewRedirectUris: &api.StringList{},
		PostLogoutRedirectUris: uris, NewPostLogoutRedirectUris: &api.StringList{},
	})
	require.NoError(t, err)
	stored, err = s.GetClient(t.Context(), "app")
	require.NoError(t, err)
	require.Empty(t, stored.RedirectURIs)
	require.Empty(t, stored.PostLogoutRedirectURIs)
}
