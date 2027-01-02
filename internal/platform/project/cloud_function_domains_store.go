package project

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A draft names the host but does not reserve it. Only a proved binding has a
// claim. The claim stays unique until retirement, even after the function goes.
type functionDomain struct {
	ID                  string     `json:"id"`
	ProjectID           string     `json:"projectId"`
	FunctionID          string     `json:"functionId"`
	ServiceID           string     `json:"serviceId"`
	Hostname            string     `json:"hostname"`
	CreatedAt           time.Time  `json:"createdAt"`
	Claim               string     `json:"claim,omitempty"`
	CheckedAt           *time.Time `json:"checkedAt,omitempty"`
	LastGoodAt          *time.Time `json:"lastGoodAt,omitempty"` // the last check that found its CNAME right, of a draft too
	WrongSince          *time.Time `json:"wrongSince,omitempty"`
	ReasonCode          string     `json:"reasonCode,omitempty"`
	DeletingAt          *time.Time `json:"deletingAt,omitempty"`
	PublishedUntil      *time.Time `json:"publishedUntil,omitempty"`
	CertificateNotAfter *time.Time `json:"certificateNotAfter,omitempty"`

	added bool // putFunctionDomain made this binding, and did not find it
}

// FunctionDomainProviderLock and a provider's id name the lock that domain admission and a change of the provider's
// cluster or public edge take in their transactions.
const FunctionDomainProviderLock = "function-domain-provider-"

// FunctionDomainZonesLock names the lock that domain admission shares and the first record of a public edge takes alone:
// without it a name could be claimed below a zone that is being recorded. Both take it before any other lock of theirs.
const FunctionDomainZonesLock = "function-domain-zones"

// ClaimedFunctionDomains are the custom domains in service at every provider. A public edge whose zone covers one would
// reserve that name and take the domain out of service.
func ClaimedFunctionDomains(ctx context.Context, db *pgdoc.DB) ([]string, error) {
	return db.C("function_domains").Distinct(ctx, "claim", pgdoc.M{"deletingAt": nil})
}

const (
	functionDomainProofTTL = 15 * time.Minute
	functionDomainFence    = functionDomainProofTTL + 10*time.Second // clock skew and one stream check
)

type functionDomainClaimError string

func (e functionDomainClaimError) Error() string { return string(e) }

const (
	errFunctionDomainInUse    functionDomainClaimError = "IN_USE"
	errFunctionDomainEdgeFull functionDomainClaimError = "EDGE_FULL"
)

var (
	errFunctionDomainsOff         = httpx.NewError(403, 403, "Custom domains are not offered for this function")
	errFunctionDomainsNotReady    = httpx.NewError(503, 503, "Custom domains need a certificate authority, which is not configured here")
	errFunctionDomainConflict     = httpx.NewError(409, 409, "This function already has a domain or is removing one")
	errFunctionDomainProjectLimit = httpx.NewError(409, 409, "PROJECT_LIMIT")
	errFunctionDomainChanged      = errors.New("function domain changed during proof")
)

func (h *Handler) functionDomains() *pgdoc.Store { return h.fns.DB().C("function_domains") }

func (h *Handler) ensureFunctionDomainIndexes(ctx context.Context) error {
	s := h.functionDomains()
	for _, field := range []string{"functionId", "claim"} {
		if err := s.EnsureIndex(ctx, field, true, pgdoc.F(field)); err != nil {
			return err
		}
	}
	if err := s.EnsureIndex(ctx, "projectId", false, pgdoc.F("projectId")); err != nil {
		return err
	}
	return s.EnsureIndex(ctx, "service_checked", false, pgdoc.F("serviceId"), pgdoc.IndexField{Field: "checkedAt", Kind: pgdoc.KTime})
}

// FunctionDomainsExist includes drafts and removals: changing the provider's
// edge would change the proof target or strand a retiring name.
func (h *Handler) FunctionDomainsExist(ctx context.Context, serviceID string) (bool, error) {
	if h.fns == nil {
		return false, nil
	}
	s := h.functionDomains()
	var left bool
	err := s.DB().WithTx(ctx, func(tc context.Context) error {
		made, err := h.functionDomainTable(tc)
		if err != nil || !made {
			return err
		}
		left, err = s.Exists(tc, pgdoc.M{"serviceId": serviceID})
		return err
	})
	return left, err
}

