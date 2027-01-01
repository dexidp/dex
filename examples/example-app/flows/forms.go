package flows

import (
	"net/http"

	"github.com/dexidp/dex/examples/example-app/web"
)

// scopeField offers the scopes the provider advertises, with the usual ones
// ticked — the same control the browser flows use, rather than a text box you
// have to know the spelling for.
func (s *Tester) scopeField(defaults ...string) web.Field {
	chosen := make(map[string]bool, len(defaults))
	for _, d := range defaults {
		chosen[d] = true
	}

	options := make([]web.Option, 0, len(s.scopesSupported))
	for _, scope := range s.scopesSupported {
		options = append(options, web.Option{Value: scope, Label: scope, Selected: chosen[scope]})
	}

	return web.Field{
		Name:    "scopes",
		Label:   "Scopes",
		Type:    "scopes",
		Wide:    true,
		Options: options,
		Hint:    "What the token should be good for. Add any the provider does not advertise.",
	}
}

// handleGrantForm serves the parameters for one direct grant.
func (s *Tester) handleGrantForm(w http.ResponseWriter, r *http.Request) {
	st := s.sessionState(r)

	var title string
	var data web.FormPageData
	switch r.PathValue("grant") {
	case "client-credentials":
		title = "Client credentials"
		data = web.FormPageData{
			Description: "A token for this application itself. There is no user in this flow, and so no ID token — what comes back says only which client it belongs to.",
			Action:      "/grant/client-credentials",
			Submit:      "Request token",
			Fields:      []web.Field{s.scopeField("openid")},
		}
	case "password":
		title = "Password"
		data = web.FormPageData{
			Description: "Exchanges a username and password for tokens directly.",
			Note:        "Deprecated. The password passes through this application instead of staying at the provider, which is the thing OAuth exists to avoid. dex allows it only when oauth2.passwordConnector names a connector.",
			Action:      "/grant/password",
			Submit:      "Request token",
			Fields: []web.Field{
				{Name: "username", Label: "Username", Type: "text", Placeholder: "user@example.com", Required: true},
				{Name: "password", Label: "Password", Type: "password", Required: true},
				s.scopeField("openid", "profile", "email", "offline_access"),
			},
		}
	case "token-exchange":
		title = "Token exchange"
		data = web.FormPageData{
			Description: "RFC 8693. Trades a token issued elsewhere for one issued by dex.",
			Note:        "dex requires connector_id, which is an extension to the RFC: the connector is what verifies the subject token, so it must be one that can.",
			Action:      "/grant/token-exchange",
			Submit:      "Exchange",
			Fields: []web.Field{
				{Name: "subject_token", Label: "Subject token", Type: "textarea", Required: true, Wide: true, Hint: "The token you are trading in."},
				{Name: "connector_id", Label: "Connector", Type: "text", Placeholder: "mock", Required: true, Hint: "Which connector verifies the subject token."},
				{
					Name: "subject_token_type", Label: "Subject token type", Type: "select",
					Options: []web.Option{
						{Value: tokenTypeAccess, Label: "Access token"},
						{Value: tokenTypeID, Label: "ID token"},
					},
				},
				{
					Name: "requested_token_type", Label: "Requested token type", Type: "select",
					Options: []web.Option{
						{Value: "", Label: "Default (access token)"},
						{Value: tokenTypeID, Label: "ID token"},
						{Value: tokenTypeAccess, Label: "Access token"},
					},
				},
				s.scopeField("openid"),
			},
		}
	case "refresh":
		value := ""
		if st.LastTokens != nil {
			value = st.LastTokens.RefreshToken
		}
		if value == "" && st.Token != nil {
			value = st.Token.RefreshToken
		}
		title = "Refresh"
		data = web.FormPageData{
			Description: "Redeems a refresh token for a new set of tokens. dex rotates the refresh token, so the one that comes back replaces the one you sent.",
			Action:      "/grant/refresh",
			Submit:      "Redeem",
			Fields: []web.Field{
				{Name: "refresh_token", Label: "Refresh token", Type: "textarea", Required: true, Wide: true, Value: value},
			},
		}
	default:
		http.NotFound(w, r)
		return
	}

	data.Page = page(navFlows, title)
	s.web.Render(w, "form", data)
}

// handleToolForm serves the parameters for one token tool.
func (s *Tester) handleToolForm(w http.ResponseWriter, r *http.Request) {
	st := s.sessionState(r)

	// Whatever this browser last got back is the likeliest thing to want to look
	// at, so it is filled in already — including from flows that sign nobody in.
	var accessToken, idToken, refreshToken string
	if st.LastTokens != nil {
		accessToken = st.LastTokens.AccessToken
		refreshToken = st.LastTokens.RefreshToken
		idToken = st.LastIDToken
	} else if st.Token != nil {
		accessToken = st.Token.AccessToken
		refreshToken = st.Token.RefreshToken
		idToken = st.IDToken
	}

	// Introspection takes any of the three, so the page offers whichever this
	// browser holds rather than filling in one and leaving the rest to a paste.
	held := []web.Option{}
	if accessToken != "" {
		held = append(held, web.Option{Value: accessToken, Label: "access token"})
	}
	if idToken != "" {
		held = append(held, web.Option{Value: idToken, Label: "ID token"})
	}
	if refreshToken != "" {
		held = append(held, web.Option{Value: refreshToken, Label: "refresh token"})
	}

	var title string
	var data web.FormPageData
	switch r.PathValue("tool") {
	case "introspect":
		title = "Introspection"
		data = web.FormPageData{
			Description: "Asks dex what it makes of a token — access, ID or refresh. This is the only way to learn that one has been revoked: a revoked token still has a valid signature.",
			Action:      "/tools/introspect",
			Submit:      "Introspect",
			Fields: []web.Field{
				{Name: "token", Label: "Token", Type: "textarea", Required: true, Wide: true, Value: accessToken, Options: held,
					Hint: "Any token dex issued."},
				{
					Name: "token_type_hint", Label: "Type hint", Type: "select",
					Hint: "Optional — dex works the type out from the token itself and only logs a mismatch.",
					Options: []web.Option{
						{Value: "", Label: "no hint"},
						{Value: "access_token", Label: "access_token"},
						{Value: "id_token", Label: "id_token"},
						{Value: "refresh_token", Label: "refresh_token"},
					},
				},
			},
		}
	case "verify":
		title = "Local verification"
		data = web.FormPageData{
			Description: "Checks the signature against the issuer's published keys and reads the claims, the way a resource server would. It says nothing about revocation.",
			Action:      "/tools/verify",
			Submit:      "Verify",
			Fields: []web.Field{
				{Name: "token", Label: "JWT", Type: "textarea", Required: true, Wide: true, Value: idToken},
			},
		}
	case "userinfo":
		title = "UserInfo"
		data = web.FormPageData{
			Description: "Calls the provider's UserInfo endpoint with an access token, which is how a client gets claims it did not ask to have in the ID token.",
			Action:      "/userinfo",
			Submit:      "Call UserInfo",
			Fields: []web.Field{
				{Name: "access_token", Label: "Access token", Type: "textarea", Required: true, Wide: true, Value: accessToken},
			},
		}
	default:
		http.NotFound(w, r)
		return
	}

	data.Page = page(navTools, title)
	s.web.Render(w, "form", data)
}
