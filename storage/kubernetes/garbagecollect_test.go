package kubernetes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

func TestGarbageCollectConcurrentDelete(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	resources := []string{
		resourceAuthRequest, resourceAuthCode, resourceDeviceRequest,
		resourceDeviceToken, resourceAuthSession,
	}

	for _, resource := range resources {
		for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
			t.Run(fmt.Sprintf("%s/%d", resource, status), func(t *testing.T) {
				var mu sync.Mutex
				var listed, deleted []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					switch r.Method {
					case http.MethodGet:
						listed = append(listed, path.Base(r.URL.Path))
						items := []map[string]interface{}{}
						if path.Base(r.URL.Path) == resource {
							items = []map[string]interface{}{
								gcTestObject("expired", now.Add(-time.Second), now.Add(time.Hour)),
								gcTestObject("live", now.Add(time.Hour), now.Add(time.Hour)),
								gcTestObject("boundary", now, now),
							}
						}
						json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
					case http.MethodDelete:
						deleted = append(deleted, path.Base(r.URL.Path))
						w.WriteHeader(status)
					default:
						w.WriteHeader(http.StatusMethodNotAllowed)
					}
				}))
				t.Cleanup(server.Close)
				var logs bytes.Buffer
				cli := &client{
					client: server.Client(), baseURL: server.URL,
					logger: slog.New(slog.NewTextHandler(&logs, nil)),
				}

				result, err := cli.GarbageCollect(context.Background(), now)
				mu.Lock()
				defer mu.Unlock()
				require.Equal(t, []string{"expired"}, deleted)
				want := gcTestResult(resource)
				if status == http.StatusOK || status == http.StatusNotFound {
					require.NoError(t, err)
					require.Empty(t, logs.String(), "an already-deleted expired object is not an error")
					require.Equal(t, resources, listed, "cleanup must continue to later resource types")
				} else {
					require.Error(t, err)
					require.Contains(t, logs.String(), "failed to delete")
					// A failed delete is not counted as deleted.
					want = storage.GCResult{}
				}
				require.Equal(t, want, result)
			})
		}
	}
}

func TestGarbageCollectAuthSessionIdleExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		items := []map[string]interface{}{}
		if path.Base(r.URL.Path) == resourceAuthSession {
			items = append(items, gcTestObject("idle-expired", now.Add(time.Hour), now.Add(-time.Second)))
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
	}))
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, logger: slog.New(slog.DiscardHandler)}
	result, err := cli.GarbageCollect(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, storage.GCResult{AuthSessions: 1}, result)
}

func TestGarbageCollectListErrors(t *testing.T) {
	for _, resource := range []string{
		resourceAuthRequest, resourceAuthCode, resourceDeviceRequest,
		resourceDeviceToken, resourceAuthSession,
	} {
		t.Run(resource, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if path.Base(r.URL.Path) == resource {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Write([]byte(`{"items":[]}`))
			}))
			t.Cleanup(server.Close)
			cli := &client{client: server.Client(), baseURL: server.URL, logger: slog.New(slog.DiscardHandler)}
			_, err := cli.GarbageCollect(context.Background(), time.Now())
			require.ErrorContains(t, err, "failed to list")
		})
	}
}

func TestDeleteStillReturnsNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL}
	require.ErrorIs(t, cli.DeleteAuthRequest(context.Background(), "missing"), storage.ErrNotFound)
}

func gcTestObject(name string, expiry, idleExpiry time.Time) map[string]interface{} {
	return map[string]interface{}{
		"metadata": map[string]string{"name": name},
		"expiry":   expiry, "absoluteExpiry": expiry, "idleExpiry": idleExpiry,
	}
}

func gcTestResult(resource string) storage.GCResult {
	switch resource {
	case resourceAuthRequest:
		return storage.GCResult{AuthRequests: 1}
	case resourceAuthCode:
		return storage.GCResult{AuthCodes: 1}
	case resourceDeviceRequest:
		return storage.GCResult{DeviceRequests: 1}
	case resourceDeviceToken:
		return storage.GCResult{DeviceTokens: 1}
	case resourceAuthSession:
		return storage.GCResult{AuthSessions: 1}
	default:
		panic("unexpected garbage collection resource")
	}
}

