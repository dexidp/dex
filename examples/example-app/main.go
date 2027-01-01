package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/dexidp/dex/examples/example-app/server"
)

// defaultSessionCheck is short enough that a browser which is not signed in here
// soon picks up a session it has started with dex elsewhere.
const defaultSessionCheck = 30 * time.Second

func cmd() *cobra.Command {
	var (
		opts    server.Options
		listen  string
		tlsCert string
		tlsKey  string
	)

	c := cobra.Command{
		Use:   "example-app",
		Short: "A workbench for trying out dex",
		Long: `A workbench for trying out and showing what dex can do.

The Flow tester mode is an OpenID Connect client that runs dex's flows and shows
what is sent and what comes back. The Admin API mode manages dex over its gRPC
API, which needs --grpc-addr.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errors.New("surplus arguments provided")
			}

			opts.ListenAddr = listen
			s, err := server.New(opts)
			if err != nil {
				return err
			}
			return s.Run(listen, tlsCert, tlsKey)
		},
	}

	flags := c.Flags()

	// This client.
	flags.StringVar(&opts.ClientID, "client-id", "example-app", "OAuth2 client ID of this application.")
	flags.StringVar(&opts.ClientSecret, "client-secret", "ZXhhbXBsZS1hcHAtc2VjcmV0", "OAuth2 client secret of this application. Empty runs it as a public client.")
	flags.StringVar(&opts.RedirectURI, "redirect-uri", "http://127.0.0.1:5555/callback", "Callback URL for OAuth2 responses. Its path is where this app serves the callback.")
	flags.BoolVar(&opts.PKCE, "pkce", true, "Default PKCE option of authorization requests: S256, or off when false. A public client always uses S256.")

	// The provider.
	flags.StringVar(&opts.IssuerURL, "issuer", "http://127.0.0.1:5556/dex", "URL of the OpenID Connect issuer.")
	flags.StringVar(&opts.RootCAs, "issuer-root-ca", "", "Root certificate authorities for the issuer. Defaults to host certs.")
	flags.DurationVar(&opts.SessionCheckInterval, "session-check-interval", defaultSessionCheck,
		"Paces the prompt=none session check for a browser that is not signed in; a signed-in one is checked on each load of the front page. Zero turns the check off. There is no check when the provider has no sessions.")

	// The management API.
	flags.StringVar(&opts.GRPCAddr, "grpc-addr", "", "Address of dex's gRPC API for the Admin API mode, e.g. 127.0.0.1:5557.")
	flags.StringVar(&opts.GRPCCA, "grpc-ca", "", "CA certificate for the gRPC API. Without it the connection is plaintext.")
	flags.StringVar(&opts.GRPCClientCert, "grpc-client-cert", "", "Client certificate for the gRPC API. Used with --grpc-ca.")
	flags.StringVar(&opts.GRPCClientKey, "grpc-client-key", "", "Client key for the gRPC API. Used with --grpc-ca.")

	// This process.
	flags.StringVar(&listen, "listen", "http://127.0.0.1:5555", "HTTP(S) address to listen at.")
	flags.StringVar(&tlsCert, "tls-cert", "", "X509 cert file to present when serving HTTPS.")
	flags.StringVar(&tlsKey, "tls-key", "", "Private key for the HTTPS cert.")
	flags.BoolVar(&opts.Debug, "debug", false, "Print all requests and responses to and from the issuer.")

	return &c
}

func main() {
	if err := cmd().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
}
