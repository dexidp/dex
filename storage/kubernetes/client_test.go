package kubernetes

import (
	"context"
	"hash"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/pkg/health"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/kubernetes/k8sapi"
)

// This test does not have an explicit error condition but is used
// with the race detector to detect the safety of idToName.
func TestIDToName(t *testing.T) {
	n := 100
	var wg sync.WaitGroup
	wg.Add(n)
	c := make(chan struct{})

	h := func() hash.Hash { return fnv.New64() }

	for i := 0; i < n; i++ {
		go func() {
			<-c
			name := idToName("foo", h)
			_ = name
			wg.Done()
		}()
	}
	close(c)
	wg.Wait()
}

func TestOfflineTokenName(t *testing.T) {
	h := func() hash.Hash { return fnv.New64() }

	userID1 := "john"
	userID2 := "jane"

	id1 := offlineTokenName(userID1, "local", h)
	id2 := offlineTokenName(userID2, "local", h)
	if id1 == id2 {
		t.Errorf("expected offlineTokenName to produce different hashes")
	}
}

func TestInClusterTransport(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	user := k8sapi.AuthInfo{Token: "abc"}
	cli, err := newClient(
		k8sapi.Cluster{},
		user,
		"test",
		logger,
		true,
		"",
	)
	require.NoError(t, err)

	fpath := filepath.Join(os.TempDir(), "test.in_cluster")
	defer os.RemoveAll(fpath)

	err = os.WriteFile(fpath, []byte("def"), 0o644)
	require.NoError(t, err)

	tests := []struct {
		name     string
		time     func() time.Time
		expected string
	}{
		{
			name: "Stale token",
			time: func() time.Time {
				return time.Now().Add(-24 * time.Hour)
			},
			expected: "def",
		},
		{
			name: "Normal token",
			time: func() time.Time {
				return time.Time{}
			},
			expected: "abc",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			helper := newInClusterTransportHelper(user)
			helper.now = tc.time
			helper.tokenLocation = fpath

			cli.client.Transport = transport{
				updateReq: func(r *http.Request) {
					helper.UpdateToken()
					r.Header.Set("Authorization", "Bearer "+helper.GetToken())
				},
				base: cli.client.Transport,
			}

			_ = cli.isCRDReady(t.Context(), "test")
			require.Equal(t, tc.expected, helper.info.Token)
		})
	}
}

func TestNamespaceFromServiceAccountJWT(t *testing.T) {
	namespace, err := namespaceFromServiceAccountJWT(serviceAccountToken)
	if err != nil {
		t.Fatal(err)
	}
	wantNamespace := "dex-test-namespace"
	if namespace != wantNamespace {
		t.Errorf("expected namespace %q got %q", wantNamespace, namespace)
	}
}

func TestGetClusterConfigNamespace(t *testing.T) {
	const namespaceENVVariableName = "TEST_GET_CLUSTER_CONFIG_NAMESPACE"
	{
		os.Setenv(namespaceENVVariableName, "namespace-from-env")
		defer os.Unsetenv(namespaceENVVariableName)
	}

	var namespaceFile string
	{
		tmpfile, err := os.CreateTemp(os.TempDir(), "test-get-cluster-config-namespace")
		require.NoError(t, err)

		_, err = tmpfile.Write([]byte("namespace-from-file"))
		require.NoError(t, err)

		namespaceFile = tmpfile.Name()
		defer os.Remove(namespaceFile)
	}

	tests := []struct {
		name        string
		token       string
		fileName    string
		envVariable string

		expectedError     bool
		expectedNamespace string
	}{
		{
			name:        "With env variable",
			envVariable: "TEST_GET_CLUSTER_CONFIG_NAMESPACE",

			expectedNamespace: "namespace-from-env",
		},
		{
			name:  "With token",
			token: serviceAccountToken,

			expectedNamespace: "dex-test-namespace",
		},
		{
			name:     "With namespace file",
			fileName: namespaceFile,

			expectedNamespace: "namespace-from-file",
		},
		{
			name:     "With file and token",
			fileName: namespaceFile,
			token:    serviceAccountToken,

			expectedNamespace: "dex-test-namespace",
		},
		{
			name:        "With file and env",
			fileName:    namespaceFile,
			envVariable: "TEST_GET_CLUSTER_CONFIG_NAMESPACE",

			expectedNamespace: "namespace-from-env",
		},
		{
			name:        "With token and env",
			envVariable: "TEST_GET_CLUSTER_CONFIG_NAMESPACE",
			token:       serviceAccountToken,

			expectedNamespace: "namespace-from-env",
		},
		{
			name:        "With file, token and env",
			fileName:    namespaceFile,
			token:       serviceAccountToken,
			envVariable: "TEST_GET_CLUSTER_CONFIG_NAMESPACE",

			expectedNamespace: "namespace-from-env",
		},
		{
			name:          "Without anything",
			expectedError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			namespace, err := getInClusterConfigNamespace(tc.token, tc.envVariable, tc.fileName)
			if tc.expectedError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, namespace, tc.expectedNamespace)
		})
	}
}

