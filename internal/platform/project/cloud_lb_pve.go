package project

// cloud_lb_pve.go — load balancers on a Proxmox provider. Each is a platform-owned HAProxy VM in the
// project's pool, with one NIC on a project network and one on a public network. The VM, its disk and
// its address are ordinary SERVER, VOLUME and FLOATING_IP rows, so the existing metering bills them
// and the project's quota counts them; the LOAD_BALANCER row only holds what the tenant configured.
// Config reaches the VM through the guest agent, whenever the row and what was last applied differ.
//
// A tenant names members by server only: the address comes from the platform's allocation table and
// must be on the balancer's own subnet, so no request can point a balancer at another project.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	lbDataKey = "loadbalancer"

	lbStatusBuild  = "BUILD"
	lbStatusActive = "ACTIVE"
	lbStatusDown   = "DOWN"
	lbStatusError  = "ERROR"

	// lbLockMaxFor is the longest anyone waits for a balancer's lock (lbEdit: a replace or a build that has to
	// write its step down).
	lbLockMaxFor = 3 * time.Minute
	// lbBuildTimeout is how long a new appliance gets to boot and install HAProxy.
	lbBuildTimeout = 20 * time.Minute
	// lbConvergeEvery paces the first config push after a create.
	lbConvergeEvery = 10 * time.Second
)

// lbLease is how long a balancer's lock (lb-<externalId>) lasts without its holder, who extends it while it works
// (lock.ShedLock.HoldWork). It was taken for three minutes whatever happened to the holder: a change the API was applying
// when it stopped went live 190 to 209 s later (v0.11.0-rc.2 drill, N3-9). With the cluster's converge lease
// (lbcLease) the same minute, both are free a minute after the stop.
var lbLease = time.Minute

// lbLockWait is how long an apply and a change wait for the lock.
var lbLockWait = 30 * time.Second

// lbLock takes a balancer's lock, waiting up to wait for it. Its holder reads, applies and saves the row with work, which
// ends when the lock is lost: the row is another writer's from then on, and what was read before is not written over it.
func (h *Handler) lbLock(ctx context.Context, externalID string, wait time.Duration) (work context.Context, release func(), acquired bool, err error) {
	return h.sdnLock.HoldWork(ctx, "lb-"+externalID, lbLease, wait)
}

// lbBuildLock is held by whoever builds appliances of a balancer, from the read of its row until the row names the new
// VM: a second builder would take the first one's hold on the quota (reservePVEServer), and take its VM for one that a
// stopped build left (lbRemoveLeft). Nobody waits for it, a build takes minutes. work ends when the lock is lost.
func (h *Handler) lbBuildLock(ctx context.Context, externalID string) (work context.Context, release func(), acquired bool, err error) {
	return h.sdnLock.HoldWork(ctx, "lb-build-"+externalID, lbLease, 0)
}

// lbRecover, deferred first in every goroutine that works on a balancer, turns a panic there into one error line, as
// the scheduler does for its jobs: nothing else recovers it, and it would end the API for everyone (issue #1195). err,
// when the work answers one, says that it failed.
func lbRecover(what, id string, err *error) {
	r := recover()
	if r == nil {
		return
	}
	slog.Error("load balancer: panic", "in", what, "id", id, "panic", r, "stack", string(debug.Stack()))
	if err != nil {
		*err = errors.New("the portal met an internal error; its log has the details")
	}
}

// loadBalancer is the row's data.loadbalancer.
type loadBalancer struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Status          string `json:"status"`
	StatusMessage   string `json:"statusMessage,omitempty"`
	ServerID        string `json:"serverId,omitempty"`
	NetworkID       string `json:"networkId"` // the vnet
	PublicNetworkID string `json:"publicNetworkId"`
	PublicIP        string `json:"publicIp,omitempty"`
	PrivateIP       string `json:"privateIp,omitempty"`
	PrivatePrefix   int    `json:"privatePrefix,omitempty"`
	AppliedHash     string `json:"appliedHash,omitempty"`
	// Converged is the last complete apply's proof for the current desired
	// configuration, not a synonym for ACTIVE or one appliance's AppliedHash.
	Converged bool `json:"converged"`
	// HTTPPolicyServed: an appliance may serve HTTP rules or cookies, also ones the row no longer holds. Set with the
	// first of them (lbOfRow) and cleared when a configuration without any has converged (setLBRow).
	HTTPPolicyServed bool `json:"httpPolicyServed,omitempty"`
	// CertGenerations, of a balancer on one VM: lbAppliance has what it says.
	CertGenerations map[string]int `json:"certGenerations,omitempty"`
	// CertsHeld: the last apply withheld a certificate. A cluster can still update other listeners.
	CertsHeld bool `json:"certsHeld,omitempty"`
	// HA: the balancer runs on two appliances (cloud_lb_pair_pve.go). A row without it is a single appliance.
	HA         bool          `json:"ha,omitempty"`
	NetworkRef string        `json:"networkRef,omitempty"` // the NETWORK the tenant picked, for a rebuild
	FlavorID   string        `json:"flavorId,omitempty"`
	CreateJob  string        `json:"jobId,omitempty"` // only while the durable create owns attachment
	VIPs       []string      `json:"vips,omitempty"`  // public addresses, owned by the balancer (LBAddressOwner)
	Appliances []lbAppliance `json:"appliances,omitempty"`
	Replacing  string        `json:"replacing,omitempty"` // when REPLACE_APPLIANCES started, RFC 3339
	// ReplaceFault is why the last replace stopped before its end, until the next one starts. StatusMessage is each
	// pass's to write again, so it cannot keep it.
	ReplaceFault string `json:"replaceFault,omitempty"`
	// Cluster: the balancer of a Kubernetes cluster's Services (cloud_lb_cluster_pve.go). Its spec is the platform's,
	// built from the state the cluster's controller sends; the tenant cannot change or delete it.
	Cluster *lbCluster `json:"cluster,omitempty"`
	pve.LBSpec
	// HeldSince is when a pass first found an appliance that could not take a change, RFC 3339; "" when none waits.
	// The appliances after it in the push order wait with it for lbHoldWindow from then (lbApplyPair).
	HeldSince string `json:"heldSince,omitempty"`
	// UnsettledSince is when the platform last got something to bring this balancer, RFC 3339; "" once an apply found it in
	// order (lbUnsettle).
	UnsettledSince string `json:"unsettledSince,omitempty"`
	// Left is the VM of a failed build that could not be removed, until Proxmox lists it, where its tag finds it, or its
	// id is free (lbLeftUnseen). A delete of the balancer waits for that.
	Left string `json:"left,omitempty"`
	// settled is the last pair apply's word that no appliance holds a VIP the row no longer lists.
	settled bool
	// waiting is the last apply's word that a change is still to reach an appliance that could not take it now, the first
	// configuration of one that still boots or installs among them: the platform tries again by itself (lbRetry).
	waiting bool
	// recheck is the last pair apply's word that a keepalived update is still to take effect on the standby, that the
	// appliances' roles were not clear, or that one gave no answer after everything else was done. The platform looks again as for waiting, but no change of the balancer waits for it:
	// it says nothing against converged.
	recheck bool
	// started is the last pair apply's word that it started the stopped VM of an appliance: it is DEGRADED until a later
	// apply reads that one.
	started bool
	// certGens is the generation of each certificate the last apply read for its config (lbApplyCerts).
	certGens map[string]int
}

// lbRender is the HAProxy config of the balancer: a cluster's gets the cluster's idle timeout (C5).
func lbRender(lb *loadBalancer) string {
	if lb.Cluster != nil {
		return pve.RenderClusterHAProxy(lb.LBSpec, lb.VIPs)
	}
	return pve.RenderHAProxyOn(lb.LBSpec, lb.VIPs)
}

// lbOfRow refuses a row with no id: an untagged VM's tag reads "" too, so such a row would match every one of them,
// as the owner of a tenant's server and as what a delete destroys.
func lbOfRow(cr *cloud.CloudResource) (*loadBalancer, error) {
	raw, err := json.Marshal(cr.Data[lbDataKey])
	if err != nil {
		return nil, err
	}
	var lb loadBalancer
	if err := json.Unmarshal(raw, &lb); err != nil {
		return nil, err
	}
	if lb.ID == "" {
		return nil, fmt.Errorf("load balancer row %s has no id", cr.ExternalID)
	}
	lb.HTTPPolicyServed = lb.mayServeHTTPPolicy() // before a writer takes the last rule off
	return &lb, nil
}

// lbsOfRows skips a row that cannot be read: it owns nothing.
func lbsOfRows(rows []cloud.CloudResource) []loadBalancer {
	var out []loadBalancer
	for i := range rows {
		if lb, err := lbOfRow(&rows[i]); err == nil {
			out = append(out, *lb)
		}
	}
	return out
}

