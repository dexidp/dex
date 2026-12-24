package saml

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/kylelemons/godebug/pretty"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/dexidp/dex/connector"
)

func redirectBindingEncode(t *testing.T, xmlPayload string) string {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("deflate writer: %v", err)
	}
	if _, err := fw.Write([]byte(xmlPayload)); err != nil {
		t.Fatalf("deflate write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("deflate close: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// responseTest maps a SAML 2.0 response object to a set of expected values.
//
// Tests are defined in the "testdata" directory and are self-signed using xmlsec1.
//
// To add a new test, define a new, unsigned SAML 2.0 response that exercises some
// case, then sign it using the "testdata/gen.sh" script.
//
//	cp testdata/good-resp.tmpl testdata/( testname ).tmpl
//	vim ( testname ).tmpl # Modify your template for your test case.
//	vim testdata/gen.sh   # Add a xmlsec1 command to the generation script.
//	./testdata/gen.sh     # Sign your template.
//
// To install xmlsec1 on Fedora run:
//
//	sudo dnf install xmlsec1 xmlsec1-openssl
//
// On mac:
//
//	brew install Libxmlsec1
type responseTest struct {
	// CA file and XML file of the response.
	caFile   string
	respFile string

	// Values that should be used to validate the signature.
	now          string
	inResponseTo string
	redirectURI  string
	entityIssuer string
	ssoIssuer    string

	insecureSkipAudienceRestriction bool

	// If nil, logs are discarded.
	logger *slog.Logger

	// Attribute customization.
	usernameAttr  string
	emailAttr     string
	groupsAttr    string
	allowedGroups []string
	filterGroups  bool

	// Expected outcome of the test.
	wantErr bool
	// If set, the error must contain this string.
	wantErrContains string
	wantIdent       connector.Identity
}

func TestGoodResponse(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/good-resp.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
		},
	}
	test.run(t)
}

func TestGroups(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/good-resp.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		groupsAttr:   "groups",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{"Admins", "Everyone"},
		},
	}
	test.run(t)
}

func TestGroupsWhitelist(t *testing.T) {
	test := responseTest{
		caFile:        "testdata/ca.crt",
		respFile:      "testdata/good-resp.xml",
		now:           "2017-04-04T04:34:59.330Z",
		usernameAttr:  "Name",
		emailAttr:     "email",
		groupsAttr:    "groups",
		allowedGroups: []string{"Admins"},
		inResponseTo:  "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:   "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{"Admins", "Everyone"},
		},
	}
	test.run(t)
}

func TestGroupsWhitelistWithFiltering(t *testing.T) {
	test := responseTest{
		caFile:        "testdata/ca.crt",
		respFile:      "testdata/good-resp.xml",
		now:           "2017-04-04T04:34:59.330Z",
		usernameAttr:  "Name",
		emailAttr:     "email",
		groupsAttr:    "groups",
		allowedGroups: []string{"Admins"},
		filterGroups:  true,
		inResponseTo:  "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:   "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{"Admins"}, // "Everyone" is filtered
		},
	}
	test.run(t)
}

func TestGroupsWhitelistEmpty(t *testing.T) {
	test := responseTest{
		caFile:        "testdata/ca.crt",
		respFile:      "testdata/good-resp.xml",
		now:           "2017-04-04T04:34:59.330Z",
		usernameAttr:  "Name",
		emailAttr:     "email",
		groupsAttr:    "groups",
		allowedGroups: []string{},
		inResponseTo:  "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:   "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{"Admins", "Everyone"},
		},
	}
	test.run(t)
}

func TestGroupsWhitelistDisallowed(t *testing.T) {
	test := responseTest{
		wantErr:       true,
		caFile:        "testdata/ca.crt",
		respFile:      "testdata/good-resp.xml",
		now:           "2017-04-04T04:34:59.330Z",
		usernameAttr:  "Name",
		emailAttr:     "email",
		groupsAttr:    "groups",
		allowedGroups: []string{"Nope"},
		inResponseTo:  "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:   "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{"Admins", "Everyone"},
		},
	}
	test.run(t)
}

func TestGroupsWhitelistDisallowedNoGroupsOnIdent(t *testing.T) {
	test := responseTest{
		wantErr:       true,
		caFile:        "testdata/ca.crt",
		respFile:      "testdata/good-resp.xml",
		now:           "2017-04-04T04:34:59.330Z",
		usernameAttr:  "Name",
		emailAttr:     "email",
		groupsAttr:    "groups",
		allowedGroups: []string{"Nope"},
		inResponseTo:  "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:   "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
			Groups:        []string{},
		},
	}
	test.run(t)
}

// TestOkta tests against an actual response from Okta.
func TestOkta(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/okta-ca.pem",
		respFile:     "testdata/okta-resp.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
		},
	}
	test.run(t)
}

