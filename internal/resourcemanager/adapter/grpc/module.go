package grpcadapter

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	accessusecase "github.com/m8-team/platform/internal/access/app/usecase"
	grpcserver "github.com/m8-team/platform/internal/platform/server/grpc"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/memory"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/orgaccess"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/ydb"
	"github.com/m8-team/platform/internal/resourcemanager/app/orgstructure"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	_ "github.com/ydb-platform/ydb-go-sdk/v3"
	"go.uber.org/fx"
	"google.golang.org/grpc"
)

// Register the new canonical v1 service, not the retired OrganizationService.
func Module() fx.Option {
	return fx.Module("resource-manager-v1-grpc",
		fx.Provide(v1engine.NewStore),
		fx.Provide(provideResourceStorage),
		fx.Provide(newConfiguredOrgStructureServer),
		fx.Provide(fx.Annotate(newOrgStructureRegistration, fx.ResultTags(grpcserver.RegistrationResultTag))),
		fx.Provide(newConfiguredResourceServer),
		fx.Provide(NewOrganizationRelationshipServer),
		fx.Provide(asRelationshipServiceServer),
		fx.Provide(fx.Annotate(newRelationshipRegistration, fx.ResultTags(grpcserver.RegistrationResultTag))),
		fx.Provide(asV1ServiceServer),
		fx.Provide(fx.Annotate(newRegistration, fx.ResultTags(grpcserver.RegistrationResultTag))),
	)
}
func asV1ServiceServer(server *ResourceServer) pb.ResourceManagerServiceServer { return server }
func asRelationshipServiceServer(server *OrganizationRelationshipServer) pb.OrganizationRelationshipServiceServer {
	return server
}
func newRelationshipRegistration(server *OrganizationRelationshipServer) grpcserver.Registration {
	return func(registrar grpc.ServiceRegistrar) error {
		pb.RegisterOrganizationRelationshipServiceServer(registrar, server)
		return nil
	}
}
func newRegistration(server *ResourceServer) grpcserver.Registration {
	return func(registrar grpc.ServiceRegistrar) error {
		pb.RegisterResourceManagerServiceServer(registrar, server)
		return nil
	}
}

// newOrgStructureRegistration registers the typed v1 organization graph APIs.
// The production security gate is deny-all until M8 Access is connected.
func newOrgStructureRegistration(s *OrgStructureServer) grpcserver.Registration {
	return func(registrar grpc.ServiceRegistrar) error {
		pb.RegisterOrgStructureServiceServer(registrar, s)
		pb.RegisterOrgUnitChangeSetServiceServer(registrar, s)
		return nil
	}
}

type orgStructureGRPCParams struct {
	fx.In
	Store  orgstructure.Store
	Config resourcemanager.Config
	Access *accessusecase.CheckPermissionHandler `optional:"true"`
	Impact orgaccess.ImpactReviewer              `optional:"true"`
}

func newConfiguredOrgStructureServer(p orgStructureGRPCParams) (*OrgStructureServer, error) {
	return newOrgStructureServerWithImpact(p.Store, p.Config, p.Access, p.Impact)
}

// Selects YDB when configured; the memory store is never used as a silent
// substitute for a failed YDB connection. Production must configure YDB.
func provideOrgStructureStore(cfg resourcemanager.Config, lifecycle fx.Lifecycle) (orgstructure.Store, error) {
	if cfg.YDBDSN == "" {
		// With no DSN production authorization still fails closed.
		return memory.NewOrgStructureStore(), nil
	}
	if cfg.AllowUnauthenticated {
		return nil, fmt.Errorf("YDB mode cannot enable unauthenticated development access")
	}
	db, err := sql.Open("ydb", cfg.YDBDSN)
	if err != nil {
		return nil, fmt.Errorf("open YDB: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect YDB: %w", err)
	}
	store, err := ydb.NewStore(db, cfg.YDBTablePrefix)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	lifecycle.Append(fx.Hook{OnStop: func(context.Context) error { return db.Close() }})
	return store, nil
}

type resourceServerParams struct {
	fx.In
	Store    *v1engine.Store
	Config   resourcemanager.Config
	OrgStore orgstructure.Store
	Pilot    *organizationPilotBackend
}

func newConfiguredResourceServer(p resourceServerParams) (*ResourceServer, error) {
	store, cfg, orgStore := p.Store, p.Config, p.OrgStore
	if p.Pilot != nil {
		server := NewDurableResourceServer(p.Pilot.catalog, cfg)
		server.pilot = p.Pilot
		return server, nil
	}
	if cfg.YDBDSN != "" {
		ydbStore, ok := orgStore.(*ydb.Store)
		if !ok {
			return nil, fmt.Errorf("YDB is configured but OrgUnit store is not YDB")
		}
		catalog, err := ydb.NewCatalogFromStore(ydbStore)
		if err != nil {
			return nil, err
		}
		return NewDurableResourceServer(catalog, cfg), nil
	}
	bootstrap, ok := orgStore.(orgstructure.BootstrapRepository)
	if !ok {
		return NewResourceServer(store, cfg), nil
	}
	return NewResourceServer(store, cfg, bootstrap), nil
}
