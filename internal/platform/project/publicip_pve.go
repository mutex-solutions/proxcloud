package project

// publicip_pve.go — public-IP IPAM for Proxmox public NICs. Each provider public
// network carries an IPv4 pool (config.network.publicNetworks[].cidr/gateway/
// ranges/exclude); attaching a public NIC takes one free address from it, the
// VM's ipfilter pins the NIC to that /32, and detach / server delete / project
// teardown give it back.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// publicNIC is the NIC a public network plugs as (net0 sits on a project vnet).
const publicNIC = "net1"

// PublicIP is one allocated address (collection pvePublicIp). ServerID is the
// VM's cloud-resource ExternalID (the vmid). Rows on nic net0 are the fixed tenant
// addresses of vnets without DHCP (NetworkID = the vnet).
type PublicIP struct {
	ID        string `json:"id"`
	ServiceID string `json:"serviceId"`
	NetworkID string `json:"networkId"`
	IP        string `json:"ip"`
	Prefix    int    `json:"prefix"`
	ProjectID string `json:"projectId"`
	ServerID  string `json:"serverId"`
	NIC       string `json:"nic"`
	// BeforeRow: taken while its VM was still being built (a load balancer's, an app's), so a row younger than this
	// allocation says nothing about the vmid being reused.
	BeforeRow bool `json:"beforeRow,omitempty"`
	// RowID is the SERVER row the address was taken for (allocateFor), which stays true when the number is another VM's.
	// Empty: the caller named none, or an earlier release took the address.
	RowID string `json:"rowId,omitempty"`
	// VMGone: the portal destroyed the VM and the address waits for its release (ReleaseServerBefore, ReleaseGone).
	VMGone    bool       `json:"vmGone,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

// PublicIPRepo persists the allocations. _id = serviceId/networkId/ip, so the
// primary key is the race guard: two attaches that pick the same free address
// collide on insert and the loser picks again.
type PublicIPRepo struct {
	col *pgdoc.Store
	// guard wraps every release of a public or cluster address: it may refuse to let the address go (file share exports).
	guard func(ctx context.Context, projectID string, rows []PublicIP, release func() error) error
	// leave runs before private addresses go back to the pool: it takes them out of the member sets of the project's
	// security groups (pve/memberset.go). An error keeps the rows, so the address is not handed to another server
	// while a rule would still let it in as the old one.
	leave func(ctx context.Context, serviceID, projectID string, ips []string) error
	// shown is what the VMs of the provider have on the network by Proxmox's own word. A free row is not enough to give
	// an address out: after a restore of the portal's database the table can be older than the VMs. nil: rows alone.
	shown func(ctx context.Context, serviceID, networkID string) ([]pve.GuestAddress, error)
	// hold keeps a public address that is being released as a hold while its old reverse name may still be answered
	// (HoldNIC) or mail may still go to it (mailHoldNIC), and says whether it did. It runs in the transaction of the
	// release, with the row locked. nil: never.
	hold func(ctx context.Context, a PublicIP) (bool, error)
	// mailHolds is the app whose mail still holds the address of a row, "" for none (Lift). nil: none.
	mailHolds func(ctx context.Context, a PublicIP) (appID string, err error)
}

func NewPublicIPRepo(db *pgdoc.DB) *PublicIPRepo { return &PublicIPRepo{col: db.C("pvePublicIp")} }

// EnsureIndexes creates the table and the index of ForProject, which the minute server pass asks for each project.
func (r *PublicIPRepo) EnsureIndexes(ctx context.Context) error {
	if err := r.col.Ensure(ctx); err != nil {
		return err
	}
	return r.col.EnsureIndex(ctx, "projectId_serviceId", false, pgdoc.F("projectId"), pgdoc.F("serviceId"))
}

// SetPublicIPs wires the public-IP store (nil = public NICs cannot attach).
func (h *Handler) SetPublicIPs(r *PublicIPRepo) {
	h.publicIPs = r
	if r != nil {
		r.guard = h.guardAddressRelease
		r.leave = h.leaveMemberSets
		r.shown = h.shownAddresses
		r.hold = h.holdAddress
		r.mailHolds = h.mailHoldOf
	}
}

// shownAddresses is PublicIPRepo.shown over the provider's Proxmox cluster. A provider that is gone shows none.
func (h *Handler) shownAddresses(ctx context.Context, serviceID, networkID string) ([]pve.GuestAddress, error) {
	if h.pveFor == nil {
		return nil, nil
	}
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return nil, err
	}
	out, err := ps.GuestAddresses(ctx, networkID)
	var refused *pve.APIError
	if errors.As(err, &refused) && (refused.Status == http.StatusForbidden || refused.Status == http.StatusUnauthorized) {
		return nil, upstreamErr(computeBackend, err) // a right of the token is missing: no later try helps
	}
	if err != nil {
		return nil, upstreamErr(computeBackend, fmt.Errorf("%w: %w", errAddressesUnread, err))
	}
	return out, nil
}

// errAddressesUnread is in the Cause of an answer: the addresses of the VMs could not be read this time, so none was given
// out. A create is tried again after it.
var errAddressesUnread = errors.New("the addresses of the cluster's VMs could not be read")

// seenAddresses is the context key of lookFirst.
type seenAddresses struct{ serviceID, networkID string }

// lookFirst reads what the VMs have on a network for an allocation that runs inside a transaction: reading every VM
// there would keep the transaction and its locks open.
func (r *PublicIPRepo) lookFirst(ctx context.Context, serviceID, networkID string) (context.Context, error) {
	if r.shown == nil {
		return ctx, nil
	}
	shown, err := r.shown(ctx, serviceID, networkID)
	return context.WithValue(ctx, seenAddresses{serviceID, networkID}, shown), err
}

// inUse are the addresses that VMs other than server have on the network, whatever the table says.
func (r *PublicIPRepo) inUse(ctx context.Context, serviceID, networkID, server string) ([]string, error) {
	shown, seen := ctx.Value(seenAddresses{serviceID, networkID}).([]pve.GuestAddress)
	var err error
	if !seen && r.shown != nil {
		shown, err = r.shown(ctx, serviceID, networkID)
	}
	var ips []string
	for _, a := range shown {
		if strconv.Itoa(a.VMID) != server {
			ips = append(ips, a.IP)
		}
	}
	return ips, err
}

// leaveMemberSets is PublicIPRepo.leave over the project's Proxmox provider. A provider that is gone has no sets.
func (h *Handler) leaveMemberSets(ctx context.Context, serviceID, projectID string, ips []string) error {
	if h.pveFor == nil {
		return nil
	}
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return err
	}
	return ps.RemoveMemberAddresses(ctx, projectID, ips)
}

// privateNIC is the NIC of a server's address on its project network, where the platform assigns one.
const privateNIC = "net0"

// leaveSets calls leave for the private addresses among rows: a server's own (net0) and a cluster's reserved ones.
// A public address is never a member of a set.
func (r *PublicIPRepo) leaveSets(ctx context.Context, rows []PublicIP) error {
	if r.leave == nil {
		return nil
	}
	type owner struct{ service, project string }
	byOwner := map[owner][]string{}
	for _, row := range rows {
		if row.NIC == privateNIC || row.NIC == ReservedNIC {
			o := owner{row.ServiceID, row.ProjectID}
			byOwner[o] = append(byOwner[o], row.IP)
		}
	}
	for o, ips := range byOwner {
		if err := r.leave(ctx, o.service, o.project, ips); err != nil {
			return err
		}
	}
	return nil
}

// MemberAddrs is pve.Service.MemberAddrs over the allocation rows of one provider: the address the platform
// assigned to each server's first NIC, and the worker addresses reserved for each cluster. A row's NIC decides, not
// the table: the same table holds the public addresses, and none of those is ever a member.
func MemberAddrs(ips *PublicIPRepo, serviceID string) func(ctx context.Context, projectID string) (pve.MemberAddrs, error) {
	return func(ctx context.Context, projectID string) (pve.MemberAddrs, error) {
		out := pve.MemberAddrs{VM: map[int]string{}, Workers: map[string][]string{}}
		rows, err := ips.ForProject(ctx, serviceID, projectID)
		if err != nil {
			return out, err
		}
		reserved := map[string][]PublicIP{}
		for _, row := range rows {
			if row.VMGone {
				continue // the vmid may be another server's by now
			}
			if vmid, err := strconv.Atoi(row.ServerID); err == nil && row.NIC == privateNIC {
				out.VM[vmid] = row.IP
			} else if cluster, ok := strings.CutPrefix(row.ServerID, kamajiReservationPrefix); ok {
				reserved[cluster] = append(reserved[cluster], row)
			}
		}
		for cluster, held := range reserved {
			out.Workers[cluster] = kamajiWorkerPart(held)
		}
		return out, nil
	}
}

// find answers the oldest first. Of two rows for one NIC the last is the server's: the other is of a destroyed VM of
// the same number, and its mark (VMGone) could not be written yet.
func (r *PublicIPRepo) find(ctx context.Context, filter pgdoc.M) ([]PublicIP, error) {
	var out []PublicIP
	err := r.col.Find(ctx, filter, &out)
	slices.SortStableFunc(out, func(a, b PublicIP) int {
		var at, bt time.Time
		if a.CreatedAt != nil {
			at = *a.CreatedAt
		}
		if b.CreatedAt != nil {
			bt = *b.CreatedAt
		}
		return at.Compare(bt)
	})
	return out, err
}

// ForServer lists the server's allocations on one service. Proxmox gives a vmid again, so what a destroyed VM of that
// number still holds (VMGone) is not among them.
func (r *PublicIPRepo) ForServer(ctx context.Context, serviceID, serverID string) ([]PublicIP, error) {
	return r.find(ctx, pgdoc.M{"serviceId": serviceID, "serverId": serverID, "vmGone": pgdoc.M{"$ne": true}})
}

// ForRow lists the allocations that were made for the server with this row, whatever VM has its number now.
func (r *PublicIPRepo) ForRow(ctx context.Context, projectID, rowID string) ([]PublicIP, error) {
	return r.find(ctx, pgdoc.M{"projectId": projectID, "rowId": rowID})
}

type allocationRowKey struct{}

// allocateFor makes the allocations under the ctx it answers carry the SERVER row they are for (PublicIP.RowID).
func allocateFor(ctx context.Context, rowID string) context.Context {
	return context.WithValue(ctx, allocationRowKey{}, rowID)
}

// appHolds are the allocations on record of the project's apps (appRole.Addresses). A DNS record can point at one after
// its VM is gone and the number is another server's, so only the app's own delete and the project's teardown free it.
func (r *PublicIPRepo) appHolds(ctx context.Context, projectID string) (held []appAddress, err error) {
	var rows []cloud.CloudResource
	if err := r.col.DB().C("cloudResource").Find(ctx, pgdoc.M{"type": cloud.TypeApp, "projectId": projectID}, &rows); err != nil {
		return nil, err
	}
	for i := range rows {
		a, err := appOfRow(&rows[i])
		if err != nil {
			return nil, err
		}
		for _, role := range a.Roles {
			held = append(held, role.Addresses...)
		}
	}
	return held, nil
}

// in says whether held names this very allocation: its address and the time it was made.
func (p PublicIP) in(held []appAddress) bool {
	return p.CreatedAt != nil && slices.ContainsFunc(held, func(a appAddress) bool { return a.ID == p.ID && a.CreatedAt.Equal(*p.CreatedAt) })
}

// InNetwork lists the allocations on one network (a vnet or a public network).
func (r *PublicIPRepo) InNetwork(ctx context.Context, serviceID, networkID string) ([]PublicIP, error) {
	return r.find(ctx, pgdoc.M{"serviceId": serviceID, "networkId": networkID})
}

// ForProject lists the project's allocations on one service, net0 included.
func (r *PublicIPRepo) ForProject(ctx context.Context, serviceID, projectID string) ([]PublicIP, error) {
	return r.find(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID})
}

// LBAddressOwner is the owner of a load balancer pair's public address (its VIP): the balancer, not a VM, since
// the address moves between the two appliances.
func LBAddressOwner(lbID string) string { return lbOwnerPrefix + lbID }

const lbOwnerPrefix = "lb:"

// OwnedByLB: the address is a load balancer pair's VIP. No VM holds it, so no VM inventory can prove it orphaned:
// it goes with the balancer's delete or the project's teardown, or alone when no balancer is left (lbReleaseLeftAddress).
func (p PublicIP) OwnedByLB() bool { return strings.HasPrefix(p.ServerID, lbOwnerPrefix) }

// OwnedByMetal is never a VM or cluster allocation. Only Metal retirement can release it.
func (p PublicIP) OwnedByMetal() bool {
	return p.NIC == metal.AddressNIC || strings.HasPrefix(p.ServerID, "metal:")
}

// RunnerNIC marks an address of a one-job runner VM on a project network. Its owner is the slot (runnerAddressOwner):
// the VM is not in the project's pool, so no inventory of the project can prove it gone, and its VMID comes back
// within minutes. Only the slot's own release (runnerLeases) frees it.
const RunnerNIC = "runner"

// IsPublic: a public NIC's address, the billed kind. A net0 row is an address on the project's own
// vnet (zones without DHCP) and costs nothing.
func (p PublicIP) IsPublic() bool { return p.NIC == publicNIC }

// HoldNIC marks a released public address whose old reverse name may still be answered (reversedns.Service.Release). The
// row is there only so that nobody gets the address: it has no project and no server, is billed to nobody and is in no
// quota. It goes when the name is proven gone (Lift), and no release takes it.
const HoldNIC = "dns-hold"

// holdOwner stands for the server of a hold.
const holdOwner = "dns"

// IsHold: nobody has the address and nobody gets it yet, for its old reverse name (HoldNIC) or for mail (mailHoldNIC).
func (p PublicIP) IsHold() bool { return p.NIC == HoldNIC || p.OwnedByMailHold() }

// takenNICs are those of a public address that nobody else may be given.
var takenNICs = []string{publicNIC, HoldNIC, mailHoldNIC}

// keptNICs are those that no release takes: each of them has an end of its own.
var keptNICs = []string{metal.AddressNIC, RunnerNIC, HoldNIC, mailHoldNIC}

// FloatingIPRow is the FLOATING_IP row of public allocation a: what lists the address for the tenant and bills it.
// The allocation is the truth and the row is derived from it (platform_derived). The provider sync makes one of
// every public allocation (syncjob's floatingIPProvider), and a cluster's balancer of its own addresses in the pass
// that takes them (lbAddressRows): both make this row, so neither changes the other's. The allocation time is part
// of the row's identity, so an address released and handed to someone else gets a new row and bill item even if no
// sample saw it free.
func FloatingIPRow(a PublicIP, region string) cloud.CloudResource {
	var since int64
	if a.CreatedAt != nil {
		since = a.CreatedAt.Unix()
	}
	return cloud.CloudResource{
		ExternalID: fmt.Sprintf("%s/%s/%d", a.NetworkID, a.IP, since),
		ServiceID:  a.ServiceID,
		ProjectID:  a.ProjectID,
		Region:     region,
		Type:       cloud.TypeFloatingIP,
		CreatedAt:  a.CreatedAt, // bill from the allocation, not from the first sample after it
		Data: map[string]any{"floatingIp": map[string]any{
			"floating_ip_address": a.IP,
			"floating_network_id": a.NetworkID,
			"status":              "ACTIVE",
			"server_id":           a.ServerID,
			"server_row_id":       a.RowID,
			"nic":                 a.NIC,
			"platform_derived":    true,
		}},
	}
}

// hasRow reports whether cr is the FloatingIPRow of this allocation. The row's id has the second of the allocation, and
// its CreatedAt the exact time: that tells two allocations of one address within a second apart. A row whose CreatedAt is
// not of that second got it from elsewhere (an older version stamped the first sample), so only its id counts.
func (p PublicIP) hasRow(cr *cloud.CloudResource) bool {
	if FloatingIPRow(p, "").ExternalID != cr.ExternalID {
		return false
	}
	return p.CreatedAt == nil || cr.CreatedAt == nil || cr.CreatedAt.Unix() != p.CreatedAt.Unix() || cr.CreatedAt.Equal(*p.CreatedAt)
}

// publicOfProject selects what the floatingIps quota counts: public NICs only, not the net0 addresses
// allocated on the project's own vnets.
func publicOfProject(serviceID, projectID string) pgdoc.M {
	return pgdoc.M{"serviceId": serviceID, "projectId": projectID, "nic": publicNIC}
}

// CountForProject is the floatingIps quota usage.
func (r *PublicIPRepo) CountForProject(ctx context.Context, serviceID, projectID string) (int64, error) {
	return r.col.Count(ctx, publicOfProject(serviceID, projectID))
}

// PublicForProject lists the addresses CountForProject counts, for the tenant who asks which ones they are.
func (r *PublicIPRepo) PublicForProject(ctx context.Context, serviceID, projectID string) ([]PublicIP, error) {
	return r.find(ctx, publicOfProject(serviceID, projectID))
}

// PublicOfService lists the public addresses of a provider that nobody else may be given, whatever its config says now:
// those its servers and balancers have, and the holds.
func (r *PublicIPRepo) PublicOfService(ctx context.Context, serviceID string) ([]PublicIP, error) {
	return r.find(ctx, pgdoc.M{"serviceId": serviceID, "nic": pgdoc.M{"$in": takenNICs}})
}

// onTheInternet says whether only one server in the world can have the address.
func onTheInternet(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && externalservice.PublicAddress(a)
}

// takenOnInternet are the addresses of the internet that a provider's servers, balancers and holds have, on any of its
// networks: a pool can move to another bridge while its addresses are taken. A release turns an allocation into a hold in one
// step, so the address is in this list before, during and after it. Any other address is free on each network by itself.
func (r *PublicIPRepo) takenOnInternet(ctx context.Context, serviceID string) ([]string, error) {
	rows, err := r.PublicOfService(ctx, serviceID)
	ips := make([]string, 0, len(rows))
	for _, row := range rows {
		if onTheInternet(row.IP) {
			ips = append(ips, row.IP)
		}
	}
	return ips, err
}

// elsewhere selects what has the address of the internet on another network of the provider (takenOnInternet).
func elsewhere(serviceID, networkID, ip string) pgdoc.M {
	return pgdoc.M{"serviceId": serviceID, "ip": ip, "networkId": pgdoc.M{"$ne": networkID}, "nic": pgdoc.M{"$in": takenNICs}}
}

// HasHolds says whether released addresses of a provider still wait for their old reverse names (HoldNIC). In a transaction it
// waits for the releases that are under way.
func (r *PublicIPRepo) HasHolds(ctx context.Context, serviceID string) (bool, error) {
	rows, err := r.PublicOfService(ctx, serviceID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		var now PublicIP
		if _, err := r.col.GetForUpdate(ctx, row.ID, &now); err != nil || now.NIC == HoldNIC {
			return err == nil, err
		}
	}
	return false, nil
}

// errTakenElsewhere: the address that was picked has been taken on another network of the provider since. Another one will do.
var errTakenElsewhere = errors.New("the address is taken on another network")

// stillOffered refuses a public address the provider stopped handing out after pn was read: another cluster may be
// given it as soon as that change is stored (admin's comparison of Proxmox providers reads the allocations). The
// provider's row stays locked until the allocation is stored, so the change comes before or after the two of them.
// On its own network the primary key guards an address, on the others this does (errTakenElsewhere).
func (r *PublicIPRepo) stillOffered(ctx context.Context, serviceID, networkID, ip string) error {
	var es externalservice.ExternalService
	found, err := r.col.DB().C("externalService").GetForUpdate(ctx, serviceID, &es)
	if err != nil || !found {
		return err
	}
	if onTheInternet(ip) {
		if taken, err := r.col.Exists(ctx, elsewhere(serviceID, networkID, ip)); err != nil {
			return err
		} else if taken {
			return errTakenElsewhere
		}
	}
	for _, pn := range es.PVENetworkConfig().PublicNetworks {
		if pn.ID == networkID && pn.Offers(ip) {
			return nil
		}
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict,
		fmt.Sprintf("The addresses of public network %s have just been changed. Try again", networkID))
}

// resume dates a legacy allocation and its reverse name together. A destroyed VM of the same number may have left it
// unmarked: from here on it is this server's, too young for a late mark (ReleaseServerBefore).
func (r *PublicIPRepo) resume(ctx context.Context, a *PublicIP, names *reversedns.Service) error {
	now := time.Now().UTC()
	err := r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		if names != nil { // take the DNS lock before the allocation, as for a new name
			if err := names.Redate(ctx, a.reverseAddress(), now); err != nil {
				return err
			}
		}
		legacy := pgdoc.M{"serverId": a.ServerID, "vmGone": pgdoc.M{"$ne": true}, "$or": []pgdoc.M{{"rowId": nil}, {"rowId": ""}}}
		ok, err := r.col.SetFieldsOne(ctx, pgdoc.M{"$and": []pgdoc.M{exactly([]PublicIP{*a}), legacy}}, pgdoc.M{"createdAt": now}, nil)
		if err == nil && !ok {
			return reversedns.ErrNotHeld
		}
		return err
	})
	if errors.Is(err, reversedns.ErrNotHeld) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Another address change is in progress — retry in a moment")
	}
	if err == nil {
		a.CreatedAt = &now
	}
	return err
}

// ReleaseNIC frees the address the server holds on one NIC (see ForServer).
func (r *PublicIPRepo) ReleaseNIC(ctx context.Context, serviceID, serverID, nic string) error {
	return r.release(ctx, pgdoc.M{"serviceId": serviceID, "serverId": serverID, "nic": nic, "vmGone": pgdoc.M{"$ne": true}})
}

// ReleaseServer frees every address the server holds on the service.
func (r *PublicIPRepo) ReleaseServer(ctx context.Context, serviceID, serverID string) error {
	return r.release(ctx, pgdoc.M{"serviceId": serviceID, "serverId": serverID})
}

// errReleaseLater: the addresses could not go back to the pool now, and ReleaseGone tries them again.
var errReleaseLater = errors.New("the address waits for its release")

// markRetryWait and markRetries: how long ReleaseServerBefore goes on behind the caller to mark what it could neither
// mark nor release.
var markRetryWait = 30 * time.Second

const markRetries = 120

// ReleaseServerBefore frees the project's addresses of a destroyed VM allocated before t: from the destroy on, its
// vmid may be a new create's, whose addresses are younger. They are marked first, so that a release that fails
// (errReleaseLater) or is cut short is not lost: no server row is left to repeat it by. Any other error means that they
// are not marked yet either. What an app has on record (appHolds) is neither marked nor released: the app's delete does it.
func (r *PublicIPRepo) ReleaseServerBefore(ctx context.Context, serviceID, projectID, serverID string, t time.Time) error {
	filter := pgdoc.M{"serviceId": serviceID, "projectId": projectID, "serverId": serverID, "createdAt": pgdoc.M{"$lt": t}}
	mark := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second) // the VM is gone, whoever still waits
		defer cancel()
		rows, err := r.find(ctx, filter)
		if err == nil {
			rows, err = r.withoutAppHolds(ctx, rows)
		}
		if err != nil || len(rows) == 0 {
			return err
		}
		_, err = r.col.SetFields(ctx, exactly(rows), pgdoc.M{"vmGone": true}, nil)
		return err
	}
	unmarked := mark()
	if unmarked != nil {
		unmarked = mark()
	}
	err := r.release(ctx, filter)
	if err == nil {
		return nil
	}
	if unmarked == nil {
		return fmt.Errorf("%w: %w", errReleaseLater, err)
	}
	// ponytail: lost when this process ends while the database still refuses the mark.
	go func(wait time.Duration) {
		for range markRetries {
			time.Sleep(wait)
			if mark() == nil {
				return
			}
		}
		slog.Error("the addresses of a destroyed server stay allocated, they could not be marked for release", "project", projectID, "server", serverID)
	}(markRetryWait)
	return errors.Join(unmarked, err)
}

// ReleaseGone frees the project's addresses whose VM the portal destroyed and that could not go then. The private and
// the public ones go apart: what holds the one kind does not hold the other.
func (r *PublicIPRepo) ReleaseGone(ctx context.Context, serviceID, projectID string) error {
	return errors.Join(r.releaseGone(ctx, serviceID, projectID, privateNIC), r.releaseGone(ctx, serviceID, projectID, publicNIC))
}

// releaseGone is ReleaseGone for one NIC.
func (r *PublicIPRepo) releaseGone(ctx context.Context, serviceID, projectID, nic string) error {
	return r.release(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "nic": nic, "vmGone": true})
}

// ReleaseExact frees the allocations in held that this project still has, those of an app too (appHolds). serverID, unless
// empty, is the number they must be under. An allocation is its address and the time it was made: the same address given
// out again, to the next VM of the number too, is another one and stays.
func (r *PublicIPRepo) ReleaseExact(ctx context.Context, projectID, serverID string, held []appAddress) error {
	var errs []error
	for _, a := range held {
		filter := pgdoc.M{"_id": a.ID, "projectId": projectID, "createdAt": a.CreatedAt.Format(time.RFC3339Nano)}
		if serverID != "" {
			filter["serverId"] = serverID
		}
		errs = append(errs, r.releaseAny(ctx, filter, false))
	}
	return errors.Join(errs...)
}

// purgeClusterRows drops the cluster addresses left on a vnet being deleted. The caller holds the share-access guard:
// going through release here would wait on that same lock.
func (r *PublicIPRepo) purgeClusterRows(ctx context.Context, serviceID, networkID string) error {
	_, err := r.col.DeleteMany(ctx, pgdoc.M{"serviceId": serviceID, "networkId": networkID, "nic": ReservedNIC})
	return err
}

// ReleaseProject frees every address the project holds on the service (teardown).
func (r *PublicIPRepo) ReleaseProject(ctx context.Context, serviceID, projectID string) error {
	return r.releaseAny(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID}, true)
}

var errAddressReleaseChanged = httpx.NewError(http.StatusConflict, http.StatusConflict, "IP allocations changed during release. Try again")

// release frees the matching rows but those that an app has on record (appHolds).
func (r *PublicIPRepo) release(ctx context.Context, filter pgdoc.M) error {
	rows, err := r.find(ctx, filter)
	if err != nil {
		return err
	}
	free, err := r.withoutAppHolds(ctx, rows)
	if err != nil {
		return err
	}
	return r.releaseExactly(ctx, free, filter, false)
}

// releaseRows is release for allocations that were read before.
func (r *PublicIPRepo) releaseRows(ctx context.Context, rows []PublicIP) error {
	free, err := r.withoutAppHolds(ctx, rows)
	if err != nil {
		return err
	}
	return r.releaseExactly(ctx, free, nil, false)
}

// withoutAppHolds are the rows that no app has on record (appHolds).
func (r *PublicIPRepo) withoutAppHolds(ctx context.Context, rows []PublicIP) ([]PublicIP, error) {
	holds := map[string][]appAddress{}
	var free []PublicIP
	for _, row := range rows {
		held, read := holds[row.ProjectID]
		if !read {
			var err error
			if held, err = r.appHolds(ctx, row.ProjectID); err != nil {
				return nil, err
			}
			holds[row.ProjectID] = held
		}
		if !row.in(held) {
			free = append(free, row)
		}
	}
	return free, nil
}

// exactly selects these very allocations: the address, whose it is, its kind and the time it was made. The server is not
// among them: an app's run puts the number of the server in the place of the app (appClaimAddress).
func exactly(rows []PublicIP) pgdoc.M {
	exact := make([]pgdoc.M, len(rows))
	for i, row := range rows {
		exact[i] = pgdoc.M{"_id": row.ID, "projectId": row.ProjectID, "nic": row.NIC, "createdAt": nil}
		if row.CreatedAt != nil { // as text, which keeps the nanoseconds
			exact[i]["createdAt"] = row.CreatedAt.Format(time.RFC3339Nano)
		}
	}
	return pgdoc.M{"$or": exact}
}

// releaseAny frees the matching rows, those of an app too. With all, the release is for everything that matches: an
// allocation made meanwhile undoes it with errAddressReleaseChanged, and the caller tries again.
func (r *PublicIPRepo) releaseAny(ctx context.Context, filter pgdoc.M, all bool) error {
	rows, err := r.find(ctx, filter)
	if err != nil {
		return err
	}
	return r.releaseExactly(ctx, rows, filter, all)
}

// releaseExactly frees these allocations, the one way an address gets back to the pool (ReleaseIfUnchanged is the sampler's,
// for one row). A private address leaves the member sets of its project first (leave). A public or cluster address goes
// through the guard of each project holding one first; a failed guard keeps the row, so the address cannot be
// reallocated. A net0 row has nothing to guard: the export lists the subnet, which network delete guards. Whether a
// cluster address can be on an export takes the project's providers to tell, so the guard decides that.
//
// Only these allocations are deleted, and only while filter still matches them, never what else it matches by then: leave
// and the guard wait for other systems, and meanwhile the number of a VM that is gone can be a new server's, with addresses
// of its own. all: see releaseAny.
func (r *PublicIPRepo) releaseExactly(ctx context.Context, rows []PublicIP, filter pgdoc.M, all bool) error {
	rows = slices.DeleteFunc(slices.Clone(rows), func(a PublicIP) bool { return slices.Contains(keptNICs, a.NIC) })
	if len(rows) == 0 {
		return nil
	}
	del := func() error { return r.free(ctx, rows, filter, all) }
	if err := r.leaveSets(ctx, rows); err != nil {
		return err
	}
	if r.guard == nil {
		return del()
	}
	guarded := map[string][]PublicIP{}
	for _, row := range rows {
		if row.IsPublic() || row.NIC == ReservedNIC {
			guarded[row.ProjectID] = append(guarded[row.ProjectID], row)
		}
	}
	for projectID, held := range guarded {
		inner := del
		del = func() error { return r.guard(ctx, projectID, held, inner) }
	}
	return del()
}

// free deletes the rows that filter still matches, but for the public ones that hold keeps, in one transaction. A public row
// that appears meanwhile stays, because hold was not asked about it: the sync makes such a row, and releases it itself
// (Claim). all: see releaseAny.
func (r *PublicIPRepo) free(ctx context.Context, rows []PublicIP, filter pgdoc.M, all bool) error {
	found := pgdoc.M{"$and": []pgdoc.M{filter, exactly(rows)}}
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		if r.hold != nil {
			var public []PublicIP
			if err := r.col.Find(ctx, pgdoc.M{"$and": []pgdoc.M{found, {"nic": publicNIC}}}, &public,
				pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.ForUpdate()); err != nil { // two releases lock in one order
				return err
			}
			for _, a := range public {
				if _, err := r.hold(ctx, a); err != nil { // a held row has another nic, so found does not match it any more
					return err
				}
			}
		}
		if _, err := r.col.DeleteMany(ctx, found); err != nil || !all {
			return err
		}
		left, err := r.col.Count(ctx, pgdoc.M{"$and": []pgdoc.M{filter, {"nic": pgdoc.M{"$nin": keptNICs}}}})
		if err == nil && left > 0 {
			err = errAddressReleaseChanged
		}
		return err
	})
}

// Allocate takes a free address from pn's pool for the server's nic.
func (r *PublicIPRepo) Allocate(ctx context.Context, serviceID, projectID, serverID, nic string, pn externalservice.PVEPublicNetwork) (*PublicIP, error) {
	return r.allocate(ctx, serviceID, projectID, serverID, nic, pn, false)
}

// AllocateBeforeRow is Allocate for a public NIC plugged during its VM's build.
func (r *PublicIPRepo) AllocateBeforeRow(ctx context.Context, serviceID, projectID, serverID, nic string, pn externalservice.PVEPublicNetwork) (*PublicIP, error) {
	return r.allocate(ctx, serviceID, projectID, serverID, nic, pn, true)
}

func (r *PublicIPRepo) allocate(ctx context.Context, serviceID, projectID, serverID, nic string, pn externalservice.PVEPublicNetwork, beforeRow bool) (*PublicIP, error) {
	inUse, err := r.inUse(ctx, serviceID, pn.ID, serverID)
	if err != nil {
		return nil, err
	}
	used := func() ([]string, error) {
		rows, err := r.find(ctx, pgdoc.M{"serviceId": serviceID, "networkId": pn.ID})
		ips := slices.Clone(inUse)
		for _, row := range rows {
			ips = append(ips, row.IP)
		}
		if err != nil || nic != publicNIC {
			return ips, err
		}
		taken, err := r.takenOnInternet(ctx, serviceID)
		return append(ips, taken...), err
	}
	now := time.Now().UTC()
	rowID, _ := ctx.Value(allocationRowKey{}).(string)
	insert := func(ip string, prefix int) (*PublicIP, error) {
		a := &PublicIP{
			ID: serviceID + "/" + pn.ID + "/" + ip, ServiceID: serviceID, NetworkID: pn.ID,
			IP: ip, Prefix: prefix, ProjectID: projectID, ServerID: serverID, NIC: nic, BeforeRow: beforeRow, RowID: rowID, CreatedAt: &now,
		}
		err := r.col.DB().WithTx(ctx, func(tc context.Context) error {
			if err := r.col.DB().LockXact(tc, allocationLock(serviceID, serverID, nic)); err != nil {
				return err
			}
			if nic == publicNIC {
				if err := r.stillOffered(tc, serviceID, pn.ID, ip); err != nil {
					return err
				}
			}
			return r.insertFree(tc, a)
		})
		return a, err
	}
	if nic == publicNIC { // in a transaction a missing table is an error, not an empty one
		if err := r.col.DB().C("externalService").Ensure(ctx); err != nil {
			return nil, err
		}
	}
	return allocatePublicIP(pn, used, insert)
}

var errAddressTaken = errors.New("the address is allocated")

// insertFree writes a, or answers errAddressTaken when its address is allocated. A duplicate key would end the transaction
// the allocation may be a part of, and allocatePublicIP could not try the next address.
func (r *PublicIPRepo) insertFree(tc context.Context, a *PublicIP) error {
	tx, err := r.col.DB().Tx(tc)
	if err != nil {
		return err
	}
	doc, id, err := pgdoc.Marshal(a)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(tc, `INSERT INTO "pvePublicIp" (id, doc) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, doc)
	if err == nil && tag.RowsAffected() == 0 {
		err = errAddressTaken
	}
	return err
}