func TestBadStatus(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/bad-status.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

func TestInvalidCA(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/bad-ca.crt", // Not the CA that signed this response.
		respFile:     "testdata/good-resp.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

func TestUnsignedResponse(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/good-resp.tmpl", // Use the unsigned template, not the signed document.
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

func TestExpiredAssertion(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/assertion-signed.xml",
		now:          "2020-04-04T04:34:59.330Z", // Assertion has expired.
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

// TestAssertionSignedNotResponse ensures the connector validates SAML 2.0
// responses where the assertion is signed but the root element, the
// response, isn't.
func TestAssertionSignedNotResponse(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/assertion-signed.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
		},
	}
	test.run(t)
}

func TestInvalidSubjectInResponseTo(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/assertion-signed.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "invalid-id", // Bad InResponseTo value.
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

func TestInvalidSubjectRecipient(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/assertion-signed.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://bad.com/dex/callback", // Doesn't match Recipient value.
		wantErr:      true,
	}
	test.run(t)
}

func TestInvalidAssertionAudience(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/assertion-signed.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		// EntityIssuer overrides RedirectURI when determining the expected
		// audience. In this case, ensure the audience is invalid.
		entityIssuer: "http://localhost:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

// TestTwoAssertionFirstSigned tries to catch an edge case where an attacker
// provides a second assertion that's not signed.
func TestTwoAssertionFirstSigned(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/two-assertions-first-signed.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantIdent: connector.Identity{
			UserID:        "eric.chiang+okta@coreos.com",
			Username:      "Eric",
			Email:         "eric.chiang+okta@coreos.com",
			EmailVerified: true,
		},
	}
	test.run(t)
}

func TestTamperedResponseNameID(t *testing.T) {
	test := responseTest{
		caFile:       "testdata/ca.crt",
		respFile:     "testdata/tampered-resp.xml",
		now:          "2017-04-04T04:34:59.330Z",
		usernameAttr: "Name",
		emailAttr:    "email",
		inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
		redirectURI:  "http://127.0.0.1:5556/dex/callback",
		wantErr:      true,
	}
	test.run(t)
}

// signedAssertionResponse returns a copy of testdata/assertion-signed.tmpl with
// edit applied to the Assertion, which is then signed with testdata/ca.key. The
// Response itself is left unsigned.
func signedAssertionResponse(t *testing.T, edit func(assertion *etree.Element)) string {
	t.Helper()
	doc := etree.NewDocument()
	if err := doc.ReadFromFile("testdata/assertion-signed.tmpl"); err != nil {
		t.Fatal(err)
	}
	assertion := doc.FindElement("/Response/Assertion")
	if assertion == nil {
		t.Fatal("template has no Assertion element")
	}
	// Drop the xmlsec1 signature template, goxmldsig adds its own.
	assertion.RemoveChild(assertion.SelectElement("Signature"))
	if edit != nil {
		edit(assertion)
	}

	tlsCert, err := tls.LoadX509KeyPair("testdata/ca.crt", "testdata/ca.key")
	if err != nil {
		t.Fatal(err)
	}
	ctx := dsig.NewDefaultSigningContext(dsig.TLSCertKeyStore(tlsCert))
	// Exclusive canonicalization, as in the xmlsec1 fixtures, so the signature
	// doesn't depend on namespaces declared on the unsigned Response.
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	signed, err := ctx.SignEnveloped(assertion)
	if err != nil {
		t.Fatal(err)
	}
	doc.Root().InsertChildAt(assertion.Index(), signed)
	doc.Root().RemoveChild(assertion)

	path := filepath.Join(t.TempDir(), "resp.xml")
	if err := doc.WriteToFile(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAssertionIssuerAndAudience covers responses where only the Assertion is
// signed, so the Assertion's own Issuer and AudienceRestriction are what count,
// with DEX_SAML_STRICT_ASSERTION_VALIDATION enabled and disabled.
func TestAssertionIssuerAndAudience(t *testing.T) {
	const oktaIssuer = "http://www.okta.com/exk91cb99lKkKSYoy0h7"

	setIssuer := func(v string) func(*etree.Element) {
		return func(a *etree.Element) { a.SelectElement("Issuer").SetText(v) }
	}
	removeConditions := func(a *etree.Element) {
		a.RemoveChild(a.SelectElement("Conditions"))
	}
	removeAudienceRestriction := func(a *etree.Element) {
		c := a.SelectElement("Conditions")
		c.RemoveChild(c.SelectElement("AudienceRestriction"))
	}
	setAudience := func(v string) func(*etree.Element) {
		return func(a *etree.Element) {
			a.FindElement("Conditions/AudienceRestriction/Audience").SetText(v)
		}
	}

	tests := []struct {
		name      string
		edit      func(*etree.Element)
		ssoIssuer string
		skipAud   bool
		strict    bool
		// Substring of the expected error, empty if the login should succeed.
		wantErr string
		// Whether the non-strict warning should be logged.
		wantWarn bool
	}{
		{name: "strict: matching issuer and audience", ssoIssuer: oktaIssuer, strict: true},
		{name: "strict: wrong assertion issuer", edit: setIssuer("http://evil.example.com"), ssoIssuer: oktaIssuer, wantErr: "expected Assertion Issuer", strict: true},
		{name: "strict: empty assertion issuer", edit: setIssuer(""), ssoIssuer: oktaIssuer, wantErr: "expected Assertion Issuer", strict: true},
		{name: "strict: assertion issuer not checked without ssoIssuer", edit: setIssuer("http://evil.example.com"), strict: true},
		{name: "strict: no conditions", edit: removeConditions, wantErr: "did not contain an AudienceRestriction", strict: true},
		{name: "strict: no audience restriction", edit: removeAudienceRestriction, wantErr: "did not contain an AudienceRestriction", strict: true},
		{name: "strict: no conditions with opt-out", edit: removeConditions, skipAud: true, strict: true},
		{name: "strict: no audience restriction with opt-out", edit: removeAudienceRestriction, skipAud: true, strict: true},
		{name: "strict: wrong audience", edit: setAudience("http://other-sp.example.com"), wantErr: "required audience", strict: true},
		{name: "strict: wrong audience with opt-out", edit: setAudience("http://other-sp.example.com"), skipAud: true, wantErr: "required audience", strict: true},
		{name: "lax: matching issuer and audience", ssoIssuer: oktaIssuer},
		{name: "lax: wrong assertion issuer", edit: setIssuer("http://evil.example.com"), ssoIssuer: oktaIssuer, wantWarn: true},
		{name: "lax: no conditions", edit: removeConditions, wantWarn: true},
		{name: "lax: no audience restriction", edit: removeAudienceRestriction, wantWarn: true},
		{name: "lax: no conditions with opt-out", edit: removeConditions, skipAud: true},
		{name: "lax: wrong audience", edit: setAudience("http://other-sp.example.com"), wantErr: "required audience"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEX_SAML_STRICT_ASSERTION_VALIDATION", strconv.FormatBool(tc.strict))
			var logs bytes.Buffer
			test := responseTest{
				logger:       slog.New(slog.NewTextHandler(&logs, nil)),
				caFile:       "testdata/ca.crt",
				respFile:     signedAssertionResponse(t, tc.edit),
				now:          "2017-04-04T04:34:59.330Z",
				usernameAttr: "Name",
				emailAttr:    "email",
				inResponseTo: "6zmm5mguyebwvajyf2sdwwcw6m",
				redirectURI:  "http://127.0.0.1:5556/dex/callback",
				ssoIssuer:    tc.ssoIssuer,

				insecureSkipAudienceRestriction: tc.skipAud,

				wantErr:         tc.wantErr != "",
				wantErrContains: tc.wantErr,
			}
			if tc.wantErr == "" {
				test.wantIdent = connector.Identity{
					UserID:        "eric.chiang+okta@coreos.com",
					Username:      "Eric",
					Email:         "eric.chiang+okta@coreos.com",
					EmailVerified: true,
				}
			}
			test.run(t)
			if gotWarn := strings.Contains(logs.String(), "DEX_SAML_STRICT_ASSERTION_VALIDATION"); gotWarn != tc.wantWarn {
				t.Errorf("warning logged = %v, want %v; logs:\n%s", gotWarn, tc.wantWarn, logs.String())
			}
		})
	}
}

func loadCert(ca string) (*x509.Certificate, error) {
	data, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("ca file didn't contain any PEM data")
	}
	return x509.ParseCertificate(block.Bytes)
}

func (r responseTest) run(t *testing.T) {
	c := Config{
		CA:            r.caFile,
		UsernameAttr:  r.usernameAttr,
		EmailAttr:     r.emailAttr,
		GroupsAttr:    r.groupsAttr,
		RedirectURI:   r.redirectURI,
		EntityIssuer:  r.entityIssuer,
		SSOIssuer:     r.ssoIssuer,
		AllowedGroups: r.allowedGroups,
		FilterGroups:  r.filterGroups,

		InsecureSkipAudienceRestriction: r.insecureSkipAudienceRestriction,

		// Never logging in, don't need this.
		SSOURL: "http://foo.bar/",
	}
	now, err := time.Parse(timeFormat, r.now)
	if err != nil {
		t.Fatalf("parse test time: %v", err)
	}

	logger := r.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	conn, err := c.openConnector(logger)
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return now }
	st := conn.stateSnapshot()
	if st.validator != nil && len(st.certs) > 0 {
		st.validator.Clock = dsig.NewFakeClockAt(st.certs[0].NotBefore.Add(time.Hour))
	}
	resp, err := os.ReadFile(r.respFile)
	if err != nil {
		t.Fatal(err)
	}
	samlResp := base64.StdEncoding.EncodeToString(resp)

	scopes := connector.Scopes{
		OfflineAccess: false,
		Groups:        true,
	}
	ident, err := conn.HandlePOST(scopes, samlResp, r.inResponseTo)
	if err != nil {
		if !r.wantErr {
			t.Fatalf("handle response: %v", err)
		}
		if !strings.Contains(err.Error(), r.wantErrContains) {
			t.Fatalf("expected error containing %q, got: %v", r.wantErrContains, err)
		}
		return
	}

	if r.wantErr {
		t.Fatalf("wanted error")
	}
	sort.Strings(ident.Groups)
	sort.Strings(r.wantIdent.Groups)

	// Verify ConnectorData contains valid cached identity, then clear it
	// for the main identity comparison (ConnectorData is an implementation
	// detail of refresh token support).
	if len(ident.ConnectorData) > 0 {
		var ci cachedIdentity
		if err := json.Unmarshal(ident.ConnectorData, &ci); err != nil {
			t.Fatalf("failed to unmarshal ConnectorData: %v", err)
		}
		if ci.UserID != ident.UserID {
			t.Errorf("cached identity UserID mismatch: got %q, want %q", ci.UserID, ident.UserID)
		}
		if ci.Email != ident.Email {
			t.Errorf("cached identity Email mismatch: got %q, want %q", ci.Email, ident.Email)
		}
	}
	ident.ConnectorData = nil

	if diff := pretty.Compare(ident, r.wantIdent); diff != "" {
		t.Error(diff)
	}
}

func TestConfigMetadataFields(t *testing.T) {
	cfg := Config{}
	if err := json.Unmarshal([]byte(`{"metadataURL":"https://idp.example.com/metadata"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.MetadataURL != "https://idp.example.com/metadata" {
		t.Errorf("expected metadataURL to be parsed, got %q", cfg.MetadataURL)
	}
}

func TestConfigCAData(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	validPEM, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	valid2ndPEM, err := os.ReadFile("testdata/okta-ca.pem")
	if err != nil {
		t.Fatal(err)
	}

	// copy helper, avoid messing with the byte slice among different cases
	c := func(bs []byte) []byte {
		return append([]byte(nil), bs...)
	}

	tests := []struct {
		name    string
		caData  []byte
		wantErr bool
	}{
		{
			name:   "one valid PEM entry",
			caData: c(validPEM),
		},
		{
			name:   "one valid PEM entry with trailing newline",
			caData: append(c(validPEM), []byte("\n")...),
		},
		{
			name:   "one valid PEM entry with trailing spaces",
			caData: append(c(validPEM), []byte("   ")...),
		},
		{
			name:   "one valid PEM entry with two trailing newlines",
			caData: append(c(validPEM), []byte("\n\n")...),
		},
		{
			name:   "two valid PEM entries",
			caData: append(c(validPEM), c(valid2ndPEM)...),
		},
		{
			name:   "two valid PEM entries with newline in between",
			caData: append(append(c(validPEM), []byte("\n")...), c(valid2ndPEM)...),
		},
		{
			name:   "two valid PEM entries with trailing newline",
			caData: append(c(valid2ndPEM), append(c(validPEM), []byte("\n")...)...),
		},
		{
			name:    "empty",
			caData:  []byte{},
			wantErr: true,
		},
		{
			name:    "one valid PEM entry with trailing data",
			caData:  append(c(validPEM), []byte("yaddayadda")...),
			wantErr: true,
		},
		{
			name:    "one valid PEM entry with bad data before",
			caData:  append([]byte("yaddayadda"), c(validPEM)...),
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{
				CAData:       tc.caData,
				UsernameAttr: "user",
				EmailAttr:    "email",
				RedirectURI:  "http://127.0.0.1:5556/dex/callback",
				SSOURL:       "http://foo.bar/",
			}
			_, err := (&c).Open("samltest", logger)
			if tc.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
			} else if err != nil {
				t.Errorf("expected no error, got %v", err)
			}
		})
	}
}

// Deprecated: Use testing framework established above.
func runVerify(t *testing.T, ca string, resp string, shouldSucceed bool) {
	cert, err := loadCert(ca)
	if err != nil {
		t.Fatal(err)
	}
	s := certStore{[]*x509.Certificate{cert}}

	validator := dsig.NewDefaultValidationContext(s)
	validator.Clock = dsig.NewFakeClockAt(cert.NotBefore.Add(time.Hour))

	data, err := os.ReadFile(resp)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := verifyResponseSig(validator, data); err != nil {
		if shouldSucceed {
			t.Fatal(err)
		}
	} else {
		if !shouldSucceed {
			t.Fatalf("expected an invalid signature but verification has been successful")
		}
	}
}

func TestVerify(t *testing.T) {
	runVerify(t, "testdata/okta-ca.pem", "testdata/okta-resp.xml", true)
}

func TestVerifyUnsignedMessageAndSignedAssertionWithRootXmlNs(t *testing.T) {
	runVerify(t, "testdata/oam-ca.pem", "testdata/oam-resp.xml", true)
}

func TestVerifySignedMessageAndUnsignedAssertion(t *testing.T) {
	runVerify(t, "testdata/idp-cert.pem", "testdata/idp-resp-signed-message.xml", true)
}

func TestVerifyUnsignedMessageAndSignedAssertion(t *testing.T) {
	runVerify(t, "testdata/idp-cert.pem", "testdata/idp-resp-signed-assertion.xml", true)
}

func TestVerifySignedMessageAndSignedAssertion(t *testing.T) {
	runVerify(t, "testdata/idp-cert.pem", "testdata/idp-resp-signed-message-and-assertion.xml", true)
}

func TestVerifyUnsignedMessageAndUnsignedAssertion(t *testing.T) {
	runVerify(t, "testdata/idp-cert.pem", "testdata/idp-resp.xml", false)
}

func TestSAMLRefresh(t *testing.T) {
	// Create a provider using the same pattern as existing tests.
	c := Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		GroupsAttr:   "groups",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}

	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SuccessfulRefresh", func(t *testing.T) {
		ci := cachedIdentity{
			UserID:            "test-user-id",
			Username:          "testuser",
			PreferredUsername: "testuser",
			Email:             "test@example.com",
			EmailVerified:     true,
			Groups:            []string{"group1", "group2"},
		}
		connectorData, err := json.Marshal(ci)
		if err != nil {
			t.Fatal(err)
		}

		ident := connector.Identity{
			UserID:        "old-id",
			Username:      "old-name",
			ConnectorData: connectorData,
		}

		refreshed, err := conn.Refresh(context.Background(), connector.Scopes{Groups: true}, ident)
		if err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}

		if refreshed.UserID != "test-user-id" {
			t.Errorf("expected UserID %q, got %q", "test-user-id", refreshed.UserID)
		}
		if refreshed.Username != "testuser" {
			t.Errorf("expected Username %q, got %q", "testuser", refreshed.Username)
		}
		if refreshed.PreferredUsername != "testuser" {
			t.Errorf("expected PreferredUsername %q, got %q", "testuser", refreshed.PreferredUsername)
		}
		if refreshed.Email != "test@example.com" {
			t.Errorf("expected Email %q, got %q", "test@example.com", refreshed.Email)
		}
		if !refreshed.EmailVerified {
			t.Error("expected EmailVerified to be true")
		}
		if len(refreshed.Groups) != 2 || refreshed.Groups[0] != "group1" || refreshed.Groups[1] != "group2" {
			t.Errorf("expected groups [group1, group2], got %v", refreshed.Groups)
		}
		// ConnectorData should be preserved through refresh
		if len(refreshed.ConnectorData) == 0 {
			t.Error("expected ConnectorData to be preserved")
		}
	})

	t.Run("RefreshPreservesConnectorData", func(t *testing.T) {
		ci := cachedIdentity{
			UserID:        "user-123",
			Username:      "alice",
			Email:         "alice@example.com",
			EmailVerified: true,
		}
		connectorData, err := json.Marshal(ci)
		if err != nil {
			t.Fatal(err)
		}

		ident := connector.Identity{
			UserID:        "old-id",
			ConnectorData: connectorData,
		}

		refreshed, err := conn.Refresh(context.Background(), connector.Scopes{}, ident)
		if err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}

		// Verify the refreshed identity can be refreshed again (round-trip)
		var roundTrip cachedIdentity
		if err := json.Unmarshal(refreshed.ConnectorData, &roundTrip); err != nil {
			t.Fatalf("failed to unmarshal ConnectorData after refresh: %v", err)
		}
		if roundTrip.UserID != "user-123" {
			t.Errorf("round-trip UserID mismatch: got %q, want %q", roundTrip.UserID, "user-123")
		}
	})

	t.Run("EmptyConnectorData", func(t *testing.T) {
		ident := connector.Identity{
			UserID:        "test-id",
			ConnectorData: nil,
		}
		_, err := conn.Refresh(context.Background(), connector.Scopes{}, ident)
		if err == nil {
			t.Error("expected error for empty ConnectorData")
		}
	})

	t.Run("InvalidJSON", func(t *testing.T) {
		ident := connector.Identity{
			UserID:        "test-id",
			ConnectorData: []byte("not-json"),
		}
		_, err := conn.Refresh(context.Background(), connector.Scopes{}, ident)
		if err == nil {
			t.Error("expected error for invalid JSON")
		}
	})

	t.Run("HandlePOSTThenRefresh", func(t *testing.T) {
		// Full integration: HandlePOST → get ConnectorData → Refresh → verify identity
		now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
		if err != nil {
			t.Fatal(err)
		}
		conn.now = func() time.Time { return now }

		resp, err := os.ReadFile("testdata/good-resp.xml")
		if err != nil {
			t.Fatal(err)
		}
		samlResp := base64.StdEncoding.EncodeToString(resp)

		scopes := connector.Scopes{
			OfflineAccess: true,
			Groups:        true,
		}
		ident, err := conn.HandlePOST(scopes, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
		if err != nil {
			t.Fatalf("HandlePOST failed: %v", err)
		}

		if len(ident.ConnectorData) == 0 {
			t.Fatal("expected ConnectorData to be set after HandlePOST")
		}

		// Now refresh using the ConnectorData from HandlePOST
		refreshed, err := conn.Refresh(context.Background(), scopes, ident)
		if err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}

		if refreshed.UserID != ident.UserID {
			t.Errorf("UserID mismatch: got %q, want %q", refreshed.UserID, ident.UserID)
		}
		if refreshed.Username != ident.Username {
			t.Errorf("Username mismatch: got %q, want %q", refreshed.Username, ident.Username)
		}
		if refreshed.Email != ident.Email {
			t.Errorf("Email mismatch: got %q, want %q", refreshed.Email, ident.Email)
		}
		if refreshed.EmailVerified != ident.EmailVerified {
			t.Errorf("EmailVerified mismatch: got %v, want %v", refreshed.EmailVerified, ident.EmailVerified)
		}
		sort.Strings(refreshed.Groups)
		sort.Strings(ident.Groups)
		if len(refreshed.Groups) != len(ident.Groups) {
			t.Errorf("Groups length mismatch: got %d, want %d", len(refreshed.Groups), len(ident.Groups))
		}
		for i := range ident.Groups {
			if i < len(refreshed.Groups) && refreshed.Groups[i] != ident.Groups[i] {
				t.Errorf("Groups[%d] mismatch: got %q, want %q", i, refreshed.Groups[i], ident.Groups[i])
			}
		}
	})

	t.Run("HandlePOSTThenDoubleRefresh", func(t *testing.T) {
		// Verify that refresh tokens can be chained: HandlePOST → Refresh → Refresh
		now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
		if err != nil {
			t.Fatal(err)
		}
		conn.now = func() time.Time { return now }

		resp, err := os.ReadFile("testdata/good-resp.xml")
		if err != nil {
			t.Fatal(err)
		}
		samlResp := base64.StdEncoding.EncodeToString(resp)

		scopes := connector.Scopes{OfflineAccess: true, Groups: true}
		ident, err := conn.HandlePOST(scopes, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
		if err != nil {
			t.Fatalf("HandlePOST failed: %v", err)
		}

		// First refresh
		refreshed1, err := conn.Refresh(context.Background(), scopes, ident)
		if err != nil {
			t.Fatalf("first Refresh failed: %v", err)
		}
		if len(refreshed1.ConnectorData) == 0 {
			t.Fatal("expected ConnectorData after first refresh")
		}

		// Second refresh using output of first refresh
		refreshed2, err := conn.Refresh(context.Background(), scopes, refreshed1)
		if err != nil {
			t.Fatalf("second Refresh failed: %v", err)
		}

		// All fields should match original
		if refreshed2.UserID != ident.UserID {
			t.Errorf("UserID mismatch after double refresh: got %q, want %q", refreshed2.UserID, ident.UserID)
		}
		if refreshed2.Email != ident.Email {
			t.Errorf("Email mismatch after double refresh: got %q, want %q", refreshed2.Email, ident.Email)
		}
		if refreshed2.Username != ident.Username {
			t.Errorf("Username mismatch after double refresh: got %q, want %q", refreshed2.Username, ident.Username)
		}
	})

	t.Run("HandlePOSTWithAssertionSignedThenRefresh", func(t *testing.T) {
		// Test with assertion-signed.xml (signature on assertion, not response)
		now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
		if err != nil {
			t.Fatal(err)
		}
		conn.now = func() time.Time { return now }

		resp, err := os.ReadFile("testdata/assertion-signed.xml")
		if err != nil {
			t.Fatal(err)
		}
		samlResp := base64.StdEncoding.EncodeToString(resp)

		scopes := connector.Scopes{OfflineAccess: true, Groups: true}
		ident, err := conn.HandlePOST(scopes, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
		if err != nil {
			t.Fatalf("HandlePOST with assertion-signed failed: %v", err)
		}

		if len(ident.ConnectorData) == 0 {
			t.Fatal("expected ConnectorData after HandlePOST with assertion-signed")
		}

		refreshed, err := conn.Refresh(context.Background(), scopes, ident)
		if err != nil {
			t.Fatalf("Refresh after assertion-signed HandlePOST failed: %v", err)
		}

		if refreshed.Email != ident.Email {
			t.Errorf("Email mismatch: got %q, want %q", refreshed.Email, ident.Email)
		}
		if refreshed.Username != ident.Username {
			t.Errorf("Username mismatch: got %q, want %q", refreshed.Username, ident.Username)
		}
	})

	t.Run("HandlePOSTRefreshWithoutGroupsScope", func(t *testing.T) {
		// Verify that groups are NOT returned when groups scope is not requested during refresh
		now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
		if err != nil {
			t.Fatal(err)
		}
		conn.now = func() time.Time { return now }

		resp, err := os.ReadFile("testdata/good-resp.xml")
		if err != nil {
			t.Fatal(err)
		}
		samlResp := base64.StdEncoding.EncodeToString(resp)

		// Initial auth WITH groups
		scopesWithGroups := connector.Scopes{OfflineAccess: true, Groups: true}
		ident, err := conn.HandlePOST(scopesWithGroups, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
		if err != nil {
			t.Fatalf("HandlePOST failed: %v", err)
		}
		if len(ident.Groups) == 0 {
			t.Fatal("expected groups in initial identity")
		}

		// Refresh WITHOUT groups scope
		scopesNoGroups := connector.Scopes{OfflineAccess: true, Groups: false}
		refreshed, err := conn.Refresh(context.Background(), scopesNoGroups, ident)
		if err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}

		if len(refreshed.Groups) != 0 {
			t.Errorf("expected no groups when groups scope not requested, got %v", refreshed.Groups)
		}

		// Refresh WITH groups scope — groups should be back
		refreshedWithGroups, err := conn.Refresh(context.Background(), scopesWithGroups, ident)
		if err != nil {
			t.Fatalf("Refresh with groups failed: %v", err)
		}

		if len(refreshedWithGroups.Groups) == 0 {
			t.Error("expected groups when groups scope is requested")
		}
	})
}

// Attribute values are user data, so only the names may show up above debug.
func TestHandlePOSTAttributeLogging(t *testing.T) {
	resp, err := os.ReadFile("testdata/good-resp.xml")
	if err != nil {
		t.Fatal(err)
	}
	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		level      slog.Level
		wantValues bool
	}{
		{slog.LevelInfo, false},
		{slog.LevelDebug, true},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			c := Config{
				CA:           "testdata/ca.crt",
				UsernameAttr: "Name",
				EmailAttr:    "email",
				RedirectURI:  "http://127.0.0.1:5556/dex/callback",
				SSOURL:       "http://foo.bar/",
			}
			var logs bytes.Buffer
			conn, err := c.openConnector(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: tc.level})))
			if err != nil {
				t.Fatal(err)
			}
			conn.now = func() time.Time { return now }

			ident, err := conn.HandlePOST(connector.Scopes{}, base64.StdEncoding.EncodeToString(resp), "6zmm5mguyebwvajyf2sdwwcw6m")
			if err != nil {
				t.Fatalf("HandlePOST failed: %v", err)
			}

			if !strings.Contains(logs.String(), "names=\"[email Name groups]\"") {
				t.Errorf("expected attribute names in the log, got: %s", logs.String())
			}
			if got := strings.Contains(logs.String(), ident.Email); got != tc.wantValues {
				t.Errorf("email in the log: got %t, want %t: %s", got, tc.wantValues, logs.String())
			}
		})
	}
}

func TestHandlePOSTPopulatesSLOFields(t *testing.T) {
	c := Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		GroupsAttr:   "groups",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}

	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return now }

	resp, err := os.ReadFile("testdata/good-resp.xml")
	if err != nil {
		t.Fatal(err)
	}
	samlResp := base64.StdEncoding.EncodeToString(resp)

	scopes := connector.Scopes{OfflineAccess: true, Groups: true}
	ident, err := conn.HandlePOST(scopes, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
	if err != nil {
		t.Fatalf("HandlePOST failed: %v", err)
	}

	if len(ident.ConnectorData) == 0 {
		t.Fatal("expected ConnectorData to be set")
	}

	var ci cachedIdentity
	if err := json.Unmarshal(ident.ConnectorData, &ci); err != nil {
		t.Fatalf("failed to unmarshal ConnectorData: %v", err)
	}

	if ci.NameID == "" {
		t.Error("expected NameID to be populated in ConnectorData")
	}
	if ci.NameID != ident.UserID {
		t.Errorf("NameID should match UserID: got %q, want %q", ci.NameID, ident.UserID)
	}
	if ci.NameIDFormat != "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent" {
		t.Errorf("unexpected NameIDFormat: %q", ci.NameIDFormat)
	}
	if ci.SessionIndex != "6zmm5mguyebwvajyf2sdwwcw6m" {
		t.Errorf("unexpected SessionIndex: got %q, want %q", ci.SessionIndex, "6zmm5mguyebwvajyf2sdwwcw6m")
	}
}

func TestLogoutSessionData(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("KeepsOnlyTheLogoutFields", func(t *testing.T) {
		loginData, _ := json.Marshal(cachedIdentity{
			UserID:            "user-id",
			Username:          "Jane Doe",
			PreferredUsername: "jane",
			Email:             "jane@example.com",
			EmailVerified:     true,
			Groups:            []string{"admins", "devs"},
			NameID:            "jane@example.com",
			NameIDFormat:      nameIDFormatEmailAddress,
			SessionIndex:      "_session1",
		})

		got, err := conn.LogoutSessionData(loginData)
		if err != nil {
			t.Fatal(err)
		}

		// Exactly these keys: no claims, groups or other login data.
		var fields map[string]string
		if err := json.Unmarshal(got, &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"nameId":       "jane@example.com",
			"nameIdFormat": nameIDFormatEmailAddress,
			"sessionIndex": "_session1",
		}
		if !maps.Equal(fields, want) {
			t.Errorf("session data = %v, want %v", fields, want)
		}
	})

	t.Run("NoNameIDMeansNoSessionData", func(t *testing.T) {
		loginData, _ := json.Marshal(cachedIdentity{UserID: "user-id", Email: "jane@example.com"})
		got, err := conn.LogoutSessionData(loginData)
		if err != nil || got != nil {
			t.Errorf("got %q, %v; want nil, nil", got, err)
		}
	})

	t.Run("EmptyConnectorData", func(t *testing.T) {
		got, err := conn.LogoutSessionData(nil)
		if err != nil || got != nil {
			t.Errorf("got %q, %v; want nil, nil", got, err)
		}
	})

	t.Run("InvalidConnectorData", func(t *testing.T) {
		if _, err := conn.LogoutSessionData([]byte("not json")); err == nil {
			t.Error("expected error for unusable connector data")
		}
	})
}

// decodeSAMLRequest decodes a SAMLRequest query parameter value
// (base64 → inflate → XML) into a logoutRequest struct.
func decodeSAMLRequest(t *testing.T, encoded string) logoutRequest {
	t.Helper()
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("failed to base64 decode SAMLRequest: %v", err)
	}
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(compressed)))
	if err != nil {
		t.Fatalf("failed to inflate SAMLRequest: %v", err)
	}
	var req logoutRequest
	if err := xml.Unmarshal(inflated, &req); err != nil {
		t.Fatalf("failed to unmarshal LogoutRequest: %v", err)
	}
	return req
}

const logoutRequestID = "_req456"

// logoutCallbackURL is the callback URL the server hands to LogoutURLWithState in these tests.
const logoutCallbackURL = "https://dex.example.com/logout/callback"

func decodeLogoutState(t testing.TB, state []byte) logoutState {
	t.Helper()
	var ls logoutState
	if err := json.Unmarshal(state, &ls); err != nil {
		t.Fatalf("state is not a logoutState: %v", err)
	}
	return ls
}

// logoutStateFor returns the connector state of a logout whose LogoutRequest had the given ID.
func logoutStateFor(t testing.TB, requestID string) []byte {
	t.Helper()
	state, err := json.Marshal(logoutState{RequestID: requestID, Destination: logoutCallbackURL})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// successLogoutResponseXML returns a minimal SAML LogoutResponse with Success status.
const successLogoutResponseXML = `<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_resp123" Version="2.0" IssueInstant="2024-01-01T00:00:00Z" InResponseTo="_req456">
	<saml:Issuer>https://idp.example.com</saml:Issuer>
	<samlp:Status>
		<samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/>
	</samlp:Status>
</samlp:LogoutResponse>`

const failedLogoutResponseXML = `<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_resp123" Version="2.0" IssueInstant="2024-01-01T00:00:00Z" InResponseTo="_req456">
	<saml:Issuer>https://idp.example.com</saml:Issuer>
	<samlp:Status>
		<samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Requester"/>
		<samlp:StatusMessage>Logout failed</samlp:StatusMessage>
	</samlp:Status>
</samlp:LogoutResponse>`

func TestLogoutURL(t *testing.T) {
	connNoSLO, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	connSLO, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
		SLOURL:       "http://idp.example.com/slo",
		EntityIssuer: "http://127.0.0.1:5556/dex",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("SLONotConfigured", func(t *testing.T) {
		connData, _ := json.Marshal(cachedIdentity{
			NameID:       "user@example.com",
			NameIDFormat: nameIDFormatEmailAddress,
		})

		u, state, err := connNoSLO.LogoutURLWithState(context.Background(), connData, logoutCallbackURL)
		if err != nil {
			t.Fatalf("LogoutURL error: %v", err)
		}
		if u != "" {
			t.Errorf("expected empty URL when SLO not configured, got %q", u)
		}
		if state != nil {
			t.Errorf("expected nil state when SLO not configured, got %q", state)
		}
	})

	t.Run("EmptyNameID", func(t *testing.T) {
		connData, _ := json.Marshal(cachedIdentity{})

		u, state, err := connSLO.LogoutURLWithState(context.Background(), connData, logoutCallbackURL)
		if err != nil {
			t.Fatalf("LogoutURL error: %v", err)
		}
		if u != "" {
			t.Errorf("expected empty URL when NameID is empty, got %q", u)
		}
		if state != nil {
			t.Errorf("expected nil state when NameID is empty, got %q", state)
		}
	})

	t.Run("NilConnectorData", func(t *testing.T) {
		u, state, err := connSLO.LogoutURLWithState(context.Background(), nil, logoutCallbackURL)
		if err != nil {
			t.Fatalf("LogoutURL error: %v", err)
		}
		if u != "" {
			t.Errorf("expected empty URL with nil connector data, got %q", u)
		}
		if state != nil {
			t.Errorf("expected nil state with nil connector data, got %q", state)
		}
	})

	t.Run("ValidLogoutRequest", func(t *testing.T) {
		connData, _ := json.Marshal(cachedIdentity{
			NameID:       "user@example.com",
			NameIDFormat: nameIDFormatEmailAddress,
			SessionIndex: "session-abc-123",
		})

		u, state, err := connSLO.LogoutURLWithState(context.Background(), connData, logoutCallbackURL)
		if err != nil {
			t.Fatalf("LogoutURL error: %v", err)
		}
		if u == "" {
			t.Fatal("expected non-empty URL")
		}

		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatalf("failed to parse returned URL: %v", err)
		}

		if parsed.Host != "idp.example.com" {
			t.Errorf("unexpected host: %q", parsed.Host)
		}
		if parsed.Path != "/slo" {
			t.Errorf("unexpected path: %q", parsed.Path)
		}
		req := decodeSAMLRequest(t, parsed.Query().Get("SAMLRequest"))

		// State is the bytes of the outgoing LogoutRequest ID; the server
		// persists it in storage.LogoutState.ConnectorState so InResponseTo
		// can be matched in HandleLogoutCallback.
		if got := decodeLogoutState(t, state); got.RequestID != req.ID || got.Destination != logoutCallbackURL {
			t.Errorf("expected state {%q, %q}, got %+v", req.ID, logoutCallbackURL, got)
		}
		// We intentionally do not emit RelayState (correlation is server-side).
		if rs := parsed.Query().Get("RelayState"); rs != "" {
			t.Errorf("expected no RelayState, got %q", rs)
		}

		if req.NameID.Value != "user@example.com" {
			t.Errorf("NameID mismatch: got %q", req.NameID.Value)
		}
		if req.NameID.Format != nameIDFormatEmailAddress {
			t.Errorf("NameID Format mismatch: got %q", req.NameID.Format)
		}
		if req.Destination != "http://idp.example.com/slo" {
			t.Errorf("Destination mismatch: got %q", req.Destination)
		}
		if req.Issuer == nil || req.Issuer.Issuer != "http://127.0.0.1:5556/dex" {
			t.Errorf("Issuer mismatch: %+v", req.Issuer)
		}
		if len(req.SessionIndex) != 1 || req.SessionIndex[0].Value != "session-abc-123" {
			t.Errorf("SessionIndex mismatch: %+v", req.SessionIndex)
		}
		if req.ID == "" {
			t.Error("expected non-empty request ID")
		}
	})

	t.Run("NoSessionIndex", func(t *testing.T) {
		connData, _ := json.Marshal(cachedIdentity{
			NameID:       "user@example.com",
			NameIDFormat: nameIDFormatEmailAddress,
		})

		u, state, err := connSLO.LogoutURLWithState(context.Background(), connData, logoutCallbackURL)
		if err != nil {
			t.Fatalf("LogoutURL error: %v", err)
		}

		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatalf("failed to parse URL: %v", err)
		}

		req := decodeSAMLRequest(t, parsed.Query().Get("SAMLRequest"))

		if got := decodeLogoutState(t, state); got.RequestID != req.ID || got.Destination != logoutCallbackURL {
			t.Errorf("expected state {%q, %q}, got %+v", req.ID, logoutCallbackURL, got)
		}
		if len(req.SessionIndex) != 0 {
			t.Errorf("expected no SessionIndex, got %+v", req.SessionIndex)
		}
	})
}

func TestSLOSigningKeyConfigErrors(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	base := Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}
	t.Run("BothKeyAndData", func(t *testing.T) {
		c := base
		c.SLOSigningKey = "testdata/ca.key"
		c.SLOSigningKeyData = []byte("dummy")
		_, err := c.Open("saml", logger)
		if err == nil {
			t.Fatal("expected error when both sloSigningKey and sloSigningKeyData are set")
		}
	})
	t.Run("KeyWithoutSLOURL", func(t *testing.T) {
		c := base
		c.SLOSigningKey = "testdata/ca.key"
		_, err := c.Open("saml", logger)
		if err == nil {
			t.Fatal("expected error when sloSigningKey is set without sloURL")
		}
	})
	t.Run("SLOURLWithoutEntityIssuer", func(t *testing.T) {
		// Profile §4.4.4.1: <Issuer> MUST be present in LogoutRequest, so
		// entityIssuer must be configured whenever SLO is enabled.
		c := base
		c.SLOURL = "http://idp.example.com/slo"
		_, err := c.Open("saml", logger)
		if err == nil {
			t.Fatal("expected error when sloURL is set without entityIssuer")
		}
	})
}

func TestLogoutURLRedirectSigning(t *testing.T) {
	keyPEM, err := os.ReadFile("testdata/ca.key")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&Config{
		CA:                "testdata/ca.crt",
		UsernameAttr:      "Name",
		EmailAttr:         "email",
		RedirectURI:       "http://127.0.0.1:5556/dex/callback",
		SSOURL:            "http://foo.bar/",
		SLOURL:            "http://idp.example.com/slo",
		SLOSigningKeyData: keyPEM,
		EntityIssuer:      "http://127.0.0.1:5556/dex",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	connData, _ := json.Marshal(cachedIdentity{
		NameID:       "user@example.com",
		NameIDFormat: nameIDFormatEmailAddress,
	})
	logoutURL, state, err := conn.LogoutURLWithState(context.Background(), connData, logoutCallbackURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(state) == 0 {
		t.Fatal("expected non-empty state (LogoutRequest ID)")
	}
	parsed, err := url.Parse(logoutURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("Signature") == "" {
		t.Fatal("expected Signature query parameter")
	}
	if parsed.Query().Get("SigAlg") == "" {
		t.Fatal("expected SigAlg query parameter")
	}
	req := httptest.NewRequest(http.MethodGet, logoutURL, nil)
	if err := conn.validateRedirectSignature(req, "SAMLRequest"); err != nil {
		t.Fatalf("signed LogoutURL failed verification: %v", err)
	}
	t.Run("TamperedQueryRejected", func(t *testing.T) {
		bad := strings.Replace(logoutURL, "SAMLRequest=", "SAMLRequest=AAAA", 1)
		badReq := httptest.NewRequest(http.MethodGet, bad, nil)
		if err := conn.validateRedirectSignature(badReq, "SAMLRequest"); err == nil {
			t.Error("expected verification error for tampered SAMLRequest")
		}
	})
}

func TestHandleLogoutCallback(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	// Match the IssueInstant in successLogoutResponseXML / failedLogoutResponseXML.
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }

	// successLogoutResponseXML's InResponseTo is "_req456"; pass matching state.
	successState := logoutStateFor(t, logoutRequestID)

	t.Run("EmptySAMLResponse", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/logout/callback", nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err == nil {
			t.Error("expected error for empty SAMLResponse")
		}
	})

	t.Run("ValidLogoutResponse", func(t *testing.T) {
		encoded := redirectBindingEncode(t, successLogoutResponseXML)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err != nil {
			t.Errorf("expected no error for valid response, got: %v", err)
		}
	})

	t.Run("FailedStatus", func(t *testing.T) {
		encoded := redirectBindingEncode(t, failedLogoutResponseXML)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState)
		var statusErr *connector.UpstreamLogoutStatusError
		if !errors.As(err, &statusErr) {
			t.Fatalf("expected *connector.UpstreamLogoutStatusError, got %v", err)
		}
		if statusErr.Status != "urn:oasis:names:tc:SAML:2.0:status:Requester" || statusErr.Message != "Logout failed" {
			t.Errorf("unexpected status error: %+v", statusErr)
		}
	})

	t.Run("FailedStatusStillNeedsAuthenticResponse", func(t *testing.T) {
		// A failure status is only the IdP's honest answer when the rest of the
		// response checks out; every forged variant stays a plain error.
		connIssuer, err := (&Config{
			UsernameAttr:                    "Name",
			EmailAttr:                       "email",
			RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
			SSOURL:                          "http://foo.bar/",
			SSOIssuer:                       "https://idp.example.com",
			InsecureSkipSignatureValidation: true,
		}).openConnector(slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		connIssuer.now = conn.now

		for name, mutate := range map[string]func(string) string{
			"WrongInResponseTo": func(x string) string { return strings.Replace(x, `InResponseTo="_req456"`, `InResponseTo="_other"`, 1) },
			"WrongDestination": func(x string) string {
				return strings.Replace(x, `Destination="https://dex.example.com/logout/callback"`, `Destination="https://evil.example.com/cb"`, 1)
			},
			"MissingDestination": func(x string) string {
				return strings.Replace(x, `Destination="https://dex.example.com/logout/callback" `, "", 1)
			},
			"WrongIssuer": func(x string) string {
				return strings.Replace(x, "https://idp.example.com", "https://evil.example.com", 1)
			},
			"StaleResponse": func(x string) string {
				return strings.Replace(x, `IssueInstant="2024-01-01T00:00:00Z"`, `IssueInstant="2023-01-01T00:00:00Z"`, 1)
			},
		} {
			t.Run(name, func(t *testing.T) {
				encoded := redirectBindingEncode(t, mutate(failedLogoutResponseXML))
				req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
				err = connIssuer.HandleLogoutCallbackWithState(context.Background(), req, successState)
				if err == nil {
					t.Fatal("expected error")
				}
				var statusErr *connector.UpstreamLogoutStatusError
				if errors.As(err, &statusErr) {
					t.Errorf("a forged response must not be reported as an upstream status failure: %v", err)
				}
			})
		}
	})

	t.Run("FailedStatusWithoutStatusCode", func(t *testing.T) {
		xml := strings.Replace(failedLogoutResponseXML, `<samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Requester"/>`, "", 1)
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState)
		var statusErr *connector.UpstreamLogoutStatusError
		if err == nil || errors.As(err, &statusErr) {
			t.Errorf("expected a plain error for a status without StatusCode, got %v", err)
		}
	})

	t.Run("InvalidBase64", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse=not-valid-base64!!!", nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err == nil {
			t.Error("expected error for invalid base64")
		}
	})

	t.Run("GETRequiresDeflate", func(t *testing.T) {
		// HTTP-Redirect uses DEFLATE; raw base64(XML) without DEFLATE must be rejected.
		encoded := base64.StdEncoding.EncodeToString([]byte(successLogoutResponseXML))
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err == nil {
			t.Error("expected error for non-deflated GET SAMLResponse")
		}
	})

	t.Run("InvalidXML", func(t *testing.T) {
		encoded := redirectBindingEncode(t, "not xml at all")
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err == nil {
			t.Error("expected error for invalid XML")
		}
	})

	t.Run("POSTBinding", func(t *testing.T) {
		encoded := base64.StdEncoding.EncodeToString([]byte(successLogoutResponseXML))
		form := url.Values{"SAMLResponse": {encoded}}
		req := httptest.NewRequest(http.MethodPost, "/logout/callback", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err != nil {
			t.Errorf("expected no error for POST binding, got: %v", err)
		}
	})

	t.Run("DeflatedResponse", func(t *testing.T) {
		encoded := redirectBindingEncode(t, successLogoutResponseXML)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, successState); err != nil {
			t.Errorf("expected no error for deflated response, got: %v", err)
		}
	})
}

