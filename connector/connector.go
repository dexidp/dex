// Package connector defines interfaces for federated identity strategies.
package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"golang.org/x/oauth2"
)

// UserNotInRequiredGroupsError is returned by a connector when a user
// successfully authenticates but is not a member of any of the required groups.
// The server will respond with HTTP 403 Forbidden instead of 500.
type UserNotInRequiredGroupsError struct {
	UserID string
	Groups []string
}

func (e *UserNotInRequiredGroupsError) Error() string {
	return fmt.Sprintf("user %q is not in any of the required groups %v", e.UserID, e.Groups)
}

// UpstreamLogoutStatusError is returned by HandleLogoutCallbackWithState when the
// upstream provider's response passed every check the connector makes (signature
// included, unless the connector is configured to skip it) but reports that the
// logout failed.
// Unlike any other error of that method, it says nothing against the response
// itself, so the server logs it and still ends the local session.
type UpstreamLogoutStatusError struct {
	// Status is the status code the provider reported.
	Status string
	// Message is the provider's status message, if any.
	Message string
}

func (e *UpstreamLogoutStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("upstream logout failed with status %q: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("upstream logout failed with status %q", e.Status)
}

// UpstreamUnavailableError is returned by a connector when it cannot reach
// its upstream identity provider or the provider cannot answer — for example
// when fetching the issuer's signing keys fails, when the provider's token
// endpoint answers 5xx, or when the provider reports server_error or
// temporarily_unavailable on the callback. Login, refresh and token exchange
// can all return it.
// It says nothing about whether the credentials being checked are valid. A
// token that does not verify can also cause it while the keys are unreachable,
// because the connector fetches the keys again for a key ID it doesn't know.
type UpstreamUnavailableError struct {
	Err error
}

func (e *UpstreamUnavailableError) Error() string {
	return fmt.Sprintf("upstream identity provider unavailable: %v", e.Err)
}

func (e *UpstreamUnavailableError) Unwrap() error {
	return e.Err
}

// ErrUserRevoked is returned by a RefreshConnector when the upstream reports
// that the user was deleted or disabled. The refresh grant answers it with
// invalid_grant, so the client starts a new login instead of retrying.
var ErrUserRevoked = errors.New("user was deleted or disabled upstream")

// ErrNoRefreshToken is returned by a RefreshConnector when the user's upstream
// session cannot be renewed because the upstream never issued a refresh token,
// for example because the connector does not request the offline_access scope.
// The refresh grant answers it with invalid_grant, like ErrUserRevoked, because
// only a new login helps.
var ErrNoRefreshToken = errors.New("upstream issued no refresh token")

// CheckRefreshable returns ErrNoRefreshToken when the stored upstream token has
// expired and has no refresh token to renew it with. golang.org/x/oauth2 fails
// for such a token too, but with an error that callers cannot recognize.
func CheckRefreshable(tok *oauth2.Token) error {
	if !tok.Valid() && tok.RefreshToken == "" {
		return ErrNoRefreshToken
	}
	return nil
}

// OAuth2Error is an error an OAuth2-style provider returned during the
// callback flow: the RFC 6749 error code with the provider's description.
// The callback renders it as a 500 unless a more specific type applies.
type OAuth2Error struct {
	// Code is the provider's error parameter, for example access_denied or
	// invalid_grant.
	Code string
	// Description is the provider's error_description, if any.
	Description string
}

func (e *OAuth2Error) Error() string {
	if e.Description == "" {
		return e.Code
	}
	return e.Code + ": " + e.Description
}

// AccessDeniedError is returned by a CallbackConnector when the provider's
// authorization endpoint reports that the user denied the login — for
// example the user canceled the consent screen and the callback arrived
// with error=access_denied. The server answers 403 Forbidden.
type AccessDeniedError struct {
	// Description is the error_description the provider sent, if any.
	Description string
}

func (e *AccessDeniedError) Error() string {
	if e.Description == "" {
		return "access_denied"
	}
	return fmt.Sprintf("access_denied: %s", e.Description)
}

// InvalidGrantError is returned by a CallbackConnector when the provider's
// token endpoint rejects the authorization code as expired or already
// redeemed: RFC 6749's invalid_grant, or a provider-specific equivalent such
// as GitHub's bad_verification_code. The server answers 400 Bad Request —
// a callback URL only works once, so replaying it is not a server fault.
type InvalidGrantError struct {
	Err error
}

func (e *InvalidGrantError) Error() string {
	return fmt.Sprintf("authorization code rejected: %v", e.Err)
}

func (e *InvalidGrantError) Unwrap() error {
	return e.Err
}

// NoVerifiedEmailError is returned by a connector when the user
// authenticates but their account has no verified email address the
// connector accepts. Like UserNotInRequiredGroupsError, the account does not
// meet a connector requirement, so the server answers 403 Forbidden.
type NoVerifiedEmailError struct {
	UserID string
}

func (e *NoVerifiedEmailError) Error() string {
	if e.UserID == "" {
		return "user has no verified email address"
	}
	return fmt.Sprintf("user %q has no verified email address", e.UserID)
}

// CallbackError returns the error a CallbackConnector's HandleCallback
// returns for the error response the provider's authorization endpoint sent
// on the callback redirect (RFC 6749, section 4.1.2.1): access_denied
// becomes *AccessDeniedError, server_error and temporarily_unavailable
// become *UpstreamUnavailableError, and any other error code stays an
// *OAuth2Error.
func CallbackError(code, description string) error {
	switch code {
	case "access_denied":
		return &AccessDeniedError{Description: description}
	case "server_error", "temporarily_unavailable":
		return &UpstreamUnavailableError{Err: &OAuth2Error{Code: code, Description: description}}
	}
	return &OAuth2Error{Code: code, Description: description}
}

// ExchangeError returns the error a CallbackConnector's HandleCallback
// returns when (*oauth2.Config).Exchange fails, wrapped with
// "<name>: failed to get token". The exchange error is classified: the
// provider rejecting the authorization code (RFC 6749's invalid_grant, or a
// provider-specific equivalent such as GitHub's bad_verification_code)
// becomes *InvalidGrantError; the provider answering a 5xx or a
// server_error/temporarily_unavailable error, or the token endpoint being
// unreachable or timing out before it answers, becomes
// *UpstreamUnavailableError. Any other error, including a canceled request,
// is returned wrapped as-is and the server answers 500.
func ExchangeError(name string, err error) error {
	wrapped := fmt.Errorf("%s: failed to get token: %w", name, err)
	var retrieveErr *oauth2.RetrieveError
	var urlErr *url.Error
	switch {
	case errors.As(err, &retrieveErr):
		switch {
		case retrieveErr.ErrorCode == "invalid_grant" || retrieveErr.ErrorCode == "bad_verification_code":
			return &InvalidGrantError{Err: wrapped}
		case retrieveErr.ErrorCode == "server_error" || retrieveErr.ErrorCode == "temporarily_unavailable":
			return &UpstreamUnavailableError{Err: wrapped}
		case retrieveErr.Response != nil && retrieveErr.Response.StatusCode >= http.StatusInternalServerError:
			return &UpstreamUnavailableError{Err: wrapped}
		}
	case errors.As(err, &urlErr):
		// A transport failure means the token endpoint could not be reached;
		// a canceled request is the caller going away, not the provider.
		if !errors.Is(err, context.Canceled) {
			return &UpstreamUnavailableError{Err: wrapped}
		}
	}
	return wrapped
}

// Connector is a mechanism for federating login to a remote identity service.
//
// Implementations are expected to implement either the PasswordConnector or
// CallbackConnector interface.
type Connector interface{}

// Scopes represents additional data requested by the clients about the end user.
type Scopes struct {
	// The client has requested a refresh token from the server.
	OfflineAccess bool

	// The client has requested group information about the end user.
	Groups bool
}

// Identity represents the ID Token claims supported by the server.
type Identity struct {
	UserID            string
	Username          string
	PreferredUsername string
	Email             string
	EmailVerified     bool

	Groups []string

	// ConnectorData holds data used by the connector for subsequent requests after initial
	// authentication, such as access tokens for upstream provides.
	//
	// This data is never shared with end users, OAuth clients, or through the API.
	ConnectorData []byte
}

// PasswordConnector is an interface implemented by connectors which take a
// username and password.
// Prompt() is used to inform the handler what to display in the password
// template. If this returns an empty string, it'll default to "Username".
type PasswordConnector interface {
	Prompt() string
	Login(ctx context.Context, s Scopes, username, password string) (identity Identity, validPassword bool, err error)
}

// LoginRequest describes the login a client asked for. Its fields are not
// specific to an upstream identity provider: a connector passes on what its
// provider supports and ignores the rest.
type LoginRequest struct {
	// Scopes is the additional data the client requested about the end user.
	Scopes Scopes

	// CallbackURL is the URL the provider must redirect the user back to.
	CallbackURL string

	// State identifies the login. The provider must return it on the callback.
	State string

	// LoginHint is the OpenID Connect "login_hint" parameter of the client's
	// request: the identifier the end user is expected to sign in with, such as
	// an email address. The client sets it freely, so it is not validated.
	LoginHint string

	// Prompt is the validated OpenID Connect "prompt" parameter of the client's
	// request: values among "login", "consent" and "select_account", separated by
	// spaces. The server answers "none" itself and never passes it to a connector.
	Prompt string
}

// CallbackConnector is an interface implemented by connectors which use an OAuth
// style redirect flow to determine user information.
type CallbackConnector interface {
	// The initial URL to redirect the user to.
	//
	// OAuth2 implementations should request different scopes from the upstream
	// identity provider based on the scopes requested by the downstream client.
	// For example, if the downstream client requests a refresh token from the
	// server, the connector should also request a token from the provider.
	//
	// Many identity providers have arbitrary restrictions on refresh tokens. For
	// example Google only allows a single refresh token per client/user/scopes
	// combination, and won't return a refresh token even if offline access is
	// requested if one has already been issues. There's no good general answer
	// for these kind of restrictions, and may require this package to become more
	// aware of the global set of user/connector interactions.
	LoginURL(req LoginRequest) (string, []byte, error)

	// Handle the callback to the server and return an identity.
	HandleCallback(s Scopes, connData []byte, r *http.Request) (identity Identity, err error)
}

// SAMLConnector represents SAML connectors which implement the HTTP POST binding.
//
//	RelayState is handled by the server.
//
// See: https://docs.oasis-open.org/security/saml/v2.0/saml-bindings-2.0-os.pdf
// "3.5 HTTP POST Binding"
type SAMLConnector interface {
	// POSTData returns an encoded SAML request and SSO URL for the server to
	// render a POST form with.
	//
	// POSTData should encode the provided request ID in the returned serialized
	// SAML request.
	POSTData(s Scopes, requestID string) (ssoURL, samlRequest string, err error)

	// HandlePOST decodes, verifies, and maps attributes from the SAML response.
	// It passes the expected value of the "InResponseTo" response field, which
	// the connector must ensure matches the response value.
	//
	// See: https://www.oasis-open.org/committees/download.php/35711/sstc-saml-core-errata-2.0-wd-06-diff.pdf
	// "3.2.2 Complex Type StatusResponseType"
	HandlePOST(s Scopes, samlResponse, inResponseTo string) (identity Identity, err error)
}

// RefreshConnector is a connector that can update the client claims.
type RefreshConnector interface {
	// Refresh is called when a client attempts to claim a refresh token. The
	// connector should attempt to update the identity object to reflect any
	// changes since the token was last refreshed.
	//
	// Refresh is called outside of any storage transaction and may read storage.
	Refresh(ctx context.Context, s Scopes, identity Identity) (Identity, error)
}

type TokenIdentityConnector interface {
	TokenIdentity(ctx context.Context, subjectTokenType, subjectToken string) (Identity, error)
}

// LogoutCallbackConnector is a connector that can initiate upstream logout and
// optionally validate the upstream provider's logout response.
// Connectors that implement this interface support RP-Initiated Logout by
// returning a URL that Dex should redirect the user to in order to terminate
// the upstream session.
type LogoutCallbackConnector interface {
	// LogoutURL returns the upstream provider's logout URL.
	// postLogoutRedirectURI is the URL the upstream provider should redirect back to after logout.
	// Returns the upstream logout URL or empty string if upstream logout is not available.
	LogoutURL(ctx context.Context, postLogoutRedirectURI string) (string, error)

	// HandleLogoutCallback validates the upstream provider's logout response
	// received in the callback request. For example, SAML connectors should
	// verify the LogoutResponse signature and status code here.
	// Connectors that don't receive a structured response (e.g. OIDC) should
	// return nil.
	HandleLogoutCallback(ctx context.Context, r *http.Request) error
}

// StatefulLogoutCallbackConnector is an optional capability for connectors
// whose logout flow needs server-side correlation state to be carried from
// the outgoing logout request to the inbound logout response. The server
// persists the opaque state alongside the logout session and hands it back
// on the callback, allowing the connector to enforce one-shot, replay-proof
// checks (e.g. SAML's InResponseTo).
//
// Connectors that don't need correlation state should implement the simpler
// LogoutCallbackConnector instead. The server prefers this interface over
// LogoutCallbackConnector when both are implemented.
type StatefulLogoutCallbackConnector interface {
	// LogoutSessionData returns the part of the login's connector data
	// (Identity.ConnectorData) that LogoutURLWithState needs. The server keeps
	// only this in the browser session, so nothing else the connector holds for
	// the login, such as upstream tokens or claims, is copied there. Returning
	// nil means the session has nothing to log out of upstream.
	LogoutSessionData(connectorData []byte) ([]byte, error)

	// LogoutURLWithState returns the upstream provider's logout URL plus an
	// opaque connector-specific state to be persisted by the server and
	// passed back to HandleLogoutCallbackWithState. connectorData is the value
	// LogoutSessionData returned at login. Returning empty url means
	// upstream logout is not available; in that case state must be nil.
	LogoutURLWithState(ctx context.Context, connectorData []byte, postLogoutRedirectURI string) (logoutURL string, state []byte, err error)

	// HandleLogoutCallbackWithState validates the upstream provider's logout
	// response received in the callback request. state is the value returned
	// by the matching LogoutURLWithState call.
	//
	// Any error means the response cannot be trusted and the server keeps the
	// session. The exception is *UpstreamLogoutStatusError: it is returned only
	// for a response that passed every check the connector makes and reports a
	// failed logout, and the server ends the session anyway.
	HandleLogoutCallbackWithState(ctx context.Context, r *http.Request, state []byte) error
}

// LifecycleConnector is an optional interface for connectors that run
// background work (for example polling). The server starts and stops these
// connectors with the server's lifetime.
type LifecycleConnector interface {
	// Start begins any background work. A returned error means the connector
	// should be considered failed to open.
	Start(ctx context.Context) error
	// Close stops any background work started by Start.
	Close()
}
