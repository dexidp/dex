package kubernetes

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/conformance"
	"github.com/dexidp/dex/storage/kubernetes/k8sapi"
)

const kubeconfigPathVariableName = "DEX_KUBERNETES_CONFIG_PATH"

func TestStorage(t *testing.T) {
	if os.Getenv(kubeconfigPathVariableName) == "" {
		t.Skipf("variable %q not set, skipping kubernetes storage tests\n", kubeconfigPathVariableName)
	}

	suite.Run(t, new(StorageTestSuite))
}

type StorageTestSuite struct {
	suite.Suite
	client *client
}

func expandDir(dir string) (string, error) {
	dir = strings.Trim(dir, `"`)
	if strings.HasPrefix(dir, "~/") {
		homedir, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}

		dir = filepath.Join(homedir, strings.TrimPrefix(dir, "~/"))
	}
	return dir, nil
}

func (s *StorageTestSuite) SetupTest() {
	kubeconfigPath, err := expandDir(os.Getenv(kubeconfigPathVariableName))
	s.Require().NoError(err)

	config := Config{
		KubeConfigFile: kubeconfigPath,
	}

	logger := slog.New(slog.NewTextHandler(s.T().Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))

	kubeClient, err := config.open(logger, true)
	s.Require().NoError(err)

	s.client = kubeClient
}

func (s *StorageTestSuite) TestStorage() {
	newStorage := func(t *testing.T) storage.Storage {
		for _, resource := range []string{
			resourceAuthCode,
			resourceAuthRequest,
			resourceDeviceRequest,
			resourceDeviceToken,
			resourceClient,
			resourceRefreshToken,
			resourceKeys,
			resourcePassword,
		} {
			if err := s.client.deleteAll(t.Context(), resource); err != nil {
				s.T().Fatalf("delete all %q failed: %v", resource, err)
			}
		}
		return s.client
	}

	conformance.RunTests(s.T(), newStorage)
	conformance.RunConcurrencyTests(s.T(), newStorage)
	conformance.RunTransactionTests(s.T(), newStorage)
}

// No object can be named after an invalid name, so looking one up or deleting
// it finds nothing, without asking the API server.
func TestInvalidNameNotFound(t *testing.T) {
	c := &client{baseURL: "https://k8s.example.com", apiVersion: "foo/v1", namespace: "default"}

	var v struct{}
	for _, name := range []string{"Not A Name", "a/b", strings.Repeat("a", kubeResourceMaxLen+1)} {
		require.ErrorIs(t, c.get(t.Context(), resourceRefreshToken, name, &v), storage.ErrNotFound, name)
		require.ErrorIs(t, c.delete(t.Context(), resourceRefreshToken, name), storage.ErrNotFound, name)
	}

	// An empty ID, e.g. from a token that decodes without one, would list the collection.
	_, err := c.GetRefresh(t.Context(), "")
	require.ErrorIs(t, err, storage.ErrNotFound)
}

// The storage health check passes while the API server throttles the requests
// of Dex, and fails on any other error status.
func TestHealthCheckThrottled(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "throttled", status: http.StatusTooManyRequests},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true},
		{name: "forbidden", status: http.StatusForbidden, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			t.Cleanup(server.Close)
			cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default"}

			details, err := storage.NewCustomHealthCheckFunc(cli, time.Now)(t.Context())
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, details)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, details)
		})
	}
}

func TestURLFor(t *testing.T) {
	tests := []struct {
		apiVersion, namespace, resource, name string

		baseURL string
		want    string
	}{
		{
			"v1", "default", "pods", "a",
			"https://k8s.example.com",
			"https://k8s.example.com/api/v1/namespaces/default/pods/a",
		},
		{
			"foo/v1", "default", "bar", "a",
			"https://k8s.example.com",
			"https://k8s.example.com/apis/foo/v1/namespaces/default/bar/a",
		},
		{
			"foo/v1", "default", "bar", "a",
			"https://k8s.example.com/",
			"https://k8s.example.com/apis/foo/v1/namespaces/default/bar/a",
		},
		{
			"foo/v1", "default", "bar", "a",
			"https://k8s.example.com/",
			"https://k8s.example.com/apis/foo/v1/namespaces/default/bar/a",
		},
		{
			// no namespace
			"foo/v1", "", "bar", "a",
			"https://k8s.example.com",
			"https://k8s.example.com/apis/foo/v1/bar/a",
		},
	}

	for _, test := range tests {
		c := &client{baseURL: test.baseURL}
		got, err := c.urlFor(test.apiVersion, test.namespace, test.resource, test.name)
		if err != nil {
			t.Errorf("got error: %v", err)
		}

		if got != test.want {
			t.Errorf("(&client{baseURL:%q}).urlFor(%q, %q, %q, %q): expected %q got %q",
				test.baseURL,
				test.apiVersion, test.namespace, test.resource, test.name,
				test.want, got,
			)
		}
	}
}