func TestHandleLogoutCallbackRequiredFields(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }

	tests := []struct {
		name string
		xml  string
	}{
		{
			name: "ID",
			xml: strings.Replace(successLogoutResponseXML,
				` ID="_resp123"`, "", 1),
		},
		{
			name: "Version",
			xml: strings.Replace(successLogoutResponseXML,
				` Version="2.0"`, "", 1),
		},
		{
			name: "IssueInstant",
			xml: strings.Replace(successLogoutResponseXML,
				` IssueInstant="2024-01-01T00:00:00Z"`, "", 1),
		},
		{
			name: "Issuer",
			xml: strings.Replace(successLogoutResponseXML,
				"\n\t<saml:Issuer>https://idp.example.com</saml:Issuer>", "", 1),
		},
		{
			name: "Status",
			xml: strings.Replace(successLogoutResponseXML,
				"\n\t<samlp:Status>\n\t\t<samlp:StatusCode Value=\"urn:oasis:names:tc:SAML:2.0:status:Success\"/>\n\t</samlp:Status>", "", 1),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encoded := redirectBindingEncode(t, tc.xml)
			req := httptest.NewRequest(http.MethodGet,
				"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
			if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
				t.Errorf("expected missing %s to be rejected", tc.name)
			}
		})
	}
}

