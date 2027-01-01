package admin

// organizationrole_repo.go holds the OrganizationRole-specific repo method the generic crud.go
// helpers do not cover: list-by-organization.

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// OrganizationRolesByOrganization returns every role
// document for the organization, as raw documents (never nil). The caller shapes each one for the
// response.
func (r *Repo) OrganizationRolesByOrganization(ctx context.Context, organizationID string) ([]pgdoc.M, error) {
	out := []pgdoc.M{}
	if err := r.c(organizationRoleCollection).Find(ctx, pgdoc.M{"organizationId": organizationID}, &out); err != nil {
		return nil, err
	}
	return out, nil
}
