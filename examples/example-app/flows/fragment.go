package flows

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/dexidp/dex/examples/example-app/session"
)

// callbackPath is where the provider sends the browser back to.
func (s *Tester) callbackPath() string {
	if u, err := url.Parse(s.redirectURI); err == nil && u.Path != "" {
		return u.Path
	}
	return "/callback"
}

// fragmentPath is where the callback page posts the fragment's parameters.
func (s *Tester) fragmentPath() string { return path.Join(s.callbackPath(), "fragment") }

// handleFragment finishes an implicit or hybrid authorization. The parameters
// arrive from the URL fragment, posted by the callback page.
func (s *Tester) handleFragment(w http.ResponseWriter, r *http.Request) {
	failed := failure{status: http.StatusBadRequest, what: "Authorization response", back: navCode}
	if err := r.ParseForm(); err != nil {
		failed.err = fmt.Errorf("failed to parse form: %v", err)
		s.fail(w, r, failed)
		return
	}

	sess, pending, ok := s.takeAuth(w, r, r.PostForm.Get("state"))
	if !ok {
		return
	}
	failed.authURL, failed.form = pending.URL, pending.Form
	if pending.Silent || !inFragment(pending.ResponseType) {
		failed.form = nil
		failed.err = errors.New("this authorization request is not answered in the fragment")
		s.fail(w, r, failed)
		return
	}
	if errMsg := r.PostForm.Get("error"); errMsg != "" {
		failed.err = &tokenError{code: errMsg, description: r.PostForm.Get("error_description")}
		s.fail(w, r, failed)
		return
	}

	result, claims, err := s.readFragment(r.Context(), r.PostForm, pending)
	if err != nil {
		failed.err = err
		s.fail(w, r, failed)
		return
	}
	// Without a verified ID token nobody is known to have signed in.
	if claims != nil {
		s.signIn(w, sess, claims, result)
	}
	result.State = pending.State
	sess.RememberTokens(result)
	rememberLogin(sess, pending.Form)
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}

// readFragment checks the fragment's parameters against the request, and
// redeems the code if one was asked for. The claims are nil when no ID token
// was obtained.
func (s *Tester) readFragment(ctx context.Context, form url.Values, pending *session.PendingAuth) (*TokenResult, *session.UserClaims, error) {
	responseType := pending.ResponseType
	for word, param := range map[string]string{"code": "code", "id_token": "id_token", "token": "access_token"} {
		if asks(responseType, word) && form.Get(param) == "" {
			return nil, nil, fmt.Errorf("the response has no %s", param)
		}
	}

	result := &TokenResult{}
	var claims *session.UserClaims
	var subject string
	if asks(responseType, "token") {
		result.AccessToken = form.Get("access_token")
		result.TokenType = form.Get("token_type")
		if seconds, err := strconv.Atoi(form.Get("expires_in")); err == nil {
			result.Expiry = time.Now().Add(time.Duration(seconds) * time.Second)
		}
	}
	if asks(responseType, "id_token") {
		result.IDToken = form.Get("id_token")
		idToken, verified, err := s.verifyIDToken(ctx, result.IDToken, pending.Nonce)
		if err != nil {
			return nil, nil, err
		}
		// at_hash binds the access token to the ID token it came with.
		if result.AccessToken != "" {
			if err := idToken.VerifyAccessToken(result.AccessToken); err != nil {
				return nil, nil, fmt.Errorf("access token does not match the ID token: %v", err)
			}
		}
		claims, subject = verified, idToken.Subject
		if result.Expiry.IsZero() {
			result.Expiry = idToken.Expiry
		}
	}

	grant := "Implicit"
	if asks(responseType, responseTypeCode) {
		grant = "Hybrid"
		exchanged, verified, err := s.exchange(ctx, form.Get("code"), pending)
		if err != nil {
			return nil, nil, err
		}
		if subject != "" && verified.Subject != subject {
			return nil, nil, errors.New("the two ID tokens name different subjects")
		}
		result, claims = exchanged, verified
	}

	result.Grant = grant + " (" + responseType + ")"
	result.AuthURL = pending.URL
	result.FragmentParams = sortedParams(form)
	return result, claims, nil
}
