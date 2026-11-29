package ydb

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/platform/event"
	eventpb "github.com/m8-team/platform/internal/proto/m8/platform/event/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/ydb-platform/ydb-go-genproto/Ydb_Query_V1"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Query"
	"github.com/ydb-platform/ydb-go-genproto/protos/Ydb_Topic"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/config"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topicoptions"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type organizationFaultStream struct {
	grpc.ClientStream
	capture func(any) error
}

func (p organizationFaultStream) SendMsg(m any) error {
	if err := p.capture(m); err != nil {
		return err
	}
	return p.ClientStream.SendMsg(m)
}

type expiringPilotAuthorizer struct{ pilotAuthorizer }

func (a expiringPilotAuthorizer) AuthorizeOrganizationCreation(ctx context.Context, principal ports.OrganizationPrincipal, tenant string, revision int64) (ports.OrganizationCreationDecision, error) {
	permit, err := a.pilotAuthorizer.AuthorizeOrganizationCreation(ctx, principal, tenant, revision)
	permit.ExpiresAt = time.Now().Add(1500 * time.Millisecond)
	return permit, err
}

func TestIntegrationOrganizationNativeFaults(t *testing.T) {
	for _, mode := range []string{"retry", "writer-init", "writer-send", "resource-insert", "ownership-retire", "expire-before-commit", "lost-commit-after-expiry", "expire-on-retry"} {
		t.Run(mode, func(t *testing.T) {
			var active, injected, retired, committed, retryReached atomic.Bool
			var mu sync.Mutex
			var eventBytes [][]byte
			var snapshots, ids []string
			var retire func() error
			unary := func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, options ...grpc.CallOption) error {
				if active.Load() && method == Ydb_Query_V1.QueryService_CommitTransaction_FullMethodName {
					if (mode == "retry" || mode == "expire-on-retry") && injected.CompareAndSwap(false, true) {
						reply.(*Ydb_Query.CommitTransactionResponse).Status = Ydb.StatusIds_ABORTED
						return nil
					}
					if (mode == "expire-before-commit" || mode == "lost-commit-after-expiry") && injected.CompareAndSwap(false, true) {
						if mode == "lost-commit-after-expiry" {
							if err := invoke(ctx, method, req, reply, conn, options...); err != nil {
								return err
							}
							committed.Store(reply.(*Ydb_Query.CommitTransactionResponse).GetStatus() == Ydb.StatusIds_SUCCESS)
						}
						<-ctx.Done()
						return ctx.Err()
					}
					if mode == "ownership-retire" && injected.CompareAndSwap(false, true) {
						if err := retire(); err != nil {
							return err
						}
					}
				}
				return invoke(ctx, method, req, reply, conn, options...)
			}
			stream := func(ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn, method string, call grpc.Streamer, options ...grpc.CallOption) (grpc.ClientStream, error) {
				if active.Load() && mode == "writer-init" && strings.Contains(method, "StreamWrite") {
					injected.Store(true)
					return nil, status.Error(codes.PermissionDenied, "fixture writer initialization failure")
				}
				raw, err := call(ctx, desc, conn, method, options...)
				if err != nil {
					return nil, err
				}
				return organizationFaultStream{raw, func(message any) error {
					if !active.Load() {
						return nil
					}
					switch m := message.(type) {
					case *Ydb_Query.ExecuteQueryRequest:
						yql := m.GetQueryContent().GetText()
						if mode == "expire-on-retry" && injected.Load() && strings.Contains(yql, "INSERT INTO") && strings.Contains(yql, "resource_records") {
							retryReached.Store(true)
							<-ctx.Done()
							return ctx.Err()
						}
						if strings.Contains(yql, "INSERT INTO") && strings.Contains(yql, "resource_records") {
							if mode == "resource-insert" {
								injected.Store(true)
								return status.Error(codes.PermissionDenied, "fixture resource write error")
							}
							if mode == "retry" {
								mu.Lock()
								ids = append(ids, m.GetParameters()["$id"].GetValue().GetTextValue())
								mu.Unlock()
							}
						}
						if mode == "retry" && strings.Contains(yql, "INSERT INTO") && strings.Contains(yql, "org_structure_heads") {
							mu.Lock()
							snapshots = append(snapshots, m.GetParameters()["$snap"].GetValue().GetTextValue())
							mu.Unlock()
						}
					case *Ydb_Topic.StreamWriteMessage_FromClient:
						write := m.GetWriteRequest()
						if write == nil {
							break
						}
						if mode == "writer-send" {
							injected.Store(true)
							return status.Error(codes.PermissionDenied, "fixture topic send error")
						}
						if mode == "retry" {
							for _, msg := range write.GetMessages() {
								data := bytes.Clone(msg.GetData())
								if write.GetCodec() == int32(Ydb_Topic.Codec_CODEC_GZIP) {
									reader, err := gzip.NewReader(bytes.NewReader(data))
									if err != nil {
										return err
									}
									data, err = io.ReadAll(reader)
									reader.Close()
									if err != nil {
										return err
									}
								}
								mu.Lock()
								eventBytes = append(eventBytes, data)
								mu.Unlock()
							}
						}
					}
					return nil
				}}, nil
			}
			f := setupPilot(t, sdk.With(config.WithGrpcOptions(grpc.WithChainUnaryInterceptor(unary), grpc.WithChainStreamInterceptor(stream))))
			retire = func() error {
				err := f.slot.Reconcile(f.ctx, f.transactor, func(context.Context) (string, bool, error) { return "", true, nil })
				retired.Store(err == nil)
				return err
			}
			expiryCase := mode == "expire-before-commit" || mode == "lost-commit-after-expiry" || mode == "expire-on-retry"
			if expiryCase {
				f.native.organizationPilot.authorize = expiringPilotAuthorizer{}
			}
			active.Store(true)
			started := time.Now()
			record, err := f.native.Create(f.ctx, f.input, "fault")
			active.Store(false)
			if time.Since(started) > 15*time.Second {
				t.Fatal("command did not respect the transaction deadline")
			}
			if mode == "ownership-retire" && (!retired.Load() || !errors.Is(err, event.ErrReplicaOwnership)) {
				t.Fatalf("commit did not observe completed ownership retirement: %v", err)
			}
			if !injected.Load() {
				t.Fatalf("fault not injected: %v", err)
			}
			if mode == "retry" {
				if err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(ids) != 2 || ids[0] != ids[1] || ids[0] != record.ID || len(snapshots) != 2 || snapshots[0] == "" || snapshots[0] != snapshots[1] || len(eventBytes) != 2 {
					t.Fatalf("expected two equivalent attempts: ids=%v snapshots=%v messages=%d", ids, snapshots, len(eventBytes))
				}
				first, second := new(eventpb.Event), new(eventpb.Event)
				if err := proto.Unmarshal(eventBytes[0], first); err != nil {
					t.Fatal(err)
				}
				if err := proto.Unmarshal(eventBytes[1], second); err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(first, second) || first.GetAggregateId() != record.ID {
					t.Fatal("event fields changed across SDK attempts")
				}
				t.Log("forced SDK retry kept organization ID, snapshot ID, event ID and timestamp")
			} else if err == nil {
				t.Fatal("fault allowed creation")
			}
			if mode == "expire-on-retry" && !retryReached.Load() {
				t.Fatal("command did not enter the retry attempt")
			}
			if expiryCase && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("commit deadline did not surface: %v", err)
			}
			if mode == "lost-commit-after-expiry" {
				if !committed.Load() {
					t.Fatal("fault did not observe a successful server commit")
				}
				f.native.organizationPilot.authorize = pilotAuthorizer{}
				replayed, err := f.native.Create(f.ctx, f.input, "fault")
				if err != nil || replayed.ID == "" {
					t.Fatalf("freshly authorized replay did not recover the server's commit: %v", err)
				}
			}
			want := 0
			if mode == "retry" || mode == "lost-commit-after-expiry" {
				want = 1
			}
			for _, c := range []struct {
				table string
				n     int
			}{{resourceTable(), want + 1}, {createTable(), want + 1}, {orgHeadsTable(), want}} {
				var n int
				err := f.legacy.store.db.QueryRowContext(f.ctx, f.legacy.stmt("SELECT COUNT(*) FROM "+c.table+";")).Scan(&n)
				if err != nil || n != c.n {
					t.Fatalf("%s: got %d want %d, %v", c.table, n, c.n, err)
				}
			}
			topic, err := f.db.Topic().Describe(f.ctx, f.path, topicoptions.IncludePartitionStats())
			if err != nil || topic.Partitions[0].PartitionStats.PartitionsOffset.End != int64(want) {
				t.Fatalf("unexpected topic state: %v", err)
			}
		})
	}
}

