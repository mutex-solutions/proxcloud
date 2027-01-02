package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const rebuildWait = 5 * time.Second

var errServerActionBusy = httpx.NewError(http.StatusConflict, http.StatusConflict, "Another action on this server is in progress. Try again")
var errServerRebuilding = httpx.NewError(http.StatusConflict, http.StatusConflict, "The server is being rebuilt. Try again after the rebuild finishes")

type serverRebuildPayload struct {
	RowID string `json:"rowId"`
}

type serverRebuild struct {
	ID                      string `json:"_id"`
	JobID                   string `json:"jobId"`
	ServiceID               string `json:"serviceId"`
	ProjectID               string `json:"projectId"`
	ExternalID              string `json:"externalId"`
	TemplateVMID            int
	TemplateNode, ImageSlug string
	// The instance-id of the seed for the new disk, and of the one the old disk booted with.
	SeedInstance, OldSeedInstance string
	OldSeedVolume                 string // original ISO for legacy seeds without an artifact row
	By, ByName, Credential        string
	ServiceAccount                bool
	State                         pve.RebuildState
}

func (h *Handler) rebuildRequest(ps *pve.Service, es *externalservice.ExternalService, proj *Project, b *serverRebuild) pve.RebuildReq {
	req := pve.RebuildReq{ProjectID: proj.ID, ServerID: b.ExternalID, TemplateVMID: b.TemplateVMID, TemplateNode: b.TemplateNode, ImageSlug: b.ImageSlug}
	storage, _, _ := strings.Cut(b.State.OldDisk, ":") // the donor clone uses the original boot disk's storage
	req.SourceOK = h.cloneSourceOK(ps, es, proj, pve.CreateServerReq{
		ImageSlug: b.ImageSlug, TemplateVMID: b.TemplateVMID, TemplateNode: b.TemplateNode, TargetNode: b.State.Node, Storage: storage,
	})
	req.CardsOK = func(ctx context.Context, node string, cfg pve.VMConfig) error {
		if herr := nvidiaImageErr(ctx, ps, es, b.ImageSlug, pve.GPUMappings(cfg, es.PVEGPUAliasOf), node); herr != nil {
			return herr
		}
		return nil
	}
	return req
}

func (h *Handler) queueServerRebuild(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, u *user.User, cr *cloud.CloudResource, vm *pve.ClusterResource, tpl externalservice.PVETemplate, srcNode string, srcID int) error {
	nonce, err := randomHex(12)
	if err != nil {
		return err
	}
	b := serverRebuild{ID: cr.ID, ProjectID: proj.ID, ServiceID: es.ID, ExternalID: cr.ExternalID,
		TemplateNode: srcNode, TemplateVMID: srcID, ImageSlug: tpl.Slug, SeedInstance: "iid-" + nonce,
		By: u.Sub, ByName: u.FirstName, Credential: u.Credential, ServiceAccount: u.ServiceAccount}
	b.State, err = ps.PlanRebuild(ctx, h.rebuildRequest(ps, es, proj, &b), vm, nonce)
	if err != nil {
		return err
	}
	if h.serverRebuilds == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server rebuild worker is not ready")
	}
	if h.seeds != nil {
		seed, err := h.seeds.ForServer(ctx, es.ID, proj.ID, cr.ExternalID)
		if err != nil {
			return err
		}
		if seed != nil {
			b.OldSeedInstance, b.OldSeedVolume = seed.InstanceID, seed.ISO
		}
	}
	raw, _ := json.Marshal(serverRebuildPayload{RowID: cr.ID})
	err = h.serverRebuilds.DB().WithTx(ctx, func(tc context.Context) error {
		id, err := h.serverJobs.EnqueueTx(tc, durablejobs.ServerRebuild, nonce, raw, 20)
		if err != nil {
			return err
		}
		b.JobID = id
		if _, err = h.serverRebuilds.InsertOne(tc, b); err != nil {
			return err
		}
		return h.cloud.SetPowerTask(tc, cr.ID, rebuildFaultKey(id), false) // supersede a previous power task's fault
	})
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return errServerRebuilding
	}
	if err != nil {
		slog.Error("rebuild: could not queue the action", "server", cr.ID, "err", err)
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server rebuild could not be recorded. Try again")
	}
	stampRebuild(cr)
	return nil
}

