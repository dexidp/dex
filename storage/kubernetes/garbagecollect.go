package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/dexidp/dex/storage"
)

// gcObject is what the garbage collection reads of an object: its name and its
// expiries.
type gcObject struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Expiry         time.Time `json:"expiry"`
	AbsoluteExpiry time.Time `json:"absoluteExpiry"`
	IdleExpiry     time.Time `json:"idleExpiry"`
}

type gcObjectList struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []gcObject `json:"items"`
}

// gcKind is a kind of object the garbage collection deletes.
type gcKind struct {
	resource string
	name     string // in messages
	// expired reports whether the object has expired at now.
	expired func(o gcObject, now time.Time) bool
	// count returns the counter of the result the kind adds to.
	count func(r *storage.GCResult) *int64
}

var gcKinds = []gcKind{
	{resourceAuthRequest, "auth request", expiredAt, func(r *storage.GCResult) *int64 { return &r.AuthRequests }},
	{resourceAuthCode, "auth code", expiredAt, func(r *storage.GCResult) *int64 { return &r.AuthCodes }},
	{resourceDeviceRequest, "device request", expiredAt, func(r *storage.GCResult) *int64 { return &r.DeviceRequests }},
	{resourceDeviceToken, "device token", expiredAt, func(r *storage.GCResult) *int64 { return &r.DeviceTokens }},
	{resourceAuthSession, "auth session", sessionExpiredAt, func(r *storage.GCResult) *int64 { return &r.AuthSessions }},
}

func expiredAt(o gcObject, now time.Time) bool { return now.After(o.Expiry) }

func sessionExpiredAt(o gcObject, now time.Time) bool {
	return now.After(o.AbsoluteExpiry) || now.After(o.IdleExpiry)
}

// GarbageCollect deletes the expired objects of every kind.
//
// The objects of a kind are read in pages of gcResultLimit, following the
// continue token of the API server, and the expired objects of a page are
// deleted before the next page is read. Object names are random, so reading
// only the first page would leave the expired objects past it to wait behind
// the live ones in front of them.
//
// An object that is already gone, for example deleted by another replica, is
// counted as deleted. Expired objects are not used any more, so deletes that
// find them gone mean that another replica is collecting the same kind: after
// gcYieldNotFound of them, the pass reads the rest of the kind without
// deleting, and leaves the expired objects to that replica. Otherwise a replica
// that starts while another is in the middle of its pass lists the objects
// that one has not deleted yet, in the same order, catches up with it and
// sends a second delete for each object. A failure to list or delete the objects of one kind does
// not stop the other kinds; every such error is returned.
func (cli *client) GarbageCollect(ctx context.Context, now time.Time) (storage.GCResult, error) {
	var (
		result storage.GCResult
		errs   []error
	)
	for _, kind := range gcKinds {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		deleted, live, err := cli.collectKind(ctx, kind, now)
		*kind.count(&result) = deleted
		if kind.resource == resourceAuthRequest {
			result.Due = storage.GCDue(live)
		}
		if err != nil {
			cli.logger.Error("garbage collection failed", "kind", kind.name, "err", err)
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}

// gcYieldNotFound is how many deletes of expired objects that another replica
// already deleted make a pass stop deleting objects of that kind.
const gcYieldNotFound = 3

// collectKind deletes the expired objects of one kind, page by page, and returns
// how many it deleted and the expiries of the objects that are still live. A
// continue token that the API server no longer has (410 Gone, the revision of
// the list was compacted during a long pass) starts the list over once.
func (cli *client) collectKind(ctx context.Context, kind gcKind, now time.Time) (deleted int64, live []time.Time, err error) {
	params := url.Values{"limit": {strconv.Itoa(gcResultLimit)}}
	restarted := false
	var (
		failed   int
		firstErr error
		notFound int
	)
	deleteErr := func() error {
		if failed == 0 {
			return nil
		}
		return fmt.Errorf("failed to delete %d %ss: %w", failed, kind.name, firstErr)
	}

	for {
		u, err := cli.urlForWithParams(cli.apiVersion, cli.namespace, kind.resource, "", params)
		if err != nil {
			return deleted, live, err
		}
		var page gcObjectList
		if err := cli.getURL(ctx, u, &page); err != nil {
			var status httpError
			if !restarted && params.Has("continue") && errors.As(err, &status) && status.StatusCode() == http.StatusGone {
				restarted = true
				params.Del("continue")
				// The new list reads the live objects again.
				live = live[:0]
				continue
			}
			return deleted, live, errors.Join(fmt.Errorf("failed to list %ss: %w", kind.name, err), deleteErr())
		}

		for _, o := range page.Items {
			if !kind.expired(o, now) {
				live = append(live, o.Expiry)
				continue
			}
			if notFound >= gcYieldNotFound {
				continue
			}
			err := cli.delete(ctx, kind.resource, o.Metadata.Name)
			switch {
			case err == nil:
				deleted++
			case errors.Is(err, storage.ErrNotFound):
				deleted++
				notFound++
			default:
				failed++
				if firstErr == nil {
					firstErr = err
				}
			}
		}

		if err := ctx.Err(); err != nil {
			return deleted, live, errors.Join(err, deleteErr())
		}
		if page.Metadata.Continue == "" {
			return deleted, live, deleteErr()
		}
		params.Set("continue", page.Metadata.Continue)
	}
}
