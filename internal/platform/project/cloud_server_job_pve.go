package project

// cloud_server_job_pve.go — a Proxmox server create as a durable job (#591).
//
// POST /project/{id}/cloud with type SERVER checks the request, places the server and holds its quota as before
// (pvePlanServer, a few reads of the cluster), then writes the server's row in BUILD and answers 202 with it. The build
// itself, the clone and all that follows, minutes, runs in a durable job (durablejobs.ServerCreate) that any API
// process takes: a rollout no longer waits for it, and a process that stops in the middle leaves it to the next one.
//
// Until the server exists, the row's external id is a build name (cloud.CloudResource.PendingCreate): the sync keeps
// the row, quota and billing skip it, and the reservation holds the quota. The job's record (collection
// pveServerBuild) keeps the plan and, for the run in flight, its clone: the build name before the clone, the vmid once
// PVE accepted it. A run that finds what a stopped run left:
//   - a clone still under its build name: removes it, with its address and seed, then builds again;
//   - the server already named (the run stopped between the rename and its row): takes it as it is;
//   - nothing: builds again.
//
// At the end the row moves to the vmid and takes the server's data. A build that fails leaves the row in ERROR with
// what went wrong, frees the create's Idempotency-Key as a failed request does, and is not retried. Either way the
// reservation is released and the job ends.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// serverJobAttempts bounds the runs that stop (a restart, a lost lease). A build that fails is not run again.
	serverJobAttempts = 10
	// serverJobRetry is the wait before a run that met a store or provider it could not read is tried again.
	serverJobRetry = 30 * time.Second
	// serverJobGiveUp is how long a job waits for a stopped run's clone to come free (PVE goes on with a clone task
	// whatever became of the process that started it). Past it the create fails and the sweep is what removes it.
	serverJobGiveUp = time.Hour
	// serverCreateFailed is what a failed create's row says when the failure has no message for its tenant.
	serverCreateFailed = "The server could not be created. Create it again; if it fails again, contact support."
)

// serverJobBusyWait is the wait for a stopped run's clone to come free. A var for the tests.
var serverJobBusyWait = 15 * time.Second

// pveServerBuild is a server create job's record (collection pveServerBuild), keyed like its job: the build name its
// row first had.
type pveServerBuild struct {
	ID        string        `json:"id"`
	RowID     string        `json:"rowId"`
	JobID     string        `json:"jobId"`
	ServiceID string        `json:"serviceId"`
	ProjectID string        `json:"projectId"`
	Plan      pveServerPlan `json:"plan"` // the seed's user data encrypted (SeedRepo's key)
	// BuildName, VMID and Started are the clone of the run in flight: the name before the clone, the vmid once PVE
	// accepted it.
	BuildName string    `json:"buildName,omitempty"`
	VMID      int       `json:"vmid,omitempty"`
	Started   time.Time `json:"started,omitzero"`
	CreatedAt time.Time `json:"createdAt"`
}

type serverJobPayload struct {
	BuildID string `json:"buildId"`
}

// SetServerJobs makes server creates on Proxmox answer 202 and build in durable jobs (nil jobs: in the request). The
// record table is created here: the request writes it inside a transaction.
func (h *Handler) SetServerJobs(ctx context.Context, jobs *durablejobs.Store, db *pgdoc.DB) error {
	if jobs == nil {
		h.serverJobs, h.serverBuilds = nil, nil
		return nil
	}
	builds := db.C("pveServerBuild")
	if err := builds.Ensure(ctx); err != nil {
		return err
	}
	h.serverJobs, h.serverBuilds = jobs, builds
	return nil
}

// pveQueueServer is the request's part of a server create: plan it, then queue it. The quota stays held for the job.
func (h *Handler) pveQueueServer(ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, data map[string]any) (*cloud.CloudResource, error) {
	plan, _, release, err := h.pvePlanServer(ctx, u, proj, es, data, nil)
	if err != nil {
		return nil, err
	}
	row, err := h.pveEnqueueServer(ctx, proj, es, plan)
	if err != nil {
		release()
		slog.Error("pve create: queue the build", "project", proj.ID, "serviceId", es.ID, "err", err)
		return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server create could not be recorded. Try again")
	}
	return row, nil
}