func TestIntegrationOrganizationNativeDeniedTopicWrite(t *testing.T) {
	f := setupPilot(t)
	ctx := f.ctx
	user := "rm" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	password := "FixtureAa1" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := f.db.Query().Exec(ctx, "CREATE USER "+user+" PASSWORD '"+password+"';"); err != nil {
		t.Fatal("create disposable ACL principal failed")
	}
	defer f.db.Query().Exec(ctx, "DROP USER "+user+";")
	tables := f.native.store.prefix + "/m8-resource-manager/"
	grant := func(perms string) {
		t.Helper()
		if err := f.db.Query().Exec(ctx, "GRANT "+perms+" TO "+user+";"); err != nil {
			t.Fatal(err)
		}
	}
	grant("CONNECT ON `/local`")
	grant("SELECT ON `/local/replica_owners`, `" + f.path + "`")
	grant("SELECT, UPDATE ROW ON `/local/replica_publication_guards`, `" + tables + "resource_records`, `" + tables + "resource_create_requests`, `" + tables + "org_structure_heads`")
	driver, err := sdk.Open(ctx, os.Getenv("M8_RM_TEST_YDB_DSN"), sdk.WithStaticCredentials(user, password))
	if err != nil {
		t.Fatal("scoped login failed")
	}
	defer driver.Close(ctx)
	connector, err := sdk.Connector(driver)
	if err != nil {
		t.Fatal(err)
	}
	defer connector.Close()
	db := sql.OpenDB(connector)
	defer db.Close()
	store, err := NewStore(db, f.native.store.prefix)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := event.NewTransactor(driver, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	own, err := f.slot.Bind(ctx, tx, f.podUID)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := event.NewPublisher(tx, event.DefaultConfig(map[string]string{OrganizationPilotTopic: f.path}), own)
	if err != nil {
		t.Fatal(err)
	}
	if err := publisher.CheckReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	native, err := NewOrganizationPilotCatalog(store, publisher, pilotAuthorizer{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = native.Create(ctx, f.input, "acl")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "access") {
		t.Fatalf("expected topic ACL denial: %v", err)
	}
	for _, c := range []struct {
		table string
		n     int
	}{{resourceTable(), 1}, {createTable(), 1}, {orgHeadsTable(), 0}} {
		var n int
		err := f.legacy.store.db.QueryRowContext(ctx, f.legacy.stmt("SELECT COUNT(*) FROM "+c.table+";")).Scan(&n)
		if err != nil || n != c.n {
			t.Fatalf("%s: got %d want %d, %v", c.table, n, c.n, err)
		}
	}
	info, err := f.db.Topic().Describe(ctx, f.path, topicoptions.IncludePartitionStats())
	if err != nil || info.Partitions[0].PartitionStats.PartitionsOffset.End != 0 {
		t.Fatalf("unexpected topic event: %v", err)
	}
	t.Log("readiness succeeded and transactional topic ACL rejected the write; resource, head, receipt and topic unchanged")
}

func TestIntegrationOrganizationNativePermitExpiresWaitingForLane(t *testing.T) {
	f := setupPilot(t)
	f.native.organizationPilot.authorize = expiringPilotAuthorizer{}
	holder, cancel := context.WithCancel(f.ctx)
	defer cancel()
	entered, released := make(chan struct{}), make(chan error, 1)
	go func() {
		released <- f.publisher.WithinTransaction(holder, func(ctx context.Context, _ *event.Transaction) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-entered:
	case err := <-released:
		t.Fatalf("lane holder stopped before command: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	if _, err := f.native.Create(f.ctx, f.input, "expired-waiting"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command did not expire while the lane was occupied: %v", err)
	}
	cancel()
	if err := <-released; !errors.Is(err, context.Canceled) {
		t.Fatalf("lane holder did not cancel: %v", err)
	}
	for _, query := range []string{
		"SELECT COUNT(*) FROM " + resourceTable() + " WHERE kind='organization';",
		"SELECT COUNT(*) FROM " + createTable() + " WHERE resource_kind='organization';",
		"SELECT COUNT(*) FROM " + orgHeadsTable() + ";",
	} {
		var rows int
		if err := f.legacy.store.db.QueryRowContext(f.ctx, f.legacy.stmt(query)).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("expired command left %d rows: %v", rows, err)
		}
	}
	topic, err := f.db.Topic().Describe(f.ctx, f.path, topicoptions.IncludePartitionStats())
	if err != nil || topic.Partitions[0].PartitionStats.PartitionsOffset.End != 0 {
		t.Fatalf("expired command left a Topic message: %v", err)
	}
}
