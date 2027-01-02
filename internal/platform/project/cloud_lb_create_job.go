package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The row is the durable list of completed slots. Only the next slot has an
// in-flight identity. Attaching it and clearing the attempt are one checkpoint.
type lbCreateBuild struct {
	ID               string           `json:"id"`
	JobID            string           `json:"jobId"`
	RowID            string           `json:"rowId"`
	ProjectID        string           `json:"projectId"`
	ServiceID        string           `json:"serviceId"`
	By               string           `json:"by"`
	ByName           string           `json:"byName"`
	Credential       string           `json:"credential,omitempty"`
	ByServiceAccount bool             `json:"byServiceAccount,omitempty"`
	Keyed            bool             `json:"keyed,omitempty"`
	Failure          string           `json:"failure,omitempty"`
	Attempt          *lbCreateAttempt `json:"attempt,omitempty"`
}

type lbCreateAttempt struct {
	BuildName   string              `json:"buildName"`
	Req         pve.CreateServerReq `json:"req"`
	Reservation string              `json:"reservation,omitempty"`
	Started     time.Time           `json:"started"`
	VMID        int                 `json:"vmid,omitempty"`
	UUID        string              `json:"uuid,omitempty"`
	Private     *PublicIP           `json:"private,omitempty"`
	Public      *PublicIP           `json:"public,omitempty"`
}

func (h *Handler) answerLBCreate(w http.ResponseWriter, ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, lb *loadBalancer) {
	now := time.Now().UTC()
	row := &cloud.CloudResource{ExternalID: "lb-" + lb.ID, ServiceID: es.ID, ProjectID: proj.ID, Region: h.pveRegion(proj, es),
		Type: cloud.TypeLoadBalancer, CreatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now}}
	attempt, _ := ctx.Value(createAttemptKey{}).(*createAttempt)
	build := lbCreateBuild{ID: row.ExternalID, ProjectID: proj.ID, ServiceID: es.ID, By: u.Sub, ByName: u.FullName(),
		Credential: u.Credential, ByServiceAccount: u.ServiceAccount, Keyed: attempt != nil && attempt.keyID != ""}
	// A first create can also be this installation's first cloud row.
	if err := h.cloud.Ensure(ctx); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		h.fail(w, err)
		return
	}
	err := h.lbBuilds.DB().WithTx(ctx, func(tc context.Context) error {
		var err error
		build.JobID, err = h.serverJobs.EnqueueTx(tc, durablejobs.LoadBalancerCreate, build.ID, []byte(`{}`), serverJobAttempts)
		if err != nil {
			return err
		}
		lb.CreateJob = build.JobID
		if err := setLBRow(row, lb); err != nil {
			return err
		}
		inserted, err := h.cloud.InsertIfAbsent(tc, row)
		if err != nil {
			return err
		}
		if !inserted {
			return durablejobs.ErrConflict
		}
		row, err = h.cloud.FindByServiceIDAndExternalID(tc, es.ID, row.ExternalID)
		if err != nil {
			return err
		}
		if row == nil {
			return cloud.ErrRowGone
		}
		build.RowID = row.ID
		if _, err := h.lbBuilds.InsertOne(tc, build); err != nil {
			return err
		}
		return h.bindQueuedCreate(tc, row, build.JobID, now)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	if attempt != nil {
		attempt.queued = true
	}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[cloud.CloudResource]{Data: row})
}

