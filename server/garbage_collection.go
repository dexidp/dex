package server

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/dexidp/dex/storage"
)

// startGarbageCollection runs the garbage collection until ctx is done.
//
// A collection runs every frequency, unless the previous one reported when
// enough auth requests expire (storage.GCResult.Due): then the next one starts
// by then, but no sooner than busyFrequency. Expired auth requests wait for the
// next collection, so under a steady stream of auth requests that are never
// completed they pile up to about the rate of new ones times the time between
// two collections; collecting more often while they expire keeps that number
// down, and an idle server keeps collecting every frequency.
func (s *Server) startGarbageCollection(ctx context.Context, frequency, busyFrequency time.Duration, now func() time.Time) {
	go func() {
		timer := time.NewTimer(gcJitter(frequency))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			r := s.collectGarbage(ctx, now())
			timer.Reset(nextGarbageCollection(frequency, busyFrequency, r, now()))
		}
	}()
}

// collectGarbage runs one garbage collection and logs it.
func (s *Server) collectGarbage(ctx context.Context, now time.Time) storage.GCResult {
	r, err := s.storage.GarbageCollect(ctx, now)
	if err != nil {
		s.logger.ErrorContext(ctx, "garbage collection failed", "err", err)
	} else if !r.IsEmpty() {
		s.logger.InfoContext(ctx, "garbage collection run, delete auth",
			"requests", r.AuthRequests, "auth_codes", r.AuthCodes,
			"device_requests", r.DeviceRequests, "device_tokens", r.DeviceTokens,
			"auth_sessions", r.AuthSessions)
	}
	return r
}

// nextGarbageCollection returns the time from now, the end of a collection that
// returned r, to the start of the next one. The spread never moves the next
// collection past r.Due.
func nextGarbageCollection(frequency, busyFrequency time.Duration, r storage.GCResult, now time.Time) time.Duration {
	next := gcJitter(frequency)
	if !r.Due.IsZero() {
		untilDue := time.Duration(float64(r.Due.Sub(now)) * (0.8 + 0.2*rand.Float64())) //nolint:gosec // spreads a schedule, not a secret
		next = min(next, max(gcJitter(busyFrequency), untilDue))
	}
	return next
}

// gcJitter spreads d by up to a fifth either way, so that replicas started
// together do not keep collecting the same objects at the same time.
func gcJitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // spreads a schedule, not a secret
}
