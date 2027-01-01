package project

// cloud_shares.go = the file share product on a TrueNAS provider: SHARE rows, cloud create/delete/actions, quota.
// The NAS sees clients by address, so an export lists the project's own addresses (shareNetworks). An address
// leaving the project goes off the exports BEFORE it can be reallocated to another tenant (withShareAccessRevoked).
// A provider's snatSources are added by truenas.Service on every export and are no tenant's to release.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/truenas"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func shareErr(err error) error {
	var conflict *externalservice.TrueNASOwnerConflictError
	if errors.As(err, &conflict) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "File share backend has multiple provider owners; ask the operator to attach only one provider for this NAS parent")
	}
	if errors.Is(err, truenas.ErrShare) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, strings.TrimPrefix(err.Error(), truenas.ErrShare.Error()+": "))
	}
	return upstreamErr("file server", err)
}

// shareNetworks lists what a project's clients look like to the NAS: its public addresses, its clusters' addresses on
// a shared worker pool, and its subnets. A cluster on a project network is covered by the subnet: listing its addresses
// too would keep them on the export after the subnet is freed for another tenant.
func (h *Handler) shareNetworks(ctx context.Context, p *Project) ([]string, error) {
	seen := map[string]bool{}
	computes, sharedPools, err := h.shareAddressSources(ctx, p)
	if err != nil {
		return nil, err
	}
	if h.publicIPs != nil {
		for _, svcID := range computes {
			ips, err := h.publicIPs.ForProject(ctx, svcID, p.ID)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if ip.onExport(sharedPools) {
					seen[ip.IP+"/32"] = true
				}
			}
		}
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, p.ID, cloud.TypeNetwork)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		for _, c := range networkCIDRs(&rows[i]) {
			seen[c] = true
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// shareAddressSources lists the project's compute providers and its shared worker pools, which together say which of its
// addresses an export can list.
func (h *Handler) shareAddressSources(ctx context.Context, p *Project) (computes []string, sharedPools map[string]bool, err error) {
	sharedPools = map[string]bool{}
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if es.IsProxmox() {
			computes = append(computes, svcID)
		}
		if es.IsKamaji() {
			if sw := es.KamajiConfig().Defaults.Shared; sw != nil {
				sharedPools[sw.Bridge] = true
			}
		}
	}
	return computes, sharedPools, nil
}

// shareReachWarnings says, before a share is made, that the project's private networks cannot mount it: the file
// server's address is inside a network a compute provider of the project drops tenant traffic to, which is its nodes'
// management networks and network.blockedCidrs (pve.ReconcileIsolation). A provider that cannot be read warns of
// nothing: the create still works, and the mount then says so.
func (h *Handler) shareReachWarnings(ctx context.Context, p *Project, nas *externalservice.ExternalService) []string {
	out := []string{}
	host := nas.TrueNASMountHost()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil || h.pveFor == nil {
		return out
	}
	computes, _, err := h.shareAddressSources(ctx, p)
	if err != nil {
		return out
	}
	for _, svcID := range computes {
		es, err := h.esSvc.Get(ctx, svcID)
		if err != nil || es == nil {
			continue
		}
		blocked := es.PVENetworkConfig().BlockedCIDRs
		if ps, err := h.pveFor(es); err == nil && ps != nil {
			if mgmt, _, err := ps.C.ManagementCIDRs(ctx); err == nil {
				blocked = append(mgmt, blocked...)
			}
		}
		if shareHostBlocked(ips, blocked) {
			return append(out, "Servers on this project's private networks cannot reach the file server "+host+
				": it is on a network this site keeps tenant networks out of. A share made here can be mounted only from a server with a public IP that has a route to it. Ask your operator.")
		}
	}
	return out
}

