package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gosundheit "github.com/AppsFlyer/go-sundheit"
	"github.com/stretchr/testify/require"
)

func TestLivenessHandler(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	limit := time.Minute
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	failing := errors.New("boom")

	tests := []struct {
		name    string
		results map[string]gosundheit.Result
		want    int
	}{
		{"no storage check yet", map[string]gosundheit.Result{}, http.StatusOK},
		{"healthy", map[string]gosundheit.Result{
			storageCheckName: {Timestamp: *ago(5 * time.Second)},
		}, http.StatusOK},
		{"short blip does not restart", map[string]gosundheit.Result{
			storageCheckName: {Timestamp: *ago(5 * time.Second), Error: failing, ContiguousFailures: 2, TimeOfFirstFailure: ago(20 * time.Second)},
		}, http.StatusOK},
		{"failing longer than limit", map[string]gosundheit.Result{
			storageCheckName: {Timestamp: *ago(5 * time.Second), Error: failing, ContiguousFailures: 6, TimeOfFirstFailure: ago(90 * time.Second)},
		}, http.StatusServiceUnavailable},
		{"check stopped reporting", map[string]gosundheit.Result{
			storageCheckName: {Timestamp: *ago(2 * time.Minute)},
		}, http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := livenessHandler(func() (map[string]gosundheit.Result, bool) { return tc.results, true },
				func() time.Time { return now }, limit)
			rr := httptest.NewRecorder()
			h(rr, httptest.NewRequest(http.MethodGet, "/healthz/live", nil))
			require.Equal(t, tc.want, rr.Code)
		})
	}
}

// A storage call that ignores its context must not block the check forever.
func TestBoundedCheckGivesUpOnStuckCall(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	check := boundedCheck(func(context.Context) (interface{}, error) {
		<-release
		return nil, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { _, err := check(ctx); done <- err }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("bounded check did not return")
	}
}

func TestBoundedCheckPassesThroughResult(t *testing.T) {
	want := errors.New("storage down")
	_, err := boundedCheck(func(context.Context) (interface{}, error) { return nil, want })(context.Background())
	require.ErrorIs(t, err, want)

	_, err = boundedCheck(func(context.Context) (interface{}, error) { return nil, nil })(context.Background())
	require.NoError(t, err)
}
