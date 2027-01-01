package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/server/discovery"
	"github.com/dexidp/dex/server/grants"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

const (
	idJAGClientSecret             = "secret_1"
	idJAGAudience                 = "https://chat.example/"
	idJAGClientID                 = "client_1"
	idJAGConnectorID              = "mock"
	idJAGUserID                   = "0-385-28089-0"
	idJAGUserEmail                = "kilgore@kilgore.trout"
	idJAGEmailScope               = "email"
	idJAGReadScope                = "chat.read"
	idJAGSessionBoundClientID     = "bound"
	idJAGOtherClientID            = "other_client"
	idJAGOpenIDScope              = "openid"
	idJAGSessionBoundClientSecret = "secret"
)

func newIDJAGTestServer(t *testing.T, policies map[string]grants.IDJAGPolicy, updateConfig func(c *Config)) (*httptest.Server, *Server) {
	t.Helper()
	ctx := t.Context()
	return newTestServer(t, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: idJAGClientID, Secret: idJAGClientSecret, TrustedPeers: []string{idJAGOtherClientID}}))
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: "public_client", Public: true}))
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: "public_client_with_secret", Public: true, Secret: "secret_2"}))
		c.IDJAG = &grants.IDJAGConfig{Policies: policies}
		if updateConfig != nil {
			updateConfig(c)
		}
	})
}

// signSubjectToken mints an ID token the way dex does after a login through connID.
func signSubjectToken(t *testing.T, s *Server, clientID, connID string, emailVerified bool, scopes ...string) string {
	t.Helper()
	token, _, err := s.issuer.SignIDToken(t.Context(), tokens.Authorization{
		Client: storage.Client{ID: clientID},
		Claims: storage.Claims{
			UserID:        idJAGUserID,
			Email:         idJAGUserEmail,
			EmailVerified: emailVerified,
		},
		Scopes:      append([]string{idJAGOpenIDScope, idJAGEmailScope}, scopes...),
		ConnectorID: connID,
	}, "", "")
	require.NoError(t, err)
	return token
}

func idJAGRequest(subjectToken string) url.Values {
	vals := url.Values{}
	vals.Set("grant_type", oauth2.GrantTypeTokenExchange)
	vals.Set("requested_token_type", oauth2.TokenTypeIDJAG)
	vals.Set("subject_token_type", oauth2.TokenTypeID)
	vals.Set("subject_token", subjectToken)
	vals.Set("connector_id", idJAGConnectorID)
	vals.Set("audience", idJAGAudience)
	vals.Set("client_id", idJAGClientID)
	vals.Set("client_secret", idJAGClientSecret)
	return vals
}

func postToken(t *testing.T, s *Server, httpServer *httptest.Server, vals url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, httpServer.URL+"/token", strings.NewReader(vals.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	s.ServeHTTP(rr, req)
	return rr
}

func TestTokenExchangeIDJAG(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{idJAGReadScope}}}},
	}, nil)
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	vals := idJAGRequest(subjectToken)
	vals.Set("resource", "https://chat.example/api")
	vals.Set("scope", idJAGReadScope)

	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.TokenTypeIDJAG, res.IssuedTokenType)
	require.Equal(t, "N_A", res.TokenType)
	require.Equal(t, 300, res.ExpiresIn)
	require.Empty(t, res.Scope, "scope is omitted when it equals the requested scope")

	jws, err := jose.ParseSignedCompact(res.AccessToken, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	require.Equal(t, "oauth-id-jag+jwt", jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType])
	payload, err := jws.Verify(&testKey.PublicKey)
	require.NoError(t, err)

	var claims tokens.IDJAGClaims
	require.NoError(t, json.Unmarshal(payload, &claims))
	require.Equal(t, httpServer.URL, claims.Issuer)
	require.Equal(t, jwtSubject(t, subjectToken), claims.Subject, "sub is the one in the subject token")
	require.Equal(t, idJAGAudience, claims.Audience)
	require.Equal(t, idJAGClientID, claims.ClientID)
	require.Equal(t, "https://chat.example/api", claims.Resource)
	require.Equal(t, idJAGReadScope, claims.Scope)
	require.Equal(t, idJAGUserEmail, claims.Email)
	require.True(t, claims.EmailVerified)
	require.Empty(t, claims.Groups, "groups are not listed for the audience")
	require.NotEmpty(t, claims.JWTID)
	require.Equal(t, int64(300), claims.Expiry-claims.IssuedAt)
}

func TestTokenExchangeIDJAGWithoutConnectorID(t *testing.T) {
	var logs bytes.Buffer
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(configuration *Config) {
		configuration.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	})
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	vals := idJAGRequest(subjectToken)
	vals.Del("connector_id")

	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
	require.Equal(t, "no-cache", rr.Header().Get("Pragma"))

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.TokenTypeIDJAG, res.IssuedTokenType)
	require.Equal(t, jwtSubject(t, subjectToken), decodeIDJAG(t, res.AccessToken).Subject)
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["msg"] == "ID-JAG issued" {
			require.Equal(t, idJAGConnectorID, entry["connector_id"])
			return
		}
	}
	t.Fatal("missing ID-JAG issuance log")
}

func TestTokenExchangeIDJAGWithoutConnectorIDConnectorGrantTypeNotAllowed(t *testing.T) {
	httpServer, server := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	require.NoError(t, server.storage.UpdateConnector(t.Context(), idJAGConnectorID, func(connector storage.Connector) (storage.Connector, error) {
		connector.GrantTypes = []string{oauth2.GrantTypeAuthorizationCode}
		return connector, nil
	}))
	server.connectors.Close(idJAGConnectorID)
	parameters := idJAGRequest(signSubjectToken(t, server, idJAGClientID, idJAGConnectorID, true))
	parameters.Del("connector_id")

	response := postToken(t, server, httpServer, parameters)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	var result struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Equal(t, oauth2.InvalidRequest, result.Error)
	require.Equal(t, "Requested connector does not support this grant type.", result.Description)
}

