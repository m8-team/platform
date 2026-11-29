package grpcadapter

import (
	"context"
	"errors"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/platform/event"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager"
	"github.com/m8-team/platform/internal/resourcemanager/app/orgstructure"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ResourceServer is the canonical v1 gRPC adapter. Currently backed by a
// process-local development store. Do not enable anonymous access in production.
type ResourceServer struct {
	pb.UnimplementedResourceManagerServiceServer
	store     ResourceBackend
	durable   bool
	devMode   bool
	bootstrap orgstructure.BootstrapRepository
	pilot     *organizationPilotBackend
}

func NewResourceServer(store *v1engine.Store, cfg resourcemanager.Config, bootstrap ...orgstructure.BootstrapRepository) *ResourceServer {
	var init orgstructure.BootstrapRepository
	if len(bootstrap) > 0 {
		init = bootstrap[0]
	}
	return &ResourceServer{store: memoryResourceBackend{store: store}, devMode: cfg.AllowUnauthenticated, bootstrap: init}
}
func NewDurableResourceServer(store ResourceBackend, cfg resourcemanager.Config) *ResourceServer {
	return &ResourceServer{store: store, devMode: cfg.AllowUnauthenticated, durable: true}
}
func (s *ResourceServer) guard() error {
	if !s.devMode {
		return status.Error(codes.PermissionDenied, "M8 Access authorization backend not configured")
	}
	return nil
}
func asErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, ports.ErrOrganizationUnauthenticated):
		return status.Error(codes.Unauthenticated, "valid authentication required")
	case errors.Is(err, event.ErrReplicaOwnership):
		return status.Error(codes.Unavailable, "organization publishing ownership unavailable")
	case errors.Is(err, ports.ErrOrganizationAuthorizationUnavailable):
		return status.Error(codes.Unavailable, "organization authorization unavailable")
	case errors.Is(err, v1engine.ErrInactive):
		return status.Error(codes.FailedPrecondition, "parent tenant is inactive")
	case errors.Is(err, ports.ErrOrganizationCreateDenied):
		return status.Error(codes.PermissionDenied, "organization creation denied")
	case errors.Is(err, v1engine.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, v1engine.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, v1engine.ErrRelationshipCycle),
		errors.Is(err, v1engine.ErrRelationshipOverlap),
		errors.Is(err, v1engine.ErrRelationshipStakeExceeded):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, v1engine.ErrConflict):
		return status.Error(codes.Aborted, err.Error())
	default:
		return status.Error(codes.Internal, "resource manager internal error")
	}
}
func owner(in *pb.OwnerScope) v1engine.Owner {
	if in == nil {
		return v1engine.Owner{}
	}
	switch in.GetOwner().(type) {
	case *pb.OwnerScope_OrganizationId:
		return v1engine.Owner{Kind: v1engine.Organization, ID: in.GetOrganizationId()}
	case *pb.OwnerScope_WorkspaceId:
		return v1engine.Owner{Kind: v1engine.Workspace, ID: in.GetWorkspaceId()}
	}
	return v1engine.Owner{}
}
func ownerProto(o v1engine.Owner) *pb.OwnerScope {
	switch o.Kind {
	case v1engine.Organization:
		return &pb.OwnerScope{Owner: &pb.OwnerScope_OrganizationId{OrganizationId: o.ID}}
	case v1engine.Workspace:
		return &pb.OwnerScope{Owner: &pb.OwnerScope_WorkspaceId{WorkspaceId: o.ID}}
	}
	return nil
}
func kind(s string) v1engine.Kind { return v1engine.Kind(s) }
func fromRecord(in *pb.ResourceRecord) (v1engine.Record, error) {
	if in == nil {
		return v1engine.Record{}, v1engine.ErrInvalid
	}
	var r v1engine.Record
	var m *pb.ResourceMetadata
	switch {
	case in.GetTenant() != nil:
		r.Kind = v1engine.Tenant
		m = in.GetTenant().GetMetadata()
	case in.GetGroup() != nil:
		x := in.GetGroup()
		r.Kind = v1engine.OrganizationGroup
		m = x.GetMetadata()
		r.Owner = v1engine.Owner{Kind: v1engine.Tenant, ID: x.GetTenantId()}
	case in.GetOrganization() != nil:
		x := in.GetOrganization()
		r.Kind = v1engine.Organization
		m = x.GetMetadata()
		r.Owner = v1engine.Owner{Kind: v1engine.Tenant, ID: x.GetTenantId()}
	case in.GetWorkspace() != nil:
		x := in.GetWorkspace()
		r.Kind = v1engine.Workspace
		m = x.GetMetadata()
		r.Owner = v1engine.Owner{Kind: v1engine.Organization, ID: x.GetOrganizationId()}
	case in.GetEnvironment() != nil:
		x := in.GetEnvironment()
		r.Kind = v1engine.Environment
		m = x.GetMetadata()
		r.Owner = v1engine.Owner{Kind: v1engine.Organization, ID: x.GetOrganizationId()}
		r.EnvironmentKey = x.GetKey()
	case in.GetWorkloadService() != nil:
		x := in.GetWorkloadService()
		r.Kind = v1engine.WorkloadService
		m = x.GetMetadata()
		r.Owner = owner(x.GetOwner())
	default:
		return v1engine.Record{}, v1engine.ErrInvalid // Descriptor registration requires a typed module integration
	}
	if m == nil {
		return v1engine.Record{}, v1engine.ErrInvalid
	}
	r.Name = m.GetName()
	r.Description = m.GetDescription()
	r.Labels = maps.Clone(m.GetLabels())
	return r, nil
}
func toRecord(r v1engine.Record) *pb.ResourceRecord {
	meta := &pb.ResourceMetadata{Id: r.ID, Name: r.Name, Description: r.Description, Revision: r.Revision,
		State:  pb.ResourceState(pb.ResourceState_value["RESOURCE_STATE_"+r.State]),
		Labels: maps.Clone(r.Labels), CreateTime: timestamppb.New(r.CreatedAt), UpdateTime: timestamppb.New(r.UpdatedAt)}
	if r.DeletedAt != nil {
		meta.DeleteTime = timestamppb.New(*r.DeletedAt)
	}
	switch r.Kind {
	case v1engine.Tenant:
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_Tenant{Tenant: &pb.Tenant{Metadata: meta}}}
	case v1engine.OrganizationGroup:
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_Group{Group: &pb.OrganizationGroup{Metadata: meta, TenantId: r.TenantID}}}
	case v1engine.Organization:
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_Organization{Organization: &pb.Organization{Metadata: meta, TenantId: r.TenantID}}}
	case v1engine.Workspace:
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_Workspace{Workspace: &pb.Workspace{Metadata: meta, OrganizationId: r.OrganizationID}}}
	case v1engine.Environment:
		envKind := "ENVIRONMENT_KIND_" + strings.ToUpper(r.EnvironmentKey)
		switch envKind {
		case "ENVIRONMENT_KIND_PROD":
			envKind = "ENVIRONMENT_KIND_PRODUCTION"
		case "ENVIRONMENT_KIND_TEST":
			envKind = "ENVIRONMENT_KIND_TESTING"
		case "ENVIRONMENT_KIND_DEV":
			envKind = "ENVIRONMENT_KIND_DEVELOPMENT"
		}
		if pb.EnvironmentKind_value[envKind] == 0 {
			envKind = "ENVIRONMENT_KIND_CUSTOM"
		}
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_Environment{Environment: &pb.Environment{Metadata: meta, OrganizationId: r.OrganizationID, Key: r.EnvironmentKey, Kind: pb.EnvironmentKind(pb.EnvironmentKind_value[envKind]), Isolation: pb.IsolationProfile_ISOLATION_PROFILE_LOGICAL}}}
	case v1engine.WorkloadService:
		return &pb.ResourceRecord{Resource: &pb.ResourceRecord_WorkloadService{WorkloadService: &pb.WorkloadService{Metadata: meta, Owner: ownerProto(r.Owner), OwningOrganizationId: r.OrganizationID}}}
	}
	return nil
}

