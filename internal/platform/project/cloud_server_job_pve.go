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
// PVE accepted it, the VM's uuid once the clone is done. A run that finds what a stopped run left:
//   - a clone still under its build name: removes it, with its address, seed and egress record, then builds again;
//   - the server already named (the run stopped between the rename and its row): takes it as it is, and starts it
//     only if the project still takes new usage (StillWanted). It knows the server by the uuid; one that an earlier
//     release's run may have named, with no uuid on record, is left alone and the create fails (build_unproven). A run
//     that lost its node once the VM was being named ends for a later one too (server_left);
//   - nothing: builds again.
//
// A clone that is still at work, and a clone or a server that is locked or whose node is down, is waited for (Defer), up to
// serverJobGiveUp.
//
// At the end the row moves to the vmid and takes the server's data. A build that fails leaves the row in ERROR with
// what went wrong, frees the key only on a known pre-effect failure, and is not retried. Either way the
// reservation is released, the create's audit event is written (CLOUD_RESOURCE_CREATE: SUCCESS under the vmid, or
// FAILURE with the reason) and the job ends. A job that died without ending (its last run's process stopped) is ended
// the same way by the runner's dead-job pass (CleanupDead).
//
// The quota reservation is held for as long as the row may stay pending (pve.PendingRowKeep), not for a build's
// length: the job may wait in the queue, defer on a busy clone or be resumed long after its request, and a row in BUILD
// counts in the quota only through its reservation.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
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
	// serverCreateGPUGone is for a create whose cards were set apart for Kubernetes nodes before its VM was made.
	serverCreateGPUGone = "The GPU chosen for this server is reserved for Kubernetes nodes now. Create the server again, or choose another flavor."
	// serverCreateUnproven is for a create that may have made its server (pve.ErrBuildUnproven, pve.VMLeftError.Named).
	serverCreateUnproven = "The platform cannot tell whether this server was made. Look for a server of this name in the list before you create it again."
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
	// accepted it. That number is this create's VM only once UUID holds the VM's SMBIOS uuid, recorded when the clone's
	// task is done: until then another create may have it. UUIDBuild is the build name UUID was written for. Any other
	// one means an earlier release, which keeps no uuid, ran this build: its VMID may be another create's too.
	BuildName  string    `json:"buildName,omitempty"`
	VMID       int       `json:"vmid,omitempty"`
	UUID       string    `json:"uuid,omitempty"`
	UUIDBuild  string    `json:"uuidBuild,omitempty"`
	Task       pve.UPID  `json:"task,omitempty"`       // of the clone under VMID
	Publishing bool      `json:"publishing,omitempty"` // install rename dispatched or about to be: never build again
	ClaimedGPU bool      `json:"claimedGpu,omitempty"` // older queued jobs keep the legacy handoff
	Started    time.Time `json:"started,omitzero"`
	CreatedAt  time.Time `json:"createdAt"`
	// gone: this run failed, and no VM of it has or can still get the cards of the plan. Not stored: a later run proves its own end.
	gone bool
}

// vmUUID is the uuid of this create's own VM, the one under VMID ("" = none is known to be).
func (b *pveServerBuild) vmUUID() string {
	if b.VMID == 0 || b.UUIDBuild != b.BuildName {
		return ""
	}
	return b.UUID
}

// noUUIDKept reports that an earlier release ran the build and got a vmid: whose VM that is, the record does not say.
func (b *pveServerBuild) noUUIDKept() bool { return b.VMID != 0 && b.UUIDBuild != b.BuildName }

// leftFault is the fault of a create that ends without a look at what its last run left: a run that knew its VM may have
// made the server, unless it saw that VM go (gone).
func (b *pveServerBuild) leftFault() string {
	if !b.gone && b.vmUUID() != "" {
		return serverCreateUnproven
	}
	return serverCreateFailed
}

type serverJobPayload struct {
	BuildID string `json:"buildId"`
}

