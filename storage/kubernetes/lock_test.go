package kubernetes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage/kubernetes/k8sapi"
)

func TestRefreshTokenLockUnlockAfterBreakingExpiredLock(t *testing.T) {
	var (
		mu       sync.Mutex
		getCount int
		putCount int
		current  = RefreshToken{
			ObjectMeta: k8sapi.ObjectMeta{
				Name:            "rt-1",
				ResourceVersion: "1",
				Annotations: map[string]string{
					lockAnnotation: time.Now().Add(time.Minute).Format(lockTimeFormat),
				},
			},
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			getCount++
			if getCount == 2 {
				// Simulate the previous holder's lock expiring between polls.
				current.Annotations = map[string]string{
					lockAnnotation: time.Now().Add(-time.Minute).Format(lockTimeFormat),
				}
				current.ResourceVersion = "2"
			}
			_ = json.NewEncoder(w).Encode(current)
		case http.MethodPut:
			var updated RefreshToken
			require.NoError(t, json.NewDecoder(r.Body).Decode(&updated))
			putCount++
			current = updated
			current.ResourceVersion = "3"
			_ = json.NewEncoder(w).Encode(current)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	cli := &client{
		client:     server.Client(),
		baseURL:    server.URL,
		apiVersion: "dex.coreos.com/v1",
		namespace:  "default",
		logger:     slog.New(slog.DiscardHandler),
	}
	lock := newRefreshTokenLock(cli)

	// First attempt observes an active lock and enters waitingState.
	wait, err := lock.setLockAnnotation(context.Background(), "rt-1")
	require.NoError(t, err)
	require.True(t, wait)

	// Second attempt breaks the expired lock and acquires ownership.
	wait, err = lock.setLockAnnotation(context.Background(), "rt-1")
	require.NoError(t, err)
	require.False(t, wait)
	require.Equal(t, 1, putCount)

	// Unlock must release the broken-and-reacquired lock annotation.
	lock.Unlock(context.Background(), "rt-1")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, putCount, "Unlock skipped releasing the lock after breaking an expired lock")
	require.Empty(t, current.Annotations[lockAnnotation])
}
