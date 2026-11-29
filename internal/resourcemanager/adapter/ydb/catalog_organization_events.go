package ydb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/platform/event"
	eventpb "github.com/m8-team/platform/internal/proto/m8/platform/event/v1"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/query"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const OrganizationPilotTopic = "m8.platform.resource-manager.resources.v1"

type organizationPilot struct {
	publisher *event.Publisher
	authorize ports.OrganizationCreationAuthorizer
}

// NewOrganizationPilotCatalog selects native publication for Organization
// creation for the lifetime of this Catalog.
func NewOrganizationPilotCatalog(store *Store, publisher *event.Publisher, authorize ports.OrganizationCreationAuthorizer) (*Catalog, error) {
	catalog, err := NewCatalogFromStore(store)
	if err != nil {
		return nil, err
	}
	if publisher == nil || authorize == nil {
		return nil, ErrInvalidStore
	}
	catalog.organizationPilot = &organizationPilot{publisher: publisher, authorize: authorize}
	return catalog, nil
}

func (c *Catalog) createOrganization(ctx context.Context, input v1engine.Record, key string) (v1engine.Record, error) {
	var zero v1engine.Record
	ctx, cancelCommand := context.WithTimeout(ctx, 12*time.Second)
	defer cancelCommand()
	principal, err := c.organizationPilot.authorize.AuthenticateOrganizationCaller(ctx)
	if err != nil {
		return zero, err
	}
	if principal.TenantID != input.Owner.ID {
		return zero, ports.ErrOrganizationCreateDenied
	}
	parent, err := c.Get(ctx, v1engine.Tenant, input.Owner.ID)
	if errors.Is(err, v1engine.ErrNotFound) {
		return zero, ports.ErrOrganizationCreateDenied
	}
	if err != nil {
		return zero, err
	}
	decision, err := c.organizationPilot.authorize.AuthorizeOrganizationCreation(ctx, principal, parent.ID, parent.Revision)
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if err != nil {
		return zero, err
	}
	if decision.TenantID != parent.ID || decision.PrincipalID == "" || decision.PrincipalID != principal.PrincipalID || !time.Now().Before(decision.ExpiresAt) {
		return zero, ports.ErrOrganizationCreateDenied
	}

	input.Labels = maps.Clone(input.Labels)
	hash, err := createHash(input)
	if err != nil {
		return zero, err
	}
	labels, err := json.Marshal(input.Labels)
	if err != nil {
		return zero, err
	}
	snapshot, err := newID()
	if err != nil {
		return zero, err
	}
	id, eventID := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	ctx, cancel := context.WithDeadline(ctx, decision.ExpiresAt)
	defer cancel()

	createdRecord := v1engine.Record{Kind: v1engine.Organization, ID: id, TenantID: parent.ID, Owner: input.Owner,
		Name: input.Name, Description: input.Description, Labels: input.Labels,
		State: "ACTIVE", Revision: 1, CreatedAt: now, UpdatedAt: now}
	var result v1engine.Record
	var staged, replay, conflict bool
	err = c.organizationPilot.publisher.WithinTransaction(ctx, func(ctx context.Context, tx *event.Transaction) error {
		result, replay, conflict = zero, false, false
		current, err := c.nativeResource(ctx, tx, v1engine.Tenant, parent.ID)
		if err != nil {
			return err
		}
		if current.TenantID != decision.TenantID || current.Owner != parent.Owner {
			return ports.ErrOrganizationCreateDenied
		}
		if current.Revision != parent.Revision {
			return v1engine.ErrConflict
		}
		if current.State != "ACTIVE" {
			return v1engine.ErrInactive
		}
		row, err := tx.QueryRow(ctx, c.stmt(fmt.Sprintf(selectCreateRequest, createTable())),
			sdk.ParamsBuilder().Param("$scope").Text(current.ID).Param("$key").Text(key).Build())
		switch {
		case err == nil:
			var previousHash []byte
			var previousKind, previousID string
			if err := row.Scan(&previousHash, &previousKind, &previousID); err != nil {
				return err
			}
			if previousKind != string(v1engine.Organization) {
				return ports.ErrOrganizationCreateDenied
			}
			if previousID == id && string(previousHash) == hash {
				result = createdRecord
				return nil
			}
			replay, conflict = true, string(previousHash) != hash
			result, err = c.nativeResource(ctx, tx, v1engine.Organization, previousID)
			if errors.Is(err, v1engine.ErrNotFound) || (err == nil && (result.TenantID != current.ID || result.Owner != input.Owner)) {
				return ports.ErrOrganizationCreateDenied
			}
			return err
		case !errors.Is(err, query.ErrNoRows):
			return err
		}

		record := createdRecord
		if err := tx.Exec(ctx, c.stmt(fmt.Sprintf(insertResource, resourceTable())),
			sdk.ParamsBuilder().Param("$kind").Text(string(record.Kind)).Param("$id").Text(id).
				Param("$tenant").Text(record.TenantID).Param("$ownerKind").Text(string(record.Owner.Kind)).
				Param("$owner").Text(record.Owner.ID).Param("$org").Text(record.OrganizationID).
				Param("$name").Text(record.Name).Param("$description").Text(record.Description).
				Param("$labels").Text(string(labels)).Param("$state").Text(record.State).
				Param("$revision").Int64(record.Revision).Param("$env").Text(record.EnvironmentKey).
				Param("$now").Timestamp(now).Build()); err != nil {
			return err
		}
		if err := tx.Exec(ctx, c.stmt(fmt.Sprintf(insertOrgHead, orgHeadsTable())),
			sdk.ParamsBuilder().Param("$tenant").Text(record.TenantID).Param("$org").Text(id).
				Param("$snap").Text(snapshot).Param("$now").Timestamp(now).Build()); err != nil {
			return err
		}
		if err := tx.Exec(ctx, c.stmt(fmt.Sprintf(insertCreateRequest, createTable())),
			sdk.ParamsBuilder().Param("$scope").Text(record.TenantID).Param("$key").Text(key).
				Param("$hash").Bytes([]byte(hash)).Param("$kind").Text(string(record.Kind)).
				Param("$id").Text(id).Param("$now").Timestamp(now).Build()); err != nil {
			return err
		}
		created, err := organizationCreated(record, eventID, decision.PrincipalID)
		if err != nil {
			return err
		}
		if err := tx.Publish(OrganizationPilotTopic, created); err != nil {
			return err
		}
		result, staged = record, true
		return nil
	})
	if err == nil {
		if replay {
			if err := c.organizationPilot.authorize.AuthorizeOrganizationReplay(ctx, decision, result.ID); err != nil {
				return zero, err
			}
			if err := c.confirmOrganizationReplay(ctx, parent, result); err != nil {
				return zero, err
			}
			if conflict {
				return zero, v1engine.ErrConflict
			}
		}
		return result, nil
	}
	// Only reconcile a possibly committed attempt. Verify the receipt belongs
	// to this invocation and that authorization remains bound to the parent.
	if staged && ctx.Err() == nil {
		recovery, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		tx, lookupErr := c.store.db.BeginTx(recovery, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if lookupErr == nil {
			defer tx.Rollback()
			current, lookupErr := c.get(recovery, tx, v1engine.Tenant, parent.ID)
			if lookupErr == nil && current.State == "ACTIVE" && current.Revision == parent.Revision &&
				current.TenantID == decision.TenantID && current.Owner == parent.Owner {
				storedHash, storedKind, storedID, lookupErr := c.lookupRequest(recovery, tx, current.ID, key)
				if lookupErr == nil && storedHash == hash && storedKind == string(v1engine.Organization) && storedID == id {
					record, lookupErr := c.get(recovery, tx, v1engine.Organization, id)
					if lookupErr == nil && record.TenantID == current.ID && record.Owner == input.Owner && recovery.Err() == nil {
						return createdRecord, nil
					}
				}
			}
		}
	}
	// An SDK attempt can report its child stream as canceled even when the
	// logical command deadline expired. Preserve the caller-visible outcome.
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return zero, err
}

// Re-read the parent and Organization together after the external check.
// Authorization may have been based on a newer resource than the reply snapshot.
func (c *Catalog) confirmOrganizationReplay(ctx context.Context, parent, reply v1engine.Record) error {
	tx, err := c.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := c.get(ctx, tx, v1engine.Tenant, parent.ID)
	if errors.Is(err, v1engine.ErrNotFound) {
		return ports.ErrOrganizationCreateDenied
	}
	if err != nil {
		return err
	}
	if current.State != "ACTIVE" || current.TenantID != parent.ID || current.Owner != parent.Owner {
		return ports.ErrOrganizationCreateDenied
	}
	latest, err := c.get(ctx, tx, v1engine.Organization, reply.ID)
	if errors.Is(err, v1engine.ErrNotFound) {
		return ports.ErrOrganizationCreateDenied
	}
	if err != nil {
		return err
	}
	if latest.TenantID != reply.TenantID || latest.Owner != reply.Owner || latest.State != "ACTIVE" {
		return ports.ErrOrganizationCreateDenied
	}
	if current.Revision != parent.Revision || latest.Revision != reply.Revision {
		return v1engine.ErrConflict
	}
	return ctx.Err()
}

func (c *Catalog) nativeResource(ctx context.Context, tx *event.Transaction, kind v1engine.Kind, id string) (v1engine.Record, error) {
	row, err := tx.QueryRow(ctx, c.stmt(fmt.Sprintf(selectResource, resourceTable())),
		sdk.ParamsBuilder().Param("$kind").Text(string(kind)).Param("$id").Text(id).Build())
	if errors.Is(err, query.ErrNoRows) {
		return v1engine.Record{}, v1engine.ErrNotFound
	}
	if err != nil {
		return v1engine.Record{}, err
	}
	return scanResource(row)
}

func organizationCreated(r v1engine.Record, id, principal string) (*eventpb.Event, error) {
	if r.Kind != v1engine.Organization || r.Owner.Kind != v1engine.Tenant || r.TenantID == "" ||
		r.Owner.ID != r.TenantID || r.State != "ACTIVE" || r.Revision != 1 || r.ID == "" || principal == "" {
		return nil, event.ErrInvalidEvent
	}
	const eventType = "m8.resourcemanager.resource.created.v1"
	at := timestamppb.New(r.CreatedAt)
	payload := &pb.ResourceChangedEvent{
		Metadata: &pb.ResourceEventMetadata{EventId: id, EventType: eventType, EventVersion: 1,
			TenantId: r.TenantID, OrganizationId: r.ID, Resource: &pb.ResourceRef{Kind: string(r.Kind), Id: r.ID},
			AggregateRevision: r.Revision, OccurredAt: at, ActorPrincipalId: principal},
		Change: pb.ResourceChangeKind_RESOURCE_CHANGE_KIND_CREATED,
		ResourceAfter: &pb.ResourceRecord{Resource: &pb.ResourceRecord_Organization{Organization: &pb.Organization{
			TenantId: r.TenantID,
			Metadata: &pb.ResourceMetadata{Id: r.ID, Name: r.Name, Description: r.Description, Labels: r.Labels,
				State: pb.ResourceState_RESOURCE_STATE_ACTIVE, Revision: r.Revision,
				CreateTime: at, UpdateTime: timestamppb.New(r.UpdatedAt)},
		}}},
	}
	return event.New(event.Attributes{ID: id, Type: eventType, Source: "resource-manager", TenantID: r.TenantID,
		AggregateType: string(r.Kind), AggregateID: r.ID, AggregateRevision: uint64(r.Revision), OccurredAt: r.CreatedAt}, payload)
}
