package kubernetes

import (
	"context"
	"encoding/json"
	"hash"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
)

// fakePasswordAPI keeps password objects the way the Kubernetes API does:
// writes with an old resourceVersion conflict.
type fakePasswordAPI struct {
	mu      sync.Mutex
	version int
	objects map[string]Password

	// intercept runs before each request. A non-zero status fails the request.
	intercept func(method string) int
}

func newFakePasswordClient(t *testing.T) (*client, *fakePasswordAPI) {
	api := &fakePasswordAPI{objects: make(map[string]Password)}
	s := httptest.NewServer(api)
	t.Cleanup(s.Close)
	return &client{
		client:     s.Client(),
		baseURL:    s.URL,
		namespace:  "dex",
		apiVersion: "dex.coreos.com/v1",
		hash:       func() hash.Hash { return fnv.New64() },
		logger:     slog.New(slog.DiscardHandler),
	}, api
}

func (f *fakePasswordAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.intercept != nil {
		if status := f.intercept(r.Method); status != 0 {
			w.WriteHeader(status)
			return
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	name := path.Base(r.URL.Path)
	current, exists := f.objects[name]
	store := func(status int, p Password) {
		f.version++
		p.ResourceVersion = strconv.Itoa(f.version)
		f.objects[p.ObjectMeta.Name] = p
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(p)
	}

	switch {
	case r.Method == http.MethodGet && name == resourcePassword:
		var list PasswordList
		for _, p := range f.objects {
			list.Passwords = append(list.Passwords, p)
		}
		json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodPost:
		var p Password
		json.NewDecoder(r.Body).Decode(&p)
		if _, ok := f.objects[p.ObjectMeta.Name]; ok {
			w.WriteHeader(http.StatusConflict)
			return
		}
		store(http.StatusCreated, p)
	case !exists:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(current)
	case r.Method == http.MethodPut:
		var p Password
		json.NewDecoder(r.Body).Decode(&p)
		if p.ResourceVersion != current.ResourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		store(http.StatusOK, p)
	case r.Method == http.MethodDelete:
		var options struct {
			Preconditions struct{ ResourceVersion string }
		}
		json.NewDecoder(r.Body).Decode(&options)
		if v := options.Preconditions.ResourceVersion; v != "" && v != current.ResourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		delete(f.objects, name)
	}
}

// failNth fails the nth request with the given method.
func (f *fakePasswordAPI) failNth(method string, n int) {
	f.intercept = func(m string) int {
		if m == method {
			if n--; n == 0 {
				return http.StatusInternalServerError
			}
		}
		return 0
	}
}

func testPassword(name, userID string) storage.Password {
	return storage.Password{Email: name + "@example.com", Hash: []byte("hash"), Username: name, UserID: userID}
}

func moveTo(userID string) func(storage.Password) (storage.Password, error) {
	return func(old storage.Password) (storage.Password, error) {
		old.UserID = userID
		return old, nil
	}
}

// requireUserIDs checks which emails (without the domain) have which user ID.
func requireUserIDs(t *testing.T, cli *client, want map[string]string) {
	t.Helper()
	passwords, err := cli.ListPasswords(t.Context())
	require.NoError(t, err)
	got := make(map[string]string)
	for _, p := range passwords {
		got[strings.TrimSuffix(p.Email, "@example.com")] = p.UserID
	}
	require.Equal(t, want, got)
}

func expireUserIDClaims(t *testing.T) {
	timeout := userIDClaimTimeout
	userIDClaimTimeout = -time.Minute
	t.Cleanup(func() { userIDClaimTimeout = timeout })
}

func TestCreatePasswordCleanupFails(t *testing.T) {
	cli, api := newFakePasswordClient(t)
	ctx := t.Context()
	require.NoError(t, cli.CreatePassword(ctx, testPassword("jane", "x")))

	api.failNth(http.MethodDelete, 1)
	require.ErrorIs(t, cli.CreatePassword(ctx, testPassword("john", "x")), storage.ErrUserIDInUse)

	require.Len(t, api.objects, 2, "john's placeholder should be left behind")
	requireUserIDs(t, cli, map[string]string{"jane": "x"})
	_, err := cli.GetPassword(ctx, "john@example.com")
	require.ErrorIs(t, err, storage.ErrNotFound)

	// The same email can be created again right away.
	require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "y")))
	requireUserIDs(t, cli, map[string]string{"jane": "x", "john": "y"})
}

