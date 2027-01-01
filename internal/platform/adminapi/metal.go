package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// SetMetal enables the operator-only ledger. The persisted deletion fence is
// wired separately and is never disabled by removing the routes.
func (h *Handler) SetMetal(store *metal.Store) { h.metal = store }

// SetMetalStock mounts the stock routes only with a rental site configuration.
func (h *Handler) SetMetalStock(site *config.MetalSite) { h.metalStock = site }

func (h *Handler) SetMetalBind(f func(context.Context, string, metal.NetworkRequest, string) (metal.NetworkBinding, bool, error)) {
	h.metalBind = f
}

// SetMetalQualify needs the site file: a qualification is bound to its wire settings.
func (h *Handler) SetMetalQualify(f func(context.Context, metal.QualificationRequest, string) (metal.Qualification, error)) {
	h.metalQualify = f
}

// SetMetalWireScript needs the site file, which names the wire bridge. f takes a node and its network port.
func (h *Handler) SetMetalWireScript(f func(node, port string) (string, error)) {
	h.metalWireScript = f
}

// MetalMaintainer is the machine job (metal.Maintainer).
type MetalMaintainer interface {
	// Begin prepares an enrolled machine, or with evidence releases a quarantined one.
	Begin(ctx context.Context, id, evidence, actor string) (metal.Maintenance, bool, error)
	Adopt(ctx context.Context, id, evidence, actor string) (metal.Maintenance, bool, error)
	Return(ctx context.Context, leaseID, projectID, evidence, actor string) (metal.Receipt, bool, error)
	// Restore takes a rental that a port fault has quarantined back to its customer.
	Restore(ctx context.Context, leaseID, projectID, evidence, actor string) (metal.Receipt, bool, error)
	// SendLogin gives the engine the saved BMC login of a rented machine.
	SendLogin(ctx context.Context, id string) error
	Disagreements() []string
}

// SetMetalFence mounts the comparison after a restored database, and the way to open the fence again.
func (h *Handler) SetMetalFence(compare func(context.Context) (metal.FenceReport, error), open func(ctx context.Context, evidence, actor string) (metal.FenceReport, bool, error)) {
	h.metalFence, h.metalOpenFence = compare, open
}

// SetMetalMaintenance needs an install engine.
func (h *Handler) SetMetalMaintenance(m MetalMaintainer) { h.metalMaintain = m }

func (h *Handler) SetMetalIronic(f func(context.Context, string, metal.IronicRequest, string) (metal.Receipt, bool, error)) {
	h.metalIronic = f
}

func (h *Handler) SetMetalDelivery(f func(context.Context, string, metal.DeliveryRequest, string) (metal.Receipt, bool, error)) {
	h.metalDelivery = f
}

// SetMetalPort mounts the port routes. step runs every change of a lease, so that a retirement first deletes its port VM
// and a return closes the port at once.
func (h *Handler) SetMetalPort(change func(context.Context, string, metal.PortRequest, string) (metal.Port, bool, error),
	step func(context.Context, string, func() (metal.Receipt, bool, error)) (metal.Receipt, bool, error)) {
	h.metalPort, h.metalStep = change, step
}

func (h *Handler) stepMetal(ctx context.Context, id string, step func() (metal.Receipt, bool, error)) (metal.Receipt, bool, error) {
	if h.metalStep == nil {
		return step()
	}
	return h.metalStep(ctx, id, step)
}

func (h *Handler) routeMetal(r chi.Router) {
	if h.metal != nil {
		h.MetalRoutes(r)
	}
}

