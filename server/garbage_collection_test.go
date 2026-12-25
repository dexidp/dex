package server

import (
	"context"
	"crypto"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func TestNextGarbageCollection(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const frequency, busy = 5 * time.Minute, 30 * time.Second

	tests := []struct {
		name     string
		due      time.Time
		min, max time.Duration
	}{
		{name: "no due time", min: frequency * 4 / 5, max: frequency * 6 / 5},
		{name: "due before the busy frequency", due: now.Add(10 * time.Second), min: busy * 4 / 5, max: busy * 6 / 5},
		{name: "due between", due: now.Add(2 * time.Minute), min: 2 * time.Minute * 4 / 5, max: 2 * time.Minute},
		{name: "due after the frequency", due: now.Add(time.Hour), min: frequency * 4 / 5, max: frequency * 6 / 5},
		{name: "due in the past", due: now.Add(-time.Minute), min: busy * 4 / 5, max: busy * 6 / 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range 100 {
				got := nextGarbageCollection(frequency, busy, storage.GCResult{Due: tt.due}, now)
				assert.GreaterOrEqual(t, got, tt.min)
				assert.LessOrEqual(t, got, tt.max)
			}
		})
	}
}

// simulateAuthRequestStream creates rate auth requests a second that live for
// lifetime and are never completed, collects garbage as schedule says for the
// given duration of simulated time, and returns the most expired auth requests
// that waited for a collection at once.
func simulateAuthRequestStream(t *testing.T, rate int, lifetime, duration time.Duration, schedule func(r storage.GCResult, now time.Time) time.Duration) int64 {
	t.Helper()
	ctx := context.Background()
	s := memory.New(slog.New(slog.DiscardHandler))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var most int64
	next := start.Add(schedule(storage.GCResult{}, start))
	for now := start; now.Before(start.Add(duration)); now = now.Add(time.Second) {
		for range rate {
			require.NoError(t, s.CreateAuthRequest(ctx, storage.AuthRequest{
				ID:      storage.NewID(),
				Expiry:  now.Add(lifetime),
				HMACKey: storage.NewHMACKey(crypto.SHA256),
			}))
		}
		if now.Before(next) {
			continue
		}
		r, err := s.GarbageCollect(ctx, now)
		require.NoError(t, err)
		most = max(most, r.AuthRequests)
		next = now.Add(schedule(r, now))
	}
	return most
}

// TestGarbageCollectionKeepsUpWithAuthRequests checks that the schedule keeps
// the number of expired auth requests waiting for a collection down under a
// steady stream of auth requests that are never completed.
func TestGarbageCollectionKeepsUpWithAuthRequests(t *testing.T) {
	const (
		rate      = 10
		lifetime  = 10 * time.Minute
		duration  = time.Hour
		frequency = 5 * time.Minute
		busy      = 30 * time.Second
	)

	fixed := simulateAuthRequestStream(t, rate, lifetime, duration, func(storage.GCResult, time.Time) time.Duration {
		return frequency
	})
	scheduled := simulateAuthRequestStream(t, rate, lifetime, duration, func(r storage.GCResult, now time.Time) time.Duration {
		return nextGarbageCollection(frequency, busy, r, now)
	})
	t.Logf("most expired auth requests waiting for a collection: every %s %d, scheduled %d", frequency, fixed, scheduled)

	assert.GreaterOrEqual(t, fixed, int64(2900), "every 5 minutes, about rate times 5 minutes wait")
	// A collection runs when GCDueCount auth requests have expired, or at the
	// latest the busy frequency (spread by a fifth) after the previous one.
	assert.LessOrEqual(t, scheduled, int64(storage.GCDueCount+rate*busy/time.Second*6/5), "at most about GCDueCount plus rate times the busy frequency wait")
}
