package project

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) peeringRoutes(r chi.Router) {
	const base = "/project/{id}/network-peerings"
	r.Get(base, h.peeringAPI("list"))
	r.Post(base, h.peeringAPI("request"))
	r.Post(base+"/{peeringId}/accept", h.peeringAPI("accept"))
	r.Post(base+"/{peeringId}/reject", h.peeringAPI("reject"))
	r.Delete(base+"/{peeringId}", h.peeringAPI("end"))
}

var peeringID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var errNoPeering = httpx.NotFound("Not found")

func peeringError(err error) error {
	switch {
	case errors.Is(err, peering.ErrNotFound):
		return errNoPeering
	case errors.Is(err, peering.ErrChanged):
		return peeringConflict("The other network changed after the request. The other side has to ask again")
	case errors.Is(err, peering.ErrExpired):
		return peeringConflict("The request expired. The other side has to ask again")
	case errors.Is(err, peering.ErrState):
		return peeringConflict("This request is no longer waiting for an answer")
	case errors.Is(err, peering.ErrLimit):
		return peeringConflict("A network can have at most 10 live connections")
	case errors.Is(err, peering.ErrOpenLimit):
		return peeringConflict("A network can have at most 20 open requests")
	}
	return err
}

func (h *Handler) peeringAPI(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := h.principal(w, r)
		if !ok {
			return
		}
		key := rbac.ProjectCloudResourceManage
		if op == "list" {
			key = rbac.ProjectCloudResourceRead
		}
		project, ok := h.project(w, r, u, key)
		if !ok {
			return
		}
		if h.peerings == nil {
			h.fail(w, errNoPeering)
			return
		}
		ctx := r.Context()
		if op == "list" {
			items, err := h.listPeerings(ctx, project, r.URL.Query().Get("networkId"))
			if err != nil {
				h.fail(w, err)
				return
			}
			canManage, err := h.policy.HasProjectPermission(ctx, u.Sub, project, rbac.ProjectCloudResourceManage)
			if err != nil {
				h.fail(w, err)
				return
			}
			httpx.OK(w, map[string]any{"items": items, "canManage": canManage})
			return
		}
		row, status, err := h.changePeering(w, r, u, project, op)
		if err != nil {
			h.fail(w, peeringError(err))
			return
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		view, err := h.peeringView(ctx, project.ID, "", row)
		if err != nil {
			h.fail(w, err)
			return
		}
		httpx.Raw(w, status, httpx.Response[peeringView]{Data: &view})
	}
}

func (h *Handler) changePeering(w http.ResponseWriter, r *http.Request, u *user.User, project *Project, op string) (peering.Peering, int, error) {
	ctx := r.Context()
	var row peering.Peering
	var err error
	if op != "request" {
		row, err = h.peerings.Get(ctx, chi.URLParam(r, "peeringId"))
		if err != nil {
			return row, 0, err
		}
		if row.Accepter.ProjectID != project.ID {
			if op != "end" || row.Requester.ProjectID != project.ID {
				return row, 0, errNoPeering
			}
		} else if row.State == peering.Pending {
			// A typed project ID alone does not make a project the receiving side.
			network, err := h.peeringNetwork(ctx, row.Accepter)
			if err != nil {
				return row, 0, err
			}
			if network == nil {
				return row, 0, errNoPeering
			}
		}
	}
	if op == "reject" || op == "end" {
		err = h.peeringWrite(ctx, func(ctx context.Context) error {
			if op == "reject" {
				if err := h.peerings.Reject(ctx, row.ID); err != nil {
					return err
				}
				return h.auditPeering(ctx, u, project, row, "NETWORK_PEERING_REJECT")
			}
			row, err = h.peerings.End(ctx, row.ID)
			if err != nil {
				return err
			}
			return h.auditPeering(ctx, u, project, row, "NETWORK_PEERING_END")
		})
		if err != nil || row.State == peering.Pending {
			return row, http.StatusNoContent, err
		}
		_ = h.SettlePeering(ctx, row.ID) // the sweep retries an unfinished withdrawal
		return row, http.StatusAccepted, nil
	}

	// Both consent paths release the SDN lock before settlement takes it again.
	var activated bool
	status := http.StatusOK
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if op == "request" {
		var in struct {
			NetworkID     string `json:"networkId"`
			PeerProjectID string `json:"peerProjectId"`
			PeerNetworkID string `json:"peerNetworkId"`
		}
		if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || !peeringID.MatchString(in.NetworkID) ||
			!peeringID.MatchString(in.PeerProjectID) || !peeringID.MatchString(in.PeerNetworkID) || in.NetworkID == in.PeerNetworkID {
			if err := h.requirePeering(ctx, project.ServiceIDs()); err != nil {
				return row, 0, err
			}
			return row, 0, httpx.BadRequest("Give two different network IDs and the other project's ID")
		}
		row.Requester = peering.Side{ProjectID: project.ID, NetworkID: in.NetworkID}
		row.Accepter = peering.Side{ProjectID: in.PeerProjectID, NetworkID: in.PeerNetworkID}
		row.CreatedBy = u.Sub
		var created bool
		row, created, err = h.requestPeering(r, u, project, row)
		activated = created && row.State == peering.Active
		if created && !activated {
			status = http.StatusAccepted
		}
	} else {
		if row.State != peering.Pending {
			return row, 0, peering.ErrState
		}
		var in peeringConsent
		if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || !peeringID.MatchString(in.LocalNetworkID) ||
			!peeringID.MatchString(in.PeerNetworkID) || len(in.LocalCIDRs) == 0 || len(in.PeerCIDRs) == 0 {
			return row, 0, httpx.BadRequest("Give both network IDs and both lists of address ranges")
		}
		row, err = h.acceptPeering(ctx, u, project, row, in)
		activated = err == nil
	}
	if err == nil && activated && h.SettlePeering(ctx, row.ID) == nil {
		row, err = h.peerings.Get(ctx, row.ID)
	}
	return row, status, err
}

