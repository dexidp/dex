package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	gosundheit "github.com/AppsFlyer/go-sundheit"
	"github.com/AppsFlyer/go-sundheit/checks"
	gosundheithttp "github.com/AppsFlyer/go-sundheit/http"
	"github.com/fsnotify/fsnotify"
	"github.com/ghodss/yaml"
	grpcprometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"github.com/oklog/run"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/reflection"

	"github.com/dexidp/dex/api/v2"
	"github.com/dexidp/dex/pkg/featureflags"
	"github.com/dexidp/dex/pkg/health"
	"github.com/dexidp/dex/server"
	"github.com/dexidp/dex/server/apiserver"
	"github.com/dexidp/dex/server/authflow"
	"github.com/dexidp/dex/server/connectors"
	"github.com/dexidp/dex/server/grants"
	"github.com/dexidp/dex/server/mfa"
	"github.com/dexidp/dex/server/session"
	"github.com/dexidp/dex/server/signer"
	"github.com/dexidp/dex/server/tokens"
	"github.com/dexidp/dex/storage"
)

type serveOptions struct {
	// Config file path
	config string

	// Flags
	webHTTPAddr   string
	webHTTPSAddr  string
	telemetryAddr string
	grpcAddr      string
}

var buildInfo = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name:      "build_info",
		Namespace: "dex",
		Help:      "A metric with a constant '1' value labeled by version from which Dex was built.",
	},
	[]string{"version", "go_version", "platform"},
)

func commandServe() *cobra.Command {
	options := serveOptions{}

	cmd := &cobra.Command{
		Use:     "serve [flags] [config file]",
		Short:   "Launch Dex",
		Example: "dex serve config.yaml",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true

			options.config = args[0]

			return runServe(options)
		},
	}

	flags := cmd.Flags()

	flags.StringVar(&options.webHTTPAddr, "web-http-addr", "", "Web HTTP address")
	flags.StringVar(&options.webHTTPSAddr, "web-https-addr", "", "Web HTTPS address")
	flags.StringVar(&options.telemetryAddr, "telemetry-addr", "", "Telemetry address")
	flags.StringVar(&options.grpcAddr, "grpc-addr", "", "gRPC API address")

	return cmd
}