func TestTokenExchangeIDJAGWithoutConnectorIDConnectorNotAllowed(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		"client_2": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: "client_2", Secret: "secret_2", AllowedConnectors: []string{"disallowed-connector"}}))
	})
	defer httpServer.Close()

	vals := idJAGRequest(signSubjectToken(t, s, "client_2", idJAGConnectorID, true))
	vals.Del("connector_id")
	vals.Set("client_id", "client_2")
	vals.Set("client_secret", "secret_2")

	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	var res struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.InvalidGrant, res.Error)
}

// failOnceSigner fails the first lookup of the validation keys after failNext
// is set, like a storage that is briefly unavailable.
type failOnceSigner struct {
	signer.Signer
	failNext bool
}

func (s *failOnceSigner) ValidationKeys(ctx context.Context) ([]*jose.JSONWebKey, error) {
	if s.failNext {
		s.failNext = false
		return nil, errors.New("storage unavailable")
	}
	return s.Signer.ValidationKeys(ctx)
}

func TestTokenExchangeIDJAGWithoutConnectorIDVerifiesSubjectOnce(t *testing.T) {
	keys := &failOnceSigner{}
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		"client_2": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		keys.Signer = c.Signer
		c.Signer = keys
		require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: "client_2", Secret: "secret_2", AllowedConnectors: []string{"disallowed-connector"}}))
	})
	defer httpServer.Close()

	vals := idJAGRequest(signSubjectToken(t, s, "client_2", idJAGConnectorID, true))
	vals.Del("connector_id")
	vals.Set("client_id", "client_2")
	vals.Set("client_secret", "secret_2")

	keys.failNext = true
	rr := postToken(t, s, httpServer, vals)
	require.False(t, keys.failNext, "the subject token was not verified")
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	var res struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.InvalidRequest, res.Error)
}

func TestTokenExchangeIDJAGScopeReduced(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{idJAGReadScope}}}},
	}, nil)
	defer httpServer.Close()

	vals := idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true))
	vals.Set("scope", "chat.read chat.write chat.read")

	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, idJAGReadScope, res.Scope, "scope is required when it differs from the requested scope")
	require.Equal(t, idJAGReadScope, decodeIDJAG(t, res.AccessToken).Scope)
}

func TestTokenExchangeIDJAGAuthorizationDetails(t *testing.T) {
	for _, authorizationDetails := range []string{"", "{", "[]", `[{"type":"unknown"}]`} {
		t.Run(authorizationDetails, func(t *testing.T) {
			var logs bytes.Buffer
			httpServer, server := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
				"client_1": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
			}, func(configuration *Config) {
				configuration.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			})
			t.Cleanup(httpServer.Close)

			values := idJAGRequest(signSubjectToken(t, server, "client_1", "mock", true))
			values.Set("authorization_details", authorizationDetails)
			response := postToken(t, server, httpServer, values)
			require.Equal(t, http.StatusBadRequest, response.Code)
			var body map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.Equal(t, "invalid_authorization_details", body["error"])
			require.NotContains(t, body, "access_token")
			require.Contains(t, logs.String(), `"reason":"unsupported_authorization_details"`)
			require.NotContains(t, logs.String(), values.Get("subject_token"))
		})
	}
}

func TestTokenExchangeIDJAGES256(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		localConfig := signer.LocalConfig{KeysRotationPeriod: time.Hour.String(), Algorithm: jose.ES256}
		sig, err := localConfig.Open(t.Context(), c.Storage, time.Hour, time.Now, c.Logger)
		require.NoError(t, err)
		c.Signer = sig
	})
	defer httpServer.Close()

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	jws, err := jose.ParseSignedCompact(res.AccessToken, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	require.Equal(t, "oauth-id-jag+jwt", jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType])
}

func TestTokenExchangeIDJAGMetrics(t *testing.T) {
	var registry *prometheus.Registry
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{idJAGReadScope}}}},
	}, func(c *Config) {
		registry = c.PrometheusRegistry
	})
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	issued := idJAGRequest(subjectToken)
	issued.Set("scope", "chat.read chat.write")
	unknownAudience := idJAGRequest(subjectToken)
	unknownAudience.Set("audience", "https://unknown.example/")
	for _, vals := range []url.Values{issued, unknownAudience, idJAGRequest("foobar")} {
		vals.Del("connector_id")
		postToken(t, s, httpServer, vals)
	}

	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(`
# HELP dex_id_jag_policy_rejections_total Total number of ID-JAG policy rejections by reason.
# TYPE dex_id_jag_policy_rejections_total counter
dex_id_jag_policy_rejections_total{reason="unknown_audience"} 1
# HELP dex_id_jag_requests_total Total number of ID-JAG token exchange requests.
# TYPE dex_id_jag_requests_total counter
dex_id_jag_requests_total{result="denied"} 1
dex_id_jag_requests_total{result="issued"} 1
dex_id_jag_requests_total{result="rejected"} 1
# HELP dex_id_jag_scope_modifications_total Total number of ID-JAG requests where policy reduced the requested scopes.
# TYPE dex_id_jag_scope_modifications_total counter
dex_id_jag_scope_modifications_total 1
`), "dex_id_jag_requests_total", "dex_id_jag_policy_rejections_total", "dex_id_jag_scope_modifications_total"))
}

func TestTokenExchangeIDJAGUnverifiedEmail(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, false)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	claims := decodeIDJAG(t, res.AccessToken)
	require.Empty(t, claims.Email)
	require.False(t, claims.EmailVerified)
}