// pagedAPI is a fake of the Kubernetes API that keeps the auth requests by name
// and serves their list in pages, with a continue token that names the last
// object of the page, as the API server does.
type pagedAPI struct {
	mu      sync.Mutex
	objects map[string]map[string]interface{}
	// gone answers 410 Gone to this many lists with a continue token.
	gone int
	// deleteDelay is the time every delete takes, outside the lock.
	deleteDelay time.Duration
	// deleted and notFound count the answers to deletes.
	deleted, notFound int
}

func (a *pagedAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		time.Sleep(a.deleteDelay)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resource, name := path.Base(path.Dir(r.URL.Path)), path.Base(r.URL.Path)
	switch r.Method {
	case http.MethodGet:
		items := []interface{}{}
		metadata := map[string]string{}
		if name == resourceAuthRequest {
			token := r.URL.Query().Get("continue")
			if token != "" && a.gone > 0 {
				a.gone--
				w.WriteHeader(http.StatusGone)
				return
			}
			names := slices.Sorted(maps.Keys(a.objects))
			start, _ := slices.BinarySearch(names, token)
			if token != "" && start < len(names) && names[start] == token {
				start++
			}
			end := len(names)
			if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && start+limit < end {
				end = start + limit
				metadata["continue"] = names[end-1]
			}
			for _, n := range names[start:end] {
				items = append(items, a.objects[n])
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "metadata": metadata})
	case http.MethodDelete:
		if resource != resourceAuthRequest {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if _, ok := a.objects[name]; !ok {
			a.notFound++
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a.deleted++
		delete(a.objects, name)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// newPagedAPI stores n auth requests with random names, every third one live,
// and returns how many are expired.
func newPagedAPI(n int, now time.Time) (*pagedAPI, int) {
	a := &pagedAPI{objects: map[string]map[string]interface{}{}}
	expired := 0
	for i := range n {
		name := storage.NewID()
		expiry := now.Add(time.Duration(i+1) * time.Second)
		if i%3 != 0 {
			expiry = now.Add(-time.Duration(i+1) * time.Second)
			expired++
		}
		a.objects[name] = gcTestObject(name, expiry, expiry)
	}
	return a, expired
}

func (a *pagedAPI) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.objects)
}

// TestGarbageCollectAllPages checks that the garbage collection deletes the
// expired auth requests past the first page of a list.
func TestGarbageCollectAllPages(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 3000
	api, expired := newPagedAPI(total, now)
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, logger: slog.New(slog.DiscardHandler)}

	result, err := cli.GarbageCollect(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, int64(expired), result.AuthRequests)
	require.Equal(t, total-expired, api.count(), "only the live auth requests must be left")
	require.False(t, result.Due.IsZero(), "1000 live auth requests are left")
}

// TestGarbageCollectRestartsExpiredList checks that a continue token the API
// server no longer has starts the list over once.
func TestGarbageCollectRestartsExpiredList(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 1500
	api, expired := newPagedAPI(total, now)
	api.gone = 1
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, logger: slog.New(slog.DiscardHandler)}

	result, err := cli.GarbageCollect(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, int64(expired), result.AuthRequests)
	require.Equal(t, total-expired, api.count())
}

// TestGarbageCollectReplicasDoNotDuplicateDeletes runs the garbage collection
// of two replicas against the same objects, the second starting while the
// first is in the middle of its pass. The second lists the objects the first
// has not deleted yet, in the same order, and would catch up with it, sending
// a second delete for most objects. A replica whose deletes find the objects
// already gone leaves them to the other one.
func TestGarbageCollectReplicasDoNotDuplicateDeletes(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 1200 // 400 live, enough for a Due
	api, expired := newPagedAPI(total, now)
	api.deleteDelay = time.Millisecond
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)

	var wg sync.WaitGroup
	results := make([]storage.GCResult, 2)
	for i := range results {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 50 * time.Millisecond)
			cli := &client{client: server.Client(), baseURL: server.URL, logger: slog.New(slog.DiscardHandler)}
			r, err := cli.GarbageCollect(context.Background(), now)
			require.NoError(t, err)
			results[i] = r
		})
	}
	wg.Wait()

	require.Equal(t, total-expired, api.count(), "every expired auth request is deleted")
	require.Equal(t, expired, api.deleted)
	require.LessOrEqual(t, api.notFound, 10, "deletes of objects the other replica already deleted")
	for i, r := range results {
		require.False(t, r.Due.IsZero(), "replica %d must still report when the next collection is due", i)
	}
}