func runServe(options serveOptions) error {
	configFile := options.config
	configData, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("failed to read config file %s: %v", configFile, err)
	}

	var c Config

	jsonConfigData, err := yaml.YAMLToJSON(configData)
	if err != nil {
		return fmt.Errorf("error parse config file %s: %v", configFile, err)
	}

	if err := configUnmarshaller(jsonConfigData, &c); err != nil {
		return fmt.Errorf("error unmarshalling config file %s: %v", configFile, err)
	}

	applyConfigOverrides(options, &c)

	logger, err := newLogger(c.Logger.Level, c.Logger.Format, c.Logger.ExcludeFields)
	if err != nil {
		return fmt.Errorf("invalid config: %v", err)
	}

	logger.Info(
		"Version info",
		"dex_version", version,
		slog.Group("go",
			"version", runtime.Version(),
			"os", runtime.GOOS,
			"arch", runtime.GOARCH,
		),
	)

	if c.Logger.Level != slog.LevelInfo {
		logger.Info("config using log level", "level", c.Logger.Level)
	}
	if err := c.Validate(); err != nil {
		return err
	}

	logger.Info("config issuer", "issuer", c.Issuer)

	prometheusRegistry := prometheus.NewRegistry()

	prometheusRegistry.MustRegister(buildInfo)
	recordBuildInfo()

	err = prometheusRegistry.Register(collectors.NewGoCollector())
	if err != nil {
		return fmt.Errorf("failed to register Go runtime metrics: %v", err)
	}

	err = prometheusRegistry.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if err != nil {
		return fmt.Errorf("failed to register process metrics: %v", err)
	}

	grpcMetrics := grpcprometheus.NewServerMetrics()
	err = prometheusRegistry.Register(grpcMetrics)
	if err != nil {
		return fmt.Errorf("failed to register gRPC server metrics: %v", err)
	}

	var grpcOptions []grpc.ServerOption

	allowedTLSCiphers := []uint16{
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
	}

	allowedTLSVersions := map[string]int{
		"1.2": tls.VersionTLS12,
		"1.3": tls.VersionTLS13,
	}

	if c.GRPC.TLSCert != "" {
		tlsMinVersion := tls.VersionTLS12
		if c.GRPC.TLSMinVersion != "" {
			tlsMinVersion = allowedTLSVersions[c.GRPC.TLSMinVersion]
		}
		tlsMaxVersion := 0 // default for max is whatever Go defaults to
		if c.GRPC.TLSMaxVersion != "" {
			tlsMaxVersion = allowedTLSVersions[c.GRPC.TLSMaxVersion]
		}
		baseTLSConfig := &tls.Config{
			MinVersion:               uint16(tlsMinVersion),
			MaxVersion:               uint16(tlsMaxVersion),
			CipherSuites:             allowedTLSCiphers,
			PreferServerCipherSuites: true,
		}

		tlsConfig, err := newTLSReloader(logger, c.GRPC.TLSCert, c.GRPC.TLSKey, c.GRPC.TLSClientCA, baseTLSConfig)
		if err != nil {
			return fmt.Errorf("invalid config: get gRPC TLS: %v", err)
		}

		if c.GRPC.TLSClientCA != "" {
			// Only add metrics if client auth is enabled
			grpcOptions = append(grpcOptions,
				grpc.StreamInterceptor(grpcMetrics.StreamServerInterceptor()),
				grpc.UnaryInterceptor(grpcMetrics.UnaryServerInterceptor()),
			)
		}

		grpcOptions = append(grpcOptions, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}

	s, err := openStorage(c.Storage.Config, logger, storageOpenPauses)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %v", err)
	}
	defer s.Close()

	logger.Info("config storage", "storage_type", c.Storage.Type)

	idJAGPolicies := make(map[string]grants.IDJAGPolicy)
	if len(c.StaticClients) > 0 {
		clients := make([]storage.Client, len(c.StaticClients))
		for i, sc := range c.StaticClients {
			client := sc.Client
			if client.Name == "" {
				return fmt.Errorf("invalid config: Name field is required for a client")
			}
			if client.ID == "" && client.IDEnv == "" {
				return fmt.Errorf("invalid config: ID or IDEnv field is required for a client")
			}
			if client.IDEnv != "" {
				if client.ID != "" {
					return fmt.Errorf("invalid config: ID and IDEnv fields are exclusive for client %q", client.ID)
				}
				client.ID = os.Getenv(client.IDEnv)
				if client.ID == "" {
					return fmt.Errorf("invalid config: environment variable %q from IDEnv is empty or not set", client.IDEnv)
				}
			}
			if client.Secret == "" && client.SecretEnv == "" && !client.Public {
				return fmt.Errorf("invalid config: Secret or SecretEnv field is required for client %q", client.ID)
			}
			if client.SecretEnv != "" {
				if client.Secret != "" {
					return fmt.Errorf("invalid config: Secret and SecretEnv fields are exclusive for client %q", client.ID)
				}
				client.Secret = os.Getenv(client.SecretEnv)
				// A client with an empty secret authenticates without one.
				if client.Secret == "" && !client.Public {
					return fmt.Errorf("invalid config: environment variable %q from SecretEnv is empty or not set for client %q", client.SecretEnv, client.ID)
				}
			}
			if sc.IDJAGPolicy != nil {
				audiences := make(map[string]grants.IDJAGAudience, len(sc.IDJAGPolicy.Audiences))
				for audience, policy := range sc.IDJAGPolicy.Audiences {
					audiences[audience] = grants.IDJAGAudience(policy)
				}
				idJAGPolicies[client.ID] = grants.IDJAGPolicy{Audiences: audiences}
			}
			logger.Info("config static client", "client_name", client.Name)
			if uris := client.URIsWithFragment(); len(uris) > 0 {
				logger.Warn("client URIs should not have a fragment", "client_id", client.ID, "uris", uris)
			}
			clients[i] = client
		}
		s = storage.WithStaticClients(s, clients)
	}
	if len(c.StaticPasswords) > 0 {
		passwords := make([]storage.Password, len(c.StaticPasswords))
		for i, p := range c.StaticPasswords {
			passwords[i] = storage.Password(p)
		}
		s = storage.WithStaticPasswords(s, passwords, logger)
	}

	storageConnectors := make([]storage.Connector, len(c.StaticConnectors))
	for i, c := range c.StaticConnectors {
		if c.ID == "" || c.Name == "" || c.Type == "" {
			return fmt.Errorf("invalid config: ID, Type and Name fields are required for a connector")
		}
		if c.Config == nil {
			return fmt.Errorf("invalid config: no config field for connector %q", c.ID)
		}
		for _, gt := range c.GrantTypes {
			if !connectors.ConnectorGrantTypes[gt] {
				return fmt.Errorf("invalid config: unknown grant type %q for connector %q", gt, c.ID)
			}
		}
		logger.Info("config connector", "connector_id", c.ID)

		// convert to a storage connector object
		conn, err := ToStorageConnector(c)
		if err != nil {
			return fmt.Errorf("failed to initialize storage connectors: %v", err)
		}
		storageConnectors[i] = conn
	}

	if c.EnablePasswordDB {
		storageConnectors = append(storageConnectors, storage.Connector{
			ID:   connectors.LocalConnector,
			Name: "Email",
			Type: connectors.LocalConnector,
		})
		logger.Info("config connector: local passwords enabled")
	}

	s = storage.WithStaticConnectors(s, storageConnectors)

	if len(c.OAuth2.ResponseTypes) > 0 {
		logger.Info("config response types accepted", "response_types", c.OAuth2.ResponseTypes)
	}
	if c.OAuth2.SkipApprovalScreen {
		logger.Info("config skipping approval screen")
	}
	if c.OAuth2.PasswordConnector != "" {
		logger.Info("config using password grant connector", "password_connector", c.OAuth2.PasswordConnector)
	}
	if len(c.Web.AllowedOrigins) > 0 {
		logger.Info("config allowed origins", "origins", c.Web.AllowedOrigins)
	}
	if featureflags.ContinueOnConnectorFailure.Enabled() {
		logger.Info("continue on connector failure feature flag enabled")
	}

	// explicitly convert to UTC.
	now := func() time.Time { return time.Now().UTC() }

	healthChecker := gosundheit.New()

	// Parse expiry durations
	idTokensValidFor := 24 * time.Hour // default
	if c.Expiry.IDTokens != "" {
		var err error
		idTokensValidFor, err = time.ParseDuration(c.Expiry.IDTokens)
		if err != nil {
			return fmt.Errorf("invalid config value %q for id token expiry: %v", c.Expiry.IDTokens, err)
		}
		// The value doubles as the ceiling on per-connector overrides, where
		// 0 would read as "no ceiling".
		if idTokensValidFor <= 0 {
			return fmt.Errorf("invalid config value %q for id token expiry: must be positive", c.Expiry.IDTokens)
		}
		logger.Info("config id tokens", "valid_for", idTokensValidFor)
	}

	// Create signer
	var signerInstance signer.Signer
	switch c.Signer.Type {
	case "vault":
		vaultConfig, ok := c.Signer.Config.(*signer.VaultConfig)
		if !ok {
			return fmt.Errorf("invalid vault signer config")
		}
		signerInstance, err = vaultConfig.Open(context.Background())
		if err != nil {
			return fmt.Errorf("failed to open vault signer: %v", err)
		}
		logger.Info("signer configured", "type", "vault")
	case "local":
		localConfig, ok := c.Signer.Config.(*signer.LocalConfig)
		if !ok {
			return fmt.Errorf("invalid local signer config")
		}
		if localConfig.KeysRotationPeriod == "" {
			return fmt.Errorf("failed to open local signer: signer.config.keysRotationPeriod must be specified")
		}
		if c.Expiry.SigningKeys != "" {
			logger.Warn("both expiry.signingKeys and signer.config.keysRotationPeriod specified, using signer.config.keysRotationPeriod")
		}
		signerInstance, err = localConfig.Open(context.Background(), s, idTokensValidFor, now, logger)
		if err != nil {
			return fmt.Errorf("failed to open local signer: %v", err)
		}
		logger.Info("signer configured", "type", "local", "keys_rotation_period", localConfig.KeysRotationPeriod)
	case "": // Default to local signer
		// Handle deprecated expiry.signingKeys configuration
		if c.Expiry.SigningKeys != "" {
			logger.Warn("config expiry.signingKeys will be removed in a future release",
				"use_instead", "signer.config.keysRotationPeriod",
				"current_value", c.Expiry.SigningKeys, "deprecated", true)
		} else {
			c.Expiry.SigningKeys = "6h"
		}
		localConfig := signer.LocalConfig{KeysRotationPeriod: c.Expiry.SigningKeys}
		signerInstance, err = localConfig.Open(context.Background(), s, idTokensValidFor, now, logger)
		if err != nil {
			return fmt.Errorf("failed to open local signer: %v", err)
		}
		logger.Info("signer configured", "type", "local", "keys_rotation_period", localConfig.KeysRotationPeriod)
	default:
		return fmt.Errorf("unknown signer type %q", c.Signer.Type)
	}

	serverConfig := server.Config{
		AllowedGrantTypes:       c.OAuth2.GrantTypes,
		SupportedResponseTypes:  c.OAuth2.ResponseTypes,
		SkipApprovalScreen:      c.OAuth2.SkipApprovalScreen,
		AlwaysShowLoginScreen:   c.OAuth2.AlwaysShowLoginScreen,
		PasswordConnector:       c.OAuth2.PasswordConnector,
		TokenExchangeDelegation: delegationPolicies(c.OAuth2.TokenExchange.Delegation),
		PKCE: authflow.PKCEConfig{
			Enforce:                       c.OAuth2.PKCE.Enforce,
			CodeChallengeMethodsSupported: c.OAuth2.PKCE.CodeChallengeMethodsSupported,
		},
		Headers:                    c.Web.Headers.ToHTTPHeader(),
		AllowedOrigins:             c.Web.AllowedOrigins,
		AllowedHeaders:             c.Web.AllowedHeaders,
		Issuer:                     c.Issuer,
		Storage:                    s,
		Web:                        c.Frontend,
		Logger:                     logger,
		Now:                        now,
		PrometheusRegistry:         prometheusRegistry,
		HealthChecker:              healthChecker,
		ContinueOnConnectorFailure: featureflags.ContinueOnConnectorFailure.Enabled(),
		Signer:                     signerInstance,
		IDTokensValidFor:           idTokensValidFor,
		MFAProviders:               buildMFAProviders(c.MFA.Authenticators, c.Issuer, logger),
		DefaultMFAChain:            c.MFA.DefaultMFAChain,
	}

	if c.Expiry.AuthRequests != "" {
		authRequests, err := time.ParseDuration(c.Expiry.AuthRequests)
		if err != nil {
			return fmt.Errorf("invalid config value %q for auth request expiry: %v", c.Expiry.AuthRequests, err)
		}
		logger.Info("config auth requests", "valid_for", authRequests)
		serverConfig.AuthRequestsValidFor = authRequests
	}
	if c.Expiry.DeviceRequests != "" {
		deviceRequests, err := time.ParseDuration(c.Expiry.DeviceRequests)
		if err != nil {
			return fmt.Errorf("invalid config value %q for device request expiry: %v", c.Expiry.DeviceRequests, err)
		}
		logger.Info("config device requests", "valid_for", deviceRequests)
		serverConfig.DeviceRequestsValidFor = deviceRequests
	}
	if c.OAuth2.TokenExchange.idJAGEnabled() {
		serverConfig.IDJAG = &grants.IDJAGConfig{Policies: idJAGPolicies}
		if c.Expiry.IDJAGTokens != "" {
			idJAGTokens, err := time.ParseDuration(c.Expiry.IDJAGTokens)
			if err != nil {
				return fmt.Errorf("invalid config value %q for ID-JAG expiry: %v", c.Expiry.IDJAGTokens, err)
			}
			logger.Info("config ID-JAG tokens", "valid_for", idJAGTokens)
			serverConfig.IDJAG.ValidFor = idJAGTokens
		}
	}
	refreshTokenPolicy, err := tokens.NewRefreshTokenPolicy(
		logger,
		c.Expiry.RefreshTokens.DisableRotation,
		c.Expiry.RefreshTokens.ValidIfNotUsedFor,
		c.Expiry.RefreshTokens.AbsoluteLifetime,
		c.Expiry.RefreshTokens.ReuseInterval,
	)
	if err != nil {
		return fmt.Errorf("invalid refresh token expiration policy config: %v", err)
	}

	serverConfig.RefreshTokenPolicy = refreshTokenPolicy

	if featureflags.SessionsEnabled.Enabled() {
		sessionConfig, err := parseSessionConfig(c.Sessions)
		if err != nil {
			return fmt.Errorf("invalid session config: %v", err)
		}
		serverConfig.SessionConfig = sessionConfig
		logger.Info("config sessions",
			"cookie_name", sessionConfig.CookieName,
			"absolute_lifetime", sessionConfig.AbsoluteLifetime,
			"valid_if_not_used_for", sessionConfig.ValidIfNotUsedFor,
		)
	}

	serverConfig.RealIPHeader = c.Web.ClientRemoteIP.Header
	serverConfig.TrustedRealIPCIDRs, err = c.Web.ClientRemoteIP.ParseTrustedProxies()
	if err != nil {
		return fmt.Errorf("failed to parse client remote IP settings: %v", err)
	}
	if serverConfig.RealIPHeader != "" && len(serverConfig.TrustedRealIPCIDRs) == 0 {
		logger.Warn("web.clientRemoteIP.header is set without web.clientRemoteIP.trustedProxies; "+
			"the header is ignored because any client could spoof it",
			"header", serverConfig.RealIPHeader)
	}

	serv, err := server.NewServer(context.Background(), serverConfig)
	if err != nil {
		return fmt.Errorf("failed to initialize server: %v", err)
	}

	telemetryRouter := http.NewServeMux()
	telemetryRouter.Handle("/metrics", promhttp.HandlerFor(prometheusRegistry, promhttp.HandlerOpts{}))

	// Configure health checker
	{
		handler := gosundheithttp.HandleHealthJSON(healthChecker)
		telemetryRouter.Handle("/healthz", handler)

		// Kubernetes style health checks
		telemetryRouter.HandleFunc("/healthz/live", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})
		telemetryRouter.Handle("/healthz/ready", handler)
	}

	healthChecker.RegisterCheck(
		&checks.CustomCheck{
			CheckName: "storage",
			// The check performs I/O; wrapped so that an unresponsive backend
			// cannot leave it hanging. See health.NewTimeoutCheckFunc.
			CheckFunc: health.NewTimeoutCheckFunc(
				storage.NewCustomHealthCheckFunc(serverConfig.Storage, serverConfig.Now),
				health.DefaultTimeout,
			),
		},
		gosundheit.ExecutionPeriod(15*time.Second),
		gosundheit.InitiallyPassing(true),
	)

	var group run.Group

	// Set up telemetry server
	if c.Telemetry.HTTP != "" {
		const name = "telemetry"

		logger.Info("listening on", "server", name, "address", c.Telemetry.HTTP)

		l, err := net.Listen("tcp", c.Telemetry.HTTP)
		if err != nil {
			return fmt.Errorf("listening (%s) on %s: %v", name, c.Telemetry.HTTP, err)
		}

		if c.Telemetry.EnableProfiling {
			pprofHandler(telemetryRouter)
		}

		server := &http.Server{
			Handler: telemetryRouter,
		}
		defer server.Close()

		group.Add(func() error {
			return server.Serve(l)
		}, func(err error) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			logger.Debug("starting graceful shutdown", "server", name)
			if err := server.Shutdown(ctx); err != nil {
				logger.Error("graceful shutdown", "server", name, "err", err)
			}
		})
	}

	// Set up http server
	if c.Web.HTTP != "" {
		const name = "http"

		logger.Info("listening on", "server", name, "address", c.Web.HTTP)

		l, err := net.Listen("tcp", c.Web.HTTP)
		if err != nil {
			return fmt.Errorf("listening (%s) on %s: %v", name, c.Web.HTTP, err)
		}

		server := &http.Server{
			Handler: serv,
		}
		defer server.Close()

		group.Add(func() error {
			return server.Serve(l)
		}, func(err error) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			logger.Debug("starting graceful shutdown", "server", name)
			if err := server.Shutdown(ctx); err != nil {
				logger.Error("graceful shutdown", "server", name, "err", err)
			}
		})
	}

	// Set up https server
	if c.Web.HTTPS != "" {
		const name = "https"

		logger.Info("listening on", "server", name, "address", c.Web.HTTPS)

		l, err := net.Listen("tcp", c.Web.HTTPS)
		if err != nil {
			return fmt.Errorf("listening (%s) on %s: %v", name, c.Web.HTTPS, err)
		}

		tlsMinVersion := tls.VersionTLS12
		if c.Web.TLSMinVersion != "" {
			tlsMinVersion = allowedTLSVersions[c.Web.TLSMinVersion]
		}
		tlsMaxVersion := 0 // default for max is whatever Go defaults to
		if c.Web.TLSMaxVersion != "" {
			tlsMaxVersion = allowedTLSVersions[c.Web.TLSMaxVersion]
		}

		baseTLSConfig := &tls.Config{
			MinVersion:               uint16(tlsMinVersion),
			MaxVersion:               uint16(tlsMaxVersion),
			CipherSuites:             allowedTLSCiphers,
			PreferServerCipherSuites: true,
		}
		if err := applyWebTLSPreferences(baseTLSConfig, c.Web); err != nil {
			return fmt.Errorf("invalid config: %v", err)
		}

		tlsConfig, err := newWebTLSConfig(logger, c.Web, baseTLSConfig)
		if err != nil {
			return fmt.Errorf("invalid config: get HTTP TLS: %v", err)
		}

		server := &http.Server{
			Handler:   serv,
			TLSConfig: tlsConfig,
		}
		defer server.Close()

		group.Add(func() error {
			return server.ServeTLS(l, "", "")
		}, func(err error) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			logger.Debug("starting graceful shutdown", "server", name)
			if err := server.Shutdown(ctx); err != nil {
				logger.Error("graceful shutdown", "server", name, "err", err)
			}
		})
	}

	// Set up grpc server
	if c.GRPC.Addr != "" {
		logger.Info("listening on", "server", "grpc", "address", c.GRPC.Addr)

		if c.GRPC.TLSClientCA == "" {
			// The gRPC API grants full administrative access (client secret reads,
			// password/connector/identity CRUD). Its only built-in caller
			// authentication is mutual TLS via grpc.tlsClientCA; without it, anyone
			// who can reach the port controls the identity provider. This is a valid
			// setup only when a trusted front-facing service authenticates callers.
			logger.Warn("grpc: API server has no client certificate authentication (grpc.tlsClientCA is unset); "+
				"it exposes full administrative access. Ensure the port is only reachable by an authenticated, trusted service, "+
				"or set grpc.tlsClientCA to require mutual TLS.",
				"tls", c.GRPC.TLSCert != "")
		}

		grpcListener, err := net.Listen("tcp", c.GRPC.Addr)
		if err != nil {
			return fmt.Errorf("listening (grpc) on %s: %w", c.GRPC.Addr, err)
		}

		grpcSrv := grpc.NewServer(grpcOptions...)
		api.RegisterDexServer(grpcSrv, apiserver.NewAPI(serverConfig.Storage, logger, version, serv.Connectors(), serv.Discovery(), serv.Backchannel(), serv.ExpiryPolicy()))

		grpcMetrics.InitializeMetrics(grpcSrv)
		if c.GRPC.Reflection {
			logger.Info("enabling reflection in grpc service")
			reflection.Register(grpcSrv)
		}

		group.Add(func() error {
			return grpcSrv.Serve(grpcListener)
		}, func(err error) {
			logger.Debug("starting graceful shutdown", "server", "grpc")
			grpcSrv.GracefulStop()
		})
	}

	group.Add(run.SignalHandler(context.Background(), os.Interrupt, syscall.SIGTERM))
	if err := group.Run(); err != nil {
		if !errors.Is(err, run.ErrSignal) {
			return fmt.Errorf("run groups: %w", err)
		}
		logger.Info("shutdown now", "err", err)
	}
	return nil
}

