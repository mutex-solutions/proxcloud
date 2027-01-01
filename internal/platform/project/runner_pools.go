package project

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// RunnerGate supplies site admission after the handler verifies the bound GitHub
// group. It must require a ready linked image, isolated network and healthy
// site. No App material crosses here; its output cannot replace the binding.
// For resume and slot admission, poolID identifies the pool whose scale set to read.
type RunnerGate interface {
	ResolveRunner(ctx context.Context, projectID, poolID string, config runners.Config, binding runners.Binding) (runners.Admission, error)
}

func (h *Handler) SetRunnerGate(g RunnerGate) { h.runnerGate = g }

// ReserveRunner is the controller entry point, not an HTTP operation. Resolve
// capacity under the same placement lease as a server or Kubernetes worker.
// Re-read the project's usage gate under its quota lock, but do not ask for
// another server on top of the pool's existing maximum reservation.
func (h *Handler) ReserveRunner(ctx context.Context, projectID, poolID string) (runners.VM, error) {
	if !h.managedRunnersEnabled() || h.runnerGate == nil || h.sdnLock == nil || h.pveReservations == nil {
		return runners.VM{}, runners.Refused("runner controller is not running", nil)
	}
	db := h.cloud.DB()
	s := runners.NewStore(db)
	p, err := s.Get(ctx, projectID, poolID)
	if err != nil {
		return runners.VM{}, err
	}
	if p.State != runners.Active {
		return runners.VM{}, runners.ErrBlocked
	}
	work, release, err := h.placeLockRequest(ctx, p.ServiceID)
	if err != nil {
		return runners.VM{}, err
	}
	defer release()
	a, err := h.resolveRunner(work, projectID, poolID, p.Config)
	if err != nil {
		return runners.VM{}, err
	}
	var vm runners.VM
	err = db.WithTx(work, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(p.ServiceID, projectID)); err != nil {
			return err
		}
		var proj Project
		if ok, err := db.C("project").GetForUpdate(tc, projectID, &proj); err != nil || !ok || !proj.HasService(p.ServiceID) {
			return runners.ErrBlocked
		}
		if err := h.sandboxBillingGate(tc, &proj); err != nil {
			return err
		}
		if err := h.checkRunnerRevision(tc, &proj, a.Binding); err != nil {
			return err
		}
		var es externalservice.ExternalService
		if ok, err := db.C("externalService").GetForUpdate(tc, p.ServiceID, &es); err != nil || !ok || !es.IsProxmox() || es.IsDisabled() {
			return runners.ErrBlocked
		}
		if err := h.runnerReservation(tc, p); err != nil {
			return err
		}
		var err error
		vm, err = s.ReserveOne(tc, projectID, poolID, a)
		return err
	})
	if err != nil {
		return runners.VM{}, err
	}
	return vm, nil
}

func (h *Handler) runnerReservation(ctx context.Context, p runners.Pool) error {
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, p.ServiceID, "runner-pool-"+p.ID)
	if err != nil {
		return err
	}
	if row == nil || row.ProjectID != p.ProjectID || row.Type != cloud.TypeRunnerPool || pveUsageOf([]cloud.CloudResource{*row}, p.ServiceID) != runnerDemand(p) {
		return runners.ErrConflict
	}
	return nil
}

func (h *Handler) runnerRoutes(r chi.Router) {
	const base = "/project/{id}/runner-pools"
	r.Get(base, h.runnerAPI("list"))
	r.Post(base, h.runnerAPI("create"))
	r.Post(base+"/preview", h.runnerAPI("preview"))
	r.Get(base+"/{pool}", h.runnerAPI("get"))
	r.Put(base+"/{pool}", h.runnerAPI("edit"))
	r.Delete(base+"/{pool}", h.runnerAPI("delete"))
	for _, op := range []string{"drain", "resume"} {
		r.Post(base+"/{pool}/"+op, h.runnerAPI(op))
	}
	for _, op := range []string{"vms", "jobs"} {
		r.Get(base+"/{pool}/"+op, h.runnerAPI(op))
	}
}

