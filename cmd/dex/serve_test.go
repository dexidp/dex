package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// reloadErrHandler signals on errCh whenever the TLS reloader logs a failed reload.
type reloadErrHandler struct {
	slog.Handler
	errCh chan struct{}
}

func (reloadErrHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h reloadErrHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "reload TLS config" {
		select {
		case h.errCh <- struct{}{}:
		default:
		}
	}
	return nil
}

func writeTestKeyPair(t *testing.T, certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
}

func TestTLSReloaderKeepsConfigOnReloadError(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	writeTestKeyPair(t, certFile, keyFile)

	errCh := make(chan struct{}, 1)
	logger := slog.New(reloadErrHandler{Handler: slog.DiscardHandler, errCh: errCh})

	tlsConfig, err := newTLSReloader(logger, certFile, keyFile, "", &tls.Config{})
	require.NoError(t, err)
	require.NotNil(t, tlsConfig.GetCertificate)

	// Replace the certificate with an invalid one; fsnotify reports the rename as a Create.
	tmp := filepath.Join(dir, "tls.crt.tmp")
	require.NoError(t, os.WriteFile(tmp, []byte("not a certificate"), 0o600))
	require.NoError(t, os.Rename(tmp, certFile))

	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("reload error was not reported")
	}

	// The previous certificate must still be served after a failed reload.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		cert, err := tlsConfig.GetCertificate(&tls.ClientHelloInfo{})
		require.NoError(t, err)
		require.NotNil(t, cert)
		time.Sleep(10 * time.Millisecond)
	}
}
