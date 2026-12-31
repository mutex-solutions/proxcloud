// Package job serves /api/v1/admin/job/* — the operator job triggers. The path needs an admin
// credential (a SigV4 hmac key or an admin/admin-api realm bearer, see pkg/auth), and each trigger
// the operator permission of what its job does (Handler.require). Each endpoint
// with an in-process job runs it directly; the gated / per-id-rabbit / not-wired ones return 202
// Accepted (they are fanned out to RabbitMQ consumers we don't run here).
package job

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Runners are the in-process job entry points (wired from main.go's job objects — the same ones the
// mgmt-port /debug/run-* triggers use). Any nil runner degrades its endpoint to a 202 no-op.
type Runners struct {
	Charge              func(ctx context.Context, timeUnit string) error
	Metrics             func(ctx context.Context) error
	ServicesSync        func(ctx context.Context, serviceID string) (int, bool, error)
	Collect             func(ctx context.Context) error
	SavingsExpire       func(ctx context.Context) error
	ReminderSchedule    func(ctx context.Context) error // savings expiry-reminder scheduler (daily)
	ReminderDispatch    func(ctx context.Context) error // reminder-notification dispatcher (hourly)
	TransactionScan     func(ctx context.Context) error // stuck-PENDING payment-transaction reconciler
	CloudResourceExists func(ctx context.Context, serviceID, externalID string) (bool, error)
}

type Handler struct {
	r       Runners
	require func(w http.ResponseWriter, r *http.Request, key string) bool
}

// NewHandler builds the handler. require is the permission gate: it writes the refusal and answers false.
func NewHandler(r Runners, require func(w http.ResponseWriter, r *http.Request, key string) bool) *Handler {
	return &Handler{r: r, require: require}
}

const (
	serviceManage     = "admin:service:manage"
	billManage        = "admin:bill:manage"
	transactionManage = "admin:transaction:manage"
	savingsManage     = "admin:savings_plan:manage"
	userUpdate        = "admin:user:update"
)

func (h *Handler) Routes(router chi.Router) {
	post := func(path, permission string, serve http.HandlerFunc) { router.Post(path, h.gated(permission, serve)) }
	// Ported, real runners.
	post("/admin/job/billing/rate", billManage, h.charge)
	post("/admin/job/usage/metrics", serviceManage, h.run(h.r.Metrics))
	post("/admin/job/external-service/sync", serviceManage, h.servicesSync)
	post("/admin/job/collect", transactionManage, h.run(h.r.Collect))
	post("/admin/job/savings-contracts/expiry-check", savingsManage, h.run(h.r.SavingsExpire))
	// Savings expiry reminders: reminder-check SCHEDULES,
	// notifications/reminder DISPATCHES. Nil runners degrade to 202.
	post("/admin/job/savings-contracts/reminder-check", savingsManage, h.run(h.r.ReminderSchedule))
	post("/admin/job/notifications/reminder", savingsManage, h.run(h.r.ReminderDispatch))
	post("/admin/job/transactions/sync", transactionManage, h.run(h.r.TransactionScan))
	router.Get("/admin/job/cloud-resource", h.gated("admin:cloud_resource:read", h.cloudResource))
	// Gated / per-id rabbit fan-out / not-wired subsystems → 202 Accepted (no-op). These are
	// published to RabbitMQ consumers (send-bill, per-id collect, contacts/segments=CRM,
	// kubernetes sync, reminders=notification, bills-recover) which the single-pod build
	// does not run; the trigger still acknowledges.
	for p, permission := range map[string]string{
		"/admin/job/billing/bills-recover":        billManage,
		"/admin/job/send-bill":                    billManage,
		"/admin/job/send-bill/{id}":               billManage,
		"/admin/job/collect/{id}":                 transactionManage,
		"/admin/job/external-service/sync/{type}": serviceManage,
		"/admin/job/user/sync":                    userUpdate,
		"/admin/job/user/contacts/sync":           userUpdate,
		"/admin/job/user/segments/sync":           userUpdate,
		"/admin/job/kubernetes/cluster/sync":      serviceManage,
	} {
		post(p, permission, h.accepted)
	}
}

func (h *Handler) gated(permission string, serve http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.require(w, r, permission) {
			serve(w, r)
		}
	}
}

// failed answers with the text of the job's error, which the operator who started the job needs, and logs it.
func failed(w http.ResponseWriter, err error) {
	httpx.WriteError(w, httpx.NewError(http.StatusInternalServerError, http.StatusInternalServerError, err.Error()).WithCause(err))
}

// servicesSync keeps the empty 202 for existing callers. Setup asks what this run found on one provider.
func (h *Handler) servicesSync(w http.ResponseWriter, r *http.Request) {
	if h.r.ServicesSync == nil {
		h.accepted(w, r)
		return
	}
	id := r.URL.Query().Get("serviceId")
	_, ready, err := h.r.ServicesSync(r.Context(), id)
	if err != nil {
		failed(w, err)
		return
	}
	if id == "" {
		httpx.Accepted(w)
		return
	}
	result := map[string]any{"serviceId": id, "ready": ready}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[map[string]any]{Data: &result})
}

// charge serves /billing/rate?timeUnit= → the charge job for the cadence (minutely/hourly/
// monthly). Invalid timeUnit → 400.
func (h *Handler) charge(w http.ResponseWriter, r *http.Request) {
	tu := r.URL.Query().Get("timeUnit")
	switch tu {
	case "minute", "hour", "month":
	default:
		httpx.Err(w, http.StatusBadRequest, http.StatusBadRequest, "Invalid time unit")
		return
	}
	if h.r.Charge == nil {
		h.accepted(w, r)
		return
	}
	if err := h.r.Charge(r.Context(), tu); err != nil {
		failed(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// cloudResource serves GET /cloud-resource?serviceId=&externalId= → 200 if the cached resource
// exists, else 404.
func (h *Handler) cloudResource(w http.ResponseWriter, r *http.Request) {
	if h.r.CloudResourceExists == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ok, err := h.r.CloudResourceExists(r.Context(), r.URL.Query().Get("serviceId"), r.URL.Query().Get("externalId"))
	if httpx.WriteError(w, err) {
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// run wraps a nil-safe job runner → 202 on success.
func (h *Handler) run(fn func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fn == nil {
			h.accepted(w, r)
			return
		}
		if err := fn(r.Context()); err != nil {
			failed(w, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

// accepted answers for a trigger that runs nothing, so the audit log gets no event of it.
func (h *Handler) accepted(w http.ResponseWriter, r *http.Request) {
	audit.NoEvent(r.Context())
	w.WriteHeader(http.StatusAccepted)
}
