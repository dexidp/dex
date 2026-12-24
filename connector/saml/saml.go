// Package saml contains login methods for SAML.
package saml

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/beevik/etree"
	xrv "github.com/mattermost/xml-roundtrip-validator"
	"github.com/pkg/errors"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/russellhaering/goxmldsig/etreeutils"

	"github.com/dexidp/dex/connector"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/pkg/groups"
)

const (
	bindingRedirect = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect"
	bindingPOST     = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"

	nameIDFormatEmailAddress = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	nameIDFormatUnspecified  = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
	nameIDFormatX509Subject  = "urn:oasis:names:tc:SAML:1.1:nameid-format:X509SubjectName"
	nameIDFormatWindowsDN    = "urn:oasis:names:tc:SAML:1.1:nameid-format:WindowsDomainQualifiedName"
	nameIDFormatEncrypted    = "urn:oasis:names:tc:SAML:2.0:nameid-format:encrypted"
	nameIDFormatEntity       = "urn:oasis:names:tc:SAML:2.0:nameid-format:entity"
	nameIDFormatKerberos     = "urn:oasis:names:tc:SAML:2.0:nameid-format:kerberos"
	nameIDFormatPersistent   = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"
	nameIDformatTransient    = "urn:oasis:names:tc:SAML:2.0:nameid-format:transient"

	// top level status codes
	statusCodeSuccess = "urn:oasis:names:tc:SAML:2.0:status:Success"

	// subject confirmation methods
	subjectConfirmationMethodBearer = "urn:oasis:names:tc:SAML:2.0:cm:bearer"

	// allowed clock drift for timestamp validation
	allowedClockDrift = time.Duration(30) * time.Second

	// Default RSA algorithm for SAML HTTP-Redirect query-string signatures (SP logout).
	defaultRedirectSigAlg = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"

	// Keep SLO responses small enough to validate and inflate safely. A normal
	// LogoutResponse is only a few kilobytes.
	maxSAMLLogoutResponseSize = 1 << 20
	maxSAMLLogoutPOSTBodySize = 2 << 20

	// maxMetadataBodySize caps the SAML metadata document fetched from an
	// IdP metadata URL.
	maxMetadataBodySize = 1 << 20
)

var (
	nameIDFormats = []string{
		nameIDFormatEmailAddress,
		nameIDFormatUnspecified,
		nameIDFormatX509Subject,
		nameIDFormatWindowsDN,
		nameIDFormatEncrypted,
		nameIDFormatEntity,
		nameIDFormatKerberos,
		nameIDFormatPersistent,
		nameIDformatTransient,
	}
	nameIDFormatLookup = make(map[string]string)

	lookupOnce sync.Once
)

// Config represents configuration options for the SAML provider.
type Config struct {
	// TODO(ericchiang): A bunch of these fields could be auto-filled if
	// we supported SAML metadata discovery.
	//
	// https://www.oasis-open.org/committees/download.php/35391/sstc-saml-metadata-errata-2.0-wd-04-diff.pdf

	EntityIssuer string `json:"entityIssuer"`
	SSOIssuer    string `json:"ssoIssuer"`
	SSOURL       string `json:"ssoURL"`

	// X509 CA file or raw data to verify XML signatures.
	CA     string `json:"ca"`
	CAData []byte `json:"caData"`

	InsecureSkipSignatureValidation bool `json:"insecureSkipSignatureValidation"`

	// InsecureSkipAudienceRestriction accepts assertions that carry no
	// AudienceRestriction, for IdPs that omit it, when the
	// DEX_SAML_STRICT_ASSERTION_VALIDATION feature flag is enabled. An
	// AudienceRestriction that is present is still checked against
	// entityIssuer (or redirectURI).
	InsecureSkipAudienceRestriction bool `json:"insecureSkipAudienceRestriction"`

	// SLOURL is the IdP's Single Logout Service URL (HTTP-Redirect binding).
	// If empty, SLO is not available for this connector.
	SLOURL string `json:"sloURL"`

	// SLOSigningKey and SLOSigningKeyData are a PEM-encoded RSA private key used to
	// sign SP-initiated SAML LogoutRequests on the HTTP-Redirect binding (SigAlg +
	// Signature query parameters per SAML 2.0 Bindings §3.4.4). Optional: when both
	// are empty, LogoutRequest is sent unsigned.
	//
	// This is not the same as ca/caData: those are public certificates for verifying
	// the IdP; signing requires the SP's own key pair registered with the IdP.
	SLOSigningKey     string `json:"sloSigningKey"`
	SLOSigningKeyData []byte `json:"sloSigningKeyData"`

	// Assertion attribute names to lookup various claims with.
	UsernameAttr string `json:"usernameAttr"`
	EmailAttr    string `json:"emailAttr"`
	GroupsAttr   string `json:"groupsAttr"`
	// If GroupsDelim is supplied the connector assumes groups are returned as a
	// single string instead of multiple attribute values. This delimiter will be
	// used split the groups string.
	GroupsDelim   string   `json:"groupsDelim"`
	AllowedGroups []string `json:"allowedGroups"`
	FilterGroups  bool     `json:"filterGroups"`
	RedirectURI   string   `json:"redirectURI"`

	// MetadataURL is the HTTPS URL of the IdP's SAML metadata. When set, dex
	// fetches and polls this URL hourly to auto-discover the IdP's SSO
	// endpoint, issuer, and signing certificates. Discovered metadata only
	// fills in unset ssoURL and ssoIssuer fields; entityIssuer is not affected.
	// Manually configured ca/caData certificates are not replaced by discovery:
	// they are combined with discovered signing certificates so assertions
	// signed by either set are accepted.
	MetadataURL string `json:"metadataURL"`

	// Requested format of the NameID. The NameID value is is mapped to the ID Token
	// 'sub' claim.
	//
	// This can be an abbreviated form of the full URI with just the last component. For
	// example, if this value is set to "emailAddress" the format will resolve to:
	//
	//		urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress
	//
	// If no value is specified, this value defaults to:
	//
	//		urn:oasis:names:tc:SAML:2.0:nameid-format:persistent
	//
	NameIDPolicyFormat string `json:"nameIDPolicyFormat"`
}

type certStore struct {
	certs []*x509.Certificate
}

func (c certStore) Certificates() (roots []*x509.Certificate, err error) {
	return c.certs, nil
}

// Open validates the config and returns a connector. It does not actually
// validate connectivity with the provider.
func (c *Config) Open(id string, logger *slog.Logger) (connector.Connector, error) {
	logger = logger.With(slog.Group("connector", "type", "saml", "id", id))
	return c.openConnector(logger)
}