func (h *Handler) runLBCreate(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job) (err error) {
	defer lbRecover("tenant create", j.Key, &err)
	var b lbCreateBuild
	found, err := h.lbBuilds.Get(ctx, j.Key, &b)
	if err != nil {
		return jobs.Fail(ctx, j, serverJobRetry, false, "store_unavailable")
	}
	if !found {
		return jobs.Complete(ctx, j, nil)
	}
	if b.JobID != j.ID {
		return jobs.Fail(ctx, j, 0, true, "invalid_payload")
	}
	work, release, ok, err := h.lbBuildLock(ctx, b.ID)
	if err == nil && !ok && time.Since(j.CreatedAt) < serverJobGiveUp {
		return jobs.Defer(ctx, j, serverJobBusyWait, "build_busy")
	}
	if err != nil || !ok {
		return jobs.Fail(ctx, j, serverJobRetry, false, "build_lock_unavailable")
	}
	defer release()
	if b.Failure == "" {
		err := h.buildTenantLB(work, jobs, j, &b)
		if err == nil || work.Err() != nil || errors.Is(err, durablejobs.ErrLeaseLost) {
			return err // a lost acquisition leaves the attempt to the next one
		}
		if errors.Is(err, pve.ErrBuildBusy) && time.Since(j.CreatedAt) < serverJobGiveUp {
			return jobs.Defer(work, j, serverJobBusyWait, "build_busy")
		}
		cause := backendCause(err)
		slog.Warn("load balancer: tenant create did not finish", "job", j.ID, "lb", b.ID, "err", err, "cause", cause)
		var he *httpx.HTTPError
		// A host that does not answer refuses nothing: the next run places the VM again, on a host that is up.
		if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 || lbHostGone(cause) {
			return jobs.Fail(work, j, serverJobRetry, errors.Is(err, errLBProjectOff), "build_failed")
		}
		// Save only the tenant-facing message, never the provider's cause.
		b.Failure = he.Msg
		if err := jobs.Checkpoint(work, j, func(tc context.Context) error {
			_, err := h.lbBuilds.SetByID(tc, b.ID, pgdoc.M{"failure": b.Failure}, nil)
			return err
		}); err != nil {
			return err
		}
	}
	if err := h.finishLBCreate(work, jobs, j, &b); err != nil {
		// No new build after a refusal. The dead-job pass retries only cleanup.
		return errors.Join(err, jobs.Fail(work, j, 0, true, "build_refused"))
	}
	return nil
}

// lbHostGone says that a build ended because a host did not answer.
func lbHostGone(cause error) bool {
	return pve.IsNodeUnreachable(cause) || errors.Is(cause, pve.ErrNodeGone)
}

func (h *Handler) buildTenantLB(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *lbCreateBuild) error {
	row, lb, err := h.lbCreateRow(ctx, b)
	if err != nil {
		return err
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		return err
	}
	if !proj.HasService(b.ServiceID) || refuseNewUsage(proj) != nil {
		return errLBProjectOff
	}
	es, err := h.esSvc.Get(ctx, b.ServiceID)
	if err != nil {
		return err
	}
	if !es.IsProxmox() {
		return errLBProjectOff
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return err
	}
	pn := pveAllowedPublicNetwork(es, proj, lb.PublicNetworkID)
	if pn == nil || pn.Gateway == "" {
		return errors.New("the load balancer's public network is no longer available")
	}
	if lb.HA && len(lb.VIPs) == 0 {
		// The stable owner closes the window between allocation and saving the row.
		if err := h.lbFindVIP(ctx, es, proj, lb); err != nil {
			return err
		}
		if len(lb.VIPs) == 0 {
			held, err := h.publicIPs.ForServer(ctx, es.ID, LBAddressOwner(lb.ID))
			if err != nil || len(held) != 0 {
				return errors.Join(errors.New("the load balancer's VIP allocation cannot be identified"), err)
			}
			look, err := h.publicIPs.lookFirst(ctx, es.ID, pn.ID)
			if err != nil {
				return err
			}
			vip, err := h.pveTakePublicIP(look, proj, es, LBAddressOwner(lb.ID), pn, func(ctx context.Context, service, project, owner, nic string, network externalservice.PVEPublicNetwork) (vip *PublicIP, err error) {
				err = jobs.Checkpoint(ctx, j, func(tc context.Context) error {
					vip, err = h.publicIPs.Allocate(tc, service, project, owner, nic, network)
					return err
				})
				return vip, err
			})
			if err != nil {
				return err
			}
			lb.VIPs, lb.PublicIP = []string{vip.IP}, vip.IP
		}
		if err := h.lbWriteCreate(ctx, b, func(ctx context.Context, fn func(context.Context) error) error { return jobs.Checkpoint(ctx, j, fn) }, func(_ context.Context, _ *cloud.CloudResource, cur *loadBalancer) error {
			cur.VIPs, cur.PublicIP = lb.VIPs, lb.PublicIP
			return nil
		}); err != nil {
			return err
		}
		h.lbOwnAddressRows(ctx, es, proj, lb)
	}
	for (!lb.HA && lb.ServerID == "") || (lb.HA && len(lb.Appliances) < 2) {
		if err := h.buildTenantLBSlot(ctx, jobs, j, b, es, proj, ps, pn, lb); err != nil {
			return err
		}
		if _, lb, err = h.lbCreateRow(ctx, b); err != nil {
			return err
		}
	}
	if err := h.endLBCreate(ctx, jobs, j, b, proj, false); err != nil {
		return err
	}
	go h.lbConverge(context.WithoutCancel(ctx), es, proj, row.ExternalID)
	return nil
}

