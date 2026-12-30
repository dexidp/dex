package signer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dexidp/dex/storage"
)

// keyCache keeps the signing keys of the local signer in memory until their
// next rotation.
//
// Every token the server issues asks the signer for the keys twice, once for
// the signing algorithm and once for the signature. Without a cache each of
// these asks is a read of the storage.
//
// The keys only change when they are rotated, and they are not rotated before
// NextRotation, which is when the cache expires. Keys past NextRotation are
// read from the storage every time until a rotation replaces them. The signer
// also refreshes the cache after every rotation check, so keys rotated out of
// schedule by another instance (for example, after a change of the signing
// algorithm) are used for signing within one rotation check. Until then this
// instance keeps signing with the previous key, which the rotation keeps as a
// verification key unless it was requested to revoke the old keys.
//
// Before keys are used for signing, their recorded ID token lifetime is raised
// to idTokenValidFor, see recordLifetime.
type keyCache struct {
	storage         storage.Storage
	idTokenValidFor time.Duration
	now             func() time.Time

	keys atomic.Pointer[storage.Keys]

	// recordMu lets one request at a time write the lifetime.
	recordMu sync.Mutex
}

func newKeyCache(s storage.Storage, idTokenValidFor time.Duration, now func() time.Time) *keyCache {
	return &keyCache{storage: s, idTokenValidFor: idTokenValidFor, now: now}
}

// get returns the cached keys, or reads them from the storage when the cache
// is empty or expired.
func (c *keyCache) get(ctx context.Context) (storage.Keys, error) {
	if keys := c.keys.Load(); keys != nil && c.now().Before(keys.NextRotation) {
		return *keys, nil
	}
	return c.refresh(ctx)
}

// refresh reads the keys from the storage and caches them if they are before
// their next rotation. A failure is not cached and leaves the cache as is.
func (c *keyCache) refresh(ctx context.Context) (storage.Keys, error) {
	keys, err := c.storage.GetKeys(ctx)
	if err != nil {
		return keys, err
	}
	if !c.lifetimeRecorded(keys) {
		if keys, err = c.recordLifetime(ctx); err != nil {
			return storage.Keys{}, err
		}
	}
	if c.now().Before(keys.NextRotation) {
		c.keys.Store(&keys)
	} else {
		c.keys.Store(nil)
	}
	return keys, nil
}

func (c *keyCache) lifetimeRecorded(keys storage.Keys) bool {
	return keys.SigningKey == nil || keys.IDTokensValidFor >= c.idTokenValidFor
}

// maxRecordAttempts limits the writes of recordLifetime that conflict with other
// instances.
const maxRecordAttempts = 5

var errLifetimeRecorded = errors.New("ID token lifetime already recorded")

// recordLifetime stores this instance's ID token lifetime with the signing key
// and returns the stored keys. The key may come from an instance with a shorter
// lifetime, and without the record the rotation would drop it while tokens signed
// here are still valid.
//
// It writes only if the recorded lifetime is shorter, so at most once per key and
// lifetime.
func (c *keyCache) recordLifetime(ctx context.Context) (storage.Keys, error) {
	c.recordMu.Lock()
	defer c.recordMu.Unlock()

	var err error
	for range maxRecordAttempts {
		var keys storage.Keys
		err = c.storage.UpdateKeys(ctx, func(old storage.Keys) (storage.Keys, error) {
			keys = old
			if c.lifetimeRecorded(old) {
				return old, errLifetimeRecorded
			}
			keys.IDTokensValidFor = c.idTokenValidFor
			return keys, nil
		})
		if err == nil || errors.Is(err, errLifetimeRecorded) {
			return keys, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return storage.Keys{}, fmt.Errorf("record the ID token lifetime: %w", err)
}