// SetServerJobs makes server creates on Proxmox answer 202 and build in durable jobs (nil jobs: in the request). The
// record table is created here: the request writes it inside a transaction.
func (h *Handler) SetServerJobs(ctx context.Context, jobs *durablejobs.Store, db *pgdoc.DB) error {
	if jobs == nil {
		h.serverJobs, h.serverBuilds, h.imageBuilds, h.serverRebuilds, h.cutClones, h.lbBuilds, h.migrations = nil, nil, nil, nil, nil, nil, nil
		return nil
	}
	builds := db.C("pveServerBuild")
	if err := builds.Ensure(ctx); err != nil {
		return err
	}
	h.migrations = db.C("pveMigration")
	if err := h.migrations.Ensure(ctx); err != nil {
		return err
	}
	if h.audit != nil {
		// The rebuild's audit insert joins its completion transaction. A new
		// installation must not try to lazily create this table inside it.
		if err := db.C("auditEvent").Ensure(ctx); err != nil {
			return err
		}
	}
	h.imageBuilds = db.C("pveImageBuild")
	if err := h.imageBuilds.Ensure(ctx); err != nil {
		return err
	}
	h.serverRebuilds = db.C("pveServerRebuild")
	if err := h.serverRebuilds.Ensure(ctx); err != nil {
		return err
	}
	h.cutClones = db.C("pveCutClone")
	if err := h.cutClones.Ensure(ctx); err != nil {
		return err
	}
	h.lbBuilds = db.C("pveLBCreate")
	if err := h.lbBuilds.Ensure(ctx); err != nil {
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
	markCreateDispatch(ctx, es.ID, cloud.TypeServer, "")
	row, err := h.pveEnqueueServer(ctx, proj, es, plan)
	if err != nil {
		release()
		if errors.Is(err, media.ErrNotFound) || errors.Is(err, media.ErrState) {
			return nil, mediaConflict("Selected ISO media is no longer available")
		}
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
		if m := stored.Req.Install; m != nil {
			if h.pveReservations == nil || plan.ReservationID == "" {
				return media.ErrState
			}
			var hold PVEReservation
			found, err := h.pveReservations.col.GetForUpdate(tc, plan.ReservationID, &hold)
			if err != nil {
				return err
			}
			if !found || !installHoldOK(hold, stored, es.ID, proj.ID, now) {
				return media.ErrState
			}
			live, err := h.svc.repo.findForUpdate(tc, proj.ID)
			if err != nil {
				return err
			}
			if live == nil || !live.HasService(es.ID) || refuseNewUsage(live) != nil {
				return media.ErrState
			}
			m.ServerID = saved.ID
			if err := h.claimInstall(tc, es.ID, m, true); err != nil {
				return err
			}
		}
		build := pveServerBuild{ID: key, RowID: saved.ID, JobID: jobID, ServiceID: es.ID, ProjectID: proj.ID, Plan: stored, CreatedAt: now}
		if stored.Req.Spec.GPUCount > 0 {
			build.ClaimedGPU = true
			if err := h.gpuCheckpoint(tc, &build, "bind"); err != nil {
				return err
			}
		}
		// Non-GPU holds retain their normal pending horizon. A GPU claim is
		// no longer eligible for expiry after the atomic queue handoff.
		if h.pveReservations != nil && plan.ReservationID != "" {
			updated, err := h.pveReservations.col.SetByID(tc, plan.ReservationID, pgdoc.M{"expiresAt": now.Add(pve.PendingRowKeep)}, nil)
			if err != nil {
				return err
			}
			if stored.Req.Install != nil && !updated {
				return media.ErrState
			}
		}
		_, err = h.serverBuilds.InsertOne(tc, build)
		if err != nil {
			return err
		}
		return h.bindQueuedCreate(tc, saved, jobID, now)
	})
	if a, _ := ctx.Value(createAttemptKey{}).(*createAttempt); err == nil && a != nil {
		a.queued = true
	}
	return saved, err
}

// pveQueuedServers stands for the servers that are placed on the provider and not fully in vms yet: a 202 answers before
// the clone, so creates sent one after the other would all take the node the first one found the emptiest, and several
// members of a strict spread group one node. Each counts on the node it was placed on, as PlaceReplicas counts its picks:
// from its pick on by its quota reservation (pvePlaced), then by its create job's record. A clone has its image's size,
// its created stamp and spread group missing, until it is configured: the server counts for the rest, and in its group.
// A VM under the recorded vmid not known to be this create's (vmUUID, or the build name while it is cloned) counts as
// another create's, which took the number: the server counts in full beside it. None of them is marked running: they
// take nothing of what the node reports as used yet, so they come on top of it (pve.CommittedMem).
// The list shows the stamp and the group at once; the CPU and memory it shows can lag them by one status round of the node
// (about 10 s). The rest counts for that long too, unless the job ends first.
//
// It reads the records, and answers what to count beside a list of the VMs that is read after it: a build that ends in
// between has its whole VM in the list, and read the other way round it would be in neither.
// ponytail: CPU, memory and spread group; a queued disk is not taken off its storage's free space. A create that builds in
// its request (an appliance) counts next to its own VM until its row is written.
func (h *Handler) pveQueuedServers(ctx context.Context, es *externalservice.ExternalService) (func(vms []pve.ClusterResource) []pve.ClusterResource, error) {
	var slots []runners.VM
	if h.cloud != nil {
		var err error
		if slots, err = runners.NewStore(h.cloud.DB()).ProviderVMs(ctx, es.ID); err != nil {
			return nil, fmt.Errorf("the reserved runner VMs: %w", err)
		}
	}
	var builds []pveServerBuild
	if h.serverBuilds != nil {
		if err := h.serverBuilds.Find(ctx, pgdoc.M{"serviceId": es.ID}, &builds); err != nil {
			return nil, fmt.Errorf("the queued server creates: %w", err)
		}
	}
	var files []Migration
	if h.migrations != nil {
		if err := h.migrations.Find(ctx, pgdoc.M{"serviceId": es.ID, "customer.rowId": pgdoc.M{"$ne": nil}, "serverId": nil, "state": pgdoc.M{"$ne": "cancelled"}}, &files); err != nil {
			return nil, err
		}
	}
	var held []PVEReservation
	if h.pveReservations != nil {
		var err error
		if held, err = h.pveReservations.active(ctx, pgdoc.M{"serviceId": es.ID}, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("the servers being placed: %w", err)
		}
	}
	return func(vms []pve.ClusterResource) (out []pve.ClusterResource) {
		listed := map[int]pve.ClusterResource{}
		for _, vm := range vms {
			listed[vm.VMID] = vm
		}
		for _, slot := range slots {
			if vm, pending := slot.Pending(listed); pending {
				out = append(out, vm)
			}
		}
		for _, m := range files {
			vm := pve.ClusterResource{Type: "qemu", Node: m.Node, MaxCPU: float64(max(m.VCPUs, 2)), MaxMem: int64(max(m.RAMMb, 4096)) << 20}
			if actual, ok := listed[m.VM.VMID]; ok && m.VM.Tag != "" && pve.HasTag(actual.Tags, m.VM.Tag) {
				vm.MaxCPU, vm.MaxMem = max(0, vm.MaxCPU-actual.MaxCPU), max(0, vm.MaxMem-actual.MaxMem)
			}
			out = append(out, vm)
		}
		queued := map[string]bool{} // the reservations of the jobs
		for _, b := range builds {
			queued[b.Plan.ReservationID] = true
			req := b.Plan.Req
			vm := pve.ClusterResource{Type: "qemu", Node: req.TargetNode, Pool: es.PoolFor(req.ProjectID),
				MaxCPU: float64(req.Spec.VCPUs), MaxMem: int64(req.Spec.RAMMb) << 20}
			if clone, ok := listed[b.VMID]; ok && (b.vmUUID() != "" || clone.Name == b.BuildName) {
				vm.MaxCPU, vm.MaxMem = max(0, vm.MaxCPU-clone.MaxCPU), max(0, vm.MaxMem-clone.MaxMem)
				if vm.MaxCPU == 0 && vm.MaxMem == 0 && (req.SpreadGroup == "" || pve.CreatedStamp(clone.Tags) != "") {
					continue // its VM counts for all of it; the write that stamps it gives it its spread group
				}
			}
			if req.SpreadGroup != "" {
				vm.Tags = pve.SpreadTag(req.SpreadGroup)
			}
			out = append(out, vm)
		}
		for _, r := range held {
			if r.Node != "" && r.VMID == 0 && !queued[r.ID] {
				out = append(out, pve.ClusterResource{Type: "qemu", Node: r.Node, Pool: es.PoolFor(r.ProjectID), MaxCPU: float64(r.VCPUs), MaxMem: int64(r.RAMMb) << 20})
			}
		}
		return out
	}, nil
}