func TestUpdateKeys(t *testing.T) {
	fakeUpdater := func(old storage.Keys) (storage.Keys, error) { return storage.Keys{}, nil }

	tests := []struct {
		name               string
		updater            func(old storage.Keys) (storage.Keys, error)
		getResponseCode    int
		actionResponseCode int
		wantErr            bool
		exactErr           error
	}{
		{
			"Create OK test",
			fakeUpdater,
			404,
			201,
			false,
			nil,
		},
		{
			"Update should be OK",
			fakeUpdater,
			200,
			200,
			false,
			nil,
		},
		{
			"Create conflict should be OK",
			fakeUpdater,
			404,
			409,
			true,
			errors.New("keys already created by another server instance"),
		},
		{
			"Update conflict should be OK",
			fakeUpdater,
			200,
			409,
			true,
			errors.New("keys already rotated by another server instance"),
		},
		{
			"Client error is error",
			fakeUpdater,
			404,
			500,
			true,
			nil,
		},
		{
			"Client error during update is error",
			fakeUpdater,
			200,
			500,
			true,
			nil,
		},
		{
			"Get error is error",
			fakeUpdater,
			500,
			200,
			true,
			nil,
		},
		{
			"Updater error is error",
			func(old storage.Keys) (storage.Keys, error) { return storage.Keys{}, fmt.Errorf("test") },
			200,
			201,
			true,
			nil,
		},
	}

	for _, test := range tests {
		client := newStatusCodesResponseTestClient(test.getResponseCode, test.actionResponseCode)

		err := client.UpdateKeys(context.TODO(), test.updater)
		if err != nil {
			if !test.wantErr {
				t.Fatalf("Test %q: %v", test.name, err)
			}

			if test.exactErr != nil && test.exactErr.Error() != err.Error() {
				t.Fatalf("Test %q: %v, wanted: %v", test.name, err, test.exactErr)
			}
		}
	}
}

func TestRegisterCustomResourcesSkip(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to server: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer s.Close()

	cli := &client{
		client:      &http.Client{},
		baseURL:     s.URL,
		logger:      slog.New(slog.DiscardHandler),
		crdHandling: crdHandlingSkip,
	}

	require.True(t, cli.registerCustomResources(t.Context()))
}

func newStatusCodesResponseTestClient(getResponseCode, actionResponseCode int) *client {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(getResponseCode)
		} else {
			w.WriteHeader(actionResponseCode)
		}
		w.Write([]byte(`{}`)) // Empty json is enough, we will test only response codes here
	}))

	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	return &client{
		client:  &http.Client{Transport: tr},
		baseURL: s.URL,
		logger:  slog.New(slog.DiscardHandler),
	}
}