func (c *Config) openConnector(logger *slog.Logger) (*provider, error) {
	requiredFields := []struct {
		name, val string
	}{
		{"usernameAttr", c.UsernameAttr},
		{"emailAttr", c.EmailAttr},
		{"redirectURI", c.RedirectURI},
	}
	if c.MetadataURL == "" {
		requiredFields = append(requiredFields, struct{ name, val string }{"ssoURL", c.SSOURL})
	}
	var missing []string
	for _, f := range requiredFields {
		if f.val == "" {
			missing = append(missing, f.name)
		}
	}
	switch len(missing) {
	case 0:
	case 1:
		return nil, fmt.Errorf("missing required field %q", missing[0])
	default:
		return nil, fmt.Errorf("missing required fields %q", missing)
	}

	p := &provider{
		manualSSOURL:              c.SSOURL,
		manualSSOIssuer:           c.SSOIssuer,
		insecureSkipSigValidation: c.InsecureSkipSignatureValidation,
		entityIssuer:              c.EntityIssuer,
		now:                       time.Now,
		usernameAttr:              c.UsernameAttr,
		emailAttr:                 c.EmailAttr,
		groupsAttr:                c.GroupsAttr,
		groupsDelim:               c.GroupsDelim,
		allowedGroups:             c.AllowedGroups,
		filterGroups:              c.FilterGroups,
		redirectURI:               c.RedirectURI,
		logger:                    logger,

		insecureSkipAudienceRestriction: c.InsecureSkipAudienceRestriction,
		strictAssertionValidation:       featureflags.SAMLStrictAssertionValidation.Enabled(),

		nameIDPolicyFormat: c.NameIDPolicyFormat,

		sloURL: c.SLOURL,
	}

	if c.SLOSigningKey != "" && len(c.SLOSigningKeyData) > 0 {
		return nil, errors.New("saml: specify at most one of sloSigningKey and sloSigningKeyData")
	}
	if c.SLOURL != "" && c.EntityIssuer == "" {
		// Single Logout Profile (§4.4.4.1) requires <Issuer> on every LogoutRequest;
		// without entityIssuer we have no SP entityID to populate it with, and
		// most production IdPs (Keycloak, ADFS, Okta, ...) reject Issuer-less
		// LogoutRequests outright.
		return nil, errors.New("saml: entityIssuer is required when sloURL is set")
	}
	if c.SLOSigningKey != "" || len(c.SLOSigningKeyData) > 0 {
		if c.SLOURL == "" {
			return nil, errors.New("saml: sloSigningKey or sloSigningKeyData requires sloURL")
		}
		var keyPEM []byte
		if c.SLOSigningKey != "" {
			data, err := os.ReadFile(c.SLOSigningKey)
			if err != nil {
				return nil, fmt.Errorf("saml: read sloSigningKey: %v", err)
			}
			keyPEM = data
		} else {
			keyPEM = c.SLOSigningKeyData
		}
		sloKey, err := parseRSAPrivateKeyPEM(keyPEM)
		if err != nil {
			return nil, fmt.Errorf("saml: parse sloSigningKey: %v", err)
		}
		p.sloSignKey = sloKey
	} else if c.SLOURL != "" {
		// Per SAML 2.0 Profiles §4.4.3.4 / §4.4.4.1, LogoutRequests sent over
		// HTTP-Redirect or HTTP-POST MUST be signed. We allow the unsigned
		// configuration (some test setups need it), but warn loudly so the
		// operator notices before the IdP rejects every logout.
		logger.Warn("saml: sloURL configured without sloSigningKey/sloSigningKeyData; " +
			"LogoutRequest will be sent unsigned, which violates SAML 2.0 Profiles §4.4.3.4 " +
			"and is rejected by most production IdPs")
	}
	p.state.ssoURL = c.SSOURL
	p.state.ssoIssuer = c.SSOIssuer

	if c.MetadataURL != "" {
		metadataURL, err := url.Parse(c.MetadataURL)
		if err != nil {
			return nil, fmt.Errorf("invalid metadataURL: %v", err)
		}
		if metadataURL.Scheme != "https" || metadataURL.Host == "" {
			return nil, fmt.Errorf("metadataURL must be an https URL with a host, got %q", c.MetadataURL)
		}
		p.metadataURL = c.MetadataURL
		p.refreshInterval = time.Hour
		p.httpClient = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" || req.URL.Host == "" {
					return fmt.Errorf("saml: refusing metadata redirect to non-HTTPS URL %q", req.URL.String())
				}
				if len(via) >= 10 {
					return errors.New("saml: stopped after 10 redirects")
				}
				return nil
			},
		}
	}

	if p.nameIDPolicyFormat == "" {
		p.nameIDPolicyFormat = nameIDFormatPersistent
	} else {
		lookupOnce.Do(func() {
			suffix := func(s, sep string) string {
				if i := strings.LastIndex(s, sep); i > 0 {
					return s[i+1:]
				}
				return s
			}
			for _, format := range nameIDFormats {
				nameIDFormatLookup[suffix(format, ":")] = format
				nameIDFormatLookup[format] = format
			}
		})

		if format, ok := nameIDFormatLookup[p.nameIDPolicyFormat]; ok {
			p.nameIDPolicyFormat = format
		} else {
			return nil, fmt.Errorf("invalid nameIDPolicyFormat: %q", p.nameIDPolicyFormat)
		}
	}

	if !c.InsecureSkipSignatureValidation {
		if (c.CA == "") == (c.CAData == nil) && c.MetadataURL == "" {
			return nil, errors.New("must provide either 'ca' or 'caData'")
		}
		if c.CA != "" && c.CAData != nil {
			return nil, errors.New("must provide either 'ca' or 'caData'")
		}

		var caData []byte
		if c.CA != "" {
			data, err := os.ReadFile(c.CA)
			if err != nil {
				return nil, fmt.Errorf("read ca file: %v", err)
			}
			caData = data
		} else if c.CAData != nil {
			caData = c.CAData
		}

		certs, err := parsePEMCerts(caData)
		if err != nil {
			return nil, err
		}
		if c.MetadataURL == "" && len(certs) == 0 {
			return nil, errors.New("no certificates found in ca data")
		}
		p.manualCerts = certs
		if len(certs) > 0 {
			p.state.validator = p.newValidationContext(certs)
			p.state.certs = certs
		}
	}
	return p, nil
}

func (p *provider) newValidationContext(certs []*x509.Certificate) *dsig.ValidationContext {
	vc := dsig.NewDefaultValidationContext(certStore{certs})
	if p.validationClock != nil {
		vc.Clock = dsig.NewFakeClockAt(p.validationClock())
	}
	return vc
}

