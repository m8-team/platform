package grpcadapter

import (
	"testing"

	"github.com/m8-team/platform/internal/resourcemanager"
)

func TestOrganizationPilotRequiresTrustedAuthorization(t *testing.T) {
	_, err := provideResourceStorage(resourceStorageParams{Config: resourcemanager.Config{
		YDBDSN:             "grpc://127.0.0.1:2136/local",
		OrganizationEvents: resourcemanager.OrganizationEventConfig{Topic: "/local/organization_events_pilot"},
	}})
	if err == nil {
		t.Fatal("native pilot must fail startup without trusted authorization")
	}
}
