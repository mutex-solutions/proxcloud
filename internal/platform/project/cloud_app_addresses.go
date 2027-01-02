package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_app_addresses.go: the public addresses of an app are taken in the transaction of its create, all or none. Until the
// server of a role is built the role owns its address, and then the server's number does.

const appOwnerPrefix = "app:"

// appAddressOwner is the owner of a role's public address from the app's create until its server has a number.
func appAddressOwner(appID, role string) string { return appOwnerPrefix + appID + "/" + role }

// OwnedByApp: the address waits for the server of an app's role. No VM holds it, so no VM inventory can prove it orphaned.
func (p PublicIP) OwnedByApp() bool { return strings.HasPrefix(p.ServerID, appOwnerPrefix) }

func appPublicRoles(m *apps.Manifest) (names []string) {
	for _, r := range m.Roles {
		if r.Public {
			names = append(names, r.Name)
		}
	}
	return names
}

// appLookAddresses is what has to happen before the transaction of appTakeAddresses: what the VMs have on the public
// network is read from Proxmox, and a table that is missing would end the transaction.
func (h *Handler) appLookAddresses(ctx context.Context, es *externalservice.ExternalService, networkID string) (context.Context, error) {
	if h.publicIPs == nil {
		return ctx, httpx.NewError(503, 503, "public IP service not configured")
	}
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		return ctx, err
	}
	return h.publicIPs.lookFirst(ctx, es.ID, networkID)
}

// appAddressQuota refuses n more public addresses for an app if the project's floatingIps quota has no room for all of them.
func (h *Handler) appAddressQuota(ctx context.Context, proj *Project, es *externalservice.ExternalService, networkID string, n int) *httpx.HTTPError {
	raw, limited := pveQuotaLimits(proj, es)["floatingIps"]
	if !limited {
		return nil
	}
	used, err := h.floatingIPsUsed(ctx, es.ID, proj.ID)
	if err != nil {
		return errQuotaUsageUnavailable()
	}
	limit := intAny(raw)
	if used+n <= limit {
		return nil
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
		"Public network %s: Quota exceeded for floatingIps: %d in use, %d requested, limit %d (missing: %d)", networkID, used, n, limit, used+n-limit))
}

// appTakeAddresses takes one address of the app's public network for each of roles and records it in the app, in the
// transaction of the create and under the lock of pveTakePublicIP. Any error has to undo that transaction. Each address is
// billed from here on. The role's PublicIP stays empty until the address is on the server. The quota and the network are
// those of the provider's row as it is now, which stays locked: es is from before the servers were planned.
func (h *Handler) appTakeAddresses(tc context.Context, proj *Project, es *externalservice.ExternalService, a *appRow, roles []string) error {
	if len(roles) == 0 {
		return nil
	}
	if err := h.publicIPs.col.DB().LockXact(tc, floatingIPLock(es.ID, proj.ID)); err != nil {
		return err
	}
	var live externalservice.ExternalService
	if _, err := h.publicIPs.col.DB().C("externalService").GetForUpdate(tc, es.ID, &live); err != nil {
		return err
	}
	es = &live // empty if the provider is gone: it has no network then
	pn := pveAllowedPublicNetwork(es, proj, a.PublicNetworkID)
	if pn == nil || pn.Gateway == "" { // as in appCheck; what a VPN needs besides is in vpnLockPlan
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The public network is no longer available to this project. Nothing was created")
	}
	if herr := h.appAddressQuota(tc, proj, es, pn.ID, len(roles)); herr != nil {
		return herr
	}
	taken := make([]PublicIP, 0, len(roles))
	for _, name := range roles {
		i := slices.IndexFunc(a.Roles, func(r appRole) bool { return r.Name == name })
		if i < 0 {
			return errors.New("unknown app role")
		}
		ip, err := h.publicIPs.AllocateBeforeRow(tc, es.ID, proj.ID, appAddressOwner(a.ID, name), publicNIC, *pn)
		var none *noFreeAddress
		if errors.As(err, &none) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
				"Public network %s has too few free IP addresses for this app (needed: %d, missing: %d). Nothing was created", pn.ID, len(roles), len(roles)-len(taken)))
		}
		if err != nil {
			return err
		}
		taken = append(taken, *ip)
		a.Roles[i].Addresses = append(a.Roles[i].Addresses, appAddress{ip.ID, *ip.CreatedAt})
	}
	if err := h.addressRows(tc, es, proj, taken); err != nil {
		return err
	}
	// The id of a bill row has only the second of its allocation. If the address was given back within this second, the
	// row of that id can still be the one of its last holder, and this allocation got none.
	for _, ip := range taken {
		row, err := h.cloud.FindByServiceIDAndExternalID(tc, es.ID, FloatingIPRow(ip, "").ExternalID)
		if err != nil {
			return err
		}
		if row == nil || row.ProjectID != proj.ID || row.CreatedAt == nil || !row.CreatedAt.Equal(*ip.CreatedAt) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
				"The addresses of public network %s have just been changed. Nothing was created. Try again", pn.ID))
		}
	}
	return nil
}

// appClaimAddress makes the built server of role the owner of the address that was taken for the role. It may run again. An
// address on record that is not the role's any more is an error, never a reason to take another one. An app from before its
// create took the addresses has none on record, and its attach takes one.
func (h *Handler) appClaimAddress(ctx context.Context, es *externalservice.ExternalService, a *appRow, role string) error {
	i := slices.IndexFunc(a.Roles, func(r appRole) bool { return r.Name == role })
	if i < 0 {
		return errors.New("unknown app role")
	}
	r := a.Roles[i]
	j := slices.IndexFunc(r.Addresses, func(held appAddress) bool {
		return strings.HasPrefix(held.ID, es.ID+"/"+a.PublicNetworkID+"/")
	})
	if j < 0 {
		return nil
	}
	server, err := h.cloud.FindByID(ctx, r.ServerRowID)
	if err != nil {
		return err
	}
	if server == nil || !r.matchesServer(server, server.ProjectID, es.ID) {
		return pve.ErrOtherVM
	}
	ok, err := h.publicIPs.col.SetFieldsOne(ctx, pgdoc.M{
		"_id": r.Addresses[j].ID, "createdAt": r.Addresses[j].CreatedAt.Format(time.RFC3339Nano), "projectId": server.ProjectID, "nic": publicNIC,
		"$or": []pgdoc.M{{"serverId": appAddressOwner(a.ID, role)}, {"serverId": r.ServerID, "rowId": server.ID}},
	}, pgdoc.M{"serverId": r.ServerID, "rowId": server.ID}, nil)
	if err == nil && !ok {
		err = pve.ErrOtherVM
	}
	return err
}
