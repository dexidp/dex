//go:build cgo
// +build cgo

package ent

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

// The API accepts client and connector IDs of any length, and the sql
// backend stores them in a text column, so ent must not reject IDs longer
// than 100 bytes.
var longID = strings.Repeat("a", 101)

func TestLongClientID(t *testing.T) {
	sqlS, entS := openBoth(t)
	ctx := context.Background()
	c := baseClient(longID)
	require.NoError(t, sqlS.CreateClient(ctx, c), "sql backend error")
	require.NoError(t, entS.CreateClient(ctx, c), "ent backend error")

	got, err := entS.GetClient(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, c.ID, got.ID)

	require.NoError(t, entS.UpdateClient(ctx, c.ID, func(old storage.Client) (storage.Client, error) {
		old.Name = "renamed"
		return old, nil
	}))
	got, err = entS.GetClient(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "renamed", got.Name)
}

func TestLongConnectorID(t *testing.T) {
	sqlS, entS := openBoth(t)
	ctx := context.Background()
	c := storage.Connector{
		ID:              longID,
		Type:            "mockCallback",
		Name:            "mock",
		ResourceVersion: "1",
		Config:          []byte(`{}`),
	}
	require.NoError(t, sqlS.CreateConnector(ctx, c), "sql backend error")
	require.NoError(t, entS.CreateConnector(ctx, c), "ent backend error")

	got, err := entS.GetConnector(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, c.ID, got.ID)

	connectors, err := entS.ListConnectors(ctx)
	require.NoError(t, err)
	require.Len(t, connectors, 1)
	require.Equal(t, longID, connectors[0].ID)
}