// The request and any immediate acceptance commit together, including both projects' audit records.
func (h *Handler) peeringWrite(ctx context.Context, write func(context.Context) error) error {
	db := h.cloud.DB()
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		return err
	}
	return db.WithTx(ctx, write)
}

func (h *Handler) requestPeering(r *http.Request, u *user.User, project *Project, ask peering.Peering) (row peering.Peering, created bool, err error) {
	ctx := r.Context()
	network, err := h.peeringNetwork(ctx, ask.Requester)
	if err != nil {
		return row, false, err
	}
	if network == nil || !project.HasService(network.ServiceID) {
		return row, false, errNoPeering
	}
	if err := h.requirePeering(ctx, []string{network.ServiceID}); err != nil {
		return row, false, err
	}
	if err := refuseNewUsage(project); err != nil {
		return row, false, err
	}

	// standing judges a row that was there before.
	standing := func(row peering.Peering) error {
		// Pair keys contain network IDs only. A mistyped project must not reveal somebody else's row.
		if row.Requester.ProjectID != project.ID && row.Accepter.ProjectID != project.ID {
			return errNoPeering
		}
		if row.State == peering.Removing {
			return peeringConflict("The former connection is still being closed. Try again in a few minutes")
		}
		return nil
	}
	// A request that changes nothing is answered here: all locations share the lock below, and it is held through live checks.
	known := ask
	known.Requester = peeringSide(network)
	if old, found, err := h.peerings.Standing(ctx, known); err != nil || found {
		if err == nil {
			err = standing(old)
		}
		return old, false, err
	}

	// Never resolve the typed network, or even the project for a token, just to send a request.
	var target peering.Side
	other := project
	if project.ID == ask.Accepter.ProjectID {
		target = ask.Accepter
	} else if mediaBrowserSession(r) {
		other, err = h.svc.getProject(ctx, u.Sub, ask.Accepter.ProjectID, rbac.ProjectCloudResourceManage)
		if err == nil && h.policy.RequireProjectPermission(ctx, u.Sub, other, rbac.ProjectCloudResourceManage) == nil {
			target = ask.Accepter
		}
	}
	immediate := target.ProjectID != ""
	if immediate {
		// The limit of a network that is not the target project's stays unknown to the caller.
		peer, err := h.peeringNetwork(ctx, target)
		if err != nil {
			return row, false, err
		}
		if peer != nil {
			if err := h.peerings.CheckLiveLimit(ctx, peer.ID); err != nil {
				return row, false, err
			}
		}
	}

	ctx, unlock, err := h.lockSDN(ctx, ctx, SDNRequestWait)
	if err != nil {
		return row, false, err
	}
	defer unlock()
	plan, pathErr := h.peeringPath(ctx, ask.Requester, target)
	if pathErr != nil && len(plan.requester.CIDRs) == 0 {
		return row, false, pathErr
	}
	if plan.orgs[0] != project.OrganizationID || pathErr == nil && immediate && plan.orgs[1] != other.OrganizationID {
		return row, false, peeringConflict("Settings changed at the same time. Try again")
	}
	ask.Requester = plan.requester
	err = h.peeringWrite(ctx, func(ctx context.Context) error {
		row, created, err = h.peerings.Request(ctx, ask)
		if err != nil {
			return err
		}
		if !created {
			return standing(row) // an incoming request always needs explicit consent
		}
		if pathErr != nil {
			return pathErr // roll back any insert or replacement, but allow repeats while a site is down
		}
		if err := h.auditPeering(ctx, u, project, row, "NETWORK_PEERING_REQUEST"); err != nil || !immediate {
			return err
		}
		row, err = h.activatePeering(ctx, row.ID, plan, u.Sub)
		if err != nil {
			return err
		}
		return h.auditPeering(ctx, u, project, row, "NETWORK_PEERING_ACCEPT")
	})
	return row, created, err
}