// pendingServerData is the row of a server that does not exist yet: what was asked for, in the server's shape. It
// names no vCPUs, memory or GPUs in its flavor: what it will take is held by its reservation, not by its row. gpu says
// which of the cards it was given share a socket.
func pendingServerData(req pve.CreateServerReq, status, fault string) map[string]any {
	srv := map[string]any{
		"name": req.Name, "status": status, "addresses": map[string]any{},
		"flavor": map[string]any{"id": req.Spec.Slug, "name": req.Spec.Slug, "original_name": req.Spec.Slug, "extra_specs": map[string]any{}},
	}
	if req.ImageSlug != "" {
		srv["image"] = map[string]any{"id": req.ImageSlug}
	}
	if req.Install != nil {
		srv["source"] = map[string]any{"type": "media", "profile": req.Install.Profile, "compatible": req.Install.Compatible, "attached": false}
	}
	if req.GPU != nil {
		srv["gpu"] = req.GPU
	}
	if fault != "" {
		srv["fault"] = map[string]any{"message": fault}
	}
	return map[string]any{"flavorName": req.Spec.Slug, "server": srv}
}

// serverCreateFailedRow reports the row of a server create whose build failed (status ERROR).
func serverCreateFailedRow(cr *cloud.CloudResource) bool {
	srv, _ := cr.Data["server"].(map[string]any)
	return strAny(srv["status"]) == "ERROR"
}

// imageWorkers run the image creates of a process. Each holds its worker for a full copy of the server's disks, so they have
// workers of their own: on the shared ones a few large images would keep everybody's new servers waiting.
const imageWorkers = 2

// ServerJobRunner runs server and tenant load balancer creates, Workers at a time, and image creates, imageWorkers at a time.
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

// Run claims jobs until ctx ends. It then cancels the builds it runs and returns once they returned: a build that is
// cancelled undoes what it made before its server got its name, and is not cut by the process's exit half way, least
// of all in its seed write, whose claim on the provider only its own process removes (the seed write itself is not
// cancelled). The next process takes the job of a build that stopped once its lease ran out. cmd/api bounds the wait
// by the shutdown grace. Once a lease, it also ends the creates whose job died (CleanupDead).
func (r *ServerJobRunner) Run(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Go(func() {
		t := time.NewTicker(r.Lease)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			for ctx.Err() == nil {
				did, err := r.CleanupDead(ctx)
				if err != nil && ctx.Err() == nil {
					r.Log.Warn("server create runner: end a dead create", "err", err)
				}
				if !did {
					break
				}
			}
		}
	})
	if r.Handler.serverRebuilds != nil {
		workers.Go(func() {
			for ctx.Err() == nil {
				did, err := r.runRebuildOnce(ctx)
				if err != nil && ctx.Err() == nil {
					r.Log.Warn("server rebuild runner", "err", err)
				}
				if did && err == nil {
					continue
				}
				t := time.NewTimer(r.Poll)
				select {
				case <-ctx.Done():
					t.Stop()
				case <-t.C:
				}
			}
		})
	}
	for i := range r.Workers + imageWorkers {
		once := r.RunOnce
		if i >= r.Workers {
			once = r.RunImageOnce
		}
		workers.Go(func() {
			for ctx.Err() == nil {
				did, err := once(ctx)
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
		})
	}
	workers.Wait()
}

// RunOnce claims at most one create of a server or a tenant load balancer and runs it; did reports whether one was claimed.
func (r *ServerJobRunner) RunOnce(ctx context.Context) (did bool, err error) {
	return r.runOnce(ctx, durablejobs.ServerCreate, durablejobs.LoadBalancerCreate)
}

