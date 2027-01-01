// Package runners owns the lifecycle of one-job GitHub Actions VMs. Nothing in
// this package grants access to a project, a GitHub App or a Proxmox guest.
package runners

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

const (
	VMGroup     = pve.RunnerVMPool
	Active      = "ACTIVE"
	Draining    = "DRAINING"
	Paused      = "PAUSED"
	Blocked     = "BLOCKED"
	Starting    = "STARTING"
	Idle        = "IDLE"
	Busy        = "BUSY"
	Removing    = "REMOVING"
	Gone        = "GONE"
	IdleLife    = 4 * time.Hour
	Grace       = 30 * time.Minute
	BootWait    = 5 * time.Minute
	SurplusWait = 5 * time.Minute
	StandbyWait = 5 * time.Minute // without room at the site before standby stops

	// MaxJobMinutes is the longest job a new plan may ask for. Validate keeps the older bound of five days, so that a pool
	// stored with more can still drain, resume and be deleted.
	MaxJobMinutes = 24 * 60

	// Address modes of a project network. S4 is measured for each of them.
	NetworkDHCP   = "project-dhcp"
	NetworkStatic = "project-static"

	degradedBoots = 3 // boot failures in a row
)

var (
	ErrInvalid  = errors.New("invalid runner pool configuration")
	ErrBlocked  = errors.New("runner access or placement is not verified")
	ErrConflict = errors.New("runner lifecycle conflict")
	ErrNotFound = errors.New("runner pool not found")
	label       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
)

// refusal is ErrBlocked or ErrVMPending with the name of the failed check, for the server log. An API answer never
// carries it.
type refusal struct {
	kind  error
	check string
	short Shortage
}

func (r *refusal) Error() string { return r.kind.Error() + ": " + r.check }
func (r *refusal) Unwrap() error { return r.kind }

// Refused is ErrBlocked with the name of the failed check.
func Refused(check string, cause error) error {
	return &refusal{kind: ErrBlocked, check: named(check, cause)}
}

// Shortage is why the site starts no more VMs for a pool, in the words that the customer may see. Empty means none.
type Shortage string

const (
	ShortNode    Shortage = "node"    // no node has the CPU or memory
	ShortStorage Shortage = "storage" // the runner store has no free space
	ShortAddress Shortage = "address" // the subnet has too few free static addresses
	ShortSite    Shortage = "site"    // the site's runner limit is reached, or it takes no new work
)

// Short is Refused for want of room.
func Short(why Shortage, check string, cause error) error {
	return &refusal{kind: ErrBlocked, check: named(check, cause), short: why}
}

// ShortageOf is the want of room that err reports, "" for any other error.
func ShortageOf(err error) Shortage {
	var r *refusal
	if errors.As(err, &r) {
		return r.short
	}
	return ""
}

// Held is ErrVMPending with the name of the check that is not proven yet.
func Held(check string, cause error) error {
	return &refusal{kind: ErrVMPending, check: named(check, cause)}
}

// named adds to check only what is known to hold no secret: the check that cause names itself, or an HTTP status. The
// text of an upstream error can repeat a request field or what a proxy wrote, so it never gets here.
func named(check string, cause error) string {
	var r *refusal
	var vm *pve.RunnerCheckError
	var api *pve.APIError
	var github *githubapp.StatusError
	switch {
	case errors.As(cause, &r):
		return check + ": " + r.check
	case errors.As(cause, &vm):
		return check + ": " + vm.Check
	case errors.As(cause, &api):
		return fmt.Sprintf("%s: Proxmox HTTP %d", check, api.Status)
	case errors.As(cause, &github):
		return fmt.Sprintf("%s: GitHub HTTP %d", check, github.Status)
	case errors.Is(cause, context.DeadlineExceeded):
		return check + ": timed out"
	}
	return check
}

// Reason is what the log may say of a refusal, "" for any other error.
func Reason(err error) string {
	var r *refusal
	switch {
	case errors.As(err, &r):
		return r.Error()
	case errors.Is(err, ErrBlocked):
		return ErrBlocked.Error()
	}
	return ""
}