// takenAddresses includes both live guests and leases that are not on a VM yet.
func (r *PublicIPRepo) takenAddresses(ctx context.Context, serviceID, owner string, pn externalservice.PVEPublicNetwork) ([]string, error) {
	taken, err := r.inUse(ctx, serviceID, pn.ID, owner)
	if err != nil {
		return nil, err
	}
	rows, err := r.find(ctx, pgdoc.M{"serviceId": serviceID, "networkId": pn.ID})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		taken = append(taken, row.IP)
	}
	return taken, nil
}

func (r *PublicIPRepo) reservationAddresses(ctx context.Context, serviceID, owner string, pn externalservice.PVEPublicNetwork, n int) ([]string, int, error) {
	taken, err := r.takenAddresses(ctx, serviceID, owner, pn)
	if err != nil {
		return nil, 0, err
	}
	return freeAddresses(pn, taken, n)
}

// Reserve holds n free addresses of pn's pool for owner in one go, taken from the top of the range so
// servers, which take the lowest free one, reach them last. A range address, unlike pickPublicIP's
// result, is not tied to a NIC. Release is ReleaseServer(serviceID, owner).
func (r *PublicIPRepo) Reserve(ctx context.Context, serviceID, projectID, owner string, pn externalservice.PVEPublicNetwork, n int) ([]string, error) {
	free, prefix, err := r.reservationAddresses(ctx, serviceID, owner, pn, n)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	for _, ip := range free {
		a := &PublicIP{
			ID: serviceID + "/" + pn.ID + "/" + ip, ServiceID: serviceID, NetworkID: pn.ID,
			IP: ip, Prefix: prefix, ProjectID: projectID, ServerID: owner, NIC: ReservedNIC, CreatedAt: &now,
		}
		if _, err := r.col.InsertOne(ctx, a); err != nil {
			_ = r.ReleaseServer(context.WithoutCancel(ctx), serviceID, owner)
			if pgdoc.IsDup(err) {
				return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "Another address change is in progress — retry in a moment")
			}
			return nil, err
		}
	}
	return free, nil
}