// newWebTLSConfig returns the reloading TLS config for the web HTTPS endpoint.
func newWebTLSConfig(logger *slog.Logger, web Web, baseConfig *tls.Config) (*tls.Config, error) {
	return newTLSReloader(logger, web.TLSCert, web.TLSKey, web.TLSClientCA, baseConfig)
}

// applyWebTLSPreferences sets the cipher suites and curve preferences configured in web on cfg.
// Settings that are not configured leave cfg unchanged.
func applyWebTLSPreferences(cfg *tls.Config, web Web) error {
	if len(web.TLSCiphers) > 0 {
		ciphers, err := parseCipherSuites(web.TLSCiphers)
		if err != nil {
			return fmt.Errorf("invalid TLS cipher suites: %w", err)
		}
		cfg.CipherSuites = ciphers
	}
	if len(web.TLSCurvePreferences) > 0 {
		curves, err := parseCurvePreferences(web.TLSCurvePreferences)
		if err != nil {
			return fmt.Errorf("invalid TLS curve preferences: %w", err)
		}
		cfg.CurvePreferences = curves
	}
	return nil
}

// parseCipherSuites parses a list of cipher suite names and returns their corresponding IDs.
// Only TLS 1.0–1.2 cipher suites are accepted, since TLS 1.3 cipher suites are not configurable.
func parseCipherSuites(names []string) ([]uint16, error) {
	cipherMap := make(map[string]*tls.CipherSuite)
	for _, cs := range tls.CipherSuites() {
		cipherMap[cs.Name] = cs
	}
	for _, cs := range tls.InsecureCipherSuites() {
		cipherMap[cs.Name] = cs
	}
	ids := make([]uint16, 0, len(names))
	for _, name := range names {
		cs, ok := cipherMap[name]
		if !ok {
			return nil, fmt.Errorf("unsupported cipher suite %q", name)
		}
		if !slices.ContainsFunc(cs.SupportedVersions, func(v uint16) bool { return v <= tls.VersionTLS12 }) {
			return nil, fmt.Errorf("cipher suite %q is TLS 1.3 only: TLS 1.3 cipher suites are not configurable", name)
		}
		ids = append(ids, cs.ID)
	}
	return ids, nil
}