// parsePEMCerts decodes every PEM certificate in data.
func parsePEMCerts(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	var block *pem.Block
	for {
		block, data = pem.Decode(data)
		if block == nil {
			data = bytes.TrimSpace(data)
			if len(data) > 0 { // if there's some left, we've been given bad data
				return nil, fmt.Errorf("parse cert: trailing data: %q", string(data))
			}
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse cert: %v", err)
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

// parseRSAPrivateKeyPEM loads the first RSA private key from PEM data (PKCS#1 or PKCS#8).
func parseRSAPrivateKeyPEM(pemData []byte) (*rsa.PrivateKey, error) {
	for len(pemData) > 0 {
		block, rest := pem.Decode(pemData)
		if block == nil {
			break
		}
		switch block.Type {
		case "RSA PRIVATE KEY":
			k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err != nil {
				return nil, err
			}
			return k, nil
		case "PRIVATE KEY":
			k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, err
			}
			rsaK, ok := k.(*rsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("private key is %T, want RSA", k)
			}
			return rsaK, nil
		}
		pemData = rest
	}
	return nil, errors.New("no RSA private key found in PEM data")
}

var (
	_ connector.SAMLConnector                   = (*provider)(nil)
	_ connector.RefreshConnector                = (*provider)(nil)
	_ connector.StatefulLogoutCallbackConnector = (*provider)(nil)
)

type provider struct {
	entityIssuer string

	// Manually configured values. Manual ssoURL/ssoIssuer win over discovered
	// metadata values. ssoURL may be empty when metadata discovery is enabled;
	// manual certs are unioned with discovered signing certs.
	manualSSOURL              string
	manualSSOIssuer           string
	manualCerts               []*x509.Certificate
	insecureSkipSigValidation bool

	now func() time.Time
	// validationClock optionally pins the clock used to check certificate
	// validity. It defaults to the real clock when nil.
	validationClock func() time.Time

	// Attribute mappings
	usernameAttr  string
	emailAttr     string
	groupsAttr    string
	groupsDelim   string
	allowedGroups []string
	filterGroups  bool

	redirectURI string

	insecureSkipAudienceRestriction bool
	// If false, assertions failing the Assertion Issuer or AudienceRestriction
	// checks are accepted with a warning.
	strictAssertionValidation bool

	nameIDPolicyFormat string

	// Metadata discovery configuration.
	metadataURL     string
	refreshInterval time.Duration
	httpClient      *http.Client

	// lifecycleMu guards cancel and closeSeq, which are updated by Start and
	// Close so concurrent lifecycle calls cannot race or lose a Close.
	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	closeSeq    uint64

	// mu guards state.
	mu    sync.RWMutex
	state providerState

	sloURL string

	// If non-nil, SP-initiated LogoutRequests use HTTP-Redirect query signing.
	sloSignKey *rsa.PrivateKey

	logger *slog.Logger
}

// providerState is the set of values the SAML request/response paths read. It is
// swapped atomically when metadata is refreshed.
type providerState struct {
	// If nil, don't do signature validation.
	validator *dsig.ValidationContext
	// Stored separately for HTTP-Redirect binding signature verification,
	// which uses raw RSA/ECDSA over query string rather than XML digital signatures.
	certs     []*x509.Certificate
	ssoURL    string
	ssoIssuer string
}

func (p *provider) stateSnapshot() providerState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state
}

// cachedIdentity stores the identity from SAML assertion for refresh token support
// and SLO (Single Logout). The NameID/NameIDFormat/SessionIndex fields are used
// to build a SAML LogoutRequest when the user logs out.
type cachedIdentity struct {
	UserID            string   `json:"userId"`
	Username          string   `json:"username"`
	PreferredUsername string   `json:"preferredUsername"`
	Email             string   `json:"email"`
	EmailVerified     bool     `json:"emailVerified"`
	Groups            []string `json:"groups,omitempty"`
	NameID            string   `json:"nameId,omitempty"`
	NameIDFormat      string   `json:"nameIdFormat,omitempty"`
	SessionIndex      string   `json:"sessionIndex,omitempty"`
}

// sloSessionData is the part of a SAML login that the browser session keeps for
// Single Logout: what a LogoutRequest names. The claims of the login stay out of it.
type sloSessionData struct {
	NameID       string `json:"nameId"`
	NameIDFormat string `json:"nameIdFormat,omitempty"`
	SessionIndex string `json:"sessionIndex,omitempty"`
}

// LogoutSessionData extracts the Single Logout fields from the connector data of a
// login. It returns nil when the assertion carried no NameID, so there is no
// IdP session to end.
func (p *provider) LogoutSessionData(connectorData []byte) ([]byte, error) {
	if len(connectorData) == 0 {
		return nil, nil
	}
	var ci cachedIdentity
	if err := json.Unmarshal(connectorData, &ci); err != nil {
		return nil, fmt.Errorf("saml: failed to unmarshal connector data: %v", err)
	}
	if ci.NameID == "" {
		return nil, nil
	}
	return json.Marshal(sloSessionData{
		NameID:       ci.NameID,
		NameIDFormat: ci.NameIDFormat,
		SessionIndex: ci.SessionIndex,
	})
}

// marshalCachedIdentity serializes the identity along with SAML-specific SLO
// fields into ConnectorData. The nameIDFormat and sessionIdx parameters come
// from the parsed SAML assertion and are needed to construct a LogoutRequest.
func marshalCachedIdentity(ident connector.Identity, nameIDFormat, sessionIdx string) (connector.Identity, error) {
	ci := cachedIdentity{
		UserID:            ident.UserID,
		Username:          ident.Username,
		PreferredUsername: ident.PreferredUsername,
		Email:             ident.Email,
		EmailVerified:     ident.EmailVerified,
		Groups:            ident.Groups,
		NameID:            ident.UserID,
		NameIDFormat:      nameIDFormat,
		SessionIndex:      sessionIdx,
	}
	connectorData, err := json.Marshal(ci)
	if err != nil {
		return ident, fmt.Errorf("saml: failed to marshal cached identity: %v", err)
	}
	ident.ConnectorData = connectorData
	return ident, nil
}

func (p *provider) POSTData(s connector.Scopes, id string) (action, value string, err error) {
	st := p.stateSnapshot()
	r := &authnRequest{
		ProtocolBinding: bindingPOST,
		ID:              id,
		IssueInstant:    xmlTime(p.now()),
		Destination:     st.ssoURL,
		NameIDPolicy: &nameIDPolicy{
			AllowCreate: true,
			Format:      p.nameIDPolicyFormat,
		},
		AssertionConsumerServiceURL: p.redirectURI,
	}
	if p.entityIssuer != "" {
		// Issuer for the request is optional. For example, okta always ignores
		// this value.
		r.Issuer = &issuer{Issuer: p.entityIssuer}
	}

	data, err := xml.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("marshal authn request: %v", err)
	}

	// See: https://docs.oasis-open.org/security/saml/v2.0/saml-bindings-2.0-os.pdf
	// "3.5.4 Message Encoding"
	return st.ssoURL, base64.StdEncoding.EncodeToString(data), nil
}