// Even reads require manage: guest/read-only users have no runner access.
func (h *Handler) runnerAPI(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := h.principal(w, r)
		if !ok {
			return
		}
		project, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
		if !ok {
			return
		}
		result, err := h.runnerRequest(w, r, u, project, op)
		switch {
		case err == nil:
			if view, ok := result.(runnerView); ok && (op == "resume" || op == "delete") && view.Operation != "" {
				httpx.Accepted(w)
				return
			}
			httpx.OK(w, result)
		case errors.Is(err, runners.ErrInvalid):
			h.fail(w, httpx.BadRequest(err.Error()))
		case errors.Is(err, runners.ErrBlocked):
			// The check names nodes and site settings: for the operator's log, never for the answer.
			slog.WarnContext(r.Context(), "runner request refused", "op", op, "project", project.ID, "err", runners.Reason(err))
			httpx.Err(w, 503, 503, "Runner admission is unavailable. Check the private organization connection, site limits and runner image.")
		case errors.Is(err, runners.ErrNotFound):
			httpx.Err(w, 404, 404, "Runner pool not found")
		case errors.Is(err, runners.ErrConflict):
			h.fail(w, conflict("Runner pool changed, name is taken, or drain and cleanup have not finished"))
		default:
			h.fail(w, err)
		}
	}
}

type runnerView struct {
	runners.Config
	ID           string              `json:"id"`
	State        string              `json:"state"`
	Size         runners.Size        `json:"size"`
	RunsOn       string              `json:"runsOn"`
	Waiting      int                 `json:"assignedWaiting"`
	Operation    runners.PoolControl `json:"operation,omitempty"`
	DrainReason  runners.DrainReason `json:"drainReason,omitempty"`
	BootFailures int                 `json:"bootFailures,omitempty"`
	NetworkMode  string              `json:"networkMode,omitempty"`
	VMs          runners.VMCounts    `json:"vms"`
	Shortage     runners.Shortage    `json:"capacityReason,omitempty"`
}

func runnerSummary(p runners.Pool, vms runners.VMCounts) runnerView {
	short := p.Shortage
	if p.State != runners.Active {
		short = "" // it asks for no VMs
	} else if vms.Live() >= p.Max && !(short == runners.ShortAddress && vms.Starting > 0) {
		short = "max"
	}
	return runnerView{p.Config, p.ID, p.State, p.Size, "runs-on: " + p.Name, p.Waiting(), p.Control, p.DrainReason, p.BootFailures, p.NetworkMode, vms, short}
}

func runnerSummaries(ctx context.Context, s *runners.Store, pools ...runners.Pool) ([]runnerView, error) {
	vms, err := s.Counts(ctx, pools...)
	if err != nil {
		return nil, err
	}
	out := make([]runnerView, 0, len(pools))
	for _, p := range pools {
		out = append(out, runnerSummary(p, vms[p.ID]))
	}
	return out, nil
}

// RunnerJobView is the customer record, not the stored slot. Lifecycle
// timestamps describe queue events; never expose the private clock receipts.
type RunnerJobView struct {
	RunID     int64     `json:"runId"`
	JobID     string    `json:"jobId"`
	Start     time.Time `json:"start"`
	Finish    time.Time `json:"finish"`
	Completed bool      `json:"completed"`
	Lost      bool      `json:"lost"`
	Deadline  time.Time `json:"deadline"`
	// Absent below is unknown, never zero.
	Repository  string         `json:"repository,omitempty"`
	Result      string         `json:"result,omitempty"`
	WaitSeconds *int64         `json:"waitSeconds,omitempty"`
	IO          *runners.JobIO `json:"io,omitempty"`
}

func runnerJobSummary(p runners.Pool, v runners.VM, now time.Time) map[string]any {
	j := v.Job
	return map[string]any{
		"vmId": v.ID,
		"job": RunnerJobView{RunID: j.RunID, JobID: j.JobID, Start: j.Start, Finish: j.Finish,
			Completed: j.Completed, Lost: j.Lost, Deadline: j.Deadline, Repository: j.Repository, Result: j.Result, WaitSeconds: j.WaitSeconds, IO: j.IO},
		"provenMinutes": runners.ProvenJobMinutes(p, v, now),
	}
}

func runnerConfig(w http.ResponseWriter, r *http.Request) (runners.Config, error) {
	c := runners.DefaultConfig()
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 8<<10), &c, json.RejectUnknownMembers(true)); err != nil {
		return c, runners.ErrInvalid
	}
	if c.LongestMinutes > runners.MaxJobMinutes {
		return c, runners.ErrInvalid
	}
	return c, c.Validate()
}