func TestTokenExchangeIDJAGAuthTime(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	authTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	subjectToken, _, err := s.issuer.SignIDToken(t.Context(), tokens.Authorization{
		Client:      storage.Client{ID: idJAGClientID},
		Claims:      storage.Claims{UserID: idJAGUserID},
		Scopes:      []string{idJAGOpenIDScope},
		ConnectorID: idJAGConnectorID,
		AuthTime:    authTime,
	}, "", "")
	require.NoError(t, err)

	rr := postToken(t, s, httpServer, idJAGRequest(subjectToken))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, authTime.Unix(), decodeIDJAG(t, res.AccessToken).AuthTime)

	rr = postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Zero(t, decodeIDJAG(t, res.AccessToken).AuthTime, "no auth_time in the subject token, none in the ID-JAG")
}

func TestTokenExchangeIDJAGAudienceClaims(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		"client_1": {
			Audiences: map[string]grants.IDJAGAudience{
				idJAGAudience:           {Claims: []string{"groups"}},
				"https://wiki.example/": {},
			},
		},
	}, nil)
	defer httpServer.Close()

	subjectToken, _, err := s.issuer.SignIDToken(t.Context(), tokens.Authorization{
		Client:      storage.Client{ID: "client_1"},
		Claims:      storage.Claims{UserID: "0-385-28089-0", Groups: []string{"authors", "readers"}},
		Scopes:      []string{"openid", "groups"},
		ConnectorID: "mock",
	}, "", "")
	require.NoError(t, err)

	for audience, want := range map[string][]string{
		idJAGAudience:           {"authors", "readers"},
		"https://wiki.example/": nil,
	} {
		vals := idJAGRequest(subjectToken)
		vals.Set("audience", audience)
		rr := postToken(t, s, httpServer, vals)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var res tokens.Response
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
		require.Equal(t, want, decodeIDJAG(t, res.AccessToken).Groups, audience)
	}

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, "client_1", "mock", true)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Empty(t, decodeIDJAG(t, res.AccessToken).Groups, "no groups in the subject token, none in the ID-JAG")
}

func TestTokenExchangeIDJAGAudienceClientID(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {
			Audiences: map[string]grants.IDJAGAudience{
				idJAGAudience:           {ClientID: "f53f191f9311af35"},
				"https://wiki.example/": {},
			},
		},
	}, nil)
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	for audience, want := range map[string]string{
		idJAGAudience:           "f53f191f9311af35",
		"https://wiki.example/": idJAGClientID,
	} {
		vals := idJAGRequest(subjectToken)
		vals.Set("audience", audience)
		rr := postToken(t, s, httpServer, vals)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var res tokens.Response
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
		require.Equal(t, want, decodeIDJAG(t, res.AccessToken).ClientID, audience)
	}
}

func TestTokenExchangeIDJAGAudienceScopes(t *testing.T) {
	const wikiAudience = "https://wiki.example/"
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {
			Audiences: map[string]grants.IDJAGAudience{
				idJAGAudience: {Scopes: []string{idJAGReadScope}},
				wikiAudience:  {Scopes: []string{"wiki.read"}},
			},
		},
	}, nil)
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	for audience, want := range map[string]string{
		idJAGAudience: idJAGReadScope,
		wikiAudience:  "wiki.read",
	} {
		vals := idJAGRequest(subjectToken)
		vals.Set("audience", audience)
		vals.Set("scope", "chat.read wiki.read")
		rr := postToken(t, s, httpServer, vals)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var res tokens.Response
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
		require.Equal(t, want, res.Scope, audience)
		require.Equal(t, want, decodeIDJAG(t, res.AccessToken).Scope, audience)
	}

	vals := idJAGRequest(subjectToken)
	vals.Set("audience", wikiAudience)
	vals.Set("scope", idJAGReadScope)
	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	var res struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.InvalidScope, res.Error)
}

func TestTokenExchangeIDJAGCustomExpiry(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		c.IDJAG.ValidFor = 10 * time.Minute
	})
	defer httpServer.Close()

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, 600, res.ExpiresIn)
}

