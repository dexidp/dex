package client

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

const maxTxRetries = 8

// The last wait is reused for later retries.
var txRetryWaits = []time.Duration{
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
}

// isConflict reports whether err is a concurrent-update abort that can be
// retried: Postgres serialization_failure (40001) or deadlock_detected (40P01),
// or MySQL deadlock (1213). Lock wait timeout (MySQL 1205) is not retried.
func isConflict(err error) bool {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code == "40001" || pqErr.Code == "40P01"
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1213
	}
	return false
}

// withRetry runs fn again if the database aborts it because of a concurrent
// transaction. fn must roll back on failure and be safe to run more than once.
// It stops waiting for the next run when ctx is canceled.
func (d *Database) withRetry(ctx context.Context, fn func() error) error {
	for retry := 0; ; retry++ {
		err := fn()
		if err == nil || !isConflict(err) || retry == maxTxRetries {
			return err
		}

		// The jitter keeps transactions that collided from colliding again.
		wait := txRetryWaits[min(retry, len(txRetryWaits)-1)]
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w, last attempt: %w", ctx.Err(), err)
		case <-time.After(wait + time.Duration(rand.Int63n(int64(wait)+1))):
		}
	}
}