// parseCurvePreferences parses a list of curve names into a list of CurveID values.
func parseCurvePreferences(names []string) ([]tls.CurveID, error) {
	if len(names) == 0 {
		return nil, nil
	}
	curves := make([]tls.CurveID, 0, len(names))
	for _, name := range names {
		if id, ok := allowedCurveNames[name]; ok {
			curves = append(curves, id)
		} else {
			return nil, fmt.Errorf("unknown curve: %q (supported: %v)", name, slices.Sorted(maps.Keys(allowedCurveNames)))
		}
	}
	return curves, nil
}

func applyConfigOverrides(options serveOptions, config *Config) {
	if options.webHTTPAddr != "" {
		config.Web.HTTP = options.webHTTPAddr
	}

	if options.webHTTPSAddr != "" {
		config.Web.HTTPS = options.webHTTPSAddr
	}

	if options.telemetryAddr != "" {
		config.Telemetry.HTTP = options.telemetryAddr
	}

	if options.grpcAddr != "" {
		config.GRPC.Addr = options.grpcAddr
	}

	if config.Frontend.Dir == "" {
		config.Frontend.Dir = os.Getenv("DEX_FRONTEND_DIR")
	}

	if len(config.OAuth2.GrantTypes) == 0 {
		config.OAuth2.GrantTypes = []string{
			"authorization_code",
			"implicit",
			"password",
			"refresh_token",
			"urn:ietf:params:oauth:grant-type:device_code",
			"urn:ietf:params:oauth:grant-type:token-exchange",
		}
		if featureflags.ClientCredentialGrantEnabledByDefault.Enabled() {
			config.OAuth2.GrantTypes = append(config.OAuth2.GrantTypes, "client_credentials")
		}
	}
}