// Config contains only tenant choices. IDs of installations, groups, scale sets
// and VMs never come from the browser.
type Config struct {
	Name           string `json:"name"`
	Organization   string `json:"organization"`
	Group          string `json:"group"`
	ServiceID      string `json:"serviceId"`
	FlavorID       string `json:"flavorId"`
	MinIdle        int    `json:"minIdle"`
	Max            int    `json:"max"`
	LongestMinutes int    `json:"longestMinutes"`
	// NetworkID is a network of the project whose servers the jobs may reach. Empty, the default, is the site's
	// isolated runner network. The pool holds the network against removal for as long as it names it.
	NetworkID string `json:"networkId,omitempty"`
}

func DefaultConfig() Config { return Config{Group: "Default", MinIdle: 1, LongestMinutes: 360} }

func (c Config) Validate() error {
	if !label.MatchString(c.Name) || !label.MatchString(c.Organization) || strings.Contains(c.Organization, "_") || len(c.Organization) > 39 || strings.HasSuffix(c.Organization, "-") ||
		strings.TrimSpace(c.Group) != c.Group || len(c.Group) == 0 || len(c.Group) > 100 || strings.ContainsAny(c.Group, "\n\r\x00") || c.ServiceID == "" || c.FlavorID == "" || c.MinIdle < 0 || c.MinIdle > c.Max || c.Max > 1000 || c.Max < 1 || c.LongestMinutes < 1 || c.LongestMinutes > 5*24*60 || len(c.NetworkID) > 128 {
		return ErrInvalid
	}
	return nil
}

// Binding is supplied by the site's runners-purpose resolver. The proof must
// name this project's organization and the effective (including inherited)
// private group policy. A builds installation or repository read isn't proof.
type Binding struct {
	ProjectID      string    `json:"projectId"`
	Organization   string    `json:"organization"`
	Group          string    `json:"group"`
	InstallationID int64     `json:"installationId"`
	GroupID        int64     `json:"groupId"`
	AdminVerified  bool      `json:"adminVerified"`
	PrivateOnly    bool      `json:"privateOnly"`
	CheckedAt      time.Time `json:"checkedAt"`
	GrantRevision  string    `json:"grantRevision,omitempty"`
}

func (b Binding) valid(project string, c Config, now time.Time) bool {
	return project != "" && b.ProjectID == project && strings.EqualFold(c.Organization, b.Organization) && c.Group == b.Group && b.InstallationID > 0 && b.GroupID > 0 && b.AdminVerified && b.PrivateOnly && !b.CheckedAt.IsZero() && !now.Before(b.CheckedAt) && now.Sub(b.CheckedAt) < 5*time.Minute
}

// refreshedBy accepts a new observation, never a new identity or authority.
func (b Binding) refreshedBy(fresh Binding, project string, c Config, now time.Time) bool {
	b.CheckedAt = fresh.CheckedAt
	return b == fresh && fresh.GrantRevision != "" && fresh.valid(project, c, now)
}

// sameInstallation ignores when and by which connection the installation was proven.
func (b Binding) sameInstallation(o Binding) bool {
	b.CheckedAt, b.GrantRevision = o.CheckedAt, o.GrantRevision
	return b == o
}

type Size struct {
	VCPUs   int `json:"vcpus"`
	RAMMiB  int `json:"ramMb"`
	DiskGiB int `json:"diskGb"`
}

type Pool struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Config
	// NetworkMode is how NetworkID handed out addresses when it was chosen. VMs start only while that is so.
	NetworkMode        string      `json:"networkMode,omitempty"`
	Size               Size        `json:"size"`
	Binding            Binding     `json:"binding"`
	State              string      `json:"state"`
	Control            PoolControl `json:"control,omitempty"`
	ScaleSetID         int64       `json:"scaleSetId"`
	SetCreatePending   bool        `json:"setCreatePending,omitempty"`
	Stored             int64       `json:"stored"`
	Acknowledged       int64       `json:"acknowledged"`
	Assigned           int         `json:"assigned"`
	Running            int         `json:"running"`
	Observed           time.Time   `json:"observed"`
	Shortage           Shortage    `json:"shortage,omitempty"` // of the last pass that asked for room
	BootFailures       int         `json:"bootFailures,omitempty"`
	ReserveAfter       time.Time   `json:"reserveAfter,omitzero"`
	SurplusSince       time.Time   `json:"surplusSince,omitzero"`
	UnplacedSince      time.Time   `json:"unplacedSince,omitzero"` // no VM, and no room for one, since then
	DrainReason        DrainReason `json:"drainReason,omitempty"`
	InstallationLosses int         `json:"installationLosses,omitempty"` // confirmations in a row that the installation or the scale set is gone
}

