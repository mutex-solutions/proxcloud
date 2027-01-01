package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// SetMetalHosts mounts the new-node routes for a site with host provisioning configured.
func (h *Handler) SetMetalHosts(s *metal.HostService) { h.metalHosts = s }

func (h *Handler) routeMetalHosts(r chi.Router) {
	s := h.metalHosts
	r.Get("/hosts", h.listMetalHosts)
	r.Get("/hosts/{id}", h.getMetalHost)
	r = r.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.ReadOnly {
				conflict(w, "New Proxmox servers are read-only while maintenance jobs are off")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	r.Post("/hosts", h.enrollMetalHost)
	r.Post("/hosts/{id}/install", h.installMetalHost)
	r.Post("/hosts/{id}/join", h.metalHostAction(http.StatusOK, s.Join))
	r.Post("/hosts/{id}/test", h.metalHostAction(http.StatusAccepted, s.Test))
	r.Post("/hosts/{id}/open", h.metalHostAction(http.StatusOK, s.Open))
	r.Post("/hosts/{id}/stop", h.stopMetalHost)
	r.Post("/hosts/{id}/retry", h.retryMetalHost)
	r.Post("/hosts/{id}/cancel", h.metalHostAction(http.StatusOK, s.Cancel))
}

// Allowlist public fields independently of the ledger schema. In particular, test start time is internal to recovery.
type metalHostView struct {
	ID          string           `json:"id"`
	ServiceID   string           `json:"service_id"`
	Node        string           `json:"node"`
	Address     string           `json:"address"`
	Serial      string           `json:"serial"`
	DataMAC     string           `json:"data_mac"`
	SystemID    string           `json:"system_id"`
	BMCAddress  string           `json:"bmc_address"`
	State       metal.HostState  `json:"state"`
	Closed      bool             `json:"closed"`
	Step        string           `json:"step,omitempty"`
	WaitingFor  string           `json:"waiting_for,omitempty"`
	Reason      string           `json:"reason,omitempty"`
	RootDisk    string           `json:"root_disk,omitempty"`
	ApprovedBy  string           `json:"approved_by,omitempty"`
	ApprovedAt  *time.Time       `json:"approved_at,omitempty"`
	InstalledAt *time.Time       `json:"installed_at,omitempty"`
	JoinedAt    *time.Time       `json:"joined_at,omitempty"`
	OpenedAt    *time.Time       `json:"opened_at,omitempty"`
	CreatedAt   time.Time        `json:"created_at"`
	CreatedBy   string           `json:"created_by"`
	Found       *metal.HostFound `json:"found,omitempty"`
	Test        *hostTestView    `json:"test,omitempty"`
}

type hostTestView struct {
	State   string   `json:"state"`
	Step    string   `json:"step,omitempty"`
	Message string   `json:"message,omitempty"`
	Left    []string `json:"left,omitempty"`
}

func hostView(m metal.Host) metalHostView {
	v := metalHostView{
		ID: m.ID, ServiceID: m.ServiceID, Node: m.Node, Address: m.Address, Serial: m.Serial, DataMAC: m.DataMAC,
		SystemID: m.SystemID, BMCAddress: m.BMCAddress, State: m.State, Closed: m.Closed, Step: m.Step, WaitingFor: m.WaitingFor,
		Reason: m.Reason, RootDisk: m.RootDisk, ApprovedBy: m.ApprovedBy, ApprovedAt: m.ApprovedAt, InstalledAt: m.InstalledAt,
		JoinedAt: m.JoinedAt, OpenedAt: m.OpenedAt, CreatedAt: m.CreatedAt, CreatedBy: m.CreatedBy, Found: m.Found,
	}
	if t := m.Test; t != nil {
		v.Test = &hostTestView{State: t.State, Step: t.Step, Message: t.Message, Left: t.Left}
	}
	return v
}

func metalHostError(w http.ResponseWriter, err error) bool {
	if err != nil && !errors.Is(err, metal.ErrInvalid) && !errors.Is(err, metal.ErrNotFound) &&
		!errors.Is(err, metal.ErrConflict) && !errors.Is(err, metal.ErrUnread) {
		// Database errors can include the rejected row, including write-only fields.
		err = fmt.Errorf("host operation failed (%T)", err)
	}
	return metalError(w, err)
}

func (h *Handler) listMetalHosts(w http.ResponseWriter, r *http.Request) {
	p, ok := listParams(w, r)
	if !ok {
		return
	}
	rows, err := h.metalHosts.Hosts(r.Context(), p.Marker, p.Limit+1)
	if !metalHostError(w, err) {
		items, next := pageOut(p, rows, func(m metal.Host) string { return m.ID })
		out := make([]metalHostView, 0, len(items))
		for _, item := range items {
			out = append(out, hostView(item))
		}
		writeList(w, out, next)
	}
}

func (h *Handler) getMetalHost(w http.ResponseWriter, r *http.Request) {
	m, err := h.metalHosts.Host(r.Context(), chi.URLParam(r, "id"))
	if !metalHostError(w, err) {
		writeEntity(w, hostView(m))
	}
}

func hostInput[T any](w http.ResponseWriter, r *http.Request, allowEmpty bool) (*T, bool) {
	var in *T
	var ok bool
	if allowEmpty {
		// An empty stream leaves this pointer alone. JSON null instead clears it.
		in = new(T)
		ok = decodeMetalBody(w, r, &in, true)
	} else {
		ok = metalBody(w, r, &in)
	}
	if ok && in == nil {
		badRequest(w, "Malformed Metal request body")
		ok = false
	}
	return in, ok
}

func (h *Handler) enrollMetalHost(w http.ResponseWriter, r *http.Request) {
	in, ok := hostInput[metal.NewHost](w, r, false)
	if !ok {
		return
	}
	m, err := h.metalHosts.Runner.EnrollHost(r.Context(), *in, h.actorEvent(r).Actor.ID, h.es)
	if !metalHostError(w, err) {
		h.logMetalHost(r, "CREATE", m)
		writeCreated(w, hostView(m))
	}
}

func (h *Handler) installMetalHost(w http.ResponseWriter, r *http.Request) {
	in, ok := hostInput[metal.HostApproval](w, r, false)
	if !ok {
		return
	}
	m, changed, err := h.metalHosts.Runner.ApproveHost(r.Context(), chi.URLParam(r, "id"), *in, h.actorEvent(r).Actor.ID)
	if !metalHostError(w, err) {
		if changed {
			h.logMetalHost(r, "UPDATE", m, audit.PropertyChange{Field: "serial", NewValue: m.Serial},
				audit.PropertyChange{Field: "root_disk", NewValue: m.RootDisk})
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"data": hostView(m)})
	}
}

