// Package fakeidp is an in-process OpenID provider for testing the example app.
// It has no login UI: a test plays the user by calling Authorize or
// ApproveDevice.
package fakeidp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// The one client the provider knows, and the password of every user.
const (
	ClientID     = "example-app"
	ClientSecret = "example-app-secret"
	Password     = "password"
)

const (
	keyID       = "test-key"
	logoutEvent = "http://schemas.openid.net/event/backchannel-logout"

	grantDeviceCode    = "urn:ietf:params:oauth:grant-type:device_code"
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeIDJAG     = "urn:ietf:params:oauth:token-type:id-jag"
)

// Generating RSA keys is slow, so each test binary does it once.
var (
	signingKey = sync.OnceValue(newKey)
	strangeKey = sync.OnceValue(newKey)
)

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

// User is who signs in, and the provider session they sign in under.
type User struct {
	Subject   string
	Name      string
	Email     string
	SessionID string
}

// authorization is what a code stands for until it is exchanged.
type authorization struct {
	redirectURI string
	nonce       string
	challenge   string
	method      string // of the challenge
	user        User
}

type device struct {
	userCode string
	user     *User // nil until approved
}

// Provider is a running fake provider.
type Provider struct {
	t      testing.TB
	server *httptest.Server

	mu            sync.Mutex
	codes         map[string]authorization
	devices       map[string]*device // by device code
	accessTokens  map[string]User
	refreshTokens map[string]User
	tokenRequests []url.Values
	nonceOverride string
	slowDowns     int
	public        bool // the client has no secret
	noIDJAG       bool
	noSessions    bool
	lifetime      int           // of access tokens, in seconds
	holdRefresh   chan struct{} // closed to let held refresh requests go
	refreshHeld   chan struct{} // receives when a refresh request is held
}

