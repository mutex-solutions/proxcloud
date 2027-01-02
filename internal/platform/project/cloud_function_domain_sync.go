package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	functionDomainCertKind  = "function-domain"
	functionDomainCertOwner = functionDomainCertKind + "/"
	functionDomainMaxAge    = 7 * 24 * time.Hour
	functionDomainProofGap  = 5 * time.Minute
)

func (d functionDomain) certificateOwner() string { return functionDomainCertOwner + d.ID }
func (c lbCertificate) forFunctionDomain() bool {
	return strings.HasPrefix(c.MadeFor, functionDomainCertOwner)
}

// called is the certificate in a sentence. One of a function's custom domain is not listed under Certificates, so the
// customer knows it by the domain alone.
func (c lbCertificate) called() string {
	if c.forFunctionDomain() && c.ACME != nil {
		return "the certificate of the custom domain " + strings.Join(c.ACME.Names, ", ") + " of a function"
	}
	return "certificate " + c.Name
}

// RegisterFunctionDomainCertificates lets the certificate service release these places. Only the edge pass publishes.
func (h *Handler) RegisterFunctionDomainCertificates() {
	h.SetCertificateWriter(functionDomainCertKind, CertificateWriter{Deliver: func(context.Context, CertificatePlace, CertificateVersion) (CertificateVersion, string, error) {
		return CertificateVersion{}, "See the custom domain under Functions", nil
	}})
}

// ReconcileFunctionDomains refreshes ownership and the scoped TLS snapshot of each applied public edge.
func (h *Handler) ReconcileFunctionDomains(ctx context.Context) {
	if h.fns == nil || h.sdnLock == nil {
		return
	}
	ids, err := h.functionDomains().Distinct(ctx, "serviceId", nil)
	if err != nil {
		slog.Warn("function domain reconciliation", "reason", "STORE_READ")
		return
	}
	sites, err := externalservice.NewRepo(h.fns.DB()).FindByType(ctx, externalservice.TypeCloud)
	if err == nil {
		for _, es := range sites {
			if es.IsSandbox() && es.SandboxConfig().Functions.PublicEdge != nil {
				ids = append(ids, es.ID) // scrub old snapshots even after the last row is gone
			}
		}
	}
	slices.Sort(ids)
	var group errgroup.Group
	group.SetLimit(4)
	for _, id := range slices.Compact(ids) {
		group.Go(func() error {
			if ctx.Err() == nil {
				h.reconcileFunctionDomainEdge(ctx, id)
			}
			return nil
		})
	}
	_ = group.Wait()
}

func (h *Handler) reconcileFunctionDomainEdge(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	work, release, held, err := h.sdnLock.HoldWork(ctx, "function-domain-edge-"+id, time.Minute, 0)
	if err != nil || !held {
		return
	}
	defer release()

	// Do this before any cluster or DNS call. A missing site must not retain names or certificate places.
	cleanup, stop := context.WithTimeout(work, 8*time.Second)
	h.retireFunctionDomains(cleanup, id)
	stop()

	if h.esSvc == nil {
		return
	}
	var es *externalservice.ExternalService
	var fs *function.Service
	if h.functionFor != nil {
		es, fs, err = h.functionSvc(work, id)
	} else {
		es, err = h.esSvc.Get(work, id)
	}
	gone := errors.Is(err, externalservice.ErrNotFound) // and not only a failed read
	var zone string
	if es != nil {
		if edge := es.SandboxConfig().Functions.PublicEdge; edge != nil {
			zone = edge.Domain
		}
	}
	fresh, expired, proofErr := h.checkFunctionDomainProofs(work, id, zone)
	if proofErr != nil {
		return
	}
	if err == nil && fs != nil && zone != "" {
		h.publishFunctionDomains(work, es, fs)
	}
	proved, old := h.checkFunctionDomainDrafts(work, id, zone, gone)
	fresh, expired = append(fresh, proved...), append(expired, old...)
	// Only now, and not for long: a slow removal must not hold up the routes of the other domains.
	expiry, stop := context.WithTimeout(work, 8*time.Second)
	h.expireFunctionDomains(expiry, expired)
	stop()
	// Binding a new place can ask the DNS writer for guidance. Do not hold up incumbent routes on it.
	if h.functionDomainCertificates() && len(fresh) > 0 {
		reserved, err := h.functionDomainReserved(work)
		if err != nil {
			return
		}
		var group errgroup.Group
		group.SetLimit(4)
		for _, d := range fresh {
			group.Go(func() error {
				call, cancel := context.WithTimeout(work, 4*time.Second)
				defer cancel()
				h.ensureFunctionDomainCertificate(call, d, reserved)
				return nil
			})
		}
		_ = group.Wait()
	}
}