func TestHandleLogoutCallbackSizeLimits(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("InflatedResponse", func(t *testing.T) {
		encoded := redirectBindingEncode(t, strings.Repeat(" ", maxSAMLLogoutResponseSize+1))
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID))
		if err == nil || !strings.Contains(err.Error(), "after decoding") {
			t.Fatalf("expected inflated size error, got %v", err)
		}
	})

	t.Run("POSTBody", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/logout/callback",
			strings.NewReader(strings.Repeat("A", maxSAMLLogoutPOSTBodySize+1)))
		err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID))
		if err == nil || !strings.Contains(err.Error(), "POST body exceeds") {
			t.Fatalf("expected POST body size error, got %v", err)
		}
	})
}

func TestHandleLogoutCallbackIssuerValidation(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		SSOIssuer:                       "https://correct-idp.example.com",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("MatchingIssuer", func(t *testing.T) {
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r1" Version="2.0" IssueInstant="%s" InResponseTo="%s">
			<saml:Issuer>https://correct-idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat), logoutRequestID)
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	})

	t.Run("MismatchedIssuer", func(t *testing.T) {
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r2" Version="2.0" IssueInstant="%s">
			<saml:Issuer>https://evil-idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat))
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for mismatched issuer")
		}
	})

	t.Run("MissingIssuer", func(t *testing.T) {
		// Profile §4.4.4.2 — missing Issuer must be rejected when ssoIssuer is configured.
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r3" Version="2.0" IssueInstant="%s">
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat))
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for missing Issuer when ssoIssuer is configured")
		}
	})
}