// setLBRow stores lb on the row in the JSON-stable shape the cache needs.
func setLBRow(cr *cloud.CloudResource, lb *loadBalancer) error {
	// A partial writer (health, replacement, etc.) may invalidate a proof,
	// never invent one from cached status or from a previous generation.
	lb.Converged = lb.Converged && lbConfigurationCurrent(lb)
	lb.HTTPPolicyServed = lb.HTTPPolicyServed && !(lb.Converged && !lb.HasHTTPPolicy())
	raw, err := json.Marshal(lb)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	now := time.Now().UTC()
	if cr.UpdatedAt != nil && now.Before(*cr.UpdatedAt) {
		now = *cr.UpdatedAt // of a replica whose clock is ahead: Update drops an older write, without an error
	}
	cr.Data = map[string]any{lbDataKey: m}
	cr.UpdatedAt = &now
	return nil
}

// lbSave writes a row that must still exist: a delete that won the race stays deleted. It writes the whole row, so its
// caller has held lbLock since it read cr, and ctx is that lock's: a write of anyone else in between would be undone. A
// create takes lbEditRow: the sync's pass works on the row from the insert on.
func (h *Handler) lbSave(ctx context.Context, cr *cloud.CloudResource, lb *loadBalancer) error {
	if err := setLBRow(cr, lb); err != nil {
		return err
	}
	_, err := h.cloud.Update(ctx, cr)
	return err
}

// lbSiteWarnings says, before a load balancer is asked for, what this site lacks for one: each line is something
// the create refuses, and only the operator can change. The page shows them instead of letting the user find out one
// refusal at a time (UX 3 of the production acceptance). A catalog that cannot be read warns of nothing.
func (h *Handler) lbSiteWarnings(ctx context.Context, proj *Project, es *externalservice.ExternalService) []string {
	out := []string{}
	hasPublic := slices.ContainsFunc(es.PVENetworkConfig().PublicNetworks, func(pn externalservice.PVEPublicNetwork) bool {
		return publicNetworkAllowed(proj, es.ID, pn.ID)
	})
	if !hasPublic {
		out = append(out, "No public network is available to this project, and a load balancer takes its public address from one. Ask your operator to add a public network to the provider and to allow it for this project.")
	} else if herr := h.enforcePVEQuota(ctx, proj, es, pveQuotaDemand{FloatingIPs: 1}); herr != nil {
		out = append(out, "A load balancer takes one public address, and this project cannot take another ("+herr.Msg+"). Release an address or ask your operator to raise the public address quota.")
	}
	if h.pveFor == nil {
		return out
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return out
	}
	if missing, err := lbImageMissing(ctx, ps, es); err == nil && missing != "" {
		out = append(out, missing)
	}
	return out
}

// lbImageMissing names the image load balancers run on and what to do when the site's catalog does not have it, "" when
// it does.
func lbImageMissing(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) (string, error) {
	found, err := ps.C.Templates(ctx)
	if err != nil {
		return "", err
	}
	image := es.PVELoadBalancerImage()
	if slices.ContainsFunc(es.PVEImageCatalog(found), func(t externalservice.PVETemplate) bool { return t.Slug == image }) {
		return "", nil
	}
	return "The image a load balancer runs on, " + image + ", is not in this site's image catalog. Ask your operator to add it, or to name another Debian family image in the provider setting lbImage.", nil
}

// lbImageErr is the answer to a build of an appliance whose image was not found: a plain sentence for the tenant, also
// in the Events of a cluster's Services (lbBuildFault), with the image's name and what to do as its cause. The catalog
// is read again, because one that could not be read looks like one without the image.
func lbImageErr(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) *httpx.HTTPError {
	missing, err := lbImageMissing(ctx, ps, es)
	if err != nil || missing == "" {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The image load balancers run on could not be read. Try again in a moment.").WithCause(err)
	}
	return httpx.BadRequest("The image that load balancers run on is missing on this site, and only your operator can add it").WithCause(errors.New(missing))
}

func (h *Handler) pveCreateLoadBalancer(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, data map[string]any) {
	ctx := r.Context()
	name := strAny(data["name"])
	if !pve.LBNameOK(name) {
		h.fail(w, httpx.BadRequest("Load balancer names "+pve.LBNameRule))
		return
	}
	if h.publicIPs == nil || h.sdnLock == nil || (h.serverJobs != nil && (h.pveFor == nil || h.pveFlavors == nil)) {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Load balancers are not configured")
		return
	}
	pn := pveAllowedPublicNetwork(es, proj, strAny(data["publicNetworkId"]))
	if pn == nil {
		h.fail(w, httpx.BadRequest("Public network is not available"))
		return
	}
	if pn.Gateway == "" { // the public NIC carries the default route, see pvePublicNetworkAction
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "Public network "+pn.ID+" has no gateway"))
		return
	}
	bridge, herr := h.pveResolveBridge(ctx, es, proj, map[string]any{"networkIds": []any{strAny(data["networkId"])}})
	if herr != nil {
		h.fail(w, herr)
		return
	}
	if bridge == "" {
		h.fail(w, httpx.BadRequest("Select one of this project's networks for the load balancer"))
		return
	}
	if pve.IsCustomerGatewayVNet(bridge) {
		h.fail(w, httpx.BadRequest("This network has its own gateway server. Choose another network for the load balancer"))
		return
	}
	if ha, set := data["ha"].(bool); ha || !set { // a new balancer gets the pair unless the tenant says no
		h.pveCreateLBPair(w, r, u, proj, es, data, pn, bridge)
		return
	}
	flavorID := strAny(data["flavorId"])
	demand := pveQuotaDemand{FloatingIPs: 1}
	if h.serverJobs != nil {
		flavor, err := h.pveFlavors.Get(ctx, flavorID)
		if err != nil || flavor == nil || !flavor.Active {
			h.fail(w, httpx.BadRequest("Unknown flavor"))
			return
		}
		flavorID, demand = flavor.ID, lbDemand(flavor, 1)
	}
	if herr := h.enforcePVEQuota(ctx, proj, es, demand); herr != nil {
		h.fail(w, herr)
		return
	}
	id, err := randomHex(6)
	if err != nil {
		h.fail(w, err)
		return
	}
	if h.serverJobs != nil {
		h.answerLBCreate(w, ctx, u, proj, es, &loadBalancer{ID: id, Name: name, Status: lbStatusBuild,
			NetworkID: bridge, NetworkRef: strAny(data["networkId"]), PublicNetworkID: pn.ID, FlavorID: flavorID})
		return
	}
	// Held until the row names the VM: a VM that no row names is a stopped create's otherwise (lbTakeBack).
	work, built, ok, err := h.lbBuildLock(ctx, "lb-"+id)
	if err != nil || !ok {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Load balancers cannot be changed right now")
		return
	}
	defer built()
	// The row comes first: it is what a crash during the build leaves to find and delete the VM by.
	now := time.Now().UTC()
	row := &cloud.CloudResource{
		ExternalID: "lb-" + id, ServiceID: es.ID, ProjectID: proj.ID, Region: h.pveRegion(proj, es),
		Type: cloud.TypeLoadBalancer, CreatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now},
	}
	lb := &loadBalancer{ID: id, Name: name, Status: lbStatusBuild, NetworkID: bridge, PublicNetworkID: pn.ID,
		FlavorID: strAny(data["flavorId"])}
	if err := setLBRow(row, lb); err != nil {
		h.fail(w, err)
		return
	}
	markCreateDispatch(ctx, es.ID, cloud.TypeLoadBalancer, row.ExternalID)
	if row, err = h.cloud.Insert(ctx, row); err != nil {
		h.fail(w, err)
		return
	}
	appliance := &pveAppliance{
		loadBalancerID: id,
		beforeBoot: func(ctx context.Context, ps *pve.Service, node string, vmid int, uuid string) error {
			return h.lbPlugPublic(ctx, ps, es, proj, pn, lb, node, vmid, uuid)
		},
	}
	saved, berr := h.pveBuildServer(work, u, proj, es, map[string]any{
		"name":       "lb-" + name,
		"flavorId":   lb.FlavorID,
		"imageId":    es.PVELoadBalancerImage(),
		"networkIds": []any{strAny(data["networkId"])},
	}, appliance)
	if berr != nil {
		ctx := work // leave the row and any appliance to the next holder on lease loss
		if left := appliance.left; left != nil {
			// It may be up with these addresses, so they stay held. The row stays too: it is how the tenant gets rid
			// of the VM, whose tag hides it from Servers, and the sync brings it in line if it is healthy after all.
			lb.ServerID = strconv.Itoa(left.VMID)
			lb.Left = lb.ServerID
			lb.Status, lb.StatusMessage = lbStatusError, "The load balancer could not be built and its VM could not be removed. Delete this load balancer and create it again."
			if _, err := h.lbEditRow(ctx, es, row, func(cur *loadBalancer) { *cur = *lb }); err != nil {
				slog.Error("load balancer: save row after a failed build", "project", proj.ID, "err", err)
			}
			h.fail(w, berr)
			return
		}
		if lb.ServerID != "" {
			// The failed build released the address lbPlugPublic took. The row it wrote goes here. The address itself is not
			// released by vmid once more: that number may be another create's by now, whose address and row stay.
			if err := h.lbDropAddressRows(ctx, es, proj, lb.ServerID); err != nil {
				slog.Error("load balancer: drop the address row after a failed build", "project", proj.ID, "err", err)
			}
		}
		if err := h.cloud.DeleteAndArchive(ctx, row, time.Now().UTC()); err != nil {
			slog.Error("load balancer: drop row after a failed build", "project", proj.ID, "err", err)
		}
		h.fail(w, berr)
		return
	}
	lb.ServerID = saved.ExternalID
	// Nobody adds to the row before it names the VM, so what the build knows is all of it. A save that fails leaves the VM
	// to a later pass (lbTakeBack).
	if _, err := h.lbEditRow(work, es, row, func(cur *loadBalancer) { *cur = *lb }); err != nil {
		h.fail(w, err)
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", row)
	go h.lbConverge(context.WithoutCancel(ctx), es, proj, row.ExternalID)
	httpx.OK(w, *row)
}

