package ports

import (
	"context"
	"errors"
	"time"
)

var ErrOrganizationCreateDenied = errors.New("organization creation denied")

// OrganizationCreationAuthorizer evaluates the authenticated subject's create
// permission on the specified authoritative Tenant revision. Implementations
// obtain tenant and subject from trusted middleware and fail closed.
type OrganizationCreationAuthorizer interface {
	AuthorizeOrganizationCreation(context.Context, string, int64) (OrganizationCreationDecision, error)
}

type OrganizationCreationDecision struct {
	TenantID    string
	PrincipalID string
	ExpiresAt   time.Time
}