func NewPool(id, project string, c Config, size Size, b Binding, limit int, now time.Time) (Pool, error) {
	if err := c.Validate(); err != nil {
		return Pool{}, err
	}
	if id == "" || c.Max > limit || !b.valid(project, c, now) || size.VCPUs < 1 || size.RAMMiB < 1 || size.DiskGiB < 1 || size.VCPUs > 1024 || size.RAMMiB > 1<<24 || size.DiskGiB > 1<<20 {
		return Pool{}, ErrBlocked
	}
	return Pool{ID: id, ProjectID: project, Config: c, Size: size, Binding: b, State: Paused}, nil
}

// Activate also gates each reservation. Reconnecting a paused pool cannot
// silently substitute an installation or a different group of the same name.
func (p *Pool) Activate(b Binding, limit int, now time.Time) error {
	if p.State != Paused && p.State != Active && p.State != Blocked {
		return ErrConflict
	}
	if p.Validate() != nil || p.Max > limit || !b.valid(p.ProjectID, p.Config, now) || b.InstallationID != p.Binding.InstallationID || b.GroupID != p.Binding.GroupID {
		return ErrBlocked
	}
	p.Binding = b
	p.State = Active
	p.UnplacedSince = time.Time{}
	return nil
}

func (p *Pool) Drain(live int) {
	p.SurplusSince = time.Time{}
	if live == 0 && (p.State == Paused || p.ScaleSetID == 0) {
		p.State = Paused
		return
	}
	// A set can still have terminal job deliveries after the last VM is gone.
	p.State = Draining
}

func (p *Pool) finishDrain(live int) error {
	if p.State != Draining || live != 0 || p.Stored != p.Acknowledged {
		return ErrConflict
	}
	p.State = Paused
	return nil
}

// ReplaceSet requires a quiescent pool. Message numbers belong to a scale
// set, not its listener session, and can start over at the same value.
func (p *Pool) ReplaceSet(set int64, live int) error {
	if p.State != Paused || p.SetCreatePending || set <= 0 || live != 0 || p.Stored != p.Acknowledged {
		return ErrConflict
	}
	if set != p.ScaleSetID {
		p.forgetSet()
		p.ScaleSetID = set
	}
	return nil
}

func (p *Pool) forgetSet() {
	p.ScaleSetID, p.Stored, p.Acknowledged = 0, 0, 0
	p.Assigned, p.Running, p.Observed = 0, 0, time.Time{}
}

func (p Pool) Want(effective int) int {
	if p.State != Active || p.ScaleSetID <= 0 || p.Assigned < 0 || p.Validate() != nil {
		return 0
	}
	// Clamp before adding, even for a corrupt or unexpectedly large statistic.
	return max(0, min(effective, p.Max, min(p.Assigned, p.Max)+p.MinIdle))
}

func (p Pool) Waiting() int { return max(0, p.Assigned-p.Running) }

// Live includes starting and removing VMs; a missing node is not proof of
// deletion. Only the controller's confirmed release gives a slot back.
func Live(vms []VM) int {
	n := 0
	for _, v := range vms {
		if v.State != Gone {
			n++
		}
	}
	return n
}