func TestRetryOnConflict(t *testing.T) {
	tests := []struct {
		name     string
		action   func() error
		exactErr string
	}{
		{
			"Timeout reached",
			func() error { err := httpErr{status: 409}; return error(&err) },
			"maximum timeout reached while retrying a conflicted request:   Conflict: response from server \"\"",
		},
		{
			"HTTP Error",
			func() error { err := httpErr{status: 500}; return error(&err) },
			"  Internal Server Error: response from server \"\"",
		},
		{
			"Error",
			func() error { return errors.New("test") },
			"test",
		},
		{
			"OK",
			func() error { return nil },
			"",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := retryOnConflict(context.TODO(), testCase.action)
			if testCase.exactErr != "" {
				require.EqualError(t, err, testCase.exactErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// versionedObject simulates an object of the Kubernetes API that writers update
// with optimistic concurrency: a write based on a stale version conflicts.
type versionedObject struct {
	mu      sync.Mutex
	version int
	latency time.Duration
}

func (o *versionedObject) read() int {
	time.Sleep(o.latency)
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.version
}

func (o *versionedObject) write(version int) error {
	time.Sleep(o.latency)
	o.mu.Lock()
	defer o.mu.Unlock()
	if version != o.version {
		return &httpErr{status: http.StatusConflict}
	}
	o.version++
	return nil
}

// TestRetryOnConflictConcurrentWriters updates one object from several writers
// at once, as parallel logins of one user update the same OfflineSessions. Each
// request takes a few milliseconds, so the pauses between the retries must be of
// the same order for every writer to get its turn.
func TestRetryOnConflictConcurrentWriters(t *testing.T) {
	const writers = 8
	obj := &versionedObject{latency: 2 * time.Millisecond}

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for range writers {
		wg.Go(func() {
			errs <- retryOnConflict(t.Context(), func() error {
				return obj.write(obj.read())
			})
		})
	}
	wg.Wait()
	close(errs)

	var failed int
	for err := range errs {
		if err != nil {
			failed++
		}
	}
	require.Zero(t, failed, "writers that gave up")
	require.Equal(t, writers, obj.version)
}

func TestRetryOnConflictStops(t *testing.T) {
	var calls int
	err := retryOnConflict(t.Context(), func() error {
		calls++
		return &httpErr{status: http.StatusConflict}
	})
	require.ErrorContains(t, err, "maximum timeout reached while retrying a conflicted request")
	require.Equal(t, len(conflictRetrySteps)+1, calls, "one try and one after each pause")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	calls = 0
	err = retryOnConflict(ctx, func() error {
		calls++
		return &httpErr{status: http.StatusConflict}
	})
	require.Error(t, err)
	require.Equal(t, 1, calls, "a canceled context stops the retries")
}

func TestRefreshTokenLock(t *testing.T) {
	ctx := context.Background()
	if os.Getenv(kubeconfigPathVariableName) == "" {
		t.Skipf("variable %q not set, skipping kubernetes storage tests\n", kubeconfigPathVariableName)
	}

	kubeconfigPath, err := expandDir(os.Getenv(kubeconfigPathVariableName))
	require.NoError(t, err)

	config := Config{
		KubeConfigFile: kubeconfigPath,
	}

	logger := slog.New(slog.DiscardHandler)

	kubeClient, err := config.open(logger, true)
	require.NoError(t, err)

	lockCheckPeriod = time.Nanosecond

	// Creating a storage with an existing refresh token and offline session for the user.
	id := storage.NewID()
	r := storage.RefreshToken{
		ID:          id,
		Token:       "bar",
		Nonce:       "foo",
		ClientID:    "client_id",
		ConnectorID: "client_secret",
		Scopes:      []string{"openid", "email", "profile"},
		CreatedAt:   time.Now().UTC().Round(time.Millisecond),
		LastUsed:    time.Now().UTC().Round(time.Millisecond),
		Claims: storage.Claims{
			UserID:        "1",
			Username:      "jane",
			Email:         "jane.doe@example.com",
			EmailVerified: true,
			Groups:        []string{"a", "b"},
		},
		ConnectorData: []byte(`{"some":"data"}`),
	}

	err = kubeClient.CreateRefresh(ctx, r)
	require.NoError(t, err)

	t.Run("Timeout lock error", func(t *testing.T) {
		err = kubeClient.UpdateRefreshToken(ctx, r.ID, func(r storage.RefreshToken) (storage.RefreshToken, error) {
			r.Token = "update-result-1"
			err := kubeClient.UpdateRefreshToken(ctx, r.ID, func(r storage.RefreshToken) (storage.RefreshToken, error) {
				r.Token = "timeout-err"
				return r, nil
			})
			require.Equal(t, fmt.Errorf("timeout waiting for refresh token %s lock", r.ID), err)
			return r, nil
		})
		require.NoError(t, err)

		token, err := kubeClient.GetRefresh(context.TODO(), r.ID)
		require.NoError(t, err)
		require.Equal(t, "update-result-1", token.Token)
	})

	t.Run("Break the lock", func(t *testing.T) {
		var lockBroken bool
		lockTimeout = -time.Hour

		err = kubeClient.UpdateRefreshToken(ctx, r.ID, func(r storage.RefreshToken) (storage.RefreshToken, error) {
			r.Token = "update-result-2"
			if lockBroken {
				return r, nil
			}

			err := kubeClient.UpdateRefreshToken(ctx, r.ID, func(r storage.RefreshToken) (storage.RefreshToken, error) {
				r.Token = "should-break-the-lock-and-finish-updating"
				return r, nil
			})
			require.NoError(t, err)

			lockBroken = true
			return r, nil
		})
		require.NoError(t, err)

		token, err := kubeClient.GetRefresh(context.TODO(), r.ID)
		require.NoError(t, err)
		// Because concurrent update breaks the lock, the final result will be the value of the first update
		require.Equal(t, "update-result-2", token.Token)
	})
}

// conflictUpdateAPI is a fake Kubernetes API that serves one object and answers
// PUT with the given status codes in order. Extra PUTs succeed.
type conflictUpdateAPI struct {
	mu          sync.Mutex
	object      []byte
	putStatuses []int
	gets        int
	puts        int
	onConflict  func()
}

func (a *conflictUpdateAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		a.gets++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(a.object)
	case http.MethodPut:
		status := http.StatusOK
		if a.puts < len(a.putStatuses) {
			status = a.putStatuses[a.puts]
		}
		a.puts++
		if status == http.StatusConflict && a.onConflict != nil {
			a.onConflict()
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (a *conflictUpdateAPI) counts() (gets, puts int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gets, a.puts
}

func newConflictUpdateClient(t *testing.T, api *conflictUpdateAPI) *client {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return &client{
		client:     server.Client(),
		baseURL:    server.URL,
		namespace:  "default",
		apiVersion: "dex.coreos.com/v1",
		hash:       func() hash.Hash { return fnv.New64() },
		logger:     slog.New(slog.DiscardHandler),
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestUpdateAuthRequestRetriesConflict(t *testing.T) {
	api := &conflictUpdateAPI{
		object: mustJSON(t, AuthRequest{
			ObjectMeta:  k8sObjectMeta("req1"),
			ClientID:    "client",
			RedirectURI: "https://example.com/callback",
		}),
		putStatuses: []int{http.StatusConflict, http.StatusOK},
	}
	cli := newConflictUpdateClient(t, api)

	var updaterCalls int
	err := cli.UpdateAuthRequest(t.Context(), "req1", func(a storage.AuthRequest) (storage.AuthRequest, error) {
		updaterCalls++
		a.State = "updated"
		return a, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, updaterCalls)
	gets, puts := api.counts()
	require.Equal(t, 2, gets)
	require.Equal(t, 2, puts)
}

func TestUpdateClientRetriesConflict(t *testing.T) {
	const id = "client-id"
	name := idToName(id, func() hash.Hash { return fnv.New64() })
	api := &conflictUpdateAPI{
		object: mustJSON(t, Client{
			ObjectMeta: k8sObjectMeta(name),
			ID:         id,
			Secret:     "secret",
		}),
		putStatuses: []int{http.StatusConflict, http.StatusOK},
	}
	cli := newConflictUpdateClient(t, api)

	var updaterCalls int
	err := cli.UpdateClient(t.Context(), id, func(c storage.Client) (storage.Client, error) {
		updaterCalls++
		c.Secret = "rotated"
		return c, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, updaterCalls)
	gets, puts := api.counts()
	require.Equal(t, 2, gets)
	require.Equal(t, 2, puts)
}

func TestUpdatePasswordRetriesConflict(t *testing.T) {
	const email = "jane@example.com"
	name := idToName(email, func() hash.Hash { return fnv.New64() })
	api := &conflictUpdateAPI{
		object: mustJSON(t, Password{
			ObjectMeta: k8sObjectMeta(name),
			Email:      email,
			Username:   "jane",
		}),
		putStatuses: []int{http.StatusConflict, http.StatusOK},
	}
	cli := newConflictUpdateClient(t, api)

	var updaterCalls int
	err := cli.UpdatePassword(t.Context(), email, func(p storage.Password) (storage.Password, error) {
		updaterCalls++
		p.Username = "jane-updated"
		return p, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, updaterCalls)
	gets, puts := api.counts()
	require.Equal(t, 2, gets)
	require.Equal(t, 2, puts)
}

func TestUpdateAuthRequestClientPasswordNonConflictErrors(t *testing.T) {
	hashFn := func() hash.Hash { return fnv.New64() }

	t.Run("auth request", func(t *testing.T) {
		api := &conflictUpdateAPI{
			object: mustJSON(t, AuthRequest{
				ObjectMeta:  k8sObjectMeta("req1"),
				ClientID:    "client",
				RedirectURI: "https://example.com/callback",
			}),
			putStatuses: []int{http.StatusInternalServerError},
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdateAuthRequest(t.Context(), "req1", func(a storage.AuthRequest) (storage.AuthRequest, error) {
			return a, nil
		})
		require.Error(t, err)
		require.True(t, isHTTPStatus(err, http.StatusInternalServerError))
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})

	t.Run("client", func(t *testing.T) {
		const id = "client-id"
		api := &conflictUpdateAPI{
			object: mustJSON(t, Client{
				ObjectMeta: k8sObjectMeta(idToName(id, hashFn)),
				ID:         id,
			}),
			putStatuses: []int{http.StatusInternalServerError},
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdateClient(t.Context(), id, func(c storage.Client) (storage.Client, error) {
			return c, nil
		})
		require.Error(t, err)
		require.True(t, isHTTPStatus(err, http.StatusInternalServerError))
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})

	t.Run("password", func(t *testing.T) {
		const email = "jane@example.com"
		api := &conflictUpdateAPI{
			object: mustJSON(t, Password{
				ObjectMeta: k8sObjectMeta(idToName(email, hashFn)),
				Email:      email,
			}),
			putStatuses: []int{http.StatusInternalServerError},
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdatePassword(t.Context(), email, func(p storage.Password) (storage.Password, error) {
			return p, nil
		})
		require.Error(t, err)
		require.True(t, isHTTPStatus(err, http.StatusInternalServerError))
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})
}

func TestUpdateAuthRequestClientPasswordHonorsCancel(t *testing.T) {
	hashFn := func() hash.Hash { return fnv.New64() }

	t.Run("auth request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		api := &conflictUpdateAPI{
			object: mustJSON(t, AuthRequest{
				ObjectMeta:  k8sObjectMeta("req1"),
				ClientID:    "client",
				RedirectURI: "https://example.com/callback",
			}),
			putStatuses: []int{http.StatusConflict},
			onConflict:  cancel,
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdateAuthRequest(ctx, "req1", func(a storage.AuthRequest) (storage.AuthRequest, error) {
			return a, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})

	t.Run("client", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		const id = "client-id"
		api := &conflictUpdateAPI{
			object: mustJSON(t, Client{
				ObjectMeta: k8sObjectMeta(idToName(id, hashFn)),
				ID:         id,
			}),
			putStatuses: []int{http.StatusConflict},
			onConflict:  cancel,
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdateClient(ctx, id, func(c storage.Client) (storage.Client, error) {
			return c, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})

	t.Run("password", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		const email = "jane@example.com"
		api := &conflictUpdateAPI{
			object: mustJSON(t, Password{
				ObjectMeta: k8sObjectMeta(idToName(email, hashFn)),
				Email:      email,
			}),
			putStatuses: []int{http.StatusConflict},
			onConflict:  cancel,
		}
		cli := newConflictUpdateClient(t, api)
		err := cli.UpdatePassword(ctx, email, func(p storage.Password) (storage.Password, error) {
			return p, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		gets, puts := api.counts()
		require.Equal(t, 1, gets)
		require.Equal(t, 1, puts)
	})
}

func k8sObjectMeta(name string) k8sapi.ObjectMeta {
	return k8sapi.ObjectMeta{Name: name, Namespace: "default", ResourceVersion: "1"}
}

func isHTTPStatus(err error, status int) bool {
	var httpErr httpError
	return errors.As(err, &httpErr) && httpErr.StatusCode() == status
}