func TestGetInClusterConnectOptions(t *testing.T) {
	type testCase struct {
		name        string
		host        string
		port        string
		expectedURL string
		expectError bool
	}

	testCases := []testCase{
		{
			name:        "valid IPv4",
			host:        "10.1.1.1",
			port:        "443",
			expectedURL: "https://10.1.1.1:443",
		},
		{
			name:        "valid IPv6",
			host:        "fd00::1",
			port:        "8443",
			expectedURL: "https://[fd00::1]:8443",
		},
		{
			name:        "valid DNS name",
			host:        "kubernetes.default.svc",
			port:        "443",
			expectedURL: "https://kubernetes.default.svc:443",
		},
		{
			name:        "empty host",
			host:        "",
			port:        "443",
			expectError: true,
		},
		{
			name:        "empty port",
			host:        "127.0.0.1",
			port:        "",
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster, err := getInClusterConnectOptions(tc.host, tc.port)

			if tc.expectError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expectedURL, cluster.Server)
			assert.Equal(t, "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt", cluster.CertificateAuthority)
		})
	}
}

const serviceAccountToken = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiJrdWJlcm5ldGVzL3NlcnZpY2VhY2NvdW50Iiwia3ViZXJuZXRlcy5pby9zZXJ2aWNlYWNjb3VudC9uYW1lc3BhY2UiOiJkZXgtdGVzdC1uYW1lc3BhY2UiLCJrdWJlcm5ldGVzLmlvL3NlcnZpY2VhY2NvdW50L3NlY3JldC5uYW1lIjoiZG90aGVyb2JvdC1zZWNyZXQiLCJrdWJlcm5ldGVzLmlvL3NlcnZpY2VhY2NvdW50L3NlcnZpY2UtYWNjb3VudC5uYW1lIjoiZG90aGVyb2JvdCIsImt1YmVybmV0ZXMuaW8vc2VydmljZWFjY291bnQvc2VydmljZS1hY2NvdW50LnVpZCI6IjQyYjJhOTRmLTk4MjAtMTFlNi1iZDc0LTJlZmQzOGYxMjYxYyIsInN1YiI6InN5c3RlbTpzZXJ2aWNlYWNjb3VudDpkZXgtdGVzdC1uYW1lc3BhY2U6ZG90aGVyb2JvdCJ9.KViBpPwCiBwxDvAjYUUXoVvLVwqV011aLlYQpNtX12Bh8M-QAFch-3RWlo_SR00bcdFg_nZo9JKACYlF_jHMEsf__PaYms9r7vEaSg0jPfkqnL2WXZktzQRyLBr0n-bxeUrbwIWsKOAC0DfFB5nM8XoXljRmq8yAx8BAdmQp7MIFb4EOV9nYthhua6pjzYyaFSiDiYTjw7HtXOvoL8oepodJ3-37pUKS8vdBvnvUoqC4M1YAhkO5L36JF6KV_RfmG8GPEdNQfXotHcsR-3jKi1n8S5l7Xd-rhrGOhSGQizH3dORzo9GvBAhYeqbq1O-NLzm2EQUiMQayIUx7o4g3Kw"

// The following program was used to generate the example token. Since we don't want to
// import Kubernetes, just leave it as a comment.

/*
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"log"

	"k8s.io/kubernetes/pkg/api"
	"k8s.io/kubernetes/pkg/serviceaccount"
	"k8s.io/kubernetes/pkg/util/uuid"
)

func main() {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		log.Fatal(err)
	}
	sa := api.ServiceAccount{
		ObjectMeta: api.ObjectMeta{
			Namespace: "dex-test-namespace",
			Name:      "dotherobot",
			UID:       uuid.NewUUID(),
		},
	}
	secret := api.Secret{
		ObjectMeta: api.ObjectMeta{
			Namespace: "dex-test-namespace",
			Name:      "dotherobot-secret",
			UID:       uuid.NewUUID(),
		},
	}
	token, err := serviceaccount.JWTTokenGenerator(key).GenerateToken(sa, secret)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(token)
}
*/