// staleAddress is how old another address of the same NIC must be before Claim gives it back: an attach writes its row
// first and the VM's NIC within the minute.
const staleAddress = time.Hour

// Claim writes the allocation a for what already has the address: the services sync found it on a VM or a cluster, and
// the table does not know it, as after a restore of an older database. The address is a fact and not a choice, so no
// quota is asked. One that somebody else holds is answered as holder, and nothing is written. For a public address that is
// also whoever else has it on another network of the provider (takenOnInternet), a hold too.
//
// still reads the owner, before the row is written, and once more after it: a detach or delete that ended meanwhile has
// released its rows already and will not come back for this one. A server has one address per NIC, so an old row that names another
// is from before the restore and goes.
func (r *PublicIPRepo) Claim(ctx context.Context, a PublicIP, still func(context.Context) (bool, error)) (claimed bool, holder *PublicIP, err error) {
	a.ID = a.ServiceID + "/" + a.NetworkID + "/" + a.IP
	// Reserve first, but let an app use the allocation only after the second live UUID and NIC check.
	// The same check can complete an interrupted claim or one made before the sync recorded row IDs.
	rowID := a.RowID
	a.RowID = ""
	bind := func(cur PublicIP) error {
		if rowID == "" || cur.CreatedAt == nil {
			return nil
		}
		_, err := r.col.SetFieldsOne(ctx, pgdoc.M{"_id": a.ID, "projectId": a.ProjectID, "serverId": a.ServerID, "nic": a.NIC,
			"createdAt": cur.CreatedAt.Format(time.RFC3339Nano), "$or": []pgdoc.M{{"rowId": nil}, {"rowId": ""}}}, pgdoc.M{"rowId": rowID}, nil)
		return err
	}
	held := func() (bool, *PublicIP, error) {
		var cur PublicIP
		found, err := r.col.Get(ctx, a.ID, &cur)
		if err == nil && !found && a.NIC == publicNIC && onTheInternet(a.IP) {
			// What the server itself has there is from before its network changed, and goes below.
			found, err = r.col.FindOne(ctx, pgdoc.M{"$and": []pgdoc.M{elsewhere(a.ServiceID, a.NetworkID, a.IP),
				{"$or": []pgdoc.M{{"serverId": pgdoc.M{"$ne": a.ServerID}}, {"projectId": pgdoc.M{"$ne": a.ProjectID}}}}}}, &cur)
		}
		if err != nil || !found {
			return found, nil, err
		}
		if cur.ServerID != a.ServerID || cur.ProjectID != a.ProjectID {
			return true, &cur, nil
		}
		if rowID != "" && cur.RowID == "" && cur.NIC == a.NIC && cur.NetworkID == a.NetworkID && cur.IP == a.IP && cur.Prefix == a.Prefix {
			if ok, err := still(ctx); err != nil || !ok {
				return true, nil, err
			}
			return true, nil, bind(cur)
		}
		return true, nil, nil
	}
	if found, holder, err := held(); err != nil || found {
		return false, holder, err
	}
	if ok, err := still(ctx); err != nil || !ok {
		return false, nil, err
	}
	now := time.Now().UTC()
	a.CreatedAt = &now
	if _, err := r.col.InsertOne(ctx, &a); pgdoc.IsDup(err) {
		_, holder, err := held()
		return false, holder, err
	} else if err != nil {
		return false, nil, err
	}
	if ok, err := still(ctx); err != nil || !ok {
		return false, nil, errors.Join(err, r.release(context.WithoutCancel(ctx), pgdoc.M{"_id": a.ID, "projectId": a.ProjectID,
			"serverId": a.ServerID, "createdAt": now.Format(time.RFC3339Nano)}))
	}
	if err := bind(a); err != nil {
		return false, nil, err
	}
	if _, err := strconv.Atoi(a.ServerID); err != nil {
		return true, nil, nil // a balancer or a cluster: it has several
	}
	return true, nil, r.release(ctx, pgdoc.M{"_id": pgdoc.M{"$ne": a.ID}, "serviceId": a.ServiceID, "projectId": a.ProjectID,
		"serverId": a.ServerID, "nic": a.NIC, "createdAt": pgdoc.M{"$lt": now.Add(-staleAddress)}})
}