// lbPlugPublic gives the appliance its public NIC before first boot, so it needs no reboot, which a
// server's public NIC does. Same rules as pvePublicNetworkAction: pinned before it is plugged, and the
// public side takes the default route.
func (h *Handler) lbPlugPublic(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, pn *externalservice.PVEPublicNetwork, lb *loadBalancer, node string, vmid int, uuid string) error {
	nic, err := lbPublicNIC(ctx, ps, proj.ID, pn, node, vmid)
	if err != nil {
		return err
	}
	id := strconv.Itoa(vmid)
	lb.ServerID = id
	ip, err := h.pveTakePublicIP(ctx, proj, es, id, pn, h.publicIPs.AllocateBeforeRow)
	if err != nil {
		return err
	}
	h.lbOwnAddressRows(ctx, es, proj, lb)
	held, err := h.publicIPs.ForServer(ctx, es.ID, id)
	if err != nil {
		return err
	}
	for _, row := range held {
		if row.NIC == "net0" && row.ProjectID == proj.ID {
			lb.PrivateIP, lb.PrivatePrefix = row.IP, row.Prefix
		}
	}
	if lb.PrivateIP == "" {
		return fmt.Errorf("load balancer: vm %d has no address on its network", vmid)
	}
	return lbConfigurePublic(ctx, ps, pn, lb, node, vmid, uuid, ip, nic)
}

func lbPublicNIC(ctx context.Context, ps *pve.Service, projectID string, pn *externalservice.PVEPublicNetwork, node string, vmid int) (string, error) {
	mgmt, err := ps.C.ManagementBridges(ctx, node)
	if err != nil {
		return "", err
	}
	if _, bad := mgmt[pn.ID]; bad {
		return "", httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Public network "+pn.ID+" is the Proxmox management bridge")
	}
	return ps.NewNIC(ctx, projectID, node, vmid, "virtio,bridge="+pn.ID+",firewall=1")
}

func lbConfigurePublic(ctx context.Context, ps *pve.Service, pn *externalservice.PVEPublicNetwork, lb *loadBalancer, node string, vmid int, uuid string, ip *PublicIP, nic string) error {
	err := ps.WhenFree(ctx, node, vmid, uuid, func() error {
		if err := ps.SetIPFilter(ctx, node, vmid, "net1", []string{ip.IP + "/32"}); err != nil {
			return err
		}
		up, err := ps.C.SetVMConfig(ctx, node, vmid, map[string]string{
			"net1":      nic,
			"ipconfig1": "ip=" + ip.IP + "/" + strconv.Itoa(ip.Prefix) + ",gw=" + pn.Gateway,
			"ipconfig0": "ip=" + lb.PrivateIP + "/" + strconv.Itoa(lb.PrivatePrefix),
		})
		if err == nil {
			err = ps.C.WaitTask(ctx, up)
		}
		return err
	})
	if err != nil {
		return err
	}
	lb.PublicIP = ip.IP
	return nil
}

// lbConverge pushes the first config as soon as the appliance can take it. When the time a build has is over it says so in
// the log, and the retries its last apply queued go on (pveLBApply). The sync's reconcile is the backstop after them. If this
// process dies first, ResumeLoadBalancers goes on.
func (h *Handler) lbConverge(ctx context.Context, es *externalservice.ExternalService, proj *Project, externalID string) {
	defer lbRecover("converge", externalID, nil)
	ctx, cancel := context.WithTimeout(ctx, lbBuildTimeout)
	defer cancel()
	for {
		status, err := h.pveLBApply(ctx, es, proj, externalID)
		if err != nil {
			slog.Warn("load balancer: apply", "project", proj.ID, "lb", externalID, "err", err)
		}
		if status == lbStatusActive || status == "" {
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("load balancer: a new load balancer is not ACTIVE in the time its build has; from here the platform's own retries, the next services sync and the next change go on with it",
				"project", proj.ID, "lb", externalID, "status", status)
			return
		case <-time.After(lbConvergeEvery):
		}
	}
}

// ReconcileLoadBalancers is the sync's pass over a provider's balancers: a member's server that left,
// a config not yet pushed, an appliance someone stopped.
func (h *Handler) ReconcileLoadBalancers(ctx context.Context, _ *pve.Service, es *externalservice.ExternalService) error {
	if h.sdnLock == nil {
		return nil
	}
	rows, err := h.cloud.FindByServiceAndType(ctx, es.ID, cloud.TypeLoadBalancer)
	if err != nil {
		return err
	}
	for i := range rows {
		// A cluster's balancer converges from its cluster's state, which checks the project itself. In the background:
		// a pass may build an appliance (up to lbBuildTimeout), which must not hold up the rest of the sync.
		if lb, err := lbOfRow(&rows[i]); err == nil && lb.Cluster != nil && h.lbGW != nil {
			go h.lbClusterConverge(context.WithoutCancel(ctx), lb.Cluster.ID, true)
			continue
		}
		proj, err := h.svc.GetProjectByID(ctx, rows[i].ProjectID)
		if err != nil {
			slog.Warn("load balancer: reconcile project", "project", rows[i].ProjectID, "err", err)
			continue
		}
		if _, err := h.pveLBApply(ctx, es, proj, rows[i].ExternalID); err != nil {
			slog.Warn("load balancer: reconcile", "project", proj.ID, "lb", rows[i].ExternalID, "err", err)
		}
	}
	return nil
}

// lbVMs indexes the cluster's VMs by vmid.
func lbVMs(ctx context.Context, ps *pve.Service) (map[string]pve.ClusterResource, error) {
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	out := make(map[string]pve.ClusterResource, len(rows))
	for _, r := range rows {
		if r.Type == "qemu" {
			out[strconv.Itoa(r.VMID)] = r
		}
	}
	return out, nil
}

// lbVMUnseen says that an appliance missing from the VM list is not known to be gone: a guest the platform's token
// does not see still holds its VMID (the token lost sight of the pool, or the VM was moved out of it), or Proxmox
// did not say. Only a free VMID proves a VM gone, as for a SERVER row (docs/vm-inventory-safety.md): the list is
// filtered by what the token may see, and a pass that read a filtered list as an absence would tell the tenant to
// delete, or to replace, a balancer that is serving. The services sync runs this pass whether or not it could prove
// the project's inventory, so the pass proves its one absence itself.
func lbVMUnseen(ctx context.Context, ps *pve.Service, serverID string) bool {
	id, err := strconv.Atoi(serverID)
	if err != nil {
		return false
	}
	free, err := ps.C.VMIDFree(ctx, id)
	return err != nil || !free
}

// lbLeftUnseen says that the VM of a failed build (loadBalancer.Left) is still neither listed nor known to be gone, and
// forgets it once it is one of the two, or when it never was more than a clone.
func (h *Handler) lbLeftUnseen(ctx context.Context, serviceID string, ps *pve.Service, vms map[string]pve.ClusterResource, lb *loadBalancer) bool {
	if _, listed := vms[lb.Left]; listed || !lbVMUnseen(ctx, ps, lb.Left) {
		lb.Left = ""
	} else if h.lbOnlyCloned(ctx, serviceID, lb, lb.Left) {
		slog.Error("load balancer: the VM of a failed build is not in the project's pool and never got an address, as a clone that was cut off. "+
			`The load balancer waits for it no more. Look at it in Proxmox (docs/cloud-integration.md, "A clone that was cut off")`,
			"alert", "pve_clone_left", "vmid", lb.Left, "lb", lb.ID)
		if lb.ServerID == lb.Left {
			lb.ServerID = ""
		}
		lb.Left = ""
	}
	return lb.Left != ""
}

// lbOnlyCloned says that id is the VM of a failed build (loadBalancer.Left) and that the build ended at its clone: an
// appliance holds an address under its number from before it gets its networks, its tag and the balancer's addresses, and
// until it is known to be gone. Before v0.20 such a clone was recorded as Left, and one that a crash of its node cut off
// stays hidden in no pool for ever.
func (h *Handler) lbOnlyCloned(ctx context.Context, serviceID string, lb *loadBalancer, id string) bool {
	if id == "" || id != lb.Left || h.publicIPs == nil {
		return false
	}
	held, err := h.publicIPs.ForServer(ctx, serviceID, id)
	return err == nil && len(held) == 0
}