func rebuildFaultKey(id string) string { return pve.UPID("rebuild:" + id).Digest() }

func stampRebuild(cr *cloud.CloudResource) {
	if srv, ok := cr.Data["server"].(map[string]any); ok {
		srv["status"] = "REBUILD"
		delete(srv, "fault")
	}
}

// Overlay API reads only: inventory and billing still use the VM's actual state.
func (h *Handler) stampServerRebuilds(ctx context.Context, projectID string, rows []*cloud.CloudResource) {
	if h.serverRebuilds == nil {
		return
	}
	var ids []string
	for _, row := range rows {
		if row.Type == cloud.TypeServer {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var builds []serverRebuild
	if err := h.serverRebuilds.Find(ctx, pgdoc.M{"projectId": projectID, "_id": pgdoc.M{"$in": ids}}, &builds); err != nil {
		return
	}
	active := make(map[string]bool, len(builds))
	for _, b := range builds {
		active[b.ID] = true
	}
	for _, row := range rows {
		if active[row.ID] {
			stampRebuild(row)
		}
	}
}

// rebuildVMs are the servers whose rebuild an action on cr clashes with: the server itself, or the one a volume is on
// and the one it goes to (target, a row id or a vmid).
func (h *Handler) rebuildVMs(ctx context.Context, cr *cloud.CloudResource, target string) []string {
	if cr.Type == cloud.TypeServer {
		return []string{cr.ExternalID}
	}
	v, _ := cr.Data["volume"].(map[string]any)
	refs := []string{strconv.Itoa(intAny(v["vmid"]))}
	if target != "" {
		if row := h.projectRow(ctx, &Project{ID: cr.ProjectID}, cloud.TypeServer, target); row != nil {
			target = row.ExternalID
		}
		refs = append(refs, plainVMID(target))
	}
	return refs
}

// admitRebuild keeps a rebuild and the longer actions on the same servers apart: it waits for those that run on one of
// vms, refuses them while one is rebuilt, and holds them until release. Other servers of the project are not affected.
func (h *Handler) admitRebuild(ctx context.Context, projectID, serviceID string, vms ...string) (work context.Context, release func(), err error) {
	return h.admitRebuildWait(ctx, time.Minute, projectID, serviceID, vms...)
}

// admitRebuildWait is admitRebuild with the time to wait for another action on the servers.
func (h *Handler) admitRebuildWait(ctx context.Context, wait time.Duration, projectID, serviceID string, vms ...string) (work context.Context, release func(), err error) {
	release = func() {}
	if h.serverRebuilds == nil {
		return ctx, release, nil
	}
	work = ctx
	if h.sdnLock != nil {
		slices.Sort(vms) // one order for all: a volume move holds two
		for _, vm := range slices.Compact(vms) {
			next, unlock, held, err := h.sdnLock.HoldWork(work, "pve-rebuild-admission/"+serviceID+"/"+vm, time.Minute, wait)
			if err == nil && !held {
				err = errServerActionBusy
			}
			if err != nil {
				release()
				return nil, nil, err
			}
			before := release
			work, release = next, func() { unlock(); before() }
		}
	}
	if err := h.refuseRebuildVM(work, projectID, serviceID, vms...); err != nil {
		release()
		return nil, nil, err
	}
	return work, release, nil
}

func (h *Handler) refuseRebuildVM(ctx context.Context, projectID, serviceID string, refs ...string) error {
	if h.serverRebuilds == nil {
		return nil
	}
	var b serverRebuild
	found, err := h.serverRebuilds.FindOne(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "externalId": pgdoc.M{"$in": refs}}, &b)
	if found {
		return errServerRebuilding
	}
	return err
}

// ServerRebuilding reports whether the server vmid is being rebuilt, for an operator's action.
func (h *Handler) ServerRebuilding(ctx context.Context, serviceID, vmid string) (bool, error) {
	if h.serverRebuilds == nil {
		return false, nil
	}
	var b serverRebuild
	return h.serverRebuilds.FindOne(ctx, pgdoc.M{"serviceId": serviceID, "externalId": vmid}, &b)
}

// isQuickAction: one call that no rebuild has to wait for, nor it for another action. The worker itself looks at the
// power state and at the running tasks before each change.
func isQuickAction(action string) bool {
	switch action {
	case "REMOTECONTROL", "SERIAL_CONSOLE", "RENAME": // power actions must serialize with an automatic restart
		return true
	}
	return false
}

func isRebuildRead(action string) bool {
	// Console ticket creation and operations on snapshots/backups are not reads.
	return action == "REFRESH" || cloudReadAction(action)
}

func rebuildProviderError(err error) error {
	var he *httpx.HTTPError
	if errors.As(err, &he) {
		if he.Status >= 500 {
			return errors.Join(pve.ErrRebuildUnsettled, err)
		}
		return &pve.ConflictError{Msg: he.Msg} // only the customer-facing text, not the backend cause
	}
	return err
}

func (h *Handler) runRebuildJob(ctx context.Context, j *durablejobs.Job) error {
	jobs := h.serverJobs
	var p serverRebuildPayload
	err := durablejobs.DecodePayload(j.Payload, &p, 0)
	if err == nil && p.RowID == "" {
		err = durablejobs.ErrPayload
	}
	if err != nil {
		return h.rejectRebuild(ctx, j, err)
	}
	var b serverRebuild
	found, err := h.serverRebuilds.Get(ctx, p.RowID, &b)
	if err != nil {
		return err
	}
	if !found || b.JobID != j.ID {
		return jobs.Complete(ctx, j, nil)
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if err != nil {
		return err
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusNotFound {
			return err
		}
		proj = &Project{ID: b.ProjectID}
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return err
	}
	req := h.rebuildRequest(ps, es, proj, &b)
	// During execution a temporary provider read failure is not proof of an
	// incompatible card or a vanished image. Admission still answers it.
	source, cards := req.SourceOK, req.CardsOK
	req.SourceOK = func(ctx context.Context) error { return rebuildProviderError(source(ctx)) }
	req.CardsOK = func(ctx context.Context, node string, cfg pve.VMConfig) error {
		return rebuildProviderError(cards(ctx, node, cfg))
	}

	req.CanStart = func(ctx context.Context) (bool, error) {
		current, err := h.svc.GetProjectByID(ctx, b.ProjectID)
		var he *httpx.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return refuseNewUsage(current) == nil, nil
	}
	ctx = h.bindServer(ctx, proj, b.ExternalID)
	if h.seeds != nil {
		req.Reseed = func(ctx context.Context, node string, vmid int, restore bool) error {
			return h.reseedRebuild(ctx, ps, es, &b, node, vmid, restore)
		}
	}
	if err := ps.ResumeRebuild(ctx, req, &b.State, func(ctx context.Context) error {
		return jobs.Checkpoint(ctx, j, func(tc context.Context) error {
			ok, err := h.serverRebuilds.Replace(tc, b.ID, &b)
			if err == nil && !ok {
				return durablejobs.ErrLeaseLost
			}
			return err
		})
	}); err != nil {
		return err
	}
	if h.seeds != nil { // a run died in its seed write, and the server was gone before the next one
		if err := h.seeds.artifacts.DropClaim(ctx, es.ID, b.seedOwner()); err != nil {
			return err
		}
	}
	row, err := h.cloud.FindByID(ctx, b.ID)
	if err != nil {
		return err
	}
	var replacement, old *cloud.CloudResource
	var live pve.VMConfig
	gone := false // the VM is not there any more, or is another one
	if row != nil {
		cfg, err := ps.C.GetVMConfigCurrent(ctx, b.State.Node, b.State.VMID)
		if err != nil {
			gone, _ = ps.C.VMIDFree(ctx, b.State.VMID)
		} else if gone = len(cfg) > 0 && !b.State.Matches(cfg); !gone {
			live = cfg
			vm, _ := h.pveRefreshServerRow(ctx, ps, proj, row)
			if b.State.OldRemoved {
				vs := ps.VolumeSyncProvider(h.pveRegion(proj, es), proj.ID, es.PVEVolumeProfileFunc())
				replacement = vs.RebuiltBootVolume(vm, cfg, &b.State)
			}
		}
	}
	// The project's volume rows. The disks of this rebuild are settled below in any case: the reconcile does not run while
	// another server cannot be read, and it leaves out a row that somebody else writes at the same time.
	if !h.ReconcileVolumeRows(ctx, ps, es, proj) && b.State.OldRemoved && row != nil && !gone && replacement == nil {
		return pve.ErrRebuildUnsettled
	}
	vol := ""
	if b.State.OldRemoved {
		vol, _, _ = strings.Cut(b.State.OldDisk, ",")
	} else if b.State.NewRemoved {
		vol = b.State.NewDisk
	}
	if vol != "" && !slices.ContainsFunc(pve.ParseDisks(live), func(d pve.VMDisk) bool { return d.VolID == vol }) {
		if old, err = h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, vol); err != nil {
			return err
		}
	}
	return jobs.Complete(ctx, j, func(tc context.Context) error {
		if old != nil && old.Type == cloud.TypeVolume && old.ProjectID == b.ProjectID {
			done, err := h.cloud.DeleteAndArchiveIfUnchanged(tc, old, time.Now().UTC())
			if err != nil {
				return err
			}
			if !done {
				if now, err := h.cloud.FindByID(tc, old.ID); err != nil {
					return err
				} else if now != nil {
					return pve.ErrRebuildUnsettled // written meanwhile: the next run reads it again
				}
			}
		}
		if replacement != nil {
			now := time.Now().UTC()
			replacement.ServiceID, replacement.CreatedAt, replacement.UpdatedAt = es.ID, &now, &now
			_, err := h.cloud.UpsertOwn(tc, replacement, pveCarryRowOnly)
			var held *cloud.ExternalIDHeldError
			if errors.As(err, &held) { // as pveUpsertRows: the sync writes it once the other project's row is retired
				slog.Warn("rebuild: another project's row holds the new disk's id", "volume", held.ExternalID, "heldBy", held.ProjectID)
			} else if err != nil {
				return err
			}
		}
		return h.endRebuild(tc, &b, proj, row)
	})
}

// endRebuild writes how the rebuild ended and lets the server go. It joins the caller's transaction.
func (h *Handler) endRebuild(tc context.Context, b *serverRebuild, proj *Project, row *cloud.CloudResource) error {
	if b.State.Fault != "" {
		if _, err := h.cloud.SetServerFault(tc, b.ID, rebuildFaultKey(b.JobID), b.State.Fault); err != nil {
			return err
		}
	}
	if h.audit != nil {
		if row == nil {
			row = &cloud.CloudResource{ID: b.ID, ExternalID: b.ExternalID, Type: cloud.TypeServer}
		}
		u := &user.User{Sub: b.By, FirstName: b.ByName, Credential: b.Credential, ServiceAccount: b.ServiceAccount}
		ev := newCloudResourceEvent(u, proj, "CLOUD_RESOURCE_ACTION", "REBUILD", row)
		ev.ResourceMetadata["jobId"] = b.JobID
		if b.State.Fault != "" {
			ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, b.State.Fault
		}
		if err := h.audit.Log(tc, ev); err != nil {
			return err
		}
	}
	if b.State.CutOff {
		if err := h.keepCutClone(tc, b.ServiceID, b.ProjectID, b.State.DonorID, b.TemplateNode, b.State.DonorName); err != nil {
			return err
		}
	}
	_, err := h.serverRebuilds.DeleteByID(tc, b.ID)
	return err
}

// rejectRebuild is Job.RejectPayload for a job that holds a server. When the wait for a newer worker is over, a rebuild
// that has changed nothing ends with a fault. One that has begun stays in the queue: only a worker that reads its
// payload can go on or go back, and it takes the job as any other once it is there.
func (h *Handler) rejectRebuild(ctx context.Context, j *durablejobs.Job, cause error) error {
	jobs := h.serverJobs
	code, delay := j.PayloadFailure(cause, slog.Default())
	if delay > 0 {
		return jobs.Defer(ctx, j, delay, code)
	}
	var b serverRebuild
	found, err := h.serverRebuilds.FindOne(ctx, pgdoc.M{"jobId": j.ID}, &b)
	if err != nil {
		return err
	}
	if found && (b.State.Step != "clone" || b.State.Pending) {
		if j.LastError != "rebuild_pending" {
			slog.Error("server rebuild: begun by another release, and no worker of that release took it", "job", j.ID, "server", b.ExternalID)
		}
		return jobs.Defer(ctx, j, 5*time.Minute, "rebuild_pending")
	}
	if found {
		row, err := h.cloud.FindByID(ctx, b.ID)
		if err != nil {
			return err
		}
		proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
		if err != nil {
			proj = &Project{ID: b.ProjectID}
		}
		b.State.Fault = "The rebuild did not start, and the server was not changed. Try again"
		if err := jobs.Checkpoint(ctx, j, func(tc context.Context) error { return h.endRebuild(tc, &b, proj, row) }); err != nil {
			return err
		}
	}
	return jobs.Fail(ctx, j, 0, true, code)
}

// seedOwner names the rebuild in its claim on the provider's seed writes.
func (b *serverRebuild) seedOwner() string { return "rebuild:" + b.JobID }

// reseedRebuild gives the server the seed of the new disk, or with restore that of the old one: cloud-init runs the
// tenant's user-data again under another instance-id. A run can be cut anywhere in it, so what is there is read first:
// the seed's row, and the CD the VM's config names. A URL seed is a row alone.
func (h *Handler) reseedRebuild(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, b *serverRebuild, node string, vmid int, restore bool) error {
	repo := h.seeds.artifacts
	ps.SeedArtifacts = repo
	want := b.SeedInstance
	if restore {
		want = b.OldSeedInstance
	}
	gaveUp := func(ctx context.Context, err error) error {
		if err == nil || ctx.Err() != nil || restore {
			return err
		}
		return errors.Join(pve.ErrRebuildSeedFailed, err)
	}
	seed, err := h.seeds.ForServer(ctx, es.ID, b.ProjectID, b.ExternalID)
	if err != nil || seed == nil && b.OldSeedInstance == "" {
		return err
	}
	if seed == nil || want == "" {
		return fmt.Errorf("%w: missing seed generation for the rebuild", pve.ErrRebuildUnsettled)
	}
	if seed.Mode == seedModeURL {
		return repo.LockedRows(ctx, es.ID, func(ctx context.Context) error {
			seed, err := h.seeds.ForServer(ctx, es.ID, b.ProjectID, b.ExternalID)
			if err != nil {
				return err
			}
			if seed == nil || seed.Mode != seedModeURL {
				return pve.ErrRebuildUnsettled
			}
			if seed.InstanceID == want {
				return nil
			}
			if restore {
				_, err := h.seeds.col.SetByID(ctx, seed.ID, pgdoc.M{"instanceId": want}, nil)
				return err
			}
			seed.InstanceID, seed.Node = want, node
			return gaveUp(ctx, h.pveWriteSeedLocked(ctx, ps, es, seed, ""))
		})
	}
	// attached is the seed's CD in the VM's config and its instance-id. A CD without a record is older than the rebuild.
	attached := func(ctx context.Context) (cd pve.SeedArtifact, err error) {
		cfg, err := ps.C.GetVMConfigCurrent(ctx, node, vmid)
		if err != nil {
			return cd, err
		}
		if !b.State.Matches(cfg) {
			return cd, pve.ErrOtherVM
		}
		volume := cfg.SeedCDVolume()
		if volume == "" {
			return cd, nil
		}
		cds, err := repo.ForSeed(ctx, es.ID, seed.ID)
		if err != nil {
			return cd, err
		}
		for _, cd := range cds {
			if cd.Volume != volume {
				continue
			}
			if cd.VMUUID != "" && cd.VMUUID != b.State.UUID || cd.State == "deleted" || cd.State == "emptied" {
				return pve.SeedArtifact{}, pve.ErrRebuildUnsettled
			}
			return cd, nil
		}
		if volume == b.OldSeedVolume {
			cd.Volume, cd.InstanceID = volume, b.OldSeedInstance
		}
		return cd, nil
	}
	cd, err := attached(ctx)
	if err != nil {
		return err
	}
	if cd.InstanceID == want && seed.InstanceID == want && seed.ISO == cd.Volume && !cd.MutationPending {
		return repo.DropClaim(ctx, es.ID, b.seedOwner()) // the run that wrote it can have died before it let go
	}
	err = repo.LockedBy(ctx, es.ID, b.seedOwner(), func(ctx context.Context) error {
		if seed, err = h.seeds.ForServer(ctx, es.ID, b.ProjectID, b.ExternalID); err != nil {
			return err
		}
		if seed == nil || seed.Mode != seedModeISO {
			return pve.ErrRebuildUnsettled
		}
		if cd, err = attached(ctx); err != nil {
			return err
		}
		if restore && (cd.Volume == "" || cd.InstanceID != want && cd.InstanceID != b.SeedInstance) {
			return fmt.Errorf("%w: cannot verify attached seed generation for rollback", pve.ErrRebuildUnsettled)
		}
		if cd.MutationPending { // attached by a run that did not get to say so
			if err := repo.Attached(ctx, &cd); err != nil {
				return err
			}
		}
		if cd.InstanceID != "" && (seed.InstanceID != cd.InstanceID || seed.ISO != cd.Volume) {
			seed.InstanceID, seed.ISO = cd.InstanceID, cd.Volume
			if err := h.seeds.put(ctx, seed); err != nil {
				return err
			}
			seed.readInstanceID = seed.InstanceID
		}
		if cd.InstanceID == want {
			return nil
		}
		unknown, err := repo.SettleSeed(ctx, ps.C, es.ID, b.ExternalID, b.State.UUID, seed.ID)
		if err != nil {
			return err
		}
		if unknown {
			return fmt.Errorf("%w: a write to the server's seed has no known end; operator reconciliation required", pve.ErrRebuildSeedFailed)
		}
		seed.InstanceID, seed.Node = want, node
		if err := h.pveWriteSeedLocked(ctx, ps, es, seed, ""); err != nil {
			if unknown, uerr := repo.ServerMutationUnknown(ctx, es.ID, b.ExternalID, b.State.UUID); unknown || uerr != nil {
				return errors.Join(err, uerr) // the next run looks at how that write ended
			}
			if pve.Busy(err) || pve.IsNodeUnreachable(err) { // nothing was written: the next run writes it
				return errors.Join(pve.ErrRebuildUnsettled, err)
			}
			return gaveUp(ctx, err)
		}
		return nil
	})
	if errors.Is(err, pve.ErrSeedOperationPending) { // another write's, whose process is gone: nothing of this rebuild waits
		return errors.Join(pve.ErrRebuildSeedFailed, err)
	}
	return err
}

func (r *ServerJobRunner) runRebuildOnce(ctx context.Context) (bool, error) {
	h := r.Handler
	if h.serverRebuilds == nil {
		return false, nil
	}
	j, err := r.Jobs.ClaimKinds(ctx, r.Lease, []string{durablejobs.ServerRebuild})
	if err != nil {
		return false, err
	}
	if j == nil {
		// Even repeated worker crashes cannot abandon a detached disk. ClaimDead
		// is only for expired leases, not jobs rejected by the payload decoder.
		var id string
		err := h.serverRebuilds.DB().Pool.QueryRow(ctx, `SELECT j.id::text FROM durable_job j JOIN "pveServerRebuild" b ON b.doc->>'jobId'=j.id::text
		 WHERE j.kind=$1 AND j.state='dead' AND j.last_error='lease_expired' ORDER BY j.finished_at LIMIT 1`, durablejobs.ServerRebuild).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		j, err = r.Jobs.ClaimDead(ctx, id, r.Lease)
		if err != nil || j == nil {
			return false, err
		}
	}
	return true, durablejobs.WithLease(ctx, r.Lease, func(ctx context.Context) error { return r.Jobs.Renew(ctx, j, r.Lease) }, func(work context.Context) error {
		err := h.runRebuildJob(work, j)
		if err == nil || work.Err() != nil || errors.Is(err, durablejobs.ErrLeaseLost) {
			return err
		}
		code := "rebuild_pending"
		switch {
		case errors.Is(err, pve.ErrRebuildHAHold):
			code = "rebuild_ha_stop"
		case !errors.Is(err, pve.ErrRebuildUnsettled):
			code = "rebuild_unreadable"
		}
		if code != "rebuild_pending" && j.LastError != code {
			slog.Warn("server rebuild observation failed", "job", j.ID, "err", err)
		}
		return r.Jobs.Defer(work, j, rebuildWait, code)
	})
}