// ClusterReserved reports whether the table holds every address a cluster gets at its create.
func (r *PublicIPRepo) ClusterReserved(ctx context.Context, projectID, clusterID string) (bool, error) {
	n, err := r.col.Count(ctx, pgdoc.M{"projectId": projectID, "serverId": kamajiReservation(clusterID)})
	return n >= kamajiWorkerAddrs+kamajiLBAddrs, err
}

// ClusterAddress is the allocation of one address of a cluster, as Reserve writes it.
func ClusterAddress(serviceID, networkID, projectID, clusterID, ip string, prefix int) PublicIP {
	return PublicIP{ServiceID: serviceID, NetworkID: networkID, IP: ip, Prefix: prefix, ProjectID: projectID,
		ServerID: kamajiReservation(clusterID), NIC: ReservedNIC}
}

// ReservedNIC marks an address held for a cluster: no NIC of any server, so no VM can orphan it.
const ReservedNIC = "reserved"

// freeAddresses returns the n highest free addresses of pn's pool, highest first.
func freeAddresses(pn externalservice.PVEPublicNetwork, used []string, n int) ([]string, int, error) {
	// ponytail: repeated lowest-free picks then keep the top n, O(range*n) on a /24 at most.
	var all []string
	prefix := 0
	taken := append([]string(nil), used...)
	for {
		ip, p, herr := pickPublicIP(pn, taken)
		if herr != nil {
			break
		}
		all, prefix = append(all, ip), p
		taken = append(taken, ip)
	}
	if len(all) < n {
		return nil, 0, httpx.NewError(http.StatusConflict, http.StatusConflict,
			fmt.Sprintf("Network %s has %d free addresses, a cluster needs %d", pn.ID, len(all), n))
	}
	out := make([]string, 0, n)
	for i := len(all) - 1; i >= len(all)-n; i-- {
		out = append(out, all[i])
	}
	return out, prefix, nil
}