type peeringConsent struct {
	LocalNetworkID string   `json:"localNetworkId"`
	LocalCIDRs     []string `json:"localCidrs"`
	PeerNetworkID  string   `json:"peerNetworkId"`
	PeerCIDRs      []string `json:"peerCidrs"`
}

func (h *Handler) acceptPeering(ctx context.Context, u *user.User, project *Project, row peering.Peering, in peeringConsent) (peering.Peering, error) {
	if err := refuseNewUsage(project); err != nil {
		return row, err
	}
	// Before the lock that all locations share, as in requestPeering.
	if err := h.peerings.CheckLiveLimit(ctx, row.Requester.NetworkID, row.Accepter.NetworkID); err != nil {
		return row, err
	}
	ctx, unlock, err := h.lockSDN(ctx, ctx, SDNRequestWait)
	if err != nil {
		return row, err
	}
	defer unlock()
	plan, err := h.peeringPath(ctx, row.Requester, row.Accepter)
	if plan.requester.NetworkID != "" && !slices.Equal(plan.requester.CIDRs, row.Requester.CIDRs) {
		return row, peering.ErrChanged
	}
	if err != nil {
		return row, err
	}
	if plan.orgs[1] != project.OrganizationID {
		return row, peeringConflict("Settings changed at the same time. Try again")
	}
	slices.Sort(in.LocalCIDRs)
	slices.Sort(in.PeerCIDRs)
	if in.LocalNetworkID != plan.accepter.NetworkID || in.PeerNetworkID != plan.requester.NetworkID ||
		!slices.Equal(in.LocalCIDRs, plan.accepter.CIDRs) || !slices.Equal(in.PeerCIDRs, plan.requester.CIDRs) {
		return row, peeringConflict("The networks changed since they were shown. Look at them again")
	}
	err = h.peeringWrite(ctx, func(ctx context.Context) error {
		row, err = h.activatePeering(ctx, row.ID, plan, u.Sub)
		if err != nil {
			return err
		}
		return h.auditPeering(ctx, u, project, row, "NETWORK_PEERING_ACCEPT")
	})
	return row, err
}

func (h *Handler) requirePeering(ctx context.Context, services []string) error {
	for _, id := range services {
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if es.IsProxmox() && !es.IsDisabled() && es.PVENetworkConfig().Peering.Enabled {
			return nil
		}
	}
	return errNoPeering
}

func (h *Handler) peeringNetwork(ctx context.Context, side peering.Side) (*cloud.CloudResource, error) {
	network, err := h.cloud.FindByID(ctx, side.NetworkID)
	if err != nil || network == nil || network.Type != cloud.TypeNetwork || network.ProjectID != side.ProjectID {
		return nil, err
	}
	return network, nil
}

func (h *Handler) auditPeering(ctx context.Context, u *user.User, project *Project, row peering.Peering, action string) error {
	ev := newProjectEvent(u, project, action)
	ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = "NETWORK_PEERING", row.ID, ""
	ev.ResourceMetadata = map[string]any{"requesterProjectId": row.Requester.ProjectID, "requesterNetworkId": row.Requester.NetworkID,
		"accepterProjectId": row.Accepter.ProjectID, "accepterNetworkId": row.Accepter.NetworkID}
	if err := h.audit.Log(ctx, ev); err != nil || action == "NETWORK_PEERING_REQUEST" || row.Requester.ProjectID == row.Accepter.ProjectID {
		return err
	}
	other := row.Requester
	if project.ID == other.ProjectID {
		other = row.Accepter
		if row.State == peering.Pending { // don't send an event to an unrelated project named by mistake
			if network, err := h.peeringNetwork(ctx, other); err != nil || network == nil {
				return err
			}
		}
	}
	peer, err := h.svc.repo.FindByID(ctx, other.ProjectID)
	if err != nil || peer == nil {
		return err
	}
	ev.ProjectID, ev.OrganizationID = peer.ID, peer.OrganizationID
	ev.Actor = &audit.AuditActor{Type: audit.ActorSystem}
	return h.audit.Log(ctx, ev)
}

