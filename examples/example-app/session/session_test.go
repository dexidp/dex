package session

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// request returns the session a browser holding the given cookie gets, and the
// cookie it is sent, if any.
func request(st *Store, cookie *http.Cookie) (*Session, *http.Cookie) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()

	s := st.FromRequest(w, r, false)
	for _, c := range w.Result().Cookies() {
		return s, c
	}
	return s, nil
}

func TestRotate(t *testing.T) {
	st := NewStore()
	sess, oldCookie := request(st, nil)
	pending := st.StartAuth(sess, false)

	w := httptest.NewRecorder()
	st.Rotate(w, sess, true)

	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	newCookie := cookies[0]
	if newCookie.Value == oldCookie.Value || newCookie.Value != sess.ID {
		t.Fatalf("cookie %q, old %q, session ID %q", newCookie.Value, oldCookie.Value, sess.ID)
	}
	if !newCookie.Secure || !newCookie.HttpOnly {
		t.Errorf("cookie lost its attributes: %v", newCookie)
	}

	if got, _ := request(st, oldCookie); got == sess {
		t.Error("old cookie still resolves to the session")
	}
	if got, _ := request(st, newCookie); got != sess {
		t.Error("new cookie does not resolve to the session")
	}
	if _, ok := st.TakeAuth(sess, pending.State); !ok {
		t.Error("pending authorization was lost")
	}
}

func TestStopWatchingAfterRotate(t *testing.T) {
	st := NewStore()
	sess, _ := request(st, nil)

	_, stop := st.Watch(sess.ID)
	st.Rotate(httptest.NewRecorder(), sess, false)
	stop()

	if n := len(sess.watchers); n != 0 {
		t.Errorf("%d watchers left after stop", n)
	}
}
