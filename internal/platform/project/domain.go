// Package project implements the Project slice: project CRUD + memberships +
// RBAC. Unlike the org slice (computed OrganizationDto), the single-project
// endpoints return the RAW Project domain JSON, so the on-the-wire shape is the
// Project document exactly (memberships are embedded in the project doc, not a
// side collection), except `owner`, which an answer reads from the memberships
// (answerProject). Cloud/billing-usage endpoints are deferred.
package project

import (
	"cmp"
	"encoding/json"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// ProjectStatus values.
const (
	StatusEnabled              = "ENABLED"
	StatusDisabled             = "DISABLED"
	StatusScheduledForDeletion = "SCHEDULED_FOR_DELETION"
	StatusDeleteInProgress     = "DELETE_IN_PROGRESS"
	StatusDeleted              = "DELETED"
)

// MembershipRole values (project memberships only know OWNER/MEMBER — no ADMIN
// at project level).
const (
	RoleOwner  = "OWNER"
	RoleMember = "MEMBER"
)

// Membership is one embedded entry in Project.memberships.
type Membership struct {
	Sub  string `json:"sub"`
	Role string `json:"role"`
}

// Project is the `project` document. Memberships + services are embedded.
// Money-free at this layer (billing lands elsewhere), so no money fields here.
type Project struct {
	ID               string         `json:"id,omitempty"`
	Name             string         `json:"name"`
	Status           string         `json:"status"`
	Data             any            `json:"data,omitempty"`
	Owner            string         `json:"owner,omitempty"` // deprecated but still serialized
	Memberships      []Membership   `json:"memberships"`
	OrganizationID   string         `json:"organizationId"`
	BillingProfileID string         `json:"billingProfileId,omitempty"`
	CustomInfo       map[string]any `json:"customInfo,omitempty"`
	Services         []any          `json:"services"`
	// PublicNetworkIds is the admin-managed external-network allow-list: nil/absent = ALL
	// public networks allowed (the default); non-nil = only these public network ids
	// (empty = none).
	PublicNetworkIds []string `json:"publicNetworkIds,omitempty"`
	// PublicNetworksVisible controls whether the client may CHOOSE the external network for a
	// public NIC. false (the default, incl. absent) = the client sees no picker
	// and the server auto-selects an allowed external network on the user's behalf; true = the
	// client picks explicitly.
	PublicNetworksVisible bool `json:"publicNetworksVisible"`
	// GpuCapacityVisible controls whether the client dashboard shows the region's cluster GPU
	// capacity (available/total per model, from the provider gpu-info read). false (the default, incl. absent) =
	// hidden; the client still sees its own GPU quota/usage regardless.
	GpuCapacityVisible bool `json:"gpuCapacityVisible"`
	// ProvisionFailures holds, per provider id, a provisioning attempt that failed and is still to retry, and on a project
	// that is being deleted why its data there is not gone yet. It stays on the stored doc; MarshalJSON leaves it out of
	// API answers to members.
	ProvisionFailures map[string]ProvisionFailure `json:"provisionFailures,omitempty"`
	// RegistryEmptied holds, per container registry, the last repository that the running deletion is done with: the next
	// sweep goes on behind it. Internal.
	RegistryEmptied map[string]string `json:"registryEmptied,omitempty"`
	// RegistryPushesUntil is until when a push into the project's container registry can still end, by the rights to push
	// given so far (notePushRight). Its deletion waits for that. Nil: none was given, or an older version gave it. Internal.
	RegistryPushesUntil *time.Time `json:"registryPushesUntil,omitempty"`
	// Quota is the admin-managed per-project quota config (stored JSON; enforced at the
	// ProxCloud cloud gate, never pushed to the provider). Shape: {"gpu": {"<model>": n, "*": n}}.
	Quota map[string]any `json:"quota,omitempty"`
	// FunctionQuota is the project's own function quota {functions, vcpus, ramMb} (an absent key falls back to the
	// provider's, then the built-in default). A field of its own and never a key of Quota: any key there other than
	// the sandbox ones makes Quota a Proxmox quota, in which an absent key is unlimited. Written by the operator
	// alone (admin/projectquota.go) and never by a save of the project; MarshalJSON leaves it out of API answers to
	// members, who read it with its usage (GET /project/{id}/quota-usage).
	FunctionQuota          map[string]any `json:"functionQuota,omitempty"`
	ScheduledForDeletionAt *time.Time     `json:"scheduledForDeletionAt,omitempty"`
	// DeletionRetry is internal. Once teardown has left resources, retries do not run final billing again.
	DeletionRetry *deletionRetry `json:"deletionRetry,omitempty"`
	// StatusBeforeDeletion is the status a cancelled deletion restores. DisabledByOperator marks a DISABLED an operator set,
	// which a billing resume must not lift. Both stay on the stored doc; MarshalJSON leaves them out of API answers.
	StatusBeforeDeletion string `json:"statusBeforeDeletion,omitempty"`
	DisabledByOperator   bool   `json:"disabledByOperator,omitempty"`
	// Internal only: a transfer back must not revive a previous owner's app grants.
	VaultTransferID string `json:"vaultTransferId,omitempty"`
	// BillingStoppedAt is when the project last left ENABLED (a disable, a billing suspension, a scheduled
	// deletion): the moment rating stops. Stamped by the status writes (Repo.SaveIfStatus, the operator's status
	// write) and read by the charge job, which bills what the project ran up to it and nothing after. It is not
	// cleared on enable: a value older than the last charge counts nothing. It stays on the stored doc;
	// MarshalJSON leaves it out of API answers.
	BillingStoppedAt *time.Time `json:"billingStoppedAt,omitempty"`
	// BillingStoppedPayer is the profile that paid for the project at BillingStoppedAt. The database sets it with each stop, one
	// that an older version writes too (EnsureStopPayer). Empty when it is not known. Internal.
	BillingStoppedPayer string `json:"billingStoppedPayer,omitempty"`
	// BillingPayerSince is when the profile that pays for the project began to: the time of its last move to another payer
	// (billingjob settleMove). That profile is charged for nothing before it, a stop included. Absent on a project that never
	// moved, or moved on an older version. Internal, as BillingStoppedAt.
	BillingPayerSince *time.Time `json:"billingPayerSince,omitempty"`
	CreatedAt         *time.Time `json:"createdAt,omitempty"`
	UpdatedAt         *time.Time `json:"updatedAt,omitempty"`
}

// DeletionWait is what the deletion of a project waits for, with nothing wrong, and until when.
type DeletionWait struct {
	Reason  string    `json:"reason"` // REGISTRY_UPLOADS
	Message string    `json:"message"`
	Until   time.Time `json:"until"`
}

// DeletionWait is nil for a project that is not being deleted, or whose deletion waits for no upload.
func (p *Project) DeletionWait() *DeletionWait {
	if p.Status != StatusDeleteInProgress || p.RegistryPushesUntil == nil || !time.Now().Before(*p.RegistryPushesUntil) {
		return nil
	}
	return &DeletionWait{Reason: "REGISTRY_UPLOADS", Until: *p.RegistryPushesUntil,
		Message: "Waits for images that may still be being uploaded to the container registry: up to half an hour."}
}

// ProvisionFailure is one provider's failed attempt to provision the project.
type ProvisionFailure struct {
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// MarshalJSON serializes Project with NULL fields OMITTED (data, billingProfileId,
// scheduledForDeletionAt when unset), while non-null EMPTY collections are KEPT —
// customInfo:{}, services:[], memberships:[] are always present (omit null, not
// empty).
func (p Project) MarshalJSON() ([]byte, error) {
	ci := p.CustomInfo
	if ci == nil {
		ci = map[string]any{}
	}
	ms := p.Memberships
	if ms == nil {
		ms = []Membership{}
	}
	svc := p.Services
	if svc == nil {
		svc = []any{}
	}
	return json.Marshal(struct {
		ID                     string         `json:"id,omitempty"`
		Name                   string         `json:"name"`
		Status                 string         `json:"status"`
		Data                   any            `json:"data,omitempty"`
		Owner                  string         `json:"owner,omitempty"`
		Memberships            []Membership   `json:"memberships"`
		OrganizationID         string         `json:"organizationId"`
		BillingProfileID       string         `json:"billingProfileId,omitempty"`
		CustomInfo             map[string]any `json:"customInfo"`
		Services               []any          `json:"services"`
		PublicNetworkIds       []string       `json:"publicNetworkIds,omitempty"`
		PublicNetworksVisible  bool           `json:"publicNetworksVisible"`
		Quota                  map[string]any `json:"quota,omitempty"`
		ScheduledForDeletionAt *time.Time     `json:"scheduledForDeletionAt,omitempty"`
		DeletionWait           *DeletionWait  `json:"deletionWait,omitempty"`
		CreatedAt              *time.Time     `json:"createdAt,omitempty"`
		UpdatedAt              *time.Time     `json:"updatedAt,omitempty"`
	}{
		ID: p.ID, Name: p.Name, Status: p.Status, Data: p.Data, Owner: p.Owner,
		Memberships: ms, OrganizationID: p.OrganizationID, BillingProfileID: p.BillingProfileID,
		CustomInfo: ci, Services: svc, PublicNetworkIds: p.PublicNetworkIds,
		PublicNetworksVisible: p.PublicNetworksVisible, Quota: p.Quota,
		ScheduledForDeletionAt: p.ScheduledForDeletionAt, DeletionWait: p.DeletionWait(),
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	})
}

// OwnerSub is who owns the project: the stored `owner` while that user holds OWNER, else the first OWNER membership,
// else the stored `owner`, member or not. That field is the creator, written once at create: no membership change updates
// it, so the fallback can name somebody who is no longer a member. The caller decides whether that counts: answerProject
// leaves such an owner out, the operator side keeps it.
func (p *Project) OwnerSub() string {
	if p.Owner != "" && p.IsUserOwner(p.Owner) {
		return p.Owner
	}
	for _, m := range p.Memberships {
		if m.Role == RoleOwner && m.Sub != "" {
			return m.Sub
		}
	}
	return p.Owner
}

// IsUserOwner reports whether sub is a member with the OWNER role.
func (p *Project) IsUserOwner(sub string) bool {
	for _, m := range p.Memberships {
		if m.Sub == sub && m.Role == RoleOwner {
			return true
		}
	}
	return false
}

// memberRole is the project role of sub, "" for somebody who is no member.
func (p *Project) memberRole(sub string) string {
	for _, m := range p.Memberships {
		if m.Sub == sub {
			return m.Role
		}
	}
	return ""
}

// IsMember reports whether sub is in the memberships (any role).
func (p *Project) IsMember(sub string) bool {
	for _, m := range p.Memberships {
		if m.Sub == sub {
			return true
		}
	}
	return false
}

// IsDisabled / IsEnabled are the status helpers.
func (p *Project) IsDisabled() bool { return p.Status == StatusDisabled }
func (p *Project) IsEnabled() bool  { return p.Status == StatusEnabled }

// HasServices reports whether the project has any attached external services
// (non-nil and non-empty).
func (p *Project) HasServices() bool { return len(p.Services) > 0 }

// ServiceIDs returns the serviceId of each attached ProjectExternalService (the link to
// ExternalService.id). Services are embedded free-form (map[string]any, whether built in code or
// decoded from the store), so the id is read by key.
// Deleting reports a project scheduled for deletion, being torn down or already torn down.
func (p *Project) Deleting() bool {
	return p.Status == StatusScheduledForDeletion || p.Status == StatusDeleteInProgress || p.Status == StatusDeleted
}

func (p *Project) ServiceIDs() []string {
	out := make([]string, 0, len(p.Services))
	for _, svc := range p.Services {
		if t, ok := svc.(map[string]any); ok {
			if id, _ := t["serviceId"].(string); id != "" {
				out = append(out, id)
			}
		}
	}
	return out
}

// svcField reads a string field from one embedded ProjectExternalService element (a free-form
// map[string]any, like ServiceIDs).
func svcField(svc any, key string) string {
	if t, ok := svc.(map[string]any); ok {
		s, _ := t[key].(string)
		return s
	}
	return ""
}

// ServiceProvider returns the provider kind stamped on the binding for the given service
// ("proxmox", "ceph-s3", "kamaji", "dbaas"), or "" when the project is not bound to it.
func (p *Project) ServiceProvider(serviceID string) string {
	for _, svc := range p.Services {
		if svcField(svc, "serviceId") == serviceID {
			return svcField(svc, "provider")
		}
	}
	return ""
}

// ServiceRegion returns the region the project is provisioned in for the given service.
func (p *Project) ServiceRegion(serviceID string) string {
	for _, svc := range p.Services {
		if svcField(svc, "serviceId") == serviceID {
			return svcField(svc, "region")
		}
	}
	return ""
}

// ServicePool is the persisted PVE pool of a proxmox service binding (bootstrap stamps it;
// teardown prefers it over re-deriving — the RGWUIDFor discipline).
func (p *Project) ServicePool(serviceID string) string {
	for _, svc := range p.Services {
		if svcField(svc, "serviceId") == serviceID {
			return svcField(svc, "pool")
		}
	}
	return ""
}

// StoreUser is the project's user on an object store: the one its binding was made with, which a later change of the
// provider's uidPrefix does not rename. Derived only for a binding that holds none.
func (p *Project) StoreUser(es *externalservice.ExternalService) string {
	for _, svc := range p.Services {
		if svcField(svc, "serviceId") == es.ID {
			return cmp.Or(svcField(svc, "rgwUid"), es.RGWUIDFor(p.ID))
		}
	}
	return es.RGWUIDFor(p.ID)
}

// HasService reports whether the project is attached to the given external service id.
func (p *Project) HasService(serviceID string) bool {
	for _, id := range p.ServiceIDs() {
		if id == serviceID {
			return true
		}
	}
	return false
}