func TestTokenExchangeIDJAGRejected(t *testing.T) {
	policies := map[string]grants.IDJAGPolicy{
		idJAGClientID:               {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{idJAGReadScope}}}},
		"public_client":             {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
		"public_client_with_secret": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
		idJAGOtherClientID:          {Audiences: map[string]grants.IDJAGAudience{"https://calendar.example/": {}}},
	}

	tests := []struct {
		name string
		// modify adjusts a valid request; subject is a valid subject token for client_1.
		modify    func(vals url.Values, subject func(clientID, connID string, scopes ...string) string)
		wantCode  int
		wantError string
	}{
		{
			name: "public client",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("client_id", "public_client")
				vals.Del("client_secret")
				vals.Set("subject_token", subject("public_client", idJAGConnectorID))
			},
			wantCode:  http.StatusUnauthorized,
			wantError: oauth2.InvalidClient,
		},
		{
			name: "public client with a secret",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("client_id", "public_client_with_secret")
				vals.Set("client_secret", "secret_2")
				vals.Set("subject_token", subject("public_client_with_secret", idJAGConnectorID))
			},
			wantCode:  http.StatusUnauthorized,
			wantError: oauth2.InvalidClient,
		},
		{
			name: "no connector_id, malformed subject_token",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Del("connector_id")
				vals.Set("subject_token", "foobar")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "no connector_id, subject_token issued without a connector",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Del("connector_id")
				vals.Set("subject_token", subject(idJAGClientID, ""))
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "subject_token issued without a connector",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("subject_token", subject(idJAGClientID, ""))
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name:      "missing audience",
			modify:    func(vals url.Values, _ func(string, string, ...string) string) { vals.Del("audience") },
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "more than one audience",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Add("audience", "https://calendar.example/")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "more than one resource",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Add("resource", "https://chat.example/a")
				vals.Add("resource", "https://chat.example/b")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name:      "relative resource",
			modify:    func(vals url.Values, _ func(string, string, ...string) string) { vals.Set("resource", "/api") },
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidTarget,
		},
		{
			name: "resource with a fragment",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Set("resource", "https://chat.example/api#x")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidTarget,
		},
		{
			name: "access token subject_token_type",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Set("subject_token_type", oauth2.TokenTypeAccess)
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name:      "malformed subject_token",
			modify:    func(vals url.Values, _ func(string, string, ...string) string) { vals.Set("subject_token", "foobar") },
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "subject_token issued to another client",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("subject_token", subject(idJAGOtherClientID, idJAGConnectorID))
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "subject_token issued to a client that has this one as a cross-client peer",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("subject_token", subject(idJAGOtherClientID, idJAGConnectorID, "audience:server:client_id:client_1"))
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "subject_token from another connector",
			modify: func(vals url.Values, subject func(string, string, ...string) string) {
				vals.Set("subject_token", subject(idJAGClientID, "other"))
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidRequest,
		},
		{
			name: "audience unknown to dex",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Set("audience", "https://unknown.example/")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidTarget,
		},
		{
			name: "audience not allowed for the client",
			modify: func(vals url.Values, _ func(string, string, ...string) string) {
				vals.Set("audience", "https://calendar.example/")
			},
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.AccessDenied,
		},
		{
			name:      "no requested scope allowed",
			modify:    func(vals url.Values, _ func(string, string, ...string) string) { vals.Set("scope", "chat.write") },
			wantCode:  http.StatusBadRequest,
			wantError: oauth2.InvalidScope,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpServer, s := newIDJAGTestServer(t, policies, nil)
			defer httpServer.Close()

			subject := func(clientID, connID string, scopes ...string) string {
				return signSubjectToken(t, s, clientID, connID, true, scopes...)
			}
			vals := idJAGRequest(subject(idJAGClientID, idJAGConnectorID))
			tc.modify(vals, subject)

			rr := postToken(t, s, httpServer, vals)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())

			var res struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
			require.Equal(t, tc.wantError, res.Error)

			vals.Del("connector_id")
			rr = postToken(t, s, httpServer, vals)
			require.Equal(t, tc.wantCode, rr.Code, rr.Body.String())
			require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
			require.Equal(t, tc.wantError, res.Error)
		})
	}
}

func TestTokenExchangeIDJAGClientWithoutPolicy(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGOtherClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), oauth2.AccessDenied)
}

func TestTokenExchangeIDJAGDisabled(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, nil, func(c *Config) {
		c.IDJAG = nil
	})
	defer httpServer.Close()

	rr := postToken(t, s, httpServer, idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)))
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "Invalid requested_token_type.")
}

func TestTokenExchangeIDJAGEnabledPlainExchange(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	vals := idJAGRequest("foobar")
	vals.Set("requested_token_type", oauth2.TokenTypeID)
	vals.Del("audience")

	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	require.Equal(t, oauth2.TokenTypeID, res.IssuedTokenType)
	require.Equal(t, "bearer", res.TokenType)

	jws, err := jose.ParseSignedCompact(res.AccessToken, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	require.NotContains(t, jws.Signatures[0].Protected.ExtraHeaders, jose.HeaderType)
}

func TestTokenExchangeIDJAGExpiredSubject(t *testing.T) {
	now := time.Now()
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		c.Now = func() time.Time { return now }
	})
	defer httpServer.Close()

	subjectToken := signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)
	now = now.Add(25 * time.Hour)

	parameters := idJAGRequest(subjectToken)
	parameters.Del("connector_id")
	response := postToken(t, s, httpServer, parameters)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), oauth2.InvalidRequest)
}

func TestDiscoveryIDJAG(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		httpServer, s := newTestServer(t, func(c *Config) {
			if enabled {
				c.IDJAG = &grants.IDJAGConfig{}
			}
		})
		defer httpServer.Close()

		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/.well-known/openid-configuration", nil))
		require.Equal(t, http.StatusOK, rr.Code)

		var res discovery.Document
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
		if enabled {
			require.Equal(t, []string{oauth2.TokenTypeIDJAG}, res.IdentityChainingTokenTypes)
		} else {
			require.Empty(t, res.IdentityChainingTokenTypes)
		}
	}
}

func decodeIDJAG(t *testing.T, token string) tokens.IDJAGClaims {
	t.Helper()
	jws, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	var claims tokens.IDJAGClaims
	require.NoError(t, json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &claims))
	return claims
}

func jwtSubject(t *testing.T, token string) string {
	t.Helper()
	jws, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)
	var claims struct {
		Subject string `json:"sub"`
	}
	require.NoError(t, json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &claims))
	return claims.Subject
}

// TestTokenExchangeIDJAGNotADexToken checks that tokens dex signs for other
// purposes are not accepted as an ID token, and that an ID-JAG is not accepted
// where dex verifies its own tokens.
func TestTokenExchangeIDJAGNotADexToken(t *testing.T) {
	var sig signer.Signer
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}, idJAGClientID: {}}},
	}, func(c *Config) {
		sig = c.Signer
	})
	defer httpServer.Close()

	vals := idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true))
	vals.Set("audience", idJAGClientID)
	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var res tokens.Response
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&res))
	idJAG := res.AccessToken

	rr = postToken(t, s, httpServer, idJAGRequest(idJAG))
	require.Equal(t, http.StatusBadRequest, rr.Code, "an ID-JAG is not a subject token: %s", rr.Body.String())

	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, httpServer.URL+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+idJAG)
	s.ServeHTTP(rr, req)
	require.NotEqual(t, http.StatusOK, rr.Code, "an ID-JAG is not an access token: %s", rr.Body.String())

	now := time.Now()
	logoutToken, err := json.Marshal(map[string]any{
		"iss":    httpServer.URL,
		"sub":    jwtSubject(t, signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true)),
		"aud":    idJAGClientID,
		"iat":    now.Unix(),
		"exp":    now.Add(time.Minute).Unix(),
		"jti":    "logout",
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}},
	})
	require.NoError(t, err)
	signed, err := sig.Sign(t.Context(), logoutToken)
	require.NoError(t, err)
	rr = postToken(t, s, httpServer, idJAGRequest(signed))
	require.Equal(t, http.StatusBadRequest, rr.Code, "a logout token is not a subject token: %s", rr.Body.String())
	for _, subjectToken := range []string{signed, idJAG} {
		values := exchangeValues("client_1", "", subjectToken, oauth2.TokenTypeID, false)
		values.Set("client_secret", "secret_1")
		response := postToken(t, s, httpServer, values)
		require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), oauth2.InvalidRequest)
	}
}

