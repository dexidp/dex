package authflow

import (
	"context"
	"crypto"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"

	conns "github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

// request.go parses and validates the OAuth2 /auth authorization request into a
// storage.AuthRequest, and defines the request-error surface (displayed vs
// redirected).

// displayedAuthErr is an error that should be displayed to the user as a web page.
// See RFC 6749 §4.1.2.1: an invalid client_id or redirect_uri is shown, not
// redirected.
type displayedAuthErr struct {
	Status      int
	Description string
}

func (err *displayedAuthErr) Error() string { return err.Description }

// newDisplayedErr builds a displayedAuthErr.
func newDisplayedErr(status int, format string, a ...interface{}) *displayedAuthErr {
	return &displayedAuthErr{status, fmt.Sprintf(format, a...)}
}

// redirectedAuthErr is an error reported back to the client by 302 redirect.
type redirectedAuthErr struct {
	State       string
	RedirectURI string
	Type        string
	Description string

	// Fragment returns the error in the fragment component instead of the query,
	// which is the default response mode of the implicit and hybrid flows.
	Fragment bool
}

// fragmentResponseMode reports whether responseTypes selects the implicit or
// hybrid flow, whose responses default to the fragment component. It is the same
// predicate writeResponse uses to place the successful response.
func fragmentResponseMode(responseTypes []string) bool {
	return slices.Contains(responseTypes, oauth2.ResponseTypeToken) ||
		slices.Contains(responseTypes, oauth2.ResponseTypeIDToken)
}

func (err *redirectedAuthErr) Error() string { return err.Description }

// Handler returns an http.Handler that redirects to the client with the error.
func (err *redirectedAuthErr) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := url.Values{}
		// "state" is returned only if the client sent one (RFC 6749 section 4.1.2.1).
		if err.State != "" {
			v.Add("state", err.State)
		}
		v.Add("error", err.Type)
		if err.Description != "" {
			v.Add("error_description", err.Description)
		}

		// Parse the redirect URI to ensure it's valid before redirecting.
		u, parseErr := url.Parse(err.RedirectURI)
		if parseErr != nil {
			http.Error(w, "Invalid redirect URI", http.StatusBadRequest)
			return
		}

		// The error is returned where the flow's successful response would have
		// gone: the fragment for the implicit and hybrid flows, the query for the
		// code flow (OIDC Core sections 3.1.2.6, 3.2.2.6 and 3.3.2.6).
		if err.Fragment {
			// u.Fragment holds the decoded form, so the encoded values go in
			// u.RawFragment to avoid percent-encoding them a second time.
			u.RawFragment = v.Encode()
			u.Fragment, _ = url.PathUnescape(u.RawFragment)
		} else {
			query := u.Query()
			for key, values := range v {
				for _, value := range values {
					query.Add(key, value)
				}
			}
			u.RawQuery = query.Encode()
		}

		http.Redirect(w, r, u.String(), http.StatusSeeOther)
	})
}

// redirectWithError redirects back to the client with an OAuth2 error response.
// Used for prompt=none when login or consent is required, and when the user
// declines on the consent screen.
func (h *Handler) redirectWithError(w http.ResponseWriter, r *http.Request, authReq *storage.AuthRequest, errType, description string) {
	err := &redirectedAuthErr{
		State:       authReq.State,
		RedirectURI: authReq.RedirectURI,
		Type:        errType,
		Description: description,
		Fragment:    fragmentResponseMode(authReq.ResponseTypes),
	}
	err.Handler().ServeHTTP(w, r)
}

func validateRedirectURI(client storage.Client, redirectURI string) bool {
	// Allow named RedirectURIs for both public and non-public clients.
	// This is required to make PKCE-enabled web apps work when configured as public clients.
	for _, uri := range client.RedirectURIs {
		if redirectURI == uri {
			return true
		}
	}
	// For non-public clients or when RedirectURIs is set, we allow only explicitly named RedirectURIs.
	if !client.Public || len(client.RedirectURIs) > 0 {
		return false
	}

	if redirectURI == oauth2.RedirectURIOOB || redirectURI == oauth2.DeviceCallbackURI {
		return true
	}

	// Verify the host is a loopback form ("http://localhost:(port)(path)" etc).
	u, err := url.Parse(redirectURI)
	if err != nil {
		return false
	}
	if u.Scheme != "http" {
		return false
	}
	return isHostLocal(u.Hostname())
}