func (h *Handler) retireFunctionDomains(ctx context.Context, id string) {
	s := h.functionDomains()
	now, err := lifecycleClock(ctx, s.DB())
	if err != nil {
		return
	}
	// Drafts never had a place or a route. The claim predicate also protects against a concurrent proof.
	_, _ = s.DeleteMany(ctx, pgdoc.M{"serviceId": id, "claim": nil, "deletingAt": pgdoc.M{"$ne": nil}})
	var rows []functionDomain
	if err := s.Find(ctx, pgdoc.M{"serviceId": id, "claim": pgdoc.M{"$ne": nil}, "deletingAt": pgdoc.M{"$lte": now.Add(-functionDomainFence)}},
		&rows, pgdoc.Sort(pgdoc.AscK("deletingAt", pgdoc.KTime))); err != nil {
		return
	}
	for _, d := range rows {
		if ctx.Err() != nil {
			return
		}
		call, cancel := context.WithTimeout(ctx, time.Second)
		err := h.CertificateRelease(call, d.ProjectID, d.certificateOwner())
		cancel()
		if err == nil {
			_, _ = s.DeleteOne(ctx, pgdoc.M{"_id": d.ID, "deletingAt": *d.DeletingAt})
		}
	}
}

type functionDomainProof struct{ good, known bool }

func (h *Handler) functionDomainProofs(ctx context.Context, rows []functionDomain, zone string) []functionDomainProof {
	proofs := make([]functionDomainProof, len(rows))
	if zone != "" {
		var group errgroup.Group
		group.SetLimit(8)
		for i, d := range rows {
			group.Go(func() error {
				call, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				good, err := h.dnsNames.ProvesCNAME(call, d.ProjectID, d.Hostname, d.target(zone))
				proofs[i] = functionDomainProof{good: good, known: err == nil}
				return nil
			})
		}
		_ = group.Wait()
	}
	return proofs
}

// checkFunctionDomainDrafts returns the drafts it claimed and the ones whose time is over.
func (h *Handler) checkFunctionDomainDrafts(ctx context.Context, id, zone string, gone bool) (fresh, expired []functionDomain) {
	rows, err := h.functionDomainDrafts(ctx, id)
	if err != nil || len(rows) == 0 {
		return nil, nil
	}
	checked, err := lifecycleClock(ctx, h.functionDomains().DB())
	if err != nil {
		return nil, nil
	}
	for i, proof := range h.functionDomainProofs(ctx, rows, zone) {
		d := rows[i]
		d.CheckedAt = &checked
		set := pgdoc.M{"checkedAt": checked}
		reason := functionDomainClaimError("DNS_UNAVAILABLE")
		switch {
		case proof.good:
			call, cancel := context.WithTimeout(ctx, time.Second)
			err := h.tryClaimFunctionDomain(call, d.ID, checked)
			cancel()
			if err == nil {
				h.auditFunctionDomainProof(d, "CLAIM")
				fresh = append(fresh, d)
				continue
			}
			if !errors.As(err, &reason) {
				reason = "NOT_ELIGIBLE"
			}
			set["lastGoodAt"], d.LastGoodAt = checked, &checked // its DNS is right: it waits for something else
		case proof.known:
			reason = "DNS_MISSING"
		}
		set["reasonCode"] = string(reason)
		call, cancel := context.WithTimeout(ctx, time.Second)
		// Also for one that is to go: if its removal fails, it must not keep its place in front of the drafts checked later.
		_, _ = h.updateFunctionDomain(call, d.ID, set, nil)
		cancel()
		// Only an answer that its CNAME is wrong or missing ends a draft, or a provider that is gone: no answer proves nothing.
		if end := d.removalAt(); (proof.known || gone) && end != nil && !end.After(checked) {
			expired = append(expired, d)
		}
	}
	return fresh, expired
}

