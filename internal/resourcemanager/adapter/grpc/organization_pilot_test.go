package grpcadapter

import (
	"testing"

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