// HandlePOST interprets a request from a SAML provider attempting to verify a
// user's identity.
//
// The steps taken are:
//
// * Validate XML document does not contain malicious inputs.
// * Verify signature on XML document (or verify sig on assertion elements).
// * Verify various parts of the Assertion element. Conditions, audience, etc.
// * Map the Assertion's attribute elements to user info.
func (p *provider) HandlePOST(s connector.Scopes, samlResponse, inResponseTo string) (ident connector.Identity, err error) {
	st := p.stateSnapshot()
	rawResp, err := base64.StdEncoding.DecodeString(samlResponse)
	if err != nil {
		return ident, fmt.Errorf("decode response: %v", err)
	}

	byteReader := bytes.NewReader(rawResp)
	if xrvErr := xrv.Validate(byteReader); xrvErr != nil {
		return ident, errors.Wrap(xrvErr, "validating XML response")
	}

	// Root element is allowed to not be signed if the Assertion element is.
	rootElementSigned := true
	if st.validator != nil {
		rawResp, rootElementSigned, err = verifyResponseSig(st.validator, rawResp)
		if err != nil {
			return ident, fmt.Errorf("verify signature: %v", err)
		}
	}

	var resp response
	if err := xml.Unmarshal(rawResp, &resp); err != nil {
		return ident, fmt.Errorf("unmarshal response: %v", err)
	}

	// If the root element isn't signed, there's no reason to inspect these
	// elements. They're not verified.
	if rootElementSigned {
		if st.ssoIssuer != "" && resp.Issuer != nil && resp.Issuer.Issuer != st.ssoIssuer {
			return ident, fmt.Errorf("expected Issuer value %s, got %s", st.ssoIssuer, resp.Issuer.Issuer)
		}

		// Verify InResponseTo value matches the expected ID associated with
		// the RelayState.
		if resp.InResponseTo != inResponseTo {
			return ident, fmt.Errorf("expected InResponseTo value %s, got %s", inResponseTo, resp.InResponseTo)
		}

		// Destination is optional.
		if resp.Destination != "" && resp.Destination != p.redirectURI {
			return ident, fmt.Errorf("expected destination %q got %q", p.redirectURI, resp.Destination)
		}

		// Status is a required element.
		if resp.Status == nil {
			return ident, fmt.Errorf("response did not contain a Status element")
		}

		if err = p.validateStatus(resp.Status); err != nil {
			return ident, err
		}
	}

	assertion := resp.Assertion
	if assertion == nil {
		return ident, fmt.Errorf("response did not contain an assertion")
	}

	// The Assertion's Issuer is checked even when only the Assertion is signed,
	// so a certificate in the CA bundle can't assert for another issuer.
	if st.ssoIssuer != "" && assertion.Issuer.Issuer != st.ssoIssuer {
		if err = p.strictCheck(fmt.Errorf("expected Assertion Issuer value %s, got %s", st.ssoIssuer, assertion.Issuer.Issuer)); err != nil {
			return ident, err
		}
	}

	// Subject is usually optional, but we need it for the user ID, so complain
	// if it's not present.
	subject := assertion.Subject
	if subject == nil {
		return ident, fmt.Errorf("response did not contain a subject")
	}

	// Validate that the response is to the request we originally sent.
	if err = p.validateSubject(subject, inResponseTo); err != nil {
		return ident, err
	}

	// The Web Browser SSO profile (§4.1.4.2) requires a bearer assertion to
	// carry an AudienceRestriction, so Conditions are required unless
	// insecureSkipAudienceRestriction is set (or, for now, strict assertion
	// validation is disabled).
	if assertion.Conditions != nil {
		// Validate that dex is the intended audience of this response.
		if err = p.validateConditions(assertion.Conditions); err != nil {
			return ident, err
		}
	} else if !p.insecureSkipAudienceRestriction {
		if err = p.strictCheck(fmt.Errorf("response did not contain an AudienceRestriction")); err != nil {
			return ident, err
		}
	}

	var nameIDFormat string
	switch {
	case subject.NameID != nil:
		if ident.UserID = subject.NameID.Value; ident.UserID == "" {
			return ident, fmt.Errorf("element NameID does not contain a value")
		}
		nameIDFormat = subject.NameID.Format
	default:
		return ident, fmt.Errorf("subject does not contain an NameID element")
	}

	var sessionIdx string
	if len(assertion.AuthnStatements) > 0 {
		sessionIdx = assertion.AuthnStatements[0].SessionIndex
	}

	// After verifying the assertion, map data in the attribute statements to
	// various user info.
	attributes := assertion.AttributeStatement
	if attributes == nil {
		return ident, fmt.Errorf("response did not contain a AttributeStatement")
	}

	// Log the attribute names we got back from the server. This helps debug
	// configuration errors on the server side, where the SAML server doesn't
	// send us the correct attributes. The values are user data such as email and
	// groups, so they only go to the debug log.
	p.logger.Info("parsed and verified saml response attributes", "names", attributes.names())
	p.logger.Debug("saml response attribute values", "attributes", attributes)

	// Grab the email.
	if ident.Email, _ = attributes.get(p.emailAttr); ident.Email == "" {
		return ident, fmt.Errorf("no attribute with name %q: %s", p.emailAttr, attributes.names())
	}
	// TODO(ericchiang): Does SAML have an email_verified equivalent?
	ident.EmailVerified = true

	// Grab the username.
	if ident.Username, _ = attributes.get(p.usernameAttr); ident.Username == "" {
		return ident, fmt.Errorf("no attribute with name %q: %s", p.usernameAttr, attributes.names())
	}

	if len(p.allowedGroups) == 0 && (!s.Groups || p.groupsAttr == "") {
		// Groups not requested or not configured. We're done.
		return marshalCachedIdentity(ident, nameIDFormat, sessionIdx)
	}

	if len(p.allowedGroups) > 0 && (!s.Groups || p.groupsAttr == "") {
		// allowedGroups set but no groups or groupsAttr. Disallowing.
		return ident, &connector.UserNotInRequiredGroupsError{UserID: ident.UserID, Groups: p.allowedGroups}
	}

	// Grab the groups.
	if p.groupsDelim != "" {
		groupsStr, ok := attributes.get(p.groupsAttr)
		if !ok {
			return ident, fmt.Errorf("no attribute with name %q: %s", p.groupsAttr, attributes.names())
		}
		// TODO(ericchiang): Do we need to further trim whitespace?
		ident.Groups = strings.Split(groupsStr, p.groupsDelim)
	} else {
		groups, ok := attributes.all(p.groupsAttr)
		if !ok {
			return ident, fmt.Errorf("no attribute with name %q: %s", p.groupsAttr, attributes.names())
		}
		ident.Groups = groups
	}

	if len(p.allowedGroups) == 0 {
		// No allowed groups set, just return the ident
		return marshalCachedIdentity(ident, nameIDFormat, sessionIdx)
	}

	// Look for membership in one of the allowed groups
	groupMatches := groups.Filter(ident.Groups, p.allowedGroups)

	if len(groupMatches) == 0 {
		// No group membership matches found, disallowing
		return ident, &connector.UserNotInRequiredGroupsError{UserID: ident.UserID, Groups: p.allowedGroups}
	}

	if p.filterGroups {
		ident.Groups = groupMatches
	}

	// Otherwise, we're good
	return marshalCachedIdentity(ident, nameIDFormat, sessionIdx)
}

// Refresh implements connector.RefreshConnector.
// Since SAML has no native refresh mechanism, this method returns the cached
// identity from the initial SAML assertion stored in ConnectorData.
func (p *provider) Refresh(ctx context.Context, s connector.Scopes, ident connector.Identity) (connector.Identity, error) {
	if len(ident.ConnectorData) == 0 {
		return ident, fmt.Errorf("saml: no connector data available for refresh")
	}

	var ci cachedIdentity
	if err := json.Unmarshal(ident.ConnectorData, &ci); err != nil {
		return ident, fmt.Errorf("saml: failed to unmarshal cached identity: %v", err)
	}

	ident.UserID = ci.UserID
	ident.Username = ci.Username
	ident.PreferredUsername = ci.PreferredUsername
	ident.Email = ci.Email
	ident.EmailVerified = ci.EmailVerified

	// Only populate groups if the client requested the groups scope.
	if s.Groups {
		ident.Groups = ci.Groups
	} else {
		ident.Groups = nil
	}

	return ident, nil
}

// validateStatus verifies that the response has a good status code or
// formats a human readable error based on the bad status.
func (p *provider) validateStatus(status *status) error {
	// StatusCode is mandatory in the Status type
	statusCode := status.StatusCode
	if statusCode == nil {
		return fmt.Errorf("response did not contain a StatusCode")
	}

	if statusCode.Value != statusCodeSuccess {
		parts := strings.Split(statusCode.Value, ":")
		lastPart := parts[len(parts)-1]
		errorMessage := fmt.Sprintf("status code of the Response was not Success, was %q", lastPart)
		statusMessage := status.StatusMessage
		if statusMessage != nil && statusMessage.Value != "" {
			errorMessage += " -> " + statusMessage.Value
		}
		return errors.New(errorMessage)
	}
	return nil
}