func TestTokenExchangeIDJAGEndedSession(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServerWithSessions(t, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: idJAGSessionBoundClientID, Secret: idJAGSessionBoundClientSecret, RefreshTokenLifetime: storage.RefreshTokenLifetimeSession}))
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: idJAGClientID, Secret: idJAGClientSecret}))
		c.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{
			idJAGSessionBoundClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
			idJAGClientID:             {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
		}}
	})
	defer httpServer.Close()

	for clientID, secret := range map[string]string{idJAGSessionBoundClientID: idJAGSessionBoundClientSecret, idJAGClientID: idJAGClientSecret} {
		subjectToken, _, err := s.issuer.SignIDToken(ctx, tokens.Authorization{
			Client:      storage.Client{ID: clientID},
			Claims:      storage.Claims{UserID: idJAGUserID},
			Scopes:      []string{idJAGOpenIDScope},
			ConnectorID: idJAGConnectorID,
			SessionID:   "ended-session",
		}, "", "")
		require.NoError(t, err)

		vals := idJAGRequest(subjectToken)
		vals.Set("client_id", clientID)
		vals.Set("client_secret", secret)
		rr := postToken(t, s, httpServer, vals)
		if clientID == idJAGSessionBoundClientID {
			require.Equal(t, http.StatusBadRequest, rr.Code, "the session of a session-bound client has ended: %s", rr.Body.String())
		} else {
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		}
	}
}

// With sessions disabled no session can end, so a subject token that carries a
// sid from before is still accepted.
func TestTokenExchangeIDJAGSessionsDisabled(t *testing.T) {
	ctx := t.Context()
	httpServer, s := newTestServer(t, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(ctx, storage.Client{ID: idJAGSessionBoundClientID, Secret: idJAGSessionBoundClientSecret, RefreshTokenLifetime: storage.RefreshTokenLifetimeSession}))
		c.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{
			idJAGSessionBoundClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
		}}
	})
	defer httpServer.Close()

	subjectToken, _, err := s.issuer.SignIDToken(ctx, tokens.Authorization{
		Client:      storage.Client{ID: idJAGSessionBoundClientID},
		Claims:      storage.Claims{UserID: idJAGUserID},
		Scopes:      []string{idJAGOpenIDScope},
		ConnectorID: idJAGConnectorID,
		SessionID:   "earlier-session",
	}, "", "")
	require.NoError(t, err)

	vals := idJAGRequest(subjectToken)
	vals.Set("client_id", idJAGSessionBoundClientID)
	vals.Set("client_secret", idJAGSessionBoundClientSecret)
	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

// TestTokenExchangeIDJAGLockedAccountDenied checks that an ID token issued
// before the account was locked cannot be exchanged for an ID-JAG.
func TestTokenExchangeIDJAGLockedAccountDenied(t *testing.T) {
	httpServer, s := newTestServerWithSessions(t, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: idJAGClientID, Secret: idJAGClientSecret}))
		c.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{
			idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
		}}
	})
	defer httpServer.Close()

	vals := idJAGRequest(signSubjectToken(t, s, idJAGClientID, idJAGConnectorID, true))
	createLockedIdentity(t, s, idJAGUserID, idJAGConnectorID)
	rr := postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusBadRequest, rr.Code, "locked account must not get an ID-JAG: %s", rr.Body.String())
	require.Contains(t, rr.Body.String(), oauth2.InvalidGrant)

	unlockIdentity(t, s, idJAGUserID, idJAGConnectorID)
	rr = postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusOK, rr.Code, "unlocked account should get an ID-JAG: %s", rr.Body.String())
}

// TestTokenExchangeIDJAGAccessTokenSubject checks that a dex access token, which
// carries ID token claims, is not accepted as the Identity Assertion
// (draft-ietf-oauth-identity-assertion-authz-grant-06 §4.3.3).
func TestTokenExchangeIDJAGAccessTokenSubject(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, nil)
	defer httpServer.Close()

	accessToken, _, err := s.issuer.SignAccessToken(t.Context(), tokens.Authorization{
		Client:      storage.Client{ID: idJAGClientID},
		Claims:      storage.Claims{UserID: idJAGUserID, Email: idJAGUserEmail, EmailVerified: true},
		Scopes:      []string{idJAGOpenIDScope, idJAGEmailScope},
		ConnectorID: idJAGConnectorID,
	})
	require.NoError(t, err)
	require.Equal(t, signer.TypeAccessToken, tokenTyp(t, accessToken))

	rr := postToken(t, s, httpServer, idJAGRequest(accessToken))
	require.Equal(t, http.StatusBadRequest, rr.Code, "an access token is not an Identity Assertion: %s", rr.Body.String())
}