const maxOrganizationCreateSize = 256 << 10

func validateOrganizationCreate(req *pb.CreateResourceRequest) error {
	org := req.GetResource().GetOrganization()
	parent, err := uuid.Parse(org.GetTenantId())
	meta := org.GetMetadata()
	if err != nil || parent == uuid.Nil || parent.String() != org.GetTenantId() ||
		meta == nil || meta.GetName() == "" || utf8.RuneCountInString(meta.GetName()) > 256 ||
		utf8.RuneCountInString(meta.GetDescription()) > 1024 || req.GetIdempotencyKey() == "" ||
		!utf8.ValidString(req.GetIdempotencyKey()) || !utf8.ValidString(meta.GetName()) ||
		!utf8.ValidString(meta.GetDescription()) || proto.Size(req) > maxOrganizationCreateSize {
		return status.Error(codes.InvalidArgument, "invalid organization creation request")
	}
	for key, value := range meta.GetLabels() {
		if !utf8.ValidString(key) || !utf8.ValidString(value) {
			return status.Error(codes.InvalidArgument, "invalid organization labels")
		}
	}
	return nil
}

func (s *ResourceServer) CreateResource(ctx context.Context, req *pb.CreateResourceRequest) (*pb.ResourceRecord, error) {
	pilot := s.pilot != nil && req.GetResource().GetOrganization() != nil
	if !pilot {
		if e := s.guard(); e != nil {
			return nil, e
		}
	} else if !s.pilot.admitting.Load() {
		return nil, status.Error(codes.Unavailable, "organization creation is unavailable")
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if pilot {
		if err := validateOrganizationCreate(req); err != nil {
			return nil, err
		}
	}
	r, e := fromRecord(req.GetResource())
	if e != nil {
		return nil, asErr(e)
	}
	created, e := s.store.Create(ctx, r, req.GetIdempotencyKey())
	if e != nil {
		return nil, asErr(e)
	}
	if created.Kind == v1engine.Organization && !s.durable {
		if s.bootstrap == nil {
			return nil, status.Error(codes.FailedPrecondition, "org structure initializer unavailable")
		}
		if err := orgstructure.EnsureOrganizationInitialized(ctx, s.bootstrap, created.TenantID, created.ID, created.CreatedAt); err != nil {
			// A retry with the same idempotency key can repair the initial graph.
			// This memory-backed Organization path is NOT an atomic production
			// creation transaction with YDB; a durable Organization store is required.
			return nil, status.Error(codes.Unavailable, "org structure initialization incomplete; retry same key")
		}
	}
	return toRecord(created), nil
}
func (s *ResourceServer) GetResource(ctx context.Context, req *pb.GetResourceRequest) (*pb.ResourceRecord, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	r, e := s.store.Get(ctx, kind(req.GetKind()), req.GetId())
	if e != nil {
		return nil, asErr(e)
	}
	return toRecord(r), nil
}
func (s *ResourceServer) ListResources(ctx context.Context, req *pb.ListResourcesRequest) (*pb.ListResourcesResponse, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if req.GetPageToken() != "" || req.GetIncludeDescendants() || req.GetShowDeleted() {
		return nil, status.Error(codes.Unimplemented, "advanced listing requires durable projection")
	}
	var rr []v1engine.Record
	var e error
	if req.GetTenantId() != "" {
		// Tenant-scoped discovery is an explicit, separate query shape.
		// Never infer permission to list across tenants from an empty org ID.
		if req.GetOrganizationId() != "" || req.GetOwner() != nil {
			return nil, status.Error(codes.InvalidArgument, "tenant_id cannot be combined with another scope")
		}
		switch req.GetKind() {
		case string(v1engine.Organization):
			rr, e = s.store.ListTenantOrganizations(ctx, req.GetTenantId())
		case string(v1engine.OrganizationGroup):
			rr, e = s.store.ListTenantGroups(ctx, req.GetTenantId())
		default:
			return nil, status.Error(codes.InvalidArgument, "tenant_id requires kind=organization or kind=group")
		}
	} else {
		rr, e = s.store.List(ctx, kind(req.GetKind()), req.GetOrganizationId())
	}
	if e != nil {
		return nil, asErr(e)
	}
	out := &pb.ListResourcesResponse{Resources: make([]*pb.ResourceRecord, 0, len(rr))}
	for _, r := range rr {
		out.Resources = append(out.Resources, toRecord(r))
	}
	return out, nil
}
func (s *ResourceServer) UpdateResource(ctx context.Context, req *pb.UpdateResourceRequest) (*pb.ResourceRecord, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil || req.GetResource() == nil || req.GetUpdateMask() == nil {
		return nil, status.Error(codes.InvalidArgument, "resource and update_mask required")
	}
	r, e := fromRecord(req.GetResource())
	if e != nil {
		return nil, asErr(e)
	}
	for _, p := range req.GetUpdateMask().GetPaths() {
		if p != "metadata.name" && p != "metadata.description" {
			return nil, status.Error(codes.InvalidArgument, "unsupported update_mask path")
		}
	}
	v, e := s.store.Update(ctx, r.Kind, req.GetId(), req.GetExpectedRevision(), r.Name, r.Description, r.Labels)
	if e != nil {
		return nil, asErr(e)
	}
	return toRecord(v), nil
}
func (s *ResourceServer) ChangeResourceState(ctx context.Context, req *pb.ChangeResourceStateRequest) (*pb.ResourceRecord, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	target := strings.TrimPrefix(req.GetTargetState().String(), "RESOURCE_STATE_")
	v, e := s.store.ChangeState(ctx, kind(req.GetKind()), req.GetId(), req.GetExpectedRevision(), target)
	if e != nil {
		return nil, asErr(e)
	}
	return toRecord(v), nil
}
func (s *ResourceServer) ResolveResourceScope(ctx context.Context, req *pb.ResolveResourceScopeRequest) (*pb.ResolveResourceScopeResponse, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	path, e := s.store.Resolve(ctx, kind(req.GetKind()), req.GetId())
	if e != nil {
		return nil, asErr(e)
	}
	result := &pb.ResolveResourceScopeResponse{Ancestry: make([]*pb.ResourceRef, 0, len(path))}
	for _, r := range path {
		if r.Kind == v1engine.Tenant {
			continue
		}
		result.Ancestry = append(result.Ancestry, &pb.ResourceRef{Kind: string(r.Kind), Id: r.ID})
		if r.Kind == v1engine.Organization {
			result.OwningOrganizationId = r.ID
		}
	}
	return result, nil
}
func (s *ResourceServer) SetOrganizationGroupLink(ctx context.Context, req *pb.SetOrganizationGroupLinkRequest) (*pb.OrganizationGroupLink, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil || req.GetGroupId() == "" || req.GetOrganizationId() == "" || req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "group_id, organization_id and idempotency_key are required")
	}
	if err := s.store.SetOrganizationGroupLink(ctx, req.GetGroupId(), req.GetOrganizationId()); err != nil {
		return nil, asErr(err)
	}
	return newOrganizationGroupLink(req.GetGroupId(), req.GetOrganizationId(), timestamppb.Now()), nil
}
func (s *ResourceServer) RemoveOrganizationGroupLink(ctx context.Context, req *pb.RemoveOrganizationGroupLinkRequest) (*pb.EmptyResponse, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if req == nil || req.GetGroupId() == "" || req.GetOrganizationId() == "" || req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "group_id, organization_id and idempotency_key are required")
	}
	if err := s.store.RemoveOrganizationGroupLink(ctx, req.GetGroupId(), req.GetOrganizationId()); err != nil {
		return nil, asErr(err)
	}
	return &pb.EmptyResponse{}, nil
}
func (s *ResourceServer) ListOrganizationGroupLinks(ctx context.Context, req *pb.ListOrganizationGroupLinksRequest) (*pb.ListOrganizationGroupLinksResponse, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if req == nil || req.GetGroupId() == "" || req.GetPageToken() != "" {
		return nil, status.Error(codes.InvalidArgument, "invalid request/page token")
	}
	links, err := s.store.ListOrganizationGroupLinks(ctx, req.GetGroupId())
	if err != nil {
		return nil, asErr(err)
	}
	out := &pb.ListOrganizationGroupLinksResponse{Links: make([]*pb.OrganizationGroupLink, 0, len(links))}
	for _, link := range links {
		out.Links = append(out.Links, newOrganizationGroupLink(link.GroupID, link.OrganizationID, timestamppb.New(link.CreatedAt)))
	}
	return out, nil
}

