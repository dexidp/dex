package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dexidp/dex/storage"
	"github.com/dexidp/dex/storage/memory"
)

func TestNewLogger(t *testing.T) {
	t.Run("JSON", func(t *testing.T) {
		logger, err := newLogger(slog.LevelInfo, "json", nil)
		require.NoError(t, err)
		require.NotEqual(t, (*slog.Logger)(nil), logger)
	})

	t.Run("Text", func(t *testing.T) {
		logger, err := newLogger(slog.LevelError, "text", nil)
		require.NoError(t, err)
		require.NotEqual(t, (*slog.Logger)(nil), logger)
	})

	t.Run("Unknown", func(t *testing.T) {
		logger, err := newLogger(slog.LevelError, "gofmt", nil)
		require.Error(t, err)
		require.Equal(t, "log format is not one of the supported values (json, text): gofmt", err.Error())
		require.Equal(t, (*slog.Logger)(nil), logger)
	})
}

func TestApplyWebTLSPreferences(t *testing.T) {
	defaultCiphers := []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}

	t.Run("configured", func(t *testing.T) {
		cfg := &tls.Config{CipherSuites: defaultCiphers}
		err := applyWebTLSPreferences(cfg, Web{
			TLSCiphers:          []string{"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384"},
			TLSCurvePreferences: []string{"X25519"},
		})
		require.NoError(t, err)
		assert.Equal(t, []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384}, cfg.CipherSuites)
		assert.Equal(t, []tls.CurveID{tls.X25519}, cfg.CurvePreferences)
	})

	t.Run("not configured", func(t *testing.T) {
		cfg := &tls.Config{CipherSuites: defaultCiphers}
		require.NoError(t, applyWebTLSPreferences(cfg, Web{}))
		assert.Equal(t, defaultCiphers, cfg.CipherSuites)
		assert.Nil(t, cfg.CurvePreferences)
	})

	t.Run("invalid", func(t *testing.T) {
		cfg := &tls.Config{}
		err := applyWebTLSPreferences(cfg, Web{TLSCiphers: []string{"TLS_FAKE_CIPHER"}})
		assert.ErrorContains(t, err, `invalid TLS cipher suites: unsupported cipher suite "TLS_FAKE_CIPHER"`)
	})
}

