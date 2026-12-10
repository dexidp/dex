package signer

import (
	"context"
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
// verification key.
type keyCache struct {
	storage storage.Storage
	now     func() time.Time

	keys atomic.Pointer[storage.Keys]
}

func newKeyCache(s storage.Storage, now func() time.Time) *keyCache {
	return &keyCache{storage: s, now: now}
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
// their next rotation. A failed read is not cached and leaves the cache as is.
func (c *keyCache) refresh(ctx context.Context) (storage.Keys, error) {
	keys, err := c.storage.GetKeys(ctx)
	if err != nil {
		return keys, err
	}
	if c.now().Before(keys.NextRotation) {
		c.keys.Store(&keys)
	} else {
		c.keys.Store(nil)
	}
	return keys, nil
}
