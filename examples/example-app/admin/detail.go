package admin

import (
	"context"
	"fmt"
	"net/http"

	api "github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/examples/example-app/web"
)

// The API page lists objects; these pages open one. A list can only show the
// fields that fit, and for a connector the interesting part — its config — never
// does.

// handleAdminClientDetail shows one client in full.
func (s *Console) handleAdminClientDetail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()

	id := r.PathValue("id")
	data := AdminDetailPageData{
		Page:    page("clients", id),
		Kind:    "client",
		BackURL: "/admin?section=clients",
		// An action taken on this page comes back to it with its outcome.
		Notice: r.URL.Query().Get("notice"),
		Error:  r.URL.Query().Get("error"),
	}

	resp, err := s.api.GetClient(ctx, &api.GetClientReq{Id: id})
	switch {
	case err != nil:
		data.Error = err.Error()
	case resp.Client == nil:
		data.Error = fmt.Sprintf("client %q not found", id)
	default:
		client := clientView(resp.Client)
		client.Secret = resp.Client.Secret
		data.Client = &client
	}

	s.web.Render(w, "detail", data)
}

// handleAdminConnectorDetail shows one connector, including the configuration
// it was created with.
func (s *Console) handleAdminConnectorDetail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()

	id := r.PathValue("id")
	data := AdminDetailPageData{
		Page:    page("connectors", id),
		Kind:    "connector",
		BackURL: "/admin?section=connectors",
		Notice:  r.URL.Query().Get("notice"),
		Error:   r.URL.Query().Get("error"),

		ConnectorGrantTypes: connectorGrantTypes(),
	}

	// The API lists connectors but has no getter, so the list is the lookup.
	resp, err := s.api.ListConnectors(ctx, &api.ListConnectorReq{})
	if err != nil {
		data.Error = err.Error()
		s.web.Render(w, "detail", data)
		return
	}

	for _, c := range resp.Connectors {
		if c.Id != id {
			continue
		}
		connector := connectorView(c)
		connector.Config = web.IndentJSON(c.Config)
		data.Connector = &connector
		break
	}
	if data.Connector == nil {
		data.Error = fmt.Sprintf("connector %q not found — connectors from the config file are not stored", id)
	}

	s.web.Render(w, "detail", data)
}

// handleAdminUserDetail shows one identity: its claims, what it has consented
// to, and what it has enrolled for MFA.
func (s *Console) handleAdminUserDetail(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()

	userID, connectorID := r.PathValue("user"), r.PathValue("connector")
	data := AdminDetailPageData{
		Page:    page("identities", userID),
		Kind:    "user",
		BackURL: "/admin?section=identities",
		Notice:  r.URL.Query().Get("notice"),
		Error:   r.URL.Query().Get("error"),

		LockDurations: lockDurations,
	}

	resp, err := s.api.GetUserIdentity(ctx, &api.GetUserIdentityReq{
		UserId:      userID,
		ConnectorId: connectorID,
	})
	switch {
	case err != nil:
		data.Error = err.Error()
	case resp.Identity == nil:
		data.Error = fmt.Sprintf("no identity for user %q on connector %q", userID, connectorID)
	default:
		identity := identityView(resp.Identity)
		data.Identity = &identity
		data.Title = data.Identity.Email
		if data.Title == "" {
			data.Title = userID
		}
	}

	s.web.Render(w, "detail", data)
}

// discoveryEntries asks dex what it says about itself, over the API rather than
// by reading the document it publishes for clients.
func (s *Console) discoveryEntries(ctx context.Context) (endpoints, capabilities []DiscoveryEntry, err error) {
	resp, err := s.api.GetDiscovery(ctx, &api.DiscoveryReq{})
	if err != nil {
		return nil, nil, err
	}

	for _, e := range []DiscoveryEntry{
		{Name: "issuer", Value: resp.Issuer},
		{Name: "authorization_endpoint", Value: resp.AuthorizationEndpoint},
		{Name: "token_endpoint", Value: resp.TokenEndpoint},
		{Name: "userinfo_endpoint", Value: resp.UserinfoEndpoint},
		{Name: "jwks_uri", Value: resp.JwksUri},
		{Name: "device_authorization_endpoint", Value: resp.DeviceAuthorizationEndpoint},
		{Name: "introspection_endpoint", Value: resp.IntrospectionEndpoint},
	} {
		if e.Value != "" {
			endpoints = append(endpoints, e)
		}
	}

	for _, e := range []DiscoveryEntry{
		{Name: "scopes_supported", Values: resp.ScopesSupported},
		{Name: "grant_types_supported", Values: resp.GrantTypesSupported},
		{Name: "response_types_supported", Values: resp.ResponseTypesSupported},
		{Name: "claims_supported", Values: resp.ClaimsSupported},
		{Name: "subject_types_supported", Values: resp.SubjectTypesSupported},
		{Name: "id_token_signing_alg_values_supported", Values: resp.IdTokenSigningAlgValuesSupported},
		{Name: "code_challenge_methods_supported", Values: resp.CodeChallengeMethodsSupported},
		{Name: "token_endpoint_auth_methods_supported", Values: resp.TokenEndpointAuthMethodsSupported},
	} {
		if len(e.Values) > 0 {
			capabilities = append(capabilities, e)
		}
	}

	return endpoints, capabilities, nil
}