// lbHostDown names a VM with the balancer's tag in the project's pool whose host is down, "" when there is none. The row
// need not name it: a replace of an earlier release took it out. It may still run there, with the balancer's addresses.
func lbHostDown(vms map[string]pve.ClusterResource, pool string, lb *loadBalancer) string {
	for id, vm := range vms {
		if vm.NodeDown && vm.Pool == pool && vm.Template != 1 && pve.LBOfTags(vm.Tags) == lb.ID {
			return id
		}
	}
	return ""
}

var errLBUnseen = httpx.NewError(http.StatusConflict, http.StatusConflict, "The platform cannot see a VM of this load balancer yet, so it cannot remove it. Try again in a moment. If this stays, ask your operator to check the permissions of the platform's Proxmox token")

// lbUnreached names a VM of the balancer that a delete does not reach and that is not known to be gone: one of more or of
// the appliances that is not listed while its number is held, or that is listed with the balancer's tag in another pool.
// "" when there is none.
func (h *Handler) lbUnreached(ctx context.Context, serviceID string, ps *pve.Service, pool string, lb *loadBalancer, more ...string) (string, error) {
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return "", err
	}
	for _, a := range lb.Appliances {
		more = append(more, a.ServerID)
	}
	for _, id := range more {
		i := slices.IndexFunc(rows, func(r pve.ClusterResource) bool { return strconv.Itoa(r.VMID) == id })
		if i < 0 && lbVMUnseen(ctx, ps, id) && !h.lbOnlyCloned(ctx, serviceID, lb, id) || i >= 0 && rows[i].Pool != pool && pve.LBOfTags(rows[i].Tags) == lb.ID {
			return id, nil
		}
	}
	return "", nil
}

// lbMemberAddress returns the address of a member's server if it may serve this balancer, "" if not.
// stamp "" accepts any VM, and is what a new member passes. It also returns the VM's current stamp.
func (h *Handler) lbMemberAddress(ctx context.Context, es *externalservice.ExternalService, proj *Project, lb *loadBalancer, pool string, vms map[string]pve.ClusterResource, serverID, stamp string) (string, string, error) {
	vm, listed := vms[serverID]
	cur, ok := lbMemberVM(vm, listed, pool, serverID, lb.ServerID, stamp)
	if !ok {
		return "", "", nil
	}
	held, err := h.publicIPs.ForServer(ctx, es.ID, serverID)
	if err != nil {
		return "", "", err
	}
	return lbMemberIP(held, proj.ID, lb), cur, nil
}

// lbMemberVM: a VM of this project's pool, not a template, not any balancer's appliance, and the very VM it was
// added as, since PVE reuses vmids.
func lbMemberVM(vm pve.ClusterResource, listed bool, pool, serverID, applianceID, stamp string) (string, bool) {
	if !listed || vm.Pool != pool || vm.Template == 1 || serverID == applianceID || pve.LBOfTags(vm.Tags) != "" {
		return "", false
	}
	cur := pve.CreatedStamp(vm.Tags)
	if vm.NodeDown { // all that its row says is that the VM exists: not gone, and not to be judged
		cur = stamp
	}
	return cur, stamp == "" || cur == stamp
}

// lbMemberIP is the server's platform-allocated address on the balancer's network and subnet. Never one
// the guest reports: a tenant controls that.
func lbMemberIP(held []PublicIP, projectID string, lb *loadBalancer) string {
	subnet, err := netip.ParsePrefix(lb.PrivateIP + "/" + strconv.Itoa(lb.PrivatePrefix))
	if err != nil {
		return ""
	}
	for _, row := range slices.Backward(held) { // the last one is the server's (find)
		if row.NIC != "net0" || row.ProjectID != projectID || row.NetworkID != lb.NetworkID {
			continue
		}
		if addr, err := netip.ParseAddr(row.IP); err == nil && subnet.Masked().Contains(addr) {
			return row.IP
		}
	}
	return ""
}

// lbNoHAProxyMsg answers GET_HEALTH when the appliance runs and its HAProxy does not.
const lbNoHAProxyMsg = "HAProxy is not running on the load balancer's VM. The platform starts it at its next pass"

// lbStuck: older than any create can take.
func lbStuck(cr *cloud.CloudResource) bool {
	return cr.CreatedAt != nil && time.Since(*cr.CreatedAt) > lbBuildTimeout
}

func lbHash(config string) string {
	sum := sha256.Sum256([]byte(config))
	return hex.EncodeToString(sum[:])
}

// pveLBApply brings one balancer in line with its row, and returns the status it ends on ("" = no such row, or a
// project that is not enabled). It is the only writer of what an appliance runs, one at a time per balancer. A change
// an appliance could not take now is tried again by the platform itself, every 20 s for two minutes (lbRetry), and
// after that at the next services sync or change, or check of the certificates when one is missing: the caller is
// answered at once, and the row says what waits and when it is tried again (lbRetrySays). An appliance of a pair whose
// stopped VM the apply started is looked at again in the same way, until the pair is whole.
func (h *Handler) pveLBApply(ctx context.Context, es *externalservice.ExternalService, proj *Project, externalID string) (string, error) {
	status, waiting, err := h.lbApplyOnce(ctx, es, proj, externalID)
	if waiting {
		h.lbApplyAgain(es, proj, externalID)
	}
	return status, err
}

// lbApplyAgain queues the platform's own retries (lbRetry) of a tenant's balancer, until a pass finds it ACTIVE with nothing
// waiting, or gone, or its project off. The reason a pass gives does not end them: a guest that boots answers before
// keepalived and HAProxy run, so the pass that meets it reads "keepalived is fault", or a push fails, and the pair is whole
// some seconds later.
//
// It takes over from a loop that runs, with all the tries: that one may have begun for something else, long before this
// change. With the few tries it has left it could end before lbHoldWindow is over, and the appliance that waits behind a
// silent one, the one that holds the address, would not get the change before the next services sync.
func (h *Handler) lbApplyAgain(es *externalservice.ExternalService, proj *Project, externalID string) {
	h.lbRetries.Delete(externalID)
	h.lbRetryApply(es, proj, externalID, nil)
}

// lbEnabledProject is the project as it is now, nil when it is suspended or on its way out: its appliances are not
// started and get no push. What the row holds by then is applied after the resume. Every apply asks it under the
// balancer's lock, so that no caller can forget to.
func (h *Handler) lbEnabledProject(ctx context.Context, proj *Project) (*Project, error) {
	if h.svc == nil {
		return proj, nil
	}
	cur, err := h.svc.GetProjectByID(ctx, proj.ID)
	if err != nil || cur.Status != StatusEnabled {
		return nil, err
	}
	return cur, nil
}

// errLBProjectOff ends an apply whose project was suspended, or began to be deleted, while it was at work.
var errLBProjectOff = errors.New("the project of the load balancer is not enabled any more")

// lbStillEnabled is asked again before each start of an appliance and each push: the reads before it can take long. A
// suspension committed right after it is no gap: the walk that pauses the VMs waits for the balancer's lock first
// (WaitForLoadBalancers), and a delete takes that lock itself.
func (h *Handler) lbStillEnabled(ctx context.Context, proj *Project) error {
	cur, err := h.lbEnabledProject(ctx, proj)
	if err == nil && cur == nil {
		err = errLBProjectOff
	}
	return err
}

// WaitForLoadBalancers returns when no apply that saw the project enabled is at work on one of its load balancers any
// more. The caller has stored that the project is not enabled: an apply that comes later finds that. So a VM that such
// an apply started is up by now, and a suspension that lists the VMs next pauses it too.
func (h *Handler) WaitForLoadBalancers(ctx context.Context, p *Project) error {
	if h.sdnLock == nil {
		return nil
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, p.ID, cloud.TypeLoadBalancer)
	if err != nil {
		return err
	}
	var errs []error
	for i := range rows {
		_, release, ok, err := h.lbLock(ctx, rows[i].ExternalID, lbLockMaxFor)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !ok:
			errs = append(errs, fmt.Errorf("load balancer %s stayed locked", rows[i].ExternalID))
		default:
			release()
		}
	}
	return errors.Join(errs...)
}

// lbApplyOnce is one apply under the balancer's lock. waiting: it left a change, or a first configuration, an appliance
// could not take now, an update of a standby or the appliances' roles are to be looked at again (recheck), an appliance of a
// pair is down only because it could not be read (lbUnreachable), or another apply holds the lock, which may have read a
// certificate before its new content was stored.
func (h *Handler) lbApplyOnce(ctx context.Context, es *externalservice.ExternalService, proj *Project, externalID string) (status string, waiting bool, err error) {
	return h.lbApplyWhen(ctx, es, proj, externalID, nil)
}