type VM struct {
	ID               string               `json:"id"`
	PoolID           string               `json:"poolId"`
	Placement        Placement            `json:"placement"`
	State            string               `json:"state"`
	BuildName        string               `json:"buildName"`
	RunnerName       string               `json:"runnerName"`
	VMID             int                  `json:"vmid"`
	UUID             string               `json:"uuid"`
	Cluster          string               `json:"cluster,omitempty"`          // Proxmox cluster root identity, pinned before clone
	ProviderRevision string               `json:"providerRevision,omitempty"` // immutable encrypted provider-generation stamp from clone intent
	CloneAt          time.Time            `json:"cloneAt,omitzero"`           // of the clone intent
	CloneTask        pve.UPID             `json:"cloneTask,omitempty"`
	StopTask         pve.UPID             `json:"stopTask,omitempty"`
	DeleteTask       pve.UPID             `json:"deleteTask,omitempty"`
	Prepared         bool                 `json:"prepared,omitempty"`     // stopped and detached, not online or authorized to boot
	Runtime          string               `json:"runtime,omitempty"`      // irreversible boot/JIT intents, never includes a credential
	RemoveIntent     bool                 `json:"removeIntent,omitempty"` // GitHub was, or was about to be, asked to remove this runner ID
	Attachment       pve.RunnerAttachment `json:"attachment,omitzero"`
	RunnerID         int64                `json:"runnerId"`
	ScaleSetID       int64                `json:"scaleSetId,omitempty"` // immutable set that owns this slot, including after cleanup
	BootAt           time.Time            `json:"bootAt,omitzero"`
	RetireReason     string               `json:"retireReason,omitempty"`
	HandoffAt        time.Time            `json:"handoffAt,omitzero"` // persisted intent, not execution time
	ReservedAt       time.Time            `json:"reservedAt"`
	Deadline         time.Time            `json:"deadline"`
	Job              *Job                 `json:"job,omitempty"`
}

// Reserve is called under the site admission and pool locks, with a fresh
// policy verdict and the count INCLUDING all earlier reservations in this pass.
func (p Pool) Reserve(id string, live, effective int, now time.Time) (VM, error) {
	if id == "" || live < 0 || now.Before(p.ReserveAfter) || live >= p.Want(effective) || !p.Binding.valid(p.ProjectID, p.Config, now) {
		return VM{}, ErrBlocked
	}
	return VM{ID: id, PoolID: p.ID, State: Starting, ScaleSetID: p.ScaleSetID, BuildName: pve.NewBuildName(), RunnerName: "pc-runner-" + id, ReservedAt: now, Deadline: now.Add(IdleLife + time.Hour + p.jobLife())}, nil
}

func (p *Pool) noteBootFailure(now time.Time) {
	p.BootFailures++
	if p.BootFailures >= degradedBoots {
		p.ReserveAfter = now.Add(min(5*time.Minute, ControllerInterval<<min(p.BootFailures-2, 6)))
	}
}

func (p *Pool) noteBootReady() {
	p.BootFailures = 0
	p.ReserveAfter = time.Time{}
}

func (p Pool) jobLife() time.Duration { return time.Duration(p.LongestMinutes)*time.Minute + Grace }

// RecordClone is replay-safe for the same clone generation only. A VMID is
// reusable and must not by itself identify a guest to destroy.
func (v *VM) RecordClone(id int, uuid string) error {
	if v.State != Starting || id <= 0 || (v.UUID != "" && (v.VMID != id || v.UUID != uuid)) || (uuid != "" && v.VMID != 0 && v.VMID != id) {
		return ErrConflict
	}
	v.VMID = id
	v.UUID = uuid
	return nil
}

func (v *VM) Online(runnerID int64) error {
	if v.State != Starting || v.UUID == "" || v.VMID <= 0 || runnerID <= 0 {
		return ErrConflict
	}
	v.State = Idle
	v.RunnerID = runnerID
	return nil
}

// RetireIdle is only for a successful GitHub deregistration. A stale IDLE
// observation, a timeout, or a refusal to deregister must leave the VM alone.
func (v *VM) RetireIdle(removedRunnerID int64) error {
	if v.State != Idle || removedRunnerID <= 0 || v.RunnerID != removedRunnerID {
		return ErrConflict
	}
	v.State = Removing
	return nil
}

func (v *VM) ConfirmDeleted(id int, uuid string) error {
	if v.State != Removing || id <= 0 || id != v.VMID || uuid == "" || uuid != v.UUID {
		return ErrConflict
	}
	v.State = Gone
	return nil
}