func (h *Handler) runnerRequest(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, op string) (any, error) {
	ctx := r.Context()
	store := runners.NewStore(h.cloud.DB())
	id := chi.URLParam(r, "pool")
	if op == "list" {
		pools, err := store.List(ctx, proj.ID)
		if err != nil {
			return nil, err
		}
		return runnerSummaries(ctx, store, pools...)
	}
	var old runners.Pool
	var err error
	if id != "" {
		old, err = store.Get(ctx, proj.ID, id)
		if err != nil {
			return nil, err
		}
	}
	switch op {
	case "get":
		views, err := runnerSummaries(ctx, store, old)
		if err != nil {
			return nil, err
		}
		return views[0], nil
	case "vms", "jobs":
		vms, err := store.VMs(ctx, proj.ID, id, op == "jobs")
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		now := time.Now().UTC()
		for _, v := range vms {
			if op == "vms" && v.State != runners.Gone {
				out = append(out, map[string]any{"id": v.ID, "state": v.State, "reservedAt": v.ReservedAt, "deadline": v.Deadline})
			}
			if op == "jobs" && v.Job != nil {
				out = append(out, runnerJobSummary(old, v, now))
			}
		}
		return out, nil
	case "drain", "delete":
		if op == "delete" && old.ScaleSetID != 0 && !h.managedRunnersEnabled() {
			return nil, runners.Refused("runner controller is not running", nil)
		}
		return h.runnerWrite(ctx, store, u, proj, op, old, old, nil, runners.Admission{})
	}
	c := old.Config
	if op != "resume" {
		c, err = runnerConfig(w, r)
		if err != nil {
			return nil, err
		}
	}
	if op == "edit" && (c.Name != old.Name || c.Organization != old.Organization || c.Group != old.Group || c.ServiceID != old.ServiceID) {
		return nil, runners.ErrInvalid
	}
	if !proj.HasService(c.ServiceID) {
		return nil, errNotAttached(c.ServiceID)
	}
	if err := h.sandboxBillingGate(ctx, proj); err != nil {
		return nil, err
	}
	es, err := h.esSvc.Get(ctx, c.ServiceID)
	if err != nil || es == nil || !es.IsProxmox() || es.IsDisabled() {
		return nil, runners.Refused("provider is missing or disabled", err)
	}
	fl, ferr := h.pveFlavorOf(ctx, c.FlavorID)
	if ferr != nil {
		return nil, ferr
	}
	if fl.GPUCount != 0 || fl.DiskGb <= 0 {
		return nil, runners.ErrInvalid
	}
	size := runners.Size{VCPUs: fl.VCPUs, RAMMiB: fl.RAMMb, DiskGiB: fl.DiskGb}
	if c.NetworkID != "" {
		if c.NetworkID, err = h.runnerNetworkOf(ctx, proj.ID, c.ServiceID, c.NetworkID); err != nil {
			return nil, err
		}
	}
	if op == "preview" {
		p := runners.Pool{Config: c, Size: size}
		d := runnerDemand(p)
		if err := h.enforcePVEQuota(ctx, proj, es, d); err != nil {
			return nil, err
		}
		return map[string]any{"runsOn": "runs-on: " + c.Name, "quota": d.byKey(), "standby": c.MinIdle, "jobDeadlineMinutes": c.LongestMinutes + 30, "admissionConfigured": h.managedRunnersEnabled() && h.runnerLinks.offers(proj.ID) && len(h.RunnerSites()) > 0 && h.pveReservations != nil && h.sdnLock != nil}, nil
	}
	if !h.managedRunnersEnabled() || h.runnerGate == nil || h.pveReservations == nil || h.sdnLock == nil {
		return nil, runners.Refused("runner controller is not running", nil)
	}
	setOwner := ""
	if op == "resume" {
		setOwner = id
	}
	a, err := h.resolveRunner(ctx, proj.ID, setOwner, c)
	if err != nil || !a.VMQualified || a.SiteLimit < 1 {
		return nil, runners.Refused("admission", err)
	}
	if id == "" {
		id = pgdoc.NewID()
	}
	p, err := runners.NewPool(id, proj.ID, c, size, a.Binding, a.PoolLimit, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if err := a.Candidate.Check(p); err != nil {
		return nil, err
	}
	if c.NetworkID != "" {
		// The lock every network removal takes, held until the pool that names the network is stored.
		var unlock func()
		if ctx, unlock, err = h.lockSDN(ctx, ctx, SDNRequestWait); err != nil {
			return nil, err
		}
		defer unlock()
		if p.NetworkMode, err = h.chooseRunnerNetwork(ctx, proj.ID, c, old); err != nil {
			return nil, err
		}
	}
	return h.runnerWrite(ctx, store, u, proj, op, old, p, es, a)
}

func runnerDemand(p runners.Pool) pveQuotaDemand {
	return pveQuotaDemand{Servers: p.Max, VCPUs: p.Max * p.Size.VCPUs, RAMMb: p.Max * p.Size.RAMMiB, DiskGb: p.Max * p.Size.DiskGiB}
}

// settleRunnerPools runs before the project cascade. Commit every drain even
// if one pool still needs its listener or VM worker. A subsequent pass can
// then remove the local pool and quota row together.
func (h *Handler) settleRunnerPools(ctx context.Context, project string) error {
	db := h.cloud.DB()
	s := runners.NewStore(db)
	pools, err := s.List(ctx, project)
	if err != nil || len(pools) == 0 {
		return err
	}
	if err := s.Ensure(ctx); err != nil {
		return err
	}
	if err := h.cloud.Ensure(ctx); err != nil {
		return err
	}
	var pending bool
	for _, p := range pools {
		err = db.WithTx(ctx, func(tc context.Context) error {
			if err := db.LockXact(tc, pveQuotaLock(p.ServiceID, project)); err != nil {
				return err
			}
			current, err := s.Change(tc, project, p.ID, func(current *runners.Pool, n int) error {
				if current.SetCreatePending {
					return nil // ambiguous remote create: keep the reservation and block project deletion
				}
				return current.RequestDelete(n, true)
			})
			if err != nil {
				return err
			}
			if current.State != runners.Paused || current.ScaleSetID != 0 || current.SetCreatePending || current.Stored != current.Acknowledged {
				pending = true
				return nil
			}
			if err := s.Delete(tc, project, p.ID); err != nil {
				return err
			}
			_, err = h.cloud.EndRows(tc, pgdoc.M{"projectId": project, "serviceId": p.ServiceID, "type": cloud.TypeRunnerPool, "externalId": "runner-pool-" + p.ID}, time.Now().UTC())
			return err
		})
		if err != nil {
			return err
		}
	}
	if pending {
		return fmt.Errorf("runner pools still draining or awaiting scale set removal; %w", errTeardownWaits)
	}
	return nil
}

func runnerRow(p runners.Pool, now time.Time) *cloud.CloudResource {
	data := map[string]any{"name": p.Name, "minIdle": p.MinIdle}
	for k, v := range runnerDemand(p).byKey() {
		data[k] = v
	}
	return &cloud.CloudResource{ProjectID: p.ProjectID, ServiceID: p.ServiceID, Type: cloud.TypeRunnerPool, ExternalID: "runner-pool-" + p.ID, Data: data, CreatedAt: &now, UpdatedAt: &now}
}

func runnerChange(current *runners.Pool, live int, op string, old, next runners.Pool, a runners.Admission, _ time.Time) error {
	if op == "drain" {
		if current.SetCreatePending {
			return runners.ErrConflict
		}
		if current.Control == runners.ResumePool {
			current.Control = ""
		}
		current.Drain(live)
		return nil
	}
	if current.Config != old.Config || current.Size != old.Size || current.State != runners.Paused || current.SetCreatePending || live != 0 || current.Stored != current.Acknowledged {
		return runners.ErrConflict
	}
	if current.Binding.InstallationID != a.Binding.InstallationID || current.Binding.GroupID != a.Binding.GroupID || current.Binding.GrantRevision != a.Binding.GrantRevision || !a.VMQualified {
		return runners.ErrBlocked
	}
	if op == "edit" {
		if current.Control != "" {
			return runners.ErrConflict
		}
		// The scale set, its cursor and the grant stay.
		current.Config, current.Size, current.NetworkMode = next.Config, next.Size, next.NetworkMode
		return nil
	}
	if op != "resume" || next.Size != current.Size || a.Effective < 1 || a.ScaleSetID != current.ScaleSetID {
		return runners.ErrBlocked
	}
	return current.RequestResume(live)
}

// Pool maximum, quota row and audit either all commit or all roll back. A
// drain/delete needs no live GitHub connection and cannot discard live VMs.
func (h *Handler) runnerWrite(ctx context.Context, s *runners.Store, u *user.User, proj *Project, op string, old, p runners.Pool, es *externalservice.ExternalService, a runners.Admission) (runnerView, error) {
	db := h.cloud.DB()
	var out runnerView
	if err := s.Ensure(ctx); err != nil {
		return out, err
	}
	if err := h.cloud.Ensure(ctx); err != nil {
		return out, err
	}
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		return out, err
	}
	if op == "create" || op == "edit" {
		// Prime the same usage tables read inside the quota transaction on new sites.
		if _, err := h.pveQuotaUsage(ctx, proj.ID, p.ServiceID); err != nil {
			return out, errQuotaUsageUnavailable()
		}
	}
	err := db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(p.ServiceID, proj.ID)); err != nil {
			return err
		}
		var fresh Project
		ok, err := db.C("project").GetForUpdate(tc, proj.ID, &fresh)
		if err != nil {
			return err
		}
		if !ok {
			return runners.ErrNotFound
		}
		if err := h.policy.RequireProjectPermission(tc, u.Sub, &fresh, rbac.ProjectCloudResourceManage); err != nil {
			return err
		}
		if es != nil {
			if err := h.checkRunnerRevision(tc, &fresh, a.Binding); err != nil {
				return err
			}
			if !fresh.HasService(p.ServiceID) || fresh.Status != StatusEnabled {
				return runners.ErrBlocked
			}
			if err := h.sandboxBillingGate(tc, &fresh); err != nil {
				return err
			}
			var current externalservice.ExternalService
			if ok, err := db.C("externalService").GetForUpdate(tc, es.ID, &current); err != nil || !ok || !current.IsProxmox() || current.IsDisabled() {
				return runners.ErrBlocked
			}
			es = &current // use today's quota, not the snapshot from before the GitHub check
		}
		now := time.Now().UTC()
		row := runnerRow(p, now)
		action := audit.ActionUpdate
		if op == "edit" || op == "resume" {
			if err := h.runnerReservation(tc, old); err != nil {
				return err
			}
		}
		if op == "create" || op == "edit" {
			if err := h.enforcePVEQuota(tc, &fresh, es, pveMissing(runnerDemand(p), runnerDemand(old))); err != nil {
				return err
			}
		}
		switch op {
		case "create":
			action = audit.ActionCreate
			err = s.Create(tc, p)
		case "delete":
			if p.ScaleSetID != 0 {
				p, err = s.Change(tc, proj.ID, p.ID, func(current *runners.Pool, live int) error {
					if current.ScaleSetID != old.ScaleSetID || current.Config != old.Config {
						return runners.ErrConflict
					}
					return current.RequestDelete(live, false)
				})
			} else {
				action = audit.ActionDelete
				err = s.Delete(tc, proj.ID, p.ID)
			}
		default:
			p, err = s.Change(tc, proj.ID, p.ID, func(current *runners.Pool, live int) error { return runnerChange(current, live, op, old, p, a, now) })
		}
		if err != nil {
			return err
		}
		if op == "delete" && action == audit.ActionDelete {
			row, err = h.cloud.FindByServiceIDAndExternalID(tc, p.ServiceID, row.ExternalID)
			if err != nil {
				return err
			}
			if row == nil || row.Type != cloud.TypeRunnerPool || row.ProjectID != proj.ID {
				return runners.ErrConflict
			}
			if err = h.cloud.DeleteAndArchive(tc, row, now); err != nil {
				return err
			}
		} else if op == "create" || op == "edit" {
			row, err = h.cloud.UpsertOwn(tc, row, nil)
			if err != nil {
				return err
			}
		}
		views, err := runnerSummaries(tc, s, p)
		if err != nil {
			return err
		}
		out = views[0]
		return h.audit.Log(tc, newCloudResourceEvent(u, proj, action, op, row))
	})
	return out, err
}
