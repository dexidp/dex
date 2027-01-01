package flows

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"os"
	"time"
)

// newHTTPClient creates an *http.Client with optional custom root CAs and debug logging.
func newHTTPClient(rootCAs string, debug bool) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()

	if rootCAs != "" {
		pool := x509.NewCertPool()
		rootCABytes, err := os.ReadFile(rootCAs)
		if err != nil {
			return nil, fmt.Errorf("failed to read root-ca: %v", err)
		}
		if !pool.AppendCertsFromPEM(rootCABytes) {
			return nil, fmt.Errorf("no certs found in root CA file %q", rootCAs)
		}
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.RootCAs = pool
	}

	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	if debug {
		client.Transport = debugTransport{transport}
	}

	return client, nil
}

// debugTransport wraps an http.RoundTripper and logs full request/response details.
type debugTransport struct {
	t http.RoundTripper
}

func (d debugTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqDump, err := httputil.DumpRequest(req, true)
	if err != nil {
		return nil, err
	}
	slog.Info(string(reqDump))

	resp, err := d.t.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	respDump, err := httputil.DumpResponse(resp, true)
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	slog.Info(string(respDump))
	return resp, nil
}
