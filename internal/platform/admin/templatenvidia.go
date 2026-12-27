package admin

// templatenvidia.go: "Add NVIDIA driver" (docs/template-updates.md, "Images with the NVIDIA driver"):
//
//	GET    /admin/template-updates/nvidia?serviceId=   the images that can get the driver, those that have it, the jobs (admin:service:read)
//	POST   /admin/template-updates/nvidia              make them (admin:service:manage)
//	DELETE /admin/template-updates/nvidia/{id}         destroy one (admin:service:manage)
//
// The handler reads the provider and keeps the operator's two answers on it, NVIDIA's licence and the GeForce switch;
// internal/templateupdates decides and acts. NvidiaRunner gives the runner of the jobs what it reads of a provider.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// nvidiaGeForce is the GeForce switch of a provider and why it is asked: the cards that it is about, by node, address and
// mapping. Empty Cards: there is none, and the dialog shows no switch.
type nvidiaGeForce struct {
	On     bool     `json:"on"`
	Cards  []string `json:"cards"`
	Silent []string `json:"silentNodes"` // these did not say what their cards are
}

type nvidiaView struct {
	ServiceID string `json:"serviceId"`
	Enabled   bool   `json:"vmUpdatesEnabled"`
	// NetworkProblem is why no image can be made: the smoke-test network ("" = none known).
	NetworkProblem string                            `json:"networkProblem,omitempty"`
	Licence        *externalservice.PVENvidiaLicence `json:"licence,omitempty"` // absent = to be confirmed
	GeForce        nvidiaGeForce                     `json:"geforce"`
	Lines          []templateupdates.NvidiaLine      `json:"lines"`
	Images         []templateupdates.NvidiaImage     `json:"images"`
}

func pveUnreadable() error {
	return &templateupdates.LifecycleError{Status: http.StatusBadGateway, Code: "pve_unreadable", Message: "The provider's cluster could not be read; nothing was changed"}
}

func (h *Handler) templateUpdatesNvidiaGet(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, templateUpdatesReadPerm) || !h.templateUpdatesReady(w) {
		return
	}
	ctx := r.Context()
	es, ps, err := h.lifecyclePVE(ctx, r.URL.Query().Get("serviceId"))
	if err != nil {
		templateUpdatesErr(w, err)
		return
	}
	inventory, err := templateupdates.ReadProviderRows(ctx, ps.C)
	if err != nil {
		templateUpdatesErr(w, pveUnreadable())
		return
	}
	out := nvidiaView{ServiceID: es.ID, Enabled: h.templateUpdates.VMEnabled, Lines: templateupdates.NvidiaLines(inventory.Rows), GeForce: geForceOf(ctx, es, ps)}
	if out.Lines == nil {
		out.Lines = []templateupdates.NvidiaLine{}
	}
	if err := SmokeNetworkOf(es).Validate(); err != nil {
		out.NetworkProblem = err.Error()
	}
	if l, accepted := es.PVENvidiaLicence(); accepted {
		out.Licence = &l
	}
	if out.Images, err = h.templateUpdates.NvidiaImages(ctx, es.ID, inventory, h.nvidiaUsers(false), h.nvidiaUsers(true)); err != nil {
		templateUpdatesErr(w, err)
		return
	}
	httpx.OK(w, out)
}

// geForceOf asks Proxmox which cards of the provider's GPU mappings are GeForce cards. What cannot be read is said by the node.
func geForceOf(ctx context.Context, es *externalservice.ExternalService, ps *pve.Service) nvidiaGeForce {
	out := nvidiaGeForce{On: es.PVENvidiaGeForce(), Cards: []string{}, Silent: []string{}}
	var mappings []string
	for _, ids := range es.PVEGPUAliases() {
		mappings = append(mappings, ids...)
	}
	if len(mappings) == 0 {
		return out
	}
	cards, err := ps.DriverCards(ctx, mappings, "", true)
	if err != nil {
		out.Silent = append(out.Silent, "all nodes")
		return out
	}
	out.Cards, out.Silent = append(out.Cards, cards.GeForce...), append(out.Silent, cards.Silent...)
	slices.Sort(out.Cards)
	return out
}

// Share provider reads across the images on one page, never across deletes.
type nodeImageUsage struct {
	clusters map[string][]kamaji.NodeImageUse
	roots    map[string]string
}