func (h *Handler) metalHostAction(status int, action func(context.Context, string) (metal.Host, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := hostInput[struct{}](w, r, true); !ok {
			return
		}
		m, err := action(r.Context(), chi.URLParam(r, "id"))
		h.finishMetalHost(w, r, status, m, err)
	}
}

func (h *Handler) stopMetalHost(w http.ResponseWriter, r *http.Request) {
	type stop struct {
		Reason string `json:"reason"`
	}
	if in, ok := hostInput[stop](w, r, false); ok {
		m, err := h.metalHosts.Stop(r.Context(), chi.URLParam(r, "id"), in.Reason)
		h.finishMetalHost(w, r, http.StatusOK, m, err)
	}
}

func (h *Handler) retryMetalHost(w http.ResponseWriter, r *http.Request) {
	if _, ok := hostInput[struct{}](w, r, true); ok {
		m, err := h.metalHosts.Retry(r.Context(), chi.URLParam(r, "id"), h.actorEvent(r).Actor.ID)
		h.finishMetalHost(w, r, http.StatusAccepted, m, err)
	}
}

func (h *Handler) finishMetalHost(w http.ResponseWriter, r *http.Request, status int, m metal.Host, err error) {
	if !metalHostError(w, err) {
		if m.Changed() {
			h.logMetalHost(r, "UPDATE", m)
		}
		writeJSON(w, status, map[string]any{"data": hostView(m)})
	}
}

func (h *Handler) logMetalHost(r *http.Request, action string, m metal.Host, changes ...audit.PropertyChange) {
	h.logAdmin(r, action, audit.ResourceProxmoxHost, m.ID, m.Node, append([]audit.PropertyChange{{Field: "state", NewValue: m.State}}, changes...)...)
}
