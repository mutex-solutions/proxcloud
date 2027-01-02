package project

// cloud_function_domain.go — the custom domain of a public function (docs/managed-functions.md#custom-domains):
//
//	GET    /api/v1/project/{id}/functions/{fn}/domain   its domain and what it waits for, 404 without one
//	POST   /api/v1/project/{id}/functions/{fn}/domain   {hostname}: add it; 202, and the same for the same name again
//	DELETE /api/v1/project/{id}/functions/{fn}/domain   start its removal; 202, or 204 without one
//
// The routes read and write the binding's record only: no DNS server, certificate authority or cluster is asked within
// a request. The minute's pass does all of that (ReconcileFunctionDomains). GET and DELETE answer whatever became of
// the offer, the function or the project, so that what is there can always be seen and removed.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Domain statuses of the API.
const (
	domainPendingDNS = "PENDING_DNS"
	domainIssuing    = "ISSUING"
	domainActive     = "ACTIVE"
	domainBlocked    = "BLOCKED"
	domainRemoving   = "REMOVING"
)

// functionDomainView is a custom domain as the API answers it. Target is empty while the location has no public address.
type functionDomainView struct {
	Hostname            string              `json:"hostname"`
	URL                 string              `json:"url"`
	Status              string              `json:"status"`
	ReasonCode          string              `json:"reasonCode,omitempty"`
	TrafficRecord       functionDomainCNAME `json:"trafficRecord"`
	CheckedAt           *time.Time          `json:"checkedAt,omitempty"`
	CertificateNotAfter *time.Time          `json:"certificateNotAfter,omitempty"`
	RemovalAt           *time.Time          `json:"removalAt,omitempty"`
}

type functionDomainCNAME struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Target string `json:"target"`
}

// state derives the API status and its reason. The record holds what the last pass found, so what can have changed
// since comes first: a removal, whether the function may be served now, and the ends of the proof and the publication.
// ACTIVE is published and not expired; it is no acknowledgment of the public proxies.
func (d *functionDomain) state(eligible bool, now time.Time) (status, reason string) {
	ahead := func(t *time.Time) bool { return t != nil && t.After(now) }
	reason = d.ReasonCode
	switch {
	case d.DeletingAt != nil:
		return domainRemoving, ""
	case !eligible:
		return domainBlocked, "NOT_ELIGIBLE"
	case d.Claim == "":
		if reason == "" || reason == "DNS_MISSING" || reason == "DNS_UNAVAILABLE" { // "": not looked at yet
			return domainPendingDNS, reason
		}
		return domainBlocked, reason
	case d.LastGoodAt == nil:
		return domainBlocked, "DNS_LOST"
	case !d.LastGoodAt.Add(functionDomainProofTTL).After(now):
		return domainPendingDNS, "DNS_UNAVAILABLE"
	case ahead(d.PublishedUntil) && ahead(d.CertificateNotAfter):
		if reason != "DNS_UNAVAILABLE" && reason != "CA_RETRY" { // what a served domain can warn of
			reason = ""
		}
		return domainActive, reason
	}
	published := d.PublishedUntil != nil
	switch {
	case reason == "" && !published:
		return domainIssuing, "CERT_PENDING" // claimed a moment ago
	case reason == "" || reason == "DELIVERY" && published:
		return domainBlocked, "DELIVERY" // what was published has run out
	case reason == "DNS_UNAVAILABLE":
		return domainPendingDNS, reason
	case reason == "CERT_DNS" || reason == "CERT_PENDING" || reason == "CA_RETRY" || reason == "DELIVERY":
		return domainIssuing, reason
	}
	return domainBlocked, reason
}

// removalAt is from when on a check that finds the CNAME wrong or missing removes the domain, nil while it was right at the
// last check. A draft has
// seven days from its creation or from the last check that found the CNAME right, a proved name seven days of a wrong one.
func (d *functionDomain) removalAt() *time.Time {
	since := d.CreatedAt
	switch {
	case d.DeletingAt != nil:
		return nil
	case d.Claim != "":
		if d.LastGoodAt != nil || d.WrongSince == nil {
			return nil
		}
		since = *d.WrongSince
	case d.LastGoodAt != nil:
		if d.CheckedAt == nil || !d.LastGoodAt.Before(*d.CheckedAt) {
			return nil
		}
		since = *d.LastGoodAt
	}
	end := since.Add(functionDomainMaxAge)
	return &end
}