// validateSubject ensures the response is to the request we expect.
//
// This is described in the spec "Profiles for the OASIS Security
// Assertion Markup Language" in section 3.3 Bearer.
// see https://www.oasis-open.org/committees/download.php/35389/sstc-saml-profiles-errata-2.0-wd-06-diff.pdf
//
// Some of these fields are optional, but we're going to be strict here since
// we have no other way of guaranteeing that this is actually the response to
// the request we expect.
func (p *provider) validateSubject(subject *subject, inResponseTo string) error {
	// Optional according to the spec, but again, we're going to be strict here.
	if len(subject.SubjectConfirmations) == 0 {
		return fmt.Errorf("subject contained no SubjectConfirmations")
	}

	errs := make([]error, 0, len(subject.SubjectConfirmations))
	// One of these must match our assumptions, not all.
	for _, c := range subject.SubjectConfirmations {
		err := func() error {
			if c.Method != subjectConfirmationMethodBearer {
				return fmt.Errorf("unexpected subject confirmation method: %v", c.Method)
			}

			data := c.SubjectConfirmationData
			if data == nil {
				return fmt.Errorf("no SubjectConfirmationData field found in SubjectConfirmation")
			}
			if data.InResponseTo != inResponseTo {
				return fmt.Errorf("expected SubjectConfirmationData InResponseTo value %q, got %q", inResponseTo, data.InResponseTo)
			}

			notBefore := time.Time(data.NotBefore)
			notOnOrAfter := time.Time(data.NotOnOrAfter)
			now := p.now()
			if !notBefore.IsZero() && before(now, notBefore) {
				return fmt.Errorf("at %s got response that cannot be processed before %s", now, notBefore)
			}
			if !notOnOrAfter.IsZero() && after(now, notOnOrAfter) {
				return fmt.Errorf("at %s got response that cannot be processed because it expired at %s", now, notOnOrAfter)
			}
			if r := data.Recipient; r != "" && r != p.redirectURI {
				return fmt.Errorf("expected Recipient %q got %q", p.redirectURI, r)
			}
			return nil
		}()
		if err == nil {
			// Subject is valid.
			return nil
		}
		errs = append(errs, err)
	}

	if len(errs) == 1 {
		return fmt.Errorf("failed to validate subject confirmation: %v", errs[0])
	}
	return fmt.Errorf("failed to validate subject confirmation: %v", errs)
}

// strictCheck returns err if strict assertion validation is enabled. Otherwise
// it logs err as a warning and returns nil, so existing setups keep working
// until the DEX_SAML_STRICT_ASSERTION_VALIDATION default changes.
func (p *provider) strictCheck(err error) error {
	if p.strictAssertionValidation {
		return err
	}
	p.logger.Warn("accepting a SAML assertion that strict validation would reject; "+
		"set DEX_SAML_STRICT_ASSERTION_VALIDATION=true to reject it, this will become the default", "err", err)
	return nil
}

// validateConditions ensures that dex is the intended audience
// for the request, and not another service provider.
//
// See: https://docs.oasis-open.org/security/saml/v2.0/saml-core-2.0-os.pdf
// "2.3.3 Element <Assertion>"
func (p *provider) validateConditions(conditions *conditions) error {
	// Ensure the conditions haven't expired.
	now := p.now()
	notBefore := time.Time(conditions.NotBefore)
	if !notBefore.IsZero() && before(now, notBefore) {
		return fmt.Errorf("at %s got response that cannot be processed before %s", now, notBefore)
	}

	notOnOrAfter := time.Time(conditions.NotOnOrAfter)
	if !notOnOrAfter.IsZero() && after(now, notOnOrAfter) {
		return fmt.Errorf("at %s got response that cannot be processed because it expired at %s", now, notOnOrAfter)
	}

	// Sometimes, dex's issuer string can be different than the redirect URI,
	// but if dex's issuer isn't explicitly provided assume the redirect URI.
	expAud := p.entityIssuer
	if expAud == "" {
		expAud = p.redirectURI
	}

	if len(conditions.AudienceRestriction) == 0 && !p.insecureSkipAudienceRestriction {
		if err := p.strictCheck(fmt.Errorf("response did not contain an AudienceRestriction")); err != nil {
			return err
		}
	}

	// AudienceRestriction elements indicate the intended audience(s) of an
	// assertion. If dex isn't in these audiences, reject the assertion.
	//
	// Note that if there are multiple AudienceRestriction elements, each must
	// individually contain dex in their audience list.
	for _, r := range conditions.AudienceRestriction {
		values := make([]string, len(r.Audiences))
		issuerInAudiences := false
		for i, aud := range r.Audiences {
			if aud.Value == expAud {
				issuerInAudiences = true
				break
			}
			values[i] = aud.Value
		}

		if !issuerInAudiences {
			return fmt.Errorf("required audience %s was not in Response audiences %s", expAud, values)
		}
	}
	return nil
}

// verifyResponseSig attempts to verify the signature of a SAML response or
// the assertion.
//
// If the root element is properly signed, this method returns it.
//
// The SAML spec requires supporting responses where the root element is
// unverified, but the sub <Assertion> elements are signed. In these cases,
// this method returns rootVerified=false to indicate that the <Assertion>
// elements should be trusted, but all other elements MUST be ignored.
//
// Note: we still don't support multiple <Assertion> tags. If there are
// multiple present this code will only process the first.
func verifyResponseSig(validator *dsig.ValidationContext, data []byte) (signed []byte, rootVerified bool, err error) {
	doc := etree.NewDocument()
	if err = doc.ReadFromBytes(data); err != nil {
		return nil, false, fmt.Errorf("parse document: %v", err)
	}

	response := doc.Root()
	if response == nil {
		return nil, false, fmt.Errorf("parse document: empty root")
	}
	transformedResponse, err := validator.Validate(response)
	if err == nil {
		// Root element is verified, return it.
		doc.SetRoot(transformedResponse)
		signed, err = doc.WriteToBytes()
		return signed, true, err
	}

	// Ensures xmlns are copied down to the assertion element when they are defined in the root
	//
	// TODO: Only select from child elements of the root.
	assertion, err := etreeutils.NSSelectOne(response, "urn:oasis:names:tc:SAML:2.0:assertion", "Assertion")
	if err != nil || assertion == nil {
		return nil, false, fmt.Errorf("response does not contain an Assertion element")
	}
	transformedAssertion, err := validator.Validate(assertion)
	if err != nil {
		return nil, false, fmt.Errorf("response does not contain a valid signature element: %v", err)
	}

	// Verified an assertion but not the response. Can't trust any child elements,
	// except the assertion. Remove them all.
	for _, el := range response.ChildElements() {
		response.RemoveChild(el)
	}

	// We still return the full <Response> element, even though it's unverified
	// because the <Assertion> element is not a valid XML document on its own.
	// It still requires the root element to define things like namespaces.
	response.AddChild(transformedAssertion)
	signed, err = doc.WriteToBytes()
	return signed, false, err
}

// before determines if a given time is before the current time, with an
// allowed clock drift.
func before(now, notBefore time.Time) bool {
	return now.Add(allowedClockDrift).Before(notBefore)
}

// after determines if a given time is after the current time, with an
// allowed clock drift.
func after(now, notOnOrAfter time.Time) bool {
	return now.After(notOnOrAfter.Add(allowedClockDrift))
}

// applyMetadata merges discovered IdP metadata into the provider state. Manually
// configured values always win; discovered values only fill unset fields. The
// validator uses the union of manual and discovered signing certs. The new state
// is only written once all checks pass, so a failed merge leaves the last known
// state fully intact.
func (p *provider) applyMetadata(meta *IdPMetadata) error {
	certs := append([]*x509.Certificate(nil), p.manualCerts...)
	certs = append(certs, meta.SigningCerts...)

	newState := providerState{}

	if !p.insecureSkipSigValidation {
		if len(certs) == 0 {
			return fmt.Errorf("saml: no signing certificates available from metadata")
		}
		newState.validator = p.newValidationContext(certs)
		newState.certs = certs
	}

	if p.manualSSOURL != "" {
		newState.ssoURL = p.manualSSOURL
	} else if ssoURL, ok := meta.ssoEndpoint(bindingPOST); ok && ssoURL != "" {
		if err := validateDiscoveredSSOURL(ssoURL); err != nil {
			return err
		}
		newState.ssoURL = ssoURL
	} else {
		return fmt.Errorf("saml: no SSO endpoint in metadata and ssoURL is not set")
	}

	if p.manualSSOIssuer != "" {
		newState.ssoIssuer = p.manualSSOIssuer
	} else if meta.EntityID != "" {
		newState.ssoIssuer = meta.EntityID
	}

	p.mu.Lock()
	p.state = newState
	p.mu.Unlock()
	return nil
}