func pprofHandler(router *http.ServeMux) {
	router.HandleFunc("/debug/pprof/", pprof.Index)
	router.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	router.HandleFunc("/debug/pprof/profile", pprof.Profile)
	router.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	router.HandleFunc("/debug/pprof/trace", pprof.Trace)
}

// newTLSReloader returns a [tls.Config] with GetCertificate or GetConfigForClient set
// to reload certificates from the given paths on SIGHUP, file writes, or atomic file and projected volume updates.
func newTLSReloader(logger *slog.Logger, certFile, keyFile, caFile string, baseConfig *tls.Config) (*tls.Config, error) {
	// trigger reload on channel
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGHUP)

	// files to watch
	watchFiles := map[string]struct{}{
		certFile: {},
		keyFile:  {},
	}
	if caFile != "" {
		watchFiles[caFile] = struct{}{}
	}
	watchDirs := make(map[string]struct{}) // dedupe dirs
	for f := range watchFiles {
		dir := filepath.Dir(f)
		if !strings.HasPrefix(f, dir) {
			// normalize name to have ./ prefix if only a local path was provided
			// can't pass "" to watcher.Add
			watchFiles[dir+string(filepath.Separator)+f] = struct{}{}
		}
		watchDirs[dir] = struct{}{}
	}
	// trigger reload on file change
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create watcher for TLS reloader: %v", err)
	}
	// recommended by fsnotify: watch the dir to handle renames
	// https://pkg.go.dev/github.com/fsnotify/fsnotify#hdr-Watching_files
	for dir := range watchDirs {
		logger.Debug("watching dir", "dir", dir)
		err := watcher.Add(dir)
		if err != nil {
			return nil, fmt.Errorf("watch dir for TLS reloader: %v", err)
		}
	}

	// load once outside the goroutine so we can return an error on misconfig
	initialConfig, err := loadTLSConfig(certFile, keyFile, caFile, baseConfig)
	if err != nil {
		return nil, fmt.Errorf("load TLS config: %v", err)
	}

	// stored version of current tls config
	ptr := &atomic.Pointer[tls.Config]{}
	ptr.Store(initialConfig)

	// start background worker to reload certs
	go func() {
	loop:
		for {
			select {
			case sig := <-sigc:
				logger.Debug("reloading cert from signal", "signal", sig)
			case evt := <-watcher.Events:
				_, watchedFile := watchFiles[evt.Name]
				_, watchedDir := watchDirs[filepath.Dir(evt.Name)]
				projectedUpdate := watchedDir && filepath.Base(evt.Name) == "..data" && evt.Has(fsnotify.Create)
				if !projectedUpdate && (!watchedFile || !evt.Has(fsnotify.Create|fsnotify.Write)) {
					continue loop
				}
				logger.Debug("reloading cert from fsnotify", "event", evt.Name, "operation", evt.Op.String())
			case err := <-watcher.Errors:
				logger.Error("TLS reloader watch", "err", err)
			}

			loaded, err := loadTLSConfig(certFile, keyFile, caFile, baseConfig)
			if err != nil {
				logger.Error("reload TLS config", "err", err)
				continue
			}
			ptr.Store(loaded)
		}
	}()

	// https://pkg.go.dev/crypto/tls#baseConfig
	// Server configurations must set one of Certificates, GetCertificate or GetConfigForClient.
	if caFile != "" {
		// grpc will use this via tls.Server for mTLS
		initialConfig.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) { return ptr.Load(), nil }
	} else {
		// net/http only uses Certificates or GetCertificate
		initialConfig = initialConfig.Clone()
		initialConfig.Certificates = nil // Always call GetCertificate, including clients without SNI.
		initialConfig.GetCertificate = func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) { return &ptr.Load().Certificates[0], nil }
	}
	return initialConfig, nil
}