func (h *Handler) buildTenantLBSlot(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *lbCreateBuild, es *externalservice.ExternalService, proj *Project, ps *pve.Service, pn *externalservice.PVEPublicNetwork, lb *loadBalancer) error {
	checkpoint := func(ctx context.Context, fn func(context.Context) error) error { return jobs.Checkpoint(ctx, j, fn) }
	save := func(tc context.Context) error {
		ok, err := h.lbBuilds.Replace(tc, b.ID, b)
		if err == nil && !ok {
			return cloud.ErrRowGone
		}
		return err
	}
	var cr *cloud.CloudResource
	if a := b.Attempt; a != nil {
		var err error
		cr, err = h.resumeLBSlot(ctx, es, proj, ps, a)
		if err != nil {
			return err
		}
		if cr == nil {
			// Cleanup is already proven. Don't make a later attempt re-prove
			// it once another create can legitimately have this VMID.
			b.Attempt = nil
			if err := checkpoint(ctx, save); err != nil {
				return err
			}
		}
	}
	if cr == nil {
		pin, err := lbApplianceNode(ctx, ps, proj, lb)
		if err != nil {
			return err
		}
		ap := &pveAppliance{loadBalancerID: lb.ID, node: pin}
		u := &user.User{Sub: b.By, FirstName: b.ByName, ServiceAccount: b.ByServiceAccount, Credential: b.Credential}
		plan, _, release, err := h.pvePlanServer(ctx, u, proj, es, lbApplianceInput(es, lb), ap)
		if err != nil {
			return err
		}
		if plan.Req.Bridge != lb.NetworkID {
			release()
			return errors.New("the load balancer's tenant network changed")
		}
		a := &lbCreateAttempt{BuildName: pve.NewBuildName(), Req: plan.Req, Reservation: plan.ReservationID, Started: time.Now().UTC()}
		b.Attempt = a
		if err := checkpoint(ctx, save); err != nil {
			release()
			return err
		}
		plan.Req.BuildName = a.BuildName
		plan.Req.CloneIntent = func(ctx context.Context, vmid int) error {
			a.VMID = vmid
			return checkpoint(ctx, save)
		}
		plan.Req.Cloned = func(ctx context.Context, vmid int, uuid string) error {
			if uuid == "" { // CloneIntent already stored this number before dispatch.
				return nil
			}
			a.VMID, a.UUID = vmid, uuid
			return checkpoint(ctx, save)
		}
		plan.Req.Publish = func(ctx context.Context) error { return jobs.Checkpoint(ctx, j, nil) }
		ap.assignIP = func(ctx context.Context, vmid int, pool externalservice.PVEPublicNetwork) (*PublicIP, error) {
			owner := strconv.Itoa(vmid)
			ctx, err := h.publicIPs.lookFirst(ctx, es.ID, pool.ID)
			if err != nil {
				return nil, err
			}
			hold := func(tc context.Context) (err error) {
				a.Private, err = h.publicIPs.Allocate(tc, es.ID, proj.ID, owner, privateNIC, pool)
				return err
			}
			if lb.HA {
				err := jobs.Checkpoint(ctx, j, func(tc context.Context) error {
					if err := hold(tc); err != nil {
						return err
					}
					return save(tc)
				})
				return a.Private, err
			}
			if ctx, err = h.publicIPs.lookFirst(ctx, es.ID, pn.ID); err != nil {
				return nil, err
			}
			_, err = h.pveTakePublicIP(ctx, proj, es, owner, pn, func(ctx context.Context, service, project, owner, nic string, network externalservice.PVEPublicNetwork) (*PublicIP, error) {
				err := jobs.Checkpoint(ctx, j, func(tc context.Context) (err error) {
					if err := hold(tc); err != nil {
						return err
					}
					a.Public, err = h.publicIPs.AllocateBeforeRow(tc, service, project, owner, nic, network)
					if err != nil {
						return err
					}
					return save(tc)
				})
				return a.Public, err
			})
			return a.Private, err
		}
		ap.beforeBoot = func(ctx context.Context, ps *pve.Service, node string, vmid int, uuid string) error {
			if lb.HA {
				return h.lbPlugPairPublic(ctx, ps, es, proj, pn, lb, &lbAppliance{}, node, vmid, uuid)
			}
			nic, err := lbPublicNIC(ctx, ps, proj.ID, pn, node, vmid)
			if err != nil {
				return err
			}
			view := *lb
			view.PrivateIP, view.PrivatePrefix = a.Private.IP, a.Private.Prefix
			return lbConfigurePublic(ctx, ps, pn, &view, node, vmid, uuid, a.Public, nic)
		}
		if cr, err = h.pveRunPlan(ctx, ps, es, proj, plan, ap); err != nil {
			return err
		}
	}
	a := b.Attempt
	cr.ServiceID = es.ID
	h.pveArchiveStaleRow(ctx, cr, a.Started)
	h.forgetStaleEgress(ctx, es.ID, cr.ExternalID, a.Started)
	if err := h.lbWriteCreate(ctx, b, checkpoint, func(tc context.Context, _ *cloud.CloudResource, cur *loadBalancer) error {
		if _, err := h.cloud.UpsertOwn(tc, cr, pve.KeepRowIdentity); err != nil {
			return err
		}
		if err := h.releaseLBReservation(tc, a); err != nil {
			return err
		}
		cur.PrivatePrefix = a.Private.Prefix
		if cur.HA {
			server, _ := cr.Data["server"].(map[string]any)
			node := strAny(server["host"])
			if node == "" {
				node = a.Req.TargetNode
			}
			lbPutIn(cur, lbAppliance{ServerID: cr.ExternalID, Node: node, PrivateIP: a.Private.IP, State: lbAppBuilding})
		} else {
			cur.ServerID, cur.PrivateIP, cur.PublicIP = cr.ExternalID, a.Private.IP, a.Public.IP
		}
		b.Attempt = nil
		return save(tc)
	}); err != nil {
		return err
	}
	lb.ServerID = cr.ExternalID // single appliance's public-address owner
	h.lbOwnAddressRows(ctx, es, proj, lb)
	h.pveSyncVolumes(ctx, es, proj, cr.ExternalID)
	return nil
}