// nvidiaUsers is templateUsers, and the server images that the provider's own config names by VMID. That config is read when it is
// asked, not when the call began: a delete asks under NvidiaImagesLock, so a pin that was saved in between counts.
func (h *Handler) nvidiaUsers(nodeImage bool) templateupdates.TemplateUsers {
	var live *nodeImageUsage
	if nodeImage {
		live = &nodeImageUsage{clusters: make(map[string][]kamaji.NodeImageUse), roots: make(map[string]string)}
	}
	var readErr error // do not retry a failed provider once per image on this page
	return func(ctx context.Context, serviceID, node string, vmid int) ([]string, error) {
		if readErr != nil {
			return nil, readErr
		}
		out, err := h.templateUsersWithClusters(ctx, serviceID, node, vmid, live)
		if err != nil {
			readErr = err
			return nil, err
		}
		es, err := h.esSvc.Get(ctx, serviceID)
		if err != nil {
			return nil, err
		}
		for _, slug := range pinnedAs(es, node, vmid) {
			out = append(out, "the provider's templates, entry "+slug)
		}
		return out, nil
	}
}

// pinnedAs lists the slugs under which config.templates names template vmid on node.
func pinnedAs(es *externalservice.ExternalService, node string, vmid int) (slugs []string) {
	for _, t := range es.PVETemplates() {
		if t.Node == node && t.VMID == vmid {
			slugs = append(slugs, t.Slug)
		}
	}
	return slugs
}

func (h *Handler) templateUpdatesNvidia(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, templateUpdatesManagePerm) || !h.templateUpdatesReady(w) {
		return
	}
	var req struct {
		ServiceID     string   `json:"serviceId"`
		Lines         []string `json:"lines"`
		AcceptLicence bool     `json:"acceptLicence,omitempty"`
		GeForce       *bool    `json:"geforce,omitempty"` // absent = the switch stays as it is
	}
	if !decodeStrictBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	es, ps, err := h.lifecyclePVE(ctx, req.ServiceID)
	if err != nil {
		templateUpdatesErr(w, err)
		return
	}
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		templateUpdatesErr(w, pveUnreadable())
		return
	}
	// Everything that refuses comes before the answers are kept: a yes is stored with the run that it was given for.
	_, accepted := es.PVENvidiaLicence()
	if err := h.templateUpdates.CheckNvidia(rows, req.Lines, accepted || req.AcceptLicence, func(node string) error {
		return templateupdates.CheckSmokeNetwork(ctx, ps.C, node, SmokeNetworkOf(es))
	}); err != nil {
		templateUpdatesErr(w, err)
		return
	}
	actor := h.actor(r)
	after := map[string]any{"action": "nvidia-driver", "serviceId": es.ID, "lines": req.Lines}
	type job struct {
		ID   string `json:"id"`
		Line string `json:"line"`
		Node string `json:"node"`
	}
	jobs := []job{}
	var before externalservice.PVENvidiaAnswers
	// The answers and the jobs, or nothing.
	if err := h.templateUpdates.DB.WithTx(ctx, func(tc context.Context) error {
		yes := ""
		if req.AcceptLicence {
			yes = actor
		}
		var now externalservice.PVENvidiaAnswers
		var err error
		if before, now, err = h.esSvc.AnswerPVENvidiaDriver(tc, es.ID, yes, req.GeForce); err != nil {
			return err
		}
		recs, err := h.templateUpdates.EnqueueNvidia(tc, es.ID, rows, req.Lines, now.Accepted, actor)
		if err != nil {
			return err
		}
		for _, rec := range recs {
			jobs = append(jobs, job{rec.ID, rec.Payload.Line(), rec.Payload.Node})
		}
		// Of two first calls at the same time one gave the yes, and the row of the other does not say so.
		if now.Accepted && !before.Accepted {
			after["licence"] = "The NVIDIA driver is NVIDIA's software; NVIDIA's licence applies to whoever runs this site: confirmed by " + actor
		}
		if now.GeForce != before.GeForce {
			after["geforce"] = now.GeForce
		}
		return nil
	}); err != nil {
		templateUpdatesErr(w, err)
		return
	}
	after["jobs"] = jobs
	audit.RecordSnapshots(ctx, map[string]any{"geforce": before.GeForce, "licenceConfirmed": before.Accepted}, after)
	httpx.OK(w, map[string]any{"jobs": jobs})
}

func (h *Handler) templateUpdatesNvidiaDelete(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, templateUpdatesManagePerm) || !h.templateUpdatesReady(w) {
		return
	}
	id := chi.URLParam(r, "id")
	rec, err := h.templateUpdates.Nvidia.LoadNvidia(r.Context(), id)
	if err == nil && rec == nil {
		err = &templateupdates.LifecycleError{Status: http.StatusNotFound, Code: "not_found", Message: "No driver image with that id"}
	}
	if err != nil {
		templateUpdatesErr(w, err)
		return
	}
	_, ps, err := h.lifecyclePVE(r.Context(), rec.Payload.ServiceID)
	if err != nil {
		templateUpdatesErr(w, err)
		return
	}
	users := h.nvidiaUsers(rec.Payload.Variant == "kubernetes")
	res, err := h.templateUpdates.DeleteNvidia(r.Context(), ps.C, users, id)
	if err != nil {
		templateUpdatesErr(w, err)
		return
	}
	if res.NoOp {
		audit.NoEvent(r.Context())
	}
	audit.RecordSnapshots(r.Context(), map[string]any{"deleted": false}, map[string]any{"deleted": !res.Unchanged, "action": "delete-nvidia-image", "job": id,
		"slug": res.Slug, "serviceId": res.ServiceID, "node": rec.Payload.Node, "deletedVmids": res.Changed, "unchanged": res.Unchanged})
	httpx.OK(w, res)
}

