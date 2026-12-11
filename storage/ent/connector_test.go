//go:build cgo
// +build cgo

package ent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

// The connector cache reopens a connector only when its stored resource
// version changes, so the version written must be the one read back.
func TestConnectorResourceVersion(t *testing.T) {
	sqlS, entS := openBoth(t)
	for _, tc := range []struct {
		name string
		s    storage.Storage
	}{{"sql", sqlS}, {"ent", entS}} {
		s := tc.s
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := storage.Connector{
				ID:              "mock",
				Type:            "mockCallback",
				Name:            "Mock",
				ResourceVersion: "1",
				Config:          []byte(`{}`),
			}
			require.NoError(t, s.CreateConnector(ctx, c))

			got, err := s.GetConnector(ctx, c.ID)
			require.NoError(t, err)
			require.Equal(t, "1", got.ResourceVersion)

			require.NoError(t, s.UpdateConnector(ctx, c.ID, func(old storage.Connector) (storage.Connector, error) {
				require.Equal(t, "1", old.ResourceVersion)
				old.ResourceVersion = "2"
				return old, nil
			}))

			got, err = s.GetConnector(ctx, c.ID)
			require.NoError(t, err)
			require.Equal(t, "2", got.ResourceVersion)

			list, err := s.ListConnectors(ctx)
			require.NoError(t, err)
			require.Len(t, list, 1)
			require.Equal(t, "2", list[0].ResourceVersion)
		})
	}
}