// A whole appliance is resumed only by its recorded SMBIOS UUID, final name,
// project pool and LB tag. Otherwise, prove the old build is gone before replacing it.
func (h *Handler) resumeLBSlot(ctx context.Context, es *externalservice.ExternalService, proj *Project, ps *pve.Service, a *lbCreateAttempt) (*cloud.CloudResource, error) {
	if a.UUID != "" && a.Private != nil {
		held, err := h.publicIPs.ForServer(ctx, es.ID, strconv.Itoa(a.VMID))
		if err != nil {
			return nil, err
		}
		if lbHoldsIP(held, a.Private) && (a.Public == nil || lbHoldsIP(held, a.Public)) {
			req := a.Req
			req.StillWanted = h.stillWanted(proj.ID)
			if cr, err := ps.ResumedServer(ctx, req, a.VMID, a.UUID); cr != nil || (err != nil && !errors.Is(err, pve.ErrBuildBusy)) {
				return cr, err
			}
		}
	}
	return nil, h.discardLBSlot(ctx, ps, a, false)
}

func (h *Handler) discardLBSlot(ctx context.Context, ps *pve.Service, a *lbCreateAttempt, dead bool) error {
	if err := ps.RemoveLBCreateSlot(ctx, a.Req, a.BuildName, a.VMID, a.UUID, dead); err != nil {
		return err
	}
	for _, ip := range []*PublicIP{a.Private, a.Public} {
		if ip == nil {
			continue
		}
		if ip.CreatedAt == nil {
			return pve.ErrBuildUnproven
		}
		// Match the stored JSON timestamp exactly. PostgreSQL time comparisons
		// round to microseconds, but this allocation identity keeps nanoseconds.
		if err := h.publicIPs.release(ctx, pgdoc.M{"_id": ip.ID, "projectId": ip.ProjectID, "serverId": ip.ServerID, "createdAt": ip.CreatedAt.Format(time.RFC3339Nano)}); err != nil {
			return err
		}
	}
	return h.releaseLBReservation(ctx, a)
}