// RunImageOnce is RunOnce for the create of an image.
func (r *ServerJobRunner) RunImageOnce(ctx context.Context) (did bool, err error) {
	return r.runOnce(ctx, durablejobs.ImageCreate)
}

func (r *ServerJobRunner) runOnce(ctx context.Context, kinds ...string) (did bool, err error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	j, err := r.Jobs.ClaimKinds(ctx, r.Lease, kinds)
	if err != nil || j == nil {
		return false, err
	}
	name := "server create"
	switch j.Kind {
	case durablejobs.LoadBalancerCreate:
		name = "load balancer create"
	case durablejobs.ImageCreate:
		name = "image create"
	}
	ctx, span := observability.Start(ctx, name, trace.WithNewRoot())
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}()
	renew := func(ctx context.Context) error { return r.Jobs.Renew(ctx, j, r.Lease) }
	return true, durablejobs.WithLease(ctx, r.Lease, renew, func(work context.Context) error {
		switch j.Kind {
		case durablejobs.LoadBalancerCreate:
			return r.Handler.runLBCreate(work, r.Jobs, j)
		case durablejobs.ImageCreate:
			return r.Handler.runImageJob(work, j)
		default:
			return r.Handler.runServerJob(work, r.Jobs, j)
		}
	})
}

// CleanupDead ends one create whose job died before it ended the create: its last run's process stopped, so the job
// went dead with lease_expired and nothing released what the create held. Under a new lease (durablejobs.ClaimDead)
// it does what a failed build does: the row shows ERROR, the reservation and the record go, and the key stays held
// if a clone might have started. What a run left in the cluster is the sync's: a clone under a build name
// is removed once it is older than any create (pve.RemoveStaleBuilds), a server that already had its name is adopted.
// did reports whether a create was ended.
func (r *ServerJobRunner) CleanupDead(ctx context.Context) (did bool, err error) {
	h := r.Handler
	if h.serverBuilds == nil {
		return false, nil
	}
	var id string
	err = h.serverBuilds.DB().Pool.QueryRow(ctx, `SELECT j.id::text FROM durable_job j WHERE j.state='dead' AND (
	 (j.kind=$1 AND j.last_error IS DISTINCT FROM 'cleaned_up' AND EXISTS (SELECT 1 FROM "pveServerBuild" b WHERE b.doc->>'jobId'=j.id::text))
	 OR (j.kind=$2 AND j.last_error='lease_expired')) ORDER BY j.finished_at LIMIT 1`, durablejobs.ServerCreate, durablejobs.ImageCreate).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return r.cleanupDeadLBCreate(ctx)
	}
	if err != nil {
		return false, err
	}
	j, err := r.Jobs.ClaimDead(ctx, id, r.Lease)
	if err != nil || j == nil {
		return false, err
	}
	if j.Kind == durablejobs.ImageCreate {
		// No cleanup by VMID. Return the journal to the normal leased worker.
		return true, r.Jobs.Defer(ctx, j, 0, "image_pending")
	}
	var p serverJobPayload
	var b pveServerBuild
	if json.Unmarshal(j.Payload, &p) != nil {
		return true, r.Jobs.Fail(ctx, j, 0, true, "cleaned_up")
	}
	found, err := h.serverBuilds.Get(ctx, p.BuildID, &b)
	if err != nil {
		return false, err
	}
	if !found {
		return true, r.Jobs.Fail(ctx, j, 0, true, "cleaned_up")
	}
	row, err := h.cloud.FindByID(ctx, b.RowID)
	if err != nil {
		return false, err
	}
	slog.Warn("pve create job: end a create whose job died", "job", j.ID, "project", b.ProjectID)
	return true, h.failServerJob(ctx, r.Jobs, j, &b, row, b.leftFault(), "cleaned_up")
}

var errInstallDiscGone = errors.New("an installation disc of the create is gone")

// backendCause is what an operator's log line says of err: why the backend failed, not the general text the tenant reads.
func backendCause(err error) error {
	if he := (*httpx.HTTPError)(nil); errors.As(err, &he) && he.Cause != nil {
		return he.Cause
	}
	return err
}