// MetalRoutes mounts /metal after SetMetal. The caller authorizes: the gate of this API, or the console's (admin.Handler.SetMetalRoutes).
func (h *Handler) MetalRoutes(r chi.Router) {
	r.Route("/metal", func(r chi.Router) {
		r.Get("/machines", h.metalMachines)
		r.Post("/machines", h.metalEnroll)
		r.Put("/machines/{id}/identity", h.metalCorrect)
		r.Post("/machines/{id}/retire", h.metalRetire)
		if h.metalStock != nil {
			r.Get("/site", h.metalSite)
		}
		if h.metalHosts != nil {
			h.routeMetalHosts(r)
		}
		if h.metalStock != nil && h.metalStock.Rental != nil {
			r.Put("/machines/{id}/engine", h.metalConfigureEngine)
			r.Get("/projects", h.metalProjectLimits)
			r.Put("/projects/{id}/limit", h.metalProjectLimit)
			r.Get("/stock", h.metalListStock)
			if h.metalMaintain != nil {
				r.Post("/machines/{id}/prepare", h.metalPrepare)
				r.Post("/machines/{id}/release-quarantine", h.metalRelease)
				r.Post("/machines/{id}/adopt", h.metalAdopt)
				r.Post("/leases/{id}/return", h.metalRental(h.metalMaintain.Return))
				r.Post("/leases/{id}/restore", h.metalRental(h.metalMaintain.Restore))
				r.Get("/machines/{id}/maintenance", h.metalMaintenance)
			}
		}
		if h.metalFence != nil {
			r.Get("/fence", h.metalGetFence)
			r.Post("/fence", h.metalPostFence)
		}
		if h.metalQualify != nil {
			r.Get("/qualifications", h.metalQualifications)
			r.Post("/qualifications", h.metalQualifyNode)
		}
		if h.metalWireScript != nil {
			r.Get("/wire-script", h.metalGetWireScript)
		}
		if h.metalProfiles != nil {
			h.routeMetalProfiles(r)
		}
		r.Get("/leases", h.metalLeases)
		r.Post("/leases", h.metalReserve)
		r.Get("/leases/{id}", h.metalLease)
		r.Get("/leases/{id}/receipts", h.metalReceipts)
		r.Post("/leases/{id}/transitions", h.metalAdvance)
		if h.metalIronic != nil {
			r.Post("/leases/{id}/ironic/reconcile", h.metalReconcileIronic)
		}
		if h.metalDelivery != nil {
			r.Post("/leases/{id}/delivery", h.metalAdvanceDelivery)
		}
		if h.metalWorker != nil {
			r.Post("/leases/{id}/worker-check", h.metalWorkerCheck)
		}
		if h.metalIntent != nil {
			r.Post("/leases/{id}/worker-intents", h.recordWorkerIntent)
			r.Get("/leases/{id}/worker-intents/{request}", h.readWorkerIntent)
			r.Post("/leases/{id}/worker-intents/{request}/cancel", h.cancelWorkerIntent)
		}
		if h.metalWorkerBind != nil {
			r.Post("/leases/{id}/worker-intents/{request}/bind", h.bindWorkerIntent)
		}
		if h.metalWorkerJoin != nil {
			r.Post("/leases/{id}/worker-intents/{request}/join", h.joinWorkerIntent)
		}
		if h.metalDetach != nil {
			r.Post("/leases/{id}/worker-intents/{request}/detach", h.detachWorkerIntent)
		}
		if h.metalPort != nil {
			r.Get("/leases/{id}/port", h.metalGetPort)
			r.Post("/leases/{id}/port", h.metalChangePort)
		}
		if h.metalBind != nil {
			r.Get("/leases/{id}/network", h.metalGetNetwork)
			r.Post("/leases/{id}/network", h.metalBindNetwork)
		}
	})
}

func (h *Handler) metalAdvanceDelivery(w http.ResponseWriter, r *http.Request) {
	var in metal.DeliveryRequest
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	actor := h.actorEvent(r).Actor.ID
	out, applied, err := h.stepMetal(r.Context(), id, func() (metal.Receipt, bool, error) {
		return h.metalDelivery(r.Context(), id, in, actor)
	})
	if metalError(w, err) {
		return
	}
	if applied {
		h.logAdmin(r, "UPDATE", "METAL_LEASE", id, "")
		writeCreated(w, out)
	} else {
		writeEntity(w, out)
	}
}

func (h *Handler) metalReconcileIronic(w http.ResponseWriter, r *http.Request) {
	var in metal.IronicRequest
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	actor := h.actorEvent(r).Actor.ID
	receipt, applied, err := h.stepMetal(r.Context(), id, func() (metal.Receipt, bool, error) {
		return h.metalIronic(r.Context(), id, in, actor)
	})
	if metalError(w, err) {
		return
	}
	if applied {
		h.logAdmin(r, "UPDATE", "METAL_LEASE", id, "")
		writeCreated(w, receipt)
	} else {
		writeEntity(w, receipt)
	}
}

func metalError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, metal.ErrInvalid):
		badRequest(w, err.Error())
	case errors.Is(err, metal.ErrNotFound):
		apiNotFoundMsg(w, err.Error())
	case errors.Is(err, metal.ErrConflict):
		conflict(w, err.Error())
	case errors.Is(err, metal.ErrUnread):
		writeErr(w, http.StatusBadGateway, "BAD_GATEWAY", err.Error())
	case refused(w, err):
	default:
		failed(w, err, "Metal ledger unavailable")
	}
	return true
}

