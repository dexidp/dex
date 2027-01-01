package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	api "github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/examples/example-app/web"
)

// fakeDex answers the calls the tests make; any other panics.
type fakeDex struct {
	api.DexClient

	notFound  bool
	lock      *api.LockUserIdentityReq
	created   *api.CreateClientReq
	updated   *api.UpdateClientReq
	purged    *api.DeleteUserIdentityReq
	connector *api.UpdateConnectorReq
	createErr error
}

func (f *fakeDex) UpdateConnector(_ context.Context, req *api.UpdateConnectorReq, _ ...grpc.CallOption) (*api.UpdateConnectorResp, error) {
	f.connector = req
	return &api.UpdateConnectorResp{}, nil
}

func (f *fakeDex) CreateClient(_ context.Context, req *api.CreateClientReq, _ ...grpc.CallOption) (*api.CreateClientResp, error) {
	f.created = req
	return &api.CreateClientResp{}, f.createErr
}

func (f *fakeDex) UpdateClient(_ context.Context, req *api.UpdateClientReq, _ ...grpc.CallOption) (*api.UpdateClientResp, error) {
	f.updated = req
	return &api.UpdateClientResp{}, nil
}

func (f *fakeDex) GetClient(context.Context, *api.GetClientReq, ...grpc.CallOption) (*api.GetClientResp, error) {
	if f.notFound {
		return nil, status.Error(codes.Unknown, "not found")
	}
	return &api.GetClientResp{Client: &api.Client{
		Id: "some-client", DefaultScopes: []string{"openid", "groups"}, GrantTypes: []string{"implicit"}, InitiateLoginUri: "https://app.test/login",
	}}, nil
}

func (f *fakeDex) DeleteUserIdentity(_ context.Context, req *api.DeleteUserIdentityReq, _ ...grpc.CallOption) (*api.DeleteUserIdentityResp, error) {
	f.purged = req
	return &api.DeleteUserIdentityResp{}, nil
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
	return &api.ListClientResp{Clients: []*api.ClientInfo{{Id: "some-client", DefaultScopes: []string{"openid", "groups"}}}}, nil
}

func (f *fakeDex) ListPasswords(context.Context, *api.ListPasswordReq, ...grpc.CallOption) (*api.ListPasswordResp, error) {
	return &api.ListPasswordResp{Passwords: []*api.Password{{Email: "bob@example.com"}}}, nil
}

func (f *fakeDex) ListConnectors(context.Context, *api.ListConnectorReq, ...grpc.CallOption) (*api.ListConnectorResp, error) {
	return &api.ListConnectorResp{Connectors: []*api.Connector{{Id: "some-connector", Type: "custom-type", GrantTypes: []string{"password"}, Config: []byte(`{}`)}}}, nil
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
	if f.notFound {
		return nil, status.Error(codes.Unknown, "not found")
	}
	return &api.GetUserIdentityResp{Identity: f.identity()}, nil
}

func (f *fakeDex) ListAuthSessions(context.Context, *api.ListAuthSessionsReq, ...grpc.CallOption) (*api.ListAuthSessionsResp, error) {
	return &api.ListAuthSessionsResp{Sessions: []*api.AuthSession{{Id: "some-session"}}}, nil
}

func (f *fakeDex) ListRefresh(context.Context, *api.ListRefreshReq, ...grpc.CallOption) (*api.ListRefreshResp, error) {
	return &api.ListRefreshResp{RefreshTokens: []*api.RefreshTokenRef{{Id: "t1", ClientId: "refreshing-client"}}}, nil
}