// runServerJob is one run of a server create.
func (h *Handler) runServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job) error {
	var p serverJobPayload
	if err := durablejobs.DecodePayload(j.Payload, &p, 0); err != nil {
		return j.RejectPayload(ctx, jobs, slog.Default(), err)
	}
	if p.BuildID == "" || h.serverBuilds == nil {
		return jobs.Fail(ctx, j, 0, true, "invalid_payload")
	}
	var b pveServerBuild
	var row *cloud.CloudResource
	found := false
	// retry ends the run for a later one; the last run that may be had fails the create.
	retry := func(code string, err error) error {
		slog.Warn("pve create job: will retry", "job", j.ID, "code", code, "err", backendCause(err))
		if j.Attempts < j.MaxAttempts {
			return jobs.Fail(ctx, j, serverJobRetry, false, code)
		}
		if !found {
			return jobs.Fail(ctx, j, 0, true, code)
		}
		return h.failServerJob(ctx, jobs, j, &b, row, b.leftFault(), code)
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
	if he := (*httpx.HTTPError)(nil); errors.As(err, &he) && he.Status == http.StatusNotFound {
		return h.failServerJob(ctx, jobs, j, &b, row, serverCreateFailed, "project_gone")
	}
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
	if m := b.Plan.Req.Install; m != nil {
		if h.mediaRepo == nil || m.ServerID != b.RowID || b.Plan.Seed != nil || !proj.HasService(es.ID) || b.Plan.Req.ProjectID != b.ProjectID {
			return retry("media_plan_unavailable", media.ErrState)
		}
		if b.Publishing {
			// A lost rename or first read-back is not permission to undo or clone
			// again, even if the guest vanished from one cluster listing.
			req := b.Plan.Req
			req.StillWanted = h.stillWanted(proj.ID)
			if b.vmUUID() == "" {
				return retry("media_identity_unknown", media.ErrState)
			}
			cr, err := ps.ResumedServer(ctx, req, b.VMID, b.vmUUID())
			if err != nil || cr == nil {
				return retry("media_publish_unknown", err)
			}
			cr.ServiceID = es.ID
			return h.finishServerJob(ctx, jobs, j, &b, row, cr, es, proj)
		}
		var hold PVEReservation
		if h.pveReservations == nil || b.Plan.ReservationID == "" {
			return retry("media_quota_unavailable", media.ErrState)
		}
		found, err := h.pveReservations.col.Get(ctx, b.Plan.ReservationID, &hold)
		if err != nil || !found || !installHoldOK(hold, b.Plan, es.ID, proj.ID, time.Now().UTC().Add(pve.BuildingGrace())) {
			return retry("media_quota_unavailable", err)
		}
	}

	// What a run that stopped left.
	if b.BuildName != "" {
		began := time.Now().UTC()
		var vmid int
		var err error
		if uuid := b.vmUUID(); uuid != "" {
			vmid, err = ps.RemoveBuild(pve.WithServerIdentity(ctx, uuid), b.ProjectID, b.BuildName, b.VMID)
		} else {
			vmid, err = ps.RemoveStoppedClone(ctx, b.ProjectID, b.BuildName, b.VMID, b.Task)
		}
		var cr *cloud.CloudResource
		// The server gets its name after its uuid is recorded: with none, the run named no server, unless it was an
		// earlier release's. Such a run's server cannot be told from another create's of the same name.
		if uuid := b.vmUUID(); err == nil && vmid == 0 && (uuid != "" || b.noUUIDKept()) {
			req := b.Plan.Req
			req.StillWanted = h.stillWanted(proj.ID) // a project suspended or deleted since gets its server stopped
			cr, err = ps.ResumedServer(ctx, req, b.VMID, uuid)
		}
		busy := errors.Is(err, pve.ErrBuildBusy) || pve.IsNodeUnreachable(err)
		switch {
		case busy && time.Since(b.Started) < serverJobGiveUp:
			return jobs.Defer(ctx, j, serverJobBusyWait, "clone_busy")
		case busy:
			return h.failServerJob(ctx, jobs, j, &b, row, b.leftFault(), "clone_left_busy")
		case errors.Is(err, pve.ErrBuildUnproven):
			// Neither taken nor built a second time. If the server is this create's, the sync gives it a row of its own.
			return h.failServerJob(ctx, jobs, j, &b, row, serverCreateUnproven, "build_unproven")
		case err != nil:
			return retry("resume_failed", err)
		case vmid != 0:
			h.releaseBuild(ctx, ps, es, b.ProjectID, &b.Plan, vmid, began)
		case cr != nil:
			cr.ServiceID = es.ID
			return h.finishServerJob(ctx, jobs, j, &b, row, cr, es, proj)
		case b.VMID != 0:
			// The destroy may have finished after the previous run stopped waiting. A replacement
			// clone could get both the same number and the same row, so settle the old address first.
			if h.publicIPs != nil && b.Plan.Pool != nil {
				allocs, readErr := h.publicIPs.ForRow(ctx, b.ProjectID, b.RowID)
				if readErr != nil {
					return retry("store_unavailable", readErr)
				}
				// Check the lease after reading: a new worker may have allocated for its clone by now.
				if err := jobs.Checkpoint(ctx, j, nil); err != nil {
					return err
				}
				for _, a := range allocs {
					if a.ServiceID != b.ServiceID {
						continue
					}
					if err = h.publicIPs.releaseLostBuildIP(ctx, ps, a, b.VMID, b.vmUUID()); err != nil {
						break
					}
				}
			}
			if b.Plan.Req.Install != nil {
				return retry("media_build_unsettled", cmp.Or(err, media.ErrState))
			}
			if err != nil {
				return retry("resume_failed", err)
			}
		}
		b.VMID = 0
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
	if slices.ContainsFunc(b.Plan.Req.GPUMappingIDs, func(id string) bool { return es.PVEKubernetesGPUAliasOf(id) != "" }) {
		return h.failServerJob(ctx, jobs, j, &b, row, serverCreateGPUGone, "gpu_set_apart")
	}

	// A run: its clone is recorded before it is made.
	b.BuildName, b.VMID, b.Task, b.Started = pve.NewBuildName(), 0, "", time.Now().UTC()
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		if err := h.gpuCheckpoint(tc, &b, "attempt"); err != nil {
			return err
		}
		if m := b.Plan.Req.Install; m != nil {
			claim := media.BuildClaim{ProjectID: b.ProjectID, ServerID: m.ServerID, Name: b.BuildName}
			for _, disc := range installDiscs(m) {
				if _, err := h.mediaRepo.Edit(tc, b.ServiceID, disc.Owner, disc.ID, func(row *media.Row) error {
					return row.BindBuild(claim)
				}); errors.Is(err, media.ErrState) || errors.Is(err, media.ErrNotFound) {
					return errInstallDiscGone
				} else if err != nil {
					return err
				}
			}
		}
		_, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"buildName": b.BuildName, "vmid": 0, "task": "", "started": b.Started}, nil)
		return err
	}); errors.Is(err, errInstallDiscGone) {
		// The sweep freed the discs of a build this job left past its grace, and one was removed since.
		return h.failServerJob(ctx, jobs, j, &b, row, "An installation ISO is no longer available. Choose another one and try again", "media_gone")
	} else if err != nil {
		return err
	}
	plan := b.Plan
	plan.Req.BuildName = b.BuildName
	if plan.Req.Install != nil {
		plan.Req.Install.HeadroomPct = es.PVEStorageHeadroomPct()
		plan.Req.Publish = func(ctx context.Context) error {
			b.Publishing = true
			return jobs.Checkpoint(ctx, j, func(tc context.Context) error {
				updated, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"publishing": true}, nil)
				if err == nil && !updated {
					return media.ErrState
				}
				return err
			})
		}
	}
	plan.Req.CloneTask = func(up pve.UPID) { b.Task = up }
	plan.Req.Cloned = func(ctx context.Context, vmid int, uuid string) error {
		b.VMID, b.UUID, b.UUIDBuild = vmid, uuid, b.BuildName
		return jobs.Checkpoint(ctx, j, func(tc context.Context) error {
			if err := h.gpuCheckpoint(tc, &b, "identity"); err != nil {
				return err
			}
			updated, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"vmid": vmid, "uuid": uuid, "uuidBuild": b.BuildName, "task": b.Task}, nil)
			if plan.Req.Install != nil && err == nil && !updated {
				return media.ErrState
			}
			return err
		})
	}
	// The source the request resolved may be gone since (a queue wait, a retry, a resume): a freed vmid goes to the
	// next VM, maybe another project's. Clone only what is still the image's template.
	var source *httpx.HTTPError // the check's own answer: not the end of the create's clock during it, which fails the create
	sourceOK := h.cloneSourceOK(ps, es, proj, b.Plan.Req)
	plan.Req.SourceOK = func(ctx context.Context) error {
		err := sourceOK(ctx)
		errors.As(err, &source)
		return err
	}
	if plan.Seed != nil && plan.Seed.UserData != "" {
		seed := *plan.Seed
		seed.UserData = h.seeds.enc.Decrypt(seed.UserData)
		plan.Seed = &seed
	}
	cr, err := h.pveRunPlan(allocateFor(ctx, b.RowID), ps, es, proj, &plan, nil)
	if ctx.Err() != nil {
		return ctx.Err() // the lease is lost: the job's owner takes it from here
	}
	if err != nil {
		// The cards go into a VM's config only once its uuid is recorded (Cloned), and from there on an error that names no
		// VM left is Proxmox's word that it is gone (undoBuild).
		var left *pve.VMLeftError
		b.gone = !errors.As(err, &left) && !errors.As(backendCause(err), &left)
	}
	if err != nil && plan.Req.Install != nil {
		var left *pve.VMLeftError
		if b.Publishing || errors.As(err, &left) {
			return retry("media_build_unsettled", err)
		}
		// No CD was written, or undo confirmed the VM gone. Only terminal
		// failure may give back the claims; a retry keeps them, and builds again
		// only if the record names no VM either.
		b.VMID, b.UUID, b.UUIDBuild, b.Task = 0, "", "", ""
		if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
			_, err := h.serverBuilds.SetByID(tc, b.ID, pgdoc.M{"vmid": 0, "uuid": "", "uuidBuild": "", "task": ""}, nil)
			return err
		}); err != nil {
			return err
		}
	}
	if source != nil && source.Status >= http.StatusInternalServerError {
		return retry("provider_unavailable", source)
	}
	if source != nil {
		return h.failServerJob(ctx, jobs, j, &b, row, source.Msg, "image_gone")
	}
	if left := (*pve.VMLeftError)(nil); errors.As(backendCause(err), &left) && left.Named && j.Attempts < j.MaxAttempts {
		return retry("server_left", err) // the next run takes the server, or removes what is no server yet and builds again
	}
	if err != nil {
		msg := serverCreateFailed
		var he *httpx.HTTPError
		if errors.As(err, &he) && errors.Is(he.Cause, errAddressesUnread) {
			return retry("addresses_unread", err)
		}
		if he != nil && he.Status < http.StatusInternalServerError {
			msg = he.Msg
		}
		slog.Warn("pve create job: the build failed", "job", j.ID, "project", b.ProjectID, "err", backendCause(err))
		return h.failServerJob(ctx, jobs, j, &b, row, msg, "build_failed")
	}
	return h.finishServerJob(ctx, jobs, j, &b, row, cr, es, proj)
}

