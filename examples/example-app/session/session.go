// Package session keeps the example app's own state: who is signed in to this
// application, and what it is waiting for from the provider.
package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"maps"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// CookieName is the app's session cookie. It identifies the browser, not the
// user: a session exists from the first request, before anyone signs in, so
// that a login can be tied to the browser that started it.
const CookieName = "example_app_session"

// ttl is how long an idle session is kept. The app is a demo; the number only
// has to be long enough that nobody loses a session mid-experiment.
const ttl = 12 * time.Hour

// UserClaims holds basic user identity claims from an ID token.
type UserClaims struct {
	Subject           string `json:"sub"`
	Name              string `json:"name"`
	Email             string `json:"email"`
	PreferredUsername string `json:"preferred_username"`

	// SessionID is the "sid" claim: the provider's session this token was issued
	// under. The app keeps it so a back-channel logout token, which carries the
	// same value, can be matched to the browser it is about.
	SessionID string `json:"sid"`
}

// Param is one named parameter of a request or a response.
type Param struct {
	Name  string
	Value string
}

// PendingAuth is one authorization the app has started and not yet finished.
// Everything in it belongs to a single authorization request: reusing any of it
// across requests is what the state and PKCE parameters exist to prevent.
type PendingAuth struct {
	State        string
	Nonce        string
	CodeVerifier string
	// Silent marks a prompt=none request, whose failure is an answer ("no
	// session at the provider") rather than an error to show the user.
	Silent  bool
	Created time.Time

	// What was asked for, which decides how the answer is read.
	ResponseType    string
	ChallengeMethod string // PKCE; empty when no challenge was sent
	URL             string // the authorization URL

	Form url.Values // what the front page posted, to fill it in again on failure
}

// TokenResult is the token set one flow produced. A stored result is never
// modified.
type TokenResult struct {
	Grant           string // display name of the flow that produced it
	AccessToken     string
	IDToken         string
	RefreshToken    string
	TokenType       string
	IssuedTokenType string
	Expiry          time.Time
	Scope           string
	Raw             []byte // the token endpoint's JSON body, when the app saw it

	State string    // of the authorization request that produced it, if any
	At    time.Time // when the app was given it

	// What was sent and received on the way, for showing.
	AuthURL        string  // the authorization request
	FragmentParams []Param // the implicit or hybrid response
	TokenRequest   []Param // the token request, secrets abbreviated
}

// Device is a device authorization this browser started, and how it ended.
type Device struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	PollInterval    int

	// At most one of these is set once the authorization is over.
	Token *oauth2.Token
	Err   *DeviceError
}

// DeviceError is the OAuth error a device authorization ended with.
type DeviceError struct {
	Code        string
	Description string
}

// Session is one browser's state. Its data is read through State and changed
// through its methods, so requests for the same browser can run concurrently
// with each other and with a back-channel logout.
//
// Lock order: Store.mu, then Session.mu, never the reverse.
type Session struct {
	// refreshing is held while the sign-in's token is being refreshed, so that
	// one refresh token is redeemed once. It is taken before any other lock.
	refreshing sync.Mutex

	// mu guards id and the fields below it up to pending.
	mu sync.Mutex

	id string

	// generation counts sign-ins and sign-outs.
	generation uint64

	// claims and token are the result of the last completed sign-in.
	claims  *UserClaims
	token   *oauth2.Token
	idToken string

	// device is the device authorization in progress, if any, and stopDevice
	// cancels whatever is waiting for it.
	device     *Device
	stopDevice context.CancelFunc

	// last is what the last flow produced, sign-in or not, for the tools.
	last *TokenResult

	// ended says why the last sign-in ended, until the next one.
	ended string

	// logout is the notice of a back-channel logout that ended the last
	// sign-in, for a page that connects after it.
	logout *Notice

	// retry holds, by page, the forms to fill in again.
	retry map[string]*Retry

	// lastProviderCheck is when the app last confirmed with the provider that
	// the session there still exists. Without it the app would keep showing a
	// user who signed out of the provider in another tab.
	lastProviderCheck time.Time

	pending map[string]*PendingAuth

	// The fields below belong to the store and are guarded by Store.mu.

	// watchers are open SSE streams for this session, notified when a logout
	// token arrives for it.
	watchers []chan Notice
	expires  time.Time
}