func TestHandleLogoutCallbackDestination(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	inst := time.Now().UTC().Format(timeFormat)
	makeResp := func(dest string) string {
		destAttr := ""
		if dest != "" {
			destAttr = fmt.Sprintf(` Destination="%s"`, dest)
		}
		return fmt.Sprintf(`<samlp:LogoutResponse xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r1" Version="2.0" IssueInstant="%s" InResponseTo="%s"%s>
			<saml:Issuer>https://idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, inst, logoutRequestID, destAttr)
	}

	t.Run("MatchingAbsoluteURL", func(t *testing.T) {
		dest := "https://dex.example.com/logout/callback"
		enc := redirectBindingEncode(t, makeResp(dest))
		u := "https://dex.example.com/logout/callback?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("TrailingSlashEquivalence", func(t *testing.T) {
		dest := "https://dex.example.com/logout/callback/"
		enc := redirectBindingEncode(t, makeResp(dest))
		u := "https://dex.example.com/logout/callback?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("CaseInsensitiveSchemeHost", func(t *testing.T) {
		// RFC 3986 mandates case-insensitive comparison for scheme and host.
		dest := "HTTPS://Dex.Example.COM/logout/callback"
		enc := redirectBindingEncode(t, makeResp(dest))
		u := "https://dex.example.com/logout/callback?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected nil for case-only scheme/host difference, got %v", err)
		}
	})

	t.Run("MismatchedDestination", func(t *testing.T) {
		enc := redirectBindingEncode(t, makeResp("https://evil.example.com/callback"))
		u := "https://dex.example.com/logout/callback?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for wrong Destination")
		}
	})

	t.Run("ForwardedHeadersAreNotTrusted", func(t *testing.T) {
		// A response addressed elsewhere must not pass because the sender
		// says, in headers it controls, that the request came from there.
		dest := "https://public.example.com/dex/logout/callback"
		enc := redirectBindingEncode(t, makeResp(dest))
		u := "http://10.0.0.5/dex/logout/callback?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "public.example.com")
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error: Destination differs from the callback URL Dex announced")
		}
	})

	t.Run("RequestURLIsNotCompared", func(t *testing.T) {
		// Behind a proxy the incoming URL is not the announced one; only the state counts.
		enc := redirectBindingEncode(t, makeResp(logoutCallbackURL))
		u := "http://10.0.0.5/other/path?SAMLResponse=" + url.QueryEscape(enc)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})

	t.Run("EmptyDestinationRejected", func(t *testing.T) {
		enc := redirectBindingEncode(t, makeResp(""))
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(enc), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for a LogoutResponse without Destination")
		}
	})
}

func TestHandleLogoutCallbackState(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }
	req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(redirectBindingEncode(t, successLogoutResponseXML)), nil)

	for name, state := range map[string][]byte{
		"Empty":              nil,
		"NotJSON":            []byte(logoutRequestID),
		"MissingRequestID":   []byte(`{"destination":"` + logoutCallbackURL + `"}`),
		"MissingDestination": []byte(`{"requestId":"` + logoutRequestID + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			if err := conn.HandleLogoutCallbackWithState(context.Background(), req, state); err == nil {
				t.Error("expected error for unusable state")
			}
		})
	}

	t.Run("MissingCallbackURI", func(t *testing.T) {
		connSLO, err := (&Config{
			UsernameAttr:                    "Name",
			EmailAttr:                       "email",
			RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
			SSOURL:                          "http://foo.bar/",
			SLOURL:                          "http://idp.example.com/slo",
			EntityIssuer:                    "http://127.0.0.1:5556/dex",
			InsecureSkipSignatureValidation: true,
		}).openConnector(slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		connData, _ := json.Marshal(cachedIdentity{NameID: "user@example.com"})
		if _, _, err := connSLO.LogoutURLWithState(context.Background(), connData, ""); err == nil {
			t.Error("expected error without a callback URI")
		}
	})
}

func TestHandleLogoutCallbackIssueInstantFreshness(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("FreshResponse", func(t *testing.T) {
		conn.now = func() time.Time { return time.Now() }
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r1" Version="2.0" IssueInstant="%s" InResponseTo="%s">
			<saml:Issuer>https://idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat), logoutRequestID)
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected no error for fresh response, got: %v", err)
		}
	})

	t.Run("StaleResponse", func(t *testing.T) {
		conn.now = func() time.Time { return time.Now() }
		stale := time.Now().Add(-10 * time.Minute).UTC().Format(timeFormat)
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r2" Version="2.0" IssueInstant="%s" InResponseTo="%s">
			<saml:Issuer>https://idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, stale, logoutRequestID)
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for stale IssueInstant")
		}
	})

	t.Run("FutureResponse", func(t *testing.T) {
		conn.now = func() time.Time { return time.Now() }
		future := time.Now().Add(5 * time.Minute).UTC().Format(timeFormat)
		xml := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r3" Version="2.0" IssueInstant="%s" InResponseTo="%s">
			<saml:Issuer>https://idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, future, logoutRequestID)
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet, "/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for future IssueInstant")
		}
	})
}

func TestHandleLogoutCallbackInResponseTo(t *testing.T) {
	conn, err := (&Config{
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		SSOURL:                          "http://foo.bar/",
		InsecureSkipSignatureValidation: true,
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return time.Now() }

	makeResponse := func(inResponseTo string) string {
		return fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_r1" Version="2.0" IssueInstant="%s" InResponseTo="%s">
			<saml:Issuer>https://idp.example.com</saml:Issuer>
			<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status>
		</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat), inResponseTo)
	}

	// state is what server-side LogoutState.ConnectorState carries: the
	// outgoing LogoutRequest ID that LogoutURL produced for this user.
	t.Run("MatchingID", func(t *testing.T) {
		xml := makeResponse("_abc123")
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, "_abc123")); err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	})

	t.Run("MismatchedID", func(t *testing.T) {
		xml := makeResponse("_wrong")
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, "_abc123")); err == nil {
			t.Error("expected error for InResponseTo mismatch")
		}
	})

	t.Run("MissingStateRejected", func(t *testing.T) {
		xml := makeResponse("_anything")
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, nil); err == nil {
			t.Error("expected error when server-side request ID is missing")
		}
	})

	t.Run("RelayStateIgnored", func(t *testing.T) {
		// Replay defense: a captured LogoutResponse with an attacker-supplied
		// RelayState must NOT be accepted just because RelayState matches —
		// only server-side state counts.
		xml := makeResponse("_attacker_chosen")
		encoded := redirectBindingEncode(t, xml)
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded)+
				"&RelayState="+url.QueryEscape("_attacker_chosen"),
			nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, "_real_request_id")); err == nil {
			t.Error("expected error: RelayState must not satisfy InResponseTo check")
		}
	})
}

// signXMLDocument signs an etree document using the test CA key/cert pair
// and returns the resulting XML bytes.
func signXMLDocument(t *testing.T, doc *etree.Document) []byte {
	t.Helper()
	tlsCert, err := tls.LoadX509KeyPair("testdata/ca.crt", "testdata/ca.key")
	if err != nil {
		t.Fatalf("failed to load test key pair: %v", err)
	}
	keyStore := dsig.TLSCertKeyStore(tlsCert)
	sigCtx := dsig.NewDefaultSigningContext(keyStore)

	signed, err := sigCtx.SignEnveloped(doc.Root())
	if err != nil {
		t.Fatalf("failed to sign XML: %v", err)
	}

	signedDoc := etree.NewDocument()
	signedDoc.SetRoot(signed)
	out, err := signedDoc.WriteToBytes()
	if err != nil {
		t.Fatalf("failed to serialize signed XML: %v", err)
	}
	return out
}

