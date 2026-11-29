package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/m8-team/platform/internal/platform/health"
	healthhttp "github.com/m8-team/platform/internal/platform/health/adapters/http"
	"github.com/m8-team/platform/internal/platform/health/checks"
	resourcemanagerpb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager"
	grpcadapter "github.com/m8-team/platform/internal/resourcemanager/adapter/grpc"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/orgaccess"
	"go.uber.org/fx"
	"google.golang.org/protobuf/encoding/protojson"
)

type HealthHTTPConfig struct {
	Address string
}

type HTTPConfig struct {
	Address string
	tls     *tls.Config
}

type resourceManagerHTTPHandler struct {
	http.Handler
}

type healthHTTPHandler struct {
	http.Handler
}

const yaRuHealthCheckName = "Ping ya.ru"

func resourceManagerHTTPModule(cfg HTTPConfig) fx.Option {
	return fx.Module(
		"resource-manager-http",
		fx.Supply(cfg.normalized()),
		fx.Provide(newResourceManagerHTTPHandler),
		fx.Invoke(registerResourceManagerHTTPServer),
	)
}

func healthHTTPModule(cfg HealthHTTPConfig) fx.Option {
	return fx.Module(
		"resource-manager-health-http",
		fx.Supply(cfg.normalized()),
		fx.Provide(newHealthHTTPHandler),
		fx.Invoke(registerResourceManagerHealthChecks),
		fx.Invoke(registerHealthHTTPServer),
	)
}

func newResourceManagerHTTPHandler(
	resourceServer resourcemanagerpb.ResourceManagerServiceServer,
	relationshipServer resourcemanagerpb.OrganizationRelationshipServiceServer,
	orgStructureServer *grpcadapter.OrgStructureServer,
	cfg resourcemanager.Config,
) (resourceManagerHTTPHandler, error) {
	if resourceServer == nil || relationshipServer == nil || orgStructureServer == nil {
		return resourceManagerHTTPHandler{}, errors.New("resource manager and org structure HTTP services are required")
	}

	gateway := runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			MarshalOptions: protojson.MarshalOptions{
				UseProtoNames: false,
			},
			UnmarshalOptions: protojson.UnmarshalOptions{
				DiscardUnknown: false,
			},
		}),
	)
	if err := resourcemanagerpb.RegisterResourceManagerServiceHandlerServer(
		context.Background(),
		gateway,
		resourceServer,
	); err != nil {
		return resourceManagerHTTPHandler{}, fmt.Errorf("register resource manager HTTP gateway: %w", err)
	}

	if err := resourcemanagerpb.RegisterOrganizationRelationshipServiceHandlerServer(
		context.Background(), gateway, relationshipServer,
	); err != nil {
		return resourceManagerHTTPHandler{}, fmt.Errorf("register relationship HTTP gateway: %w", err)
	}

	var structureAPI resourcemanagerpb.OrgStructureServiceServer = orgStructureServer
	var changesAPI resourcemanagerpb.OrgUnitChangeSetServiceServer = orgStructureServer
	if cfg.AllowUnauthenticated {
		// Only available when appOptions has already enforced loopback-only
		// HTTP and gRPC listeners. The Tenant is resolved from a trusted
		// Resource Manager Organization, never from request headers.
		development := &localOrgStructureHTTPServer{
			OrgStructureServiceServer:     orgStructureServer,
			OrgUnitChangeSetServiceServer: orgStructureServer,
			resources:                     resourceServer,
		}
		structureAPI, changesAPI = development, development
	}
	if err := resourcemanagerpb.RegisterOrgStructureServiceHandlerServer(
		context.Background(), gateway, structureAPI,
	); err != nil {
		return resourceManagerHTTPHandler{}, fmt.Errorf("register org structure HTTP gateway: %w", err)
	}
	if err := resourcemanagerpb.RegisterOrgUnitChangeSetServiceHandlerServer(
		context.Background(), gateway, changesAPI,
	); err != nil {
		return resourceManagerHTTPHandler{}, fmt.Errorf("register org unit change set HTTP gateway: %w", err)
	}

	if cfg.OrganizationEvents.Topic != "" {
		const maxCreateBody = 2 << 20
		bounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/resource-manager/v1/resources" {
				r.Body = http.MaxBytesReader(w, r.Body, maxCreateBody)
			}
			gateway.ServeHTTP(w, r)
		})
		return resourceManagerHTTPHandler{Handler: orgaccess.CaptureHTTPAuthorization(bounded)}, nil
	}
	return resourceManagerHTTPHandler{Handler: gateway}, nil
}

func newHealthHTTPHandler(registry health.Registry) healthHTTPHandler {
	mux := http.NewServeMux()
	healthhttp.NewHandler(registry).RegisterRoutes(mux)
	return healthHTTPHandler{Handler: mux}
}

func registerResourceManagerHealthChecks(registry health.Registry) error {
	return health.Register(registry, health.Config{
		Spec: health.Spec{
			Name: yaRuHealthCheckName,
			Target: health.Target{
				Kind:   health.TargetKindDependency,
				Name:   "ya.ru",
				Module: "resource-manager",
			},
			Kinds:       []health.Kind{health.KindReadiness},
			Criticality: health.CriticalityOptional,
			Timeout:     1 * time.Second,
			Interval:    10 * time.Second,
		},
		Check: checks.NewHTTPCheck("ya.ru", http.DefaultClient, "https://ya.ru"),
	})
}

func registerResourceManagerHTTPServer(
	lifecycle fx.Lifecycle,
	handler resourceManagerHTTPHandler,
	cfg HTTPConfig,
) error {
	cfg = cfg.normalized()
	return registerHTTPServer(lifecycle, "resource manager http", cfg.Address, handler.Handler, cfg.tls)
}

func registerHealthHTTPServer(lifecycle fx.Lifecycle, handler healthHTTPHandler, cfg HealthHTTPConfig) error {
	cfg = cfg.normalized()
	return registerHTTPServer(lifecycle, "health http", cfg.Address, handler.Handler, nil)
}

func registerHTTPServer(lifecycle fx.Lifecycle, name, address string, handler http.Handler, tlsConfig *tls.Config) error {
	if address == "" {
		return fmt.Errorf("%w: %s address is empty", ErrInvalidConfigValue, name)
	}

	server := &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsConfig,
	}

	lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			listener, err := net.Listen("tcp", address)
			if err != nil {
				return fmt.Errorf("listen %s %s: %w", name, address, err)
			}

			go func() {
				if tlsConfig != nil {
					_ = server.ServeTLS(listener, "", "")
					return
				}
				_ = server.Serve(listener)
			}()

			return nil
		},
		OnStop: func(ctx context.Context) error {
			if err := server.Shutdown(ctx); err != nil {
				return fmt.Errorf("shutdown %s: %w", name, errors.Join(err, server.Close()))
			}

			return nil
		},
	})

	return nil
}

func (c HTTPConfig) normalized() HTTPConfig {
	c.Address = strings.TrimSpace(c.Address)
	if c.Address == "" {
		c.Address = defaultHTTPAddress
	}

	return c
}

func (c HealthHTTPConfig) normalized() HealthHTTPConfig {
	c.Address = strings.TrimSpace(c.Address)
	if c.Address == "" {
		c.Address = defaultHealthHTTPAddress
	}

	return c
}