// Retry is a form as it was submitted, without its secrets. A stored one is
// never modified.
type Retry struct {
	Path string // of the page that holds the form
	Form url.Values
	// Remembered forms have succeeded once, and the page shows them unasked.
	Remembered bool
}

// State is a copy of a session's data at one moment. Safe to read freely.
type State struct {
	Claims  *UserClaims   // nil when not signed in; treat as immutable
	Token   *oauth2.Token // treat as immutable
	IDToken string
	Device  *Device // a copy

	Last *TokenResult // treat as immutable

	// Generation identifies the sign-in, or the absence of one. SignIn and
	// SignOut change it; a refresh of the same sign-in does not.
	Generation uint64

	LastProviderCheck time.Time

	Ended string            // why the last sign-in ended
	Retry map[string]*Retry // by Path
}

// SignedIn reports whether the browser had completed a sign-in.
func (s State) SignedIn() bool { return s.Claims != nil }

// ID returns the session's current ID, which Rotate changes.
func (s *Session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.id
}

// State returns a snapshot of the session's data.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := State{
		Claims:            s.claims,
		Token:             s.token,
		IDToken:           s.idToken,
		Last:              s.last,
		LastProviderCheck: s.lastProviderCheck,
		Generation:        s.generation,
		Ended:             s.ended,
		Retry:             maps.Clone(s.retry),
	}
	if s.device != nil {
		d := *s.device
		st.Device = &d
	}
	return st
}

// SignIn records a completed sign-in. The claims and token must not be modified
// afterwards.
func (s *Session) SignIn(claims *UserClaims, token *oauth2.Token, rawIDToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.generation++
	s.ended = ""
	s.logout = nil
	s.setTokensLocked(claims, token, rawIDToken)
}

// setTokensLocked stores what a sign-in or a refresh returned. Callers hold s.mu.
func (s *Session) setTokensLocked(claims *UserClaims, token *oauth2.Token, rawIDToken string) {
	s.claims = claims
	s.token = token
	if rawIDToken != "" {
		s.idToken = rawIDToken
	}
	s.lastProviderCheck = time.Now()
}

// LockRefresh waits until no other request is refreshing this session's token,
// and returns the function that ends the caller's turn. Read State again after
// it returns: the previous holder may have done the work.
func (s *Session) LockRefresh() (unlock func()) {
	s.refreshing.Lock()
	return s.refreshing.Unlock
}

// ApplyRefresh stores the result of a refresh started at the given generation.
// It does nothing if the session has signed in or out since.
func (s *Session) ApplyRefresh(generation uint64, claims *UserClaims, token *oauth2.Token, rawIDToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.generation == generation {
		s.setTokensLocked(claims, token, rawIDToken)
	}
}

// SignOutGeneration signs out, unless the session has signed in or out since the
// given generation.
func (s *Session) SignOutGeneration(generation uint64, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.generation == generation {
		s.signOutLocked(reason)
	}
}

// Confirm records that the provider still knows this user, without touching the
// tokens the app is holding. A silent check asks for the scopes it needs to
// identify someone, not the ones the sign-in asked for, so the tokens it comes
// back with are narrower — overwriting with them loses the refresh token the
// original flow was given.
func (s *Session) Confirm(claims *UserClaims) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A logout may have landed while the check was in flight; claims alone must
	// not sign the browser back in.
	if claims != nil && s.claims != nil {
		s.claims = claims
	}
	s.lastProviderCheck = time.Now()
}

// SignOut drops what the app knows about the user and returns the last ID
// token, which RP-initiated logout sends back to the provider as a hint.
func (s *Session) SignOut(reason string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.signOutLocked(reason)
}

// signOutLocked clears the user from a session. Callers hold s.mu.
func (s *Session) signOutLocked(reason string) string {
	if s.claims != nil {
		s.ended = reason
	}
	idToken := s.idToken
	s.generation++
	s.claims = nil
	s.token = nil
	s.idToken = ""
	// The tools prefill from the last result, which would put a signed-out
	// user's tokens back on screen.
	s.last = nil
	s.retry = nil // it may hold their tokens
	s.logout = nil
	s.dropDeviceLocked()
	// lastProviderCheck deliberately survives: it records when the provider was
	// last asked, and signing out here does not make that answer any older.
	// Clearing it would send the next page load straight back into a check,
	// which is a redirect loop when the answer is "no session".
	return idToken
}