func (h *Handler) metalGetNetwork(w http.ResponseWriter, r *http.Request) {
	b, err := h.metal.Network(r.Context(), chi.URLParam(r, "id"))
	if !metalError(w, err) {
		writeEntity(w, b)
	}
}

func (h *Handler) metalBindNetwork(w http.ResponseWriter, r *http.Request) {
	var in metal.NetworkRequest
	if !metalBody(w, r, &in) {
		return
	}
	b, created, err := h.metalBind(r.Context(), chi.URLParam(r, "id"), in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if created {
		h.logAdmin(r, "UPDATE", "METAL_LEASE", b.LeaseID, "")
		writeCreated(w, b)
	} else {
		writeEntity(w, b)
	}
}

func (h *Handler) metalGetFence(w http.ResponseWriter, r *http.Request) {
	out, err := h.metalFence(r.Context())
	if !metalError(w, err) {
		writeEntity(w, out)
	}
}

func (h *Handler) metalPostFence(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EvidenceRef string `json:"evidence_ref"`
	}
	if !metalBody(w, r, &in) {
		return
	}
	if in.EvidenceRef == "" {
		badRequest(w, "evidence_ref is required")
		return
	}
	out, opened, err := h.metalOpenFence(r.Context(), in.EvidenceRef, h.actorEvent(r).Actor.ID)
	if opened { // also when the report after it failed
		h.logAdmin(r, "UPDATE", "METAL_FENCE", in.EvidenceRef, "")
	}
	if !metalError(w, err) {
		writeEntity(w, out)
	}
}

func (h *Handler) metalGetPort(w http.ResponseWriter, r *http.Request) {
	p, err := h.metal.Port(r.Context(), chi.URLParam(r, "id"))
	if !metalError(w, err) {
		writeEntity(w, p)
	}
}

func (h *Handler) metalChangePort(w http.ResponseWriter, r *http.Request) {
	var in metal.PortRequest
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	p, applied, err := h.metalPort(r.Context(), id, in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if applied {
		h.logAdmin(r, "UPDATE", "METAL_LEASE", id, "")
		writeCreated(w, p)
	} else {
		writeEntity(w, p)
	}
}

// Reject unknown attributes to avoid silently accepting, for example, a BMC
// password or an unsupported network field in an operator input document.
func metalBody(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeMetalBody(w, r, v, false)
}

func decodeMetalBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if allowEmpty && err == io.EOF {
		return true
	}
	if err != nil || d.Decode(new(any)) != io.EOF {
		badRequest(w, "Malformed Metal request body")
		return false
	}
	return true
}

func (h *Handler) metalMachines(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	rows, err := h.metal.Machines(r.Context(), p.Marker, p.Limit+1)
	if !metalError(w, err) {
		items, next := pageOut(p, rows, func(m metal.Machine) string { return m.ID })
		writeList(w, items, next)
	}
}

func (h *Handler) metalConfigureEngine(w http.ResponseWriter, r *http.Request) {
	var in metal.EngineSettings
	if !metalBody(w, r, &in) {
		return
	}
	if !slices.ContainsFunc(h.metalStock.Rental.Classes, func(c config.MetalClass) bool { return c.Slug == in.Class }) {
		badRequest(w, "Unknown Metal class")
		return
	}
	m, err := h.metal.ConfigureEngine(r.Context(), h.metalStock.Site, chi.URLParam(r, "id"), in, h.es)
	if metalError(w, err) {
		return
	}
	h.logAdmin(r, "UPDATE", "METAL_MACHINE", m.ID, "")
	if h.metalMaintain != nil {
		err = h.metalMaintain.SendLogin(r.Context(), m.ID)
	}
	if !metalError(w, err) {
		writeEntity(w, m)
	}
}

func (h *Handler) metalPrepare(w http.ResponseWriter, r *http.Request) {
	h.metalBegin(w, r, "", h.metalMaintain.Begin)
}

func (h *Handler) metalRelease(w http.ResponseWriter, r *http.Request) {
	h.metalEvidence(w, r, h.metalMaintain.Begin)
}

func (h *Handler) metalAdopt(w http.ResponseWriter, r *http.Request) {
	h.metalEvidence(w, r, h.metalMaintain.Adopt)
}

type metalWork func(ctx context.Context, id, evidence, actor string) (metal.Maintenance, bool, error)