func TestParseCurvePreferences(t *testing.T) {
	tests := []struct {
		name        string
		input       []string
		want        []tls.CurveID
		wantErr     bool
		errContains string
	}{
		{
			name:    "empty",
			input:   nil,
			want:    nil,
			wantErr: false,
		},
		{
			name:  "single valid curve",
			input: []string{"X25519"},
			want:  []tls.CurveID{tls.X25519},
		},
		{
			name:  "multiple valid curves",
			input: []string{"X25519", "CurveP256", "CurveP384", "CurveP521"},
			want: []tls.CurveID{
				tls.X25519,
				tls.CurveP256,
				tls.CurveP384,
				tls.CurveP521,
			},
		},
		{
			name:        "unknown curve",
			input:       []string{"X25519", "UnknownCurve"},
			want:        nil,
			wantErr:     true,
			errContains: `unknown curve: "UnknownCurve"`,
		},
		{
			name:        "unknown curve as first entry",
			input:       []string{"UnknownCurve"},
			want:        nil,
			wantErr:     true,
			errContains: `unknown curve: "UnknownCurve"`,
		},
		{
			name:        "unknown curve after valid curves",
			input:       []string{"CurveP256", "UnknownCurve", "CurveP384"},
			want:        nil,
			wantErr:     true,
			errContains: `unknown curve: "UnknownCurve"`,
		},
		{
			name:  "duplicate curves",
			input: []string{"CurveP256", "CurveP256", "X25519"},
			want: []tls.CurveID{
				tls.CurveP256,
				tls.CurveP256,
				tls.X25519,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseCurvePreferences(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				assert.Contains(t, err.Error(), tt.errContains)
				if got != nil {
					t.Errorf("got curves = %v, want nil", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseCipherSuites(t *testing.T) {
	tests := []struct {
		name        string
		input       []string
		wantErr     bool
		errContains string
		validate    func(t *testing.T, got []uint16)
	}{
		{
			name:    "empty input",
			input:   []string{},
			wantErr: false,
			validate: func(t *testing.T, got []uint16) {
				assert.Empty(t, got)
			},
		},
		{
			name:    "single valid cipher",
			input:   []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"},
			wantErr: false,
			validate: func(t *testing.T, got []uint16) {
				require.Len(t, got, 1)
				assert.Equal(t, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, got[0])
			},
		},
		{
			name: "multiple valid ciphers",
			input: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
			},
			wantErr: false,
			validate: func(t *testing.T, got []uint16) {
				require.Len(t, got, 2)
				assert.Equal(t, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, got[0])
				assert.Equal(t, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384, got[1])
			},
		},
		{
			name:    "insecure cipher",
			input:   []string{"TLS_RSA_WITH_3DES_EDE_CBC_SHA"},
			wantErr: false,
			validate: func(t *testing.T, got []uint16) {
				require.Len(t, got, 1)
				assert.Equal(t, tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA, got[0])
			},
		},
		{
			name:        "unsupported cipher",
			input:       []string{"TLS_FAKE_CIPHER"},
			wantErr:     true,
			errContains: `unsupported cipher suite "TLS_FAKE_CIPHER"`,
		},
		{
			name: "TLS 1.3 cipher",
			input: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_AES_256_GCM_SHA384",
			},
			wantErr:     true,
			errContains: `cipher suite "TLS_AES_256_GCM_SHA384" is TLS 1.3 only`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseCipherSuites(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, strings.Contains(err.Error(), tt.errContains))
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			tt.validate(t, got)
		})
	}
}

// TestWebHTTPSClientCA performs real HTTPS handshakes against a server using
// the TLS config runServe builds for the web HTTPS endpoint.
func TestWebHTTPSClientCA(t *testing.T) {
	dir := t.TempDir()

	serverCA, serverCAKey := newTestCA(t, "server CA")
	serverCert, serverKey := newTestLeaf(t, serverCA, serverCAKey, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	certFile := writeTestPEM(t, dir, "tls.crt", "CERTIFICATE", serverCert.Raw)
	keyFile := writeTestKey(t, dir, "tls.key", serverKey)

	clientCA, clientCAKey := newTestCA(t, "client CA")
	clientCAFile := writeTestPEM(t, dir, "client-ca.crt", "CERTIFICATE", clientCA.Raw)
	trustedCert, trustedKey := newTestLeaf(t, clientCA, clientCAKey, "trusted client", x509.ExtKeyUsageClientAuth)

	otherCA, otherCAKey := newTestCA(t, "other CA")
	untrustedCert, untrustedKey := newTestLeaf(t, otherCA, otherCAKey, "untrusted client", x509.ExtKeyUsageClientAuth)

	serve := func(t *testing.T, caFile string) string {
		t.Helper()
		web := Web{TLSCert: certFile, TLSKey: keyFile, TLSClientCA: caFile}
		tlsConfig, err := newWebTLSConfig(slog.New(slog.DiscardHandler), web, &tls.Config{MinVersion: tls.VersionTLS12})
		require.NoError(t, err)

		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		server := &http.Server{
			Handler:   http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			TLSConfig: tlsConfig,
			ErrorLog:  log.New(io.Discard, "", 0),
		}
		go server.ServeTLS(l, "", "")
		t.Cleanup(func() { server.Close() })
		return "https://" + l.Addr().String()
	}

	get := func(url string, clientCert *tls.Certificate) error {
		roots := x509.NewCertPool()
		roots.AddCert(serverCA)
		client := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{
				RootCAs: roots,
				// Send the certificate even if it isn't from a CA the server asks for.
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					if clientCert == nil {
						return &tls.Certificate{}, nil
					}
					return clientCert, nil
				},
			}},
		}
		resp, err := client.Get(url)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("unexpected status %d", resp.StatusCode)
		}
		return nil
	}

	trusted := tls.Certificate{Certificate: [][]byte{trustedCert.Raw}, PrivateKey: trustedKey}
	untrusted := tls.Certificate{Certificate: [][]byte{untrustedCert.Raw}, PrivateKey: untrustedKey}

	t.Run("client CA configured", func(t *testing.T) {
		url := serve(t, clientCAFile)
		assert.NoError(t, get(url, &trusted), "client certificate signed by the client CA")
		assert.Error(t, get(url, nil), "no client certificate")
		assert.Error(t, get(url, &untrusted), "client certificate signed by another CA")
	})

	t.Run("client CA reloaded", func(t *testing.T) {
		caFile := writeTestPEM(t, t.TempDir(), "client-ca.crt", "CERTIFICATE", clientCA.Raw)
		url := serve(t, caFile)
		require.NoError(t, get(url, &trusted))
		require.Error(t, get(url, &untrusted))

		// Replace the CA file the way a rename into place (e.g. a Kubernetes secret update) does.
		newCAFile := writeTestPEM(t, t.TempDir(), "client-ca.crt", "CERTIFICATE", otherCA.Raw)
		require.NoError(t, os.Rename(newCAFile, caFile))

		require.Eventually(t, func() bool {
			return get(url, &untrusted) == nil
		}, 10*time.Second, 50*time.Millisecond, "client certificate signed by the new CA")
		assert.Error(t, get(url, &trusted), "client certificate signed by the old CA")
	})

	t.Run("no client CA", func(t *testing.T) {
		url := serve(t, "")
		assert.NoError(t, get(url, nil), "no client certificate")
	})
}

func newTestCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func newTestLeaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, name string, usage x509.ExtKeyUsage) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if ip := net.ParseIP(name); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func writeTestPEM(t *testing.T, dir, name, blockType string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600))
	return path
}