// New starts a provider that is shut down when the test ends.
func New(t testing.TB) *Provider {
	p := &Provider{
		t:             t,
		codes:         make(map[string]authorization),
		devices:       make(map[string]*device),
		accessTokens:  make(map[string]User),
		refreshTokens: make(map[string]User),
		lifetime:      3600,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("POST /device/code", p.deviceCode)
	mux.HandleFunc("GET /userinfo", p.userInfo)
	mux.HandleFunc("POST /token/introspect", p.introspect)

	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

// URL is the issuer URL.
func (p *Provider) URL() string { return p.server.URL }

// Authorize signs the user in for an authorization URL the client redirected
// to, and returns the callback URL the browser would be sent back to. Implicit
// and hybrid responses come in its fragment.
func (p *Provider) Authorize(authURL string, user User) string {
	p.t.Helper()
	q := p.parseAuthURL(authURL)
	responseType := strings.Fields(q.Get("response_type"))
	result := url.Values{}

	p.mu.Lock()
	defer p.mu.Unlock()

	nonce := q.Get("nonce")
	if p.nonceOverride != "" {
		nonce = p.nonceOverride
	}

	if slices.Contains(responseType, "code") {
		code := random()
		p.codes[code] = authorization{
			redirectURI: q.Get("redirect_uri"),
			nonce:       q.Get("nonce"),
			challenge:   q.Get("code_challenge"),
			method:      q.Get("code_challenge_method"),
			user:        user,
		}
		result.Set("code", code)
	}
	var access string
	if slices.Contains(responseType, "token") {
		access = random()
		p.accessTokens[access] = user
		result.Set("access_token", access)
		result.Set("token_type", "bearer")
		result.Set("expires_in", "3600")
	}
	if slices.Contains(responseType, "id_token") {
		claims := p.claims(user)
		claims["name"] = user.Name
		claims["email"] = user.Email
		claims["nonce"] = nonce
		if access != "" {
			sum := sha256.Sum256([]byte(access))
			claims["at_hash"] = base64.RawURLEncoding.EncodeToString(sum[:len(sum)/2])
		}
		result.Set("id_token", p.Sign(claims))
	}

	return callback(q, result)
}

// LoginRequired answers a prompt=none authorization URL for a browser the
// provider has no session for.
func (p *Provider) LoginRequired(authURL string) string {
	p.t.Helper()
	return p.Refuse(authURL, "login_required")
}

// Refuse answers a prompt=none authorization URL with an error.
func (p *Provider) Refuse(authURL, code string) string {
	p.t.Helper()
	q := p.parseAuthURL(authURL)
	if q.Get("prompt") != "none" {
		p.t.Fatalf("%s only answers prompt=none, got %q", code, authURL)
	}
	return callback(q, url.Values{"error": {code}})
}

func (p *Provider) parseAuthURL(authURL string) url.Values {
	p.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		p.t.Fatalf("parse authorization URL: %v", err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != p.URL()+"/auth" {
		p.t.Fatalf("not an authorization URL of this provider: %q", authURL)
	}
	q := u.Query()
	if q.Get("client_id") != ClientID || q.Get("response_type") == "" ||
		q.Get("state") == "" || (q.Has("scope") && !slices.Contains(strings.Fields(q.Get("scope")), "openid")) {
		p.t.Fatalf("bad authorization request: %q", authURL)
	}
	return q
}

func callback(request, result url.Values) string {
	result.Set("state", request.Get("state"))
	separator := "?"
	if responseType := request.Get("response_type"); strings.Contains(responseType, "token") {
		separator = "#"
	}
	return request.Get("redirect_uri") + separator + result.Encode()
}

// ApproveDevice approves the device authorization showing userCode.
func (p *Provider) ApproveDevice(userCode string, user User) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, d := range p.devices {
		if d.userCode == userCode {
			d.user = &user
			return
		}
	}
	p.t.Fatalf("no device authorization with user code %q", userCode)
}

// SlowDown makes the next n device token requests answer slow_down.
func (p *Provider) SlowDown(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slowDowns = n
}

// OverrideNonce makes ID tokens issued for codes carry this nonce instead of
// the requested one.
func (p *Provider) OverrideNonce(nonce string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonceOverride = nonce
}

// MakePublic turns the client into a public one: requests that carry a secret
// or an Authorization header are refused.
func (p *Provider) MakePublic() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.public = true
}

// DisableIDJAG stops advertising ID-JAG. Call it before the client reads the
// metadata.
func (p *Provider) DisableIDJAG() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noIDJAG = true
}

// DisableSessions stops advertising end_session_endpoint, as a provider without
// sessions does. Call it before the client reads the metadata.
func (p *Provider) DisableSessions() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noSessions = true
}

// SetTokenLifetime sets how long access tokens issued from now on last, in
// seconds.
func (p *Provider) SetTokenLifetime(seconds int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lifetime = seconds
}

// HoldRefreshes makes refresh requests wait until release is called. held
// receives once for each request that is waiting.
func (p *Provider) HoldRefreshes() (held <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold := make(chan struct{})
	p.holdRefresh, p.refreshHeld = hold, make(chan struct{}, 16)

	release = sync.OnceFunc(func() { close(hold) })
	p.t.Cleanup(release)
	return p.refreshHeld, release
}

// TokenRequests returns the form of every token request received so far.
func (p *Provider) TokenRequests() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.tokenRequests)
}

// IDToken mints an ID token. An empty nonce is left out.
func (p *Provider) IDToken(user User, nonce string) string {
	claims := p.claims(user)
	claims["name"] = user.Name
	claims["email"] = user.Email
	if nonce != "" {
		claims["nonce"] = nonce
	}
	return p.Sign(claims)
}

// LogoutClaims are the claims of a valid logout token for the user's session.
func (p *Provider) LogoutClaims(user User) map[string]any {
	claims := p.claims(user)
	claims["jti"] = random()
	claims["events"] = map[string]any{logoutEvent: map[string]any{}}
	return claims
}