// loadTLSConfig loads the given file paths into a [tls.Config]
func loadTLSConfig(certFile, keyFile, caFile string, baseConfig *tls.Config) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("loading TLS keypair: %v", err)
	}
	loadedConfig := baseConfig.Clone() // copy
	loadedConfig.Certificates = []tls.Certificate{cert}
	if caFile != "" {
		cPool := x509.NewCertPool()
		clientCert, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("reading from client CA file: %v", err)
		}
		if !cPool.AppendCertsFromPEM(clientCert) {
			return nil, errors.New("failed to parse client CA")
		}

		loadedConfig.ClientAuth = tls.RequireAndVerifyClientCert
		loadedConfig.ClientCAs = cPool
	}
	return loadedConfig, nil
}

// recordBuildInfo publishes information about Dex version and runtime info through an info metric (gauge).
func recordBuildInfo() {
	buildInfo.WithLabelValues(version, runtime.Version(), fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)).Set(1)
}

func parseSessionConfig(s *Sessions) (*session.Config, error) {
	sc := &session.Config{
		CookieName:                 "dex_session",
		AbsoluteLifetime:           24 * time.Hour,
		ValidIfNotUsedFor:          1 * time.Hour,
		RememberMeCheckedByDefault: true,
	}
	if s != nil {
		if s.CookieName != "" {
			sc.CookieName = s.CookieName
		}
		if s.AbsoluteLifetime != "" {
			d, err := time.ParseDuration(s.AbsoluteLifetime)
			if err != nil {
				return nil, fmt.Errorf("invalid absoluteLifetime %q: %v", s.AbsoluteLifetime, err)
			}
			sc.AbsoluteLifetime = d
		}
		if s.ValidIfNotUsedFor != "" {
			d, err := time.ParseDuration(s.ValidIfNotUsedFor)
			if err != nil {
				return nil, fmt.Errorf("invalid validIfNotUsedFor %q: %v", s.ValidIfNotUsedFor, err)
			}
			sc.ValidIfNotUsedFor = d
		}
		if s.RememberMeCheckedByDefault != nil {
			sc.RememberMeCheckedByDefault = *s.RememberMeCheckedByDefault
		}
		if s.CookieEncryptionKey != "" {
			sc.CookieEncryptionKey = []byte(s.CookieEncryptionKey)
		}
		if s.SSOSharedWithDefault != "" {
			sc.SSOSharedWithDefault = s.SSOSharedWithDefault
		}
	}
	if sc.AbsoluteLifetime <= 0 {
		return nil, fmt.Errorf("absoluteLifetime must be positive, got %v", sc.AbsoluteLifetime)
	}
	if sc.ValidIfNotUsedFor <= 0 {
		return nil, fmt.Errorf("validIfNotUsedFor must be positive, got %v", sc.ValidIfNotUsedFor)
	}
	if sc.ValidIfNotUsedFor > sc.AbsoluteLifetime {
		return nil, fmt.Errorf("validIfNotUsedFor (%v) must not exceed absoluteLifetime (%v)", sc.ValidIfNotUsedFor, sc.AbsoluteLifetime)
	}
	if k := len(sc.CookieEncryptionKey); k > 0 && k != 16 && k != 24 && k != 32 {
		return nil, fmt.Errorf("cookieEncryptionKey must be 16, 24, or 32 bytes (AES-128/192/256), got %d", k)
	}
	switch sc.SSOSharedWithDefault {
	case "", "none", "all":
		// valid
	default:
		return nil, fmt.Errorf("ssoSharedWithDefault must be \"none\" or \"all\", got %q", sc.SSOSharedWithDefault)
	}
	return sc, nil
}

