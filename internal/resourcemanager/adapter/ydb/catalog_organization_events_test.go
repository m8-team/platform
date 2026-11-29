package ydb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/platform/event"
	eventpb "github.com/m8-team/platform/internal/proto/m8/platform/event/v1"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	"github.com/ydb-platform/ydb-go-genproto/Ydb_Query_V1"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Query"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/config"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topicoptions"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topictypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type pilotPrincipal struct{}

type pilotAuthorizer struct{}

func (pilotAuthorizer) AuthenticateOrganizationCaller(ctx context.Context) (ports.OrganizationPrincipal, error) {
	tenant, ok := ctx.Value(pilotPrincipal{}).(string)
	if !ok {
		return ports.OrganizationPrincipal{}, ports.ErrOrganizationCreateDenied
	}
	return ports.OrganizationPrincipal{TenantID: tenant, PrincipalID: "test-principal", ExpiresAt: time.Now().Add(15 * time.Second)}, nil
}

func (pilotAuthorizer) AuthorizeOrganizationCreation(ctx context.Context, _ ports.OrganizationPrincipal, tenant string, _ int64) (ports.OrganizationCreationDecision, error) {
	if ctx.Value(pilotPrincipal{}) != tenant {
		return ports.OrganizationCreationDecision{}, ports.ErrOrganizationCreateDenied
	}
	return ports.OrganizationCreationDecision{TenantID: tenant, PrincipalID: "test-principal", ExpiresAt: time.Now().Add(15 * time.Second)}, nil
}

func (pilotAuthorizer) AuthorizeOrganizationReplay(context.Context, ports.OrganizationCreationDecision, string) error {
	return nil
}

type pilotFixture struct {
	podUID         string
	ctx            context.Context
	db             *sdk.Driver
	legacy, native *Catalog
	transactor     *event.Transactor
	publisher      *event.Publisher
	slot           event.ReplicaSlot
	path           string
	input          v1engine.Record
}