// lbApplyWhen is lbApplyOnce for a caller that decided on it before it had the lock: due, when there is one, is asked again
// of the row as it is under the lock, and without its yes nothing is done.
func (h *Handler) lbApplyWhen(ctx context.Context, es *externalservice.ExternalService, proj *Project, externalID string, due func(*loadBalancer) (bool, error)) (status string, waiting bool, err error) {
	ctx, release, ok, err := h.lbLock(ctx, externalID, lbLockWait)
	if err != nil {
		return lbStatusBuild, false, err
	}
	if !ok {
		return lbStatusBuild, true, nil // another apply is on it
	}
	defer release()
	if proj, err = h.lbEnabledProject(ctx, proj); err != nil {
		return lbStatusBuild, false, err
	} else if proj == nil {
		return "", false, nil
	}
	cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, externalID)
	if err != nil {
		return lbStatusBuild, false, err
	}
	if cr == nil || cr.Type != cloud.TypeLoadBalancer || cr.ProjectID != proj.ID {
		return "", false, nil
	}
	lb, err := lbOfRow(cr)
	if err != nil {
		return lbStatusError, false, err
	}
	if due != nil {
		if yes, err := due(lb); err != nil || !yes {
			return "", false, err
		}
	}
	// A balancer made before the row was written with the allocation gets it here, not at the next provider sync.
	h.lbOwnAddressRows(ctx, es, proj, lb)
	before, _ := json.Marshal(lb)
	err = h.lbApplyLocked(ctx, es, proj, cr, lb)
	off := errors.Is(err, errLBProjectOff)
	if off {
		err = nil
	}
	// An appliance the pass has just started, or whose guest agent does not answer yet, is back in a minute or so.
	waiting = lb.waiting || lb.recheck || slices.ContainsFunc(lb.Appliances, lbUnreachable)
	switch {
	case off || err != nil: // nothing new is known
	case waiting && lb.UnsettledSince == "":
		lbUnsettle(lb)
	case !waiting && lb.Converged:
		lb.UnsettledSince = ""
	}
	if after, _ := json.Marshal(lb); string(after) != string(before) { // what an appliance took is on the row either way
		if serr := h.lbSave(ctx, cr, lb); serr != nil && err == nil {
			err = serr
		}
	}
	if off {
		return "", false, err
	}
	return lb.Status, waiting, err
}

func (h *Handler) lbApplyLocked(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource, lb *loadBalancer) error {
	if lb.ServerID == "" && (lb.CreateJob != "" || (lb.Cluster == nil && lb.Status == lbStatusError && lb.Left == "")) {
		return nil // no appliance to converge; keep the create worker's outcome intact
	}
	if lb.HA {
		return h.lbApplyPair(ctx, es, proj, cr, lb)
	}
	wasConverged := lb.Converged
	lb.Converged = false
	lb.waiting = false
	if !lb.validHTTPPolicy() {
		return nil
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return lb.applianceErr(err)
	}
	vms, err := lbVMs(ctx, ps)
	if err != nil {
		return lb.applianceErr(err) // nothing is known, so nothing changes
	}
	h.lbLeftUnseen(ctx, es.ID, ps, vms, lb)
	if lb.ServerID == "" {
		if !lbStuck(cr) { // a create can be on it, also one of a replica of an earlier release, which takes no build lock
			return nil
		}
		if building, err := h.lbTakeBack(ctx, es, proj, ps, cr.ExternalID, lb); err != nil || building {
			return lb.applianceErr(err)
		}
	}
	vm, listed := vms[lb.ServerID]
	if lb.ServerID != "" && !listed && lbVMUnseen(ctx, ps, lb.ServerID) {
		lb.Status, lb.StatusMessage = lbStatusDown, "The platform cannot see the load balancer's VM, and changes nothing until it can."
		return nil
	}
	if lb.ServerID == "" || !listed || vm.Pool != ps.PoolFor(proj.ID) || (!vm.NodeDown && pve.LBOfTags(vm.Tags) != lb.ID) {
		lb.Status, lb.StatusMessage = lbStatusError, "The load balancer's VM is gone. Delete this load balancer and create it again."
		return nil
	}
	if vm.NodeDown {
		lb.Status, lb.StatusMessage = lbStatusDown, "The host of this load balancer is down"
		return nil
	}
	if lb.FlavorID == "" { // older single-appliance rows: the pool and balancer tag above identify the VM
		lb.FlavorID = pve.FlavorOfTags(vm.Tags)
	}
	// cluster/resources lags a just-started VM by seconds; what to do here depends on the state itself.
	if st, err := ps.C.GetVMStatus(ctx, vm.Node, vm.VMID); err != nil {
		return lb.applianceErr(err)
	} else if vm.Status = st.Status; st.QMPStatus == "paused" {
		vm.Status = "paused"
	}
	switch vm.Status {
	case "running":
	case "stopped":
		if err := h.lbStillEnabled(ctx, proj); err != nil {
			return err
		}
		lb.Status, lb.StatusMessage = lbStatusDown, "The load balancer's VM is stopped; starting it"
		if up, serr := ps.C.StartVM(ctx, vm.Node, vm.VMID); serr != nil {
			return lb.applianceErr(serr)
		} else if up != "" {
			return lb.applianceErr(ps.C.WaitTask(ctx, up))
		}
		return nil
	default: // paused with a suspended project, or in transition
		lb.Status, lb.StatusMessage = lbStatusDown, "The load balancer's VM is "+lb.applianceDetail(vm.Status, "not running")
		return nil
	}
	// A member whose server left drops out of the config but stays in the row, marked, for the tenant.
	pool := ps.PoolFor(proj.ID)
	for i := range lb.Pools {
		for j := range lb.Pools[i].Members {
			m := &lb.Pools[i].Members[j]
			addr, _, aerr := h.lbMemberAddress(ctx, es, proj, lb, pool, vms, m.ServerID, m.Stamp)
			if aerr != nil {
				return aerr
			}
			m.Missing = addr == ""
			if addr != "" {
				m.Address = addr
			}
		}
	}
	certs, ok := h.lbApplyCerts(ctx, proj, lb)
	config := pve.RenderHAProxy(lb.LBSpec)
	if !lb.httpConfigFits(config) {
		return nil
	}
	hash := lbHash(config)
	if lb.AppliedHash != "" && (!ok || (hash != lb.AppliedHash && lb.Status == lbStatusDown)) {
		// It serves the config of before, or should: nothing is pushed without the certificates, and a change may have to
		// wait. DOWN can be of the pass that started the VM, and it would stay for as long as that lasts.
		serving, why, err := ps.HAProxyServing(ctx, vm.Node, vm.VMID, lb.AppliedHash)
		why = lb.applianceDetail(why, "HAProxy is not serving the last configuration")
		if err != nil {
			slog.Warn("load balancer: state", "project", proj.ID, "lb", lb.ID, "err", lb.applianceErr(err))
			why = "The load balancer's VM does not answer"
		}
		switch {
		case serving:
			if lb.Status = lbStatusActive; ok {
				lb.StatusMessage = ""
			}
		case ok: // the message can be of the pass that started the VM too
			lb.Status, lb.StatusMessage = lbStatusDown, why+". The platform is loading the configuration again."
		case err == nil || lb.Status == lbStatusDown:
			lb.Status, lb.StatusMessage = lbStatusDown, lb.StatusMessage+". "+why
		}
	}
	if !ok { // the message is the one about the certificate
		return nil
	}
	if hash == lb.AppliedHash {
		// The recorded hash is the product's word that the appliance serves this config, so ask it. One that does
		// not (HAProxy stopped, or running the package's own config) is pushed again below, which starts HAProxy
		// with the config: it is the product's own service. No answer says nothing new. The same question covers
		// the certificate files the config names: HAProxy serves from memory while one is damaged or gone and would
		// not start again, so the push below writes it again while nothing is down yet.
		serving, why, err := ps.HAProxyServing(ctx, vm.Node, vm.VMID, hash, certs...)
		why = lb.applianceDetail(why, "HAProxy is not serving the last configuration")
		switch {
		case err != nil:
			slog.Warn("load balancer: state", "project", proj.ID, "lb", lb.ID, "err", lb.applianceErr(err))
			lb.waiting = !wasConverged // a change of the firewall rules alone has the same hash, and is still to come
			return nil
		case serving:
			// A sourceRanges-only update changes firewall rules without
			// changing HAProxy's hash. Reconcile before first certification
			// and whenever UPDATE_CONFIG has invalidated the prior proof.
			if !wasConverged {
				if err := h.lbStillEnabled(ctx, proj); err != nil {
					return err
				}
				if err := ps.SetLBRules(ctx, vm.Node, vm.VMID, lb.listenerRules(nil)); err != nil {
					return lb.applianceErr(err)
				}
			}
			lb.Status, lb.StatusMessage, lb.CertGenerations = lbStatusActive, "", lb.certGens
			lb.Converged = lbConfigurationCurrent(lb)
			return nil
		}
		slog.Warn("load balancer: the appliance does not serve what its row records; pushing it again", "project", proj.ID, "lb", lb.ID, "why", why)
		lb.Status, lb.StatusMessage = lbStatusDown, why+". The platform is loading the configuration again."
	}
	if err := h.lbStillEnabled(ctx, proj); err != nil {
		return err
	}
	if err := ps.SetLBRules(ctx, vm.Node, vm.VMID, lb.listenerRules(nil)); err != nil {
		return lb.applianceErr(err)
	}
	if lb.mayServeHTTPPolicy() {
		if err := h.lbStillEnabled(ctx, proj); err != nil {
			return err
		}
	}
	// Log the class, never the guest's words, which may quote a config.
	wrote, err := ps.PushHAProxy(ctx, vm.Node, vm.VMID, config, certs...)
	if wrote > 0 {
		slog.Info("load balancer: push taken", "lb", lb.ID, "vm", lb.ServerID, "push", "certificates", "role", "single", "position", 1, "of", 1)
	}
	if err = lbPushErr(lb, lb.ServerID, err); err != nil {
		held := errors.Is(err, pve.ErrLBNotReady)
		if held {
			slog.Warn("load balancer: push held", "lb", lb.ID, "vm", lb.ServerID, "push", "haproxy", "role", "single", "class", pve.LBHoldClass(err))
		} else {
			slog.Warn("load balancer: an appliance did not take a push; the reason is in the load balancer's status message", "lb", lb.ID, "vm", lb.ServerID,
				"push", "haproxy", "role", "single", "class", pve.LBHoldClass(err))
		}
		lb.waiting = held // for its first configuration too
		switch {
		case !held:
			lb.Status, lb.StatusMessage = lbStatusError, lbPushWhy(lb.ID, lb.ServerID, err)
		case lb.AppliedHash == "" && errors.Is(err, pve.ErrLBPackageDNS):
			lb.Status, lb.StatusMessage = lbInstallDNSStatus(lbStuck(cr), pve.LBPackageDNSWhy)
		case lbStuck(cr) && lb.AppliedHash == "":
			lb.Status, lb.StatusMessage = lbStatusError, "The load balancer's VM did not become ready. Its image needs the guest agent, and HAProxy and socat installed or reachable from its repositories."
		case lb.AppliedHash == "":
			lb.Status, lb.StatusMessage = lbStatusBuild, ""
		case hash != lb.AppliedHash && lb.Status == lbStatusDown: // the last config was found not served: the message says why
			lb.StatusMessage += " A change waits for the load balancer's VM: " + lbHeldWhy(err) + "; " + lbRetrySays() + "."
		case hash != lb.AppliedHash: // the last config is served meanwhile
			lb.StatusMessage = "A change waits for the load balancer's VM: " + lbHeldWhy(err) + ". The configuration of before the change is served meanwhile; " + lbRetrySays() + "."
		}
		return nil
	}
	slog.Info("load balancer: push taken", "lb", lb.ID, "vm", lb.ServerID, "push", "haproxy", "role", "single", "position", 1, "of", 1)
	lb.AppliedHash, lb.Status, lb.StatusMessage, lb.CertGenerations = hash, lbStatusActive, "", lb.certGens
	lb.Converged = lbConfigurationCurrent(lb)
	return nil
}