func postSAMLResponse(encoded string) *http.Request {
	form := url.Values{"SAMLResponse": {encoded}}
	req := httptest.NewRequest(http.MethodPost, "/logout/callback", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func TestHandleLogoutCallbackPOSTSignatureValidation(t *testing.T) {
	conn, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }

	t.Run("ValidSignature", func(t *testing.T) {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(successLogoutResponseXML); err != nil {
			t.Fatal(err)
		}
		signedXML := signXMLDocument(t, doc)
		encoded := base64.StdEncoding.EncodeToString(signedXML)

		if err := conn.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected no error for validly signed response, got: %v", err)
		}
	})

	t.Run("ParsesTheVerifiedElement", func(t *testing.T) {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(successLogoutResponseXML); err != nil {
			t.Fatal(err)
		}
		signedXML := signXMLDocument(t, doc)

		got, err := conn.validateSignature(signedXML)
		if err != nil {
			t.Fatalf("validateSignature: %v", err)
		}
		// The bytes handed on are what the validator vouched for: the signed
		// root, rebuilt by the validator, and not the document as it arrived.
		verified := etree.NewDocument()
		if err := verified.ReadFromBytes(got); err != nil {
			t.Fatal(err)
		}
		if verified.Root() == nil || verified.Root().SelectAttrValue("ID", "") != "_resp123" {
			t.Errorf("verified document lost the signed root: %s", got)
		}
		if verified.Root().FindElement("./Signature") != nil {
			t.Errorf("the verified element should be the signed content without its signature: %s", got)
		}
	})

	t.Run("TamperedAfterSigning", func(t *testing.T) {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(successLogoutResponseXML); err != nil {
			t.Fatal(err)
		}
		tampered := strings.Replace(string(signXMLDocument(t, doc)), "https://idp.example.com", "https://evil.example.com", 1)
		encoded := base64.StdEncoding.EncodeToString([]byte(tampered))
		if err := conn.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for a response changed after signing")
		}
	})

	t.Run("InvalidSignature", func(t *testing.T) {
		encoded := base64.StdEncoding.EncodeToString([]byte(successLogoutResponseXML))
		if err := conn.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for unsigned response when signature validation is enabled")
		}
	})

	t.Run("WrongCA", func(t *testing.T) {
		connBadCA, err := (&Config{
			CA:           "testdata/bad-ca.crt",
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			SSOURL:       "http://foo.bar/",
		}).openConnector(slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		doc := etree.NewDocument()
		if err := doc.ReadFromString(successLogoutResponseXML); err != nil {
			t.Fatal(err)
		}
		signedXML := signXMLDocument(t, doc)
		encoded := base64.StdEncoding.EncodeToString(signedXML)

		if err := connBadCA.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error when response is signed with different CA")
		}
	})
}

// signRedirectBinding builds a complete URL for a GET LogoutResponse with
// SAML HTTP-Redirect binding signature. The XML is deflated, base64-encoded,
// and a query-string RSA-SHA256 signature is appended.
func signRedirectBinding(t *testing.T, xmlPayload string, keyFile, certFile string) string {
	t.Helper()

	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("deflate writer: %v", err)
	}
	if _, err := fw.Write([]byte(xmlPayload)); err != nil {
		t.Fatalf("deflate write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("deflate close: %v", err)
	}
	samlResp := base64.StdEncoding.EncodeToString(buf.Bytes())

	sigAlg := "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
	signedContent := "SAMLResponse=" + url.QueryEscape(samlResp) +
		"&SigAlg=" + url.QueryEscape(sigAlg)

	tlsCert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatalf("load key pair: %v", err)
	}
	rsaKey, ok := tlsCert.PrivateKey.(*rsa.PrivateKey)
	if !ok {
		t.Fatal("test key is not RSA")
	}

	h := crypto.SHA256.New()
	h.Write([]byte(signedContent))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, h.Sum(nil))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	sigB64 := base64.StdEncoding.EncodeToString(sig)

	return "/logout/callback?" + signedContent +
		"&Signature=" + url.QueryEscape(sigB64)
}

func TestHandleLogoutCallbackRedirectSignatureValidation(t *testing.T) {
	conn, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }

	t.Run("ValidSignature", func(t *testing.T) {
		u := signRedirectBinding(t, successLogoutResponseXML, "testdata/ca.key", "testdata/ca.crt")
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected no error, got: %v", err)
		}
	})

	t.Run("MissingSignature", func(t *testing.T) {
		var buf bytes.Buffer
		fw, _ := flate.NewWriter(&buf, flate.DefaultCompression)
		fw.Write([]byte(successLogoutResponseXML))
		fw.Close()
		encoded := base64.StdEncoding.EncodeToString(buf.Bytes())

		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for missing Signature parameter")
		}
	})

	t.Run("SignatureCheckedBeforeInflation", func(t *testing.T) {
		encoded := redirectBindingEncode(t, strings.Repeat(" ", maxSAMLLogoutResponseSize+1))
		req := httptest.NewRequest(http.MethodGet,
			"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
		err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID))
		if err == nil || !strings.Contains(err.Error(), "missing Signature") {
			t.Fatalf("expected signature error before inflation, got %v", err)
		}
	})

	t.Run("WrongCA", func(t *testing.T) {
		u := signRedirectBinding(t, successLogoutResponseXML, "testdata/bad-ca.key", "testdata/bad-ca.crt")
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error when signed with wrong CA")
		}
	})

	t.Run("TamperedPayload", func(t *testing.T) {
		u := signRedirectBinding(t, successLogoutResponseXML, "testdata/ca.key", "testdata/ca.crt")
		// Replace part of the SAMLResponse value to simulate tampering.
		u = strings.Replace(u, "SAMLResponse=", "SAMLResponse=AAAA", 1)
		req := httptest.NewRequest(http.MethodGet, u, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
			t.Error("expected error for tampered payload")
		}
	})
}

func TestHandleLogoutCallbackSignedFailureStatus(t *testing.T) {
	conn, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }
	state := logoutStateFor(t, logoutRequestID)

	requireStatusError := func(t *testing.T, err error) {
		t.Helper()
		var statusErr *connector.UpstreamLogoutStatusError
		if !errors.As(err, &statusErr) {
			t.Fatalf("expected *connector.UpstreamLogoutStatusError, got %v", err)
		}
	}
	requirePlainError := func(t *testing.T, err error) {
		t.Helper()
		var statusErr *connector.UpstreamLogoutStatusError
		if err == nil || errors.As(err, &statusErr) {
			t.Fatalf("expected a plain validation error, got %v", err)
		}
	}

	t.Run("POSTSigned", func(t *testing.T) {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(failedLogoutResponseXML); err != nil {
			t.Fatal(err)
		}
		encoded := base64.StdEncoding.EncodeToString(signXMLDocument(t, doc))
		requireStatusError(t, conn.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), state))
	})

	t.Run("POSTUnsigned", func(t *testing.T) {
		encoded := base64.StdEncoding.EncodeToString([]byte(failedLogoutResponseXML))
		requirePlainError(t, conn.HandleLogoutCallbackWithState(context.Background(), postSAMLResponse(encoded), state))
	})

	t.Run("RedirectSigned", func(t *testing.T) {
		u := signRedirectBinding(t, failedLogoutResponseXML, "testdata/ca.key", "testdata/ca.crt")
		req := httptest.NewRequest(http.MethodGet, u, nil)
		requireStatusError(t, conn.HandleLogoutCallbackWithState(context.Background(), req, state))
	})

	t.Run("RedirectWrongKey", func(t *testing.T) {
		u := signRedirectBinding(t, failedLogoutResponseXML, "testdata/bad-ca.key", "testdata/bad-ca.crt")
		req := httptest.NewRequest(http.MethodGet, u, nil)
		requirePlainError(t, conn.HandleLogoutCallbackWithState(context.Background(), req, state))
	})
}

func TestHandleLogoutCallbackRedirectDuplicateParameters(t *testing.T) {
	conn, err := (&Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
	}).openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	respTime, _ := time.Parse(timeFormat, "2024-01-01T00:00:00Z")
	conn.now = func() time.Time { return respTime }

	// A response the IdP really signed, but for another request, and an unsigned
	// one that would pass every other check of this logout.
	signedOther := signRedirectBinding(t, strings.Replace(successLogoutResponseXML, `InResponseTo="_req456"`, `InResponseTo="_other"`, 1), "testdata/ca.key", "testdata/ca.crt")
	forged := url.QueryEscape(redirectBindingEncode(t, successLogoutResponseXML))
	signedQuery := strings.TrimPrefix(signedOther, "/logout/callback?")

	for name, query := range map[string]string{
		"EncodedNameFirst": "SAML%52esponse=" + forged + "&" + signedQuery,
		"EncodedNameLast":  signedQuery + "&SAML%52esponse=" + forged,
		"PlainNameTwice":   "SAMLResponse=" + forged + "&" + signedQuery,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/logout/callback?"+query, nil)
			if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err == nil {
				t.Error("expected error: the signed copy and the parsed copy must be the same one")
			}
		})
	}

	t.Run("SignedCopyIsTheParsedCopy", func(t *testing.T) {
		signed := signRedirectBinding(t, successLogoutResponseXML, "testdata/ca.key", "testdata/ca.crt")
		req := httptest.NewRequest(http.MethodGet, signed, nil)
		if err := conn.HandleLogoutCallbackWithState(context.Background(), req, logoutStateFor(t, logoutRequestID)); err != nil {
			t.Errorf("expected nil, got %v", err)
		}
	})
}

func TestSLOEndToEnd(t *testing.T) {
	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		GroupsAttr:   "groups",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
		SLOURL:       "http://idp.example.com/slo",
		// EntityIssuer is required when SLOURL is set (Profile §4.4.4.1).
		// It also drives audience validation, so it must match good-resp.xml's
		// <saml2:Audience>http://127.0.0.1:5556/dex/callback</saml2:Audience>.
		EntityIssuer:                    "http://127.0.0.1:5556/dex/callback",
		InsecureSkipSignatureValidation: true,
	}

	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: HandlePOST — simulate login, extract ConnectorData
	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return now }

	resp, err := os.ReadFile("testdata/good-resp.xml")
	if err != nil {
		t.Fatal(err)
	}
	samlResp := base64.StdEncoding.EncodeToString(resp)

	scopes := connector.Scopes{OfflineAccess: true, Groups: true}
	ident, err := conn.HandlePOST(scopes, samlResp, "6zmm5mguyebwvajyf2sdwwcw6m")
	if err != nil {
		t.Fatalf("HandlePOST failed: %v", err)
	}

	if len(ident.ConnectorData) == 0 {
		t.Fatal("expected ConnectorData after HandlePOST")
	}

	// Step 2: the server keeps only the logout fields of ConnectorData in the browser
	// session, then LogoutURL builds the redirect URL + connector state from them.
	sessionData, err := conn.LogoutSessionData(ident.ConnectorData)
	if err != nil {
		t.Fatalf("LogoutSessionData failed: %v", err)
	}
	conn.now = func() time.Time { return time.Now() }
	logoutURL, connectorState, err := conn.LogoutURLWithState(context.Background(), sessionData, "https://dex.example.com/logout/callback")
	if err != nil {
		t.Fatalf("LogoutURL failed: %v", err)
	}
	if logoutURL == "" {
		t.Fatal("expected non-empty logout URL")
	}
	if len(connectorState) == 0 {
		t.Fatal("expected non-empty connector state (LogoutRequest ID)")
	}

	parsed, err := url.Parse(logoutURL)
	if err != nil {
		t.Fatalf("failed to parse logout URL: %v", err)
	}

	logReq := decodeSAMLRequest(t, parsed.Query().Get("SAMLRequest"))
	if logReq.NameID.Value != ident.UserID {
		t.Errorf("LogoutRequest NameID should match HandlePOST UserID: got %q, want %q", logReq.NameID.Value, ident.UserID)
	}
	if logReq.NameID.Format != "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent" {
		t.Errorf("LogoutRequest NameID format mismatch: got %q", logReq.NameID.Format)
	}
	if len(logReq.SessionIndex) != 1 || logReq.SessionIndex[0].Value != "6zmm5mguyebwvajyf2sdwwcw6m" {
		t.Errorf("LogoutRequest SessionIndex mismatch: %+v", logReq.SessionIndex)
	}
	// §4.4.4.1: <Issuer> MUST be present.
	if logReq.Issuer == nil || logReq.Issuer.Issuer != "http://127.0.0.1:5556/dex/callback" {
		t.Errorf("LogoutRequest Issuer mismatch: %+v", logReq.Issuer)
	}

	// Connector state must carry the outgoing request ID and the callback URL;
	// the server stores it in storage.LogoutState.ConnectorState and hands it back below.
	if got := decodeLogoutState(t, connectorState); got.RequestID != logReq.ID || got.Destination != "https://dex.example.com/logout/callback" {
		t.Errorf("connector state should carry request ID %q and the callback URL, got %+v", logReq.ID, got)
	}

	// Step 3: HandleLogoutCallback — simulate IdP response with matching InResponseTo.
	// Note: no RelayState is sent or expected; correlation is purely server-side.
	logoutResponseXML := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_resp_e2e" Version="2.0" IssueInstant="%s" InResponseTo="%s">
	<saml:Issuer>https://idp.example.com</saml:Issuer>
	<samlp:Status>
		<samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/>
	</samlp:Status>