func (h *Handler) releaseLBReservation(ctx context.Context, a *lbCreateAttempt) error {
	if h.pveReservations != nil && a.Reservation != "" {
		_, err := h.pveReservations.col.DeleteByID(ctx, a.Reservation)
		return err
	}
	return nil
}

func lbHoldsIP(held []PublicIP, expected *PublicIP) bool {
	for _, ip := range held {
		if ip.ID == expected.ID && ip.ProjectID == expected.ProjectID && ip.NIC == expected.NIC && ip.CreatedAt != nil && expected.CreatedAt != nil && ip.CreatedAt.Equal(*expected.CreatedAt) {
			return true
		}
	}
	return false
}

func (h *Handler) lbCreateRow(ctx context.Context, b *lbCreateBuild) (*cloud.CloudResource, *loadBalancer, error) {
	row, err := h.cloud.FindByID(ctx, b.RowID)
	if err != nil {
		return nil, nil, err
	}
	if row == nil || row.ProjectID != b.ProjectID || row.ServiceID != b.ServiceID || row.ExternalID != b.ID || row.Type != cloud.TypeLoadBalancer {
		return nil, nil, cloud.ErrRowGone
	}
	lb, err := lbOfRow(row)
	if err == nil && (lb.Cluster != nil || lb.CreateJob != b.JobID || "lb-"+lb.ID != b.ID) {
		err = cloud.ErrRowGone
	}
	return row, lb, err
}

// Take the LB lock before opening the job transaction: apply and tenant edits
// use the same lock, including while the first appliance of a pair serves.
func (h *Handler) lbWriteCreate(ctx context.Context, b *lbCreateBuild, tx func(context.Context, func(context.Context) error) error, change func(context.Context, *cloud.CloudResource, *loadBalancer) error) error {
	work, release, ok, err := h.lbLock(ctx, b.ID, lbLockWait)
	if err != nil {
		return err
	}
	if !ok {
		return pve.ErrBuildBusy
	}
	defer release()
	return tx(work, func(tc context.Context) error {
		row, lb, err := h.lbCreateRow(tc, b)
		if err != nil {
			return err
		}
		if err := change(tc, row, lb); err != nil {
			return err
		}
		if err := setLBRow(row, lb); err != nil {
			return err
		}
		saved, err := h.cloud.UpdateOwn(tc, row)
		if err == nil && saved == nil {
			return cloud.ErrRowGone
		}
		return err
	})
}

func (h *Handler) endLBCreate(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *lbCreateBuild, proj *Project, failed bool) error {
	tx := func(ctx context.Context, fn func(context.Context) error) error { return jobs.Complete(ctx, j, fn) }
	if failed {
		tx = func(ctx context.Context, fn func(context.Context) error) error {
			return h.lbBuilds.DB().WithTx(ctx, func(tc context.Context) error {
				if err := jobs.Checkpoint(tc, j, fn); err != nil {
					return err
				}
				return jobs.Fail(tc, j, 0, true, "cleaned_up")
			})
		}
	}
	return h.lbWriteCreate(ctx, b, tx, func(tc context.Context, row *cloud.CloudResource, lb *loadBalancer) error {
		lb.CreateJob = ""
		if !failed {
			lbUnsettle(lb) // the first configuration is still to come (lbConverge)
		}
		if failed {
			lb.Status, lb.StatusMessage = lbStatusError, b.Failure
			if lb.StatusMessage == "" {
				lb.StatusMessage = "The load balancer could not be built. Delete it and try again."
			}
		}
		if b.Keyed {
			if _, err := h.idempotency.SetFields(tc, pgdoc.M{"jobId": j.ID}, pgdoc.M{"expiresAt": time.Now().UTC().Add(idempotencyKept)}, nil); err != nil {
				return err
			}
		}
		if h.audit != nil {
			u := &user.User{Sub: b.By, FirstName: b.ByName, ServiceAccount: b.ByServiceAccount, Credential: b.Credential}
			ev := newCloudResourceEvent(u, proj, "CLOUD_RESOURCE_CREATE", "", row)
			ev.ResourceMetadata["jobId"] = j.ID
			if failed {
				ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, lb.StatusMessage
			}
			if err := h.audit.Log(tc, ev); err != nil {
				return err
			}
		}
		_, err := h.lbBuilds.DeleteByID(tc, b.ID)
		return err
	})
}