// tokenTyp returns the typ header of a signed token, empty when it has none.
func tokenTyp(t *testing.T, token string) string {
	t.Helper()
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256, jose.ES256})
	require.NoError(t, err)
	typ, _ := jws.Signatures[0].Protected.ExtraHeaders[jose.HeaderType].(string)
	return typ
}

// TestTokenExchangeIDJAGOtherClientAccessToken checks that a client with an
// ID-JAG policy cannot exchange the untyped access token of a client without
// one, also when the policy client is among that token's audiences.
func TestTokenExchangeIDJAGOtherClientAccessToken(t *testing.T) {
	httpServer, s := newIDJAGTestServer(t, map[string]grants.IDJAGPolicy{
		idJAGClientID: {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}},
	}, func(c *Config) {
		require.NoError(t, c.Storage.CreateClient(t.Context(), storage.Client{ID: idJAGOtherClientID, Secret: "secret_3"}))
	})
	defer httpServer.Close()

	for name, scopes := range map[string][]string{
		"own audience only":             {idJAGOpenIDScope, idJAGEmailScope},
		"policy client among audiences": {idJAGOpenIDScope, idJAGEmailScope, "audience:server:client_id:client_1"},
	} {
		t.Run(name, func(t *testing.T) {
			accessToken, _, err := s.issuer.SignAccessToken(t.Context(), tokens.Authorization{
				Client:      storage.Client{ID: idJAGOtherClientID},
				Claims:      storage.Claims{UserID: idJAGUserID, Email: idJAGUserEmail, EmailVerified: true},
				Scopes:      scopes,
				ConnectorID: idJAGConnectorID,
			})
			require.NoError(t, err)
			require.Empty(t, tokenTyp(t, accessToken), "a client without an ID-JAG policy keeps untyped access tokens")

			rr := postToken(t, s, httpServer, idJAGRequest(accessToken))
			require.Equal(t, http.StatusBadRequest, rr.Code, "another client's access token is not an Identity Assertion: %s", rr.Body.String())
		})
	}
}

func TestTokenExchangeIDJAGDelegation(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, test := range []struct {
		name      string
		edit      func(url.Values, map[string]any, map[string]any, *Config)
		wantError string
	}{
		{name: "actor"},
		{name: "configured lifetime", edit: func(_ url.Values, subject, actor map[string]any, _ *Config) {
			subject["exp"] = now.Add(10 * time.Minute).Unix()
			actor["exp"] = float64(now.Add(20 * time.Minute).Unix())
		}},
		{name: "chain", edit: func(_ url.Values, subject, _ map[string]any, _ *Config) {
			subject["act"] = map[string]any{"iss": "https://prior.example", "sub": "prior"}
			subject["scope"] = "chat.read"
		}},
		{name: "missing actor type", edit: func(values url.Values, _, _ map[string]any, _ *Config) { values.Del("actor_token_type") }, wantError: oauth2.InvalidRequest},
		{name: "unsupported actor type", edit: func(values url.Values, _, _ map[string]any, _ *Config) {
			values.Set("actor_token_type", oauth2.TokenTypeAccess)
		}, wantError: oauth2.InvalidRequest},
		{name: "invalid actor", edit: func(_ url.Values, _, actor map[string]any, _ *Config) { clear(actor) }, wantError: oauth2.InvalidRequest},
		{name: "actor audience", edit: func(_ url.Values, _, actor map[string]any, _ *Config) { actor["aud"] = "other" }, wantError: oauth2.InvalidRequest},
		{name: "may act denied", edit: func(_ url.Values, subject, _ map[string]any, _ *Config) {
			subject["may_act"] = map[string]any{"sub": "other"}
		}, wantError: oauth2.InvalidRequest},
		{name: "may act allowed", edit: func(_ url.Values, subject, _ map[string]any, _ *Config) {
			subject["may_act"] = map[string]any{"sub": delegationActorSubject, "iss": delegationActorIssuer}
		}},
		{name: "actor cannot disappear", edit: func(values url.Values, subject, _ map[string]any, _ *Config) {
			dropActor(values)
			subject["act"] = map[string]any{"sub": "prior"}
		}, wantError: oauth2.InvalidRequest},
		{name: "may act without actor", edit: func(values url.Values, subject, _ map[string]any, _ *Config) {
			dropActor(values)
			subject["may_act"] = map[string]any{"sub": delegationActorSubject}
		}, wantError: oauth2.InvalidRequest},
		{name: "scope cannot widen", edit: func(_ url.Values, subject, _ map[string]any, _ *Config) {
			subject["act"] = map[string]any{"sub": "prior"}
			subject["scope"] = "chat.write"
		}, wantError: oauth2.InvalidScope},
		{name: "delegation disabled", edit: func(_ url.Values, _, _ map[string]any, config *Config) { config.TokenExchangeDelegation = nil }, wantError: oauth2.InvalidRequest},
		{name: "target denied", edit: func(values url.Values, _, _ map[string]any, _ *Config) {
			values.Set("audience", "https://unknown.example")
		}, wantError: oauth2.InvalidTarget},
		{name: "subject expiry", edit: func(_ url.Values, subject, _ map[string]any, _ *Config) { subject["exp"] = now.Add(time.Minute).Unix() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			subject := map[string]any{"aud": "gateway", "iat": now.Unix(), "exp": now.Add(4 * time.Minute).Unix()}
			actor := map[string]any{"iss": delegationActorIssuer, "sub": delegationActorSubject, "aud": "gateway", "exp": float64(now.Add(2 * time.Minute).Unix())}
			values := exchangeValues("gateway", "mock", "", oauth2.TokenTypeID, true)
			values.Set("requested_token_type", oauth2.TokenTypeIDJAG)
			values.Set("audience", idJAGAudience)
			values.Set("scope", "chat.read chat.write")
			var signing signer.Signer
			httpServer, server, _, actorConnector := delegationServer(t, now, func(config *Config) {
				signing = config.Signer
				config.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{"gateway": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{"chat.read"}}}}}}
				if test.edit != nil {
					test.edit(values, subject, actor, config)
				}
			})
			defer httpServer.Close()
			actorConnector.Claims = actor
			subject["iss"] = httpServer.URL
			subject["sub"] = jwtSubject(t, signSubjectToken(t, server, "gateway", "mock", true))
			payload, err := json.Marshal(subject)
			require.NoError(t, err)
			signed, err := signing.Sign(t.Context(), payload)
			require.NoError(t, err)
			values.Set("subject_token", signed)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/token", strings.NewReader(values.Encode()))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response, err := httpServer.Client().Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			if test.wantError != "" {
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				var failure struct {
					Error string `json:"error"`
				}
				require.NoError(t, json.NewDecoder(response.Body).Decode(&failure))
				require.Equal(t, test.wantError, failure.Error)
				return
			}
			require.Equal(t, http.StatusOK, response.StatusCode)
			var result tokens.Response
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			require.Equal(t, "N_A", result.TokenType)
			require.Equal(t, oauth2.TokenTypeIDJAG, result.IssuedTokenType)
			require.Equal(t, "chat.read", result.Scope)
			signature, err := jose.ParseSignedCompact(result.AccessToken, []jose.SignatureAlgorithm{jose.RS256})
			require.NoError(t, err)
			verified, err := signature.Verify(&testKey.PublicKey)
			require.NoError(t, err)
			var claims tokens.IDJAGClaims
			require.NoError(t, json.Unmarshal(verified, &claims))
			require.Equal(t, oauth2.JWTTypeIDJAG, signature.Signatures[0].Protected.ExtraHeaders[jose.HeaderType])
			require.Equal(t, idJAGAudience, claims.Audience)
			require.Equal(t, subject["sub"], claims.Subject)
			require.Equal(t, delegationActorSubject, claims.Act.Subject)
			require.Equal(t, delegationActorIssuer, claims.Act.Issuer)
			require.Equal(t, "chat.read", claims.Scope)
			expiry := now.Add(2 * time.Minute).Unix()
			if test.name == "subject expiry" {
				expiry = now.Add(time.Minute).Unix()
			}
			if test.name == "configured lifetime" {
				expiry = now.Add(5 * time.Minute).Unix()
			}
			require.Equal(t, expiry, claims.Expiry)
			require.Equal(t, int(expiry-now.Unix()), result.ExpiresIn)
			if test.name == "chain" {
				require.Equal(t, "prior", claims.Act.Act.Subject)
			}
			require.NotContains(t, string(verified), "actor_token")
		})
	}
}

