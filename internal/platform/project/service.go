package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Service is the project business layer (platform subset; cloud bootstrap
// deferred).
type Service struct {
	repo        *Repo
	orgRepo     *org.Repo
	billing     *billing.Repo
	users       *user.Repo
	platformcfg *platformconfig.Repo // project-provisioning-quota (default config); nil-safe
	// noDeletionJob: nothing in this installation runs the deletion job (SetNoDeletionJob), so DeleteNow and
	// ScheduleDeletion refuse.
	noDeletionJob bool
}

// SetNoDeletionJob tells the service that the deletion job never runs here (cmd/api: the job scheduler is off and so
// are the debug triggers). DeleteNow then refuses instead of leaving the project DELETE_IN_PROGRESS for good, and a
// scheduled delete refuses instead of answering SCHEDULED_FOR_DELETION for a delete nothing will carry out.
func (s *Service) SetNoDeletionJob(off bool) { s.noDeletionJob = off }

var ErrNoDeletionJob = httpx.NewError(http.StatusConflict, http.StatusConflict, "This installation cannot delete a project yet: the job that "+
	"deletes a project and its cloud resources runs only with the job scheduler, and the scheduler is off. Nothing was changed. "+
	"The operator turns it on with PROXCLOUD_JOBS_SCHEDULER_ENABLED=true (--scheduler on a Compose install)")

func NewService(repo *Repo, orgRepo *org.Repo, b *billing.Repo, users *user.Repo, platformcfg *platformconfig.Repo) *Service {
	return &Service{repo: repo, orgRepo: orgRepo, billing: b, users: users, platformcfg: platformcfg}
}

// CreateProject builds memberships from the org's members, defaults to DISABLED,
// and flips to ENABLED only when billing is off or the org's billing profile is
// ACTIVE. (Cloud bootstrap on ENABLED is deferred.)
func (s *Service) CreateProject(ctx context.Context, creatorSub, name, orgID string, memberSubs []string) (*Project, error) {
	name, err := httpx.Name(name)
	if err != nil {
		return nil, err
	}
	o, err := s.orgRepo.FindByID(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, httpx.NotFound("Organization not found")
	}
	p := &Project{
		Name:           name,
		Owner:          creatorSub,
		CustomInfo:     map[string]any{},
		Status:         StatusDisabled,
		Services:       []any{},
		OrganizationID: orgID,
	}
	// ENABLE is gated on whether billing is configured: when a billingConfiguration exists, a
	// project only ENABLEs once its org's billing profile is ACTIVE; with billing unconfigured it
	// ENABLEs immediately.
	_, _, billingConfigured, err := s.billing.Configuration(ctx)
	if err != nil {
		return nil, err
	}
	limit, limited := 0, false
	if billingConfigured {
		if limit, limited, err = s.projectsQuota(ctx, o.BillingProfileID); err != nil {
			return nil, err
		}
		active, err := s.billing.IsActive(ctx, o.BillingProfileID)
		if err != nil {
			return nil, err
		}
		if active {
			p.Status = StatusEnabled
		}
	} else {
		p.Status = StatusEnabled
	}
	err = s.orgRepo.InOrganization(ctx, orgID, func(ctx context.Context) error {
		// The quota counts the org's projects (all share the org's bp) under the organization's lock, so projects
		// created at the same moment count each other.
		if limited {
			existing, err := s.repo.ListByOrganizationID(ctx, orgID)
			if err != nil {
				return err
			}
			if len(existing) >= limit {
				return httpx.BadRequest("Your projects limit has been reached")
			}
		}
		members, err := s.orgRepo.Members(ctx, orgID)
		if err != nil {
			return err
		}
		p.Memberships = toMemberships(members, creatorSub, memberSubs)
		_, err = s.repo.Insert(ctx, p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return p, nil
	// NOTE: if status == ENABLED, cloud external services are bootstrapped here.
}

// projectsQuota is how many projects an organization may have: the per-bp quota applies only when BOTH the platform
// default AND the bp quota are enabled; otherwise the platform default applies; else no limit (limited false).
func (s *Service) projectsQuota(ctx context.Context, billingProfileID string) (limit int, limited bool, err error) {
	var platformQuota *platformconfig.ProjectProvisioningQuota
	if s.platformcfg != nil {
		cfg, err := s.platformcfg.FindDefault(ctx)
		if err != nil {
			return 0, false, err
		}
		if cfg != nil {
			platformQuota = cfg.ProjectProvisioningQuota
		}
	}
	platformOn := platformQuota != nil && platformQuota.Enabled
	var bpQuota *billing.ProjectProvisioningQuota
	if bp, err := s.billing.FindByID(ctx, billingProfileID); err == nil && bp != nil {
		bpQuota = bp.ProjectProvisioningQuota
	} else if err != nil {
		return 0, false, err
	}
	switch {
	case bpQuota != nil && bpQuota.Enabled && platformOn:
		return bpQuota.Limit, true, nil
	case platformOn:
		return int(platformQuota.Limit), true, nil // at most 2.5 are two
	}
	return 0, false, nil
}

// HiddenServices returns the service slugs the operator hides from tenants
// (platformConfiguration.hiddenServices). A read error hides nothing.
func (s *Service) HiddenServices(ctx context.Context) []string {
	if s.platformcfg == nil {
		return nil
	}
	cfg, err := s.platformcfg.FindDefault(ctx)
	if err != nil || cfg == nil {
		return nil
	}
	return cfg.HiddenServices
}

// ShowVersion says whether customers see the portal's version (platformConfiguration.branding.showVersion, on when
// unset). A read error says no: the operator may have turned it off.
func (s *Service) ShowVersion(ctx context.Context) bool {
	if s.platformcfg == nil {
		return false
	}
	cfg, err := s.platformcfg.FindDefault(ctx)
	if err != nil {
		return false
	}
	return cfg == nil || cfg.Branding == nil || cfg.Branding.ShowVersion == nil || *cfg.Branding.ShowVersion
}

// AccessSwitches returns the site-wide switches, or a read error if they could not be checked.
func (s *Service) AccessSwitches(ctx context.Context) (platformconfig.Access, error) {
	return s.platformcfg.AccessSwitches(ctx)
}

// Save persists a project's fields other than its status (services from cloud bootstrap).
func (s *Service) Save(ctx context.Context, p *Project) error { return s.repo.Save(ctx, p) }

// errNoProject answers for a project that does not exist, and in the same words for one that the caller cannot see.
func errNoProject(id string) error {
	return httpx.NotFound(fmt.Sprintf("The project with id %s was not found. ", id))
}

// GetProject loads a project the user can access (CanAccess). Else 404.
func (s *Service) GetProject(ctx context.Context, sub, id string) (*Project, error) {
	return s.getProject(ctx, sub, id, "")
}

// GetProjectToView is GetProject for what everybody in the project may look at, whatever their role holds. Somebody with an
// access grant may look too: every level reads. A project token gets the same answer as from GetProject.
func (s *Service) GetProjectToView(ctx context.Context, sub, id string) (*Project, error) {
	return s.getProject(ctx, sub, id, viewKey(ctx))
}

// viewKey asks about somebody's visibility with the key that lets a grant count. Without a token a project that is
// visible through a role is so for every key (rbac.Decide); with one the key itself would open it.
func viewKey(ctx context.Context) string {
	if httpx.Token(ctx) != nil {
		return ""
	}
	return rbac.ProjectCloudResourceRead
}

// getProject checks visibility for a keyed operation. The caller must still check the permission.
func (s *Service) getProject(ctx context.Context, sub, id, key string) (*Project, error) {
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	visible, err := s.canAccess(ctx, sub, p, key)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, errNoProject(id)
	}
	return p, nil
}

// CanAccess reports whether sub can reach the project: a member of the project's organization who
// is either an explicit project member, or an OWNER/ADMIN of that organization (the same
// visibility ListForSub grants, and which the RBAC project:* on those roles already authorizes).
//
// The organization membership is required of an explicit project member too. A project membership
// is given to organization members only (AddMember), so one whose holder has left the
// organization is a leftover, and must not keep them in the project: that is how a removed member
// kept full control of the organization's projects. A project with no organization is reached by
// its members alone.
//
// The rule is rbac.Decide's. An error is the 503 of a membership that could not be read, never a no.
func (s *Service) CanAccess(ctx context.Context, sub string, p *Project) (bool, error) {
	return s.canAccess(ctx, sub, p, "")
}

func (s *Service) canAccess(ctx context.Context, sub string, p *Project, key string) (bool, error) {
	d, err := s.visibility(ctx, sub, p, key)
	return d.Visible, err
}

// visibility does not read what a role grants: only Visible and Via of its decision count.
func (s *Service) visibility(ctx context.Context, sub string, p *Project, key string) (rbac.Decision, error) {
	if p == nil || sub == "" {
		return rbac.Decision{}, nil
	}
	token := httpx.Token(ctx)
	f := rbac.Facts{Token: token, Project: projectFacts(p, sub, token)}
	if p.OrganizationID != "" && !token.IsServiceAccount() {
		m, err := s.orgRepo.FindMember(ctx, p.OrganizationID, sub)
		if err != nil {
			return rbac.Decision{}, httpx.AccessUnchecked(err)
		}
		if m != nil {
			f.OrgMember, f.Role, f.MembershipID = true, m.Role(), m.ID
		}
	}
	d := rbac.Decide(f, key)
	if !d.Visible && f.MayUseGrants(key) {
		return decideWithGrants(ctx, s.orgRepo.Access(), f, p.OrganizationID, key)
	}
	return d, nil
}

// IsProjectMember reports whether sub is an explicit member of the project, or holds an access grant that reads it, and
// still belongs to its organization (the gate of the project's event stream). An OWNER or ADMIN of the organization who is
// not in the project is none, nor is a person whose delete has begun, as in user.Require.
func (s *Service) IsProjectMember(ctx context.Context, projectID, sub string) (bool, error) {
	p, err := s.repo.FindByID(ctx, projectID)
	if err != nil {
		return false, httpx.AccessUnchecked(err)
	}
	d, err := s.visibility(ctx, sub, p, viewKey(ctx))
	if err != nil || !d.Visible || !p.IsMember(sub) && d.Via != rbac.ViaGrant {
		return false, err
	}
	u, err := s.users.Live(ctx, sub)
	return u != nil && err == nil, httpx.AccessUnchecked(err)
}

// GetProjectByID loads a project by id regardless of membership, else 404.
func (s *Service) GetProjectByID(ctx context.Context, id string) (*Project, error) {
	p, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errNoProject(id)
	}
	return p, nil
}

// liveProject is GetProjectByID for a write of who is in the project: one on its way out is refused.
func (s *Service) liveProject(ctx context.Context, id string) (*Project, error) {
	p, err := s.GetProjectByID(ctx, id)
	if err == nil && p.Deleting() {
		return nil, ErrProjectDeleting
	}
	return p, err
}

// ListForSub returns the projects the user is a member of, plus projects of orgs
// where the user is OWNER/ADMIN, plus those an access grant opens (not one for a single server). Like CanAccess, it
// leaves out a project whose organization the user no longer belongs to.
func (s *Service) ListForSub(ctx context.Context, sub string) ([]ProjectView, error) {
	ms, err := s.orgRepo.MembersForSub(ctx, sub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	memberOf := map[string]bool{}
	held := make([]access.Membership, 0, len(ms))
	visOrgIDs := make([]string, 0, len(ms)) // org ids where sub sees every project (OWNER/ADMIN, or a grant)
	for _, m := range ms {
		memberOf[m.OrganizationID] = true
		held = append(held, access.Membership{OrganizationID: m.OrganizationID, ID: m.ID})
		if r := m.Role(); r == "OWNER" || r == "ADMIN" {
			visOrgIDs = append(visOrgIDs, m.OrganizationID)
		}
	}
	places, err := s.orgRepo.Access().Places(ctx, held, time.Now())
	if err != nil {
		return nil, err
	}
	projects, err := s.repo.ListForMember(ctx, sub, append(visOrgIDs, places.OrganizationIDs...), places.Projects...)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	views := make([]ProjectView, 0, len(projects))
	for i := range projects {
		if id := projects[i].OrganizationID; id != "" && !memberOf[id] {
			continue
		}
		views = append(views, toView(&projects[i]))
	}
	return views, nil
}

// Rename sets a new name (httpx.Name).
func (s *Service) Rename(ctx context.Context, sub, id, name string) (*Project, error) {
	name, err := httpx.Name(name)
	if err != nil {
		return nil, err
	}
	p, err := s.GetProject(ctx, sub, id)
	if err != nil {
		return nil, err
	}
	if p.Deleting() {
		return nil, ErrProjectDeleting
	}
	if err := s.repo.rename(ctx, p, name); err != nil {
		return nil, err
	}
	return p, nil
}

// BillingAllowsEnabled checks the current payer before a cloud resume. Even without automatic
// billing, a manual suspension must not be undone by an older walk. Only a SUSPENDED payer holds a project that is
// ENABLED: an operator can enable one whose payer is NEW, SKIP or missing, and its VMs come back with it.
func (s *Service) BillingAllowsEnabled(ctx context.Context, p *Project) (bool, error) {
	reason, _, err := s.payerHold(ctx, p)
	if err != nil || reason == ReasonBillingProfileSuspended {
		return false, err
	}
	if reason == "" || p.IsEnabled() {
		return true, nil
	}
	_, _, configured, err := s.billing.Configuration(ctx)
	return !configured && err == nil, err
}

// BillingHold says what on the billing side holds a DISABLED project down: "" when nothing does (billing is not configured,
// or the profile that pays for it, its own else the organization's, is ACTIVE), else ReasonBillingProfileSuspended,
// ReasonBillingProfileInactive (NEW, or any other status that is not ACTIVE) or ReasonBillingProfileMissing (no profile to
// read). profileStatus is the paying profile's status when there is one.
func (s *Service) BillingHold(ctx context.Context, p *Project) (reason, profileStatus string, err error) {
	_, _, configured, err := s.billing.Configuration(ctx)
	if err != nil || !configured {
		return "", "", err
	}
	return s.payerHold(ctx, p)
}

func (s *Service) payerHold(ctx context.Context, p *Project) (reason, profileStatus string, err error) {
	bpID := p.BillingProfileID
	if bpID == "" {
		o, err := s.orgRepo.FindByID(ctx, p.OrganizationID)
		if err != nil {
			return "", "", err
		}
		if o == nil {
			return ReasonBillingProfileMissing, "", nil
		}
		bpID = o.BillingProfileID
	}
	bp, err := s.billing.FindByIDReadOnly(ctx, bpID)
	switch {
	case err != nil:
		return "", "", err
	case bp == nil:
		return ReasonBillingProfileMissing, "", nil
	case bp.Status == billing.StatusActive:
		return "", bp.Status, nil
	case bp.Status == billing.StatusSuspended:
		return ReasonBillingProfileSuspended, bp.Status, nil
	}
	return ReasonBillingProfileInactive, bp.Status, nil
}

// CanScheduleDeletion is the operator route's check before it schedules a project's delete (admin.ProjectCloudOps
// .CanDelete): the deletion job runs here, and the project resolves.
func (s *Service) CanScheduleDeletion(ctx context.Context, id string) error {
	if s.noDeletionJob {
		return ErrNoDeletionJob
	}
	if _, err := s.GetProjectByID(ctx, id); err != nil {
		return err
	}
	return s.repo.checkNoMigration(ctx, id)
}

// ScheduleDeletion marks the project for deferred deletion. The cloud-side
// deletability check is deferred.
func (s *Service) ScheduleDeletion(ctx context.Context, p *Project, _ bool) (*Project, error) {
	// The mark below is all a scheduled delete does; the deletion job's sweep does the rest once the grace is over.
	// Without that job the project would read SCHEDULED_FOR_DELETION for good (drill R4-o2 of v0.11.1).
	if s.noDeletionJob {
		return nil, ErrNoDeletionJob
	}
	if err := CheckTransition(ActionSchedule, p.Status); err != nil {
		return nil, err
	}
	if err := s.repo.checkNoMigration(ctx, p.ID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	held := p.Status
	p.StatusBeforeDeletion = held
	p.Status = StatusScheduledForDeletion
	p.ScheduledForDeletionAt = &now
	return s.SaveIfStatus(ctx, p, held)
}

// SaveIfStatus writes a status change decided on a read of status expect; a change that won meanwhile is a 409.
func (s *Service) SaveIfStatus(ctx context.Context, p *Project, expect string) (*Project, error) {
	ok, err := s.repo.SaveIfStatus(ctx, p, expect)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errProjectChanged
	}
	return p, nil
}

// ChangeBillingProfile attaches p.BillingProfileID, a profile of the organization p was read in, to the project. A status
// change or a move to another organization that won meanwhile is a 409.
func (s *Service) ChangeBillingProfile(ctx context.Context, p *Project, expect string) error {
	// Under the organization's lock: a change of the organization's profile lists the projects that pay through it.
	err := s.orgRepo.InOrganization(ctx, p.OrganizationID, func(ctx context.Context) error {
		ok, err := s.repo.ChangeBillingProfile(ctx, p, expect)
		if err == nil && !ok {
			err = errProjectChanged
		}
		return err
	})
	if errors.Is(err, org.ErrNotFound) { // the project left it, and it was deleted
		return errProjectChanged
	}
	return err
}

var errProjectChanged = httpx.NewError(http.StatusConflict, http.StatusConflict, "The project changed meanwhile. Try again")

// EnableIfDisabled enables a DISABLED project; a change that won meanwhile, or an operator's disable when the operator is not
// the one asking, is a 409.
func (s *Service) EnableIfDisabled(ctx context.Context, p *Project, byOperator bool) error {
	ok, err := s.repo.EnableIfDisabled(ctx, p, byOperator)
	if err != nil {
		return err
	}
	if !ok {
		return errProjectChanged
	}
	return nil
}

// DeleteNow flags the project for immediate deletion: the deletion job's next sweep (every
// minute) tears it down, with the grace window already over.
func (s *Service) DeleteNow(ctx context.Context, id string) (*Project, error) {
	// The flag below is all a delete-now does; the teardown is the deletion job's. Without that job the project would
	// stay DELETE_IN_PROGRESS for good, could not be cancelled, and would hold its organization (F42).
	if s.noDeletionJob {
		return nil, ErrNoDeletionJob
	}
	p, err := s.GetProjectByID(ctx, id)
	if err != nil {
		return nil, err
	}
	// DELETE_IN_PROGRESS with no schedule is a row the admin delete-now flagged before it stamped one (#76): the sweep selects
	// by the schedule, so nothing else would ever finish it. Delete-now gives it the schedule it lacks. One with a schedule
	// is the sweep's to retry and stays refused.
	if !(p.Status == StatusDeleteInProgress && p.ScheduledForDeletionAt == nil) {
		if err := CheckTransition(ActionDeleteNow, p.Status); err != nil {
			return nil, err
		}
	}
	return s.flagForDeletion(ctx, p)
}

// flagForDeletion hands the project, as read, to the deletion job's next sweep; a status change since that read is a 409.
func (s *Service) flagForDeletion(ctx context.Context, p *Project) (*Project, error) {
	if err := s.repo.checkNoMigration(ctx, p.ID); err != nil {
		return nil, err
	}
	expect := p.Status
	p.Status = StatusDeleteInProgress
	past := time.Now().UTC().Add(-deletionGrace)
	p.ScheduledForDeletionAt = &past
	return s.SaveIfStatus(ctx, p, expect)
}

// DeleteNowIdempotent is DeleteNow for the Admin API. A repeat bypasses an incomplete teardown's retry delay or
// operator hold. Work already due (or a clean teardown with only the document left) is answered without writing.
func (s *Service) DeleteNowIdempotent(ctx context.Context, id string) (p *Project, accepted bool, err error) {
	if p, err = s.GetProjectByID(ctx, id); err != nil {
		return nil, false, err
	}
	if s.noDeletionJob {
		return nil, false, ErrNoDeletionJob
	}
	now := time.Now().UTC()
	if p.ScheduledForDeletionAt != nil {
		switch p.Status {
		case StatusDeleteInProgress:
			if p.DeletionRetry == nil || p.DeletionRetry.NextAt == nil || !p.DeletionRetry.NextAt.After(now) {
				return p, false, s.repo.checkNoMetalLease(ctx, id)
			}
		case StatusDeleted:
			if left, err := s.repo.ResourcesLeft(ctx, id); err != nil || left == 0 {
				return p, false, err
			}
		}
	}
	if p.Status == StatusDeleted || p.DeletionRetry != nil {
		if err := s.repo.checkNoMigration(ctx, id); err != nil {
			return nil, false, err
		}
		ok, err := s.repo.resumeDeletion(ctx, p, now)
		if err == nil && !ok {
			err = errProjectChanged
		}
		return p, ok, err
	}
	p, err = s.flagForDeletion(ctx, p)
	return p, err == nil, err
}

// CancelDeletion returns a project scheduled for deletion to the status it held before.
func (s *Service) CancelDeletion(ctx context.Context, id string) (*Project, error) {
	p, err := s.GetProjectByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := CheckTransition(ActionCancel, p.Status); err != nil {
		return nil, err
	}
	p.Status = StatusAfterCancel(p.StatusBeforeDeletion)
	p.StatusBeforeDeletion = ""
	p.ScheduledForDeletionAt = nil
	return s.SaveIfStatus(ctx, p, StatusScheduledForDeletion)
}

// ParseRole is the project role a request names: OWNER or MEMBER, and MEMBER when it names none.
func ParseRole(role string) (string, error) {
	switch role {
	case "":
		return RoleMember, nil
	case RoleOwner, RoleMember:
		return role, nil
	}
	return "", httpx.BadRequest("Role must be OWNER or MEMBER")
}

// OwnerCheck answers whether the caller may give, change or take away the project role OWNER, asked on the project as it is
// stored when the write happens (Policy.OwnerCheck). nil is for a write with no caller to ask about.
type OwnerCheck func(ctx context.Context, p *Project) error

func (c OwnerCheck) allow(ctx context.Context, p *Project, roles ...string) error {
	if c == nil || !slices.Contains(roles, RoleOwner) {
		return nil
	}
	return c(ctx, p)
}

// changeMembers runs change on the stored project and saves the memberships it leaves, with the row and the members of its
// organization locked: what change decides on, the caller's own role included, is still so when it is written. The locks are
// taken in the order of every other membership write, the organization first.
func (s *Service) changeMembers(ctx context.Context, projID string, change func(ctx context.Context, p *Project) error) (*Project, error) {
	seen, err := s.liveProject(ctx, projID)
	if err != nil {
		return nil, err
	}
	p := seen
	write := func(ctx context.Context) error {
		stored, err := s.repo.findForUpdate(ctx, projID)
		if err != nil {
			return err
		}
		if stored == nil || stored.OrganizationID != seen.OrganizationID {
			return errProjectChanged
		}
		if stored.Deleting() {
			return ErrProjectDeleting
		}
		p = stored
		if err := change(ctx, p); err != nil {
			return err
		}
		return s.repo.Save(ctx, p)
	}
	if seen.OrganizationID == "" {
		err = s.repo.col.DB().WithTx(ctx, write)
	} else {
		err = s.orgRepo.InOrganization(ctx, seen.OrganizationID, write)
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// AddMember adds a user to the project (with the org-membership and
// project-state validations).
func (s *Service) AddMember(ctx context.Context, projID, userSub, role string, mayOwn OwnerCheck) (*Project, error) {
	return s.addMember(ctx, projID, userSub, role, mayOwn, false)
}

func (s *Service) addMember(ctx context.Context, projID, userSub, role string, mayOwn OwnerCheck, automatic bool) (*Project, error) {
	role, err := ParseRole(role)
	if err != nil {
		return nil, err
	}
	return s.changeMembers(ctx, projID, func(ctx context.Context, p *Project) error {
		if err := mayOwn.allow(ctx, p, role); err != nil {
			return err
		}
		u, err := s.users.FindBySub(ctx, userSub)
		if err != nil {
			return err
		}
		if u == nil {
			return httpx.NotFound("User not found with sub: " + userSub)
		}
		om, err := s.orgRepo.FindMember(ctx, p.OrganizationID, u.Sub)
		if err != nil {
			return err
		}
		if om == nil {
			return httpx.BadRequest("User must be a member of the organization before being added to a project")
		}
		if automatic && om.Role() == rbac.RoleBasic {
			return nil
		}
		if p.IsDisabled() {
			return httpx.BadRequest("Project is suspended. Cannot add user to project")
		}
		if p.IsMember(u.Sub) {
			return httpx.BadRequest("User is already added to project")
		}
		// Somebody who could not reach the project so far holds nothing in it: a token left from an earlier time stays dead.
		if mapRole(om.Role()) != RoleOwner {
			if err := s.orgRepo.EndProjectCredentials(ctx, u.Sub, p.ID); err != nil {
				return err
			}
		}
		p.Memberships = append(p.Memberships, Membership{Sub: u.Sub, Role: role})
		return nil
	})
}

// AddMemberToOrgProjects propagates a new org member onto the organization's projects:
// projectIDs==nil → ALL org projects; else the subset (400 if any id is not an org project). Each
// project the user isn't already in gets a MEMBER membership. Best-effort per project (a single
// project failure is logged, not fatal).
func (s *Service) AddMemberToOrgProjects(ctx context.Context, orgID, userSub string, projectIDs []string) error {
	member, err := s.orgRepo.FindMember(ctx, orgID, userSub)
	if err != nil || member == nil || member.Role() == rbac.RoleBasic {
		return err
	}
	projects, err := s.repo.ListByOrganizationID(ctx, orgID)
	if err != nil {
		return err
	}
	if projectIDs != nil {
		valid := map[string]bool{}
		for i := range projects {
			valid[projects[i].ID] = true
		}
		var invalid []string
		for _, id := range projectIDs {
			if !valid[id] {
				invalid = append(invalid, id)
			}
		}
		if len(invalid) > 0 {
			return httpx.BadRequest("Project IDs do not belong to this organization: " + strings.Join(invalid, ", "))
		}
		want := map[string]bool{}
		for _, id := range projectIDs {
			want[id] = true
		}
		filtered := projects[:0]
		for i := range projects {
			if want[projects[i].ID] {
				filtered = append(filtered, projects[i])
			}
		}
		projects = filtered
	}
	for i := range projects {
		if projects[i].IsMember(userSub) || projects[i].Deleting() {
			continue
		}
		if _, err := s.addMember(ctx, projects[i].ID, userSub, RoleMember, nil, true); err != nil {
			slog.Error("add org member to project failed", "project", projects[i].ID, "sub", userSub, "err", err)
		}
	}
	return nil
}

// RemoveMember removes a user from the project and ends the tokens that act as them there.
func (s *Service) RemoveMember(ctx context.Context, projID, sub string, mayOwn OwnerCheck) (p *Project, was string, err error) {
	p, err = s.changeMembers(ctx, projID, func(ctx context.Context, p *Project) error {
		u, err := s.users.FindBySub(ctx, sub)
		if err != nil {
			return err
		}
		if u == nil {
			return httpx.NotFound("User not found with sub: " + sub)
		}
		idx := slices.IndexFunc(p.Memberships, func(m Membership) bool { return m.Sub == u.Sub })
		if idx < 0 {
			return httpx.BadRequest("User is already removed from project")
		}
		was = p.Memberships[idx].Role
		if err := mayOwn.allow(ctx, p, was); err != nil {
			return err
		}
		if was == RoleOwner {
			// An owner who has left the project's organization is a leftover and can go: refusing would leave
			// the organization unable to take its own project back.
			inOrg := p.OrganizationID == ""
			if !inOrg {
				om, err := s.orgRepo.FindMember(ctx, p.OrganizationID, u.Sub)
				if err != nil {
					return err
				}
				inOrg = om != nil
			}
			if inOrg {
				return httpx.BadRequest("Project owner cannot be removed from project")
			}
		}
		p.Memberships = slices.Delete(p.Memberships, idx, idx+1)
		return s.orgRepo.EndProjectCredentials(ctx, u.Sub, p.ID)
	})
	return p, was, err
}

// UpdateMemberRole changes an existing project member's role. Project roles are only
// OWNER (treated as project ADMIN by RBAC) or MEMBER; it refuses an unknown role and
// won't demote the project's last remaining OWNER. was is the role before the change.
func (s *Service) UpdateMemberRole(ctx context.Context, projID, sub, role string, mayOwn OwnerCheck) (p *Project, was string, err error) {
	if role != RoleOwner && role != RoleMember {
		return nil, "", httpx.BadRequest("Role must be OWNER or MEMBER")
	}
	p, err = s.changeMembers(ctx, projID, func(ctx context.Context, p *Project) error {
		idx, owners := -1, 0
		for i, m := range p.Memberships {
			if m.Role == RoleOwner {
				owners++
			}
			if m.Sub == sub {
				idx = i
			}
		}
		if idx < 0 {
			return httpx.NotFound("User is not a member of this project")
		}
		was = p.Memberships[idx].Role
		if err := mayOwn.allow(ctx, p, was, role); err != nil {
			return err
		}
		if was == RoleOwner && role != RoleOwner && owners <= 1 {
			return httpx.BadRequest("Project must keep at least one owner")
		}
		p.Memberships[idx].Role = role
		return nil
	})
	return p, was, err
}

// Members resolves each membership to a ProjectUser profile; members without a
// User row are skipped.
func (s *Service) Members(ctx context.Context, p *Project) ([]ProjectUser, error) {
	out := make([]ProjectUser, 0, len(p.Memberships))
	for _, m := range p.Memberships {
		u, err := s.users.FindBySub(ctx, m.Sub)
		if err != nil {
			return nil, err
		}
		if u == nil {
			continue
		}
		out = append(out, ProjectUser{
			UserID:    u.ID,
			Sub:       u.Sub,
			FirstName: u.FirstName,
			LastName:  u.LastName,
			Email:     u.Email,
			Role:      m.Role,
		})
	}
	return out, nil
}

// toMemberships maps org members to project memberships. When memberSubs is set,
// only the requester and those subs are included. Otherwise Basic members are not added
// automatically. Org OWNER/ADMIN map to project
// OWNER, everyone else to MEMBER.
func toMemberships(members []org.Member, requesterSub string, memberSubs []string) []Membership {
	var sel map[string]bool
	if len(memberSubs) > 0 {
		sel = map[string]bool{requesterSub: true}
		for _, s := range memberSubs {
			sel[s] = true
		}
	}
	out := make([]Membership, 0, len(members))
	for _, m := range members {
		if sel != nil && !sel[m.Sub] || sel == nil && m.Sub != requesterSub && m.Role() == rbac.RoleBasic {
			continue
		}
		out = append(out, Membership{Sub: m.Sub, Role: mapRole(m.Role())})
	}
	return out
}

func mapRole(orgRole string) string {
	switch orgRole {
	case "OWNER", "ADMIN":
		return RoleOwner
	default:
		return RoleMember
	}
}

// toView projects a Project into a ProjectView (resourcesCount empty for now —
// the per-type cloud-resource counts land with the cloud slice).
func toView(p *Project) ProjectView {
	return ProjectView{
		ID:               p.ID,
		Name:             p.Name,
		Status:           p.Status,
		BillingProfileID: p.BillingProfileID,
		OrganizationID:   p.OrganizationID,
		Memberships:      p.Memberships,
		CreatedAt:        p.CreatedAt,
		ResourcesCount:   []ResourceCount{},

		PublicNetworksVisible: p.PublicNetworksVisible,
		GpuCapacityVisible:    p.GpuCapacityVisible,
		DeletionWait:          p.DeletionWait(),
	}
}

// MoveToOrganization moves the project to another organization: the project then pays through the
// target organization (a profile of another organization may not stay attached), and its
// memberships are brought in line with the target, since a project membership belongs to members
// of the project's organization only:
//
//   - a member who is not in the target organization is dropped, with their tokens for the project;
//   - a project OWNER stays one only as the mover or as an OWNER/ADMIN of the target (a plain
//     member of the target was never given admin-level control of a project there);
//   - the mover is kept, added when they reached the project through their organization role alone,
//     with the role a creator of the project would get in the target.
//
// expect is the status the move was decided on (Repo.MoveIfStatus). Both organizations are locked: neither can be deleted
// around the move (404 for a target that is gone).
func (s *Service) MoveToOrganization(ctx context.Context, p *Project, targetOrgID, moverSub, expect string) (*Project, error) {
	err := s.orgRepo.InOrganization(ctx, targetOrgID, func(ctx context.Context) error {
		return s.moveToOrganization(ctx, p, targetOrgID, moverSub, expect)
	}, p.OrganizationID)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Service) moveToOrganization(ctx context.Context, p *Project, targetOrgID, moverSub, expect string) error {
	roleIn, err := rolesIn(ctx, s.orgRepo, targetOrgID)
	if err != nil {
		return err
	}
	// The members as they are now, under the locks: p was read before them.
	stored, err := s.repo.findForUpdate(ctx, p.ID)
	if err != nil {
		return err
	}
	if stored == nil {
		return errProjectChanged
	}
	p.Memberships = stored.Memberships
	sourceOrg := p.OrganizationID
	p.Memberships = membershipsAfterMove(p.Memberships, roleIn, moverSub)
	p.OrganizationID = targetOrgID
	p.BillingProfileID = ""
	ok, err := s.repo.MoveIfStatus(ctx, p, sourceOrg, expect)
	if err == nil && !ok {
		return errProjectChanged
	}
	if err == nil && sourceOrg != targetOrgID {
		return leaveOrganization(ctx, s.repo.col.DB(), s.orgRepo, p.ID, sourceOrg, targetOrgID, roleIn, audit.ClientUserEvent(moverSub, moverSub))
	}
	return err
}

// rolesIn is the role of each member of the organization, by sub.
func rolesIn(ctx context.Context, orgs *org.Repo, orgID string) (map[string]string, error) {
	members, err := orgs.Members(ctx, orgID)
	if err != nil {
		return nil, err
	}
	roleIn := make(map[string]string, len(members))
	for i := range members {
		roleIn[members[i].Sub] = members[i].Role()
	}
	return roleIn, nil
}

// membershipsAfterMove is what a project's memberships become in an organization with the members roleIn
// (MoveToOrganization). moverSub is "" for an operator, who is no member.
func membershipsAfterMove(ms []Membership, roleIn map[string]string, moverSub string) []Membership {
	kept := make([]Membership, 0, len(ms)+1)
	moverKept := false
	for _, m := range ms {
		orgRole, ok := roleIn[m.Sub]
		if !ok {
			continue
		}
		if m.Role == RoleOwner && m.Sub != moverSub && mapRole(orgRole) != RoleOwner {
			m.Role = RoleMember
		}
		moverKept = moverKept || m.Sub == moverSub
		kept = append(kept, m)
	}
	if orgRole, ok := roleIn[moverSub]; ok && !moverKept {
		kept = append(kept, Membership{Sub: moverSub, Role: mapRole(orgRole)})
	}
	return kept
}

// leaveOrganization ends what the project held through the organization it left: the credentials of everybody who is not in
// the new one, also of somebody who reached the project through their role in the old organization alone, the Vault's owner
// and the service accounts.
func leaveOrganization(ctx context.Context, db *pgdoc.DB, orgs *org.Repo, projectID, from, to string, roleIn map[string]string, ev audit.AuditEvent) error {
	if err := orgs.EndProjectCredentials(ctx, pgdoc.M{"$nin": slices.Collect(maps.Keys(roleIn))}, projectID); err != nil {
		return err
	}
	if err := MoveVaultOwner(ctx, db, projectID, from, to); err != nil {
		return err
	}
	return DisableServiceAccounts(ctx, db, projectID, from, ev)
}

// SettleOperatorMove brings a project that the operator console has just written into the organization to in line with it,
// by the rules of MoveToOrganization with no mover. It runs in the transaction of that write, under both organizations' locks.
func SettleOperatorMove(ctx context.Context, db *pgdoc.DB, orgs *org.Repo, projectID, from, to string, ev audit.AuditEvent) error {
	roleIn, err := rolesIn(ctx, orgs, to)
	if err != nil {
		return err
	}
	var p Project
	if found, err := db.C("project").GetForUpdate(ctx, projectID, &p); err != nil {
		return err
	} else if !found {
		return errProjectChanged
	}
	if _, err := db.C("project").SetByID(ctx, projectID, pgdoc.M{"memberships": membershipsAfterMove(p.Memberships, roleIn, "")}, nil); err != nil {
		return err
	}
	return leaveOrganization(ctx, db, orgs, projectID, from, to, roleIn, ev)
}
