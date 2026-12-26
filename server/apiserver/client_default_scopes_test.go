package apiserver

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/storage/memory"
)

func newInMemoryAPI(t *testing.T) api.DexClient {
	t.Helper()
	logger := newLogger(t)
	listener := bufconn.Listen(64 * 1024)
	t.Cleanup(func() { listener.Close() })
	server := grpc.NewServer()
	api.RegisterDexServer(server, NewAPI(memory.New(logger), logger, "test", nil, nil, nil, nil))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	connection, err := grpc.NewClient("passthrough:///dex",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { connection.Close() })
	return api.NewDexClient(connection)
}

func TestClientDefaultScopesRoundTrip(t *testing.T) {
	client := newInMemoryAPI(t)
	ctx := t.Context()
	const id = "app"
	initial := []string{"openid", "groups"}
	replacement := []string{"profile", "email"}

	checkStored := func(t *testing.T, want []string) {
		t.Helper()
		got, err := client.GetClient(ctx, &api.GetClientReq{Id: id})
		require.NoError(t, err)
		require.Equal(t, want, got.Client.DefaultScopes)

		listed, err := client.ListClients(ctx, &api.ListClientReq{})
		require.NoError(t, err)
		require.Len(t, listed.Clients, 1)
		require.Equal(t, id, listed.Clients[0].Id)
		require.Equal(t, want, listed.Clients[0].DefaultScopes)
	}

	created, err := client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{Id: id, DefaultScopes: initial}})
	require.NoError(t, err)
	require.Equal(t, initial, created.Client.DefaultScopes)
	checkStored(t, initial)

	for _, tc := range []struct {
		name   string
		update *api.StringList
		want   []string
	}{
		{name: "omitted", want: initial},
		{name: "replace", update: &api.StringList{Values: replacement}, want: replacement},
		{name: "clear", update: &api.StringList{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.UpdateClient(ctx, &api.UpdateClientReq{Id: id, Name: tc.name, NewDefaultScopes: tc.update})
			require.NoError(t, err)
			checkStored(t, tc.want)
		})
	}
}

func TestClientDefaultScopesRejectsUnsupportedScopes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scope   string
		wantErr string
	}{
		{name: "unknown scope", scope: "unrecognized", wantErr: "unsupported authorization scope"},
		{
			name:    "cross-client audience",
			scope:   "audience:server:client_id:peer",
			wantErr: "cross-client audience scopes must be requested explicitly",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newInMemoryAPI(t)
			ctx := t.Context()
			const id = "app"
			invalid := []string{"openid", tc.scope}

			_, err := client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{Id: id, DefaultScopes: invalid}})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, tc.wantErr)

			valid := []string{"openid", "groups"}
			created, err := client.CreateClient(ctx, &api.CreateClientReq{Client: &api.Client{Id: id, DefaultScopes: valid}})
			require.NoError(t, err)
			require.False(t, created.AlreadyExists)
			_, err = client.UpdateClient(ctx, &api.UpdateClientReq{Id: id, NewDefaultScopes: &api.StringList{Values: invalid}})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.ErrorContains(t, err, tc.wantErr)

			got, err := client.GetClient(ctx, &api.GetClientReq{Id: id})
			require.NoError(t, err)
			require.Equal(t, valid, got.Client.DefaultScopes)
		})
	}
}