func TestTokenExchangeActorOIDC(t *testing.T) {
	var actorIssuer *httptest.Server
	actorIssuer = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/keys" {
			json.NewEncoder(writer).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &testKey.PublicKey, KeyID: "actor", Algorithm: "RS256", Use: "sig"}}})
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{"issuer": actorIssuer.URL, "authorization_endpoint": actorIssuer.URL + "/auth", "token_endpoint": actorIssuer.URL + "/token", "jwks_uri": actorIssuer.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	}))
	defer actorIssuer.Close()
	connectorConfig, err := json.Marshal(map[string]any{"issuer": actorIssuer.URL, "clientID": "gateway", "clientSecret": "secret"})
	require.NoError(t, err)
	httpServer, server := newTestServerWith(t, []storage.Connector{mockConnector("mock"), {ID: "actor", Type: "oidc", Config: connectorConfig}}, func(config *Config) {
		require.NoError(t, config.Storage.CreateClient(t.Context(), storage.Client{ID: "gateway", Secret: "secret"}))
		config.TokenExchangeDelegation = []grants.DelegationPolicy{{ClientID: "gateway", ActorConnectors: []string{"actor"}}}
		config.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{"gateway": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{"chat.read"}}}}}}
	})
	defer httpServer.Close()
	actorSigner, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: &jose.JSONWebKey{Key: testKey, KeyID: "actor"}}, nil)
	require.NoError(t, err)
	for _, output := range []string{oauth2.TokenTypeAccess, oauth2.TokenTypeIDJAG} {
		for _, condition := range []string{"valid", "expired", "tampered"} {
			t.Run(output+"/"+condition, func(t *testing.T) {
				expiry := time.Now().Add(time.Minute)
				if condition == "expired" {
					expiry = time.Now().Add(-time.Minute)
				}
				claims, err := json.Marshal(map[string]any{"iss": actorIssuer.URL, "sub": "workload", "aud": "gateway", "exp": expiry.Unix()})
				require.NoError(t, err)
				signature, err := actorSigner.Sign(claims)
				require.NoError(t, err)
				actorToken, err := signature.CompactSerialize()
				require.NoError(t, err)
				if condition == "tampered" {
					actorToken += "x"
				}
				values := exchangeValues("gateway", "", signSubjectToken(t, server, "gateway", "mock", true), oauth2.TokenTypeID, true)
				values.Set("actor_token", actorToken)
				values.Set("requested_token_type", output)
				values.Set("scope", "openid")
				if output == oauth2.TokenTypeIDJAG {
					values.Set("connector_id", "mock")
					values.Set("audience", idJAGAudience)
					values.Set("scope", "chat.read")
				}
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/token", strings.NewReader(values.Encode()))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				response, err := httpServer.Client().Do(request)
				require.NoError(t, err)
				defer response.Body.Close()
				if condition != "valid" {
					require.Equal(t, http.StatusBadRequest, response.StatusCode)
					return
				}
				require.Equal(t, http.StatusOK, response.StatusCode)
				var result tokens.Response
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				signed, err := jose.ParseSignedCompact(result.AccessToken, []jose.SignatureAlgorithm{jose.RS256})
				require.NoError(t, err)
				payload, err := signed.Verify(&testKey.PublicKey)
				require.NoError(t, err)
				var issued struct {
					Act tokens.ActorClaims `json:"act"`
				}
				require.NoError(t, json.Unmarshal(payload, &issued))
				require.Equal(t, "workload", issued.Act.Subject)
				require.Equal(t, actorIssuer.URL, issued.Act.Issuer)
			})
		}
	}
}