// checkFunctionDomainProofs returns the proved names whose CNAME is right and the ones whose time is over.
func (h *Handler) checkFunctionDomainProofs(ctx context.Context, id, zone string) (fresh, expired []functionDomain, err error) {
	var claims []functionDomain
	if err := h.functionDomains().Find(ctx, pgdoc.M{"serviceId": id, "claim": pgdoc.M{"$ne": nil}, "deletingAt": nil}, &claims); err != nil || len(claims) == 0 {
		return nil, nil, err
	}
	checked, err := lifecycleClock(ctx, h.functionDomains().DB())
	if err != nil {
		return nil, nil, err
	}
	for i, p := range h.functionDomainProofs(ctx, claims, zone) {
		d := claims[i]
		set, unset := pgdoc.M{"checkedAt": checked}, []string{"wrongSince"}
		action := ""
		switch {
		case p.good:
			set["lastGoodAt"] = checked
			if d.LastGoodAt == nil {
				action = "PROVE"
			}
		case !p.known:
			set["reasonCode"] = "DNS_UNAVAILABLE"
		default:
			wrong := checked
			if d.WrongSince != nil && d.CheckedAt != nil && checked.Sub(*d.CheckedAt) <= functionDomainProofGap {
				wrong = *d.WrongSince
			}
			set["wrongSince"], set["reasonCode"], unset = wrong, "DNS_LOST", []string{"lastGoodAt"}
			if d.LastGoodAt != nil {
				action = "LOSE_PROOF"
			}
		}
		updated, err := h.updateFunctionDomain(ctx, d.ID, set, unset)
		if err != nil {
			return nil, nil, err
		}
		if !updated {
			continue
		}
		if action != "" {
			h.auditFunctionDomainProof(d, action)
		}
		if p.good {
			fresh = append(fresh, d)
		} else if wrong, ok := set["wrongSince"].(time.Time); ok && checked.Sub(wrong) >= functionDomainMaxAge {
			expired = append(expired, d)
		}
	}
	return fresh, expired, nil
}

func (h *Handler) expireFunctionDomains(ctx context.Context, rows []functionDomain) {
	for _, d := range rows {
		if ctx.Err() != nil {
			return
		}
		call, cancel := context.WithTimeout(ctx, time.Second)
		h.expireFunctionDomain(call, d)
		cancel()
	}
}

// expireFunctionDomain removes d, unless it was removed or claimed meanwhile, and records that in the same transaction.
// A failure leaves d as it was, out of service, for the next pass: it must not hold up the other domains of the edge.
func (h *Handler) expireFunctionDomain(ctx context.Context, d functionDomain) {
	s := h.functionDomains()
	filter := pgdoc.M{"_id": d.ID, "claim": nil, "deletingAt": nil}
	if d.Claim != "" {
		filter["claim"] = d.Claim
	}
	if err := s.DB().WithTx(ctx, func(tc context.Context) error {
		_, live, err := s.FindOneForUpdate(tc, filter, &struct{}{})
		if err != nil || !live {
			return err
		}
		if d.Claim != "" {
			err = h.markFunctionDomainsRemoving(tc, filter)
		} else {
			_, err = s.DeleteOne(tc, filter)
		}
		if err != nil || h.audit == nil {
			return err
		}
		return h.audit.Log(tc, functionDomainEvent(d, "EXPIRE"))
	}); err != nil {
		slog.Warn("function domain: expire", "binding", d.ID, "reason", "STORE_WRITE")
	}
}

func (h *Handler) auditFunctionDomainProof(d functionDomain, action string) {
	if h.audit != nil {
		h.audit.LogAsync(functionDomainEvent(d, action))
	}
}

func functionDomainEvent(d functionDomain, action string) audit.AuditEvent {
	ev := audit.SystemEvent()
	ev.EventContext, ev.ResourceType = audit.ContextProject, audit.ResourceProject
	ev.ProjectID, ev.ResourceID, ev.Action, ev.Outcome = d.ProjectID, d.ProjectID, action, audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"field": "functionDomain", "bindingId": d.ID, "functionId": d.FunctionID, "hostname": d.Hostname}
	return ev
}

func (h *Handler) ensureFunctionDomainCertificate(ctx context.Context, d functionDomain, reserved []string) {
	var live functionDomain
	if found, err := h.functionDomains().Get(ctx, d.ID, &live); err != nil || !found || live.Claim != live.Hostname || live.LastGoodAt == nil {
		return
	}
	if ok, err := h.functionDomainEligible(ctx, live); err != nil || !ok {
		return
	}
	if _, err := normalizeFunctionDomain(live.Hostname, reserved); err != nil {
		return
	}
	filter := pgdoc.M{"projectId": live.ProjectID, "owner": live.certificateOwner()}
	if found, err := h.certPlaces().Exists(ctx, filter); err != nil || found {
		return
	}
	_, _, err := h.CertificateEnsure(ctx, live.ProjectID, live.certificateOwner(), CertificateAsk{Names: []string{live.Hostname}})
	// Ensure can commit the place before the order's optional DNS guidance fails.
	if found, readErr := h.certPlaces().Exists(ctx, filter); readErr == nil && !found {
		reason := "CERT_UNAVAILABLE"
		if errors.Is(err, errLBCertQuota) {
			reason = "CERT_QUOTA"
		}
		_, _ = h.updateFunctionDomain(ctx, live.ID, pgdoc.M{"reasonCode": reason}, nil)
	}
}