// NewPendingAuth returns an authorization with its own state, nonce and PKCE
// verifier, for the caller to describe and pass to StartAuth.
func NewPendingAuth(silent bool) *PendingAuth {
	return &PendingAuth{
		State:        randomString(),
		Nonce:        randomString(),
		CodeVerifier: oauth2.GenerateVerifier(),
		Silent:       silent,
		Created:      time.Now(),
	}
}

// StartAuth records an authorization the app is about to send the browser off
// to complete. p must not be modified afterwards.
func (s *Session) StartAuth(p *PendingAuth) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Anything still pending from a much earlier request was abandoned.
	for state, old := range s.pending {
		if time.Since(old.Created) > 10*time.Minute {
			delete(s.pending, state)
		}
	}
	s.pending[p.State] = p
}

// TakeAuth returns the pending authorization matching a callback's state
// parameter and forgets it, so a state cannot be replayed. A miss means the
// callback did not come from a request this browser started.
func (s *Session) TakeAuth(state string) (*PendingAuth, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.pending[state]
	if ok {
		delete(s.pending, state)
	}
	return p, ok
}

// RememberTokens keeps the result of the last flow so the tools can offer it
// and the token page can be reached again. The result must not be modified
// afterwards.
func (s *Session) RememberTokens(result *TokenResult) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result.At = time.Now()
	s.last = result
}

// SetRetry keeps a request's form so its page can be filled in again. A page
// that has been remembered stays so when a later request of it fails.
func (s *Session) SetRetry(r *Retry) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if old := s.retry[r.Path]; old != nil && old.Remembered {
		r.Remembered = true
	}
	if s.retry == nil {
		s.retry = make(map[string]*Retry)
	}
	s.retry[r.Path] = r
}

// ForgetRetry drops the form kept for a page.
func (s *Session) ForgetRetry(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.retry, path)
}

// ReplaceRefreshToken swaps the signed-in session's refresh token for its
// successor, if the one that was redeemed is the session's.
func (s *Session) ReplaceRefreshToken(redeemed, successor string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token == nil || redeemed == "" || successor == "" || s.token.RefreshToken != redeemed {
		return
	}
	token := *s.token // the stored token is shared with snapshots
	token.RefreshToken = successor
	s.token = &token
}

// StartDevice records a device authorization for this browser, replacing any
// earlier one. cancel is called when the session drops the authorization.
func (s *Session) StartDevice(d Device, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.dropDeviceLocked()
	s.device = &d
	s.stopDevice = cancel
}

// FinishDevice records how a device authorization ended. It does nothing if
// that authorization is no longer the session's current one.
func (s *Session) FinishDevice(deviceCode string, token *oauth2.Token, err *DeviceError) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.device == nil || s.device.DeviceCode != deviceCode {
		return
	}
	d := *s.device
	d.Token, d.Err = token, err
	s.device = &d
}

// dropDeviceLocked forgets the device authorization. Callers hold s.mu.
func (s *Session) dropDeviceLocked() {
	if s.stopDevice != nil {
		s.stopDevice()
	}
	s.device, s.stopDevice = nil, nil
}

// MarkChecked records that the provider was just asked about the session,
// whatever the answer, so a failing check cannot spin.
func (s *Session) MarkChecked() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastProviderCheck = time.Now()
}

// Store keeps sessions for the process. A demo app has no reason to persist
// them, but it does have a reason to keep them apart: one global session would
// mean every browser hitting this app shares one identity.
type Store struct {
	mu       sync.Mutex
	sessions map[string]*Session
}

// NewStore returns an empty in-memory store.
func NewStore() *Store {
	return &Store{sessions: make(map[string]*Session)}
}

// Lookup returns the session for this browser, or nil if the request carries no
// cookie for a live one.
func (st *Store) Lookup(r *http.Request) *Session {
	st.mu.Lock()
	defer st.mu.Unlock()

	st.sweepLocked()

	return st.lookupLocked(r)
}

// Ensure returns the session for this browser, creating one and setting the
// cookie if there is none.
func (st *Store) Ensure(w http.ResponseWriter, r *http.Request, secure bool) *Session {
	st.mu.Lock()
	defer st.mu.Unlock()

	st.sweepLocked()

	if s := st.lookupLocked(r); s != nil {
		return s
	}

	s := &Session{
		id:      randomString(),
		pending: make(map[string]*PendingAuth),
		expires: time.Now().Add(ttl),
	}
	st.sessions[s.id] = s

	setCookie(w, s.id, secure)

	return s
}