// fetchMetadata retrieves the IdP metadata document from the metadata URL.
func (p *provider) fetchMetadata(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("saml: build metadata request: %v", err)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("saml: fetch metadata: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("saml: fetch metadata: unexpected status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBodySize+1))
	if err != nil {
		return nil, fmt.Errorf("saml: read metadata: %v", err)
	}
	if len(data) > maxMetadataBodySize {
		return nil, fmt.Errorf("saml: metadata document exceeds %d bytes", maxMetadataBodySize)
	}
	return data, nil
}

// refresh fetches and applies the latest IdP metadata.
func (p *provider) refresh(ctx context.Context) error {
	data, err := p.fetchMetadata(ctx)
	if err != nil {
		return err
	}
	meta, err := parseMetadata(data)
	if err != nil {
		return err
	}
	return p.applyMetadata(meta)
}

// Start implements connector.LifecycleConnector. It performs an immediate
// metadata fetch and then polls hourly until Close is called or ctx is
// canceled. A failed first fetch is tolerated only when both a manual SSO URL
// and usable signature configuration (manual certificates or
// insecureSkipSignatureValidation) are configured; otherwise Start returns an
// error.
func (p *provider) Start(ctx context.Context) error {
	if p.metadataURL == "" {
		return nil
	}

	p.lifecycleMu.Lock()
	startSeq := p.closeSeq
	p.lifecycleMu.Unlock()

	if err := p.refresh(ctx); err != nil {
		if p.manualSSOURL != "" && (len(p.manualCerts) > 0 || p.insecureSkipSigValidation) {
			p.logger.Warn("failed to fetch SAML metadata; using manual configuration", "err", err)
		} else {
			return fmt.Errorf("saml: failed to fetch metadata: %v", err)
		}
	}

	pollCtx, cancel := context.WithCancel(ctx)

	p.lifecycleMu.Lock()
	if p.closeSeq != startSeq {
		// Close ran while the initial fetch was in progress; do not start a
		// poller that nothing will stop.
		p.lifecycleMu.Unlock()
		cancel()
		return nil
	}
	prevCancel := p.cancel
	p.cancel = cancel
	p.lifecycleMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

	go func() {
		defer cancel()
		ticker := time.NewTicker(p.refreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-ticker.C:
				if err := p.refresh(pollCtx); err != nil {
					p.logger.Warn("failed to refresh SAML metadata; keeping last known configuration", "err", err)
					continue
				}
				p.logger.Info("refreshed SAML metadata")
			}
		}
	}()
	return nil
}

// Close stops the metadata polling goroutine, if any.
func (p *provider) Close() {
	p.lifecycleMu.Lock()
	p.closeSeq++
	cancel := p.cancel
	p.cancel = nil
	p.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// newRequestID generates a random ID suitable for SAML request IDs.
func newRequestID() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("crypto/rand failed: %v", err)
	}
	return fmt.Sprintf("_%x", buf), nil
}

// sloURLsMatch compares two URLs ignoring trailing slashes, with case-insensitive
// scheme/host comparison per RFC 3986 §3.1/§3.2.2. Default-port normalization
// (e.g. https://x → https://x:443) is intentionally NOT performed: SAML IdPs
// typically echo the exact Destination they received, and pretending two URLs
// are equal when an operator wrote them differently in their config tends to
// hide misconfigurations rather than fix them.
func sloURLsMatch(a, b string) bool {
	pa, errA := url.Parse(strings.TrimSpace(a))
	pb, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return strings.TrimSuffix(strings.TrimSpace(a), "/") == strings.TrimSuffix(strings.TrimSpace(b), "/")
	}
	if !strings.EqualFold(pa.Scheme, pb.Scheme) {
		return false
	}
	if !strings.EqualFold(pa.Host, pb.Host) {
		return false
	}
	return strings.TrimSuffix(pa.Path, "/") == strings.TrimSuffix(pb.Path, "/") &&
		pa.RawQuery == pb.RawQuery
}

// logoutState is the connector state of one logout: what LogoutURLWithState
// hands to the server and HandleLogoutCallbackWithState gets back.
type logoutState struct {
	// RequestID is the ID of the outgoing LogoutRequest, which the response
	// must echo in InResponseTo.
	RequestID string `json:"requestId"`
	// Destination is Dex's own logout callback URL, the one the response must
	// be addressed to. It comes from the server, not from the incoming request.
	Destination string `json:"destination"`
}

// LogoutURLWithState builds a SAML LogoutRequest and returns the IdP's SLO
// endpoint URL with the request encoded using HTTP-Redirect binding
// (deflate + base64). The second return value is the logout state: the
// outgoing LogoutRequest ID and Dex's /logout/callback URL. The server
// persists it in storage.LogoutState.ConnectorState and hands it back to
// HandleLogoutCallbackWithState, so InResponseTo is matched against a
// server-side, one-shot value (defeats replay of captured LogoutResponses) and
// Destination against the URL Dex itself announced.
//
// callbackURI is Dex's own /logout/callback URL. SAML doesn't carry it in the
// request (the IdP knows where to send the LogoutResponse via its configured
// SP metadata); it is kept in the state to check the response's Destination.
//
// See: https://docs.oasis-open.org/security/saml/v2.0/saml-bindings-2.0-os.pdf §3.4
// and https://docs.oasis-open.org/security/saml/v2.0/saml-profiles-2.0-os.pdf §4.4.
func (p *provider) LogoutURLWithState(_ context.Context, connectorData []byte, callbackURI string) (string, []byte, error) {
	if p.sloURL == "" {
		return "", nil, nil
	}

	var sd sloSessionData
	if len(connectorData) > 0 {
		if err := json.Unmarshal(connectorData, &sd); err != nil {
			return "", nil, fmt.Errorf("saml: failed to unmarshal session data for logout: %v", err)
		}
	}

	if sd.NameID == "" {
		return "", nil, nil
	}

	if callbackURI == "" {
		return "", nil, errors.New("saml: missing logout callback URI")
	}

	reqID, err := newRequestID()
	if err != nil {
		return "", nil, fmt.Errorf("saml: %v", err)
	}

	req := &logoutRequest{
		ID:           reqID,
		IssueInstant: xmlTime(p.now()),
		Destination:  p.sloURL,
		Issuer:       &issuer{Issuer: p.entityIssuer}, // §4.4.4.1: Issuer is REQUIRED
		NameID: nameID{
			Format: sd.NameIDFormat,
			Value:  sd.NameID,
		},
	}
	if sd.SessionIndex != "" {
		req.SessionIndex = []sessionIndex{{Value: sd.SessionIndex}}
	}

	data, err := xml.Marshal(req)
	if err != nil {
		return "", nil, fmt.Errorf("saml: failed to marshal LogoutRequest: %v", err)
	}

	// HTTP-Redirect binding: deflate then base64-encode.
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return "", nil, fmt.Errorf("saml: failed to create deflate writer: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		return "", nil, fmt.Errorf("saml: failed to deflate LogoutRequest: %v", err)
	}
	if err := fw.Close(); err != nil {
		return "", nil, fmt.Errorf("saml: failed to close deflate writer: %v", err)
	}

	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())

	u, err := url.Parse(p.sloURL)
	if err != nil {
		return "", nil, fmt.Errorf("saml: failed to parse SLO URL: %v", err)
	}

	// We do not emit RelayState. SAML 2.0 Bindings §3.4.3 limits it to 80
	// bytes and Dex correlates the SLO flow through the session cookie +
	// server-side LogoutState; InResponseTo is matched against the request
	// ID we hand back to the server in the state below.
	samlReqEscaped := url.QueryEscape(encoded)
	baseQuery := "SAMLRequest=" + samlReqEscaped

	if p.sloSignKey != nil {
		sigAlgEscaped := url.QueryEscape(defaultRedirectSigAlg)
		signedContent := baseQuery + "&SigAlg=" + sigAlgEscaped
		h := crypto.SHA256.New()
		h.Write([]byte(signedContent))
		sig, err := rsa.SignPKCS1v15(rand.Reader, p.sloSignKey, crypto.SHA256, h.Sum(nil))
		if err != nil {
			return "", nil, fmt.Errorf("saml: sign LogoutRequest redirect binding: %v", err)
		}
		sigB64 := base64.StdEncoding.EncodeToString(sig)
		u.RawQuery = signedContent + "&Signature=" + url.QueryEscape(sigB64)
	} else {
		u.RawQuery = baseQuery
	}

	state, err := json.Marshal(logoutState{RequestID: reqID, Destination: callbackURI})
	if err != nil {
		return "", nil, fmt.Errorf("saml: failed to marshal logout state: %v", err)
	}

	return u.String(), state, nil
}

