package apiserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage/memory"
)

func TestClientExpiryRoundTrip(t *testing.T) {
	logger := newLogger(t)
	s := memory.New(logger)
	client := newAPIWithExpiry(t, s, logger, tokens.NewExpiryPolicy(time.Hour, nil, logger))
	t.Cleanup(client.Close)
	ctx := t.Context()

	_, err := client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{
		Id: "looser", Secret: "test-secret", Expiry: &api.ConnectorExpiry{IdTokens: "48h"},
	}})
	require.ErrorContains(t, err, "exceeds the global value")
	_, err = client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{
		Id: "broken", Secret: "test-secret", Expiry: &api.ConnectorExpiry{IdTokens: "bogus"},
	}})
	require.ErrorContains(t, err, "invalid expiry")

	_, err = client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{
		Id: "app", Secret: "test-secret", Expiry: &api.ConnectorExpiry{IdTokens: "10m"},
	}})
	require.NoError(t, err)
	stored, err := s.GetClient(ctx, "app")
	require.NoError(t, err)
	require.NotNil(t, stored.Expiry)
	require.Equal(t, "10m", stored.Expiry.IDTokens)

	got, err := client.GetClient(ctx, &api.GetClientReq{Id: "app"})
	require.NoError(t, err)
	require.Equal(t, "10m", got.Client.Expiry.GetIdTokens())
	listed, err := client.ListClients(ctx, &api.ListClientReq{})
	require.NoError(t, err)
	require.Len(t, listed.Clients, 1)
	require.Equal(t, "10m", listed.Clients[0].Expiry.GetIdTokens())

	_, err = client.UpdateClient(ctx, &api.UpdateClientReq{Id: "app", Name: "renamed"})
	require.NoError(t, err)
	got, err = client.GetClient(ctx, &api.GetClientReq{Id: "app"})
	require.NoError(t, err)
	require.Equal(t, "10m", got.Client.Expiry.GetIdTokens(), "an update without new_expiry keeps the override")

	_, err = client.UpdateClient(ctx, &api.UpdateClientReq{
		Id: "app", NewExpiry: &api.ConnectorExpiryUpdate{Value: &api.ConnectorExpiry{IdTokens: "2h"}},
	})
	require.ErrorContains(t, err, "exceeds the global value")

	_, err = client.UpdateClient(ctx, &api.UpdateClientReq{
		Id: "app", NewExpiry: &api.ConnectorExpiryUpdate{Value: &api.ConnectorExpiry{IdTokens: "20m"}},
	})
	require.NoError(t, err)
	got, err = client.GetClient(ctx, &api.GetClientReq{Id: "app"})
	require.NoError(t, err)
	require.Equal(t, "20m", got.Client.Expiry.GetIdTokens())

	_, err = client.UpdateClient(ctx, &api.UpdateClientReq{Id: "app", NewExpiry: &api.ConnectorExpiryUpdate{}})
	require.NoError(t, err)
	stored, err = s.GetClient(ctx, "app")
	require.NoError(t, err)
	require.Nil(t, stored.Expiry, "new_expiry without a value clears the override")
}
