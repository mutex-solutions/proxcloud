package admin

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) routeOutboundMail(r chi.Router) {
	r.Get("/outbound-mail", h.outboundMail)
	r.Put("/outbound-mail/{appId}", h.decideOutboundMail)
	r.Delete("/outbound-mail/held/{id}", h.freeHeldAddress)
}

type outboundMailView struct {
	Requests []project.MailGrantView   `json:"requests"`
	Held     []project.HeldAddressView `json:"held"`
}

func (h *Handler) outboundMail(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:read") {
		return
	}
	out := outboundMailView{Requests: []project.MailGrantView{}, Held: []project.HeldAddressView{}}
	if h.apps != nil {
		var err error
		if out.Requests, err = h.apps.MailGrants(r.Context()); httpx.WriteError(w, err) {
			return
		}
		if out.Held, err = h.apps.HeldAddresses(r.Context()); httpx.WriteError(w, err) {
			return
		}
	}
	httpx.OK(w, out)
}

func (h *Handler) decideOutboundMail(w http.ResponseWriter, r *http.Request) {
	if !h.appGate(w, r, "admin:service:manage") {
		return
	}
	var body struct {
		State string `json:"state"`
		UUID  string `json:"uuid"`
		Note  string `json:"note"`
	}
	if !decodeStrictBody(w, r, &body) {
		return
	}
	// The decision is stored before the firewall is written: a caller who leaves must not stop the rest.
	ctx := context.WithoutCancel(r.Context())
	ev := operatorEvent(httpx.RC(ctx))
	ev.EventContext = audit.ContextPlatform
	ev.Actor.IPAddress, ev.Actor.UserAgent = sso.ClientIP(r), r.UserAgent()
	view, err := h.apps.DecideMailGrant(ctx, chi.URLParam(r, "appId"), body.UUID, body.State, body.Note, ev)
	if httpx.WriteError(w, err) {
		return
	}
	audit.NoEvent(ctx) // the event is already committed with the decision
	httpx.OK(w, view)
}

func (h *Handler) freeHeldAddress(w http.ResponseWriter, r *http.Request) {
	if !h.appGate(w, r, "admin:service:manage") {
		return
	}
	ctx, id := context.WithoutCancel(r.Context()), chi.URLParam(r, "id")
	held, err := h.apps.HeldAddresses(ctx) // the audit event names the address, and its row goes
	if httpx.WriteError(w, err) || httpx.WriteError(w, h.apps.FreeHeldAddress(ctx, id)) {
		return
	}
	audit.RecordResource(ctx, "HELD_MAIL_ADDRESS", id)
	for _, a := range held {
		if a.ID == id {
			audit.RecordSnapshots(ctx, map[string]any{"ip": a.IP, "domain": a.Domain}, map[string]any{})
		}
	}
	httpx.Empty(w)
}