// HandleLogoutCallbackWithState validates the IdP's LogoutResponse received
// after an SP-initiated logout redirect. The response arrives as a
// SAMLResponse parameter via either GET query (HTTP-Redirect binding:
// deflated + base64) or POST form (HTTP-POST binding: base64 only).
//
// state is the value previously returned by LogoutURLWithState: the outgoing
// LogoutRequest ID and Dex's logout callback URL. The server retrieves it from
// storage.LogoutState.ConnectorState; using a server-side, single-use value
// (instead of an IdP-echoed RelayState) makes InResponseTo replay-resistant
// even when the LogoutResponse is HTTP-POST and RelayState isn't covered by
// the signature.
//
// A response that fails any check below returns a plain error. A response that
// passes them all but reports a failed logout returns
// *connector.UpstreamLogoutStatusError, which is why the status is checked last.
func (p *provider) HandleLogoutCallbackWithState(_ context.Context, r *http.Request, rawState []byte) error {
	st := p.stateSnapshot()

	var state logoutState
	if len(rawState) == 0 {
		return errors.New("saml slo: missing server-side logout state")
	}
	if err := json.Unmarshal(rawState, &state); err != nil {
		return fmt.Errorf("saml slo: invalid server-side logout state: %v", err)
	}
	if state.RequestID == "" || state.Destination == "" {
		return errors.New("saml slo: incomplete server-side logout state")
	}

	var samlResponse string
	switch r.Method {
	case http.MethodGet:
		var err error
		samlResponse, err = redirectSAMLResponse(r.URL.RawQuery)
		if err != nil {
			return fmt.Errorf("saml slo: %v", err)
		}
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSAMLLogoutPOSTBodySize+1))
		if err != nil {
			return fmt.Errorf("saml slo: failed to read form: %w", err)
		}
		if len(body) > maxSAMLLogoutPOSTBodySize {
			return fmt.Errorf("saml slo: POST body exceeds %d bytes", maxSAMLLogoutPOSTBodySize)
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return fmt.Errorf("saml slo: failed to parse form: %w", err)
		}
		samlResponse = form.Get("SAMLResponse")
	default:
		return fmt.Errorf("saml slo: unsupported HTTP method %q", r.Method)
	}

	if samlResponse == "" {
		return fmt.Errorf("saml slo: missing SAMLResponse parameter")
	}
	if len(samlResponse) > base64.StdEncoding.EncodedLen(maxSAMLLogoutResponseSize+1024) {
		return fmt.Errorf("saml slo: encoded SAMLResponse is too large")
	}

	if r.Method == http.MethodGet && len(st.certs) > 0 {
		if err := validateRedirectSignatureWithCerts(r, "SAMLResponse", st.certs); err != nil {
			return fmt.Errorf("saml slo: %v", err)
		}
	}

	compressed, err := base64.StdEncoding.DecodeString(samlResponse)
	if err != nil {
		return fmt.Errorf("saml slo: failed to decode SAMLResponse: %v", err)
	}

	// Per SAML 2.0 Bindings:
	//   §3.4 HTTP-Redirect: SAMLResponse MUST be DEFLATE-encoded, then base64.
	//   §3.5 HTTP-POST:     SAMLResponse is base64 of the raw XML, no DEFLATE.
	// Mixing the two would let a malformed response slip through one path while
	// pretending to satisfy the other, so we treat the binding strictly.
	var rawResp []byte
	if r.Method == http.MethodGet {
		reader := flate.NewReader(bytes.NewReader(compressed))
		rawResp, err = io.ReadAll(io.LimitReader(reader, maxSAMLLogoutResponseSize+1))
		closeErr := reader.Close()
		if err != nil {
			return fmt.Errorf("saml slo: failed to inflate SAMLResponse (HTTP-Redirect binding requires DEFLATE): %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("saml slo: failed to close SAMLResponse inflater: %w", closeErr)
		}
	} else {
		rawResp = compressed
	}
	if len(rawResp) > maxSAMLLogoutResponseSize {
		return fmt.Errorf("saml slo: SAMLResponse exceeds %d bytes after decoding", maxSAMLLogoutResponseSize)
	}

	byteReader := bytes.NewReader(rawResp)
	if xrvErr := xrv.Validate(byteReader); xrvErr != nil {
		return fmt.Errorf("saml slo: %w", xrvErr)
	}

	// The HTTP-POST signature is embedded in the XML. Everything below reads the
	// element the validator vouched for, not the bytes that arrived.
	if r.Method == http.MethodPost && st.validator != nil {
		rawResp, err = validateSignatureWith(st.validator, rawResp)
		if err != nil {
			return fmt.Errorf("saml slo: %v", err)
		}
	}

	var resp logoutResponse
	if err := xml.Unmarshal(rawResp, &resp); err != nil {
		return fmt.Errorf("saml slo: failed to unmarshal LogoutResponse: %v", err)
	}

	if resp.ID == "" {
		return fmt.Errorf("saml slo: LogoutResponse is missing required ID attribute")
	}
	if !resp.Version.present {
		return fmt.Errorf("saml slo: LogoutResponse is missing required Version attribute")
	}
	if resp.Status == nil {
		return fmt.Errorf("saml slo: LogoutResponse is missing required Status element")
	}
	if resp.Status.StatusCode == nil {
		return errors.New("saml slo: LogoutResponse did not contain a StatusCode")
	}

	// SAML Profiles §4.4.4.2 requires Issuer in LogoutResponse.
	if resp.Issuer == nil || resp.Issuer.Issuer == "" {
		return fmt.Errorf("saml slo: LogoutResponse is missing required Issuer element")
	}
	if st.ssoIssuer != "" && resp.Issuer.Issuer != st.ssoIssuer {
		return fmt.Errorf("saml slo: expected Issuer value %q, got %q", st.ssoIssuer, resp.Issuer.Issuer)
	}

	issueInstant := time.Time(resp.IssueInstant)
	if issueInstant.IsZero() {
		return fmt.Errorf("saml slo: LogoutResponse is missing required IssueInstant attribute")
	}
	now := p.now()
	if before(now, issueInstant) {
		return fmt.Errorf("saml slo: LogoutResponse IssueInstant %s is in the future (now: %s)", issueInstant, now)
	}
	const maxAge = 5 * time.Minute
	if now.After(issueInstant.Add(maxAge + allowedClockDrift)) {
		return fmt.Errorf("saml slo: LogoutResponse IssueInstant %s is too old (now: %s)", issueInstant, now)
	}

	// SAML Bindings §3.4.5.2 and §3.5.5.2: a signed message carries the Destination
	// it was sent to. Compare it with the callback URL Dex announced, never with
	// the URL of the incoming request, whose host and scheme the sender controls.
	if resp.Destination == "" {
		return errors.New("saml slo: LogoutResponse is missing required Destination attribute")
	}
	if !sloURLsMatch(resp.Destination, state.Destination) {
		return fmt.Errorf("saml slo: expected Destination %q, got %q", state.Destination, resp.Destination)
	}

	// Match InResponseTo against the one-shot request ID the server kept in
	// LogoutState.ConnectorState.
	if resp.InResponseTo != state.RequestID {
		return fmt.Errorf("saml slo: InResponseTo mismatch: expected %q, got %q", state.RequestID, resp.InResponseTo)
	}

	// The response passed every check this connector is configured to make (the
	// signature too, unless insecureSkipSignatureValidation is set), so a failure
	// status is taken as the IdP's honest answer and not a reason to distrust it.
	if err := p.validateStatus(resp.Status); err != nil {
		return &connector.UpstreamLogoutStatusError{
			Status:  resp.Status.StatusCode.Value,
			Message: responseStatusMessage(resp.Status),
		}
	}

	return nil
}

