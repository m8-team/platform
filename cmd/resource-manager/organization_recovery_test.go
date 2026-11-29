package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/access/domain"
	"github.com/m8-team/platform/internal/integration/accessrm"
	"github.com/m8-team/platform/internal/platform/event"
	rmydb "github.com/m8-team/platform/internal/resourcemanager/adapter/ydb"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topicoptions"
)

func verifyStagingRecovery(t *testing.T, ctx context.Context, cfg Config, slot event.ReplicaSlot, owner *event.Transactor, driver *sdk.Driver, db *sql.DB, tenant, id string) {
	t.Helper()
	if os.Getenv("M8_RM_STAGING_RECOVERY") != "1" {
		return
	}
	container := os.Getenv("M8_RM_STAGING_YDB_CONTAINER")
	if container != "m8-rm-auth-stage-ydb" || !strings.HasPrefix(cfg.YDBTablePrefix, "/local/rm_auth_stage_") {
		t.Fatal("recovery drill requires the disposable staging script's database")
	}

	checkOffsets := func(topic string, end, committed int64) {
		t.Helper()
		contents, err := driver.Topic().Describe(ctx, topic, topicoptions.IncludePartitionStats())
		if err != nil || len(contents.Partitions) != 1 || contents.Partitions[0].PartitionStats.PartitionsOffset.End != end {
			t.Fatalf("unexpected Topic end, want %d: %v", end, err)
		}
		consumer, err := driver.Topic().DescribeTopicConsumer(ctx, topic, "staging", topicoptions.IncludeConsumerStats())
		if err != nil || len(consumer.Partitions) != 1 || consumer.Partitions[0].PartitionConsumerStats.CommittedOffset != committed {
			t.Fatalf("unexpected Topic committed offset, want %d: %v", committed, err)
		}
	}
	reader, err := driver.Topic().StartReader("staging", topicoptions.ReadTopic(cfg.OrganizationEvents.Topic),
		topicoptions.WithReaderCommitMode(topicoptions.CommitModeSync))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(ctx)
	message, err := reader.ReadMessage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Commit(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(ctx); err != nil {
		t.Fatal(err)
	}
	checkOffsets(cfg.OrganizationEvents.Topic, 1, 1)

	if err := slot.Reconcile(ctx, owner, func(context.Context) (string, bool, error) { return "", true, nil }); err != nil {
		t.Fatal(err)
	}
	oldUID := cfg.OrganizationEvents.PodUID
	if _, err := slot.Bind(ctx, owner, oldUID); !errors.Is(err, event.ErrReplicaOwnership) {
		t.Fatalf("old writer remained authorized after retirement: %v", err)
	}
	destination := "/local/rm_recovered_" + uuid.NewString()
	backup := "/tmp/rm-recovery-" + uuid.NewString()
	ydb := func(args ...string) {
		t.Helper()
		cli := append([]string{"exec", container, "/ydb", "-e", "grpc://localhost:2136", "-d", "/local"}, args...)
		if output, err := exec.CommandContext(ctx, "docker", cli...).CombinedOutput(); err != nil {
			t.Fatalf("YDB recovery CLI failed: %v: %s", err, output)
		}
	}
	query, err := os.ReadFile("../../deploy/event/resource-manager-outbox-inventory.yql")
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := db.QueryContext(ctx, "PRAGMA TablePathPrefix(\""+cfg.YDBTablePrefix+"\");\n"+string(query))
	if err != nil {
		t.Fatal(err)
	}
	var groups int
	for inventory.Next() {
		groups++
	}
	if err := inventory.Err(); err != nil || groups != 2 {
		inventory.Close()
		t.Fatalf("legacy outbox inventory returned %d groups, want Tenant create and update: %v", groups, err)
	}
	inventory.Close()

	ydb("tools", "dump", "--path", cfg.YDBTablePrefix, "--output", backup, "--consistency-level", "database")
	ydb("tools", "restore", "--path", destination, "--input", backup, "--restore-acl", "false")
	checkOffsets(destination+"/organization_events_pilot", 0, 0)

	restored, err := rmydb.NewCatalog(db, destination)
	if err != nil {
		t.Fatal(err)
	}
	source, err := accessrm.NewSource(restored)
	if err != nil {
		t.Fatal(err)
	}
	subjectTenant, err := domain.NewTenantID(tenant)
	if err != nil {
		t.Fatal(err)
	}
	organization, err := domain.NewResource("organization", id)
	if err != nil {
		t.Fatal(err)
	}
	if revision, err := source.AuthoritativeRevision(ctx, subjectTenant, organization); err != nil || revision != 1 {
		t.Fatalf("restored authoritative Organization missing or stale: %d, %v", revision, err)
	}
	readState := func(prefix string) (string, string) {
		t.Helper()
		var receiptID, fingerprint, snapshotID string
		receipt := "DECLARE $scope AS Utf8; SELECT resource_id, request_hash FROM `" + prefix +
			"/m8-resource-manager/resource_create_requests` WHERE scope=$scope AND idempotency_key='staging';"
		if err := db.QueryRowContext(ctx, receipt, sql.Named("scope", tenant)).Scan(&receiptID, &fingerprint); err != nil || receiptID != id || fingerprint == "" {
			t.Fatalf("receipt does not match the Organization: %v", err)
		}
		head := "DECLARE $tenant AS Utf8; DECLARE $id AS Utf8; SELECT active_snapshot_id FROM `" + prefix +
			"/m8-resource-manager/org_structure_heads` WHERE tenant_id=$tenant AND organization_id=$id AND active_revision=1;"
		if err := db.QueryRowContext(ctx, head, sql.Named("tenant", tenant), sql.Named("id", id)).Scan(&snapshotID); err != nil || snapshotID == "" {
			t.Fatalf("OrgUnit head missing: %v", err)
		}
		return fingerprint, snapshotID
	}
	fingerprint, snapshotID := readState(cfg.YDBTablePrefix)
	restoredFingerprint, restoredSnapshot := readState(destination)
	if restoredFingerprint != fingerprint || restoredSnapshot != snapshotID {
		t.Fatal("restored receipt or OrgUnit head differs from the fenced source")
	}

	replacement := slot
	replacement.StatefulSetUID = uuid.NewString()
	if err := owner.ActivateReplicaSet(ctx, slot.Namespace, "rm-staging", replacement.StatefulSetUID, false,
		map[string]int{slot.StatefulSetUID: 1}, func(context.Context) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	newUID := uuid.NewString()
	if err := replacement.Reconcile(ctx, owner, func(context.Context) (string, bool, error) { return newUID, false, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := replacement.Bind(ctx, owner, newUID); err != nil {
		t.Fatal(err)
	}
	if _, err := slot.Bind(ctx, owner, oldUID); !errors.Is(err, event.ErrReplicaOwnership) {
		t.Fatalf("replacement activation re-authorized the retired writer: %v", err)
	}
	t.Log("disposable restore preserved resource, head and receipt; offsets changed from 1/1 to 0/0; old slot remained fenced across replacement activation")
}