// pveLoadBalancerAction handles POST /cloud/{id}/action on a load balancer.
func (h *Handler) pveLoadBalancerAction(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	ctx := r.Context()
	switch action {
	case "UPDATE_CONFIG":
		if herr := lbClusterGuard(cr); herr != nil {
			h.fail(w, herr)
			return true
		}
		if herr := h.pveLBUpdateConfig(ctx, es, proj, cr, data); herr != nil {
			h.fail(w, herr)
			return true
		}
		if _, err := h.pveLBApply(ctx, es, proj, cr.ExternalID); err != nil {
			slog.Warn("load balancer: apply", "project", proj.ID, "lb", cr.ExternalID, "err", err)
		}
		// The one apply may have started a stopped appliance, which nothing looks at again for minutes: a certificate that is
		// not in service everywhere is brought as a replaced one is (lbCertTryNow says so).
		if due, err := h.lbCertsDue(ctx, proj.ID, es.ID, cr.ExternalID); err != nil {
			slog.Warn("load balancer: certificates after a change", "project", proj.ID, "lb", cr.ExternalID, "err", err)
		} else if due {
			h.lbCertDeliverSoon(context.WithoutCancel(ctx), proj, es.ID, cr.ExternalID)
		}
		fresh, err := h.lbReadAgain(ctx, es, proj, cr)
		if err != nil {
			h.fail(w, err)
			return true
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, fresh)
		httpx.OK(w, *fresh)
		return true
	case "REPLACE_APPLIANCES":
		if herr := h.pveLBReplace(ctx, u, es, proj, cr); herr != nil {
			h.fail(w, herr)
			return true
		}
		fresh, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, cr.ExternalID)
		if err != nil || fresh == nil {
			h.fail(w, httpx.NotFound("Resource not found"))
			return true
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, fresh)
		httpx.OK(w, *fresh)
		return true
	case "GET_HEALTH":
		lb, err := lbOfRow(cr)
		if err != nil {
			h.fail(w, err)
			return true
		}
		if lb.HA {
			out, herr := h.lbPairHealth(ctx, es, proj, lb)
			if herr != nil {
				h.fail(w, herr)
				return true
			}
			httpx.OK(w, out)
			return true
		}
		if lb.AppliedHash == "" {
			httpx.OK(w, map[string]any{"result": []pve.LBMemberHealth{}})
			return true
		}
		ps, err := h.pveFor(es)
		if err != nil {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
			return true
		}
		vm, err := ps.ResolveVM(ctx, proj.ID, lb.ServerID)
		if err != nil || vm == nil || vm.NodeDown || pve.LBOfTags(vm.Tags) != lb.ID {
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The load balancer's VM cannot be reached"))
			return true
		}
		health, notLoaded, err := ps.LBHealth(ctx, vm.Node, vm.VMID, lb.LBSpec)
		if errors.Is(err, pve.ErrLBNoHAProxy) { // the VM answered, HAProxy did not (drill N3-2)
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, lbNoHAProxyMsg))
			return true
		}
		if err != nil {
			slog.Warn("load balancer: health", "project", proj.ID, "lb", cr.ExternalID, "err", lb.applianceErr(err))
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The load balancer's VM did not answer"))
			return true
		}
		out := map[string]any{"result": health}
		lbHealthNotLoaded(out, lb.LBSpec, notLoaded)
		httpx.OK(w, out)
		return true
	}
	return false
}

// lbUDPNeedsPair is why a balancer cannot take spec: UDP listeners are served by keepalived and LVS, which only an
// appliance pair runs. "" when it can.
func lbUDPNeedsPair(spec pve.LBSpec, ha bool) string {
	if spec.HasUDP() && !ha {
		return "UDP needs a high-availability load balancer, on two appliances: this one runs on one VM. Create a load balancer with high availability for UDP listeners"
	}
	return ""
}

// lbSpecOfRequest reads the body of UPDATE_CONFIG: listeners and pools with every option of pve.LBSpec. A body from
// before v0.11.1, with the protocol on the pool alone, reads as it did. What the balancer cannot do is a 400 with
// the reason, a protocol the model knows and no appliance serves yet among them.
func lbSpecOfRequest(data map[string]any) (pve.LBSpec, error) {
	var spec pve.LBSpec
	if err := lbHTTPShape(data); err != nil {
		return spec, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return spec, err
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return spec, httpx.BadRequest("Listeners and pools do not have the expected shape")
	}
	if msg := spec.Validate(); msg != "" {
		return spec, httpx.BadRequest(msg)
	}
	return spec, nil
}

// lbExpectedConfig accepts the two values as read, not the desired-write shape. In particular a newly created
// balancer has null lists, and a configured one can show resolved member addresses and certificate filenames.
// Round-tripping through LBSpec without Validate catches unknown keys, missing required fields and wrong JSON
// types instead of silently dropping them. Validate then checks a separate typed copy, not the baseline itself.
func lbExpectedConfig(data map[string]any) (map[string]any, error) {
	value, present := data["expected"]
	if !present {
		return nil, nil
	}
	bad := httpx.BadRequest("expected must contain listeners and pools as read from data.loadbalancer")
	expected, ok := value.(map[string]any)
	if !ok || len(expected) != 2 {
		return nil, bad
	}
	raw, err := json.Marshal(expected)
	if err != nil {
		return nil, bad
	}
	var spec pve.LBSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, bad
	}
	canonical, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var shape map[string]any
	if err := json.Unmarshal(canonical, &shape); err != nil || !reflect.DeepEqual(expected, shape) {
		return nil, bad
	}
	if msg := spec.Validate(); msg != "" {
		return nil, httpx.BadRequest("expected: " + msg)
	}
	return expected, nil
}

// lbCheckExpected compares the row's read shape exactly. The caller holds the balancer lock from the read
// through the save; Validate's defaults and removal of platform fields must not affect this comparison.
func lbCheckExpected(cr *cloud.CloudResource, expected map[string]any) error {
	actual, _ := cr.Data[lbDataKey].(map[string]any)
	for key, want := range expected {
		if have, present := actual[key]; !present || !reflect.DeepEqual(have, want) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict,
				"The load balancer configuration changed since it was read. Read it again before updating.")
		}
	}
	return nil
}

