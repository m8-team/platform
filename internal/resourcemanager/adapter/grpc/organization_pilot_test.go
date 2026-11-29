package grpcadapter

import (
	"context"
	"strings"
	"testing"

	"github.com/m8-team/platform/internal/platform/event"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/m8-team/platform/internal/platform/health"
	"github.com/m8-team/platform/internal/resourcemanager"
)

func TestOrganizationPilotRequiresTrustedAuthorization(t *testing.T) {
	_, err := provideResourceStorage(resourceStorageParams{Health: health.NewRegistry(), Config: resourcemanager.Config{
		YDBDSN: "grpcs://127.0.0.1:2136/local",
		OrganizationEvents: resourcemanager.OrganizationEventConfig{
			Topic: "/local/organization_events_pilot", Namespace: "test", StatefulSetUID: "11111111-1111-4111-8111-111111111111",
			PodName: "test-0", PodUID: "22222222-2222-4222-8222-222222222222", TokenFile: "unused",
		},
	}})
	if err == nil || err.Error() != "organization event pilot requires trusted authorization, durable YDB and health registration" {
		t.Fatalf("native pilot must fail startup without trusted authorization: %v", err)
	}
}

type createOnlyBackend struct {
	ResourceBackend
	calls int
	err   error
}

func (b *createOnlyBackend) Create(_ context.Context, input v1engine.Record, _ string) (v1engine.Record, error) {
	b.calls++
	return input, b.err
}

func TestOrganizationPilotValidatesClientOwnedFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*pb.CreateResourceRequest, *pb.Organization)
	}{
		{"wrong tenant", func(_ *pb.CreateResourceRequest, org *pb.Organization) { org.TenantId = "invalid" }},
		{"missing metadata", func(_ *pb.CreateResourceRequest, org *pb.Organization) { org.Metadata = nil }},
		{"missing key", func(req *pb.CreateResourceRequest, _ *pb.Organization) { req.IdempotencyKey = "" }},
		{"long name", func(_ *pb.CreateResourceRequest, org *pb.Organization) {
			org.Metadata.Name = strings.Repeat("字", 257)
		}},
		{"long description", func(_ *pb.CreateResourceRequest, org *pb.Organization) {
			org.Metadata.Description = strings.Repeat("字", 1025)
		}},
		{"invalid label", func(_ *pb.CreateResourceRequest, org *pb.Organization) {
			org.Metadata.Labels = map[string]string{"key": "\xff"}
		}},
		{"oversized labels", func(_ *pb.CreateResourceRequest, org *pb.Organization) {
			org.Metadata.Labels = map[string]string{"key": strings.Repeat("x", maxOrganizationCreateSize)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &createOnlyBackend{}
			s := NewDurableResourceServer(backend, resourcemanager.Config{})
			s.pilot = &organizationPilotBackend{}
			s.pilot.admitting.Store(true)
			org := &pb.Organization{TenantId: "11111111-1111-4111-8111-111111111111", Metadata: &pb.ResourceMetadata{Name: "valid"}}
			req := &pb.CreateResourceRequest{IdempotencyKey: "key", Resource: &pb.ResourceRecord{
				Resource: &pb.ResourceRecord_Organization{Organization: org},
			}}
			tc.edit(req, org)
			if _, err := s.CreateResource(t.Context(), req); status.Code(err) != codes.InvalidArgument || backend.calls != 0 {
				t.Fatalf("invalid command reached storage or returned wrong error: %v, calls=%d", err, backend.calls)
			}
		})
	}
}

func TestOrganizationPilotMapsErrorsWithoutEventDetails(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{ports.ErrOrganizationUnauthenticated, codes.Unauthenticated},
		{ports.ErrOrganizationCreateDenied, codes.PermissionDenied},
		{ports.ErrOrganizationAuthorizationUnavailable, codes.Unavailable},
		{v1engine.ErrInactive, codes.FailedPrecondition},
		{v1engine.ErrConflict, codes.Aborted},
		{context.Canceled, codes.Canceled},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{event.ErrInvalidEvent, codes.Internal},
		{event.ErrReplicaOwnership, codes.Unavailable},
	} {
		if got := status.Code(asErr(tc.err)); got != tc.code {
			t.Errorf("%v mapped to %v, want %v", tc.err, got, tc.code)
		}
	}
}