// pveEnqueueServer writes a planned create's row in BUILD, its record and its job, in one transaction.
func (h *Handler) pveEnqueueServer(ctx context.Context, proj *Project, es *externalservice.ExternalService, plan *pveServerPlan) (*cloud.CloudResource, error) {
	now := time.Now().UTC()
	key := pve.NewBuildName()
	// No createdAt yet: the row is stamped when its server exists, so the server's age, and its bill, start there
	// as before the job. info.createdAt says when the create was asked for.
	row := &cloud.CloudResource{
		ServiceID: es.ID, ProjectID: proj.ID, Region: plan.Req.Region, Type: cloud.TypeServer, ExternalID: key,
		Data:      pendingServerData(plan.Req, "BUILD", ""),
		UpdatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now},
	}
	stored := *plan
	if plan.Seed != nil && plan.Seed.UserData != "" {
		seed := *plan.Seed
		seed.UserData = h.seeds.enc.Encrypt(seed.UserData)
		stored.Seed = &seed
	}
	payload, _ := json.Marshal(serverJobPayload{BuildID: key})
	var saved *cloud.CloudResource
	err := h.serverBuilds.DB().WithTx(ctx, func(tc context.Context) error {
		jobID, err := h.serverJobs.EnqueueTx(tc, durablejobs.ServerCreate, key, payload, serverJobAttempts)
		if err != nil {
			return err
		}
		row.Data["jobId"] = jobID
		if saved, err = h.cloud.Insert(tc, row); err != nil {
			return err
		}
		_, err = h.serverBuilds.InsertOne(tc, pveServerBuild{ID: key, RowID: saved.ID, JobID: jobID, ServiceID: es.ID,
			ProjectID: proj.ID, Plan: stored, CreatedAt: now})
		return err
	})
	return saved, err
}

// pendingServerData is the row of a server that does not exist yet: what was asked for, in the server's shape. It
// names no vCPUs, memory or GPUs: what it will take is held by its reservation, not by its row.
func pendingServerData(req pve.CreateServerReq, status, fault string) map[string]any {
	srv := map[string]any{
		"name": req.Name, "status": status, "addresses": map[string]any{},
		"flavor": map[string]any{"id": req.Spec.Slug, "name": req.Spec.Slug, "original_name": req.Spec.Slug, "extra_specs": map[string]any{}},
	}
	if req.ImageSlug != "" {
		srv["image"] = map[string]any{"id": req.ImageSlug}
	}
	if fault != "" {
		srv["fault"] = map[string]any{"message": fault}
	}
	return map[string]any{"flavorName": req.Spec.Slug, "server": srv}
}

// ServerJobRunner runs the server create jobs, Workers at a time. Always on, like the job worker.
type ServerJobRunner struct {
	Jobs    *durablejobs.Store
	Handler *Handler
	Workers int
	Poll    time.Duration
	// Lease is renewed every third of it while a build runs; a process that stops leaves its job to the next one
	// once it ran out.
	Lease time.Duration
	Log   *slog.Logger
}

// Run claims jobs until ctx ends and returns then, without waiting for the builds that run: their leases are no
// longer renewed, and the next process takes their jobs up where they stopped. So ctx ends as the process exits, not
// before (cmd/api stops the runner when run returns, after the drain). A build is not undone at a stop: the next run
// finishes or removes it.
func (r *ServerJobRunner) Run(ctx context.Context) {
	for range r.Workers {
		go func() {
			for ctx.Err() == nil {
				did, err := r.RunOnce(ctx)
				if err != nil && ctx.Err() == nil {
					r.Log.Warn("server create runner", "err", err)
				}
				if did {
					continue
				}
				t := time.NewTimer(r.Poll)
				select {
				case <-ctx.Done():
					t.Stop()
				case <-t.C:
				}
			}
		}()
	}
	<-ctx.Done()
}

// RunOnce claims at most one server create and runs it; did reports whether one was claimed.
func (r *ServerJobRunner) RunOnce(ctx context.Context) (did bool, err error) {
	j, err := r.Jobs.ClaimKinds(ctx, r.Lease, []string{durablejobs.ServerCreate})
	if err != nil || j == nil {
		return false, err
	}
	// The build outlives ctx and ends with the lease: once another process may own the job, this one stops.
	work, lost := context.WithCancel(context.WithoutCancel(ctx))
	defer lost()
	go func() {
		t := time.NewTicker(r.Lease / 3)
		defer t.Stop()
		renewed := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-work.Done():
				return
			case <-t.C:
				err := r.Jobs.Renew(work, j, r.Lease)
				if err == nil {
					renewed = time.Now()
				} else if errors.Is(err, durablejobs.ErrLeaseLost) || time.Since(renewed) > r.Lease*2/3 {
					lost()
					return
				}
			}
		}
	}()
	return true, r.Handler.runServerJob(work, r.Jobs, j)
}

