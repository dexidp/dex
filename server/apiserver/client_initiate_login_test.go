package apiserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/storage/memory"
)

func TestClientInitiateLoginURIRoundTrip(t *testing.T) {
	logger := newLogger(t)
	client := newAPI(t, memory.New(logger), logger)
	t.Cleanup(client.Close)
	const uri = "https://app.example.com/login"

	created, err := client.CreateClient(t.Context(), &api.CreateClientReq{Client: &api.Client{
		Id: "tile", Secret: "test-secret", InitiateLoginUri: uri,
	}})
	require.NoError(t, err)
	require.Equal(t, uri, created.Client.InitiateLoginUri)
	listed, err := client.ListClients(t.Context(), &api.ListClientReq{})
	require.NoError(t, err)
	require.Len(t, listed.Clients, 1)
	require.Equal(t, uri, listed.Clients[0].InitiateLoginUri)

	newURI, empty := "https://app.example.com/login-2", ""
	for _, testCase := range []struct {
		name   string
		update *string
		want   string
	}{
		{name: "omitted", want: uri},
		{name: "replace", update: &newURI, want: newURI},
		{name: "clear", update: &empty},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := client.UpdateClient(t.Context(), &api.UpdateClientReq{Id: "tile", Name: testCase.name, InitiateLoginUri: testCase.update})
			require.NoError(t, err)
			stored, err := client.GetClient(t.Context(), &api.GetClientReq{Id: "tile"})
			require.NoError(t, err)
			require.Equal(t, testCase.want, stored.Client.InitiateLoginUri)
		})
	}
}

func TestClientInitiateLoginURIRejectsInsecure(t *testing.T) {
	logger := newLogger(t)
	client := newAPI(t, memory.New(logger), logger)
	t.Cleanup(client.Close)
	insecure := "http://app.example.com/login"

	_, err := client.CreateClient(t.Context(), &api.CreateClientReq{Client: &api.Client{
		Id: "tile", Secret: "test-secret", InitiateLoginUri: insecure,
	}})
	require.ErrorContains(t, err, "invalid initiate login URI")

	_, err = client.CreateClient(t.Context(), &api.CreateClientReq{Client: &api.Client{Id: "tile", Secret: "test-secret"}})
	require.NoError(t, err)
	_, err = client.UpdateClient(t.Context(), &api.UpdateClientReq{Id: "tile", InitiateLoginUri: &insecure})
	require.ErrorContains(t, err, "invalid initiate login URI")
	stored, err := client.GetClient(t.Context(), &api.GetClientReq{Id: "tile"})
	require.NoError(t, err)
	require.Empty(t, stored.Client.InitiateLoginUri)
}