// TestTokenExchangeIDJAGDelegatedSubject covers a gateway that holds an ID token
// another client obtained for the person, with the gateway in its aud. With an
// actor token the gateway gets the ID-JAG in one exchange, the person's sub kept
// and the actor named once; without one the token must be issued to the
// gateway.
func TestTokenExchangeIDJAGDelegatedSubject(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, test := range []struct {
		name       string
		subject    func(*Server) string
		connector  string
		withActor  bool
		wantError  string
		wantDetail string
	}{
		{
			name: "another client's token naming the gateway, with an actor",
			subject: func(s *Server) string {
				return signSubjectToken(t, s, "plain", "mock", true, "audience:server:client_id:gateway")
			},
			withActor: true,
		},
		{
			name: "connector_id naming the subject's connector",
			subject: func(s *Server) string {
				return signSubjectToken(t, s, "plain", "mock", true, "audience:server:client_id:gateway")
			},
			connector: "mock",
			withActor: true,
		},
		{
			name: "connector_id naming another connector",
			subject: func(s *Server) string {
				return signSubjectToken(t, s, "plain", "mock", true, "audience:server:client_id:gateway")
			},
			connector:  "other-actor",
			withActor:  true,
			wantError:  oauth2.InvalidRequest,
			wantDetail: "subject_token was not issued through the requested connector.",
		},
		{
			name:       "aud not naming the gateway",
			subject:    func(s *Server) string { return signSubjectToken(t, s, "plain", "mock", true) },
			withActor:  true,
			wantError:  oauth2.InvalidRequest,
			wantDetail: "subject token audience does not include this client",
		},
		{
			name: "without an actor the token must be issued to the gateway",
			subject: func(s *Server) string {
				return signSubjectToken(t, s, "plain", "mock", true, "audience:server:client_id:gateway")
			},
			connector:  "mock",
			wantError:  oauth2.InvalidRequest,
			wantDetail: "Invalid subject_token.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			httpServer, server, _, actorConnector := delegationServer(t, now, func(config *Config) {
				config.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{"gateway": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {Scopes: []string{"chat.read"}}}}}}
			})
			defer httpServer.Close()
			actorConnector.Claims = map[string]any{"iss": delegationActorIssuer, "sub": delegationActorSubject, "aud": "gateway", "exp": float64(now.Add(2 * time.Minute).Unix())}
			subjectToken := test.subject(server)

			values := exchangeValues("gateway", test.connector, subjectToken, oauth2.TokenTypeID, test.withActor)
			values.Set("requested_token_type", oauth2.TokenTypeIDJAG)
			values.Set("audience", idJAGAudience)
			values.Set("scope", "chat.read")
			rr := postToken(t, server, httpServer, values)

			if test.wantError != "" {
				require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
				var failure struct {
					Error       string `json:"error"`
					Description string `json:"error_description"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &failure))
				require.Equal(t, test.wantError, failure.Error)
				require.Equal(t, test.wantDetail, failure.Description)
				return
			}
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			var result tokens.Response
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &result))
			signature, err := jose.ParseSignedCompact(result.AccessToken, []jose.SignatureAlgorithm{jose.RS256})
			require.NoError(t, err)
			verified, err := signature.Verify(&testKey.PublicKey)
			require.NoError(t, err)
			var claims tokens.IDJAGClaims
			require.NoError(t, json.Unmarshal(verified, &claims))
			require.Equal(t, jwtSubject(t, subjectToken), claims.Subject)
			require.Equal(t, "gateway", claims.ClientID)
			require.Equal(t, idJAGAudience, claims.Audience)
			require.Equal(t, &tokens.ActorClaims{Issuer: delegationActorIssuer, Subject: delegationActorSubject}, claims.Act)
			require.Equal(t, "kilgore@kilgore.trout", claims.Email)
		})
	}
}

// A client named in the aud of another client's token cannot exchange it for a
// token of its own and then get an ID-JAG from that one: no actor would be
// recorded.
func TestTokenExchangeIDJAGNoActorlessSwap(t *testing.T) {
	httpServer, s, _, actorConn := delegationServer(t, time.Now(), func(c *Config) {
		c.IDJAG = &grants.IDJAGConfig{Policies: map[string]grants.IDJAGPolicy{"gateway": {Audiences: map[string]grants.IDJAGAudience{idJAGAudience: {}}}}}
	})
	defer httpServer.Close()
	theirs := signSubjectToken(t, s, "plain", "mock", true, "audience:server:client_id:gateway")

	swap := func(withActor bool) *httptest.ResponseRecorder {
		vals := exchangeValues("gateway", "", theirs, oauth2.TokenTypeID, withActor)
		vals.Set("requested_token_type", oauth2.TokenTypeID)
		return postToken(t, s, httpServer, vals)
	}
	rr := swap(false)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "an actor_token is required without a connector_id")

	actorConn.Claims = map[string]any{"iss": delegationActorIssuer, "sub": delegationActorSubject, "aud": "gateway"}
	rr = swap(true)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var own tokens.Response
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &own))
	vals := exchangeValues("gateway", "mock", own.AccessToken, oauth2.TokenTypeID, false)
	vals.Set("requested_token_type", oauth2.TokenTypeIDJAG)
	vals.Set("audience", idJAGAudience)
	vals.Del("scope")
	rr = postToken(t, s, httpServer, vals)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "delegated subject tokens require an actor_token")
}