// functionDomainAnswer is the view of a binding now. A provider that is gone leaves the binding readable: blocked,
// and without the target it no longer has.
func (h *Handler) functionDomainAnswer(ctx context.Context, d functionDomain) (functionDomainView, error) {
	now, err := lifecycleClock(ctx, h.fns.DB())
	if err != nil {
		return functionDomainView{}, err
	}
	v := functionDomainView{Hostname: d.Hostname, URL: "https://" + d.Hostname, CheckedAt: d.CheckedAt, RemovalAt: d.removalAt(),
		CertificateNotAfter: d.CertificateNotAfter, TrafficRecord: functionDomainCNAME{Type: "CNAME", Name: d.Hostname}}
	if es, err := h.esSvc.Get(ctx, d.ServiceID); err != nil {
		slog.Warn("function domain: read the provider", "service", d.ServiceID, "function", d.FunctionID, "reason", "PROVIDER_READ")
	} else if es != nil {
		if edge := es.SandboxConfig().Functions.PublicEdge; edge != nil {
			v.TrafficRecord.Target = d.target(edge.Domain)
		}
	}
	eligible, err := h.functionDomainEligible(ctx, d)
	if err != nil {
		slog.Warn("function domain: eligibility", "service", d.ServiceID, "function", d.FunctionID, "reason", "ELIGIBILITY_READ")
	}
	v.Status, v.ReasonCode = d.state(err == nil && eligible, now)
	return v, nil
}

func (h *Handler) functionDomainGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.functionCaller(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	fn, ok := h.functionRecord(w, r, c)
	if !ok {
		return
	}
	d, found, err := h.functionDomainOf(r.Context(), fn.ProjectID, fn.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !found {
		httpx.Err(w, http.StatusNotFound, http.StatusNotFound, "the function has no custom domain")
		return
	}
	v, err := h.functionDomainAnswer(r.Context(), d)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, v)
}

// functionDomainAdd also needs api_access: the platform gets a certificate for the name with the project's DNS
// credentials (CertificateEnsure).
func (h *Handler) functionDomainAdd(w http.ResponseWriter, r *http.Request) {
	c, ok := h.functionCaller(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	ctx := r.Context()
	if err := h.policy.RequireProjectPermission(ctx, c.u.Sub, c.proj, rbac.ProjectCloudResourceAPIAcc); err != nil {
		h.fail(w, err)
		return
	}
	fn, ok := h.functionOf(w, r, c)
	if !ok || !c.offered(w) {
		return
	}
	var req struct {
		Hostname string `json:"hostname"`
	}
	var given map[string]json.RawMessage
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err != nil || dec.Decode(&req) != nil || json.Unmarshal(raw, &given) != nil || checkKeys(raw, given, []string{"hostname"}) != nil {
		h.fail(w, httpx.BadRequest("The body must be {hostname}"))
		return
	}
	d, err := h.putFunctionDomain(ctx, fn, req.Hostname)
	if err != nil {
		h.functionFail(w, err)
		return
	}
	if d.added {
		h.functionAudit(c, fn, nil, "CLOUD_RESOURCE_ACTION", "ADD_DOMAIN", map[string]any{"bindingId": d.ID, "hostname": d.Hostname})
	}
	v, err := h.functionDomainAnswer(ctx, d)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[functionDomainView]{Data: &v})
}

// functionDomainRemove only marks the binding. The pass takes it out of service, and frees the name once no public
// proxy can hold it any more.
func (h *Handler) functionDomainRemove(w http.ResponseWriter, r *http.Request) {
	c, ok := h.functionCaller(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	fn, ok := h.functionRecord(w, r, c)
	if !ok {
		return
	}
	var d functionDomain
	var found bool
	s := h.functionDomains()
	err := s.DB().WithTx(r.Context(), func(tc context.Context) (err error) {
		_, found, err = s.FindOneForUpdate(tc, pgdoc.M{"projectId": fn.ProjectID, "functionId": fn.ID}, &d)
		if err != nil || !found || d.DeletingAt != nil {
			return err
		}
		return h.markFunctionDomainsRemoving(tc, pgdoc.M{"_id": d.ID})
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if d.DeletingAt == nil { // as it was read: this request marked it
		h.functionAudit(c, fn, nil, "CLOUD_RESOURCE_ACTION", "REMOVE_DOMAIN", map[string]any{"bindingId": d.ID, "hostname": d.Hostname})
	}
	httpx.Accepted(w)
}

// offerPublicFunctions adds to the functions block of a project's service what its location offers this project on the
// public address: the zone of the public hosts, and whether a custom domain can be added. A project that is not on the
// provider's list gets neither.
func (h *Handler) offerPublicFunctions(ctx context.Context, projectID string, fc sandbox.FunctionsConfig, block map[string]any) {
	if fc.PublicEdge == nil || !fc.Public.Allows(projectID) {
		return
	}
	block["publicDomain"] = fc.PublicEdge.Domain
	if h.fnScheduler && h.functionDomainCertificates() && h.projectBillable(ctx, projectID, map[string]bool{}) {
		block["customDomains"] = true
	}
}