// runServerJob is one run of a server create.
func (h *Handler) runServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job) error {
	var p serverJobPayload
	if json.Unmarshal(j.Payload, &p) != nil || p.BuildID == "" || h.serverBuilds == nil {
		return jobs.Fail(ctx, j, 0, true, "invalid_payload")
	}
	var b pveServerBuild
	var row *cloud.CloudResource
	found := false
	// retry ends the run for a later one; the last run that may be had fails the create.
	retry := func(code string, err error) error {
		slog.Warn("pve create job: will retry", "job", j.ID, "code", code, "err", err)
		if j.Attempts < j.MaxAttempts {
			return jobs.Fail(ctx, j, serverJobRetry, false, code)
		}
		if !found {
			return jobs.Fail(ctx, j, 0, true, code)
		}
		return h.failServerJob(ctx, jobs, j, &b, row, serverCreateFailed, code)
	}
	found, err := h.serverBuilds.Get(ctx, p.BuildID, &b)
	if err != nil {
		return retry("store_unavailable", err)
	}
	if !found {
		return jobs.Complete(ctx, j, nil) // it ended: the record goes with the end
	}
	if row, err = h.cloud.FindByID(ctx, b.RowID); err != nil {
		return retry("store_unavailable", err)
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return h.failServerJob(ctx, jobs, j, &b, row, serverCreateFailed, "provider_gone")
	}
	if err != nil {
		return retry("store_unavailable", err)
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		return retry("store_unavailable", err)
	}
	if h.pveFor == nil || (b.Plan.Seed != nil && h.seeds == nil) {
		return retry("provider_unavailable", errors.New("proxmox service or server seed store not configured"))
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return retry("provider_unavailable", err)
	}

	// What a run that stopped left.
	if b.BuildName != "" {
		vmid, err := ps.RemoveBuild(ctx, b.ProjectID, b.BuildName, b.VMID)
		switch {
		case errors.Is(err, pve.ErrBuildBusy) && time.Since(b.Started) < serverJobGiveUp:
			return jobs.Defer(ctx, j, serverJobBusyWait, "clone_busy")
		case errors.Is(err, pve.ErrBuildBusy):
			return h.failServerJob(ctx, jobs, j, &b, row, serverCreateFailed, "clone_left_busy")
		case err != nil:
			return retry("resume_failed", err)
		case vmid != 0:
			// The clone was this create's, and it is gone: what it held goes too.
			if h.publicIPs != nil && b.Plan.Pool != nil {
				if err := h.publicIPs.ReleaseNIC(ctx, es.ID, strconv.Itoa(vmid), "net0"); err != nil {
					slog.Error("pve create job: release the address of a removed clone", "vmid", vmid, "err", err)
				}
			}
			if b.Plan.Seed != nil {
				h.pveReleaseSeed(ctx, ps, es.ID, strconv.Itoa(vmid))
			}
		case b.VMID != 0:
			cr, err := ps.ResumedServer(ctx, b.Plan.Req, b.VMID)
			if err != nil {
				return retry("resume_failed", err)
			}
			if cr != nil {
				cr.ServiceID = es.ID
				return h.finishServerJob(ctx, jobs, j, &b, row, cr, es, proj)
			}
		}
	}
	if row == nil {
		// The row is gone (the sync let it go): nothing is built for it.
		return h.failServerJob(ctx, jobs, j, &b, nil, "", "row_gone")
	}
	if err := refuseNewUsage(proj); err != nil {
		var he *httpx.HTTPError
		msg := serverCreateFailed
		if errors.As(err, &he) {
			msg = he.Msg
		}
		return h.failServerJob(ctx, jobs, j, &b, row, msg, "project_refused")
	}

	// A run: its clone is recorded before it is made.
	b.BuildName, b.VMID, b.Started = pve.NewBuildName(), 0, time.Now().UTC()
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		_, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"buildName": b.BuildName, "vmid": 0, "started": b.Started}, nil)
		return err
	}); err != nil {
		return err
	}
	h.pveReservations.extend(ctx, b.Plan.ReservationID)
	plan := b.Plan
	plan.Req.BuildName = b.BuildName
	plan.Req.Cloned = func(ctx context.Context, vmid int) error {
		return jobs.Checkpoint(ctx, j, func(tc context.Context) error {
			_, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"vmid": vmid}, nil)
			return err
		})
	}
	if plan.Seed != nil && plan.Seed.UserData != "" {
		seed := *plan.Seed
		seed.UserData = h.seeds.enc.Decrypt(seed.UserData)
		plan.Seed = &seed
	}
	cr, err := h.pveRunPlan(ctx, ps, es, proj, &plan, nil)
	if ctx.Err() != nil {
		return ctx.Err() // the lease is lost: the job's owner takes it from here
	}
	if err != nil {
		msg := serverCreateFailed
		var he *httpx.HTTPError
		if errors.As(err, &he) && he.Status < http.StatusInternalServerError {
			msg = he.Msg
		}
		slog.Warn("pve create job: the build failed", "job", j.ID, "project", b.ProjectID, "err", err)
		return h.failServerJob(ctx, jobs, j, &b, row, msg, "build_failed")
	}
	return h.finishServerJob(ctx, jobs, j, &b, row, cr, es, proj)
}