func writeTestKey(t *testing.T, dir, name string, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return writeTestPEM(t, dir, name, "EC PRIVATE KEY", der)
}

type flakyStorageConfig struct {
	failures int
	calls    int
}

func (c *flakyStorageConfig) Open(logger *slog.Logger) (storage.Storage, error) {
	c.calls++
	if c.calls <= c.failures {
		return nil, errors.New("connection refused")
	}
	return memory.New(logger), nil
}

func TestOpenStorage(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	pauses := []time.Duration{time.Millisecond, time.Millisecond}

	tests := []struct {
		name      string
		failures  int
		wantCalls int
		wantErr   bool
	}{
		{name: "opens at once", failures: 0, wantCalls: 1},
		{name: "opens on the last attempt", failures: 2, wantCalls: 3},
		{name: "gives up", failures: 10, wantCalls: 3, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := &flakyStorageConfig{failures: tc.failures}
			s, err := openStorage(config, logger, pauses)
			require.Equal(t, tc.wantCalls, config.calls)
			if tc.wantErr {
				require.ErrorContains(t, err, "connection refused")
				return
			}
			require.NoError(t, err)
			require.NoError(t, s.Close())
		})
	}
}

func TestStaticClientEmptyEnv(t *testing.T) {
	t.Setenv("DEX_TEST_EMPTY", "")
	t.Setenv("DEX_TEST_SET", "value")

	// The connector without an ID stops runServe right after the clients are
	// read, so a client that is accepted ends with this error.
	const accepted = "ID, Type and Name fields are required for a connector"

	tests := []struct {
		name    string
		client  string
		wantErr string
	}{
		{"secret variable is set", "id: app, secretEnv: DEX_TEST_SET", accepted},
		{"secret variable is empty", "id: app, secretEnv: DEX_TEST_EMPTY", `"DEX_TEST_EMPTY" from SecretEnv is empty or not set for client "app"`},
		{"secret variable is not set", "id: app, secretEnv: DEX_TEST_MISSING", `"DEX_TEST_MISSING" from SecretEnv is empty or not set for client "app"`},
		{"public client", "id: app, public: true, secretEnv: DEX_TEST_EMPTY", accepted},
		{"id variable is set", "idEnv: DEX_TEST_SET, secret: s", accepted},
		{"id variable is not set", "idEnv: DEX_TEST_MISSING, secret: s", `"DEX_TEST_MISSING" from IDEnv is empty or not set`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(config, []byte(`
issuer: http://127.0.0.1:5556/dex
storage: {type: memory}
web: {http: 127.0.0.1:0}
staticClients:
- {name: App, `+tc.client+`}
connectors:
- {name: Stop, type: mockCallback}
`), 0o600))

			require.ErrorContains(t, runServe(serveOptions{config: config}), tc.wantErr)
		})
	}
}

func TestDefaultGrantTypesPassword(t *testing.T) {
	tests := []struct {
		name   string
		flag   string
		oauth2 OAuth2
		want   bool
	}{
		{name: "flag off", flag: "false", want: true},
		{name: "default list", flag: "true", want: false},
		{name: "password connector", flag: "true", oauth2: OAuth2{PasswordConnector: "local"}, want: true},
		{name: "listed", flag: "true", oauth2: OAuth2{GrantTypes: []string{"password"}}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEX_PASSWORD_GRANT_ALL_CONNECTORS", tc.flag)
			c := Config{OAuth2: tc.oauth2}
			applyConfigOverrides(serveOptions{}, &c)
			require.Equal(t, tc.want, slices.Contains(c.OAuth2.GrantTypes, "password"))
		})
	}
}
