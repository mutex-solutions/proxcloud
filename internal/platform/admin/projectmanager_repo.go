package admin

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// projectmanager_repo.go: the project-membership helpers + repo methods the ProjectManager admin
// mutations need. Memberships are EMBEDDED in the project doc as `memberships:[{sub,role}]`.

// projectHasMember reports whether a project doc already has a membership for sub.
func projectHasMember(proj pgdoc.M, sub string) bool {
	_, found := projectMemberRole(proj, sub)
	return found
}

// projectMemberRole returns the role of sub's membership in a project doc (and whether it exists).
func projectMemberRole(proj pgdoc.M, sub string) (string, bool) {
	raw, ok := proj["memberships"]
	if !ok {
		return "", false
	}
	arr, ok := raw.(pgdoc.A)
	if !ok {
		return "", false
	}
	for _, m := range arr {
		mm, ok := m.(pgdoc.M)
		if !ok {
			continue
		}
		if s, _ := mm["sub"].(string); s == sub {
			role, _ := mm["role"].(string)
			return role, true
		}
	}
	return "", false
}

// setLiveProject writes only while the project is live and still in the organization we read.
func (r *Repo) setLiveProject(ctx context.Context, id, orgID string, hold bool, set, unset pgdoc.M) (bool, error) {
	filter := project.MoveSourceFilter(orgID)
	filter["_id"] = id
	if hold {
		// Stop rating with the move, without pinning the project as disabled by the operator.
		filter["status"] = project.StatusEnabled
		set["status"] = project.StatusDisabled
		set["billingStoppedAt"] = time.Now().UTC()
	} else {
		filter["status"] = pgdoc.M{"$nin": []string{
			project.StatusScheduledForDeletion, project.StatusDeleteInProgress, project.StatusDeleted}}
	}
	return r.c(projectCollection).SetFieldsOne(ctx, filter, set, slices.Collect(maps.Keys(unset)))
}

// addProjectMembership appends a {sub,role} membership to the project's embedded memberships array
// (memberships += {sub,role}, then save). sub must be a member of orgID, the organization the project was read in, and the
// project still there (409): both hold at the write, under the member lock that a move and a removal take too. As
// project.Service.AddMember, it ends the tokens left from an earlier time in the project, except for an OWNER or ADMIN of
// the organization, who could reach the project all along.
func (r *Repo) addProjectMembership(ctx context.Context, projectID, orgID, sub, role string) error {
	add := func(ctx context.Context) error {
		orgRole := ""
		if orgID != "" {
			om, err := r.OrgMember(ctx, orgID, sub)
			if err != nil {
				return err
			}
			if om == nil {
				return httpx.BadRequest("User must be a member of the organization before being added to a project")
			}
			orgRole = orgMemberRole(om)
		}
		filter := project.MoveSourceFilter(orgID)
		filter["_id"] = projectID
		n, err := r.c(projectCollection).PushToArray(ctx, filter, "memberships", pgdoc.M{"sub": sub, "role": role})
		if err != nil {
			return err
		}
		if n == 0 {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The project changed meanwhile. Try again")
		}
		if orgRole == rbac.RoleOwner || orgRole == rbac.RoleAdmin {
			return nil
		}
		return r.orgs.EndProjectCredentials(ctx, sub, projectID)
	}
	if orgID == "" {
		return r.db.WithTx(ctx, add)
	}
	return r.orgs.InOrganization(ctx, orgID, add)
}

// removeProjectMembership removes sub's membership from the project's embedded memberships array
// (removeIf(sub==user.sub), then save) and ends the tokens that act as sub in the project.
func (r *Repo) removeProjectMembership(ctx context.Context, projectID, sub string) error {
	return r.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := r.c(projectCollection).PullFromArray(ctx, pgdoc.M{"_id": projectID},
			"memberships", pgdoc.M{"sub": sub}); err != nil {
			return err
		}
		return r.orgs.EndProjectCredentials(ctx, sub, projectID)
	})
}