func buildMFAProviders(authenticators []MFAAuthenticator, issuerURL string, logger *slog.Logger) map[string]mfa.Provider {
	if len(authenticators) == 0 {
		return nil
	}

	providers := make(map[string]mfa.Provider, len(authenticators))
	for _, auth := range authenticators {
		switch auth.Type {
		case "TOTP":
			var cfg TOTPConfig
			if err := json.Unmarshal(auth.Config, &cfg); err != nil {
				logger.Error("failed to parse TOTP config", "id", auth.ID, "err", err)
				continue
			}
			providers[auth.ID] = mfa.NewTOTPProvider(cfg.Issuer, auth.ConnectorTypes)
			logger.Info("MFA authenticator configured", "id", auth.ID, "type", auth.Type)
		case "WebAuthn":
			var cfg WebAuthnConfig
			if err := json.Unmarshal(auth.Config, &cfg); err != nil {
				logger.Error("failed to parse WebAuthn config", "id", auth.ID, "err", err)
				continue
			}
			provider, err := mfa.NewWebAuthnProvider(cfg.RPDisplayName, cfg.RPID, cfg.RPOrigins,
				cfg.AttestationPreference, cfg.Timeout, issuerURL, auth.ConnectorTypes)
			if err != nil {
				logger.Error("failed to create WebAuthn provider", "id", auth.ID, "err", err)
				continue
			}
			providers[auth.ID] = provider
			logger.Info("MFA authenticator configured", "id", auth.ID, "type", auth.Type)
		default:
			logger.Error("unknown MFA authenticator type, skipping", "id", auth.ID, "type", auth.Type)
		}
	}
	return providers
}

// storageOpenPauses are the pauses between attempts to open the storage at startup,
// 30 seconds in total. The database often starts together with dex and needs a moment.
var storageOpenPauses = []time.Duration{
	time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second,
}

// openStorage opens the storage, trying again after each pause if it fails.
func openStorage(config StorageConfig, logger *slog.Logger, pauses []time.Duration) (storage.Storage, error) {
	for _, pause := range pauses {
		s, err := config.Open(logger)
		if err == nil {
			return s, nil
		}
		logger.Warn("failed to open storage, will retry", "err", err, "retry_in", pause)
		time.Sleep(pause)
	}
	return config.Open(logger)
}

func delegationPolicies(policies []DelegationPolicy) []grants.DelegationPolicy {
	out := make([]grants.DelegationPolicy, 0, len(policies))
	for _, p := range policies {
		out = append(out, grants.DelegationPolicy{ClientID: p.ClientID, ActorConnectors: p.ActorConnectors, AllowedAudiences: p.AllowedAudiences, AllowedScopes: p.AllowedScopes})
	}
	return out
}
