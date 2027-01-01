package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	api "github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/examples/example-app/web"
)

// fakeDex answers the calls the tests make; any other panics.
type fakeDex struct {
	api.DexClient

	notFound bool
	lock     *api.LockUserIdentityReq
}

func (f *fakeDex) DeleteClient(context.Context, *api.DeleteClientReq, ...grpc.CallOption) (*api.DeleteClientResp, error) {
	return &api.DeleteClientResp{NotFound: f.notFound}, nil
}

func (f *fakeDex) LockUserIdentity(_ context.Context, req *api.LockUserIdentityReq, _ ...grpc.CallOption) (*api.LockUserIdentityResp, error) {
	f.lock = req
	return &api.LockUserIdentityResp{}, nil
}

func (f *fakeDex) GetVersion(context.Context, *api.VersionReq, ...grpc.CallOption) (*api.VersionResp, error) {
	return &api.VersionResp{Server: "v-test", Api: 2}, nil
}

func (f *fakeDex) GetDiscovery(context.Context, *api.DiscoveryReq, ...grpc.CallOption) (*api.DiscoveryResp, error) {
	return &api.DiscoveryResp{Issuer: "https://issuer.test", ScopesSupported: []string{"openid"}}, nil
}

func (f *fakeDex) ListClients(context.Context, *api.ListClientReq, ...grpc.CallOption) (*api.ListClientResp, error) {
	return &api.ListClientResp{Clients: []*api.ClientInfo{{Id: "some-client"}}}, nil
}

func (f *fakeDex) ListPasswords(context.Context, *api.ListPasswordReq, ...grpc.CallOption) (*api.ListPasswordResp, error) {
	return &api.ListPasswordResp{Passwords: []*api.Password{{Email: "bob@example.com"}}}, nil
}

func (f *fakeDex) ListConnectors(context.Context, *api.ListConnectorReq, ...grpc.CallOption) (*api.ListConnectorResp, error) {
	return &api.ListConnectorResp{Connectors: []*api.Connector{{Id: "some-connector", Config: []byte(`{}`)}}}, nil
}

func (f *fakeDex) identity() *api.UserIdentity {
	return &api.UserIdentity{
		UserId: "u1", ConnectorId: "local", Email: "carol@example.com",
		BlockedUntil: time.Now().Add(time.Hour).Unix(),
	}
}

func (f *fakeDex) ListUserIdentities(context.Context, *api.ListUserIdentitiesReq, ...grpc.CallOption) (*api.ListUserIdentitiesResp, error) {
	return &api.ListUserIdentitiesResp{Identities: []*api.UserIdentity{f.identity()}}, nil
}

func (f *fakeDex) GetUserIdentity(context.Context, *api.GetUserIdentityReq, ...grpc.CallOption) (*api.GetUserIdentityResp, error) {
	return &api.GetUserIdentityResp{Identity: f.identity()}, nil
}

func (f *fakeDex) ListAuthSessions(context.Context, *api.ListAuthSessionsReq, ...grpc.CallOption) (*api.ListAuthSessionsResp, error) {
	return &api.ListAuthSessionsResp{Sessions: []*api.AuthSession{{Id: "some-session"}}}, nil
}

func (f *fakeDex) ListRefresh(context.Context, *api.ListRefreshReq, ...grpc.CallOption) (*api.ListRefreshResp, error) {
	return &api.ListRefreshResp{RefreshTokens: []*api.RefreshTokenRef{{Id: "t1", ClientId: "refreshing-client"}}}, nil
}

// serve sends one request through a console backed by dex.
func serve(t *testing.T, dex api.DexClient, method, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	renderer, err := web.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&Console{web: renderer, api: dex}).Register(mux)

	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

// outcome posts a form to an action and returns what the redirect carries.
func outcome(t *testing.T, dex api.DexClient, path string, form url.Values) url.Values {
	t.Helper()
	w := serve(t, dex, http.MethodPost, path, form)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want %d", w.Code, http.StatusSeeOther)
	}
	location, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return location.Query()
}

func TestActionOutcome(t *testing.T) {
	form := url.Values{"id": {"web"}, "section": {"clients"}}

	q := outcome(t, &fakeDex{}, "/admin/client/delete", form)
	if q.Get("notice") != `deleted client "web"` || q.Get("error") != "" || q.Get("section") != "clients" {
		t.Errorf("success redirected with %v", q)
	}

	q = outcome(t, &fakeDex{notFound: true}, "/admin/client/delete", form)
	if q.Get("error") != `client "web" not found` || q.Get("notice") != "" {
		t.Errorf("not found redirected with %v", q)
	}
}

func TestLock(t *testing.T) {
	dex := &fakeDex{}
	before := time.Now()

	q := outcome(t, dex, "/admin/identity/lock",
		url.Values{"user_id": {"u1"}, "connector_id": {"local"}, "duration": {"15m"}})
	if q.Get("error") != "" {
		t.Fatalf("error %q", q.Get("error"))
	}
	if dex.lock.UserId != "u1" || dex.lock.ConnectorId != "local" {
		t.Errorf("locked %q on %q", dex.lock.UserId, dex.lock.ConnectorId)
	}
	want := before.Add(15 * time.Minute).Unix()
	if got := dex.lock.BlockedUntil; got < want || got > want+5 {
		t.Errorf("blocked_until = %d, want about %d", got, want)
	}

	dex.lock = nil
	q = outcome(t, dex, "/admin/identity/lock", url.Values{"user_id": {"u1"}, "duration": {"-1h"}})
	if q.Get("error") == "" || dex.lock != nil {
		t.Error("a duration that is not offered was accepted")
	}
}

func TestPages(t *testing.T) {
	tests := map[string]string{
		"/admin":                                                "some-client",
		"/admin?section=clients&mode=create":                    "CreateClient",
		"/admin?section=passwords":                              "bob@example.com",
		"/admin?section=connectors&mode=create":                 "some-connector",
		"/admin?section=identities":                             `<span class="tag">locked</span>`,
		"/admin?section=discovery":                              "https://issuer.test",
		"/admin?section=sessions":                               "Pick a user",
		"/admin?section=sessions&user_id=u1&connector_id=local": "refreshing-client",
		"/admin/connector/some-connector":                       "UpdateConnector",
		"/admin/user/local/u1":                                  "/admin/identity/unlock",
	}
	for path, want := range tests {
		w := serve(t, &fakeDex{}, http.MethodGet, path, nil)
		if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, want) || !strings.Contains(body, "</html>") {
			t.Errorf("GET %s: status %d, want %q in a whole page: %s", path, w.Code, want, body)
		}
	}
}