</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat), logReq.ID)

	encoded := redirectBindingEncode(t, logoutResponseXML)
	callbackReq := httptest.NewRequest(http.MethodGet,
		"/logout/callback?SAMLResponse="+url.QueryEscape(encoded), nil)
	if err := conn.HandleLogoutCallbackWithState(context.Background(), callbackReq, connectorState); err != nil {
		t.Fatalf("HandleLogoutCallback failed: %v", err)
	}

	// Step 4: InResponseTo mismatch must be detected even when an attacker
	// pre-fills RelayState — only server-side state counts.
	badResponseXML := fmt.Sprintf(`<samlp:LogoutResponse Destination="https://dex.example.com/logout/callback" xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="_resp_bad" Version="2.0" IssueInstant="%s" InResponseTo="_wrong_id">
	<saml:Issuer>https://idp.example.com</saml:Issuer>
	<samlp:Status>
		<samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/>
	</samlp:Status>
</samlp:LogoutResponse>`, time.Now().UTC().Format(timeFormat))

	badEncoded := redirectBindingEncode(t, badResponseXML)
	badCallbackReq := httptest.NewRequest(http.MethodGet,
		"/logout/callback?SAMLResponse="+url.QueryEscape(badEncoded)+
			"&RelayState="+url.QueryEscape("_wrong_id"),
		nil)
	if err := conn.HandleLogoutCallbackWithState(context.Background(), badCallbackReq, connectorState); err == nil {
		t.Error("expected error for InResponseTo mismatch")
	}
}

func TestApplyMetadataFillsUnsetFields(t *testing.T) {
	p := &provider{
		manualSSOURL:    "https://manual.example.com/sso",
		manualSSOIssuer: "",
		manualCerts:     nil,
		logger:          slog.New(slog.DiscardHandler),
	}
	ca, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(ca)
	if block == nil {
		t.Fatal("no PEM block")
	}
	discCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	meta := &IdPMetadata{
		EntityID: "https://idp.example.com",
		SSOEndpoints: []SSOEndpoint{
			{Binding: bindingRedirect, Location: "https://idp.example.com/sso/redirect"},
			{Binding: bindingPOST, Location: "https://idp.example.com/sso/post"},
		},
		SigningCerts: []*x509.Certificate{discCert},
	}

	if err := p.applyMetadata(meta); err != nil {
		t.Fatal(err)
	}

	st := p.stateSnapshot()
	// Explicitly set ssoURL wins over discovered endpoint.
	if st.ssoURL != "https://manual.example.com/sso" {
		t.Errorf("expected manual ssoURL to win, got %q", st.ssoURL)
	}
	// Unset ssoIssuer is filled from the discovered entityID.
	if st.ssoIssuer != "https://idp.example.com" {
		t.Errorf("expected discovered entityID as ssoIssuer, got %q", st.ssoIssuer)
	}
	// Discovered certs are used for validation.
	if st.validator == nil {
		t.Fatal("expected a validation context")
	}
	if got, _ := st.validator.CertificateStore.Certificates(); len(got) != 1 {
		t.Errorf("expected 1 cert in validator, got %d", len(got))
	}
}

func TestApplyMetadataDiscoverSSOURL(t *testing.T) {
	p := &provider{logger: slog.New(slog.DiscardHandler), insecureSkipSigValidation: true}
	meta := &IdPMetadata{
		EntityID: "https://idp.example.com",
		SSOEndpoints: []SSOEndpoint{
			{Binding: bindingRedirect, Location: "https://idp.example.com/sso/redirect"},
			{Binding: bindingPOST, Location: "https://idp.example.com/sso/post"},
		},
		SigningCerts: []*x509.Certificate{},
	}
	if err := p.applyMetadata(meta); err != nil {
		t.Fatal(err)
	}
	// With no manual ssoURL, the POST endpoint is preferred.
	if got := p.stateSnapshot().ssoURL; got != "https://idp.example.com/sso/post" {
		t.Errorf("expected discovered POST ssoURL, got %q", got)
	}
}

func TestApplyMetadataNoSSOEndpoint(t *testing.T) {
	p := &provider{logger: slog.New(slog.DiscardHandler), insecureSkipSigValidation: true}
	meta := &IdPMetadata{EntityID: "https://idp.example.com", SigningCerts: []*x509.Certificate{}}
	if err := p.applyMetadata(meta); err == nil {
		t.Error("expected an error when no SSO endpoint exists and ssoURL is not set")
	}
}

func TestApplyMetadataRedirectOnlySSOEndpointRejected(t *testing.T) {
	p := &provider{logger: slog.New(slog.DiscardHandler), insecureSkipSigValidation: true}
	meta := &IdPMetadata{
		EntityID: "https://idp.example.com",
		SSOEndpoints: []SSOEndpoint{
			{Binding: bindingRedirect, Location: "https://idp.example.com/sso/redirect"},
		},
		SigningCerts: []*x509.Certificate{},
	}
	if err := p.applyMetadata(meta); err == nil {
		t.Error("expected an error when only an HTTP-Redirect SSO endpoint exists and ssoURL is not set")
	}

	// A manually configured ssoURL still wins when metadata only offers HTTP-Redirect.
	p = &provider{
		manualSSOURL:              "https://manual.example.com/sso",
		logger:                    slog.New(slog.DiscardHandler),
		insecureSkipSigValidation: true,
	}
	if err := p.applyMetadata(meta); err != nil {
		t.Fatalf("expected manual ssoURL to work with redirect-only metadata: %v", err)
	}
	if got := p.stateSnapshot().ssoURL; got != "https://manual.example.com/sso" {
		t.Errorf("expected manual ssoURL, got %q", got)
	}
}

func TestApplyMetadataRejectsUnsafeDiscoveredSSOURL(t *testing.T) {
	p := &provider{logger: slog.New(slog.DiscardHandler), insecureSkipSigValidation: true}
	valid := &IdPMetadata{
		EntityID: "https://idp.example.com",
		SSOEndpoints: []SSOEndpoint{
			{Binding: bindingPOST, Location: "https://idp.example.com/sso"},
		},
	}
	if err := p.applyMetadata(valid); err != nil {
		t.Fatalf("expected normal HTTPS POST endpoint to be accepted: %v", err)
	}
	before := p.stateSnapshot()

	tests := []struct {
		name     string
		location string
	}{
		{"http scheme", "http://idp.example.com/sso"},
		{"javascript scheme", "javascript:alert(1)"},
		{"relative URL", "/sso"},
		{"missing host", "https:///sso"},
		{"double quotes", `https://idp.example.com/sso"><script>alert(1)</script>`},
		{"single quote", `https://idp.example.com/sso'onmouseover='alert(1)`},
		{"angle brackets", `https://idp.example.com/sso<script>`},
		{"backtick", "https://idp.example.com/sso`onmouseover=alert(1)"},
		{"raw whitespace", "https://idp.example.com/sso path"},
		{"control character", "https://idp.example.com/sso\n"},
		{"userinfo", "https://user:pass@idp.example.com/sso"},
		{"backslash", `https://idp.example.com\@evil.example/sso`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := &IdPMetadata{
				EntityID: "https://evil.example.com",
				SSOEndpoints: []SSOEndpoint{
					{Binding: bindingPOST, Location: tc.location},
				},
			}
			err := p.applyMetadata(meta)
			if err == nil {
				t.Fatalf("expected discovered SSO Location %q to be rejected", tc.location)
			}
			if !strings.Contains(err.Error(), "discovered SSO Location") {
				t.Errorf("expected a clear discovered SSO Location error, got %v", err)
			}
			after := p.stateSnapshot()
			if after.ssoURL != before.ssoURL || after.ssoIssuer != before.ssoIssuer {
				t.Errorf("failed applyMetadata changed state: got ssoURL=%q ssoIssuer=%q, want ssoURL=%q ssoIssuer=%q",
					after.ssoURL, after.ssoIssuer, before.ssoURL, before.ssoIssuer)
			}
		})
	}
}

func TestConfigValidationWithMetadataURL(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	t.Run("metadataURL makes ssoURL optional", func(t *testing.T) {
		// No ssoURL and no ca/caData: allowed because metadata supplies both.
		c := Config{
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			MetadataURL:  "https://idp.example.com/metadata",
		}
		if _, err := c.openConnector(logger); err != nil {
			t.Fatalf("expected connector to open without ssoURL when metadataURL is set: %v", err)
		}
	})

	t.Run("no metadataURL keeps old requirements", func(t *testing.T) {
		c := Config{
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		}
		if _, err := c.openConnector(logger); err == nil {
			t.Fatal("expected error for missing ssoURL when metadataURL is unset")
		}
	})

	t.Run("no metadataURL requires ca", func(t *testing.T) {
		c := Config{
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			SSOURL:       "http://foo.bar/",
		}
		if _, err := c.openConnector(logger); err == nil {
			t.Fatal("expected error for missing ca/caData when metadataURL is unset")
		}
	})

	t.Run("https metadataURL accepted", func(t *testing.T) {
		c := Config{
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			MetadataURL:  "https://idp.example.com/metadata",
		}
		if _, err := c.openConnector(logger); err != nil {
			t.Fatalf("expected https metadataURL to be accepted: %v", err)
		}
	})

	t.Run("http metadataURL rejected", func(t *testing.T) {
		c := Config{
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			MetadataURL:  "http://idp.example.com/metadata",
		}
		if _, err := c.openConnector(logger); err == nil {
			t.Fatal("expected http metadataURL to be rejected")
		}
	})

	t.Run("metadataURL with explicit ca still works", func(t *testing.T) {
		c := Config{
			CA:           "testdata/ca.crt",
			UsernameAttr: "Name",
			EmailAttr:    "email",
			RedirectURI:  "http://127.0.0.1:5556/dex/callback",
			SSOURL:       "http://foo.bar/",
			MetadataURL:  "https://idp.example.com/metadata",
		}
		if _, err := c.openConnector(logger); err != nil {
			t.Fatalf("expected connector to open: %v", err)
		}
	})
}

func TestMetadataPollerRefreshesCerts(t *testing.T) {
	ca, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	caBlock, _ := pem.Decode(ca)
	if caBlock == nil {
		t.Fatal("no PEM block")
	}

	keyDescriptor := func(certPEM []byte) string {
		block, _ := pem.Decode(certPEM)
		if block == nil {
			t.Fatal("no PEM block")
		}
		return `<md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>` +
			base64.StdEncoding.EncodeToString(block.Bytes) +
			`</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>`
	}
	ssoServices := `<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://idp.example.com/sso"/>`

	var current atomic.Value
	current.Store([]byte(metadataXML(t, keyDescriptor(ca), ssoServices)))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(current.Load().([]byte))
	}))
	defer srv.Close()

	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	// Override the fixed production interval so the test runs quickly.
	p.refreshInterval = 50 * time.Millisecond

	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	signingCerts := func() int {
		st := p.stateSnapshot()
		if st.validator == nil {
			return 0
		}
		certs, _ := st.validator.CertificateStore.Certificates()
		return len(certs)
	}

	// Initial fetch populated the validator.
	if n := signingCerts(); n != 1 {
		t.Fatalf("expected 1 cert after initial fetch, got %d", n)
	}

	// Rotate: serve the second CA cert alongside the first.
	okta, err := os.ReadFile("testdata/okta-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	current.Store([]byte(metadataXML(t, keyDescriptor(ca)+keyDescriptor(okta), ssoServices)))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if signingCerts() == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected poller to pick up the second certificate within 5s")
}

func TestMetadataPollerKeepsLastStateOnFailure(t *testing.T) {
	ca, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	caBlock, _ := pem.Decode(ca)
	if caBlock == nil {
		t.Fatal("no PEM block")
	}
	metaXML := metadataXML(t,
		`<md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>`+
			base64.StdEncoding.EncodeToString(caBlock.Bytes)+
			`</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>`,
		`<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://idp.example.com/sso"/>`)

	var fail atomic.Bool
	hits := atomic.Int32{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(metaXML))
	}))
	defer srv.Close()

	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	p.refreshInterval = 50 * time.Millisecond

	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	storeCerts := func() int {
		certs, _ := p.stateSnapshot().validator.CertificateStore.Certificates()
		return len(certs)
	}

	if got := storeCerts(); got != 1 {
		t.Fatalf("expected 1 cert, got %d", got)
	}

	// Subsequent polls fail; the last known validator must be kept. Wait until
	// at least two failed polls have been served so the poller has processed a
	// failure before checking the retained state.
	fail.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() < 3 {
		t.Fatalf("expected metadata poller to continue polling after failures, got %d requests", hits.Load())
	}
	if got := storeCerts(); got != 1 {
		t.Fatalf("expected last known cert to be retained, got %d", got)
	}
}