// functionDomainTable reports whether the table of domains is there. Without it there is no domain, but a read in a
// transaction would end the transaction. Creating it there instead would make simultaneous first callers collide.
// The caller holds the lock on the function, project or provider that admission takes too, so no domain appears meanwhile.
func (h *Handler) functionDomainTable(tc context.Context) (made bool, err error) {
	tx, err := h.fns.DB().Tx(tc)
	if err != nil {
		return false, err
	}
	err = tx.QueryRow(tc, "SELECT to_regclass('function_domains') IS NOT NULL").Scan(&made)
	return made, err
}

func (h *Handler) functionDomainOf(ctx context.Context, projectID, functionID string) (functionDomain, bool, error) {
	var d functionDomain
	found, err := h.functionDomains().FindOne(ctx, pgdoc.M{"projectId": projectID, "functionId": functionID}, &d)
	return d, found, err
}

func (d functionDomain) target(publicZone string) string {
	return "xfd-" + d.ID + "." + strings.TrimSuffix(publicZone, ".")
}

func normalizeFunctionDomain(raw string, reserved []string) (string, error) {
	invalid := httpx.BadRequest("Enter an ASCII subdomain, such as api.example.org")
	if len(raw) > 254 || strings.ContainsFunc(raw, func(r rune) bool { return r > 127 }) {
		return "", invalid
	}
	name := strings.ToLower(strings.TrimSuffix(raw, "."))
	// Require an exact LDH name below a known public suffix. Neither IDNA
	// conversion nor a second trailing dot may change the submitted name.
	zone, err := powerdns.CanonicalZone(raw)
	if err != nil || zone != name+"." || strings.Contains("."+name, ".xn--") {
		return "", invalid
	}
	_, domains, err := acme.CleanNames([]string{name})
	if err != nil || name == domains[0] {
		return "", invalid
	}
	for _, suffix := range reserved {
		suffix = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(suffix)), "."), "*.")
		if suffix != "" && (name == suffix || strings.HasSuffix(name, "."+suffix)) {
			return "", httpx.BadRequest("This domain is reserved by the service")
		}
	}
	return name, nil
}

// Read the public configuration only. Resolving a site's DNS writer is neither
// necessary nor safe inside the admission transaction.
func (h *Handler) functionDomainReserved(ctx context.Context) ([]string, error) {
	services, err := externalservice.NewRepo(h.fns.DB()).FindByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	return externalservice.ReservedDomains(services, ""), nil
}

// functionDomainEligible reports whether the binding's function may be served under a custom domain now. It reads the
// database only and builds no cluster client, so admission repeats it under its locks and a read needs no cluster.
// How many proxy replicas run at the moment is not asked: one that is down must not take a domain away.
func (h *Handler) functionDomainEligible(ctx context.Context, d functionDomain) (bool, error) {
	if h.fns == nil || h.functionFor == nil || !h.fnScheduler || d.DeletingAt != nil {
		return false, nil
	}
	var fn functionDoc
	if found, err := h.fns.Get(ctx, d.FunctionID, &fn); err != nil || !found || fn.ProjectID != d.ProjectID || fn.ServiceID != d.ServiceID {
		return false, err
	}
	p, err := h.svc.repo.FindByID(ctx, d.ProjectID)
	if err != nil || p == nil || !p.HasService(d.ServiceID) {
		return false, err
	}
	es, err := h.esSvc.Get(ctx, d.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return false, nil
	}
	if err != nil || !es.IsSandbox() {
		return false, err
	}
	fs := function.NewWithAPI(nil, es.SandboxConfig(), es.ID) // for its configuration alone
	if _, off := es.SandboxOffSince(); off || fs.Config().PublicEdge == nil {
		return false, nil
	}
	mark := functionMark(&fn, fs.Config(), h.functionsOffered(es, fs), func() (ok bool) {
		ok, err = h.readProjectBillable(ctx, d.ProjectID, map[string]bool{})
		return ok
	})
	return mark != nil, err
}

// functionDomainCertificates reports whether a certificate can be ordered and stored for a new domain. An authority
// for tests counts: a site may have no other.
func (h *Handler) functionDomainCertificates() bool {
	return h.lbCerts != nil && h.lbCertKeys != nil && h.certAuthority(h.certDefaultAuthority())
}

