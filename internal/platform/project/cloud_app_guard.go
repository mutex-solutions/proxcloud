package project

import (
	"context"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// appGuard applies to customer requests, not to the app's own work, suspension or teardown.
// A server belongs to its app from the moment its row is created. Its number may not
// have reached the app yet, and Proxmox can give that number to another server later.
// An address on the app's record is the app's whatever server has the number.
func (h *Handler) appGuard(ctx context.Context, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource, action string) *httpx.HTTPError {
	vm := pveGuardServerID(cr)
	if cr.Type != cloud.TypeServer && (vm == "" || vm == "0") {
		return nil
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeApp)
	if err != nil {
		return errAppsUnreadable
	}
	if len(rows) == 0 {
		return nil
	}
	server := cr
	if cr.Type != cloud.TypeServer || cr.ID == "" {
		server, err = h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, vm)
		if err != nil {
			return errAppsUnreadable
		}
	}
	for i := range rows {
		a, err := appOfRow(&rows[i])
		if err != nil {
			return errAppsUnreadable
		}
		for _, role := range a.Roles {
			if server != nil && role.ServerRowID == server.ID || server == nil && vm != "" && (role.ServerID == vm || vm == appAddressOwner(a.ID, role.Name)) ||
				cr.Type == cloud.TypeFloatingIP && slices.ContainsFunc(role.Addresses, func(a appAddress) bool { return a.hasRow(es.ID, cr) }) {
				if action == "ADD_SECURITY_GROUP" && slices.Contains(apps.Granted(a.App), "mail") {
					return httpx.NewError(409, 409, "The firewall of a mail server belongs to the app")
				}
				if appActionAllowed(cr.Type, action) && (!apps.VPN(a.App) || vpnActionAllowed(action)) {
					return nil
				}
				return httpx.NewError(409, 409, "This belongs to app "+a.Name+". Change or delete the app instead")
			}
		}
	}
	return nil
}

var errAppsUnreadable = httpx.NewError(503, 503, "Apps cannot be read right now")

func appActionAllowed(kind, action string) bool {
	if cloudReadAction(action) {
		return true
	}
	switch kind {
	case cloud.TypeServer:
		switch action {
		case "REMOTECONTROL", "SERIAL_CONSOLE", "START", "STOP", "SHUTOFF", "SHUTDOWN",
			"REBOOT", "SOFTREBOOT", "REBOOT_SOFT", "HARDREBOOT", "REBOOT_HARD",
			"ADD_SECURITY_GROUP", "REMOVE_SECURITY_GROUP", "CREATE_BACKUP", "DELETE_BACKUP":
			return true
		}
	case cloud.TypeVolume:
		return action == "EXTEND"
	}
	return false
}

// The server of a VPN leads into the customer's networks. Nobody gets into it, no other firewall rule reaches it, and no
// copy of its keys is made: of what an app's server allows, only reads and power are left.
func vpnActionAllowed(action string) bool {
	switch action {
	case "START", "STOP", "SHUTOFF", "SHUTDOWN", "REBOOT", "SOFTREBOOT", "REBOOT_SOFT", "HARDREBOOT", "REBOOT_HARD":
		return true
	case "SHOW_CONSOLE_OUTPUT":
		return false
	}
	return cloudReadAction(action)
}