func newOrganizationGroupLink(groupID, organizationID string, createTime *timestamppb.Timestamp) *pb.OrganizationGroupLink {
	return &pb.OrganizationGroupLink{
		GroupId:        groupID,
		OrganizationId: organizationID,
		CreateTime:     createTime,
	}
}
func (s *ResourceServer) SetEnvironmentBinding(ctx context.Context, req *pb.SetEnvironmentBindingRequest) (*pb.EnvironmentBinding, error) {
	if e := s.guard(); e != nil {
		return nil, e
	}
	if req == nil || req.GetBinding() == nil || req.GetBinding().GetResource() == nil {
		return nil, status.Error(codes.InvalidArgument, "binding and resource required")
	}
	b := req.GetBinding()
	out, e := s.store.SetBinding(ctx, v1engine.Owner{Kind: kind(b.GetResource().GetKind()), ID: b.GetResource().GetId()}, b.GetEnvironmentId(), b.GetVersionRef(), b.GetConfigurationRef())
	if e != nil {
		return nil, asErr(e)
	}
	return &pb.EnvironmentBinding{Id: out.ID, Resource: b.GetResource(), EnvironmentId: out.EnvironmentID, VersionRef: out.Version, ConfigurationRef: out.ConfigRef, Revision: out.Revision}, nil
}
func (s *ResourceServer) RemoveEnvironmentBinding(ctx context.Context, req *pb.RemoveEnvironmentBindingRequest) (*pb.EmptyResponse, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if req == nil || req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key required")
	}
	if err := s.store.RemoveBinding(ctx, req.GetId(), req.GetExpectedRevision()); err != nil {
		return nil, asErr(err)
	}
	return &pb.EmptyResponse{}, nil
}
func (s *ResourceServer) ListEnvironmentBindings(ctx context.Context, req *pb.ListEnvironmentBindingsRequest) (*pb.ListEnvironmentBindingsResponse, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if req == nil || req.GetPageToken() != "" {
		return nil, status.Error(codes.InvalidArgument, "invalid request/page token")
	}
	var subject v1engine.Owner
	if req.GetResource() != nil {
		subject = v1engine.Owner{Kind: kind(req.GetResource().GetKind()), ID: req.GetResource().GetId()}
	}
	bindings, err := s.store.ListBindings(ctx, subject, req.GetEnvironmentId())
	if err != nil {
		return nil, asErr(err)
	}
	out := &pb.ListEnvironmentBindingsResponse{Bindings: make([]*pb.EnvironmentBinding, 0, len(bindings))}
	for _, b := range bindings {
		out.Bindings = append(out.Bindings, &pb.EnvironmentBinding{
			Id: b.ID, Resource: &pb.ResourceRef{Kind: string(b.Resource.Kind), Id: b.Resource.ID},
			EnvironmentId: b.EnvironmentID, VersionRef: b.Version, ConfigurationRef: b.ConfigRef, Revision: b.Revision})
	}
	return out, nil
}
func (s *ResourceServer) RegisterResourceKind(context.Context, *pb.RegisterResourceKindRequest) (*pb.ResourceKindPolicy, error) {
	return nil, status.Error(codes.Unimplemented, "not yet implemented")
}