// Keep the customer view separate from the stored row: no actor, vnet, health detail or provider settings.
type peeringView struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Direction string `json:"direction"`
	Local     struct {
		NetworkID string   `json:"networkId"`
		Name      string   `json:"name"`
		ServiceID string   `json:"serviceId"`
		CIDRs     []string `json:"cidrs"`
	} `json:"local"`
	Peer struct {
		ProjectID        string   `json:"projectId"`
		ProjectName      string   `json:"projectName,omitempty"`
		OrganizationName string   `json:"organizationName,omitempty"`
		NetworkID        string   `json:"networkId"`
		Name             string   `json:"name,omitempty"`
		ServiceID        string   `json:"serviceId,omitempty"`
		CIDRs            []string `json:"cidrs,omitempty"`
	} `json:"peer"`
	CreatedAt    time.Time  `json:"createdAt"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	SameLocation *bool      `json:"sameLocation,omitempty"`
}

func peeringStatus(row peering.Peering) string {
	switch {
	case row.State == peering.Pending:
		return "waiting"
	case row.State == peering.Removing:
		return "removing"
	case row.AppliedAt == nil:
		return "connecting"
	case row.Problem != "":
		return row.Problem
	default:
		return "connected"
	}
}

func (h *Handler) peeringView(ctx context.Context, projectID, networkID string, row peering.Peering) (peeringView, error) {
	v := peeringView{ID: row.ID, CreatedAt: row.CreatedAt, Status: peeringStatus(row), Direction: "outgoing"}
	local, peer := row.Requester, row.Accepter
	if local.ProjectID != projectID || peer.ProjectID == projectID && networkID == peer.NetworkID {
		local, peer = peer, local
		v.Direction = "incoming"
	}
	network, err := h.peeringNetwork(ctx, local)
	if err != nil {
		return v, err
	}
	if network != nil {
		v.Local.Name = cloudResourceName(network)
	}
	v.Local.NetworkID, v.Local.ServiceID, v.Local.CIDRs = local.NetworkID, local.ServiceID, local.CIDRs
	v.Peer.ProjectID, v.Peer.NetworkID = peer.ProjectID, peer.NetworkID
	if row.State == peering.Pending {
		v.ExpiresAt = &row.ExpiresAt
		if v.Direction == "outgoing" {
			return v, nil // only the typed IDs; no lookup of the destination
		}
		if network == nil {
			return v, errNoPeering
		}
		v.Local.ServiceID = network.ServiceID
		v.Local.CIDRs = append([]string{}, pve.NetworkCIDRs(network)...)
		slices.Sort(v.Local.CIDRs)
	}
	same := v.Local.ServiceID == peer.ServiceID
	v.SameLocation, v.Peer.ServiceID, v.Peer.CIDRs = &same, peer.ServiceID, peer.CIDRs
	other, err := h.peeringNetwork(ctx, peer)
	if err != nil {
		return v, err
	}
	if other != nil {
		v.Peer.Name = cloudResourceName(other)
	}
	project, err := h.svc.repo.FindByID(ctx, peer.ProjectID)
	if err != nil || project == nil {
		return v, err
	}
	v.Peer.ProjectName = project.Name
	if project.OrganizationID != "" {
		org, err := h.orgSvc.FindOrganization(ctx, project.OrganizationID)
		if err != nil {
			return v, err
		}
		if org != nil {
			v.Peer.OrganizationName = org.Name
		}
	}
	return v, nil
}

func (h *Handler) listPeerings(ctx context.Context, project *Project, networkID string) ([]peeringView, error) {
	rows, err := h.peerings.ForProject(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	items := []peeringView{}
	incoming := 0
	for _, row := range rows { // oldest first
		if networkID != "" && !(row.Requester.ProjectID == project.ID && row.Requester.NetworkID == networkID ||
			row.Accepter.ProjectID == project.ID && row.Accepter.NetworkID == networkID) {
			continue
		}
		waiting := row.State == peering.Pending && row.Accepter.ProjectID == project.ID
		if waiting && incoming >= peering.MaxOpen {
			continue
		}
		v, err := h.peeringView(ctx, project.ID, networkID, row)
		if errors.Is(err, errNoPeering) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if waiting {
			incoming++
		}
		items = append(items, v)
	}
	if len(rows) == 0 {
		return items, h.requirePeering(ctx, project.ServiceIDs())
	}
	return items, nil
}