// pveCloneSourceErr checks, right before each clone of a create or a rebuild, that the clone source its request resolved
// is still the image's template: the image resolves to the same vmid and node, and that VM is a template. A 409 names
// the image for the tenant; a 503 is a cluster that did not answer (try again). A newer build of the image published
// meanwhile fails the create too (its placement and quota were for the old one); creating again takes the new build.
func (h *Handler) pveCloneSourceErr(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, req pve.CreateServerReq) *httpx.HTTPError {
	gone := httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("Image %q is no longer available. Choose another image and try again", req.ImageSlug))
	busy := httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox cluster unavailable")
	cfg, err := ps.C.GetVMConfig(ctx, req.TemplateNode, req.TemplateVMID)
	switch {
	case pve.IsNotFound(err):
		return gone
	case err != nil:
		return busy
	case cfg.Int("template") != 1:
		return gone
	}
	// Recheck the catalog on the same client that read the template's config.
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return busy
	}
	tpl, herr := h.pveResolveTemplateIn(ctx, es, proj, req.ImageSlug, es.PVEImages(rows))
	if herr != nil && herr.Cause != nil && !pve.IsNotFound(herr.Cause) { // a pin's template could not be read
		return busy.WithCause(herr.Cause)
	}
	if herr != nil {
		return gone
	}
	vmid, node := tpl.VMID, tpl.Node
	if id := tpl.OnNode(req.TargetNode); id != 0 {
		vmid, node = id, req.TargetNode
	}
	if vmid != req.TemplateVMID || node != req.TemplateNode {
		return gone
	}
	if req.TargetNode != "" && req.TargetNode != req.TemplateNode {
		if err := ps.C.CheckCrossNodeClone(ctx, cfg, req.Storage); err != nil {
			var refused *pve.ConflictError
			if errors.As(err, &refused) {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, refused.Msg)
			}
			return busy.WithCause(err)
		}
	}
	return nil
}