func (h *Handler) metalEvidence(w http.ResponseWriter, r *http.Request, begin metalWork) {
	var in struct {
		EvidenceRef string `json:"evidence_ref"`
	}
	if !metalBody(w, r, &in) {
		return
	}
	if in.EvidenceRef == "" {
		badRequest(w, "evidence_ref is required")
		return
	}
	h.metalBegin(w, r, in.EvidenceRef, begin)
}

// metalRental records the authorized return of a rental, or its way back from quarantine. The answer is that record, also
// to a repeat; the erase, or the opening of the port, follows.
func (h *Handler) metalRental(record func(ctx context.Context, leaseID, projectID, evidence, actor string) (metal.Receipt, bool, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ProjectID   string `json:"project_id"`
			EvidenceRef string `json:"evidence_ref"`
		}
		if !metalBody(w, r, &in) {
			return
		}
		if in.EvidenceRef == "" {
			badRequest(w, "evidence_ref is required")
			return
		}
		id := chi.URLParam(r, "id")
		out, created, err := record(r.Context(), id, in.ProjectID, in.EvidenceRef, h.actorEvent(r).Actor.ID)
		if metalError(w, err) {
			return
		}
		if created {
			h.logAdmin(r, "UPDATE", "METAL_LEASE", id, "")
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"data": out})
	}
}

// metalBegin answers 202 with the work that is under way, also to a repeat.
func (h *Handler) metalBegin(w http.ResponseWriter, r *http.Request, evidence string, begin metalWork) {
	m, created, err := begin(r.Context(), chi.URLParam(r, "id"), evidence, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if created {
		h.logAdmin(r, "UPDATE", "METAL_MACHINE", m.MachineID, "")
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"data": m})
}

func (h *Handler) metalMaintenance(w http.ResponseWriter, r *http.Request) {
	m, err := h.metal.Maintenance(r.Context(), chi.URLParam(r, "id"))
	if !metalError(w, err) {
		writeEntity(w, m)
	}
}

// metalSite answers the site file. The engine login stays out of it, also as the path of its password.
func (h *Handler) metalSite(w http.ResponseWriter, _ *http.Request) {
	site := *h.metalStock
	if site.Engine != nil {
		site.Engine = &config.MetalEngine{URL: site.Engine.URL}
	}
	if site.Hosts != nil {
		hosts := *site.Hosts
		hosts.ISO = filepath.Base(hosts.ISO)
		site.Hosts = &hosts
	}
	writeEntity(w, site)
}

func (h *Handler) metalProjectLimits(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	rows, err := h.metal.ProjectLimits(r.Context(), p.Marker, p.Limit+1)
	if !metalError(w, err) {
		items, next := pageOut(p, rows, func(l metal.ProjectLimit) string { return l.ProjectID })
		writeList(w, items, next)
	}
}

func (h *Handler) metalProjectLimit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MaxMachines *int32 `json:"max_machines"`
		ISO         *bool  `json:"iso,omitempty"` // left out: as it is
	}
	if !metalBody(w, r, &in) {
		return
	}
	if in.MaxMachines == nil {
		badRequest(w, "max_machines is required")
		return
	}
	id := chi.URLParam(r, "id")
	err := h.metal.SetProjectLimit(r.Context(), id, *in.MaxMachines)
	if err == nil && in.ISO != nil {
		err = h.metal.SetProjectISO(r.Context(), id, *in.ISO)
	}
	if !metalError(w, err) {
		h.logAdmin(r, "UPDATE", "METAL_PROJECT_LIMIT", id, "")
		writeEntity(w, in)
	}
}

func (h *Handler) metalListStock(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	rows, err := h.metal.Stock(r.Context(), h.metalStock.Site, p.Marker, p.Limit+1)
	if !metalError(w, err) {
		items, next := pageOut(p, rows, func(m metal.Machine) string { return m.ID })
		body := map[string]any{"data": items}
		if next != "" {
			body["next_marker"] = next
		}
		if h.metalMaintain != nil {
			if wrong := h.metalMaintain.Disagreements(); len(wrong) > 0 {
				body["engine_disagreements"] = wrong
			}
		}
		writeJSON(w, http.StatusOK, body)
	}
}

func (h *Handler) metalEnroll(w http.ResponseWriter, r *http.Request) {
	var in metal.Enrollment
	if !metalBody(w, r, &in) {
		return
	}
	m, err := h.metal.Enroll(r.Context(), in, h.actorEvent(r).Actor.ID)
	if !metalError(w, err) {
		h.logAdmin(r, "CREATE", "METAL_MACHINE", m.ID, "")
		writeCreated(w, m)
	}
}

