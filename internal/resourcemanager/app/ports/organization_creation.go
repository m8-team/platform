package ports

import (
	"context"
	"errors"
	"time"
)

const (
	OrganizationCreateAction = "resourcemanager.organization.create"
	OrganizationReadAction   = "resourcemanager.organization.read"
)

var (
	ErrOrganizationCreateDenied             = errors.New("organization creation denied")
	ErrOrganizationUnauthenticated          = errors.New("organization authentication required")
	ErrOrganizationAuthorizationUnavailable = errors.New("organization authorization unavailable")
)

// OrganizationCreationAuthorizer evaluates the authenticated subject's create
// permission on the specified authoritative Tenant revision. Implementations
// obtain tenant and subject from trusted middleware and fail closed.
type OrganizationCreationAuthorizer interface {
	AuthenticateOrganizationCaller(context.Context) (OrganizationPrincipal, error)
	AuthorizeOrganizationCreation(context.Context, OrganizationPrincipal, string, int64) (OrganizationCreationDecision, error)
	AuthorizeOrganizationReplay(ctx context.Context, decision OrganizationCreationDecision, organizationID string) error
}

type OrganizationPrincipal struct {
	TenantID    string
	PrincipalID string
	ExpiresAt   time.Time
}

type OrganizationCreationDecision struct {
	TenantID    string
	PrincipalID string
	ExpiresAt   time.Time
}