func setupPilot(t testing.TB, options ...sdk.Option) pilotFixture {
	t.Helper()
	dsn := os.Getenv("M8_RM_TEST_YDB_DSN")
	if dsn == "" && os.Getenv("M8_RM_PILOT_YDB_REQUIRED") != "1" {
		t.Skip("requires disposable local YDB")
	}
	endpoint, err := url.Parse(dsn)
	if err != nil || (endpoint.Hostname() != "127.0.0.1" && endpoint.Hostname() != "localhost") ||
		endpoint.Path != "/local" || os.Getenv("M8_RM_TEST_YDB_BOOTSTRAP") != "1" {
		t.Fatal("requires explicit disposable loopback YDB schema")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	t.Cleanup(cancel)
	openCtx, stop := context.WithTimeout(ctx, 50*time.Second)
	defer stop()
	db, err := sdk.Open(openCtx, dsn, options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	connector, err := sdk.Connector(db)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := sql.OpenDB(connector)
	t.Cleanup(func() { _ = sqlDB.Close() })
	prefix := "/local/rm_pilot_" + uuid.NewString()
	if err := prepareIntegrationSchema(ctx, sqlDB, dsn, prefix); err != nil {
		t.Fatal(err)
	}
	if err := prepareResourceCatalogSchema(ctx, sqlDB, prefix); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("../../../../deploy/event/schema.yql")
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range strings.Split(string(ddl), ";") {
		if strings.TrimSpace(statement) != "" {
			if err := db.Query().Exec(ctx, statement+";"); err != nil {
				t.Fatal(err)
			}
		}
	}
	legacy, err := NewCatalog(sqlDB, prefix)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := event.NewTransactor(db, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	slot := event.ReplicaSlot{Namespace: "rm-" + uuid.NewString(), StatefulSetUID: uuid.NewString(), PodName: "rm-pilot-0"}
	if err := tx.ActivateReplicaSet(ctx, slot.Namespace, "rm-pilot", slot.StatefulSetUID, true, nil,
		func(context.Context) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	uid := uuid.NewString()
	if err := slot.Reconcile(ctx, tx, func(context.Context) (string, bool, error) { return uid, false, nil }); err != nil {
		t.Fatal(err)
	}
	ownership, err := slot.Bind(ctx, tx, uid)
	if err != nil {
		t.Fatal(err)
	}
	path := prefix + "/organization_events"
	if err := db.Topic().Create(ctx, path, topicoptions.CreateWithConsumer(topictypes.Consumer{Name: "pilot"})); err != nil {
		t.Fatal(err)
	}
	cfg := event.DefaultConfig(map[string]string{OrganizationPilotTopic: path})
	pub, err := event.NewPublisher(tx, cfg, ownership)
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.CheckReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	native, err := NewOrganizationPilotCatalog(legacy.store, pub, pilotAuthorizer{})
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := legacy.Create(ctx, v1engine.Record{Kind: v1engine.Tenant, Name: "Pilot tenant"}, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	input := v1engine.Record{Kind: v1engine.Organization, Owner: v1engine.Owner{Kind: v1engine.Tenant, ID: tenant.ID}, Name: "Pilot organization"}
	return pilotFixture{
		podUID: uid,
		ctx:    context.WithValue(ctx, pilotPrincipal{}, tenant.ID),
		db:     db, legacy: legacy, native: native, transactor: tx, publisher: pub, slot: slot, path: path, input: input,
	}
}

func TestIntegrationOrganizationNativeEvent(t *testing.T) {
	var discard, discarded atomic.Bool
	intercept := func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn,
		invoke grpc.UnaryInvoker, options ...grpc.CallOption) error {
		err := invoke(ctx, method, req, reply, conn, options...)
		if method == Ydb_Query_V1.QueryService_CommitTransaction_FullMethodName && err == nil && discard.Load() {
			if response, ok := reply.(*Ydb_Query.CommitTransactionResponse); ok &&
				response.GetStatus() == Ydb.StatusIds_SUCCESS && discard.CompareAndSwap(true, false) {
				discarded.Store(true)
				return status.Error(codes.DeadlineExceeded, "injected loss of successful commit response")
			}
		}
		return err
	}
	f := setupPilot(t, sdk.With(config.WithGrpcOptions(grpc.WithChainUnaryInterceptor(intercept))))
	ctx := f.ctx
	input := f.input
	input.ID, input.TenantID, input.Revision = uuid.NewString(), uuid.NewString(), 99
	legacy, err := f.legacy.Create(ctx, input, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := f.native.Create(ctx, input, "legacy"); err != nil || replay.ID != legacy.ID {
		t.Fatalf("legacy receipt replay: %+v %v", replay, err)
	}
	results := make(chan v1engine.Record, 2)
	failures := make(chan error, 2)
	otherSlot := f.slot
	otherSlot.PodName = "rm-pilot-1"
	otherUID := uuid.NewString()
	if err := otherSlot.Reconcile(ctx, f.transactor, func(context.Context) (string, bool, error) { return otherUID, false, nil }); err != nil {
		t.Fatal(err)
	}
	otherOwnership, err := otherSlot.Bind(ctx, f.transactor, otherUID)
	if err != nil {
		t.Fatal(err)
	}
	otherPublisher, err := event.NewPublisher(f.transactor, event.DefaultConfig(map[string]string{OrganizationPilotTopic: f.path}), otherOwnership)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewOrganizationPilotCatalog(f.legacy.store, otherPublisher, pilotAuthorizer{})
	if err != nil {
		t.Fatal(err)
	}
	for _, catalog := range []*Catalog{f.native, other} {
		go func() {
			record, err := catalog.Create(ctx, input, "native")
			results <- record
			failures <- err
		}()
	}
	first, second := <-results, <-results
	if err1, err2 := <-failures, <-failures; err1 != nil || err2 != nil || first.ID != second.ID ||
		first.ID == input.ID || first.Revision != 1 || first.TenantID != input.Owner.ID {
		t.Fatalf("concurrent create: %+v %+v %v %v", first, second, err1, err2)
	}
	if _, err := f.native.Create(context.WithValue(ctx, pilotPrincipal{}, input.TenantID), input, "native"); !errors.Is(err, ports.ErrOrganizationCreateDenied) {
		t.Fatalf("cross-tenant receipt access: %v", err)
	}
	changed := input
	changed.Name = "Changed"
	if _, err := f.native.Create(ctx, changed, "native"); !errors.Is(err, v1engine.ErrConflict) {
		t.Fatalf("receipt conflict: %v", err)
	}
	discard.Store(true)
	recovered, err := f.native.Create(ctx, changed, "lost-response")
	if err != nil || !discarded.Load() || recovered.ID == "" {
		t.Fatalf("lost commit response was not reconciled: %+v %v, intercepted=%v", recovered, err, discarded.Load())
	}
	if replay, err := f.native.Create(ctx, changed, "lost-response"); err != nil || replay.ID != recovered.ID {
		t.Fatalf("reconciliation replay: %+v %v", replay, err)
	}
	changed.Name = strings.Repeat("x", 257)
	if _, err := f.native.Create(ctx, changed, "too-long"); !errors.Is(err, event.ErrInvalidEvent) {
		t.Fatalf("invalid event: %v", err)
	}
	if head, err := f.native.store.readHead(ctx, f.native.store.db, first.TenantID, first.ID); err != nil || head.revision != 1 || head.snapshot == "" {
		t.Fatalf("structure head: %+v %v", head, err)
	}
	reader, err := f.db.Topic().StartReader("pilot", topicoptions.ReadTopic(f.path))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(ctx)
	var matching int
	readCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	for range 2 {
		message, err := reader.ReadMessage(readCtx)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(message)
		if err != nil {
			t.Fatal(err)
		}
		envelope := new(eventpb.Event)
		payload := new(pb.ResourceChangedEvent)
		if err := proto.Unmarshal(data, envelope); err != nil {
			t.Fatal(err)
		}
		if err := envelope.GetPayload().UnmarshalTo(payload); err != nil {
			t.Fatal(err)
		}
		if envelope.GetAggregateId() == first.ID {
			matching++
			meta := payload.GetMetadata()
			org := payload.GetResourceAfter().GetOrganization()
			if meta.GetEventId() != envelope.GetId() || meta.GetEventType() != envelope.GetType() ||
				meta.GetResource().GetId() != first.ID || meta.GetOrganizationId() != first.ID ||
				meta.GetTenantId() != first.TenantID || envelope.GetTenantId() != first.TenantID ||
				org.GetTenantId() != first.TenantID || org.GetMetadata().GetId() != first.ID ||
				payload.GetChange() != pb.ResourceChangeKind_RESOURCE_CHANGE_KIND_CREATED ||
				!proto.Equal(meta.GetOccurredAt(), envelope.GetOccurredAt()) || envelope.GetAggregateRevision() != 1 {
				t.Fatalf("inconsistent event: %v", envelope)
			}
			t.Logf("decoded event: %s", protojson.Format(envelope))
		}
	}
	if matching != 1 {
		t.Fatalf("expected exactly one event for duplicate command, got %d", matching)
	}
	description, err := f.db.Topic().Describe(ctx, f.path, topicoptions.IncludePartitionStats())
	if err != nil {
		t.Fatal(err)
	}
	var end int64
	for _, partition := range description.Partitions {
		end += partition.PartitionStats.PartitionsOffset.End
	}
	if end != 2 {
		t.Fatalf("topic contains %d events, want 2", end)
	}
	if replay, err := f.legacy.Create(ctx, input, "native"); err != nil || replay.ID != first.ID {
		t.Fatalf("legacy rollback replay of a native receipt: %+v %v", replay, err)
	}
	if err := f.db.Topic().Drop(ctx, f.path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.native.Create(ctx, input, "missing-topic"); err == nil {
		t.Fatal("creation succeeded without topic")
	}
	if err := f.slot.Reconcile(ctx, f.transactor, func(context.Context) (string, bool, error) { return "", true, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.native.Create(ctx, input, "stale"); !errors.Is(err, event.ErrReplicaOwnership) {
		t.Fatalf("stale owner: %v", err)
	}
	for _, check := range []struct {
		table, where string
		want         uint64
	}{
		{resourceTable(), " WHERE kind='organization'", 3},
		{orgHeadsTable(), "", 3},
		{createTable(), "", 4},
		{outboxTable(), " WHERE aggregate_type='organization'", 1},
	} {
		var count uint64
		err := f.legacy.store.db.QueryRowContext(ctx, f.legacy.stmt("SELECT COUNT(*) FROM "+check.table+check.where+";")).Scan(&count)
		if err != nil || count != check.want {
			t.Fatalf("%s count %d, want %d: %v", check.table, count, check.want, err)
		}
	}
}

func BenchmarkOrganizationCreation(b *testing.B) {
	for _, name := range []string{"legacy", "native"} {
		b.Run(name, func(b *testing.B) {
			f := setupPilot(b)
			catalog := f.legacy
			if name == "native" {
				catalog = f.native
			}
			b.ReportAllocs()
			latencies := make([]time.Duration, b.N)
			want := make(map[string]struct{}, b.N)
			initial := f.transactor.Stats()
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				if name == "legacy" {
					parent, err := catalog.Get(f.ctx, v1engine.Tenant, f.input.Owner.ID)
					if err != nil {
						b.Fatal(err)
					}
					authorizer := pilotAuthorizer{}
					principal, err := authorizer.AuthenticateOrganizationCaller(f.ctx)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := authorizer.AuthorizeOrganizationCreation(f.ctx, principal, parent.ID, parent.Revision); err != nil {
						b.Fatal(err)
					}
				}
				record, err := catalog.Create(f.ctx, f.input, fmt.Sprintf("command-%d", i))
				if err != nil {
					b.Fatal(err)
				}
				latencies[i] = time.Since(start)
				want[record.ID] = struct{}{}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "commands/s")
			slices.Sort(latencies)
			for _, q := range []int{50, 95, 99} {
				b.ReportMetric(float64(latencies[(len(latencies)-1)*q/100].Microseconds()), fmt.Sprintf("us/p%d", q))
			}
			if len(want) != b.N {
				b.Fatal("duplicate resource ID")
			}
			for _, table := range []string{orgHeadsTable(), createTable(), resourceTable(), outboxTable()} {
				expected := b.N
				if table == createTable() || table == resourceTable() || table == outboxTable() {
					expected++
				}
				if table == outboxTable() && name == "native" {
					expected = 1
				}
				var count int
				err := catalog.store.db.QueryRowContext(f.ctx, catalog.stmt("SELECT COUNT(*) FROM "+table+";")).Scan(&count)
				if err != nil || count != expected {
					b.Fatalf("%s count=%d want=%d: %v", table, count, expected, err)
				}
			}
			if name == "native" {
				pub, tx := f.publisher.Stats(), f.transactor.Stats()
				b.ReportMetric(float64(pub.LaneWait.Microseconds())/float64(b.N), "lane-us/op")
				b.ReportMetric(float64(tx.Retries-initial.Retries)/float64(b.N), "retries/op")
				b.ReportMetric(float64(tx.CommitConflicts-initial.CommitConflicts)/float64(b.N), "conflicts/op")
				b.ReportMetric(float64((tx.Duration-initial.Duration).Microseconds())/float64(b.N), "tx-us/op")
				reader, err := f.db.Topic().StartReader("pilot", topicoptions.ReadTopic(f.path))
				if err != nil {
					b.Fatal(err)
				}
				defer reader.Close(f.ctx)
				seen := make(map[string]struct{}, b.N)
				producers := make(map[string]struct{})
				for range b.N {
					message, err := reader.ReadMessage(f.ctx)
					if err != nil {
						b.Fatal(err)
					}
					data, err := io.ReadAll(message)
					if err != nil {
						b.Fatal(err)
					}
					envelope := new(eventpb.Event)
					if err := proto.Unmarshal(data, envelope); err != nil {
						b.Fatal(err)
					}
					if _, ok := want[envelope.GetAggregateId()]; !ok || envelope.GetTenantId() != f.input.Owner.ID {
						b.Fatalf("unexpected or duplicate event: %v", envelope)
					}
					if _, duplicate := seen[envelope.GetId()]; duplicate {
						b.Fatalf("duplicate event ID %s", envelope.GetId())
					}
					delete(want, envelope.GetAggregateId())
					seen[envelope.GetId()] = struct{}{}
					producers[message.ProducerID] = struct{}{}
				}
				if _, empty := producers[""]; empty || len(producers) != 1 {
					b.Fatalf("unexpected producer cardinality: %d", len(producers))
				}
				b.ReportMetric(float64(len(producers)), "producers")
				topic, err := f.db.Topic().Describe(f.ctx, f.path, topicoptions.IncludePartitionStats())
				if err != nil {
					b.Fatal(err)
				}
				var events int64
				for _, part := range topic.Partitions {
					events += part.PartitionStats.PartitionsOffset.End
				}
				if events != int64(b.N) {
					b.Fatalf("topic events=%d want=%d", events, b.N)
				}
				b.ReportMetric(float64(events)/b.Elapsed().Seconds(), "events/s")
			}
		})
	}
}

func TestIntegrationOrganizationNativeWriteFailures(t *testing.T) {
	for _, table := range []string{resourceTable(), orgHeadsTable(), createTable()} {
		t.Run(strings.Trim(table, "`"), func(t *testing.T) {
			f := setupPilot(t)
			if _, err := f.legacy.store.db.ExecContext(f.ctx, f.legacy.stmt("DROP TABLE "+table+";")); err != nil {
				t.Fatal(err)
			}
			if _, err := f.native.Create(f.ctx, f.input, "failed"); err == nil {
				t.Fatal("creation succeeded with an unavailable table")
			}
			for _, check := range []struct {
				table string
				count int
			}{
				{resourceTable(), 1}, {orgHeadsTable(), 0}, {createTable(), 1}, {outboxTable(), 1},
			} {
				if check.table == table {
					continue
				}
				var count int
				err := f.legacy.store.db.QueryRowContext(f.ctx, f.legacy.stmt("SELECT COUNT(*) FROM "+check.table+";")).Scan(&count)
				if err != nil || count != check.count {
					t.Fatalf("%s count=%d want=%d: %v", check.table, count, check.count, err)
				}
			}
			topic, err := f.db.Topic().Describe(f.ctx, f.path, topicoptions.IncludePartitionStats())
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range topic.Partitions {
				if part.PartitionStats.PartitionsOffset.End != 0 {
					t.Fatal("failed creation published a message")
				}
			}
		})
	}
}

func TestIntegrationOrganizationNativeTenantIsolation(t *testing.T) {
	f := setupPilot(t)
	first, err := f.native.Create(f.ctx, f.input, "shared-key")
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.legacy.Create(f.ctx, v1engine.Record{Kind: v1engine.Tenant, Name: "Another tenant"}, "second-tenant")
	if err != nil {
		t.Fatal(err)
	}
	otherInput := f.input
	otherInput.Owner.ID = other.ID
	if _, err := f.native.Create(f.ctx, otherInput, "shared-key"); !errors.Is(err, ports.ErrOrganizationCreateDenied) {
		t.Fatalf("principal outside the requested Tenant: %v", err)
	}
	otherActor := context.WithValue(f.ctx, pilotPrincipal{}, other.ID)
	second, err := f.native.Create(otherActor, otherInput, "shared-key")
	if err != nil || second.ID == first.ID || second.TenantID != other.ID {
		t.Fatalf("tenant-scoped key reuse: %+v %v", second, err)
	}
	if _, err := f.native.Create(otherActor, f.input, "shared-key"); !errors.Is(err, ports.ErrOrganizationCreateDenied) {
		t.Fatalf("unauthorized receipt replay: %v", err)
	}
	wrongOwner := f.input
	wrongOwner.Owner.Kind = v1engine.Workspace
	if _, err := f.native.Create(f.ctx, wrongOwner, "invalid-owner"); !errors.Is(err, v1engine.ErrInvalid) {
		t.Fatalf("organization accepted invalid owner: %v", err)
	}
	missingParent := f.input
	missingParent.Owner.ID = uuid.NewString()
	if _, err := f.native.Create(f.ctx, missingParent, "missing-parent"); !errors.Is(err, ports.ErrOrganizationCreateDenied) {
		t.Fatalf("organization accepted unknown Tenant parent: %v", err)
	}
	if _, err := f.legacy.ChangeState(f.ctx, v1engine.Tenant, other.ID, other.Revision, "SUSPENDED"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.native.Create(otherActor, otherInput, "inactive"); !errors.Is(err, v1engine.ErrInactive) {
		t.Fatalf("organization accepted inactive Tenant parent: %v", err)
	}
}

func TestOrganizationCreatedRejectsTenantMismatch(t *testing.T) {
	record := v1engine.Record{
		Kind: v1engine.Organization, ID: uuid.NewString(), TenantID: uuid.NewString(),
		Owner: v1engine.Owner{Kind: v1engine.Tenant, ID: uuid.NewString()},
		State: "ACTIVE", Revision: 1, CreatedAt: time.Now().UTC(),
	}
	if _, err := organizationCreated(record, uuid.NewString(), "test-principal"); !errors.Is(err, event.ErrInvalidEvent) {
		t.Fatalf("tenant mismatch: %v", err)
	}
}