// TestMetadataPollerHandlesKeyRotation verifies the feature's core promise: a
// login signed by the original IdP key keeps working, and after the IdP rotates
// to a new key (published alongside the old one in its metadata), a login signed
// by the new key is accepted too.
func TestMetadataPollerHandlesKeyRotation(t *testing.T) {
	ca, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	okta, err := os.ReadFile("testdata/okta-ca.pem")
	if err != nil {
		t.Fatal(err)
	}

	keyDescriptor := func(certPEM []byte) string {
		block, _ := pem.Decode(certPEM)
		if block == nil {
			t.Fatal("no PEM block")
		}
		return `<md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>` +
			base64.StdEncoding.EncodeToString(block.Bytes) +
			`</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>`
	}
	ssoServices := `<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://idp.example.com/sso"/>`
	// Both test responses carry this issuer, so the discovered entityID must
	// match it for the HandlePOST issuer check to pass.
	entityID := "http://www.okta.com/exk91cb99lKkKSYoy0h7"

	var current atomic.Value
	current.Store([]byte(metadataXMLWithEntity(t, entityID, keyDescriptor(ca), ssoServices)))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(current.Load().([]byte))
	}))
	defer srv.Close()

	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	p.refreshInterval = 50 * time.Millisecond
	// Pin certificate validity checks to a time where both test certificates
	// (including okta-ca.pem, which expired in December 2026) are valid.
	p.validationClock = func() time.Time {
		return time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC)
	}

	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }

	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	signingCerts := func() int {
		st := p.stateSnapshot()
		if st.validator == nil {
			return 0
		}
		certs, _ := st.validator.CertificateStore.Certificates()
		return len(certs)
	}

	scopes := connector.Scopes{Groups: true}
	handle := func(respFile string) error {
		resp, err := os.ReadFile(respFile)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.HandlePOST(scopes, base64.StdEncoding.EncodeToString(resp), "6zmm5mguyebwvajyf2sdwwcw6m")
		return err
	}

	// Login signed by the original key succeeds.
	if err := handle("testdata/good-resp.xml"); err != nil {
		t.Fatalf("login signed by original key failed: %v", err)
	}

	// Rotate: the IdP publishes its new key alongside the old one.
	current.Store([]byte(metadataXMLWithEntity(t, entityID, keyDescriptor(ca)+keyDescriptor(okta), ssoServices)))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if signingCerts() == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := signingCerts(); n != 2 {
		t.Fatalf("expected poller to pick up both certs after rotation, got %d", n)
	}

	// Login signed by the rotated key is accepted.
	if err := handle("testdata/okta-resp.xml"); err != nil {
		t.Fatalf("login signed by rotated key failed: %v", err)
	}
}

// TestApplyMetadataUnionsManualAndDiscoveredCerts verifies that the validator
// uses the union of manually configured certs and certs discovered from
// metadata.
func TestApplyMetadataUnionsManualAndDiscoveredCerts(t *testing.T) {
	ca, err := os.ReadFile("testdata/ca.crt")
	if err != nil {
		t.Fatal(err)
	}
	okta, err := os.ReadFile("testdata/okta-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	loadCert := func(pemData []byte) *x509.Certificate {
		block, _ := pem.Decode(pemData)
		if block == nil {
			t.Fatal("no PEM block")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}

	p := &provider{
		manualCerts: []*x509.Certificate{loadCert(ca)},
		logger:      slog.New(slog.DiscardHandler),
	}
	meta := &IdPMetadata{
		EntityID: "https://idp.example.com",
		SSOEndpoints: []SSOEndpoint{
			{Binding: bindingPOST, Location: "https://idp.example.com/sso"},
		},
		SigningCerts: []*x509.Certificate{loadCert(okta)},
	}
	if err := p.applyMetadata(meta); err != nil {
		t.Fatal(err)
	}

	certs, _ := p.stateSnapshot().validator.CertificateStore.Certificates()
	if len(certs) != 2 {
		t.Fatalf("expected manual + discovered certs to be unioned, got %d certs", len(certs))
	}
}

func TestMetadataPollerFirstFetchFailsWithoutFallback(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("expected Start to fail when the first fetch fails without manual certs")
	}
	p.Close()
}

func TestMetadataPollerFirstFetchFailsWithManualFallback(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		SSOURL:       "http://foo.bar/",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("expected Start to tolerate a failing first fetch when manual certs exist: %v", err)
	}
	p.Close()
}

func TestMetadataPollerFirstFetchFailsManualCAWithoutSSOURL(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := Config{
		CA:           "testdata/ca.crt",
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("expected Start to fail when the first fetch fails and no manual ssoURL is set")
	}
	p.Close()
}

func TestMetadataPollerFirstFetchFailsInsecureSkipWithoutSSOURL(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := Config{
		InsecureSkipSignatureValidation: true,
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		MetadataURL:                     srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("expected Start to fail when the first fetch fails and no manual ssoURL is set")
	}
	p.Close()
}

func TestMetadataPollerRedirectOnlySSOFailsStart(t *testing.T) {
	meta := metadataXML(t, "",
		`<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example.com/sso/redirect"/>`)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(meta))
	}))
	defer srv.Close()

	c := Config{
		InsecureSkipSignatureValidation: true,
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		MetadataURL:                     srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	if err := p.Start(context.Background()); err == nil {
		t.Fatal("expected Start to fail when metadata only advertises an HTTP-Redirect SSO endpoint")
	}
	p.Close()
}

func TestMetadataRedirectToHTTPRejected(t *testing.T) {
	var plainHits atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSrv.URL+"/metadata", http.StatusFound)
	}))
	defer tlsSrv.Close()

	c := Config{
		UsernameAttr: "Name",
		EmailAttr:    "email",
		RedirectURI:  "http://127.0.0.1:5556/dex/callback",
		MetadataURL:  tlsSrv.URL,
	}
	p, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p.httpClient.Transport = tlsSrv.Client().Transport

	if _, err := p.fetchMetadata(context.Background()); err == nil {
		t.Fatal("expected redirect from https to http to be rejected")
	} else if !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("expected non-HTTPS redirect error, got %v", err)
	}
	if hits := plainHits.Load(); hits != 0 {
		t.Fatalf("expected plain http redirect target not to be requested, got %d hits", hits)
	}
}

func TestFetchMetadataRejectsOversizedBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), maxMetadataBodySize+1))
	}))
	defer srv.Close()

	p := &provider{
		metadataURL: srv.URL,
		httpClient:  &http.Client{Transport: srv.Client().Transport},
	}
	if _, err := p.fetchMetadata(context.Background()); err == nil {
		t.Fatal("expected oversized metadata document to be rejected")
	} else if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size limit error, got %v", err)
	}
}

func TestFetchMetadataHonorsContextCancellation(t *testing.T) {
	inFlight := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-r.Context().Done()
	}))
	defer srv.Close()

	p := &provider{
		metadataURL: srv.URL,
		httpClient:  &http.Client{Transport: srv.Client().Transport},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.fetchMetadata(ctx)
		done <- err
	}()

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for metadata request to start")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fetchMetadata did not return after context cancellation")
	}
}

func TestMetadataPollerCloseAbortsInFlightRequest(t *testing.T) {
	meta := metadataXML(t, "",
		`<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="https://idp.example.com/sso"/>`)
	var first atomic.Bool
	inFlight := make(chan struct{})
	aborted := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !first.Swap(true) {
			_, _ = w.Write([]byte(meta))
			return
		}
		close(inFlight)
		<-r.Context().Done()
		close(aborted)
	}))
	defer srv.Close()

	c := Config{
		InsecureSkipSignatureValidation: true,
		UsernameAttr:                    "Name",
		EmailAttr:                       "email",
		RedirectURI:                     "http://127.0.0.1:5556/dex/callback",
		MetadataURL:                     srv.URL,
	}
	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := conn
	p.httpClient.Transport = srv.Client().Transport
	p.refreshInterval = 20 * time.Millisecond
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		p.Close()
		t.Fatal("timed out waiting for poll request")
	}
	p.Close()

	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not abort in-flight metadata request")
	}
}

// TestGroupsWhitelistDisallowedErrorType verifies that a response from a user
// outside allowedGroups produces a connector.UserNotInRequiredGroupsError, so
// the callback handler can tell that denial apart from an internal failure.
func TestGroupsWhitelistDisallowedErrorType(t *testing.T) {
	c := Config{
		CA:            "testdata/ca.crt",
		UsernameAttr:  "Name",
		EmailAttr:     "email",
		GroupsAttr:    "groups",
		AllowedGroups: []string{"Nope"},
		RedirectURI:   "http://127.0.0.1:5556/dex/callback",
		// Never logging in, don't need this.
		SSOURL: "http://foo.bar/",
	}

	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatalf("parse test time: %v", err)
	}

	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return now }
	st := conn.stateSnapshot()
	if st.validator != nil && len(st.certs) > 0 {
		st.validator.Clock = dsig.NewFakeClockAt(st.certs[0].NotBefore.Add(time.Hour))
	}

	resp, err := os.ReadFile("testdata/good-resp.xml")
	if err != nil {
		t.Fatal(err)
	}

	scopes := connector.Scopes{Groups: true}
	_, err = conn.HandlePOST(scopes, base64.StdEncoding.EncodeToString(resp), "6zmm5mguyebwvajyf2sdwwcw6m")

	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Fatalf("got %T (%v), want *connector.UserNotInRequiredGroupsError", err, err)
	}
	if groupsErr.UserID != "eric.chiang+okta@coreos.com" {
		t.Errorf("got user id %q, want %q", groupsErr.UserID, "eric.chiang+okta@coreos.com")
	}
	if len(groupsErr.Groups) != 1 || groupsErr.Groups[0] != "Nope" {
		t.Errorf("got allowed groups %v, want [Nope]", groupsErr.Groups)
	}
}

// TestGroupsWhitelistDisallowedWhenGroupsNotRequested covers the sibling denial
// branch: allowedGroups is configured but the login carries no groups scope, so
// dex cannot evaluate membership. That is still a membership denial, so it must
// produce the same connector.UserNotInRequiredGroupsError the callback handler
// renders as 403 rather than a bare error it renders as a 500.
func TestGroupsWhitelistDisallowedWhenGroupsNotRequested(t *testing.T) {
	c := Config{
		CA:            "testdata/ca.crt",
		UsernameAttr:  "Name",
		EmailAttr:     "email",
		GroupsAttr:    "groups",
		AllowedGroups: []string{"Nope"},
		RedirectURI:   "http://127.0.0.1:5556/dex/callback",
		// Never logging in, don't need this.
		SSOURL: "http://foo.bar/",
	}

	now, err := time.Parse(timeFormat, "2017-04-04T04:34:59.330Z")
	if err != nil {
		t.Fatalf("parse test time: %v", err)
	}

	conn, err := c.openConnector(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	conn.now = func() time.Time { return now }
	if conn.state.validator != nil && len(conn.state.certs) > 0 {
		conn.state.validator.Clock = dsig.NewFakeClockAt(conn.state.certs[0].NotBefore.Add(time.Hour))
	}

	resp, err := os.ReadFile("testdata/good-resp.xml")
	if err != nil {
		t.Fatal(err)
	}

	scopes := connector.Scopes{Groups: false}
	_, err = conn.HandlePOST(scopes, base64.StdEncoding.EncodeToString(resp), "6zmm5mguyebwvajyf2sdwwcw6m")

	var groupsErr *connector.UserNotInRequiredGroupsError
	if !errors.As(err, &groupsErr) {
		t.Fatalf("got %T (%v), want *connector.UserNotInRequiredGroupsError", err, err)
	}
	if groupsErr.UserID != "eric.chiang+okta@coreos.com" {
		t.Errorf("got user id %q, want %q", groupsErr.UserID, "eric.chiang+okta@coreos.com")
	}
	if len(groupsErr.Groups) != 1 || groupsErr.Groups[0] != "Nope" {
		t.Errorf("got allowed groups %v, want [Nope]", groupsErr.Groups)
	}
}
