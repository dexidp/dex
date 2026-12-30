package storage

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// NewCustomHealthCheckFunc returns a new health check function.
//
// The check creates and deletes an auth request. A storage that answers
// 429 Too Many Requests, as the Kubernetes API server does when it throttles
// the requests of Dex, passes the check with the error in its details: the
// storage is reachable, and failing the check would take every replica out of
// service at once, because they all share the same limit.
func NewCustomHealthCheckFunc(s Storage, now func() time.Time) func(context.Context) (details interface{}, err error) {
	return func(ctx context.Context) (details interface{}, err error) {
		err = checkStorage(ctx, s, now)
		if isThrottled(err) {
			return fmt.Sprintf("storage is throttling requests: %v", err), nil
		}
		return nil, err
	}
}

func checkStorage(ctx context.Context, s Storage, now func() time.Time) error {
	a := AuthRequest{
		ID:       NewID(),
		ClientID: NewID(),

		// Set a short expiry so if the delete fails this will be cleaned up quickly by garbage collection.
		Expiry:  now().Add(time.Minute),
		HMACKey: NewHMACKey(crypto.SHA256),
	}

	if err := s.CreateAuthRequest(ctx, a); err != nil {
		return fmt.Errorf("create auth request: %w", err)
	}

	if err := s.DeleteAuthRequest(ctx, a.ID); err != nil {
		return fmt.Errorf("delete auth request: %w", err)
	}

	return nil
}

// isThrottled reports whether err carries the status 429 Too Many Requests.
// The Kubernetes storage reports the status of an unexpected response through
// a StatusCode method of the error.
func isThrottled(err error) bool {
	var withStatus interface{ StatusCode() int }
	return errors.As(err, &withStatus) && withStatus.StatusCode() == http.StatusTooManyRequests
}