// NvidiaRunner is the runner of the jobs that add the NVIDIA driver to an image, for every Proxmox provider.
func NvidiaRunner(svc *templateupdates.Service, jobs *durablejobs.Store, providers *externalservice.Service, pveFor func(*externalservice.ExternalService) (*pve.Service, error),
	pg *pgdoc.DB, logAudit func(audit.AuditEvent), lease time.Duration, log *slog.Logger) *templateupdates.NvidiaRunner {
	provider := func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
		es, err := providers.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) || err == nil && (es == nil || !es.IsProxmox()) {
			return nil, &templateupdates.Permanent{Code: templateupdates.SmokeProviderMissing, Message: "the target Proxmox provider no longer exists"}
		}
		return es, err
	}
	return &templateupdates.NvidiaRunner{
		Store: jobs, Receipts: svc.Nvidia, Lease: lease, Log: log, Dead: svc.Nvidia.DeadUncleaned, ClaimDead: jobs.ClaimDead, Lock: pg.TryAdvisoryLock,
		Build: func(ctx context.Context, p templateupdates.NvidiaPayload) (*templateupdates.NvidiaExecutor, error) {
			es, err := provider(ctx, p.ServiceID)
			if err != nil {
				return nil, err
			}
			ps, err := pveFor(es)
			if err != nil {
				return nil, err
			}
			return &templateupdates.NvidiaExecutor{PVE: ps.C, Receipts: svc.Nvidia, Network: SmokeNetworkOf(es), HeadroomPct: es.PVEStorageHeadroomPct(),
				Bounds: templateupdates.SmokeExecutor{Others: svc.SmokeVMs}, Import: svc.HoldImport,
				Pinned: func(ctx context.Context, node string, vmid int) (bool, error) { // read then: the job ran for many minutes
					es, err := provider(ctx, p.ServiceID)
					if err != nil {
						return false, err
					}
					return len(pinnedAs(es, node, vmid)) > 0, nil
				}}, nil
		},
		// The driver images follow their plain ones. A provider whose operator has not confirmed NVIDIA's licence has none.
		Follow: func(ctx context.Context) error {
			services, err := providers.ListByType(ctx, externalservice.TypeCloud)
			if err != nil {
				return err
			}
			var errs []error
			for i := range services {
				es := &services[i]
				if _, accepted := es.PVENvidiaLicence(); !accepted || !es.IsProxmox() || es.IsDisabled() {
					continue
				}
				ps, err := pveFor(es)
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", es.ID, err))
					continue
				}
				rows, err := ps.C.ClusterResources(ctx, "vm")
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", es.ID, err))
					continue
				}
				queued, err := svc.FollowNvidia(ctx, es.ID, rows, func(ctx context.Context, node string) error {
					return templateupdates.CheckSmokeNetwork(ctx, ps.C, node, SmokeNetworkOf(es))
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", es.ID, err))
				}
				for _, rec := range queued {
					log.Info("driver image: a newer plain image is published; the driver is added to it", "job", rec.ID, "image", rec.Payload.BaseName, "node", rec.Payload.Node)
				}
			}
			return errors.Join(errs...)
		},
		// One SYSTEM audit row per finished job: customers see a new image, and a follow-up run has no request of its own.
		OnFinish: func(rec templateupdates.NvidiaReceipt) {
			ev := audit.SystemEvent()
			ev.Action, ev.ResourceType, ev.ResourceID = audit.ActionCreate, "EXTERNAL_SERVICE", rec.Payload.ServiceID
			ev.ResourceDisplayName = "nvidia-driver " + rec.Payload.Name()
			ev.Outcome = audit.OutcomeSuccess
			if rec.Step != templateupdates.NvidiaSucceeded {
				ev.Outcome = audit.OutcomeFailure
			}
			for _, c := range [][2]string{{"job", rec.ID}, {"requestedBy", rec.RequestedBy}, {"node", rec.Payload.Node}, {"madeFrom", rec.Payload.BaseName}, {"driver", rec.Driver}, {"code", rec.Code}} {
				if c[1] != "" {
					ev.Changes = append(ev.Changes, audit.PropertyChange{Field: c[0], NewValue: c[1]})
				}
			}
			logAudit(ev)
		},
	}
}
