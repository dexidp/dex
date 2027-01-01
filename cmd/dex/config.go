package main

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/server"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/oauth2"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/ent"
	"github.com/dexidp/dex/storage/etcd"
	"github.com/dexidp/dex/storage/kubernetes"
	"github.com/dexidp/dex/storage/memory"
	"github.com/dexidp/dex/storage/sql"
)

func configUnmarshaller(b []byte, v interface{}) error {
	if !featureflags.ConfigDisallowUnknownFields.Enabled() {
		return json.Unmarshal(b, v)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// Config is the config format for the main application.
type Config struct {
	Issuer    string    `json:"issuer"`
	Storage   Storage   `json:"storage"`
	Web       Web       `json:"web"`
	Telemetry Telemetry `json:"telemetry"`
	OAuth2    OAuth2    `json:"oauth2"`
	GRPC      GRPC      `json:"grpc"`
	Expiry    Expiry    `json:"expiry"`
	Logger    Logger    `json:"logger"`

	Frontend server.WebConfig `json:"frontend"`

	// Signer configuration controls signing of JWT tokens issued by Dex.
	Signer Signer `json:"signer"`

	// StaticConnectors are user defined connectors specified in the ConfigMap
	// Write operations, like updating a connector, will fail.
	StaticConnectors []Connector `json:"connectors"`

	// StaticClients cause the server to use this list of clients rather than
	// querying the storage. Write operations, like creating a client, will fail.
	StaticClients []staticClient `json:"staticClients"`

	// If enabled, the server will maintain a list of passwords which can be used
	// to identify a user.
	EnablePasswordDB bool `json:"enablePasswordDB"`

	// StaticPasswords cause the server use this list of passwords rather than
	// querying the storage. Cannot be specified without enabling a passwords
	// database.
	StaticPasswords []password `json:"staticPasswords"`

	// Sessions holds authentication session configuration.
	// Requires DEX_SESSIONS_ENABLED=true feature flag.
	Sessions *Sessions `json:"sessions"`

	// MFA holds multi-factor authentication configuration.
	MFA MFAConfig `json:"mfa"`
}

// MFAConfig holds multi-factor authentication settings.
type MFAConfig struct {
	// Authenticators defines MFA providers available for clients to reference.
	Authenticators []MFAAuthenticator `json:"authenticators"`

	// DefaultMFAChain is the default ordered list of authenticator IDs applied
	// to clients that don't specify their own mfaChain. Empty means no MFA by default.
	DefaultMFAChain []string `json:"defaultMFAChain"`
}

// Validate the configuration
func (c Config) Validate() error {
	// Fast checks. Perform these first for a more responsive CLI.
	checks := []struct {
		bad    bool
		errMsg string
	}{
		{c.Issuer == "", "no issuer specified in config file"},
		{!c.EnablePasswordDB && len(c.StaticPasswords) != 0, "cannot specify static passwords without enabling password db"},
		{c.Storage.Config == nil, "no storage supplied in config file"},
		{c.Web.HTTP == "" && c.Web.HTTPS == "", "must supply a HTTP/HTTPS  address to listen on"},
		{c.Web.HTTPS != "" && c.Web.TLSCert == "", "no cert specified for HTTPS"},
		{c.Web.HTTPS != "" && c.Web.TLSKey == "", "no private key specified for HTTPS"},
		{c.Web.HTTPS == "" && c.Web.TLSClientCA != "", "cannot specify a TLS client CA without HTTPS"},
		{c.Web.TLSMinVersion != "" && c.Web.TLSMinVersion != "1.2" && c.Web.TLSMinVersion != "1.3", "supported TLS versions are: 1.2, 1.3"},
		{c.Web.TLSMaxVersion != "" && c.Web.TLSMaxVersion != "1.2" && c.Web.TLSMaxVersion != "1.3", "supported TLS versions are: 1.2, 1.3"},
		{c.Web.TLSMaxVersion != "" && c.Web.TLSMinVersion != "" && c.Web.TLSMinVersion > c.Web.TLSMaxVersion, "TLSMinVersion greater than TLSMaxVersion"},
		{c.GRPC.TLSCert != "" && c.GRPC.Addr == "", "no address specified for gRPC"},
		{c.GRPC.TLSKey != "" && c.GRPC.Addr == "", "no address specified for gRPC"},
		{(c.GRPC.TLSCert == "") != (c.GRPC.TLSKey == ""), "must specific both a gRPC TLS cert and key"},
		{c.GRPC.TLSCert == "" && c.GRPC.TLSClientCA != "", "cannot specify gRPC TLS client CA without a gRPC TLS cert"},
		{c.GRPC.TLSMinVersion != "" && c.GRPC.TLSMinVersion != "1.2" && c.GRPC.TLSMinVersion != "1.3", "supported TLS versions are: 1.2, 1.3"},
		{c.GRPC.TLSMaxVersion != "" && c.GRPC.TLSMaxVersion != "1.2" && c.GRPC.TLSMaxVersion != "1.3", "supported TLS versions are: 1.2, 1.3"},
		{c.GRPC.TLSMaxVersion != "" && c.GRPC.TLSMinVersion != "" && c.GRPC.TLSMinVersion > c.GRPC.TLSMaxVersion, "TLSMinVersion greater than TLSMaxVersion"},
	}

	var checkErrors []string

	for _, check := range checks {
		if check.bad {
			checkErrors = append(checkErrors, check.errMsg)
		}
	}

	if _, err := parseCipherSuites(c.Web.TLSCiphers); err != nil {
		checkErrors = append(checkErrors, fmt.Sprintf("invalid TLS cipher suites: %v", err))
	}
	if _, err := parseCurvePreferences(c.Web.TLSCurvePreferences); err != nil {
		checkErrors = append(checkErrors, fmt.Sprintf("invalid TLS curve preferences: %v", err))
	}

	if len(checkErrors) != 0 {
		return fmt.Errorf("invalid Config:\n\t-\t%s", strings.Join(checkErrors, "\n\t-\t"))
	}

	if c.Sessions != nil && !featureflags.SessionsEnabled.Enabled() {
		return fmt.Errorf("sessions config requires sessions to be enabled (DEX_SESSIONS_ENABLED=true)")
	}

	if err := c.validateMFA(); err != nil {
		return err
	}

	for _, client := range c.StaticClients {
		if err := storage.ValidateRefreshTokenLifetime(client.RefreshTokenLifetime); err != nil {
			return fmt.Errorf("staticClients: client %q: %w", client.ID, err)
		}
		if err := storage.ValidateGrantTypes(client.GrantTypes); err != nil {
			return fmt.Errorf("staticClients: client %q: %w", client.ID, err)
		}
		if err := client.ValidateURIs(); err != nil {
			return fmt.Errorf("staticClients: client %q: %w", client.ID, err)
		}
		if err := storage.ValidateDefaultScopes(client.DefaultScopes); err != nil {
			return fmt.Errorf("staticClients: client %q: %w", client.ID, err)
		}
		if client.IDJAGPolicy != nil && !c.OAuth2.TokenExchange.idJAGEnabled() {
			return fmt.Errorf("staticClients: client %q has idJAGPolicies but %s is not listed in oauth2.tokenExchange.tokenTypes", client.ID, oauth2.TokenTypeIDJAG)
		}
		if client.IDJAGPolicy != nil && client.Public {
			return fmt.Errorf("staticClients: client %q is public and cannot have idJAGPolicies", client.ID)
		}
		if client.IDJAGPolicy != nil {
			for aud, policy := range client.IDJAGPolicy.Audiences {
				for _, claim := range policy.Claims {
					if claim != "groups" {
						return fmt.Errorf("staticClients: client %q: idJAGPolicies.audiences: unsupported claim %q for %q", client.ID, claim, aud)
					}
				}
			}
		}
	}

	for _, t := range c.OAuth2.TokenExchange.TokenTypes {
		switch t {
		case oauth2.TokenTypeID, oauth2.TokenTypeAccess, oauth2.TokenTypeIDJAG:
		default:
			return fmt.Errorf("oauth2.tokenExchange.tokenTypes: unsupported token type %q", t)
		}
	}

	return c.validateDelegation()
}

// validateDelegation checks the token-exchange delegation policies: one per
// client, each naming at least one actor connector. Actor connectors must be
// static connectors when any are configured; with connectors kept in storage
// only, their existence is checked at request time.
func (c Config) validateDelegation() error {
	staticConnectors := make(map[string]bool, len(c.StaticConnectors))
	for _, conn := range c.StaticConnectors {
		staticConnectors[conn.ID] = true
	}
	clients := make(map[string]bool, len(c.OAuth2.TokenExchange.Delegation))
	for _, policy := range c.OAuth2.TokenExchange.Delegation {
		if policy.ClientID == "" {
			return fmt.Errorf("oauth2.tokenExchange.delegation: entry without clientID")
		}
		if clients[policy.ClientID] {
			return fmt.Errorf("oauth2.tokenExchange.delegation: client %q listed twice", policy.ClientID)
		}
		clients[policy.ClientID] = true
		if len(policy.ActorConnectors) == 0 {
			return fmt.Errorf("oauth2.tokenExchange.delegation: client %q: actorConnectors is empty", policy.ClientID)
		}
		for _, id := range policy.ActorConnectors {
			if len(staticConnectors) > 0 && !staticConnectors[id] {
				return fmt.Errorf("oauth2.tokenExchange.delegation: client %q: actor connector %q is not a configured connector", policy.ClientID, id)
			}
		}
		for _, scope := range policy.AllowedScopes {
			if strings.HasPrefix(scope, "audience:server:client_id:") {
				return fmt.Errorf("oauth2.tokenExchange.delegation: client %q: allowedScopes may not contain %q, name targets with allowedAudiences", policy.ClientID, scope)
			}
		}
	}
	return nil
}

func (c Config) validateMFA() error {
	mfa := c.MFA
	if len(mfa.Authenticators) == 0 && len(mfa.DefaultMFAChain) == 0 {
		return nil
	}

	if !featureflags.SessionsEnabled.Enabled() {
		return fmt.Errorf("mfa requires sessions to be enabled (DEX_SESSIONS_ENABLED=true)")
	}

	knownTypes := map[string]bool{"TOTP": true, "WebAuthn": true}
	ids := make(map[string]bool, len(mfa.Authenticators))

	for _, auth := range mfa.Authenticators {
		if auth.ID == "" {
			return fmt.Errorf("mfa.authenticators: authenticator must have an id")
		}
		if ids[auth.ID] {
			return fmt.Errorf("mfa.authenticators: duplicate authenticator id %q", auth.ID)
		}
		ids[auth.ID] = true

		if !knownTypes[auth.Type] {
			return fmt.Errorf("mfa.authenticators: unknown type %q for authenticator %q", auth.Type, auth.ID)
		}
	}

	for _, authID := range mfa.DefaultMFAChain {
		if !ids[authID] {
			return fmt.Errorf("mfa.defaultMFAChain: references unknown authenticator %q", authID)
		}
	}

	for _, client := range c.StaticClients {
		for _, authID := range client.MFAChain {
			if !ids[authID] {
				return fmt.Errorf("staticClients: client %q references unknown MFA authenticator %q", client.ID, authID)
			}
		}
	}

	return nil
}

// staticClient is a storage.Client with config-only settings.
type staticClient struct {
	storage.Client
	// IDJAGPolicy lists the audiences and scopes the client may request in an
	// ID-JAG. A client without it cannot obtain one.
	IDJAGPolicy *IDJAGPolicy `json:"idJAGPolicies,omitempty"`
}

// IDJAGPolicy is a client's ID-JAG policy.
type IDJAGPolicy struct {
	// Audiences maps each audience the client may request an ID-JAG for to what
	// it may request there.
	Audiences map[string]IDJAGAudience `json:"audiences"`
}

// IDJAGAudience is a client's ID-JAG policy at one audience.
type IDJAGAudience struct {
	// ClientID is the client's ID at the audience, when it differs from its ID
	// in dex.
	ClientID string   `json:"clientID,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	// Claims lists the subject token claims to copy into the ID-JAGs for the
	// audience. Only "groups" is supported.
	Claims []string `json:"claims,omitempty"`
}

type password storage.Password

func (p *password) UnmarshalJSON(b []byte) error {
	var data struct {
		Email             string   `json:"email"`
		Username          string   `json:"username"`
		Name              string   `json:"name"`
		PreferredUsername string   `json:"preferredUsername"`
		EmailVerified     *bool    `json:"emailVerified"`
		UserID            string   `json:"userID"`
		Hash              string   `json:"hash"`
		HashFromEnv       string   `json:"hashFromEnv"`
		Groups            []string `json:"groups"`
	}
	if err := configUnmarshaller(b, &data); err != nil {
		return err
	}
	*p = password(storage.Password{
		Email:             data.Email,
		Username:          data.Username,
		Name:              data.Name,
		PreferredUsername: data.PreferredUsername,
		EmailVerified:     data.EmailVerified,
		UserID:            data.UserID,
		Groups:            data.Groups,
	})
	if len(data.Hash) == 0 && len(data.HashFromEnv) > 0 {
		data.Hash = os.Getenv(data.HashFromEnv)
	}
	if len(data.Hash) == 0 {
		return fmt.Errorf("no password hash provided")
	}

	// If this value is a valid bcrypt, use it.
	_, bcryptErr := bcrypt.Cost([]byte(data.Hash))
	if bcryptErr == nil {
		p.Hash = []byte(data.Hash)
		return nil
	}

	// For backwards compatibility try to base64 decode this value.
	hashBytes, err := base64.StdEncoding.DecodeString(data.Hash)
	if err != nil {
		return fmt.Errorf("malformed bcrypt hash: %v", bcryptErr)
	}
	if _, err := bcrypt.Cost(hashBytes); err != nil {
		return fmt.Errorf("malformed bcrypt hash: %v", err)
	}
	p.Hash = hashBytes
	return nil
}

// OAuth2 describes enabled OAuth2 extensions.
type OAuth2 struct {
	// list of allowed grant types,
	// defaults to all supported types
	GrantTypes []string `json:"grantTypes"`

	ResponseTypes []string `json:"responseTypes"`
	// If specified, do not prompt the user to approve client authorization. The
	// act of logging in implies authorization.
	SkipApprovalScreen bool `json:"skipApprovalScreen"`
	// If specified, show the connector selection screen even if there's only one
	AlwaysShowLoginScreen bool `json:"alwaysShowLoginScreen"`
	// This is the connector that can be used for password grant
	PasswordConnector string `json:"passwordConnector"`
	// PKCE configuration
	PKCE PKCE `json:"pkce"`
	// TokenExchange configuration
	TokenExchange TokenExchange `json:"tokenExchange"`
}

// TokenExchange holds the token exchange (RFC 8693) configuration.
type TokenExchange struct {
	// TokenTypes lists the token types enabled for exchange. Only
	// urn:ietf:params:oauth:token-type:id-jag has an effect: listing it enables
	// ID-JAG issuance. ID and access tokens are always exchangeable.
	TokenTypes []string `json:"tokenTypes"`
	// Delegation lists the clients allowed to present actor credentials.
	Delegation []DelegationPolicy `json:"delegation"`
}

func (t TokenExchange) idJAGEnabled() bool {
	return slices.Contains(t.TokenTypes, oauth2.TokenTypeIDJAG)
}

// DelegationPolicy enables delegation for one client.
type DelegationPolicy struct {
	ClientID        string   `json:"clientID"`
	ActorConnectors []string `json:"actorConnectors"`
	// AllowedAudiences are the client IDs a delegated token may name through
	// the audience parameter, besides the client's own ID; none by default.
	AllowedAudiences []string `json:"allowedAudiences"`
	// AllowedScopes are the scope values a delegated token may carry beyond
	// Dex's standard scopes; none by default.
	AllowedScopes []string `json:"allowedScopes"`
}

// PKCE holds the PKCE (Proof Key for Code Exchange) configuration.
type PKCE struct {
	// If true, PKCE is required for all authorization code flows.
	Enforce bool `json:"enforce"`
	// Supported code challenge methods. Defaults to ["S256", "plain"].
	CodeChallengeMethodsSupported []string `json:"codeChallengeMethodsSupported"`
}

// Web is the config format for the HTTP server.
type Web struct {
	HTTP                string         `json:"http"`
	HTTPS               string         `json:"https"`
	Headers             Headers        `json:"headers"`
	TLSCert             string         `json:"tlsCert"`
	TLSKey              string         `json:"tlsKey"`
	TLSClientCA         string         `json:"tlsClientCA"`
	TLSMinVersion       string         `json:"tlsMinVersion"`
	TLSMaxVersion       string         `json:"tlsMaxVersion"`
	TLSCiphers          []string       `json:"tlsCiphers"`
	TLSCurvePreferences []string       `json:"tlsCurvePreferences"`
	AllowedOrigins      []string       `json:"allowedOrigins"`
	AllowedHeaders      []string       `json:"allowedHeaders"`
	ClientRemoteIP      ClientRemoteIP `json:"clientRemoteIP"`
}

var allowedCurveNames = func() map[string]tls.CurveID {
	curves := []tls.CurveID{
		tls.X25519MLKEM768,
		tls.SecP256r1MLKEM768,
		tls.SecP384r1MLKEM1024,
		tls.X25519,
		tls.CurveP256,
		tls.CurveP384,
		tls.CurveP521,
	}

	allowed := make(map[string]tls.CurveID, len(curves))
	for _, curve := range curves {
		allowed[curve.String()] = curve
	}
	return allowed
}()

type ClientRemoteIP struct {
	Header         string   `json:"header"`
	TrustedProxies []string `json:"trustedProxies"`
}

func (cr *ClientRemoteIP) ParseTrustedProxies() ([]netip.Prefix, error) {
	if cr == nil {
		return nil, nil
	}

	trusted := make([]netip.Prefix, 0, len(cr.TrustedProxies))
	for _, cidr := range cr.TrustedProxies {
		ipNet, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CIDR %q: %v", cidr, err)
		}
		trusted = append(trusted, ipNet)
	}

	return trusted, nil
}

type Headers struct {
	// Set the Content-Security-Policy header to HTTP responses.
	// Unset if blank.
	// https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Content-Security-Policy
	ContentSecurityPolicy string `json:"Content-Security-Policy"`
	// Set the X-Frame-Options header to HTTP responses.
	// Unset if blank. Accepted values are deny and sameorigin.
	// https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/X-Frame-Options
	XFrameOptions string `json:"X-Frame-Options"`
	// Set the X-Content-Type-Options header to HTTP responses.
	// Unset if blank. Accepted value is nosniff.
	// https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/X-Content-Type-Options
	XContentTypeOptions string `json:"X-Content-Type-Options"`
	// Set the X-XSS-Protection header to all responses.
	// Unset if blank.
	// https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/X-XSS-Protection
	XXSSProtection string `json:"X-XSS-Protection"`
	// Set the Strict-Transport-Security header to HTTP responses.
	// Unset if blank.
	// https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Strict-Transport-Security
	StrictTransportSecurity string `json:"Strict-Transport-Security"`
}

func (h *Headers) ToHTTPHeader() http.Header {
	if h == nil {
		return make(map[string][]string)
	}
	header := make(map[string][]string)
	if h.ContentSecurityPolicy != "" {
		header["Content-Security-Policy"] = []string{h.ContentSecurityPolicy}
	}
	if h.XFrameOptions != "" {
		header["X-Frame-Options"] = []string{h.XFrameOptions}
	}
	if h.XContentTypeOptions != "" {
		header["X-Content-Type-Options"] = []string{h.XContentTypeOptions}
	}
	if h.XXSSProtection != "" {
		header["X-XSS-Protection"] = []string{h.XXSSProtection}
	}
	if h.StrictTransportSecurity != "" {
		header["Strict-Transport-Security"] = []string{h.StrictTransportSecurity}
	}
	return header
}

// Telemetry is the config format for telemetry including the HTTP server config.
type Telemetry struct {
	HTTP string `json:"http"`
	// EnableProfiling makes profiling endpoints available via web interface host:port/debug/pprof/
	EnableProfiling bool `json:"enableProfiling"`
}

// GRPC is the config for the gRPC API.
type GRPC struct {
	// The port to listen on.
	Addr          string `json:"addr"`
	TLSCert       string `json:"tlsCert"`
	TLSKey        string `json:"tlsKey"`
	TLSClientCA   string `json:"tlsClientCA"`
	TLSMinVersion string `json:"tlsMinVersion"`
	TLSMaxVersion string `json:"tlsMaxVersion"`
	Reflection    bool   `json:"reflection"`
}

// Storage holds app's storage configuration.
type Storage struct {
	Type   string        `json:"type"`
	Config StorageConfig `json:"config"`
}

// StorageConfig is a configuration that can create a storage.
type StorageConfig interface {
	Open(logger *slog.Logger) (storage.Storage, error)
}

var (
	_ StorageConfig = (*etcd.Etcd)(nil)
	_ StorageConfig = (*kubernetes.Config)(nil)
	_ StorageConfig = (*memory.Config)(nil)
	_ StorageConfig = (*sql.SQLite3)(nil)
	_ StorageConfig = (*sql.Postgres)(nil)
	_ StorageConfig = (*sql.MySQL)(nil)
	_ StorageConfig = (*ent.SQLite3)(nil)
	_ StorageConfig = (*ent.Postgres)(nil)
	_ StorageConfig = (*ent.MySQL)(nil)
)

func getORMBasedSQLStorage(normal, entBased func() StorageConfig) func() StorageConfig {
	return func() StorageConfig {
		if featureflags.EntEnabled.Enabled() {
			return entBased()
		}
		return normal()
	}
}

// Recursively expand environment variables in the map to avoid
// issues with JSON special characters and escapes
func expandEnvInMap(m map[string]interface{}) {
	for k, v := range m {
		switch vt := v.(type) {
		case string:
			m[k] = os.ExpandEnv(vt)
		case map[string]interface{}:
			expandEnvInMap(vt)
		case []interface{}:
			for i, item := range vt {
				if itemMap, ok := item.(map[string]interface{}); ok {
					expandEnvInMap(itemMap)
				} else if itemString, ok := item.(string); ok {
					vt[i] = os.ExpandEnv(itemString)
				}
			}
		}
	}
}

var storages = map[string]func() StorageConfig{
	"etcd":       func() StorageConfig { return new(etcd.Etcd) },
	"kubernetes": func() StorageConfig { return new(kubernetes.Config) },
	"memory":     func() StorageConfig { return new(memory.Config) },
	"sqlite3":    getORMBasedSQLStorage(func() StorageConfig { return new(sql.SQLite3) }, func() StorageConfig { return new(ent.SQLite3) }),
	"postgres":   getORMBasedSQLStorage(func() StorageConfig { return new(sql.Postgres) }, func() StorageConfig { return new(ent.Postgres) }),
	"mysql":      getORMBasedSQLStorage(func() StorageConfig { return new(sql.MySQL) }, func() StorageConfig { return new(ent.MySQL) }),
}

// UnmarshalJSON allows Storage to implement the unmarshaler interface to
// dynamically determine the type of the storage config.
func (s *Storage) UnmarshalJSON(b []byte) error {
	var store struct {
		Type   string          `json:"type"`
		Config json.RawMessage `json:"config"`
	}
	if err := configUnmarshaller(b, &store); err != nil {
		return fmt.Errorf("parse storage: %v", err)
	}
	f, ok := storages[store.Type]
	if !ok {
		return fmt.Errorf("unknown storage type %q", store.Type)
	}

	storageConfig := f()
	if len(store.Config) != 0 {
		data := []byte(store.Config)
		if featureflags.ExpandEnv.Enabled() {
			var rawMap map[string]interface{}
			if err := configUnmarshaller(store.Config, &rawMap); err != nil {
				return fmt.Errorf("unmarshal config for env expansion: %v", err)
			}

			// Recursively expand environment variables in the map to avoid
			// issues with JSON special characters and escapes
			expandEnvInMap(rawMap)

			// Marshal the expanded map back to JSON
			expandedData, err := json.Marshal(rawMap)
			if err != nil {
				return fmt.Errorf("marshal expanded config: %v", err)
			}

			data = expandedData
		}

		if err := configUnmarshaller(data, storageConfig); err != nil {
			return fmt.Errorf("parse storage config: %v", err)
		}
	}
	*s = Storage{
		Type:   store.Type,
		Config: storageConfig,
	}
	return nil
}

// Signer holds app's signer configuration.
type Signer struct {
	Type   string       `json:"type"`
	Config SignerConfig `json:"config"`
}

// SignerConfig is a configuration that can create a signer.
type SignerConfig interface{}

var (
	_ SignerConfig = (*signer.LocalConfig)(nil)
	_ SignerConfig = (*signer.VaultConfig)(nil)
)

var signerConfigs = map[string]func() SignerConfig{
	"local": func() SignerConfig { return new(signer.LocalConfig) },
	"vault": func() SignerConfig { return new(signer.VaultConfig) },
}

// UnmarshalJSON allows Signer to implement the unmarshaler interface to
// dynamically determine the type of the signer config.
func (s *Signer) UnmarshalJSON(b []byte) error {
	var signerData struct {
		Type   string          `json:"type"`
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(b, &signerData); err != nil {
		return fmt.Errorf("parse signer: %v", err)
	}

	f, ok := signerConfigs[signerData.Type]
	if !ok {
		return fmt.Errorf("unknown signer type %q", signerData.Type)
	}

	signerConfig := f()
	if len(signerData.Config) != 0 {
		data := []byte(signerData.Config)
		if featureflags.ExpandEnv.Enabled() {
			var rawMap map[string]interface{}
			if err := json.Unmarshal(signerData.Config, &rawMap); err != nil {
				return fmt.Errorf("unmarshal config for env expansion: %v", err)
			}

			// Recursively expand environment variables in the map
			expandEnvInMap(rawMap)

			// Marshal the expanded map back to JSON
			expandedData, err := json.Marshal(rawMap)
			if err != nil {
				return fmt.Errorf("marshal expanded config: %v", err)
			}

			data = expandedData
		}

		if err := json.Unmarshal(data, signerConfig); err != nil {
			return fmt.Errorf("parse signer config: %v", err)
		}
	}
	if localConfig, ok := signerConfig.(*signer.LocalConfig); ok {
		if err := normalizeLocalSignerConfig(localConfig); err != nil {
			return fmt.Errorf("parse signer config: %v", err)
		}
	}

	*s = Signer{
		Type:   signerData.Type,
		Config: signerConfig,
	}
	return nil
}

func normalizeLocalSignerConfig(c *signer.LocalConfig) error {
	alg, err := c.SigningAlgorithm()
	if err != nil {
		return err
	}
	c.Algorithm = alg
	return nil
}

// Connector is a magical type that can unmarshal YAML dynamically. The
// Type field determines the connector type, which is then customized for Config.
type Connector struct {
	Type string `json:"type"`
	Name string `json:"name"`
	ID   string `json:"id"`

	Config     connectors.ConnectorConfig `json:"config"`
	GrantTypes []string                   `json:"grantTypes"`

	// Expiry, when set, overrides the corresponding fields of the top-level
	// expiry config for tokens issued through this connector. Any field left
	// unset falls back to the global value.
	Expiry *storage.ConnectorExpiry `json:"expiry"`
}

// UnmarshalJSON allows Connector to implement the unmarshaler interface to
// dynamically determine the type of the connector config.
func (c *Connector) UnmarshalJSON(b []byte) error {
	var conn struct {
		Type string `json:"type"`
		Name string `json:"name"`
		ID   string `json:"id"`

		Config     json.RawMessage          `json:"config"`
		GrantTypes []string                 `json:"grantTypes"`
		Expiry     *storage.ConnectorExpiry `json:"expiry"`
	}
	if err := configUnmarshaller(b, &conn); err != nil {
		return fmt.Errorf("parse connector: %v", err)
	}
	f, ok := server.ConnectorsConfig[conn.Type]
	if !ok {
		return fmt.Errorf("unknown connector type %q", conn.Type)
	}

	connConfig := f()
	if len(conn.Config) != 0 {
		data := []byte(conn.Config)
		if featureflags.ExpandEnv.Enabled() {
			var rawMap map[string]interface{}
			if err := configUnmarshaller(conn.Config, &rawMap); err != nil {
				return fmt.Errorf("unmarshal config for env expansion: %v", err)
			}

			// Recursively expand environment variables in the map to avoid
			// issues with JSON special characters and escapes
			expandEnvInMap(rawMap)

			// Marshal the expanded map back to JSON
			expandedData, err := json.Marshal(rawMap)
			if err != nil {
				return fmt.Errorf("marshal expanded config: %v", err)
			}

			data = expandedData
		}

		if err := configUnmarshaller(data, connConfig); err != nil {
			return fmt.Errorf("parse connector config: %v", err)
		}
	}

	*c = Connector{
		Type:       conn.Type,
		Name:       conn.Name,
		ID:         conn.ID,
		Config:     connConfig,
		GrantTypes: conn.GrantTypes,
		Expiry:     conn.Expiry,
	}
	return nil
}

// ToStorageConnector converts an object to storage connector type.
func ToStorageConnector(c Connector) (storage.Connector, error) {
	data, err := json.Marshal(c.Config)
	if err != nil {
		return storage.Connector{}, fmt.Errorf("failed to marshal connector config: %v", err)
	}

	return storage.Connector{
		ID:         c.ID,
		Type:       c.Type,
		Name:       c.Name,
		Config:     data,
		GrantTypes: c.GrantTypes,
		Expiry:     c.Expiry,
	}, nil
}

// Expiry holds configuration for the validity period of components.
type Expiry struct {
	// SigningKeys defines the duration of time after which the SigningKeys will be rotated.
	SigningKeys string `json:"signingKeys"`

	// IdTokens defines the duration of time for which the IdTokens will be valid.
	IDTokens string `json:"idTokens"`

	// IDJAGTokens defines the duration of time for which ID-JAGs will be valid.
	IDJAGTokens string `json:"idJAGTokens"`

	// AuthRequests defines the duration of time for which the AuthRequests will be valid.
	AuthRequests string `json:"authRequests"`

	// DeviceRequests defines the duration of time for which the DeviceRequests will be valid.
	DeviceRequests string `json:"deviceRequests"`

	// RefreshTokens defines refresh tokens expiry policy
	RefreshTokens RefreshToken `json:"refreshTokens"`
}

// Logger holds configuration required to customize logging for dex.
type Logger struct {
	// Level sets logging level severity.
	Level slog.Level `json:"level"`

	// Format specifies the format to be used for logging.
	Format string `json:"format"`

	// ExcludeFields specifies log attribute keys that should be dropped from all
	// log output. This is useful for suppressing PII fields like email, username,
	// preferred_username, or groups in environments subject to GDPR or similar
	// data-handling constraints.
	ExcludeFields []string `json:"excludeFields"`
}

type RefreshToken struct {
	DisableRotation   bool   `json:"disableRotation"`
	ReuseInterval     string `json:"reuseInterval"`
	AbsoluteLifetime  string `json:"absoluteLifetime"`
	ValidIfNotUsedFor string `json:"validIfNotUsedFor"`
}

// Sessions holds authentication session configuration.
type Sessions struct {
	// CookieName is the name of the session cookie. Defaults to "dex_session".
	CookieName string `json:"cookieName"`
	// AbsoluteLifetime is the maximum session lifetime from creation. Defaults to "24h".
	AbsoluteLifetime string `json:"absoluteLifetime"`
	// ValidIfNotUsedFor is the idle timeout. Defaults to "1h".
	ValidIfNotUsedFor string `json:"validIfNotUsedFor"`
	// RememberMeCheckedByDefault controls the default state of the "remember me" checkbox.
	RememberMeCheckedByDefault *bool `json:"rememberMeCheckedByDefault"`
	// CookieEncryptionKey is the AES key for encrypting session cookies.
	// Must be 16, 24, or 32 bytes for AES-128, AES-192, or AES-256.
	// If empty, cookies are not encrypted.
	CookieEncryptionKey string `json:"cookieEncryptionKey"`
	// SSOSharedWithDefault is the default SSO sharing policy for clients without explicit ssoSharedWith.
	// "all" = share with all clients, "none" = share with no one (default: "none").
	SSOSharedWithDefault string `json:"ssoSharedWithDefault"`
}

// MFAAuthenticator defines a multi-factor authentication provider.
type MFAAuthenticator struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config"`

	// ConnectorTypes limits this authenticator to specific connector types (e.g., "ldap", "oidc", "saml").
	// If empty, the authenticator applies to all connector types.
	ConnectorTypes []string `json:"connectorTypes"`
}

// TOTPConfig holds configuration for a TOTP authenticator.
type TOTPConfig struct {
	// Issuer is the name of the service shown in the authenticator app.
	Issuer string `json:"issuer"`
}

// WebAuthnConfig holds configuration for a WebAuthn authenticator.
type WebAuthnConfig struct {
	// RPDisplayName is the human-readable relying party name shown in the browser
	// dialog during key registration and authentication (e.g., "My Company SSO").
	RPDisplayName string `json:"rpDisplayName"`
	// RPID is the relying party identifier — must match the domain in the browser
	// address bar. If empty, derived from the issuer URL hostname.
	// Example: "auth.example.com"
	RPID string `json:"rpID"`
	// RPOrigins is the list of allowed origins for WebAuthn ceremonies.
	// If empty, derived from the issuer URL (scheme + host).
	// Example: ["https://auth.example.com"]
	RPOrigins []string `json:"rpOrigins"`
	// AttestationPreference controls what attestation data the authenticator should provide:
	//   "none"     — don't request attestation (simpler, more private)
	//   "indirect" — authenticator may anonymize attestation (default)
	//   "direct"   — request full attestation (for enterprise key model verification)
	AttestationPreference string `json:"attestationPreference"`
	// UserVerification controls whether PIN or biometric verification is required:
	//   "required"    — always require (PIN, fingerprint, etc.)
	//   "preferred"   — request if the authenticator supports it (default)
	//   "discouraged" — skip verification, presence check only
	UserVerification string `json:"userVerification"`
	// AuthenticatorAttachment restricts which authenticator types are allowed:
	//   "platform"      — built-in only (Touch ID, Windows Hello)
	//   "cross-platform" — external only (YubiKey, USB security keys)
	//   ""              — any authenticator (default)
	AuthenticatorAttachment string `json:"authenticatorAttachment"`
	// Timeout is the duration allowed for the browser WebAuthn ceremony
	// (registration or login). Defaults to "60s".
	Timeout string `json:"timeout"`
}
