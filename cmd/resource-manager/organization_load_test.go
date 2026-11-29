package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/platform/event"
	eventpb "github.com/m8-team/platform/internal/proto/m8/platform/event/v1"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topicoptions"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func runOrganizationStagingLoad(t *testing.T, cfg Config, slot event.ReplicaSlot, tx *event.Transactor, driver *sdk.Driver, db *sql.DB, tenant, firstID, token string) {
	t.Helper()
	duration, err := time.ParseDuration(os.Getenv("M8_RM_STAGING_LOAD_DURATION"))
	if err != nil || duration <= 0 || duration > 30*time.Minute {
		t.Fatal("load duration must be positive and at most 30m")
	}
	replicas, err := strconv.Atoi(os.Getenv("M8_RM_STAGING_LOAD_REPLICAS"))
	if err != nil || (replicas != 1 && replicas != 2 && replicas != 4) {
		t.Fatal("load replicas must be 1, 2 or 4")
	}
	clients, err := strconv.Atoi(os.Getenv("M8_RM_STAGING_LOAD_CLIENTS"))
	if err != nil || clients < replicas || clients > 64 {
		t.Fatal("load client count must be between replicas and 64")
	}
	ctx, cancel := context.WithTimeout(t.Context(), duration+2*time.Minute)
	defer cancel()

	apis := make([]pb.ResourceManagerServiceClient, replicas)
	for i := range replicas {
		replicaCfg := cfg
		if i != 0 {
			// Reuse the fixture's ephemeral listener allocation and preserve the
			// secret already rotated by the preceding correctness checks.
			replacement := stagingResourceManagerConfig(t, os.Getenv("M8_RM_STAGING_FIXTURE_DIR"),
				cfg.YDBTablePrefix, cfg.OrganizationEvents.Topic, slot, cfg.OrganizationEvents.PodUID, "unused")
			replicaCfg.GRPC.Address, replicaCfg.HTTP.Address, replicaCfg.HealthHTTP.Address =
				replacement.GRPC.Address, replacement.HTTP.Address, replacement.HealthHTTP.Address
			other := slot
			other.PodName = fmt.Sprintf("rm-staging-%d", i)
			uid := uuid.NewString()
			if err := other.Reconcile(ctx, tx, func(context.Context) (string, bool, error) { return uid, false, nil }); err != nil {
				t.Fatal(err)
			}
			replicaCfg.OrganizationEvents.PodName, replicaCfg.OrganizationEvents.PodUID = other.PodName, uid
		}
		stop, tlsConfig := startStagingResourceManager(t, ctx, replicaCfg)
		defer stop()
		conn, err := grpc.NewClient(replicaCfg.GRPC.Address, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		apis[i] = pb.NewResourceManagerServiceClient(conn)
	}

	type result struct {
		id      string
		elapsed time.Duration
		err     error
	}
	results := make(chan result, clients)
	var workers sync.WaitGroup
	start := time.Now()
	stopAt := start.Add(duration)
	for i := range clients {
		api := apis[i%replicas]
		workers.Go(func() {
			auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			for time.Now().Before(stopAt) {
				before := time.Now()
				callCtx, cancelCall := context.WithTimeout(auth, 10*time.Second)
				item, err := api.CreateResource(callCtx, stagingCreate(tenant, uuid.NewString()))
				cancelCall()
				results <- result{item.GetOrganization().GetMetadata().GetId(), time.Since(before), err}
			}
		})
	}
	go func() {
		workers.Wait()
		close(results)
	}()
	expected := map[string]bool{firstID: true}
	var latencies []time.Duration
	var failures int
	var firstError error
	for r := range results {
		if r.err != nil || r.id == "" || expected[r.id] {
			failures++
			if firstError == nil {
				firstError = r.err
			}
			continue
		}
		expected[r.id] = true
		latencies = append(latencies, r.elapsed)
	}
	elapsed := time.Since(start)
	if failures != 0 || len(latencies) == 0 {
		t.Fatalf("load had %d failures, %d successes, first error %v", failures, len(latencies), firstError)
	}
	verifyOrganizationLoadSets(t, ctx, cfg, driver, db, expected, replicas)
	slices.Sort(latencies)
	pct := func(p int) time.Duration { return latencies[(len(latencies)*p+99)/100-1] }
	t.Logf("real network path, hot Tenant, %d processes, %d clients, %s, %d exact commits/events, %.2f commands/s and events/s, p50=%s p95=%s p99=%s, %d errors",
		replicas, clients, elapsed.Round(time.Millisecond), len(latencies), float64(len(latencies))/elapsed.Seconds(), pct(50), pct(95), pct(99), failures)
}

func verifyOrganizationLoadSets(t *testing.T, ctx context.Context, cfg Config, driver *sdk.Driver, db *sql.DB, expected map[string]bool, replicas int) {
	t.Helper()
	for _, query := range []struct{ column, table, filter string }{
		{"id", "resource_records", " WHERE kind='organization'"},
		{"organization_id", "org_structure_heads", " WHERE active_revision=1 AND active_snapshot_id != ''"},
		{"resource_id", "resource_create_requests", " WHERE resource_kind='organization'"},
	} {
		statement := "SELECT " + query.column + " FROM `" + cfg.YDBTablePrefix + "/m8-resource-manager/" + query.table + "`" + query.filter
		rows, err := db.QueryContext(ctx, statement)
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]bool, len(expected))
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil || !expected[id] || seen[id] {
				rows.Close()
				t.Fatalf("unexpected %s ID %q: %v", query.table, id, err)
			}
			seen[id] = true
		}
		if err := rows.Err(); err != nil || len(seen) != len(expected) {
			rows.Close()
			t.Fatalf("%s provided %d IDs, want %d: %v", query.table, len(seen), len(expected), err)
		}
		rows.Close()
	}
	topic, err := driver.Topic().Describe(ctx, cfg.OrganizationEvents.Topic, topicoptions.IncludePartitionStats())
	if err != nil || len(topic.Partitions) != 1 || topic.Partitions[0].PartitionStats.PartitionsOffset.End != int64(len(expected)) {
		t.Fatalf("load Topic does not have exactly %d events: %v", len(expected), err)
	}
	reader, err := driver.Topic().StartReader("staging", topicoptions.ReadTopic(cfg.OrganizationEvents.Topic))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(ctx)
	ids := make(map[string]bool, len(expected))
	producerIDs := map[string]bool{}
	for range len(expected) {
		message, err := reader.ReadMessage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(message)
		envelope := new(eventpb.Event)
		if err != nil || proto.Unmarshal(raw, envelope) != nil || !expected[envelope.GetAggregateId()] || ids[envelope.GetAggregateId()] {
			t.Fatalf("unexpected load event for %q: %v", envelope.GetAggregateId(), err)
		}
		ids[envelope.GetAggregateId()] = true
		producerIDs[message.ProducerID] = true
	}
	if len(producerIDs) != replicas {
		t.Fatalf("observed %d distinct message producer IDs for %d publisher processes", len(producerIDs), replicas)
	}
}