func (r *ServerJobRunner) cleanupDeadLBCreate(ctx context.Context) (bool, error) {
	h := r.Handler
	if h.lbBuilds == nil {
		return false, nil
	}
	var id string
	err := h.lbBuilds.DB().Pool.QueryRow(ctx, `SELECT j.id::text FROM durable_job j JOIN "pveLBCreate" b ON b.doc->>'jobId'=j.id::text
	 WHERE j.kind=$1 AND j.state='dead' AND j.last_error IS DISTINCT FROM 'cleaned_up' ORDER BY j.finished_at LIMIT 1`, durablejobs.LoadBalancerCreate).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	j, err := r.Jobs.ClaimDead(ctx, id, r.Lease)
	if err != nil || j == nil {
		return false, err
	}
	return true, durablejobs.WithLease(ctx, r.Lease, func(work context.Context) error { return r.Jobs.Renew(work, j, r.Lease) }, func(work context.Context) error {
		var b lbCreateBuild
		found, err := h.lbBuilds.Get(work, j.Key, &b)
		if err != nil || !found {
			return err
		}
		locked, release, ok, err := h.lbBuildLock(work, b.ID)
		if err != nil || !ok {
			return err
		}
		defer release()
		return h.finishLBCreate(locked, r.Jobs, j, &b)
	})
}

// finishLBCreate settles a refusal or exhausted job without adopting or starting a VM.
func (h *Handler) finishLBCreate(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, b *lbCreateBuild) error {
	if b.JobID != j.ID {
		return durablejobs.ErrConflict
	}
	_, lb, err := h.lbCreateRow(ctx, b)
	gone := errors.Is(err, cloud.ErrRowGone)
	if err != nil && !gone {
		return err
	}
	if a := b.Attempt; a != nil {
		if a.Req.ProjectID != b.ProjectID || "lb-"+a.Req.LoadBalancerID != b.ID {
			return pve.ErrBuildUnproven
		}
		es, err := h.esSvc.Get(ctx, b.ServiceID)
		if err != nil {
			return err
		}
		ps, err := h.pveFor(es)
		if err != nil {
			return err
		}
		if err := jobs.Checkpoint(ctx, j, nil); err != nil {
			return err
		}
		if err := h.discardLBSlot(ctx, ps, a, true); err != nil {
			// Keep the attempt and its address identities for another cleanup. The operator reads what it waits for.
			return fmt.Errorf("load balancer %s of project %s, unfinished VM %d (%s): %w", b.ID, b.ProjectID, a.VMID, a.BuildName, err)
		}
	}
	if gone {
		return h.lbBuilds.DB().WithTx(ctx, func(tc context.Context) error {
			if err := jobs.Fail(tc, j, 0, true, "cleaned_up"); err != nil {
				return err
			}
			_, err := h.lbBuilds.DeleteByID(tc, b.ID)
			return err
		})
	}
	proj, err := h.svc.GetProjectByID(ctx, b.ProjectID)
	if err != nil {
		proj = &Project{ID: b.ProjectID}
	}
	failed := lb.ServerID == "" || (lb.HA && len(lb.Appliances) < 2)
	return h.endLBCreate(ctx, jobs, j, b, proj, failed)
}