// LogoutToken mints a valid logout token for the user's session.
func (p *Provider) LogoutToken(user User) string {
	return p.Sign(p.LogoutClaims(user))
}

func (p *Provider) claims(user User) map[string]any {
	claims := map[string]any{
		"iss": p.URL(),
		"aud": ClientID,
		"sub": user.Subject,
		"iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	if user.SessionID != "" {
		claims["sid"] = user.SessionID
	}
	return claims
}

// Sign signs claims with the provider's key.
func (p *Provider) Sign(claims map[string]any) string {
	return sign(signingKey(), claims)
}

// SignWithUnknownKey signs claims with a key the provider does not publish.
func (p *Provider) SignWithUnknownKey(claims map[string]any) string {
	return sign(strangeKey(), claims)
}

func sign(key *rsa.PrivateKey, claims map[string]any) string {
	return signTyped(key, "JWT", claims)
}

func signTyped(key *rsa.PrivateKey, typ jose.ContentType, claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{
		Algorithm: jose.RS256,
		Key:       jose.JSONWebKey{Key: key, KeyID: keyID},
	}, (&jose.SignerOptions{}).WithType(typ))
	if err != nil {
		panic(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	signed, err := signer.Sign(payload)
	if err != nil {
		panic(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return token
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	u := p.URL()
	metadata := map[string]any{
		"issuer":                        u,
		"authorization_endpoint":        u + "/auth",
		"token_endpoint":                u + "/token",
		"jwks_uri":                      u + "/keys",
		"userinfo_endpoint":             u + "/userinfo",
		"introspection_endpoint":        u + "/token/introspect",
		"device_authorization_endpoint": u + "/device/code",
		"scopes_supported":              []string{"openid", "profile", "email", "offline_access"},
		"grant_types_supported": []string{
			"authorization_code", "refresh_token", "client_credentials", "password",
			grantDeviceCode, grantTokenExchange,
		},
		"response_types_supported":              []string{"code", "id_token", "token"},
		"code_challenge_methods_supported":      []string{"S256", "plain"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.noSessions {
		metadata["end_session_endpoint"] = u + "/logout"
	}
	if !p.noIDJAG {
		metadata["identity_chaining_requested_token_types_supported"] = []string{tokenTypeIDJAG}
	}
	writeJSON(w, http.StatusOK, metadata)
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &signingKey().PublicKey, KeyID: keyID, Algorithm: "RS256", Use: "sig"},
	}})
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return
	}

	p.mu.Lock()
	p.tokenRequests = append(p.tokenRequests, maps.Clone(r.PostForm))
	hold, held := p.holdRefresh, p.refreshHeld
	p.mu.Unlock()

	if hold != nil && r.PostForm.Get("grant_type") == "refresh_token" {
		held <- struct{}{}
		<-hold
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.authenticatedLocked(r) {
		oauthError(w, "invalid_client")
		return
	}

	form := r.PostForm
	switch form.Get("grant_type") {
	case "authorization_code":
		a, ok := p.codes[form.Get("code")]
		delete(p.codes, form.Get("code"))
		if !ok || a.redirectURI != form.Get("redirect_uri") || !verifierMatches(a.challenge, a.method, form.Get("code_verifier")) {
			oauthError(w, "invalid_grant")
			return
		}
		nonce := a.nonce
		if p.nonceOverride != "" {
			nonce = p.nonceOverride
		}
		p.issueLocked(w, a.user, nonce)

	case "refresh_token":
		user, ok := p.refreshTokens[form.Get("refresh_token")]
		if !ok {
			oauthError(w, "invalid_grant")
			return
		}
		delete(p.refreshTokens, form.Get("refresh_token"))
		p.issueLocked(w, user, "")

	case "password":
		name := form.Get("username")
		if name == "" || form.Get("password") != Password {
			oauthError(w, "invalid_grant")
			return
		}
		p.issueLocked(w, User{Subject: name, Name: name, Email: name}, "")

	case "client_credentials":
		access := random()
		p.accessTokens[access] = User{Subject: ClientID}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": access, "token_type": "bearer", "expires_in": 3600})

	case grantDeviceCode:
		d, ok := p.devices[form.Get("device_code")]
		switch {
		case !ok:
			oauthError(w, "invalid_grant")
		case p.slowDowns > 0:
			p.slowDowns--
			oauthError(w, "slow_down")
		case d.user == nil:
			oauthError(w, "authorization_pending")
		default:
			delete(p.devices, form.Get("device_code"))
			p.issueLocked(w, *d.user, "")
		}

	case grantTokenExchange:
		idJAG := form.Get("requested_token_type") == tokenTypeIDJAG
		if form.Get("subject_token") == "" || (!idJAG && form.Get("connector_id") == "") {
			oauthError(w, "invalid_request")
			return
		}
		if form.Get("requested_token_type") == tokenTypeIDJAG {
			p.issueIDJAGLocked(w, form)
			return
		}
		access := random()
		p.accessTokens[access] = User{Subject: "exchanged"}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":      access,
			"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
			"token_type":        "bearer",
			"expires_in":        3600,
		})

	default:
		oauthError(w, "unsupported_grant_type")
	}
}