// shareHostBlocked: one of the file server's addresses is inside a blocked network (a CIDR or a single address).
func shareHostBlocked(ips []net.IP, blocked []string) bool {
	for _, b := range blocked {
		if !strings.Contains(b, "/") {
			b += "/32"
		}
		_, n, err := net.ParseCIDR(b)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// onExport says whether an export can list this address itself (shareNetworks).
func (p PublicIP) onExport(sharedPools map[string]bool) bool {
	return p.IsPublic() || (p.NIC == ReservedNIC && sharedPools[p.NetworkID])
}

// networkCIDRs lists every subnet of a NETWORK row.
func networkCIDRs(cr *cloud.CloudResource) []string {
	net, _ := cr.Data["network"].(map[string]any)
	var out []string
	if c, _ := net["cidr"].(string); c != "" {
		out = append(out, c)
	}
	if subs, ok := net["subnets"].([]any); ok {
		for _, v := range subs {
			if c, _ := v.(string); c != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

// shareAccessLockMaxFor bounds a crashed holder. The longest holder is a share create (SMB user + a permission job).
const shareAccessLockMaxFor = 5 * time.Minute

// lockShareAccess serialises what reads the project's addresses onto an export against what takes one away: without
// it a refresh running during a release writes the address straight back. Busy for 10 s = 409.
func (h *Handler) lockShareAccess(ctx context.Context, projectID string) (func(), error) {
	if h.sdnLock == nil {
		return func() {}, nil
	}
	release, ok, err := h.sdnLock.Wait(ctx, "share-access-"+projectID, shareAccessLockMaxFor, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if ok {
		return release, nil
	}
	return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "Another change to this project's file share access is in progress — retry in a moment")
}

// trueNASBindings lists attached NAS providers without imposing a global failure.
func (h *Handler) trueNASBindings(ctx context.Context, p *Project) ([]*externalservice.ExternalService, error) {
	var out []*externalservice.ExternalService
	for _, svcID := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, svcID)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if es.IsTrueNAS() {
			out = append(out, es)
		}
	}
	return out, nil
}

// trueNASServices is for whole-project export passes: validate all owners before
// the first export write. A direct share operation validates its own parent only.
func (h *Handler) trueNASServices(ctx context.Context, p *Project) ([]*externalservice.ExternalService, error) {
	out, err := h.trueNASBindings(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := externalservice.ValidateTrueNASOwners(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkShareOwner also covers direct create/action/delete paths, which select a
// provider without going through the automatic export reconciler.
func (h *Handler) checkShareOwner(ctx context.Context, p *Project, target *externalservice.ExternalService) error {
	services, err := h.trueNASBindings(ctx, p)
	if err != nil {
		return err
	}
	return externalservice.ValidateTrueNASOwner(target, services)
}

// reconcileShareExports brings every export of the project to its current addresses minus drop. Any failure is an
// error and the caller must not free the address. The caller holds the lock.
func (h *Handler) reconcileShareExports(ctx context.Context, p *Project, services []*externalservice.ExternalService, drop []string) error {
	networks, err := h.shareNetworks(ctx, p)
	if err != nil {
		return err
	}
	networks = slices.DeleteFunc(networks, func(n string) bool { return slices.Contains(drop, n) })
	for _, es := range services {
		if err := func() error {
			ts, err := es.TrueNASService()
			if err != nil {
				return err
			}
			defer ts.C.Close()
			cached, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeShare)
			if err != nil {
				return err
			}
			list, err := ts.List(ctx, p.ID)
			if err != nil {
				return err
			}
			// The export of a share that the list leaves out may still list the address.
			for i := range cached {
				if slices.ContainsFunc(list, func(s truenas.Share) bool { return s.Dataset == cached[i].ExternalID }) {
					continue
				}
				if err := ts.Gone(ctx, cached[i].ExternalID); err != nil {
					return fmt.Errorf("share %s: %w", cached[i].ExternalID, err)
				}
			}
			for i := range list {
				if list[i].ShareID == 0 { // no export, so none that lists an address
					continue
				}
				if !list[i].MapsRoot && ts.SameExport(list[i].Networks, networks) {
					continue
				}
				if err := ts.SetAccess(ctx, p.ID, list[i].Dataset, networks); err != nil {
					return err
				}
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
}

// withShareAccessRevoked takes drop off every export of the project, then runs release, the step that lets those
// addresses go to another tenant. Failing closed: if an export cannot be updated, release never runs and the address
// stays held. The sync retries the release of a destroyed VM's address, and a detach or network delete can be re-sent.
func (h *Handler) withShareAccessRevoked(ctx context.Context, projectID string, drop []string, release func() error) error {
	p, err := h.svc.GetProjectByID(ctx, projectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return release() // no project left to hold a share
	}
	if err != nil {
		return err
	}
	services, err := h.trueNASServices(ctx, p)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return release()
	}
	unlock, err := h.lockShareAccess(ctx, projectID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := h.reconcileShareExports(ctx, p, services, drop); err != nil {
		return fmt.Errorf("take the address off the file share exports: %w", err)
	}
	return release()
}

// guardAddressRelease takes the addresses among rows that an export can list off the exports, then runs release. An address
// no export can list has nothing to take off, so a broken NAS cannot hold it back. Failing to tell which is which refuses
// the release.
func (h *Handler) guardAddressRelease(ctx context.Context, projectID string, rows []PublicIP, release func() error) error {
	p, err := h.svc.GetProjectByID(ctx, projectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return release() // no project left to hold a share
	}
	if err != nil {
		return err
	}
	_, sharedPools, err := h.shareAddressSources(ctx, p)
	if err != nil {
		return err
	}
	var drop []string
	for _, row := range rows {
		if row.onExport(sharedPools) {
			drop = append(drop, row.IP+"/32")
		}
	}
	if len(drop) == 0 {
		return release()
	}
	return h.withShareAccessRevoked(ctx, projectID, drop, release)
}

// ReconcileShareAccess is the sync's backstop: exports drifted by hand, or left stale by a version before the release
// guard, come back to the project's addresses. A busy lock skips this project until the next cycle.
func (h *Handler) ReconcileShareAccess(ctx context.Context, projectID string) error {
	p, err := h.svc.GetProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	services, err := h.trueNASServices(ctx, p)
	if err != nil || len(services) == 0 {
		return err
	}
	unlock, err := h.lockShareAccess(ctx, projectID)
	if err != nil {
		return err
	}
	defer unlock()
	return h.reconcileShareExports(ctx, p, services, nil)
}

// shareQuotaCheck counts allocated space on this provider. Hold lockShareAccess through the row write.
func (h *Handler) shareQuotaCheck(ctx context.Context, p *Project, es *externalservice.ExternalService, exceptID string, addGiB int) error {
	limit := es.DefaultQuotaGiB()
	if limit <= 0 {
		return nil
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, p.ID, cloud.TypeShare)
	if err != nil {
		return err
	}
	used := 0
	for i := range rows {
		if rows[i].ServiceID != es.ID || rows[i].ExternalID == exceptID {
			continue
		}
		if sh, ok := rows[i].Data["share"].(map[string]any); ok {
			used += intAny(sh["sizeBytes"]) >> 30
		}
	}
	if used+addGiB > limit {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			fmt.Sprintf("Quota exceeded for file shares: %d GB allocated, %d GB requested, limit %d GB", used, addGiB, limit))
	}
	return nil
}

func (h *Handler) shareCreate(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, req providers.CreateRequest) {
	ctx := r.Context()
	if req.Type != cloud.TypeShare {
		h.fail(w, httpx.BadRequest("This provider serves file shares only"))
		return
	}
	sizeGiB, herr := wholeField(req.Data["sizeGb"], "sizeGb")
	if herr != nil {
		h.fail(w, herr)
		return
	}
	if err := h.checkShareOwner(ctx, proj, es); err != nil {
		h.fail(w, shareErr(err))
		return
	}
	name, _ := req.Data["name"].(string)
	protocol, _ := req.Data["protocol"].(string)
	unlock, err := h.lockShareAccess(ctx, proj.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	defer unlock()
	if err := h.shareQuotaCheck(ctx, proj, es, "", sizeGiB); err != nil {
		h.fail(w, err)
		return
	}
	networks, err := h.shareNetworks(ctx, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(networks) == 0 {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "Create a network or attach a public IP first: the share is limited to this project's addresses"))
		return
	}
	ts, err := es.TrueNASService()
	if err != nil {
		h.fail(w, err)
		return
	}
	defer ts.C.Close()
	markCreateDispatch(ctx, es.ID, cloud.TypeShare, "")
	sh, err := ts.Create(ctx, proj.ID, name, protocol, sizeGiB, networks)
	if err != nil {
		h.fail(w, shareErr(err))
		return
	}
	now := time.Now().UTC()
	saved, err := h.cloud.Insert(ctx, &cloud.CloudResource{
		ServiceID: es.ID, ProjectID: proj.ID, Region: es.CephRegion(), Type: cloud.TypeShare,
		ExternalID: sh.Dataset, Data: ts.ShareData(proj.ID, sh), CreatedAt: &now, UpdatedAt: &now,
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", saved)
	out := *saved
	if sh.Password != "" {
		// Shown once: the row never holds it.
		data := map[string]any{"share": map[string]any{}}
		for k, v := range saved.Data["share"].(map[string]any) {
			data["share"].(map[string]any)[k] = v
		}
		data["share"].(map[string]any)["password"] = sh.Password
		out.Data = data
		w.Header().Set("Cache-Control", "no-store")
	}
	httpx.OK(w, out)
}

func (h *Handler) shareDelete(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) error {
	if err := h.checkShareOwner(ctx, proj, es); err != nil {
		return shareErr(err)
	}
	ts, err := es.TrueNASService()
	if err != nil {
		return err
	}
	defer ts.C.Close()
	if err := ts.Delete(ctx, proj.ID, cr.ExternalID); err != nil {
		return shareErr(err)
	}
	return nil
}

// shareAction: EXTEND {sizeGb} sets the allocated size (either way, above usage), REFRESH_ACCESS re-reads the
// project's addresses onto the export, RESET_PASSWORD issues a new SMB password.
func (h *Handler) shareAction(w http.ResponseWriter, r *http.Request, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	ctx := r.Context()
	if action != "EXTEND" && action != "REFRESH_ACCESS" && action != "RESET_PASSWORD" {
		return false
	}
	var size int
	if action == "EXTEND" {
		n, herr := wholeField(data["sizeGb"], "sizeGb")
		if herr != nil {
			h.fail(w, herr)
			return true
		}
		size = n
	}
	if err := h.checkShareOwner(ctx, proj, es); err != nil {
		h.fail(w, shareErr(err))
		return true
	}
	ts, err := es.TrueNASService()
	if err != nil {
		h.fail(w, err)
		return true
	}
	defer ts.C.Close()
	// Every action refreshes the row, including the size the next request counts.
	unlock, err := h.lockShareAccess(ctx, proj.ID)
	if err != nil {
		h.fail(w, err)
		return true
	}
	defer unlock()
	var password string
	var sh *truenas.Share
	switch action {
	case "EXTEND":
		if err = h.shareQuotaCheck(ctx, proj, es, cr.ExternalID, size); err != nil {
			h.fail(w, err)
			return true
		}
		sh, err = ts.Resize(ctx, proj.ID, cr.ExternalID, size)
	case "REFRESH_ACCESS":
		var networks []string
		if networks, err = h.shareNetworks(ctx, proj); err != nil {
			h.fail(w, err)
			return true
		}
		err = ts.SetAccess(ctx, proj.ID, cr.ExternalID, networks)
	case "RESET_PASSWORD":
		password, err = ts.ResetPassword(ctx, proj.ID, cr.ExternalID)
	}
	if err != nil {
		h.fail(w, shareErr(err))
		return true
	}
	// Only non-quota actions can rely on a best-effort readback. Resize
	// returns the allocation it set so the next request counts it.
	if sh == nil {
		sh, _ = ts.Get(ctx, proj.ID, cr.ExternalID)
	}
	if sh != nil {
		now := time.Now().UTC()
		cr.Data, cr.UpdatedAt = ts.ShareData(proj.ID, sh), &now
		if saved, err := h.cloud.UpsertOwn(ctx, cr, nil); err == nil {
			*cr = *saved
		} else if action == "EXTEND" {
			h.fail(w, err)
			return true
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]any{"result": map[string]any{"resource": cr, "password": password}})
	return true
}