// finishServerJob gives the server its row: the create's row moves to the vmid and takes the server's data, so the id
// the 202 answered with is the server's. A row the sync wrote meanwhile for the same VM is replaced; a stale row of an
// older VM with that vmid is archived first. A create whose row is gone (the project's teardown, or the sync after a
// day) writes none: the sync adopts the server if its project still has it.
func (h *Handler) finishServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *pveServerBuild, row, cr *cloud.CloudResource, es *externalservice.ExternalService, proj *Project) error {
	h.pveArchiveStaleRow(ctx, cr, b.Started)
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		if row != nil {
			err := h.cloud.ChangeExternalID(tc, row, cr.ExternalID)
			if err == nil {
				if _, err = h.cloud.Insert(tc, cr); err == nil {
					err = h.cloud.StampCreatedAtIfNull(tc, cr.ServiceID, cr.ExternalID, time.Now().UTC())
				}
			}
			if err != nil && !errors.Is(err, cloud.ErrRowGone) {
				return err
			}
		}
		return h.endServerBuild(tc, b)
	}); err != nil {
		return err
	}
	h.pveSyncVolumes(ctx, es, proj)
	slog.Info("pve create job: server created", "job", j.ID, "project", b.ProjectID, "vmid", cr.ExternalID)
	return jobs.Complete(ctx, j, nil)
}

// failServerJob ends a create that did not make its server: its row shows ERROR and fault (row nil or fault "":
// nothing to show), the reservation and the record go, the Idempotency-Key is free again, and the job is dead with
// code.
func (h *Handler) failServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *pveServerBuild, row *cloud.CloudResource, fault, code string) error {
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		if row != nil && fault != "" && b != nil {
			now := time.Now().UTC()
			failed := *row
			failed.Data, failed.UpdatedAt = pendingServerData(b.Plan.Req, "ERROR", fault), &now
			if _, err := h.cloud.Update(tc, &failed); err != nil {
				return err
			}
		}
		if b == nil {
			return nil
		}
		return h.endServerBuild(tc, b)
	}); err != nil {
		return err
	}
	if h.idempotency != nil {
		if _, err := h.idempotency.DeleteMany(ctx, pgdoc.M{"jobId": j.ID}); err != nil {
			slog.Warn("pve create job: free the Idempotency-Key of a failed create", "job", j.ID, "err", err)
		}
	}
	return jobs.Fail(ctx, j, 0, true, code)
}

// endServerBuild drops what a create held while it built: its reservation and its record.
func (h *Handler) endServerBuild(ctx context.Context, b *pveServerBuild) error {
	if h.pveReservations != nil && b.Plan.ReservationID != "" {
		if _, err := h.pveReservations.col.DeleteByID(ctx, b.Plan.ReservationID); err != nil {
			return err
		}
	}
	_, err := h.serverBuilds.DeleteByID(ctx, b.ID)
	return err
}
