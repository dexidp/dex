package signer

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

// countingStorage counts the reads of the signing keys.
type countingStorage struct {
	storage.Storage

	reads atomic.Int64
}

func (s *countingStorage) GetKeys(ctx context.Context) (storage.Keys, error) {
	s.reads.Add(1)
	return s.Storage.GetKeys(ctx)
}

func TestLocalSignerCachesKeysUntilNextRotation(t *testing.T) {
	ctx := t.Context()
	s := &countingStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}

	now := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	ls := newTestLocalSigner(t, LocalConfig{KeysRotationPeriod: "6h"}, s, func() time.Time { return now })
	require.NoError(t, ls.rotator.rotate(false))

	payload := []byte(`{"sub":"foo"}`)

	before := s.reads.Load()
	for range 10 {
		_, err := ls.Algorithm(ctx)
		require.NoError(t, err)
		_, err = ls.Sign(ctx, payload)
		require.NoError(t, err)
	}
	assert.Equal(t, int64(1), s.reads.Load()-before, "keys must be read once before their next rotation")

	// Past the next rotation the keys are read on every call until they are rotated.
	keys, err := s.Storage.GetKeys(ctx)
	require.NoError(t, err)
	now = keys.NextRotation

	before = s.reads.Load()
	for range 2 {
		_, err = ls.Sign(ctx, payload)
		require.NoError(t, err)
	}
	assert.Equal(t, int64(2), s.reads.Load()-before, "expired keys must not be cached")

	require.NoError(t, ls.rotator.rotate(false))

	before = s.reads.Load()
	for range 3 {
		_, err = ls.Sign(ctx, payload)
		require.NoError(t, err)
	}
	assert.Equal(t, int64(1), s.reads.Load()-before, "rotated keys must be cached again")
}

func TestLocalSignerRefreshesKeysRotatedElsewhere(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	s := memory.New(logger)

	now := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	ls := newTestLocalSigner(t, LocalConfig{KeysRotationPeriod: "6h"}, s, func() time.Time { return now })
	require.NoError(t, ls.rotator.rotate(false))
	ls.refreshKeys(ctx)

	first, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)
	require.Len(t, first, 1)

	// Another instance sharing the storage rotates the keys out of schedule.
	other := newTestLocalSigner(t, LocalConfig{KeysRotationPeriod: "6h"}, s, func() time.Time { return now.Add(7 * time.Hour) })
	require.NoError(t, other.rotator.rotate(false))

	// The key set is read from the storage: it has the new signing key and keeps
	// the previous one for verification.
	validation, err := ls.ValidationKeys(ctx)
	require.NoError(t, err)
	require.Len(t, validation, 2)
	newKeyID := validation[0].KeyID
	assert.NotEqual(t, first[0].KeyID, newKeyID)
	assert.Equal(t, first[0].KeyID, validation[1].KeyID)

	payload := []byte(`{"sub":"foo"}`)
	token, err := ls.Sign(ctx, payload)
	require.NoError(t, err)
	assert.Equal(t, first[0].KeyID, tokenKeyID(t, token), "tokens must be signed with the cached key")
	requireVerifiedByAnyKey(t, token, jose.RS256, validation, payload)

	ls.refreshKeys(ctx)

	token, err = ls.Sign(ctx, payload)
	require.NoError(t, err)
	assert.Equal(t, newKeyID, tokenKeyID(t, token), "the refresh must load the rotated keys")
}

func tokenKeyID(t *testing.T, token string) string {
	t.Helper()

	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256, jose.ES256})
	require.NoError(t, err)
	return jws.Signatures[0].Header.KeyID
}

func TestLocalSignerDoesNotCacheMissingKeys(t *testing.T) {
	ctx := t.Context()
	s := &countingStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
	ls := newTestLocalSigner(t, LocalConfig{}, s, nil)

	for range 2 {
		_, err := ls.Sign(ctx, []byte(`{}`))
		require.Error(t, err)
	}
	assert.Equal(t, int64(2), s.reads.Load())
}