// Both add and claim take these locks in order. The zones lock keeps the reserved
// names as they are read below, the provider lock protects placement and edge
// capacity, and the project lock spans all its locations.
func (h *Handler) admitFunctionDomain(ctx context.Context, d *functionDomain) error {
	db := h.fns.DB()
	if err := db.LockXactShared(ctx, FunctionDomainZonesLock); err != nil {
		return err
	}
	if err := db.LockXact(ctx, FunctionDomainProviderLock+d.ServiceID); err != nil {
		return err
	}
	if err := db.LockXact(ctx, "function-domain-project-"+d.ProjectID); err != nil {
		return err
	}
	p, err := h.svc.GetProjectByID(ctx, d.ProjectID)
	if err != nil {
		return err
	}
	if err := h.admitInTx(ctx, db, p); err != nil {
		return err
	}
	var fn functionDoc
	found, err := h.fns.GetForUpdate(ctx, d.FunctionID, &fn)
	if err != nil {
		return err
	}
	if !found || fn.ProjectID != d.ProjectID {
		return httpx.NotFound("Function not found")
	}
	current, err := h.svc.repo.findForUpdate(ctx, d.ProjectID)
	if err != nil {
		return err
	}
	if current == nil || current.OrganizationID != p.OrganizationID {
		return errFunctionDomainsOff
	}
	if ok, err := h.functionDomainEligible(ctx, *d); err != nil {
		return err
	} else if !ok {
		return errFunctionDomainsOff
	}
	reserved, err := h.functionDomainReserved(ctx)
	if err != nil {
		return err
	}
	d.Hostname, err = normalizeFunctionDomain(d.Hostname, reserved)
	return err
}

// Expired tombstones hold their unique names, but not a capacity slot while
// certificate cleanup retries.
func (h *Handler) countFunctionDomains(ctx context.Context, filter pgdoc.M, now time.Time) (int64, error) {
	filter["$or"] = []pgdoc.M{{"deletingAt": nil}, {"deletingAt": pgdoc.M{"$gt": now.Add(-functionDomainFence)}}}
	return h.functionDomains().Count(ctx, filter)
}

func (h *Handler) putFunctionDomain(ctx context.Context, fn *functionDoc, hostname string) (functionDomain, error) {
	d := functionDomain{ProjectID: fn.ProjectID, FunctionID: fn.ID, ServiceID: fn.ServiceID, Hostname: hostname}
	s := h.functionDomains()
	err := s.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.admitFunctionDomain(tc, &d); err != nil {
			return err
		}
		if !h.functionDomainCertificates() {
			return errFunctionDomainsNotReady
		}
		var old functionDomain
		_, found, err := s.FindOneForUpdate(tc, pgdoc.M{"functionId": d.FunctionID}, &old)
		if err != nil {
			return err
		}
		if found {
			if old.ProjectID != d.ProjectID || old.ServiceID != d.ServiceID || old.Hostname != d.Hostname || old.DeletingAt != nil {
				return errFunctionDomainConflict
			}
			d = old
			return nil
		}
		if d.CreatedAt, err = lifecycleClock(tc, s.DB()); err != nil {
			return err
		}
		n, err := h.countFunctionDomains(tc, pgdoc.M{"projectId": d.ProjectID}, d.CreatedAt)
		if err != nil {
			return err
		}
		if n >= 5 {
			return errFunctionDomainProjectLimit
		}
		if d.ID, err = randomHex(16); err != nil {
			return err
		}
		_, err = s.InsertOne(tc, d)
		d.added = err == nil
		return err
	})
	if err != nil {
		return functionDomain{}, err
	}
	return d, nil
}