// lbReadAgain reads the row of cr once more and answers 404 unless it is still the same tenant balancer of the project.
func (h *Handler) lbReadAgain(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) (*cloud.CloudResource, error) {
	fresh, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, cr.ExternalID)
	if err != nil {
		return nil, err
	}
	if !resourceOwnedBy(fresh, proj.ID) || fresh.ID != cr.ID || fresh.Type != cloud.TypeLoadBalancer {
		return nil, httpx.NotFound("Resource not found")
	}
	if herr := lbClusterGuard(fresh); herr != nil {
		return nil, herr
	}
	return fresh, nil
}

// pveLBUpdateConfig replaces a balancer's listeners, pools and members after checking every member. A change to or from
// HTTP rules or cookies needs expected, and new ones need the provider's offer (cloud_lb_http.go).
func (h *Handler) pveLBUpdateConfig(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource, data map[string]any) error {
	spec, err := lbSpecOfRequest(data)
	if err != nil {
		return err
	}
	expected, err := lbExpectedConfig(data)
	if err != nil {
		return err
	}
	pveFor := func() (*pve.Service, error) {
		ps, err := h.pveFor(es)
		if err != nil {
			return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "proxmox client not ready")
		}
		return ps, nil
	}
	var ps *pve.Service
	if expected == nil && !spec.HasHTTPPolicy() { // Keep the unguarded path's provider check in its original order.
		if ps, err = pveFor(); err != nil {
			return err
		}
	}
	ctx, release, ok, err := h.lbLock(ctx, cr.ExternalID, lbLockWait)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This load balancer is being changed. Try again in a moment")
	}
	defer release()
	fresh, err := h.lbReadAgain(ctx, es, proj, cr)
	if err != nil {
		return err
	}
	lb, err := lbOfRow(fresh)
	if err != nil {
		return err
	}
	if expected == nil && (spec.HasHTTPPolicy() || lb.HasHTTPPolicy()) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"A load balancer with HTTP rules or cookie sessions changes only from its current configuration. Read it, then send its listeners and pools as expected")
	}
	if err := lbCheckExpected(fresh, expected); err != nil {
		return err
	}
	adds := lbHTTPAdds(lb.LBSpec, spec)
	stillAllowed := func(ctx context.Context) error {
		if h.svc != nil { // a suspension or a delete can have begun since the request was let in
			if err := h.projectTakesUsage(ctx, proj.ID); err != nil {
				return err
			}
		}
		if !adds {
			return nil
		}
		return h.lbHTTPOffered(ctx, fresh.ServiceID)
	}
	if err := stillAllowed(ctx); err != nil {
		return err
	}
	if ps == nil {
		if ps, err = pveFor(); err != nil {
			return err
		}
	}
	if lb.PrivateIP == "" {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This load balancer is still being created")
	}
	vms, err := lbVMs(ctx, ps)
	if err != nil {
		next := &loadBalancer{LBSpec: spec}
		return upstreamErr(computeBackend, next.applianceErr(lb.applianceErr(err)))
	}
	pool := ps.PoolFor(proj.ID)
	for i := range spec.Pools {
		for j := range spec.Pools[i].Members {
			m := &spec.Pools[i].Members[j]
			addr, stamp, err := h.lbMemberAddress(ctx, es, proj, lb, pool, vms, m.ServerID, "")
			if err != nil {
				return err
			}
			if addr == "" {
				// One answer for "not yours" and "does not exist": a tenant learns nothing about the vmid.
				return httpx.BadRequest("Server " + m.ServerID + " is not a server on this load balancer's network and subnet")
			}
			m.Address, m.Stamp = addr, stamp
		}
	}
	if why := lbUDPNeedsPair(spec, lb.HA); why != "" {
		return httpx.BadRequest(why)
	}
	save := func(ctx context.Context) error {
		// The certificates a listener names must be the project's; their files' names go into the spec.
		_, certs, why, err := h.lbResolveCerts(ctx, proj.ID, nil, &spec, false)
		switch {
		case err != nil:
			return err
		case why == lbCertNoKeyMsg:
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, why)
		case why != "":
			return httpx.BadRequest(why)
		}
		if why, err := h.lbWaitingRefusal(ctx, proj.ID, lb.LBSpec, spec, certs); err != nil {
			return err
		} else if why != "" {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, why)
		}
		if why := lbHTTPUncovered(lb.LBSpec, spec, certs, time.Now()); why != "" {
			return httpx.BadRequest(why)
		}
		config := pve.RenderHAProxyOn(lbSpecOnceIssued(spec, certs), lb.VIPs)
		if spec.HasHTTPPolicy() && !pve.LBHTTPFits(config) {
			return httpx.BadRequest("This configuration is too large for a load balancer. Use fewer rules or members")
		}
		if len(config) > pve.LBMaxConfig || len(pve.RenderLVS(spec, lb.VIPs)) > pve.LBMaxConfig {
			return httpx.BadRequest("This configuration is too large for a load balancer. Use fewer members")
		}
		if err := stillAllowed(ctx); err != nil { // the reads since the first look can have taken long
			return err
		}
		lb.LBSpec, lb.Converged = spec, false
		lbUnsettle(lb) // before the apply: this process can end between the two
		return h.lbSave(ctx, fresh, lb)
	}
	if spec.HasTLS() && h.lbCerts != nil { // no certificate it names is deleted between the check and the save
		return h.lbCertsLocked(ctx, proj.ID, save)
	}
	return save(ctx)
}

// pveDeleteLoadBalancer destroys the appliance and what hangs off it; the caller archives the row. Only
// a VM carrying this balancer's tag goes: the stored vmid alone could name another VM since.
func (h *Handler) pveDeleteLoadBalancer(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) error {
	lb, err := lbOfRow(cr)
	if err != nil {
		return err
	}
	// No server saved yet: the create is still running, and a delete now would find no VM or miss it, then leave the
	// create to finish a VM with no balancer. A create that died frees the row once it cannot be running any more. A
	// pair's create is running until it has both appliances.
	if lb.Status == lbStatusBuild && (lb.ServerID == "" || (lb.HA && len(lb.Appliances) < 2)) && !lbStuck(cr) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This load balancer is still being created. Try again when it has its VM")
	}
	if h.pveFor == nil {
		return fmt.Errorf("proxmox service not configured")
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return err
	}
	ctx, release, ok, err := h.lbLock(ctx, cr.ExternalID, lbLockWait)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This load balancer is being changed. Try again in a moment")
	}
	defer release()
	fresh, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil || fresh == nil {
		return err
	}
	lb, err = lbOfRow(fresh)
	if err != nil {
		return err
	}
	if lb.CreateJob != "" {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "This load balancer is still being created. Try again when it has its VM")
	}
	return h.lbDestroyIdle(ctx, ps, es, proj, cr.ExternalID, lb)
}

// lbDestroyIdle is lbDestroy for a balancer nothing is being built for. The VM of a build at work, a replace's too, has
// no tag yet: it would be missed, and the quota it holds given back while it is being made. The lock says whether one is at
// work, and not the row's mark of a replace, which a portal that stopped leaves behind. The caller holds lbLock.
func (h *Handler) lbDestroyIdle(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, externalID string, lb *loadBalancer) error {
	work, built, ok, err := h.lbBuildLock(ctx, externalID)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "An appliance of this load balancer is being built. Try again in a few minutes")
	}
	defer built()
	return h.lbDestroy(work, ps, es, proj, lb)
}