type functionDomainPublication struct {
	id, reason         string
	until, certExpires time.Time
}

func (h *Handler) publishFunctionDomains(ctx context.Context, es *externalservice.ExternalService, fs *function.Service) {
	id := es.ID
	kubeconfig := es.SandboxConfig().Kubeconfig
	for range 3 {
		read, cancel := context.WithTimeout(ctx, 4*time.Second)
		rv, hasData, err := fs.DomainSnapshotVersionOf(read, es.OwningInstallation())
		cancel()
		if err != nil {
			return
		}
		// Read the resourceVersion first. A stale publisher cannot extend its DB view's lifetime or replay it at a new RV.
		var now time.Time
		if h.lbCerts != nil {
			now, err = h.certClock(ctx)
		} else {
			now, err = lifecycleClock(ctx, h.functionDomains().DB())
		}
		if err != nil {
			return
		}
		currentES, current, err := h.functionSvc(ctx, id)
		if err != nil || current == nil || current.Config().PublicEdge == nil ||
			*current.Config().PublicEdge != *fs.Config().PublicEdge || currentES.SandboxConfig().Kubeconfig != kubeconfig {
			return
		}
		snapshot, records, err := h.buildFunctionDomainSnapshot(ctx, id, now)
		if err != nil {
			slog.Warn("function domain reconciliation", "service", id, "reason", "STORE_READ")
			return
		}
		if hasData || len(snapshot.Entries) > 0 {
			raw, marshalErr := json.Marshal(snapshot)
			if marshalErr != nil {
				return
			}
			write, cancel := context.WithTimeout(ctx, 4*time.Second)
			err = fs.PatchDomainSnapshot(write, rv, raw)
			cancel()
			if errors.Is(err, function.ErrDomainSnapshotConflict) && ctx.Err() == nil {
				continue
			}
			if ctx.Err() != nil {
				return
			}
		}
		for _, r := range records {
			set := pgdoc.M{"reasonCode": r.reason}
			var unset []string
			switch {
			case err == nil && !r.until.IsZero():
				set["publishedUntil"], set["certificateNotAfter"] = r.until, r.certExpires
			case err == nil:
				unset = []string{"publishedUntil"}
			case !r.until.IsZero():
				set["reasonCode"] = "DELIVERY"
			}
			_, _ = h.updateFunctionDomain(ctx, r.id, set, unset)
		}
		return
	}
}

// buildFunctionDomainSnapshot answers the whole list or an error: a list that is short because a read failed would take
// domains out of service, where the one published before serves them to its end.
func (h *Handler) buildFunctionDomainSnapshot(ctx context.Context, id string, now time.Time) (function.DomainSnapshot, []functionDomainPublication, error) {
	snapshot := function.DomainSnapshot{Version: function.DomainSnapshotVersion, ExpiresAt: now.Add(function.DomainSnapshotTTL), Entries: []function.DomainEntry{}}
	var rows []functionDomain
	if err := h.functionDomains().Find(ctx, pgdoc.M{"serviceId": id, "claim": pgdoc.M{"$ne": nil}, "deletingAt": nil}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		return snapshot, nil, err
	}
	if len(rows) == 0 {
		return snapshot, nil, nil
	}
	reserved, err := h.functionDomainReserved(ctx)
	if err != nil {
		return snapshot, nil, err
	}
	records := make([]functionDomainPublication, 0, len(rows))
	for _, d := range rows {
		r := functionDomainPublication{id: d.ID}
		if len(snapshot.Entries) == function.DomainSnapshotMaxEntries {
			r.reason = "EDGE_FULL"
		} else if e, expiry, reason, err := h.functionDomainEntry(ctx, d, now, reserved); err != nil {
			return snapshot, nil, err
		} else if !expiry.IsZero() {
			snapshot.Entries = append(snapshot.Entries, e)
			r.until, r.certExpires, r.reason = snapshot.ExpiresAt, expiry, reason
			if e.ProofUntil.Before(r.until) {
				r.until = e.ProofUntil
			}
			if expiry.Before(r.until) {
				r.until = expiry
			}
		} else {
			r.reason = reason
		}
		records = append(records, r)
	}
	return snapshot, records, nil
}

