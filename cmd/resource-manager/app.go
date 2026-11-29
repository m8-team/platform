package main

import (
	"crypto/tls"
	"errors"
	"net"
	"os"
	"strings"

	"github.com/m8-team/platform/internal/platform/health"
	grpcserver "github.com/m8-team/platform/internal/platform/server/grpc"
	"github.com/m8-team/platform/internal/resourcemanager"
	grpcadapter "github.com/m8-team/platform/internal/resourcemanager/adapter/grpc"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/orgaccess"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func NewApp(cfg Config) *fx.App {
	return fx.New(appOptions(cfg)...)
}

func appOptions(cfg Config) []fx.Option {
	// The legacy local bypass may only be used on loopback.
	// Never allow a remote caller to acquire tenant-wide administration.
	if cfg.AllowUnauthenticated && (!loopbackOnly(cfg.HTTP.Address) || !loopbackOnly(cfg.GRPC.Address)) {
		return []fx.Option{fx.Error(errors.New("M8_RM_ALLOW_UNAUTHENTICATED requires loopback-only HTTP and gRPC listeners"))}
	}
	var grpcOptions []grpc.ServerOption
	var pilotOptions []fx.Option
	if cfg.OrganizationEvents.Topic != "" {
		if cfg.AllowUnauthenticated {
			return []fx.Option{fx.Error(errors.New("organization event pilot requires authenticated transport"))}
		}
		cert, err := tls.LoadX509KeyPair(cfg.PilotTLSCertFile, cfg.PilotTLSKeyFile)
		if err != nil {
			return []fx.Option{fx.Error(errors.New("organization event pilot TLS key pair is unavailable"))}
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		grpcOptions = append(grpcOptions, grpc.Creds(credentials.NewTLS(tlsConfig.Clone())))
		cfg.HTTP.tls = tlsConfig
		secret, err := os.ReadFile(cfg.IdentityClientSecretFile)
		if err != nil {
			return []fx.Option{fx.Error(errors.New("organization event pilot identity client secret is unavailable"))}
		}
		authorizer, err := orgaccess.NewOrganizationAuthorizer(cfg.OrganizationAuthorization, strings.TrimSpace(string(secret)))
		if err != nil {
			return []fx.Option{fx.Error(err)}
		}
		pilotOptions = append(pilotOptions, fx.Supply(fx.Annotate(authorizer, fx.As(new(ports.OrganizationCreationAuthorizer)))))
	}
	options := []fx.Option{
		health.FxModule,
		resourceManagerHTTPModule(cfg.HTTP),
		healthHTTPModule(cfg.HealthHTTP),
		grpcserver.Module(cfg.GRPC, grpcOptions...),
		resourcemanager.Module(resourcemanager.Config{
			ServiceName:          "resource-manager",
			Debug:                cfg.Debug,
			AllowUnauthenticated: cfg.AllowUnauthenticated,
			SoftDeleteRetention:  cfg.SoftDeleteRetention,
			PageTokenKey:         cfg.PageTokenKey,
			YDBDSN:               cfg.YDBDSN,
			YDBTablePrefix:       cfg.YDBTablePrefix,
			AccessModelRevision:  cfg.AccessModelRevision,
			OrganizationEvents:   cfg.OrganizationEvents,
		}),
		grpcadapter.Module(),
	}

	options = append(options, pilotOptions...)
	if !cfg.Debug {
		options = append([]fx.Option{fx.NopLogger}, options...)
	}

	return options
}

func loopbackOnly(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	return host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}