func (h *Handler) tryClaimFunctionDomain(ctx context.Context, bindingID string, provedAt time.Time) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	s := h.functionDomains()
	var d functionDomain
	if found, err := s.Get(ctx, bindingID, &d); err != nil {
		return err
	} else if !found || d.DeletingAt != nil {
		return errFunctionDomainChanged
	}
	err := s.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.admitFunctionDomain(tc, &d); err != nil {
			return err
		}
		var cur functionDomain
		found, err := s.GetForUpdate(tc, bindingID, &cur)
		if err != nil {
			return err
		}
		if !found || cur.DeletingAt != nil || cur.ProjectID != d.ProjectID || cur.ServiceID != d.ServiceID ||
			cur.FunctionID != d.FunctionID || cur.Hostname != d.Hostname || provedAt.Before(cur.CreatedAt) ||
			cur.CheckedAt != nil && provedAt.Before(*cur.CheckedAt) {
			return errFunctionDomainChanged
		}
		now, err := lifecycleClock(tc, s.DB())
		if err != nil {
			return err
		}
		if provedAt.After(now) || now.Sub(provedAt) >= functionDomainProofTTL {
			return errFunctionDomainChanged
		}
		if cur.Claim == "" {
			n, err := h.countFunctionDomains(tc, pgdoc.M{"serviceId": d.ServiceID, "claim": pgdoc.M{"$ne": nil}}, now)
			if err != nil {
				return err
			}
			if n >= 32 {
				return errFunctionDomainEdgeFull
			}
		}
		ok, err := h.updateFunctionDomain(tc, bindingID, pgdoc.M{"claim": d.Hostname, "checkedAt": provedAt, "lastGoodAt": provedAt}, []string{"wrongSince", "reasonCode"})
		if err == nil && !ok {
			return errFunctionDomainChanged
		}
		return err
	})
	// A simultaneous proof on another provider is settled by the unique index.
	// Translate only after rollback, and never return the conflicting record.
	if pgdoc.IsDup(err) {
		return errFunctionDomainInUse
	}
	return err
}

func (h *Handler) functionDomainDrafts(ctx context.Context, serviceID string) ([]functionDomain, error) {
	var drafts []functionDomain
	first := pgdoc.SortKey{Field: "checkedAt", Kind: pgdoc.KTime, NullsFirst: true}
	err := h.functionDomains().Find(ctx, pgdoc.M{"serviceId": serviceID, "claim": nil, "deletingAt": nil}, &drafts,
		pgdoc.Sort(first, pgdoc.AscK("createdAt", pgdoc.KTime), pgdoc.Asc("_id")), pgdoc.Limit(16))
	return drafts, err
}

// A late result for an old binding must never update its replacement or a tombstone.
func (h *Handler) updateFunctionDomain(ctx context.Context, bindingID string, set pgdoc.M, unset []string) (bool, error) {
	return h.functionDomains().SetFieldsOne(ctx, pgdoc.M{"_id": bindingID, "deletingAt": nil}, set, unset)
}

func (h *Handler) retireProjectFunctionDomains(ctx context.Context, projectID string) error {
	s := h.functionDomains()
	return s.DB().WithTx(ctx, func(tc context.Context) error {
		if err := s.DB().LockXact(tc, "function-domain-project-"+projectID); err != nil {
			return err
		}
		if made, err := h.functionDomainTable(tc); err != nil || !made {
			return err
		}
		of := pgdoc.M{"projectId": projectID}
		if any, err := s.Exists(tc, of); err != nil || !any {
			return err
		}
		p, err := h.svc.repo.findForUpdate(tc, projectID)
		if err != nil {
			return err
		}
		if p == nil || p.Status != StatusDeleteInProgress {
			return errors.New("function domain retirement requires a committed project deletion")
		}
		return h.markFunctionDomainsRemoving(tc, of)
	})
}

func (h *Handler) markFunctionDomainsRemoving(ctx context.Context, filter pgdoc.M) error {
	if len(filter) == 0 {
		return errors.New("missing function domain scope")
	}
	s := h.functionDomains()
	active := maps.Clone(filter)
	active["deletingAt"] = nil
	return s.DB().WithTx(ctx, func(tc context.Context) error {
		if made, err := h.functionDomainTable(tc); err != nil || !made {
			return err
		}
		// Take the time after any wait for a proof writer, not before it:
		// the whole retirement interval must still be available.
		for {
			id, found, err := s.FindOneForUpdate(tc, active, &struct{}{})
			if err != nil || !found {
				return err
			}
			now, err := lifecycleClock(tc, s.DB())
			if err != nil {
				return err
			}
			if ok, err := s.SetByID(tc, id, pgdoc.M{"deletingAt": now}, nil); err != nil {
				return err
			} else if !ok {
				return errFunctionDomainChanged
			}
		}
	})
}