// cloneSourceOK is pveCloneSourceErr as a step of the clone's retries. A check that ctx cut short says nothing about the
// image or the cluster: its answer is ctx's error.
func (h *Handler) cloneSourceOK(ps *pve.Service, es *externalservice.ExternalService, proj *Project, req pve.CreateServerReq) func(context.Context) error {
	return func(ctx context.Context) error {
		if req.Install != nil {
			profile, ok := es.PVEStorageProfiles()[req.Spec.StorageProfile]
			if !es.Offered("compute") || !ok || !profile.BootDisk() || profile.StorageFor(req.TargetNode) != req.Storage {
				return mediaConflict("The selected disk profile is no longer available on this node")
			}
			_, err := ps.InstallNodes(ctx, proj.ID, req.TargetNode, req.Install)
			if err != nil {
				return pveVolumeErr(err)
			}
			return nil
		}
		herr := h.pveCloneSourceErr(ctx, ps, es, proj, req)
		switch {
		case herr == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		}
		return herr
	}
}

// finishServerJob gives the server its row: the create's row moves to the vmid and takes the server's data, so the id
// the 202 answered with is the server's. A row the sync wrote meanwhile for the same VM is replaced; a stale row of an
// older VM with that vmid is archived first. A create whose row is gone (the project's teardown, or the sync after a
// day) writes none: the sync adopts the server if its project still has it.
func (h *Handler) finishServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *pveServerBuild, row, cr *cloud.CloudResource, es *externalservice.ExternalService, proj *Project) error {
	h.pveArchiveStaleRow(ctx, cr, b.Started)
	if !b.Plan.Req.EgressDeny { // a deny create already replaced any older record with its own
		h.forgetStaleEgress(ctx, es.ID, cr.ExternalID, b.Started)
	}
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		published := false
		if row != nil {
			err := h.cloud.ChangeExternalID(tc, row, cr.ExternalID)
			if err == nil {
				// Replace the request time before refreshing the row. Use the VM
				// readback, as a synchronous create does, not a second clock read.
				err = h.cloud.StampCreatedAtIfNull(tc, cr.ServiceID, cr.ExternalID, *cr.CreatedAt)
			}
			if err == nil {
				_, err = h.cloud.Insert(tc, cr)
				published = err == nil
			}
			if err != nil && !errors.Is(err, cloud.ErrRowGone) {
				return err
			}
		}
		if !published { // an app's delete looks there for the VM that the sync gives a row of its own
			if err := h.cloud.SetArchivedPending(tc, b.RowID, failedServerData(b, serverCreateFailed, "row_gone", true)); err != nil {
				return err
			}
		}
		if b.ClaimedGPU {
			if err := h.gpuCheckpoint(tc, b, "publish"); err != nil {
				return err
			}
			if !published || !confirmedGPU(b, cr) {
				return errGPUClaim
			}
		}
		return h.endServerBuild(tc, b)
	}); err != nil {
		return err
	}
	h.pveSyncVolumes(ctx, es, proj, cr.ExternalID)
	made := *cr
	if row != nil {
		made.ID = row.ID
	}
	h.serverJobAudit(b, proj, &made, "")
	slog.Info("pve create job: server created", "job", j.ID, "project", b.ProjectID, "vmid", cr.ExternalID)
	return jobs.Complete(ctx, j, nil)
}

// A crash after dispatch, a busy clone or a failed readback cannot prove that
// no VM exists. Only a known refusal before clone can release the create key.
func serverCreateUncertain(b *pveServerBuild, code string) bool {
	if b == nil || b.Publishing || b.VMID != 0 {
		return true
	}
	switch code {
	case "image_gone", "project_refused", "gpu_set_apart", "media_gone":
		return false
	}
	return b.BuildName != ""
}

// failedServerData is the row of a create that ended with code: why, and when a VM may be left, which one (createBuild).
func failedServerData(b *pveServerBuild, fault, code string, uncertain bool) map[string]any {
	data := pendingServerData(b.Plan.Req, "ERROR", fault)
	data["createFailure"] = code
	if uncertain {
		data["createUncertain"] = true
		if !b.noUUIDKept() { // else that number can be another server's, and nothing here says so
			data["createBuild"] = createBuild{Name: b.BuildName, VMID: b.VMID, UUID: b.vmUUID(), Started: b.Started}
		}
	}
	return data
}