// issueIDJAGLocked writes an ID-JAG. Callers hold p.mu.
func (p *Provider) issueIDJAGLocked(w http.ResponseWriter, form url.Values) {
	if form.Get("audience") == "" {
		oauthError(w, "invalid_request")
		return
	}
	claims := p.claims(User{Subject: "exchanged"})
	claims["aud"] = form.Get("audience")
	claims["client_id"] = ClientID
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      signTyped(signingKey(), "oauth-id-jag+jwt", claims),
		"issued_token_type": tokenTypeIDJAG,
		"token_type":        "N_A",
		"expires_in":        300,
	})
}

// issueLocked writes a full token set for the user. Callers hold p.mu.
func (p *Provider) issueLocked(w http.ResponseWriter, user User, nonce string) {
	access, refresh := random(), random()
	p.accessTokens[access] = user
	p.refreshTokens[refresh] = user

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
		"id_token":      p.IDToken(user, nonce),
		"token_type":    "bearer",
		"expires_in":    p.lifetime,
	})
}

func (p *Provider) deviceCode(w http.ResponseWriter, r *http.Request) {
	if !p.authenticated(r) {
		oauthError(w, "invalid_client")
		return
	}

	code, userCode := random(), strings.ToUpper(random()[:8])
	p.mu.Lock()
	p.devices[code] = &device{userCode: userCode}
	p.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":      code,
		"user_code":        userCode,
		"verification_uri": p.URL() + "/device",
		"expires_in":       600,
		"interval":         1,
	})
}

func (p *Provider) userInfo(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

	p.mu.Lock()
	user, ok := p.accessTokens[token]
	p.mu.Unlock()

	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sub": user.Subject, "name": user.Name, "email": user.Email})
}

func (p *Provider) introspect(w http.ResponseWriter, r *http.Request) {
	if !p.authenticated(r) {
		oauthError(w, "invalid_client")
		return
	}

	p.mu.Lock()
	user, ok := p.accessTokens[r.PostFormValue("token")]
	p.mu.Unlock()

	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"active": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": true, "sub": user.Subject})
}

// authenticated accepts the client's credentials from the header or the form.
func (p *Provider) authenticated(r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authenticatedLocked(r)
}

func (p *Provider) authenticatedLocked(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if p.public {
		return id == ClientID && !basic && !r.PostForm.Has("client_secret")
	}
	return id == ClientID && secret == ClientSecret
}

func verifierMatches(challenge, method, verifier string) bool {
	switch {
	case challenge == "":
		return verifier == ""
	case method == "plain":
		return verifier == challenge
	}
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:]) == challenge
}

func oauthError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func random() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
