package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	gosundheit "github.com/AppsFlyer/go-sundheit"
)

const (
	storageCheckName = "storage"

	// storageCheckTimeout bounds one storage health check run. Without it a hung
	// storage call blocks the check forever and /healthz/ready keeps serving the
	// last cached "passing" result.
	storageCheckTimeout = 5 * time.Second

	// storageUnhealthyLimit is how long the storage check may fail continuously
	// (or stop reporting) before /healthz/live starts failing, so Kubernetes
	// restarts the pod. It is well above the check period, so short blips do not
	// restart anything.
	storageUnhealthyLimit = 60 * time.Second
)

// boundedCheck returns fn wrapped so that it gives up when ctx is done, even if
// fn itself ignores the context (for example a storage call stuck on a lock).
// The abandoned call keeps running in its goroutine until it returns.
func boundedCheck(fn func(context.Context) (interface{}, error)) func(context.Context) (interface{}, error) {
	type out struct {
		details interface{}
		err     error
	}
	return func(ctx context.Context) (interface{}, error) {
		ch := make(chan out, 1)
		go func() {
			d, err := fn(ctx)
			ch <- out{d, err}
		}()
		select {
		case o := <-ch:
			return o.details, o.err
		case <-ctx.Done():
			return nil, fmt.Errorf("check did not finish: %w", ctx.Err())
		}
	}
}

// livenessHandler fails with 503 when the storage check has been failing
// continuously for longer than limit, or has not produced a result for longer
// than limit. It only reads cached check results and never calls storage, so it
// stays cheap and cannot block.
func livenessHandler(results func() (map[string]gosundheit.Result, bool), now func() time.Time, limit time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if reason := storageStuck(results, now(), limit); reason != "" {
			http.Error(w, reason, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}
}

// storageStuck returns a non-empty reason when the storage check shows storage
// has been unusable for longer than limit.
func storageStuck(results func() (map[string]gosundheit.Result, bool), now time.Time, limit time.Duration) string {
	all, _ := results()
	r, ok := all[storageCheckName]
	if !ok {
		return ""
	}
	if !r.IsHealthy() && r.TimeOfFirstFailure != nil && now.Sub(*r.TimeOfFirstFailure) > limit {
		return fmt.Sprintf("storage check failing since %s: %v", r.TimeOfFirstFailure.Format(time.RFC3339), r.Error)
	}
	// A check goroutine that is stuck never updates its result, so also treat a
	// stale result as failure.
	if now.Sub(r.Timestamp) > limit {
		return fmt.Sprintf("storage check has not run since %s", r.Timestamp.Format(time.RFC3339))
	}
	return ""
}
