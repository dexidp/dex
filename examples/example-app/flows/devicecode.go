package flows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
)

// deviceSupported reports whether the provider offers the device flow.
func (s *Tester) deviceSupported() bool {
	return s.provider.Endpoint().DeviceAuthURL != "" && s.supportsGrant(grantDeviceCode)
}

// handleDeviceForm serves the parameters of the device flow.
func (s *Tester) handleDeviceForm(w http.ResponseWriter, r *http.Request) {
	if !s.deviceSupported() {
		s.fail(w, r, failure{status: http.StatusBadRequest, what: "Device code", back: navCode, err: errors.New("the provider does not advertise the device authorization grant")})
		return
	}
	s.web.Render(w, "devicenew", DeviceFormPageData{
		Page:   s.page(r, navDevice, "Device code"),
		Scopes: scopeOptions(s.scopesSupported, nil),
	})
}

// handleDeviceStart requests a device code and starts polling for its token.
func (s *Tester) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	var reqBody struct {
		Scopes       []string `json:"scopes"`
		CrossClients []string `json:"cross_clients"`
	}

	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		http.Error(w, fmt.Sprintf("failed to parse request body: %v", err), http.StatusBadRequest)
		return
	}

	cfg := s.oauth2Config(buildScopes(reqBody.Scopes, reqBody.CrossClients))
	var opts []oauth2.AuthCodeOption
	if !s.public() {
		// Left to probe for the auth style, the library sends a refused poll
		// twice, which the provider answers with slow_down.
		cfg.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
		// dex authenticates the client on the device endpoint too, where the
		// library sends only client_id.
		opts = append(opts, oauth2.SetAuthURLParam("client_secret", s.clientSecret))
	}

	auth, err := cfg.DeviceAuth(oidc.ClientContext(r.Context(), s.http), opts...)
	if err != nil {
		status := http.StatusBadGateway
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) {
			status = refused.Response.StatusCode
		}
		http.Error(w, fmt.Sprintf("Device code request failed: %v", err), status)
		return
	}

	// RFC 8628 section 3.2: the interval defaults to 5 seconds.
	if auth.Interval <= 0 {
		auth.Interval = 5
	}
	if auth.Expiry.IsZero() {
		auth.Expiry = time.Now().Add(10 * time.Minute)
	}

	// The poll outlives this request, so it hangs off the server's context.
	ctx, cancel := context.WithDeadline(s.ctx, auth.Expiry)
	sess := s.session(w, r)
	sess.StartDevice(session.Device{
		DeviceCode:      auth.DeviceCode,
		UserCode:        auth.UserCode,
		VerificationURI: auth.VerificationURI,
		PollInterval:    int(auth.Interval),
	}, cancel)
	go s.pollDevice(ctx, cancel, sess, cfg, auth)

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// pollDevice waits for a device authorization to end and records the outcome on
// the session. ctx is cancelled when the session drops the authorization.
func (s *Tester) pollDevice(ctx context.Context, cancel context.CancelFunc, sess *session.Session, cfg *oauth2.Config, auth *oauth2.DeviceAuthResponse) {
	defer cancel()

	for {
		token, err := cfg.DeviceAccessToken(oidc.ClientContext(ctx, s.http), auth)

		// The library gives up on a network error; the authorization is still good.
		var network *url.Error
		if errors.As(err, &network) && ctx.Err() == nil {
			slog.Warn("polling for the device token", "err", err)
			continue
		}
		// Replaced or shutting down: nobody is waiting for the answer.
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}

		sess.FinishDevice(auth.DeviceCode, token, deviceError(ctx, err))
		return
	}
}

// deviceError describes why polling ended without a token.
func deviceError(ctx context.Context, err error) *session.DeviceError {
	var refused *oauth2.RetrieveError
	switch {
	case err == nil:
		return nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &session.DeviceError{Code: "expired_token", Description: "The device code has expired."}
	case errors.As(err, &refused):
		return &session.DeviceError{Code: refused.ErrorCode, Description: refused.ErrorDescription}
	default:
		return &session.DeviceError{Code: "server_error", Description: err.Error()}
	}
}

// handleDeviceStatus renders the device flow pending page with verification URL and user code.
func (s *Tester) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	device := s.sessionState(r).Device
	if device == nil {
		http.Redirect(w, r, navDevice, http.StatusSeeOther)
		return
	}

	s.web.Render(w, "device", DevicePageData{
		Page:            s.page(r, navDevice, "Device code"),
		UserCode:        device.UserCode,
		VerificationURI: device.VerificationURI,
		PollInterval:    device.PollInterval,
	})
}

// handleDevicePoll tells the page where the device authorization stands.
func (s *Tester) handleDevicePoll(w http.ResponseWriter, r *http.Request) {
	device := s.sessionState(r).Device
	switch {
	case device == nil:
		writeJSON(w, http.StatusGone, map[string]string{
			"error":             "no_device_flow",
			"error_description": "This browser has no device flow in progress",
		})
	case device.Err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":             device.Err.Code,
			"error_description": device.Err.Description,
		})
	case device.Token != nil:
		writeJSON(w, http.StatusOK, map[string]string{"status": "complete"})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
	}
}

// handleDeviceComplete signs this browser in with the token the device flow
// obtained and shows it.
func (s *Tester) handleDeviceComplete(w http.ResponseWriter, r *http.Request) {
	sess := s.existingSession(r)
	device := s.sessionState(r).Device
	if device == nil || device.Token == nil {
		s.fail(w, r, failure{status: http.StatusBadRequest, what: "Device code", back: navDevice, err: errors.New("no token available: the device flow has not completed")})
		return
	}

	token := device.Token
	rawIDToken, _ := token.Extra("id_token").(string)
	if claims, raw, err := s.claimsFromToken(r.Context(), token); err == nil {
		sess.SignIn(claims, token, raw)
		s.sessions.Rotate(w, sess, s.secureCookies())
	}

	sess.RememberTokens(fromOAuth2("Device code", token, rawIDToken))
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client has gone if this fails
}