// publicIPAllocAttempts bounds the pick-insert loop under insert collisions.
const publicIPAllocAttempts = 5

// noFreeAddress is the refusal of a pool that has no address left, told apart from the others.
type noFreeAddress struct{ *httpx.HTTPError }

func (e *noFreeAddress) Unwrap() error { return e.HTTPError }

// allocatePublicIP picks the first free address and inserts it; a duplicate-key
// insert or errAddressTaken means a concurrent attach took it first, so re-read and pick again.
func allocatePublicIP(pn externalservice.PVEPublicNetwork, used func() ([]string, error), insert func(ip string, prefix int) (*PublicIP, error)) (*PublicIP, error) {
	for i := 0; i < publicIPAllocAttempts; i++ {
		taken, err := used()
		if err != nil {
			return nil, err
		}
		ip, prefix, herr := pickPublicIP(pn, taken)
		if herr != nil {
			if herr.Status == http.StatusConflict {
				return nil, &noFreeAddress{herr}
			}
			return nil, herr
		}
		a, err := insert(ip, prefix)
		if err == nil {
			return a, nil
		}
		if !pgdoc.IsDup(err) && !errors.Is(err, errTakenElsewhere) && !errors.Is(err, errAddressTaken) {
			return nil, err
		}
	}
	return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "Another public IP change is in progress — retry in a moment")
}

