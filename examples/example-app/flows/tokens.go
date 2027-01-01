package flows

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/dexidp/dex/examples/example-app/session"
	"github.com/dexidp/dex/examples/example-app/web"
)

// TokenResult is the token set a flow produced. It lives in the session
// package, which remembers it.
type TokenResult = session.TokenResult

// parseTokenResponse reads a token endpoint's successful JSON response.
func parseTokenResponse(body []byte) (*TokenResult, error) {
	var resp struct {
		AccessToken     string `json:"access_token"`
		IDToken         string `json:"id_token"`
		RefreshToken    string `json:"refresh_token"`
		TokenType       string `json:"token_type"`
		IssuedTokenType string `json:"issued_token_type"`
		ExpiresIn       int64  `json:"expires_in"`
		Scope           string `json:"scope"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("token response is not JSON: %v", err)
	}
	if resp.AccessToken == "" {
		return nil, fmt.Errorf("token response has no access_token")
	}

	result := &TokenResult{
		AccessToken:     resp.AccessToken,
		IDToken:         resp.IDToken,
		RefreshToken:    resp.RefreshToken,
		TokenType:       resp.TokenType,
		IssuedTokenType: resp.IssuedTokenType,
		Scope:           resp.Scope,
		Raw:             body,
	}
	if resp.ExpiresIn > 0 {
		result.Expiry = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second)
	}
	return result, nil
}

// fromOAuth2 describes a token the oauth2 library obtained. rawIDToken is
// passed separately because a refreshed token need not carry a new one.
func fromOAuth2(grant string, token *oauth2.Token, rawIDToken string) *TokenResult {
	scope, _ := token.Extra("scope").(string)
	return &TokenResult{
		Grant:        grant,
		AccessToken:  token.AccessToken,
		IDToken:      rawIDToken,
		RefreshToken: token.RefreshToken,
		TokenType:    token.TokenType,
		Expiry:       token.Expiry,
		Scope:        scope,
	}
}

// toOAuth2 is a token result as the oauth2 library holds tokens.
func toOAuth2(result *TokenResult) *oauth2.Token {
	token := &oauth2.Token{
		AccessToken:  result.AccessToken,
		TokenType:    result.TokenType,
		RefreshToken: result.RefreshToken,
		Expiry:       result.Expiry,
	}
	return token.WithExtra(map[string]any{"scope": result.Scope})
}

// heldTokens returns the tokens to prefill forms with: the last flow's result,
// else the sign-in's.
func heldTokens(st session.State) TokenResult {
	switch {
	case st.Last != nil:
		return *st.Last
	case st.Token != nil:
		return *fromOAuth2("", st.Token, st.IDToken)
	default:
		return TokenResult{}
	}
}

// heldIDToken is the ID token to offer the user: the sign-in's, else the last
// flow's.
func heldIDToken(st session.State) string {
	if st.IDToken != "" {
		return st.IDToken
	}
	return heldTokens(st).IDToken
}

// renderTokens shows the result of a flow.
func (s *Tester) renderTokens(w http.ResponseWriter, r *http.Request, result *TokenResult) {
	data := TokenPageData{
		Page:        s.page(r, navTokens, "Tokens"),
		TokenResult: result,
	}
	if u, err := url.Parse(result.AuthURL); err == nil {
		data.AuthParams = sortedParams(u.Query())
	}
	if result.IDToken != "" {
		data.IDTokenJWTLink = jwtIOLink(result.IDToken)
		data.Claims, _ = decodeJWTClaims(result.IDToken)
	}
	if result.AccessToken != "" {
		data.AccessTokenJWTLink = jwtIOLink(result.AccessToken)
		if data.Claims == "" {
			// A grant without an ID token still says who the token is for, in
			// the access token itself.
			data.Claims, _ = decodeJWTClaims(result.AccessToken)
		}
	}
	// Token exchange says what it issued, and the header's "typ" says so too.
	if result.IssuedTokenType != "" {
		data.IssuedHeader, _ = decodeJWTPart(result.AccessToken, 0)
	}
	if !result.Expiry.IsZero() {
		data.ExpiresIn = time.Until(result.Expiry).Round(time.Second).String()
	}
	if len(result.Raw) > 0 {
		data.RawResponse = web.IndentJSON(result.Raw)
	}

	s.web.Render(w, "token", data)
}

// handleTokens shows the last tokens this browser was given.
func (s *Tester) handleTokens(w http.ResponseWriter, r *http.Request) {
	st := s.sessionState(r)
	if st.Last == nil {
		s.web.Render(w, "token", TokenPageData{Page: s.page(r, navTokens, "Tokens")})
		return
	}
	s.renderTokens(w, r, st.Last)
}

// decodeJWTClaims pretty-prints a JWT payload without verifying it: this is for
// looking at a token, and the verify tool is what says whether to believe it.
func decodeJWTClaims(token string) (string, bool) {
	return decodeJWTPart(token, 1)
}

// decodeJWTPart pretty-prints the header (0) or the payload (1) of a JWT.
func decodeJWTPart(token string, i int) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[i])
	if err != nil {
		return "", false
	}
	return web.IndentJSON(decoded), true
}

// jwtIOLink creates a jwt.io debugger URL for the given token.
func jwtIOLink(token string) string {
	return "https://jwt.io/#debugger-io?token=" + url.QueryEscape(token)
}
