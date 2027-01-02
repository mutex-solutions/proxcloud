package project

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type GoLiveRequest struct {
	ID        string `json:"id"`
	Revision  int64  `json:"revision"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	FlavorID  string `json:"flavorId"`
	NetworkID string `json:"networkId"`
	Start     *bool  `json:"start,omitempty"`
}

// A disk file has no running source to stop or observe.
func (importFiles) checkStopped(context.Context, *Migration) error { return nil }

func (h *Handler) migrationNetwork(ctx context.Context, stage *pve.Staging, es *externalservice.ExternalService, proj *Project, id string, m *Migration) (*externalservice.PVEPublicNetwork, error) {
	bridge, he := h.pveResolveBridge(ctx, es, proj, map[string]any{"networkIds": []any{id}})
	if he != nil {
		return nil, he
	}
	if pve.IsCustomerGatewayVNet(bridge) {
		return nil, httpx.BadRequest("This network has its own gateway server. Choose another network for the imported or migrated server")
	}
	inactive := httpx.BadRequest("Choose an active network in this project")
	if bridge == "" {
		return nil, inactive
	}
	if err := stage.CheckTarget(ctx, proj.ID, bridge); pve.Unanswered(err) {
		return nil, upstreamErr(computeBackend, err)
	} else if err != nil {
		return nil, inactive
	}
	within := ""
	if m.Customer != nil {
		within = m.Customer.Subnet
	}
	n := m.Repair.Network
	mismatch := httpx.NewError(409, 409, "The repaired guest's address, prefix and gateway must match the network's static pool")
	if m.Repair.Status == "repaired" || n != nil {
		if n == nil || !n.valid() || m.Address != nil && m.Address.IP != n.Address {
			return nil, mismatch
		}
		within = netip.PrefixFrom(netip.MustParseAddr(n.Address), n.Prefix).Masked().String()
	} else if m.Address != nil {
		within = m.Address.IP
	}
	pool, err := h.serverIPPool(ctx, stage.Service, bridge, within)
	if err != nil {
		var he *httpx.HTTPError
		var conflict *pve.ConflictError
		if n != nil && errors.As(err, &he) && errors.As(he.Cause, &conflict) {
			return nil, mismatch
		}
		return nil, err
	}
	if pool == nil {
		if n != nil {
			return nil, mismatch
		}
		return nil, httpx.BadRequest("Choose a network without DHCP")
	}
	if n != nil {
		if _, prefix, ok := pool.Pool(); !ok || prefix != n.Prefix || pool.Gateway != n.Gateway || !pool.Offers(n.Address) {
			return nil, mismatch
		}
	}
	return pool, nil
}

// Match the exact allocation generation. Comparing the timestamp as a SQL
// timestamptz rounds the stored nanoseconds but truncates the bind parameter.
func (m *Migration) addressFilter() pgdoc.M {
	a := m.Address
	return pgdoc.M{"serviceId": m.ServiceID, "projectId": m.ProjectID, "serverId": strconv.Itoa(m.VM.VMID),
		"networkId": a.NetworkID, "nic": privateNIC, "ip": a.IP, "prefix": a.Prefix, "createdAt": a.CreatedAt.Format(time.RFC3339Nano)}
}

// Count the requested server in place of this copy's hold, not in addition to it.
func (h *Handler) migrationQuota(ctx context.Context, m *Migration, p *Project, es *externalservice.ExternalService, cpu, ram int) error {
	if h.pveReservations == nil {
		return errQuotaUsageUnavailable()
	}
	want := pveQuotaDemand{Servers: 1, DiskGb: m.diskGiB(), VCPUs: cpu, RAMMb: ram}
	if he := checkPVEQuota(pveQuotaLimits(p, es), want, func() (pveQuotaDemand, error) {
		u, err := h.pveQuotaUsage(ctx, p.ID, es.ID)
		u.Servers--
		u.DiskGb -= m.diskGiB()
		u.VCPUs -= m.VCPUs
		u.RAMMb -= m.RAMMb
		return u, err
	}, nil); he != nil {
		return he
	}
	return nil
}

func (h *Handler) GoLiveMigration(ctx context.Context, req GoLiveRequest) (*Migration, error) {
	if req.ID == "" || req.Revision < 1 || req.ProjectID == "" || req.FlavorID == "" || req.NetworkID == "" {
		return nil, httpx.BadRequest("Choose a migration, revision, project, flavor and network")
	}
	if he := vmNameErr(req.Name); he != nil {
		return nil, he
	}
	m, err := h.Migration(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	conflict := httpx.NewError(409, 409, "This action does not match the migration or its revision")
	if m.Customer != nil || m.Revision != req.Revision || m.State != "ready" || m.ProjectID != req.ProjectID {
		return nil, conflict
	}
	proj, err := h.migrationProject(ctx, m)
	if err != nil {
		return nil, err
	}
	es, ps, err := h.migrationProvider(ctx, m)
	if err != nil {
		return nil, err
	}
	fl, he := h.pveFlavorOf(ctx, req.FlavorID)
	if he != nil {
		return nil, he
	}
	if fl.GPUCount != 0 || fl.VCPUs <= 0 || fl.RAMMb <= 0 {
		return nil, httpx.BadRequest("Choose a CPU flavor")
	}
	// A refused start leaves the configured VM and address intact.
	if old := m.Target; old != nil && (old.Name != req.Name || old.FlavorID != req.FlavorID || old.NetworkID != req.NetworkID || m.VCPUs != fl.VCPUs || m.RAMMb != fl.RAMMb) {
		return nil, conflict
	}
	stage := &pve.Staging{Service: ps, VM: m.VM}
	// An interrupted Go live can have left its configure task. The worker checks the result.
	if t := m.VM.Task; t.Action != "configure" || t.Result != "" || t.UPID == "" {
		if _, err := stage.CheckStopped(ctx); pve.Unanswered(err) {
			return nil, upstreamErr(computeBackend, err)
		} else if err != nil {
			return nil, conflict
		}
	}
	ctx, unlock, err := h.lockSDN(ctx, ctx, SDNRequestWait)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pool, err := h.migrationNetwork(ctx, stage, es, proj, req.NetworkID, m)
	if err != nil {
		return nil, err
	}
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		return nil, err
	}
	if err := egressStore(h.cloud.DB()).Ensure(ctx); err != nil {
		return nil, err
	}
	if _, err := h.pveQuotaUsage(ctx, proj.ID, es.ID); err != nil {
		return nil, errQuotaUsageUnavailable()
	}
	look := ctx
	if m.Address == nil {
		if look, err = h.publicIPs.lookFirst(ctx, es.ID, pool.ID); err != nil {
			return nil, err
		}
	}
	db := h.migrations.DB()
	err = db.WithTx(look, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(es.ID, proj.ID)); err != nil {
			return err
		}
		ok, err := h.migrations.GetForUpdate(tc, req.ID, m)
		if err != nil {
			return err
		}
		if !ok || m.Revision != req.Revision || m.State != "ready" {
			return conflict
		}
		var current Project
		ok, err = h.svc.repo.col.GetForUpdate(tc, proj.ID, &current)
		if err != nil {
			return err
		}
		if !ok || !current.IsEnabled() || !current.HasService(es.ID) {
			return errProjectChanged
		}
		taken, err := db.C("cloudResource").Exists(tc, pgdoc.M{"serviceId": es.ID, "projectId": proj.ID, "type": cloud.TypeServer, "data.server.name": req.Name})
		if err != nil {
			return err
		}
		if !taken {
			taken, err = h.migrations.Exists(tc, pgdoc.M{"serviceId": es.ID, "projectId": proj.ID, "target.name": req.Name, "_id": pgdoc.M{"$ne": m.ID}, "state": pgdoc.M{"$nin": []string{"cancelled", "live"}}})
			if err != nil {
				return err
			}
		}
		if taken {
			return httpx.NewError(409, 409, "Choose an unused server name")
		}
		if err := h.migrationQuota(tc, m, &current, es, fl.VCPUs, fl.RAMMb); err != nil {
			return err
		}
		if m.Address == nil {
			server := strconv.Itoa(m.VM.VMID)
			if err := db.LockXact(tc, allocationLock(es.ID, server, privateNIC)); err != nil {
				return err
			}
			rows, err := h.publicIPs.ForServer(tc, es.ID, server)
			if err != nil {
				return err
			}
			if len(rows) != 0 {
				return httpx.NewError(409, 409, "This VM number still holds an address")
			}
			if n := m.Repair.Network; n != nil {
				// Claim only the address written to disk. The same key as Allocate
				// fences concurrent builds, without retrying on another address.
				errTaken := httpx.NewError(409, 409, "The repaired guest's address is already in use on this network")
				if inUse, err := h.publicIPs.inUse(tc, es.ID, pool.ID, server); err != nil {
					return err
				} else if slices.Contains(inUse, n.Address) {
					return errTaken
				}
				now := time.Now().UTC()
				m.Address = &PublicIP{ID: es.ID + "/" + pool.ID + "/" + n.Address, ServiceID: es.ID, NetworkID: pool.ID,
					IP: n.Address, Prefix: n.Prefix, ProjectID: proj.ID, ServerID: server, NIC: privateNIC, CreatedAt: &now}
				_, err = h.publicIPs.col.InsertOne(tc, m.Address)
				if pgdoc.IsDup(err) {
					return errTaken
				}
			} else {
				m.Address, err = h.publicIPs.Allocate(tc, es.ID, proj.ID, server, privateNIC, *pool)
			}
			if err != nil {
				return err
			}
		} else {
			// A refused start or an interrupted Go live can reuse only the original reservation.
			if m.Address.CreatedAt == nil {
				return conflict
			}
			_, held, err := h.publicIPs.col.FindOneForUpdate(tc, m.addressFilter(), &PublicIP{})
			if err != nil {
				return err
			}
			if !held {
				return httpx.NewError(409, 409, "The guest's address is no longer reserved for this VM")
			}
			if m.VM.Task.Action == "start" {
				m.VM.Task = pve.StagingTask{Action: "configure", Result: "ok"}
			}
		}
		m.State, m.Reason, m.Target = "going-live", "", &req
		m.VCPUs, m.RAMMb = fl.VCPUs, fl.RAMMb
		m.Revision++
		m.UpdatedAt = time.Now().UTC()
		if err := h.queueMigration(tc, m); err != nil {
			return err
		}
		_, err = h.migrations.Replace(tc, m.ID, m)
		return err
	})
	return m, err
}

func (h *Handler) goLiveStep(ctx context.Context, j *durablejobs.Job, m *Migration, stage *pve.Staging) error {
	es, ps, err := h.migrationProvider(ctx, m)
	if err != nil {
		return err
	}
	stage.Service = ps
	// Keep the originals until the guest has passed repair. Clear temporary
	// files before starting it, not as an unfenced side effect after handover.
	if m.Customer != nil && !m.Customer.Cleaned {
		if m.Repair.Status != "repaired" || !m.WasReady {
			return errMigrationChanged
		}
		if err := m.removeServerFiles(ctx, ps); err != nil {
			return err
		}
		if err := stage.Save(ctx, stage.VM); err != nil {
			return err
		}
	}
	if m.ServerID == "" {
		proj, err := h.migrationProject(ctx, m)
		if err != nil {
			return err
		}
		t, a := m.Target, m.Address
		if h.publicIPs == nil || a == nil || a.CreatedAt == nil || t == nil {
			return errMigrationChanged
		}
		if held, err := h.publicIPs.col.Exists(ctx, m.addressFilter()); err != nil || !held {
			return errMigrationChanged
		}
		requested := ""
		if m.Customer != nil {
			requested = m.Customer.Profile
		}
		profile, _ := es.PVEVolumeProfileFunc()(m.Node, m.Storage, requested)
		req := pve.CreateServerReq{ProjectID: proj.ID, Region: h.pveRegion(proj, es), Name: t.Name, ImageSlug: "import", Bridge: a.NetworkID,
			Spec: pve.ServerSpec{Slug: t.FlavorID, VCPUs: m.VCPUs, RAMMb: m.RAMMb, DiskGb: gibUp(m.VM.DiskBytes("virtio0")), StorageProfile: profile}}
		if m.VM.Task.Action != "start" {
			if m.Customer != nil && (!es.ServiceEnabledInRegion("compute", es.PVERegion()) || profile != requested) {
				return errMigrationChanged
			}
			pool, err := h.migrationNetwork(ctx, stage, es, proj, t.NetworkID, m)
			if err != nil {
				return err
			}
			if _, prefix, ok := pool.Pool(); !ok || prefix != a.Prefix || pool.ID != a.NetworkID || !pool.Offers(a.IP) {
				return errMigrationChanged
			}
			if reason, _, err := ps.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
				return errEgressNotEnforcing().WithCause(err)
			}
			req.SecurityGroups, err = ps.ServerSecurityGroups(ctx, proj.ID, nil, es.PVENetworkConfig().CIDRPool)
			if err != nil {
				return err
			}
			ipconfig := fmt.Sprintf("ip=%s/%d,gw=%s", a.IP, a.Prefix, pool.Gateway)
			mac := ""
			if n := m.Repair.Network; n != nil {
				mac = n.MAC
			}
			if err := stage.ConfigureServer(ctx, req, ipconfig, mac, m.CreatedAt.Unix()); err != nil {
				return err
			}
			proj, err = h.migrationProject(ctx, m)
			if err != nil {
				return err
			}
			if err := h.migrationQuota(ctx, m, proj, es, m.VCPUs, m.RAMMb); err != nil {
				return err
			}
			if err := stage.CheckTarget(ctx, proj.ID, req.Bridge); err != nil {
				return err
			}
			if err := (importFiles{ps.C}).checkStopped(ctx, m); err != nil {
				return err
			}
		}
		if t.Start == nil || *t.Start {
			if err := stage.Start(ctx); err != nil {
				return err
			}
		}
		rows, err := stage.ServerRows(ctx, req, es.PVEVolumeProfileFunc())
		if err != nil {
			return err
		}
		// Commit the ordinary rows and release the quota hold in the same
		// fenced checkpoint. From then on no replay enters the start path.
		if err := h.serverJobs.Checkpoint(ctx, j, func(tc context.Context) error {
			var serverID string
			for i := range rows {
				cr := &rows[i]
				cr.ServiceID = es.ID
				cr.PendingMigration = m.ID
				if m.Customer != nil && cr.Type == cloud.TypeServer {
					cr.ID = m.Customer.RowID
				}
				row, err := h.cloud.UpsertGeneration(tc, cr, m.VM.Replaces)
				if err != nil {
					return err
				}
				if cr.Type == cloud.TypeServer {
					// The number may have changed hands after admission. Publish
					// the new row without the previous VM's outbound policy.
					stale := pgdoc.M{"_id": egressID(es.ID, cr.ExternalID), "projectId": proj.ID, "vmUuid": pgdoc.M{"$ne": m.VM.UUID}}
					if _, err := egressStore(h.cloud.DB()).DeleteMany(tc, stale); err != nil {
						return err
					}
					serverID = row.ID
				}
			}
			m.ServerID = serverID
			return stage.Save(tc, stage.VM)
		}); err != nil {
			return err
		}
	}
	// A disable that gets the row first blocks the PUT. If it waits here,
	// its suspension walk sees the committed server and the project pool.
	// Recovery of a move that already happened never enters this gate.
	stage.GuardMove = func(ctx context.Context, move func(context.Context) error) error {
		return h.migrations.DB().WithTx(ctx, func(tc context.Context) error {
			var current Project
			ok, err := h.svc.repo.col.GetForUpdate(tc, m.ProjectID, &current)
			if err != nil {
				return err
			}
			if !ok || !current.IsEnabled() || !current.HasService(es.ID) || es.IsDisabled() {
				return pve.ErrStagingMoveRefused
			}
			return move(tc)
		})
	}
	if err := stage.MoveToProject(ctx, m.ProjectID); err != nil {
		var conflict *pve.ConflictError
		switch {
		case errors.Is(err, pve.ErrStagingMoveRefused):
			if m.Customer != nil {
				// No operator Go live button on a file create. Keep the row
				// fenced and retry only the move, never the start.
				if m.Reason == "" {
					m.Reason = "Waiting for the project pool. Check the project and pool permissions"
					if saveErr := h.saveMigration(ctx, j, m, false); saveErr != nil {
						return saveErr
					}
				}
				return err
			}
			m.HandoverRefused = true
			m.State, m.Reason = "attention", "The pool move was refused. Check the project, provider and pool permissions"
		case errors.As(err, &conflict):
			m.State, m.Reason = "attention", "Check the VM's pool, identity and configuration in Proxmox. Handover is not confirmed"
		default:
			return err // no proof of a conflict: read both pools again on recovery
		}
	}
	return nil
}

// A pool move can be visible before the worker saves its receipt. Prove the
// move now: deletion could otherwise erase the only evidence of ownership.
func (h *Handler) confirmMigration(ctx context.Context, cr *cloud.CloudResource) error {
	wait := httpx.NewError(409, 409, "The server handover is not confirmed yet")
	if h.migrations == nil {
		return wait
	}
	return h.migrations.DB().WithTx(ctx, func(tc context.Context) error {
		var m Migration
		ok, err := h.migrations.GetForUpdate(tc, cr.PendingMigration, &m)
		if err != nil {
			return err
		}
		if !ok || m.ServiceID != cr.ServiceID || m.ProjectID != cr.ProjectID || m.ServerID == "" || (cr.Type == cloud.TypeServer && m.ServerID != cr.ID) {
			return wait
		}
		if m.VM.HandedOver {
			cr.HandedOverAt = &m.UpdatedAt
			return nil // the worker just committed it
		}
		_, ps, err := h.migrationProvider(tc, &m)
		if err != nil {
			return err
		}
		stage := pve.Staging{Service: ps, VM: m.VM}
		confirmed, err := stage.ConfirmHandover(tc, m.ProjectID)
		if err != nil || !confirmed {
			return wait.WithCause(err)
		}
		m.VM.HandedOver = true
		if err := h.writeMigration(tc, &m); err != nil {
			return err
		}
		// The request may archive this very row before the next billing pass.
		cr.HandedOverAt = &m.UpdatedAt
		return nil
	})
}

// Network removal holds the same SDN lock as address assignment. Staging
// VMs are intentionally absent from a project's normal VnetInUse check.
func (h *Handler) checkMigrationNetwork(ctx context.Context, serviceID, bridge string) error {
	if h.migrations == nil {
		return nil
	}
	busy, err := h.migrations.Exists(ctx, pgdoc.M{"serviceId": serviceID, "address.networkId": bridge, "state": pgdoc.M{"$nin": []string{"cancelled", "live"}}})
	if busy {
		return httpx.NewError(409, 409, "A migration is using this network")
	}
	return err
}