// pickPublicIP returns the lowest free address of pn's pool and the pool prefix:
// the ranges (or the whole CIDR) minus network/broadcast, gateway, exclude and
// used. IPv4 only.
func pickPublicIP(pn externalservice.PVEPublicNetwork, used []string) (string, int, *httpx.HTTPError) {
	if pn.CIDR == "" {
		return "", 0, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			fmt.Sprintf("Public network %s has no IP pool configured", pn.ID))
	}
	spans, prefix, ok := pn.Pool()
	if !ok {
		return "", 0, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			fmt.Sprintf("Public network %s has an invalid IP pool", pn.ID))
	}
	taken := map[uint32]bool{}
	for _, s := range used {
		if ip := net.ParseIP(s).To4(); ip != nil {
			taken[binary.BigEndian.Uint32(ip)] = true
		}
	}
	for _, sp := range spans {
		for n := sp.Lo; ; n++ {
			if !taken[n] {
				return net.IPv4(byte(n>>24), byte(n>>16), byte(n>>8), byte(n)).String(), prefix, nil
			}
			if n == sp.Hi {
				break
			}
		}
	}
	return "", 0, httpx.NewError(http.StatusConflict, http.StatusConflict,
		fmt.Sprintf("Public network %s has no free IP address left", pn.ID))
}