// failServerJob ends an unsuccessful create: its row shows ERROR and fault (row nil or fault "":
// nothing to show), its key is settled according to dispatch evidence, the create's FAILURE event is
// written, and the job is dead with code. The row is written by its id, while it still has its build name: an
// updatedAt the request's process stamped ahead of this one's clock must not keep it in BUILD.
func (h *Handler) failServerJob(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *pveServerBuild, row *cloud.CloudResource, fault, code string) error {
	if h.idempotency != nil {
		// Its table appears with the first keyed create, and a missing one would fail the transaction below.
		if err := h.idempotency.Ensure(ctx); err != nil {
			return err
		}
	}
	uncertain := serverCreateUncertain(b, code)
	if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
		if b != nil {
			data, kept := failedServerData(b, cmp.Or(fault, serverCreateFailed), code, uncertain), false
			if row != nil && fault != "" {
				var err error
				if kept, err = h.cloud.SetPendingData(tc, row, data, time.Now().UTC()); err != nil {
					return err
				}
			}
			if !kept {
				if err := h.cloud.SetArchivedPending(tc, b.RowID, data); err != nil {
					return err
				}
			}
		}
		if h.idempotency != nil {
			if uncertain {
				if _, err := h.idempotency.SetFields(tc, pgdoc.M{"jobId": j.ID}, pgdoc.M{"state": idempotencyStateUncertain}, []string{"expiresAt"}); err != nil {
					return err
				}
			} else if _, err := h.idempotency.DeleteMany(tc, pgdoc.M{"jobId": j.ID}); err != nil {
				return err
			}
		}
		if b == nil {
			return nil
		}
		if b.ClaimedGPU {
			if err := h.gpuCheckpoint(tc, b, "verify"); err != nil {
				return err
			}
			// A VM that may be left can have the physical cards. Keep their hold, and no other
			// quota, until the VM is proven gone (sweepVMGPUClaim).
			if uncertain && !b.gone {
				if _, err := h.pveReservations.col.SetByID(tc, b.Plan.ReservationID, pgdoc.M{"vcpus": 0, "ramMb": 0, "diskGb": 0, "servers": 0}, nil); err != nil {
					return err
				}
				b.Plan.ReservationID = ""
			}
		}
		if m := b.Plan.Req.Install; m != nil {
			if !b.Publishing && b.VMID == 0 {
				if h.mediaRepo == nil {
					return media.ErrState
				}
				if err := h.claimInstall(tc, b.ServiceID, m, false); err != nil {
					return err
				}
			} else {
				// Unknown VM: leave the existing quota hold intact through the
				// normal pending-row horizon. The media claims have no expiry.
				b.Plan.ReservationID = ""
			}
		}
		return h.endServerBuild(tc, b)
	}); err != nil {
		return err
	}
	if b != nil {
		proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
		if err != nil {
			proj = &Project{ID: b.ProjectID} // gone, or not read: the event still names it
		}
		failed := row
		if failed == nil {
			failed = &cloud.CloudResource{ID: b.RowID, ServiceID: b.ServiceID, ProjectID: b.ProjectID, Type: cloud.TypeServer, ExternalID: b.ID,
				Data: pendingServerData(b.Plan.Req, "ERROR", fault)}
		}
		h.serverJobAudit(b, proj, failed, cmp.Or(fault, serverCreateFailed))
	}
	return jobs.Fail(ctx, j, 0, true, code)
}

// serverJobAudit writes the create's CLOUD_RESOURCE_CREATE event once its job ends, in the name of who asked: SUCCESS
// under the server's vmid, or FAILURE with fault, what its row tells the tenant.
func (h *Handler) serverJobAudit(b *pveServerBuild, proj *Project, cr *cloud.CloudResource, fault string) {
	if h.audit == nil {
		return
	}
	u := &user.User{Sub: b.Plan.By, FirstName: b.Plan.ByName, ServiceAccount: b.Plan.ByServiceAccount, Credential: b.Plan.Credential}
	ev := newCloudResourceEvent(u, proj, "CLOUD_RESOURCE_CREATE", "", cr)
	ev.ResourceMetadata["jobId"] = b.JobID
	if fault != "" {
		ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, fault
	}
	h.audit.LogAsync(ev)
}

// releaseBuild frees what a build of plan held under vmid and no longer needs, its VM destroyed: its addresses, seed and
// egress record made before the time before, which is no later than the destroy's begin. From the destroy on the vmid
// may be another create's, and what is younger is that one's.
func (h *Handler) releaseBuild(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID string, plan *pveServerPlan, vmid int, before time.Time) {
	id := strconv.Itoa(vmid)
	if h.publicIPs != nil && plan.Pool != nil {
		if err := h.publicIPs.ReleaseServerBefore(ctx, es.ID, projectID, id, before); err != nil {
			slog.Error("pve create: release the address of a server that was not made", "project", projectID, "vmid", vmid, "err", err)
		}
	}
	if plan.Seed != nil {
		h.pveReleaseSeed(ctx, ps, es.ID, id, before)
	}
	if plan.Req.EgressDeny {
		h.forgetStaleEgress(ctx, es.ID, id, before)
	}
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