func TestCreatePasswordInterrupted(t *testing.T) {
	cli, api := newFakePasswordClient(t)
	ctx := t.Context()

	api.failNth(http.MethodPut, 1)
	require.Error(t, cli.CreatePassword(ctx, testPassword("jane", "x")))
	requireUserIDs(t, cli, map[string]string{})
	require.ErrorIs(t, cli.CreatePassword(ctx, testPassword("john", "x")), storage.ErrUserIDInUse)

	// Once jane's claim expires, john can have the user ID.
	expireUserIDClaims(t)
	api.failNth(http.MethodPut, 2)
	require.Error(t, cli.CreatePassword(ctx, testPassword("jane", "x")))
	require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "x")))
	requireUserIDs(t, cli, map[string]string{"john": "x"})
	require.Len(t, api.objects, 1)
}

// An expired claim can still belong to a slow create. It must not succeed after
// another password took the user ID.
func TestCreatePasswordSlowerThanClaim(t *testing.T) {
	cli, api := newFakePasswordClient(t)
	ctx := t.Context()
	expireUserIDClaims(t)

	api.intercept = func(method string) int {
		if method == http.MethodPut {
			api.intercept = nil
			require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "x")))
		}
		return 0
	}
	require.Error(t, cli.CreatePassword(ctx, testPassword("jane", "x")))
	requireUserIDs(t, cli, map[string]string{"john": "x"})
}

func TestUpdatePasswordOverlapping(t *testing.T) {
	cli, api := newFakePasswordClient(t)
	ctx := t.Context()
	require.NoError(t, cli.CreatePassword(ctx, testPassword("jane", "x")))

	// While jane moves from x to y, another update moves her to z.
	puts := 0
	api.intercept = func(method string) int {
		if method == http.MethodPut {
			if puts++; puts == 2 {
				require.NoError(t, cli.UpdatePassword(ctx, "jane@example.com", moveTo("z")))
			}
		}
		return 0
	}
	err := cli.UpdatePassword(ctx, "jane@example.com", moveTo("y"))
	require.True(t, isKubernetesAPIConflictError(err), "expected a conflict, got %v", err)
	requireUserIDs(t, cli, map[string]string{"jane": "z"})

	// x and y are both free again.
	require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "x")))
	require.NoError(t, cli.CreatePassword(ctx, testPassword("joe", "y")))
}

func TestUpdatePasswordInterrupted(t *testing.T) {
	tests := []struct {
		name    string
		recover func(ctx context.Context, t *testing.T, cli *client)
		want    map[string]string
	}{
		{
			name: "same update again",
			recover: func(ctx context.Context, t *testing.T, cli *client) {
				require.NoError(t, cli.UpdatePassword(ctx, "jane@example.com", moveTo("y")))
				require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "x")))
			},
			want: map[string]string{"jane": "y", "john": "x"},
		},
		{
			name: "update that keeps the user ID",
			recover: func(ctx context.Context, t *testing.T, cli *client) {
				require.NoError(t, cli.UpdatePassword(ctx, "jane@example.com", moveTo("x")))
				require.NoError(t, cli.CreatePassword(ctx, testPassword("john", "y")))
			},
			want: map[string]string{"jane": "x", "john": "y"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cli, api := newFakePasswordClient(t)
			ctx := t.Context()
			require.NoError(t, cli.CreatePassword(ctx, testPassword("jane", "x")))

			api.failNth(http.MethodPut, 2)
			require.Error(t, cli.UpdatePassword(ctx, "jane@example.com", moveTo("y")))
			requireUserIDs(t, cli, map[string]string{"jane": "x"})
			require.ErrorIs(t, cli.CreatePassword(ctx, testPassword("joe", "y")), storage.ErrUserIDInUse)

			tc.recover(ctx, t, cli)
			requireUserIDs(t, cli, tc.want)
		})
	}
}