func (h *Handler) metalCorrect(w http.ResponseWriter, r *http.Request) {
	var in metal.Correction
	if !metalBody(w, r, &in) {
		return
	}
	before, m, err := h.metal.CorrectIdentity(r.Context(), chi.URLParam(r, "id"), in)
	if !metalError(w, err) {
		h.logAdmin(r, "UPDATE", "METAL_MACHINE", m.ID, "",
			audit.PropertyChange{Field: "identity", OldValue: before.Identity, NewValue: m.Identity},
			audit.PropertyChange{Field: "qualification_ref", OldValue: before.QualificationRef, NewValue: m.QualificationRef})
		writeEntity(w, m)
	}
}

func (h *Handler) metalRetire(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EvidenceRef string `json:"evidence_ref"`
	}
	if !metalBody(w, r, &in) {
		return
	}
	m, applied, err := h.metal.RetireMachine(r.Context(), chi.URLParam(r, "id"), in.EvidenceRef, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if applied {
		h.logAdmin(r, "UPDATE", "METAL_MACHINE", m.ID, "", audit.PropertyChange{Field: "stock_state", NewValue: m.StockState},
			audit.PropertyChange{Field: "evidence_ref", NewValue: in.EvidenceRef})
	}
	writeEntity(w, m)
}

func (h *Handler) metalQualifications(w http.ResponseWriter, r *http.Request) {
	rows, err := h.metal.Qualifications(r.Context())
	if !metalError(w, err) {
		writeList(w, rows, "")
	}
}

func (h *Handler) metalQualifyNode(w http.ResponseWriter, r *http.Request) {
	var in metal.QualificationRequest
	if !metalBody(w, r, &in) {
		return
	}
	q, err := h.metalQualify(r.Context(), in, h.actorEvent(r).Actor.ID)
	if !metalError(w, err) {
		h.logAdmin(r, "UPDATE", "METAL_NODE", q.Node, "")
		writeCreated(w, q)
	}
}

// metalGetWireScript answers plain text for a root shell on the node. It changes nothing and is no proof that the
// command was run.
func (h *Handler) metalGetWireScript(w http.ResponseWriter, r *http.Request) {
	script, err := h.metalWireScript(r.URL.Query().Get("node"), r.URL.Query().Get("port"))
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	io.WriteString(w, script)
}

func (h *Handler) metalLeases(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	rows, err := h.metal.Leases(r.Context(), p.Marker, p.Limit+1)
	if !metalError(w, err) {
		items, next := pageOut(p, rows, func(l metal.Lease) string { return l.ID })
		writeList(w, items, next)
	}
}

func (h *Handler) metalReserve(w http.ResponseWriter, r *http.Request) {
	var in metal.Reservation
	if !metalBody(w, r, &in) {
		return
	}
	l, created, err := h.metal.Reserve(r.Context(), in, h.actorEvent(r).Actor.ID)
	if metalError(w, err) {
		return
	}
	if created {
		h.logAdmin(r, "CREATE", "METAL_LEASE", l.ID, "")
		writeCreated(w, l)
	} else {
		writeEntity(w, l)
	}
}

func (h *Handler) metalLease(w http.ResponseWriter, r *http.Request) {
	l, err := h.metal.Lease(r.Context(), chi.URLParam(r, "id"))
	if !metalError(w, err) {
		writeEntity(w, l)
	}
}

func (h *Handler) metalReceipts(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	var marker int64
	if p.Marker != "" {
		var err error
		if marker, err = strconv.ParseInt(p.Marker, 10, 64); err != nil || marker <= 0 {
			badRequest(w, "Metal receipt marker must be a positive revision")
			return
		}
	}
	rows, err := h.metal.Receipts(r.Context(), chi.URLParam(r, "id"), marker, p.Limit+1)
	if !metalError(w, err) {
		items, next := pageOut(p, rows, func(r metal.Receipt) string { return strconv.FormatInt(r.Revision, 10) })
		writeList(w, items, next)
	}
}

func (h *Handler) metalAdvance(w http.ResponseWriter, r *http.Request) {
	var in metal.Transition
	if !metalBody(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	actor := h.actorEvent(r).Actor.ID
	receipt, applied, err := h.stepMetal(r.Context(), id, func() (metal.Receipt, bool, error) {
		return h.metal.Advance(r.Context(), id, in, actor)
	})
	if metalError(w, err) {
		return
	}
	if applied {
		h.logAdmin(r, "UPDATE", "METAL_LEASE", id, "")
		writeCreated(w, receipt)
	} else {
		writeEntity(w, receipt)
	}
}
