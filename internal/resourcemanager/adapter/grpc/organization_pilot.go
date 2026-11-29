package grpcadapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/m8-team/platform/internal/platform/event"
	"github.com/m8-team/platform/internal/platform/health"
	"github.com/m8-team/platform/internal/resourcemanager"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/ydb"
	"github.com/m8-team/platform/internal/resourcemanager/app/orgstructure"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"go.uber.org/fx"
)

type resourceStorageParams struct {
	fx.In
	Config    resourcemanager.Config
	Lifecycle fx.Lifecycle
	Health    health.Registry                      `optional:"true"`
	Authorize ports.OrganizationCreationAuthorizer `optional:"true"`
}

type resourceStorage struct {
	fx.Out
	Store orgstructure.Store
	Pilot *organizationPilotBackend
}

type organizationPilotBackend struct {
	catalog   *ydb.Catalog
	admitting atomic.Bool
}

// RegisterOrganizationPilotAdmission is installed after both transports so
// its stop hook closes command admission before the transports begin draining.
func RegisterOrganizationPilotAdmission(lifecycle fx.Lifecycle, server *ResourceServer) {
	if server.pilot == nil {
		return
	}
	lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			server.pilot.admitting.Store(true)
			return nil
		},
		OnStop: func(context.Context) error {
			server.pilot.admitting.Store(false)
			return nil
		},
	})
}

func provideResourceStorage(p resourceStorageParams) (resourceStorage, error) {
	cfg := p.Config.OrganizationEvents
	if cfg.Topic == "" {
		store, err := provideOrgStructureStore(p.Config, p.Lifecycle)
		return resourceStorage{Store: store}, err
	}
	if p.Authorize == nil || p.Config.AllowUnauthenticated || p.Config.YDBDSN == "" || p.Health == nil {
		return resourceStorage{}, errors.New("organization event pilot requires trusted authorization, durable YDB and health registration")
	}
	if !strings.HasPrefix(p.Config.YDBDSN, "grpcs://") {
		return resourceStorage{}, errors.New("organization event pilot requires TLS for YDB credentials")
	}
	if !strings.HasSuffix(cfg.Topic, "/organization_events_pilot") || cfg.Namespace == "" ||
		cfg.StatefulSetUID == "" || cfg.PodName == "" || cfg.PodUID == "" || cfg.TokenFile == "" {
		return resourceStorage{}, errors.New("organization event pilot requires an isolated pilot topic and trusted replica configuration")
	}
	token, err := os.ReadFile(cfg.TokenFile)
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return resourceStorage{}, errors.New("organization event pilot YDB credentials unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	options := []sdk.Option{sdk.WithAccessTokenCredentials(strings.TrimSpace(string(token)))}
	if cfg.CAFile != "" {
		options = append(options, sdk.WithCertificatesFromFile(cfg.CAFile))
	}
	driver, err := sdk.Open(ctx, p.Config.YDBDSN, options...)
	if err != nil {
		return resourceStorage{}, errors.New("connect organization event pilot to YDB")
	}
	connector, err := sdk.Connector(driver)
	if err != nil {
		_ = driver.Close(ctx)
		return resourceStorage{}, err
	}
	db := sql.OpenDB(connector)
	closeStorage := func(ctx context.Context) error { return errors.Join(db.Close(), connector.Close(), driver.Close(ctx)) }
	pilot, store, err := bindOrganizationPilot(ctx, p, driver, db)
	if err != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = closeStorage(cleanup)
		return resourceStorage{}, err
	}
	p.Lifecycle.Append(fx.Hook{OnStop: closeStorage})
	return resourceStorage{Store: store, Pilot: pilot}, nil
}

func bindOrganizationPilot(ctx context.Context, p resourceStorageParams, db *sdk.Driver, sqlDB *sql.DB) (*organizationPilotBackend, *ydb.Store, error) {
	cfg := p.Config.OrganizationEvents
	store, err := ydb.NewStore(sqlDB, p.Config.YDBTablePrefix)
	if err != nil {
		return nil, nil, err
	}
	owner, err := event.NewTransactor(db, 10*time.Second)
	if err != nil {
		return nil, nil, err
	}
	slot := event.ReplicaSlot{Namespace: cfg.Namespace, StatefulSetUID: cfg.StatefulSetUID, PodName: cfg.PodName}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var ownership event.PodOwnership
	for {
		ownership, err = slot.Bind(ctx, owner, cfg.PodUID)
		if err == nil {
			break
		}
		if !errors.Is(err, event.ErrReplicaOwnership) {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("bind organization event replica: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	publisher, err := event.NewPublisher(owner, event.DefaultConfig(map[string]string{ydb.OrganizationPilotTopic: cfg.Topic}), ownership)
	if err != nil {
		return nil, nil, err
	}
	if err := publisher.CheckReadiness(ctx); err != nil {
		return nil, nil, fmt.Errorf("organization event publisher readiness: %w", err)
	}
	catalog, err := ydb.NewOrganizationPilotCatalog(store, publisher, p.Authorize)
	if err != nil {
		return nil, nil, err
	}
	pilot := &organizationPilotBackend{catalog: catalog}
	err = p.Health.Register(health.Config{
		Spec: health.Spec{Name: "organization-event-publisher", Kinds: []health.Kind{health.KindReadiness}},
		Check: func(ctx context.Context) health.Result {
			if !pilot.admitting.Load() || publisher.CheckReadiness(ctx) != nil {
				return health.Result{Status: health.StatusUnhealthy, Message: "Organization event publisher unavailable"}
			}
			return health.Result{Status: health.StatusHealthy}
		},
	})
	return pilot, store, err
}