// throttlingServer answers 429 to the first throttled requests, with retryAfter
// in Retry-After when it is set, and then status.
type throttlingServer struct {
	mu         sync.Mutex
	throttled  int
	retryAfter string
	status     int
	requests   int
	bodies     []string
}

func (s *throttlingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	s.bodies = append(s.bodies, string(body))
	if s.requests <= s.throttled {
		if s.retryAfter != "" {
			w.Header().Set("Retry-After", s.retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	w.WriteHeader(s.status)
	w.Write([]byte(`{}`))
}

func TestClientRetriesThrottledRequests(t *testing.T) {
	tests := []struct {
		name   string
		status int
		send   func(cli *client) error
	}{
		{
			name:   "get",
			status: http.StatusOK,
			send:   func(cli *client) error { return cli.get(t.Context(), resourceAuthRequest, "a", &AuthRequest{}) },
		},
		{
			name:   "create",
			status: http.StatusCreated,
			send: func(cli *client) error {
				return cli.post(t.Context(), resourceAuthRequest, AuthRequest{ClientID: "client"})
			},
		},
		{
			name:   "update",
			status: http.StatusOK,
			send: func(cli *client) error {
				return cli.put(t.Context(), resourceAuthRequest, "a", AuthRequest{ClientID: "client"})
			},
		},
		{
			name:   "delete",
			status: http.StatusOK,
			send:   func(cli *client) error { return cli.delete(t.Context(), resourceAuthRequest, "a") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &throttlingServer{throttled: 2, status: tt.status}
			server := httptest.NewServer(s)
			t.Cleanup(server.Close)
			cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default"}

			require.NoError(t, tt.send(cli))
			require.Equal(t, 3, s.requests, "two throttled attempts and one that succeeds")
			for _, body := range s.bodies[1:] {
				require.Equal(t, s.bodies[0], body, "a retry must send the same body")
			}
		})
	}
}

// setThrottleRetryBudget shortens the retry budget for the duration of a test.
func setThrottleRetryBudget(t *testing.T, budget time.Duration) {
	saved := throttleRetryBudget
	throttleRetryBudget = budget
	t.Cleanup(func() { throttleRetryBudget = saved })
}

func TestClientRetriesWhenRetryAfterExceedsBudget(t *testing.T) {
	// API Priority and Fairness raises Retry-After up to 32s under a lasting
	// overload, past the budget. The pause is cut to what is left of the
	// budget, and the request is sent again.
	setThrottleRetryBudget(t, 300*time.Millisecond)
	s := &throttlingServer{throttled: 1, retryAfter: "32", status: http.StatusCreated}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default"}

	start := time.Now()
	require.NoError(t, cli.post(t.Context(), resourceAuthRequest, AuthRequest{ClientID: "client"}))
	require.Equal(t, 2, s.requests, "one throttled attempt and one that succeeds")
	require.Less(t, time.Since(start), 5*time.Second, "the pause must not follow a Retry-After longer than the budget")
}

func TestClientReturnsThrottlingPastBudget(t *testing.T) {
	// The API server keeps refusing: once the budget is spent, the 429 is
	// returned.
	setThrottleRetryBudget(t, 300*time.Millisecond)
	s := &throttlingServer{throttled: 100, retryAfter: "60", status: http.StatusCreated}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default"}

	start := time.Now()
	err := cli.post(t.Context(), resourceAuthRequest, AuthRequest{ClientID: "client"})
	var httpError httpError
	require.ErrorAs(t, err, &httpError)
	require.Equal(t, http.StatusTooManyRequests, httpError.StatusCode())
	require.GreaterOrEqual(t, s.requests, 2, "the request is sent again within the budget")
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond, "the pauses use most of the budget")
	require.Less(t, elapsed, 5*time.Second)
}

// Throttle the readiness check's create once and its delete on every attempt.
type throttledHealthTransport struct {
	creates, deletes int
	createdAt        time.Time
}

func (tr *throttledHealthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	resp := &http.Response{Request: req, Body: http.NoBody, StatusCode: http.StatusTooManyRequests}
	switch req.Method {
	case http.MethodPost:
		tr.creates++
		if tr.creates == 2 {
			tr.createdAt = time.Now()
			resp.StatusCode = http.StatusCreated
			return resp, nil
		}
	case http.MethodDelete:
		tr.deletes++
	}
	resp.Header = http.Header{"Retry-After": {"32"}}
	return resp, nil
}

func TestThrottledStorageCheckFinishesBeforeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &throttledHealthTransport{}
		cli := &client{
			client:     &http.Client{Transport: tr},
			baseURL:    "https://api.example.com",
			apiVersion: "dex.coreos.com/v1",
			namespace:  "default",
		}
		check := storage.NewCustomHealthCheckFunc(cli, time.Now)

		start := time.Now()
		details, err := check(t.Context())
		require.NoError(t, err)
		require.NotNil(t, details, "the check should report throttling")
		require.Equal(t, 2, tr.creates)
		require.GreaterOrEqual(t, tr.deletes, 2)
		require.Less(t, time.Since(start), health.DefaultTimeout)
		require.LessOrEqual(t, tr.createdAt.Sub(start), 3*time.Second)
		require.LessOrEqual(t, time.Since(tr.createdAt), 3*time.Second)
	})
}

