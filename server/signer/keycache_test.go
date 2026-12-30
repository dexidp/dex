package signer

import (
	"context"
	"errors"
	"log/slog"
	"sync"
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

	reads  atomic.Int64
	writes atomic.Int64
	// failWrites is the number of next writes that fail.
	failWrites atomic.Int64
}

func (s *countingStorage) UpdateKeys(ctx context.Context, updater func(storage.Keys) (storage.Keys, error)) error {
	if s.failWrites.Add(-1) >= 0 {
		return errors.New("conflict")
	}
	err := s.Storage.UpdateKeys(ctx, updater)
	if err == nil {
		s.writes.Add(1)
	}
	return err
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

// A key created by an instance with a shorter ID token lifetime must not be used
// before this instance's own lifetime is stored with it.
func TestKeyCacheRecordsLifetimeOfAdoptedKey(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	setup := func(t *testing.T) *countingStorage {
		s := &countingStorage{Storage: memory.New(slog.New(slog.DiscardHandler))}
		strategy, err := rotationStrategyForAlgorithm(6*time.Hour, time.Hour, jose.ES256)
		require.NoError(t, err)
		require.NoError(t, keyRotator{s, strategy, clock, slog.New(slog.DiscardHandler)}.rotate(false))
		s.writes.Store(0)
		return s
	}
	recorded := func(t *testing.T, s storage.Storage) time.Duration {
		keys, err := s.GetKeys(ctx)
		require.NoError(t, err)
		return keys.IDTokensValidFor
	}

	t.Run("longer lifetime is stored once", func(t *testing.T) {
		s := setup(t)
		c := newKeyCache(s, 24*time.Hour, clock)

		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				keys, err := c.get(ctx)
				assert.NoError(t, err)
				assert.Equal(t, 24*time.Hour, keys.IDTokensValidFor)
			})
		}
		wg.Wait()
		_, err := c.refresh(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(1), s.writes.Load())
		assert.Equal(t, 24*time.Hour, recorded(t, s))
	})

	t.Run("same or shorter lifetime writes nothing", func(t *testing.T) {
		s := setup(t)
		for _, validFor := range []time.Duration{time.Hour, time.Minute} {
			_, err := newKeyCache(s, validFor, clock).get(ctx)
			require.NoError(t, err)
		}
		assert.Zero(t, s.writes.Load())
		assert.Equal(t, time.Hour, recorded(t, s))
	})

	t.Run("conflict with another instance is retried", func(t *testing.T) {
		s := setup(t)
		s.failWrites.Store(maxRecordAttempts - 1)
		_, err := newKeyCache(s, 24*time.Hour, clock).get(ctx)
		require.NoError(t, err)
		assert.Equal(t, 24*time.Hour, recorded(t, s))
	})

	t.Run("key is not used if the lifetime cannot be stored", func(t *testing.T) {
		s := setup(t)
		s.failWrites.Store(maxRecordAttempts)
		c := newKeyCache(s, 24*time.Hour, clock)
		keys, err := c.get(ctx)
		require.Error(t, err)
		assert.Nil(t, keys.SigningKey)
		assert.Nil(t, c.keys.Load())
	})
}