// functionDomainEntry is the binding's entry, or with a zero expiry the reason why it has none. An error is a read that
// failed, which says nothing about the binding.
func (h *Handler) functionDomainEntry(ctx context.Context, d functionDomain, now time.Time, reserved []string) (e function.DomainEntry, expiry time.Time, reason string, err error) {
	ok, err := h.functionDomainEligible(ctx, d)
	if err != nil {
		return e, expiry, "", err
	}
	canonical, nameErr := normalizeFunctionDomain(d.Hostname, reserved)
	if !ok || nameErr != nil || canonical != d.Claim {
		return e, expiry, "NOT_ELIGIBLE", nil
	}
	if d.LastGoodAt == nil {
		return e, expiry, "DNS_LOST", nil
	}
	proofUntil := d.LastGoodAt.Add(functionDomainProofTTL)
	if !proofUntil.After(now) {
		return e, expiry, "DNS_UNAVAILABLE", nil
	}
	if h.lbCerts == nil || h.lbCertKeys == nil {
		return e, expiry, "CERT_UNAVAILABLE", nil
	}
	var p CertificatePlace
	found, err := h.certPlaces().FindOne(ctx, pgdoc.M{"projectId": d.ProjectID, "owner": d.certificateOwner()}, &p)
	if err != nil {
		return e, expiry, "", err
	}
	if p.DeletingAt != nil {
		return e, expiry, "CERT_UNAVAILABLE", nil
	}
	if !found {
		if d.ReasonCode == "CERT_QUOTA" {
			return e, expiry, d.ReasonCode, nil
		}
		return e, expiry, "CERT_PENDING", nil
	}
	if !slices.Equal(p.Hosts, []string{d.Hostname}) {
		return e, expiry, "CERT_UNAVAILABLE", nil
	}
	if owned, err := h.lbCerts.Exists(ctx, pgdoc.M{"_id": p.CertificateID, "projectId": d.ProjectID, "madeFor": p.Owner}); err != nil {
		return e, expiry, "", err
	} else if !owned {
		return e, expiry, "CERT_UNAVAILABLE", nil
	}
	m, err := h.CertificateMaterial(ctx, d.ProjectID, p.Owner)
	if errors.Is(err, ErrCertificateWaits) {
		switch h.functionDomainOrderReason(ctx, d.ProjectID, p.CertificateID) {
		case acme.ReasonDoor, acme.ReasonWrite:
			return e, expiry, "CERT_DNS", nil
		case "":
			return e, expiry, "CERT_PENDING", nil
		default:
			return e, expiry, "CA_RETRY", nil
		}
	}
	var refused *httpx.HTTPError
	if err != nil && !errors.As(err, &refused) && !lbClusterCertUnavailable(err) {
		return e, expiry, "", err
	}
	if err != nil || m.CertificateID != p.CertificateID || len(m.Chain)+len(m.Key) > function.DomainEntryMaxMaterial {
		return e, expiry, "CERT_UNAVAILABLE", nil
	}
	var fn functionDoc
	if found, err := h.fns.Get(ctx, d.FunctionID, &fn); err != nil {
		return e, expiry, "", err
	} else if !found || fn.ProjectID != d.ProjectID || fn.ServiceID != d.ServiceID {
		return e, expiry, "NOT_ELIGIBLE", nil
	}
	label, _, _ := strings.Cut(fn.Host, ".")
	if label == "" || !function.ValidID(fn.ID) {
		return e, expiry, "NOT_ELIGIBLE", nil
	}
	e = function.DomainEntry{Hostname: d.Hostname, BindingID: d.ID, FunctionID: fn.ID, ProjectID: fn.ProjectID,
		Label: label, ProofUntil: proofUntil, Chain: m.Chain, Key: m.Key}
	cert, err := e.Certificate()
	if err != nil || !cert.Leaf.NotAfter.After(now) || cert.Leaf.NotBefore.After(now) {
		return function.DomainEntry{}, expiry, "CERT_UNAVAILABLE", nil
	}
	if d.CheckedAt != nil && d.CheckedAt.After(*d.LastGoodAt) {
		reason = "DNS_UNAVAILABLE"
	} else if h.functionDomainOrderReason(ctx, d.ProjectID, p.CertificateID) != "" {
		reason = "CA_RETRY"
	}
	return e, cert.Leaf.NotAfter, reason, nil
}

func (h *Handler) functionDomainOrderReason(ctx context.Context, projectID, certID string) string {
	if h.certOrders != nil {
		if orders, err := h.certOrders.Open(ctx, projectID); err == nil {
			return orders[certID].Reason
		}
	}
	return ""
}