func TestThrottlePause(t *testing.T) {
	tests := []struct {
		name       string
		retryAfter string
		attempt    int
		min, max   time.Duration
	}{
		{name: "first backoff", attempt: 0, min: 100 * time.Millisecond, max: 150 * time.Millisecond},
		{name: "third backoff", attempt: 2, min: 400 * time.Millisecond, max: 600 * time.Millisecond},
		{name: "longest backoff", attempt: 10, min: 1600 * time.Millisecond, max: 2400 * time.Millisecond},
		{name: "retry after", retryAfter: "2", attempt: 0, min: 2 * time.Second, max: 3 * time.Second},
		{name: "invalid retry after", retryAfter: "soon", attempt: 0, min: 100 * time.Millisecond, max: 150 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range 100 {
				pause := throttlePause(tt.retryAfter, tt.attempt)
				require.GreaterOrEqual(t, pause, tt.min)
				require.LessOrEqual(t, pause, tt.max)
			}
		})
	}
}

func TestClientStopsWhenRequestIsCanceled(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default", hash: func() hash.Hash { return fnv.New64() }}

	tests := []struct {
		name string
		call func(ctx context.Context) error
	}{
		{"get", func(ctx context.Context) error { _, err := cli.GetAuthRequest(ctx, "a"); return err }},
		{"list", func(ctx context.Context) error { _, err := cli.ListPasswords(ctx); return err }},
		{"create", func(ctx context.Context) error { return cli.CreateAuthCode(ctx, storage.AuthCode{ID: "a"}) }},
		{"update", func(ctx context.Context) error {
			return cli.UpdateClient(ctx, "a", func(old storage.Client) (storage.Client, error) { return old, nil })
		}},
		{"delete", func(ctx context.Context) error { return cli.DeleteAuthCode(ctx, "a") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			result := make(chan error, 1)
			go func() { result <- tt.call(ctx) }()
			<-received
			cancel()

			select {
			case err := <-result:
				require.Error(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the request goes on after the cancellation")
			}
		})
	}
}

func TestClientStopsThrottlePauseWhenCanceled(t *testing.T) {
	setThrottleRetryBudget(t, time.Minute)
	s := &throttlingServer{throttled: 100, retryAfter: "60", status: http.StatusOK}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	cli := &client{client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default"}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	require.ErrorIs(t, cli.get(ctx, resourceAuthRequest, "a", &AuthRequest{}), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)
}

// A refresh token row whose lock outlives the request blocks every other
// refresh of the token until the lock expires.
func TestRefreshTokenLockIsReleasedAfterCancellation(t *testing.T) {
	var (
		mu    sync.Mutex
		token = []byte(`{"metadata":{"name":"a"}}`)
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			token, _ = io.ReadAll(r.Body)
		}
		w.Write(token)
	}))
	t.Cleanup(server.Close)
	cli := &client{
		client: server.Client(), baseURL: server.URL, apiVersion: "dex.coreos.com/v1", namespace: "default",
		logger: slog.New(slog.DiscardHandler),
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := cli.UpdateRefreshToken(ctx, "a", func(old storage.RefreshToken) (storage.RefreshToken, error) {
		row, err := cli.getRefreshToken(t.Context(), "a")
		require.NoError(t, err)
		require.Contains(t, row.Annotations, lockAnnotation)
		cancel()
		return old, nil
	})
	require.ErrorIs(t, err, context.Canceled)

	row, err := cli.getRefreshToken(t.Context(), "a")
	require.NoError(t, err)
	require.NotContains(t, row.Annotations, lockAnnotation)
}