// lbDestroy destroys every VM carrying the balancer's tag in the project's pool, then gives its addresses back and
// drops their rows. The caller holds lbBuildLock: lbDestroyIdle, or the create that failed.
func (h *Handler) lbDestroy(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, lb *loadBalancer) error {
	began := time.Now().UTC()
	vms, err := lbVMs(ctx, ps)
	if err != nil {
		return err
	}
	pool := ps.PoolFor(proj.ID)
	if vm, ok := vms[lb.ServerID]; ok && vm.Pool == pool && vm.NodeDown {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The host of this load balancer is down. Try again when it is back")
	}
	if id := lbHostDown(vms, pool, lb); id != "" { // before anything goes: the appliances that serve would be gone, and this one not
		slog.Warn("load balancer: the host of an appliance is down; the delete waits", "project", proj.ID, "lb", lb.ID, "vm", id, "node", vms[id].Node)
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The host of an appliance of this load balancer is down. Try again when it is back")
	}
	if id, err := h.lbUnreached(ctx, es.ID, ps, pool, lb, lb.ServerID, lb.Left); err != nil {
		return err
	} else if id != "" { // before anything goes: its addresses would be given to another customer while it runs
		slog.Warn("load balancer: the token does not see an appliance in the project's pool, and it is not known to be gone; the delete waits", "project", proj.ID, "lb", lb.ID, "vm", id)
		return errLBUnseen
	}
	var ids []string // the clones that stopped builds left come first: a refusal to remove one leaves the pair serving
	for id, vm := range vms {
		switch {
		case vm.Pool != pool || vm.Template == 1 || pve.LBOfTags(vm.Tags) != lb.ID:
		case pve.IsBuildName(vm.Name):
			ids = slices.Insert(ids, 0, id)
		default:
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if err := h.lbDestroyVM(ctx, es, proj, id, lb.ID); err != nil {
			return err
		}
	}
	if h.lbLeftUnseen(ctx, es.ID, ps, vms, lb) { // its address and its quota stay held, and the row stays to delete it by
		slog.Warn("load balancer: Proxmox does not list the VM of a failed build and does not say that its id is free; the delete waits", "project", proj.ID, "lb", lb.ID, "vm", lb.Left)
		return errLBUnseen
	}
	h.lbDropHold(ctx, es, proj, lb.ID)
	if lb.HA {
		// The VIPs are the balancer's, not a VM's: they go with it.
		return h.lbGiveBack(ctx, es, proj, LBAddressOwner(lb.ID))
	}
	// A VM someone else destroyed left its address behind, and the public address's row bills until the
	// next sample unless it goes now. A vmid another VM has since taken is that VM's, with what was allocated under it.
	if vm, listed := vms[lb.ServerID]; lb.ServerID != "" && (!listed || pve.LBOfTags(vm.Tags) == lb.ID) {
		if err := h.publicIPs.ReleaseServerBefore(ctx, es.ID, proj.ID, lb.ServerID, began); err != nil {
			return err
		}
		return h.lbDropAddressRows(ctx, es, proj, lb.ServerID)
	}
	return nil
}

// lbOwnAddressRows writes the FLOATING_IP row of each public address a tenant's balancer holds that has none
// (lbAddressRows, the row the provider sync makes): with the allocation, and at every pass for a balancer that is
// older than that. It was the sync's alone to write, so the tenant's list missed a live address for up to a sync
// interval, and a balancer made and deleted between two syncs was never listed or billed (lab drill of v0.11.1). A
// pair's addresses are the balancer's, a single VM's is its VM's. A failure is the next pass's or the sync's to
// mend: the allocation is the truth.
func (h *Handler) lbOwnAddressRows(ctx context.Context, es *externalservice.ExternalService, proj *Project, lb *loadBalancer) {
	owner := lb.ServerID
	if lb.HA {
		owner = LBAddressOwner(lb.ID)
	}
	if owner == "" || h.publicIPs == nil {
		return
	}
	if err := h.lbAddressRows(ctx, es, proj, owner); err != nil {
		slog.Warn("load balancer: floating IP rows of a balancer's addresses; the next pass or sync writes them", "project", proj.ID, "lb", lb.ID, "err", err)
	}
}

// lbGiveBack releases the addresses owner holds and archives their FLOATING_IP rows.
func (h *Handler) lbGiveBack(ctx context.Context, es *externalservice.ExternalService, proj *Project, owner string) error {
	if err := h.publicIPs.ReleaseServer(ctx, es.ID, owner); err != nil {
		return err
	}
	return h.lbDropAddressRows(ctx, es, proj, owner)
}

// lbReleaseLeftAddress gives back one address of a balancer that has no row: the services sync claimed it off the
// balancer's VMs after a restore of an older database, and there is no balancer to delete it with. The caller archives
// its FLOATING_IP row. A SERVER row counts like a VM: it goes only when its VM is proved gone, and the list of VMs may
// leave out one that the token does not see.
func (h *Handler) lbReleaseLeftAddress(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, lbID, network, ip string) error {
	conflict := func(msg string) error { return httpx.NewError(http.StatusConflict, http.StatusConflict, msg) }
	ctx, release, ok, err := h.lbLock(ctx, "lb-"+lbID, lbLockWait) // a cluster makes its balancer again under the same id
	if err != nil {
		return err
	}
	if !ok {
		return conflict("This load balancer is being changed. Try again in a moment")
	}
	defer release()
	lb, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, "lb-"+lbID)
	if err != nil {
		return err
	}
	if lb != nil {
		return conflict("This belongs to a load balancer. Change or delete the load balancer instead")
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeServer)
	if err != nil {
		return err
	}
	vms, err := lbVMs(ctx, ps)
	if err != nil {
		return err
	}
	var left []string
	for i := range rows {
		if srv, _ := rows[i].Data["server"].(map[string]any); strAny(srv["loadBalancerId"]) == lbID {
			left = append(left, rows[i].ExternalID)
		}
	}
	for id, vm := range vms {
		if vm.Pool == ps.PoolFor(proj.ID) && vm.Template != 1 && pve.LBOfTags(vm.Tags) == lbID && !slices.Contains(left, id) {
			left = append(left, id)
		}
	}
	if len(left) > 0 {
		slices.Sort(left)
		return conflict("Servers of a load balancer still use this address. Delete them first: " + strings.Join(left, ", "))
	}
	return h.publicIPs.release(ctx, pgdoc.M{"serviceId": es.ID, "projectId": proj.ID, "serverId": LBAddressOwner(lbID), "networkId": network, "ip": ip})
}

// lbDropAddressRows archives the FLOATING_IP rows of the addresses owner held and holds no more, which would bill until
// the next sample otherwise. The row of an address that is still allocated stays: owner can be a vmid that another
// create has taken since, with an address of its own.
func (h *Handler) lbDropAddressRows(ctx context.Context, es *externalservice.ExternalService, proj *Project, owner string) error {
	fips, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeFloatingIP)
	if err != nil {
		return err
	}
	held, err := h.publicIPs.ForServer(ctx, es.ID, owner) // after the rows: an allocation is there before its row
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, a := range held {
		live[FloatingIPRow(a, "").ExternalID] = true
	}
	for i := range fips {
		if fip, _ := fips[i].Data["floatingIp"].(map[string]any); strAny(fip["server_id"]) == owner && !live[fips[i].ExternalID] {
			if err := h.cloud.DeleteAndArchive(ctx, &fips[i], time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	return nil
}

// lbStopWhileDisabled: a suspended tenant keeps the right to stop what it pays for (allowedWhileDisabled), the appliance
// too. Nothing starts it while the project is DISABLED, and the sync does after the resume.
func lbStopWhileDisabled(proj *Project, cr *cloud.CloudResource, action string, data map[string]any) bool {
	action = cloudActionName(action, data)
	return proj.IsDisabled() && cr.Type == cloud.TypeServer && (action == "STOP" || action == "SHUTOFF" || action == "SHUTDOWN")
}

func pveGuardServerID(cr *cloud.CloudResource) string {
	switch cr.Type {
	case cloud.TypeServer:
		return cr.ExternalID
	case cloud.TypeVolume:
		vol, _ := cr.Data["volume"].(map[string]any)
		return strconv.Itoa(intAny(vol["vmid"]))
	case cloud.TypeFloatingIP:
		fip, _ := cr.Data["floatingIp"].(map[string]any)
		return strAny(fip["server_id"])
	}
	return ""
}

// pveApplianceGuard refuses a tenant's direct action on what makes up a balancer: its VM, its disk, its
// public address. They show up as ordinary rows because they bill as ordinary rows.
func (h *Handler) pveApplianceGuard(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) *httpx.HTTPError {
	var server *cloud.CloudResource
	switch cr.Type {
	case cloud.TypeBaremetalServer: // its external id names a rental, no VM
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"This is a rented physical server. The actions of a virtual server do not apply to it, and only its return ends the rental")
	case cloud.TypeLoadBalancer:
		return lbClusterGuard(cr)
	case cloud.TypeServer:
		server = cr
	}
	serverID := pveGuardServerID(cr)
	if serverID == "" || serverID == "0" {
		return nil
	}
	unreadable := httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Load balancers cannot be read right now")
	if server == nil {
		var err error
		if server, err = h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, serverID); err != nil {
			return unreadable
		}
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeLoadBalancer)
	if err != nil {
		return unreadable
	}
	if lb := lbOwnerOf(server, serverID, lbsOfRows(rows)); lb != nil {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"This belongs to load balancer "+lb.Name+". Change or delete the load balancer instead")
	}
	return nil
}

// owns: id is the balancer's VM, one of its appliances, or the owner of its VIPs.
func (lb *loadBalancer) owns(id string) bool {
	return id == lb.ServerID || (lb.HA && id == LBAddressOwner(lb.ID)) ||
		slices.ContainsFunc(lb.Appliances, func(a lbAppliance) bool { return a.ServerID == id })
}

// lbOwnerOf names the balancer a VM belongs to. The VM's row carries its tag from the first sample on, before the
// balancer's row knows its VM. A row without the tag on a vmid a balancer still names is a new server on the reused
// vmid. With no row yet, the balancer's own record is all there is.
func lbOwnerOf(server *cloud.CloudResource, serverID string, balancers []loadBalancer) *loadBalancer {
	tag := ""
	if server != nil {
		srv, _ := server.Data["server"].(map[string]any)
		tag = strAny(srv["loadBalancerId"])
	}
	for i := range balancers {
		lb := &balancers[i]
		if lb.ID == tag || (server == nil && lb.owns(serverID)) {
			return lb
		}
	}
	return nil // a tag with no balancer's row left is a VM nothing else can remove: it stays the tenant's to delete
}