// isHostLocal reports whether host, without a port and without the square
// brackets of an IPv6 literal, is "localhost" or a loopback IP address.
func isHostLocal(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func validateConnectorID(connectors []storage.Connector, connectorID string) bool {
	for _, c := range connectors {
		if c.ID == connectorID {
			return true
		}
	}
	return false
}

// sessionMatchesHint checks whether the session's user identity matches the
// subject from an id_token_hint by encoding the session's (userID, connectorID)
// via GenSubject and doing a string comparison.
func sessionMatchesHint(session *storage.AuthSession, hintSubject string) bool {
	if session == nil {
		return false
	}
	encoded, err := tokens.GenSubject(session.UserID, session.ConnectorID)
	if err != nil {
		return false
	}
	return encoded == hintSubject
}

// PKCEConfig holds PKCE (Proof Key for Code Exchange) settings.
type PKCEConfig struct {
	// If true, PKCE is required for all authorization code flows.
	Enforce bool
	// Supported code challenge methods. Defaults to ["S256", "plain"].
	CodeChallengeMethodsSupported []string
}

// ValidateIDTokenHint verifies the signature and issuer of an id_token_hint.
// Expired tokens are accepted per OIDC Core 1.0 §3.1.2.1. It returns the verified
// token so callers can extract Subject, Audience, etc.
func (h *Handler) validateIDTokenHint(ctx context.Context, hint string) (*oidc.IDToken, error) {
	verifier := oidc.NewVerifier(h.IssuerURL.String(), &signer.KeySet{Signer: h.Signer}, &oidc.Config{
		SupportedSigningAlgs: signer.SupportedSigningAlgs(),
		SkipExpiryCheck:      true,
		// SkipClientIDCheck is set because the hint may originate from any client that
		// Dex issued a token to — the caller does not know the expected audience in advance.
		// The signature verification via signer.KeySet already guarantees the token was
		// issued by this server. Dex does the client id check later during session validation.
		SkipClientIDCheck: true,
	})
	return verifier.Verify(ctx, hint)
}

// Parse parses the initial request from the OAuth2 client. It returns the auth
// request, the raw subject from id_token_hint (empty if not provided), and any
// error (a *displayedAuthErr or *redirectedAuthErr).
func (h *Handler) parseAuthorizationRequest(r *http.Request) (*storage.AuthRequest, string, error) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		return nil, "", newDisplayedErr(http.StatusBadRequest, "Failed to parse request.")
	}
	q := r.Form
	// r.ParseForm already URL-decodes query values once; decoding redirect_uri a
	// second time created a normalization differential with the token endpoint.
	redirectURI := q.Get("redirect_uri")

	clientID := q.Get("client_id")
	state := q.Get("state")
	nonce := q.Get("nonce")
	connectorID := q.Get("connector_id")
	// Some clients, like the old go-oidc, provide extra whitespace. Tolerate this.
	scopes := strings.Fields(q.Get("scope"))
	responseTypes := strings.Fields(q.Get("response_type"))

	codeChallenge := q.Get("code_challenge")
	codeChallengeMethod := q.Get("code_challenge_method")

	if codeChallengeMethod == "" {
		codeChallengeMethod = oauth2.PKCEMethodPlain
	}

	client, err := h.Storage.GetClient(ctx, clientID)
	if err != nil {
		if err == storage.ErrNotFound {
			h.Logger.ErrorContext(ctx, "invalid client_id provided", "client_id", clientID)
			return nil, "", newDisplayedErr(http.StatusNotFound, "Invalid client_id.")
		}
		h.Logger.ErrorContext(ctx, "failed to get client", "err", err)
		return nil, "", newDisplayedErr(http.StatusInternalServerError, "Database error.")
	}

	validRedirect := validateRedirectURI(client, redirectURI)
	// The device flow sends its callback under the issuer path; public clients may allow it as the bare path.
	if !validRedirect && client.Public && redirectURI == h.IssuerURL.AbsPath(oauth2.DeviceCallbackURI) {
		validRedirect = validateRedirectURI(client, oauth2.DeviceCallbackURI)
	}
	if !validRedirect {
		h.Logger.ErrorContext(ctx, "unregistered redirect_uri", "redirect_uri", redirectURI, "client_id", clientID)
		return nil, "", newDisplayedErr(http.StatusBadRequest, "Unregistered redirect_uri.")
	}
	if redirectURI == oauth2.DeviceCallbackURI && client.Public {
		redirectURI = h.IssuerURL.AbsPath(oauth2.DeviceCallbackURI)
	}

	// From here on out, we want to redirect back to the client with an error.
	newredirectedAuthErr := func(typ, format string, a ...interface{}) *redirectedAuthErr {
		return &redirectedAuthErr{
			State:       state,
			RedirectURI: redirectURI,
			Type:        typ,
			Description: fmt.Sprintf(format, a...),
			Fragment:    fragmentResponseMode(responseTypes),
		}
	}

	if connectorID != "" {
		connectors, err := h.Storage.ListConnectors(ctx)
		if err != nil {
			h.Logger.ErrorContext(ctx, "failed to list connectors", "err", err)
			return nil, "", newredirectedAuthErr(oauth2.ServerError, "Unable to retrieve connectors")
		}
		if !validateConnectorID(connectors, connectorID) {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Invalid ConnectorID")
		}
		if !conns.ConnectorAllowed(client.AllowedConnectors, connectorID) {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Connector not allowed for this client")
		}
	}

	// dex doesn't support the request parameter and must return request_not_supported.
	// https://openid.net/specs/openid-connect-core-1_0.html#6.1
	if q.Get("request") != "" {
		return nil, "", newredirectedAuthErr(oauth2.RequestNotSupported, "Server does not support request parameter.")
	}

	// https://openid.net/specs/openid-connect-core-1_0.html#6.2
	if q.Get("request_uri") != "" {
		return nil, "", newredirectedAuthErr(oauth2.RequestURINotSupported, "Server does not support request_uri parameter.")
	}

	if codeChallenge != "" && !slices.Contains(h.PKCE.CodeChallengeMethodsSupported, codeChallengeMethod) {
		return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Unsupported PKCE challenge method (%q).", codeChallengeMethod)
	}

	// Enforce PKCE if configured.
	// https://datatracker.ietf.org/doc/html/draft-ietf-oauth-v2-1-12#section-4.1.1
	if h.PKCE.Enforce && codeChallenge == "" && redirectURI != h.IssuerURL.AbsPath(oauth2.DeviceCallbackURI) {
		return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "PKCE is required. The code_challenge parameter must be provided.")
	}

	if len(client.DefaultScopes) > 0 {
		seen := make(map[string]struct{})
		scopes = slices.DeleteFunc(append(scopes, client.DefaultScopes...), func(scope string) bool {
			_, duplicate := seen[scope]
			seen[scope] = struct{}{}
			return duplicate
		})
	}

	var (
		unrecognized  []string
		invalidScopes []string
	)
	hasOpenIDScope := false
	for _, scope := range scopes {
		switch scope {
		case oauth2.ScopeOpenID:
			hasOpenIDScope = true
		case oauth2.ScopeOfflineAccess, oauth2.ScopeEmail, oauth2.ScopeProfile, oauth2.ScopeGroups, oauth2.ScopeFederatedID:
		default:
			peerID, ok := tokens.ParseCrossClientScope(scope)
			if !ok {
				unrecognized = append(unrecognized, scope)
				continue
			}

			isTrusted, err := tokens.CrossClientTrusted(ctx, h.Storage, clientID, peerID)
			if err != nil {
				return nil, "", newredirectedAuthErr(oauth2.ServerError, "Internal server error.")
			}
			if !isTrusted {
				invalidScopes = append(invalidScopes, scope)
			}
		}
	}
	if !hasOpenIDScope {
		return nil, "", newredirectedAuthErr(oauth2.InvalidScope, `Missing required scope(s) ["openid"].`)
	}
	if len(unrecognized) > 0 {
		return nil, "", newredirectedAuthErr(oauth2.InvalidScope, "Unrecognized scope(s) %q", unrecognized)
	}
	if len(invalidScopes) > 0 {
		return nil, "", newredirectedAuthErr(oauth2.InvalidScope, "Client can't request scope(s) %q", invalidScopes)
	}

	var rt struct {
		code    bool
		idToken bool
		token   bool
	}

	for _, responseType := range responseTypes {
		switch responseType {
		case oauth2.ResponseTypeCode:
			rt.code = true
		case oauth2.ResponseTypeIDToken:
			rt.idToken = true
		case oauth2.ResponseTypeToken:
			rt.token = true
		default:
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Invalid response type %q", responseType)
		}

		if !h.SupportedResponseTypes[responseType] {
			return nil, "", newredirectedAuthErr(oauth2.UnsupportedResponseType, "Unsupported response type %q", responseType)
		}
	}

	if len(responseTypes) == 0 {
		return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "No response_type provided")
	}
	if !oauth2.GrantTypesAllowed(client.GrantTypes, oauth2.AuthorizationGrantTypes(h.IssuerURL.IsDeviceCallback(redirectURI), responseTypes)) {
		return nil, "", newredirectedAuthErr(oauth2.UnauthorizedClient, "Grant type is not allowed for this client.")
	}
	if !client.AllowsGrantType(oauth2.GrantTypeRefreshToken) {
		scopes = slices.DeleteFunc(scopes, func(scope string) bool { return scope == oauth2.ScopeOfflineAccess })
	}

	if rt.token && !rt.code && !rt.idToken {
		// "token" can't be provided on its own.
		// https://openid.net/specs/openid-connect-core-1_0.html#Authentication
		return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Response type 'token' must be provided with type 'id_token' and/or 'code'")
	}
	if !rt.code {
		// Either "id_token token" or "id_token" implies the implicit flow, which
		// requires a nonce value.
		// https://openid.net/specs/openid-connect-core-1_0.html#ImplicitAuthRequest
		if nonce == "" {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Response type 'token' requires a 'nonce' value.")
		}
	}
	if rt.token {
		if redirectURI == oauth2.RedirectURIOOB {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Cannot use response type 'token' with redirect_uri '%s'.", oauth2.RedirectURIOOB)
		}
	}

	prompt, err := oauth2.ParsePrompt(q.Get("prompt"))
	if err != nil {
		return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Invalid prompt parameter: %v", err)
	}

	// Parse max_age: -1 means not specified.
	maxAge := -1
	if maxAgeStr := q.Get("max_age"); maxAgeStr != "" {
		v, err := strconv.Atoi(maxAgeStr)
		if err != nil || v < 0 {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Invalid max_age value %q", maxAgeStr)
		}
		maxAge = v
	}

	// OIDC prompt=consent implies force approval.
	forceApproval := q.Get("approval_prompt") == "force" || prompt.Consent()

	// Validate id_token_hint if provided (OIDC Core 1.0 §3.1.2.1).
	var idTokenHintSubject string
	if hint := q.Get("id_token_hint"); hint != "" {
		idToken, err := h.validateIDTokenHint(ctx, hint)
		if err != nil {
			return nil, "", newredirectedAuthErr(oauth2.InvalidRequest, "Invalid id_token_hint.")
		}
		idTokenHintSubject = idToken.Subject
	}

	return &storage.AuthRequest{
		ID:                  storage.NewID(),
		ClientID:            client.ID,
		State:               state,
		Nonce:               nonce,
		ForceApprovalPrompt: forceApproval,
		Prompt:              prompt.String(),
		MaxAge:              maxAge,
		Scopes:              scopes,
		RedirectURI:         redirectURI,
		ResponseTypes:       responseTypes,
		ConnectorID:         connectorID,
		PKCE: storage.PKCE{
			CodeChallenge:       codeChallenge,
			CodeChallengeMethod: codeChallengeMethod,
		},
		HMACKey: storage.NewHMACKey(crypto.SHA256),
	}, idTokenHintSubject, nil
}