// render gets one page from a console set up by the caller.
func render(t *testing.T, c *Console, dex api.DexClient, target string) string {
	t.Helper()
	renderer, err := web.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	c.web, c.api = renderer, dex
	mux := http.NewServeMux()
	c.Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w.Body.String()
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

func TestDetailShowsOutcome(t *testing.T) {
	for _, path := range []string{"/admin/client/some-client", "/admin/connector/some-connector", "/admin/user/local/u1"} {
		for _, param := range []string{"notice", "error"} {
			target := path + "?" + param + "=what+happened"
			if !strings.Contains(serve(t, &fakeDex{}, http.MethodGet, target, nil).Body.String(), "what happened") {
				t.Errorf("GET %s does not show it", target)
			}
		}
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

func TestClientFields(t *testing.T) {
	dex := &fakeDex{}
	form := url.Values{"id": {"web"}, "grant_types": {"authorization_code", "implicit"}, "initiate_login_uri": {"https://app.test/login"}}

	outcome(t, dex, "/admin/client/create", form)
	if got := dex.created.Client; len(got.GrantTypes) != 2 || got.InitiateLoginUri != "https://app.test/login" {
		t.Errorf("created with grant types %v and initiate login URI %q", got.GrantTypes, got.InitiateLoginUri)
	}

	// Present but empty is what lifts the restriction and removes the URI.
	outcome(t, dex, "/admin/client/update", url.Values{"id": {"web"}, "initiate_login_uri": {""}})
	if dex.updated.GrantTypes == nil || len(dex.updated.GrantTypes.GrantTypes) != 0 || dex.updated.InitiateLoginUri == nil {
		t.Errorf("update sent %v", dex.updated)
	}

	for path, wants := range map[string][]string{
		"/admin/client/some-client":                         {"implicit", "https://app.test/login"},
		"/admin?section=clients&mode=edit&edit=some-client": {`value="implicit" id="eg_implicit" checked`, `value="https://app.test/login"`},
	} {
		body := serve(t, dex, http.MethodGet, path, nil).Body.String()
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s: no %q", path, want)
			}
		}
	}
}

func TestClearClientFields(t *testing.T) {
	dex := &fakeDex{}
	outcome(t, dex, "/admin/client/update", url.Values{"id": {"web"}, "logo_url": {""}})
	u := dex.updated
	if u.NewLogoUrl == nil || u.NewRedirectUris == nil || u.NewTrustedPeers == nil ||
		u.NewAllowedConnectors == nil || u.NewSsoSharedWith == nil || u.NewPostLogoutRedirectUris == nil {
		t.Errorf("an emptied field is not sent as empty: %v", u)
	}
}

func TestUpdateConnectorGrants(t *testing.T) {
	dex := &fakeDex{}
	body := serve(t, dex, http.MethodGet, "/admin/connector/some-connector", nil).Body.String()
	for _, want := range []string{`value="password" id="cg_password" checked`, `<option value="custom-type" selected>`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	// Nothing ticked is sent as an empty list, which is what the page says.
	outcome(t, dex, "/admin/connector/update", url.Values{"id": {"some-connector"}})
	if got := dex.connector.NewGrantTypes; got == nil || len(got.GrantTypes) != 0 {
		t.Errorf("sent %v", got)
	}
}

func TestCreateOutcome(t *testing.T) {
	q := serve(t, &fakeDex{}, http.MethodPost, "/admin/client/create", url.Values{"id": {"web"}})
	if got := q.Header().Get("Location"); !strings.HasPrefix(got, "/admin/client/web?notice=") {
		t.Errorf("a created client redirects to %q", got)
	}

	dex := &fakeDex{createErr: status.Error(codes.Unknown, "boom")}
	back := "/admin?section=clients&mode=create"
	got := outcome(t, dex, "/admin/client/create", url.Values{"id": {"web"}, "on_error": {back}})
	if got.Get("mode") != "create" || got.Get("error") != "boom" {
		t.Errorf("a failed create redirects with %v", got)
	}

	// A public client has no secret, whatever was typed.
	dex = &fakeDex{}
	outcome(t, dex, "/admin/client/create", url.Values{"id": {"web"}, "public": {"1"}, "secret": {"typed"}})
	if dex.created.Client.Secret != "" {
		t.Error("sent a secret for a public client")
	}
}

func TestNoButtonForOpenForm(t *testing.T) {
	for target, button := range map[string]string{
		"/admin?section=clients&mode=create":                      "Create a client</a>",
		"/admin?section=clients&mode=edit&edit=some-client":       "Create a client</a>",
		"/admin?section=passwords&mode=create":                    "Create a password</a>",
		"/admin?section=passwords&mode=edit&edit=bob@example.com": "Create a password</a>",
		"/admin?section=passwords&mode=verify":                    "Verify a password</a>",
		"/admin?section=connectors&mode=create":                   "Create a connector</a>",
	} {
		if strings.Contains(serve(t, &fakeDex{}, http.MethodGet, target, nil).Body.String(), button) {
			t.Errorf("GET %s offers %q", target, button)
		}
	}
}

func TestNotFound(t *testing.T) {
	for _, path := range []string{"/admin?section=nope", "/admin/client/gone", "/admin/connector/gone", "/admin/user/local/gone"} {
		w := serve(t, &fakeDex{notFound: true}, http.MethodGet, path, nil)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "</html>") {
			t.Errorf("GET %s: status %d", path, w.Code)
		}
	}
}

func TestAllSessions(t *testing.T) {
	body := serve(t, &fakeDex{}, http.MethodGet, "/admin?section=sessions", nil).Body.String()
	if !strings.Contains(body, "some-session") || strings.Contains(body, "/admin/session/terminate\"") {
		t.Error("sessions are not listed without a user, or terminate is offered")
	}
}

func TestConfirmations(t *testing.T) {
	for _, path := range []string{
		"/admin", "/admin?section=passwords", "/admin?section=connectors",
		"/admin?section=connectors&mode=terminate", "/admin?section=sessions&user_id=u1&connector_id=local", "/admin/user/local/u1",
	} {
		body := serve(t, &fakeDex{}, http.MethodGet, path, nil).Body.String()
		forms := strings.Split(body, "<form ")
		for _, f := range forms[1:] {
			f, _, _ = strings.Cut(f, "</form>")
			if strings.Contains(f, "button-danger") && !strings.Contains(f, "data-confirm=") && !strings.Contains(f, "/admin/identity/lock") {
				t.Errorf("GET %s: a destructive form submits on one click: %s", path, f)
			}
		}
	}

	c := &Console{clientID: "some-client"}
	if !strings.Contains(render(t, c, &fakeDex{}, "/admin"), "This app runs as it") {
		t.Error("deleting the app's own client is not warned about")
	}
}

func TestClientDefaultScopes(t *testing.T) {
	dex := &fakeDex{}
	scopes := []string{"openid", "groups"}

	outcome(t, dex, "/admin/client/create", url.Values{"id": {"web"}, "default_scopes": scopes})
	if got := dex.created.Client.DefaultScopes; !slices.Equal(got, scopes) {
		t.Errorf("created with default scopes %v", got)
	}

	outcome(t, dex, "/admin/client/update", url.Values{"id": {"web"}, "default_scopes": scopes})
	if got := dex.updated.NewDefaultScopes.GetValues(); !slices.Equal(got, scopes) {
		t.Errorf("update sent default scopes %v", got)
	}

	// An empty wrapper clears them; none at all would keep them.
	outcome(t, dex, "/admin/client/update", url.Values{"id": {"web"}})
	if got := dex.updated.NewDefaultScopes; got == nil || len(got.Values) != 0 {
		t.Errorf("update with no entries sent %v", got)
	}

	for path, want := range map[string]string{
		"/admin?section=clients":                            "openid groups",
		"/admin/client/some-client":                         "groups<br>",
		"/admin?section=clients&mode=edit&edit=some-client": `name="default_scopes" value="groups"`,
	} {
		if body := serve(t, dex, http.MethodGet, path, nil).Body.String(); !strings.Contains(body, want) {
			t.Errorf("GET %s: no %q", path, want)
		}
	}
}

func TestDeleteIdentity(t *testing.T) {
	dex := &fakeDex{}
	if body := serve(t, dex, http.MethodGet, "/admin/user/local/u1", nil).Body.String(); !strings.Contains(body, `action="/admin/identity/delete"`) {
		t.Error("no button on the user page")
	}
	q := outcome(t, dex, "/admin/identity/delete", url.Values{"user_id": {"u1"}, "connector_id": {"local"}, "section": {"identities"}})
	if q.Get("section") != "identities" || q.Get("error") != "" {
		t.Errorf("redirected with %v", q)
	}
	if dex.purged.UserId != "u1" || dex.purged.ConnectorId != "local" {
		t.Errorf("deleted %q on %q", dex.purged.UserId, dex.purged.ConnectorId)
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