// lookupLocked finds the request's session and extends its life. Every change
// to a session starts with a lookup, so this is the only place that needs to.
func (st *Store) lookupLocked(r *http.Request) *Session {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return nil
	}
	s, ok := st.sessions[c.Value]
	if !ok {
		return nil
	}
	s.expires = time.Now().Add(ttl)
	return s
}

// Rotate moves the session to a fresh ID and sends the browser the matching
// cookie. The session itself, and everything on it, stays the same; the old ID
// stops resolving.
func (st *Store) Rotate(w http.ResponseWriter, s *Session, secure bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(st.sessions, s.id)
	s.id = randomString()
	st.sessions[s.id] = s

	setCookie(w, s.id, secure)
}

// setCookie hands the browser its session ID.
func setCookie(w http.ResponseWriter, id string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl.Seconds()),
	})
}

// Notice is what a browser watching its session is told when a logout token
// ends it. It travels to the page over SSE, which is the only way an application
// can show a back channel doing its job: a message that waits for the next page
// load proves nothing, since a page load is exactly when the app's own
// prompt=none check would have noticed anyway.
type Notice struct {
	At        time.Time `json:"at"`
	SessionID string    `json:"sid,omitempty"`
}

// Watch returns a channel carrying notices for one session, and a function that
// stops watching. Every open page gets its own. A session a back-channel logout
// has already ended gets the notice at once: the page may not have heard it.
func (st *Store) Watch(sessionID string) (<-chan Notice, func()) {
	st.mu.Lock()
	defer st.mu.Unlock()

	ch := make(chan Notice, 1)
	s, ok := st.sessions[sessionID]
	if ok {
		s.watchers = append(s.watchers, ch)
		s.mu.Lock()
		if s.logout != nil {
			ch <- *s.logout
		}
		s.mu.Unlock()
	}

	return ch, func() {
		st.mu.Lock()
		defer st.mu.Unlock()

		// The session is held by pointer: its ID may have been rotated since.
		if s == nil {
			return
		}
		for i, w := range s.watchers {
			if w == ch {
				s.watchers = append(s.watchers[:i], s.watchers[i+1:]...)
				break
			}
		}
	}
}

// SignOutByBackchannel ends every session the provider's logout token is about
// and returns how many it ended. A token carrying a sid names one session, which
// is the precise case; matching on the subject alone is the fallback for a
// provider that sends only sub, and ends every session that user has here.
//
// Any page watching an ended session is told at once.
func (st *Store) SignOutByBackchannel(sid, subject string) int {
	st.mu.Lock()
	defer st.mu.Unlock()

	now := time.Now()
	matched := 0
	for _, s := range st.sessions {
		notice, ok := s.signOutMatching(sid, subject, now)
		if !ok {
			continue
		}
		matched++

		// Non-blocking: a page that has not drained its last notice is already
		// being told, and a wedged reader must not stall the logout.
		for _, w := range s.watchers {
			select {
			case w <- notice:
			default:
			}
		}
	}
	return matched
}

// signOutMatching signs the session out if a logout token naming sid and
// subject is about it, and returns the notice of it.
func (s *Session) signOutMatching(sid, subject string, now time.Time) (Notice, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.claims == nil {
		return Notice{}, false
	}

	switch {
	case sid != "" && s.claims.SessionID != "":
		if s.claims.SessionID != sid {
			return Notice{}, false
		}
	case subject != "":
		if s.claims.Subject != subject {
			return Notice{}, false
		}
	default:
		return Notice{}, false
	}

	// Read the sid before signing out, which drops the claims it lives on.
	ended := s.claims.SessionID
	reason := "dex sent a back-channel logout at " + time.Now().Format("15:04:05 MST")
	if ended != "" {
		reason += " for session " + ended
	}
	s.signOutLocked(reason)
	s.logout = &Notice{At: now, SessionID: ended}
	return *s.logout, true
}

// sweepLocked drops expired sessions. Called on the way in, which is often
// enough for a process that only serves a handful of browsers.
func (st *Store) sweepLocked() {
	now := time.Now()
	for id, s := range st.sessions {
		if now.After(s.expires) {
			delete(st.sessions, id)
		}
	}
}

func randomString() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic("example-app: out of randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
