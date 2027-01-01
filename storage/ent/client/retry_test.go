package client

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"github.com/dexidp/dex/storage"
)

func TestIsConflict(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"postgres serialization failure", &pq.Error{Code: "40001"}, true},
		{"wrapped postgres serialization failure", fmt.Errorf("update: %w", &pq.Error{Code: "40001"}), true},
		{"postgres deadlock", &pq.Error{Code: "40P01"}, true},
		{"wrapped postgres deadlock", fmt.Errorf("commit: %w", &pq.Error{Code: "40P01"}), true},
		{"mysql deadlock", &mysql.MySQLError{Number: 1213}, true},
		{"wrapped mysql deadlock", fmt.Errorf("update: %w", &mysql.MySQLError{Number: 1213}), true},
		{"mysql lock wait timeout", &mysql.MySQLError{Number: 1205}, false},
		{"wrapped mysql lock wait timeout", fmt.Errorf("update: %w", &mysql.MySQLError{Number: 1205}), false},
		{"postgres unique violation", &pq.Error{Code: "23505"}, false},
		{"not found", storage.ErrNotFound, false},
		{"already exists", storage.ErrAlreadyExists, false},
		{"updater error", errors.New("updater failed"), false},
		{"canceled", context.Canceled, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isConflict(tc.err); got != tc.want {
				t.Errorf("isConflict(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestWithRetry(t *testing.T) {
	serialization := fmt.Errorf("update: %w", &pq.Error{Code: "40001"})
	tests := []struct {
		name string
		err  error
		runs int
	}{
		{"success", nil, 1},
		{"wrapped serialization failure", serialization, maxTxRetries + 1},
		{"postgres deadlock", fmt.Errorf("update: %w", &pq.Error{Code: "40P01"}), maxTxRetries + 1},
		{"mysql deadlock", fmt.Errorf("update: %w", &mysql.MySQLError{Number: 1213}), maxTxRetries + 1},
		{"mysql lock wait timeout", fmt.Errorf("update: %w", &mysql.MySQLError{Number: 1205}), 1},
		{"not found", storage.ErrNotFound, 1},
		{"already exists", storage.ErrAlreadyExists, 1},
		{"other postgres error", fmt.Errorf("update: %w", &pq.Error{Code: "23505"}), 1},
		{"updater error", errors.New("updater failed"), 1},
	}
	d := &Database{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runs := 0
			err := d.withRetry(t.Context(), func() error {
				runs++
				return tc.err
			})
			if !errors.Is(err, tc.err) {
				t.Errorf("expected error %v, got %v", tc.err, err)
			}
			if runs != tc.runs {
				t.Errorf("expected %d runs, got %d", tc.runs, runs)
			}
		})
	}
}

func TestWithRetryStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := &Database{}
	runs := 0
	err := d.withRetry(ctx, func() error {
		runs++
		cancel()
		return &pq.Error{Code: "40001"}
	})
	if !errors.Is(err, context.Canceled) || !isConflict(err) {
		t.Errorf("expected the cancellation and the last failure, got %v", err)
	}
	if runs != 1 {
		t.Errorf("expected 1 run, got %d", runs)
	}
}

func TestWithRetrySucceedsAfterConflict(t *testing.T) {
	d := &Database{}
	runs := 0
	err := d.withRetry(t.Context(), func() error {
		runs++
		if runs == 1 {
			return fmt.Errorf("update: %w", &pq.Error{Code: "40001"})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected success after retry, got %v", err)
	}
	if runs != 2 {
		t.Errorf("expected 2 runs, got %d", runs)
	}
}

func TestWithRetryUpdaterErrorOnSecondAttempt(t *testing.T) {
	d := &Database{}
	updaterErr := errors.New("updater failed")
	runs := 0
	err := d.withRetry(t.Context(), func() error {
		runs++
		if runs == 1 {
			return fmt.Errorf("update: %w", &pq.Error{Code: "40001"})
		}
		return updaterErr
	})
	if !errors.Is(err, updaterErr) {
		t.Errorf("expected updater error, got %v", err)
	}
	if runs != 2 {
		t.Errorf("expected 2 runs, got %d", runs)
	}
}

func TestConvertDBErrorKeepsConflict(t *testing.T) {
	err := convertDBError("update auth request uploading: %w", &pq.Error{Code: "40001"})
	if !isConflict(err) {
		t.Errorf("expected wrapped serialization failure to stay detectable, got %v", err)
	}
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrAlreadyExists) {
		t.Errorf("conflict was converted to a storage sentinel: %v", err)
	}

	err = convertDBError("update auth request commit: %w", &pq.Error{Code: "40P01"})
	if !isConflict(err) {
		t.Errorf("expected wrapped deadlock to stay detectable, got %v", err)
	}

	err = convertDBError("update auth request uploading: %w", &mysql.MySQLError{Number: 1213})
	if !isConflict(err) {
		t.Errorf("expected wrapped mysql deadlock to stay detectable, got %v", err)
	}

	err = convertDBError("update auth request uploading: %w", &mysql.MySQLError{Number: 1205})
	if isConflict(err) {
		t.Errorf("lock wait timeout should not be retried, got %v", err)
	}
}