// responseStatusMessage returns the human readable StatusMessage of a SAML status, if any.
func responseStatusMessage(s *status) string {
	if s.StatusMessage == nil {
		return ""
	}
	return s.StatusMessage.Value
}

// redirectSigAlgToHash maps XML Signature algorithm URIs used in SAML HTTP-Redirect
// binding to Go crypto.Hash values. Only RSA algorithms are supported.
// See: https://www.w3.org/TR/xmldsig-core1/#sec-AlgID
var redirectSigAlgToHash = map[string]crypto.Hash{
	"http://www.w3.org/2000/09/xmldsig#rsa-sha1":        crypto.SHA1,
	"http://www.w3.org/2001/04/xmldsig-more#rsa-sha256": crypto.SHA256,
	"http://www.w3.org/2001/04/xmldsig-more#rsa-sha384": crypto.SHA384,
	"http://www.w3.org/2001/04/xmldsig-more#rsa-sha512": crypto.SHA512,
}

// rawQueryParam extracts the raw (still URL-encoded) value of a query parameter
// from a raw query string. This is needed for SAML HTTP-Redirect binding signature
// validation, which signs over the URL-encoded parameter values.
func rawQueryParam(rawQuery, key string) (string, bool) {
	prefix := key + "="
	for rawQuery != "" {
		var pair string
		if i := strings.IndexByte(rawQuery, '&'); i >= 0 {
			pair, rawQuery = rawQuery[:i], rawQuery[i+1:]
		} else {
			pair, rawQuery = rawQuery, ""
		}
		if strings.HasPrefix(pair, prefix) {
			return pair[len(prefix):], true
		}
	}
	return "", false
}

// redirectSAMLResponse returns the decoded SAMLResponse of an HTTP-Redirect
// callback. The binding signature covers the raw query values, so the payload is
// taken from that same raw value. A query that names any of the signed parameters
// more than once, under any spelling of the name (SAML%52esponse is SAMLResponse),
// is refused: otherwise the signature check and the parser could read different
// copies, and the parser would see a response nobody signed.
func redirectSAMLResponse(rawQuery string) (string, error) {
	seen := make(map[string]bool)
	for _, pair := range strings.Split(rawQuery, "&") {
		name, _, _ := strings.Cut(pair, "=")
		name, err := url.QueryUnescape(name)
		if err != nil {
			return "", fmt.Errorf("invalid query parameter name: %v", err)
		}
		switch name {
		case "SAMLResponse", "RelayState", "SigAlg", "Signature":
			if seen[name] {
				return "", fmt.Errorf("query parameter %s is given more than once", name)
			}
			seen[name] = true
		}
	}

	raw, ok := rawQueryParam(rawQuery, "SAMLResponse")
	if !ok {
		return "", nil
	}
	value, err := url.QueryUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("failed to decode SAMLResponse: %v", err)
	}
	return value, nil
}

// validateRedirectSignature verifies the query-string signature used in SAML
// HTTP-Redirect binding. Unlike HTTP-POST where the signature is embedded in
// the XML (<ds:Signature>), HTTP-Redirect carries it as Signature and SigAlg
// query parameters. The signed content is reconstructed per SAML 2.0 Bindings
// Section 3.4.4.1: SAMLRequest or SAMLResponse, then optional RelayState, then
// SigAlg (using the original URL-encoded values).
func (p *provider) validateRedirectSignature(r *http.Request, samlMsgParam string) error {
	return validateRedirectSignatureWithCerts(r, samlMsgParam, p.stateSnapshot().certs)
}

func validateRedirectSignatureWithCerts(r *http.Request, samlMsgParam string, certs []*x509.Certificate) error {
	rawQuery := r.URL.RawQuery

	sigEncoded, ok := rawQueryParam(rawQuery, "Signature")
	if !ok || sigEncoded == "" {
		return fmt.Errorf("missing Signature query parameter")
	}

	sigAlgEncoded, ok := rawQueryParam(rawQuery, "SigAlg")
	if !ok || sigAlgEncoded == "" {
		return fmt.Errorf("missing SigAlg query parameter")
	}

	sigAlg, err := url.QueryUnescape(sigAlgEncoded)
	if err != nil {
		return fmt.Errorf("failed to decode SigAlg: %v", err)
	}

	hashAlg, ok := redirectSigAlgToHash[sigAlg]
	if !ok {
		return fmt.Errorf("unsupported signature algorithm: %s", sigAlg)
	}

	// Reconstruct the signed content in the spec-mandated order.
	var parts []string
	if v, ok := rawQueryParam(rawQuery, samlMsgParam); ok {
		parts = append(parts, samlMsgParam+"="+v)
	}
	if v, ok := rawQueryParam(rawQuery, "RelayState"); ok {
		parts = append(parts, "RelayState="+v)
	}
	parts = append(parts, "SigAlg="+sigAlgEncoded)
	signedContent := strings.Join(parts, "&")

	sigB64, err := url.QueryUnescape(sigEncoded)
	if err != nil {
		return fmt.Errorf("failed to URL-decode Signature: %v", err)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("failed to base64-decode Signature: %v", err)
	}

	h := hashAlg.New()
	h.Write([]byte(signedContent))
	hashed := h.Sum(nil)

	for _, cert := range certs {
		rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			continue
		}
		if rsa.VerifyPKCS1v15(rsaPub, hashAlg, hashed, sig) == nil {
			return nil
		}
	}

	return fmt.Errorf("redirect binding signature validation failed")
}

// validateSignature validates the XML digital signature of the given raw XML
// and returns the document rebuilt from the element the validator verified.
// Callers must read the returned bytes and not rawXML.
func (p *provider) validateSignature(rawXML []byte) ([]byte, error) {
	return validateSignatureWith(p.stateSnapshot().validator, rawXML)
}

func validateSignatureWith(validator *dsig.ValidationContext, rawXML []byte) ([]byte, error) {
	if validator == nil {
		return nil, fmt.Errorf("signature validation unavailable (no validator configured)")
	}

	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(rawXML); err != nil {
		return nil, fmt.Errorf("failed to parse XML: %v", err)
	}

	root := doc.Root()
	if root == nil {
		return nil, fmt.Errorf("empty XML document")
	}

	transformed, err := validator.Validate(root)
	if err != nil {
		return nil, fmt.Errorf("signature validation failed: %v", err)
	}

	doc.SetRoot(transformed)
	signed, err := doc.WriteToBytes()
	if err != nil {
		return nil, fmt.Errorf("failed to serialize verified XML: %v", err)
	}
	return signed, nil
}
