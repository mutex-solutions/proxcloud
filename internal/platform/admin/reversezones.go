package admin

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) routeReverseZones(r chi.Router) {
	r.Get("/reverse-dns/zones", h.reverseZonesList)
	r.Post("/reverse-dns/zones/check", h.reverseZonePreview)
	r.Post("/reverse-dns/zones", h.reverseZoneCreate)
	r.Post("/reverse-dns/zones/{id}/check", h.reverseZoneCheck)
	r.Delete("/reverse-dns/zones/{id}", h.reverseZoneDelete)
}

func (h *Handler) zoneService(w http.ResponseWriter, r *http.Request, permission string) *reversedns.Zones {
	if !h.requireReverse(w, r, permission) {
		return nil
	}
	if zones, ok := h.reverseDNS.Writer.(*reversedns.Zones); ok {
		return zones
	}
	httpx.WriteError(w, httpx.NewError(503, 503, "Reverse zones are unavailable"))
	return nil
}

func zoneError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if he, ok := errors.AsType[*httpx.HTTPError](err); ok && he.Status < 500 {
		return httpx.WriteError(w, httpx.NewError(he.Status, he.Code, he.Msg).WithDetails(he.Details))
	}
	if errors.Is(err, powerdns.ErrZone) {
		return httpx.WriteError(w, httpx.NewError(409, 409, strings.TrimPrefix(err.Error(), "zone: ")))
	}
	return httpx.WriteError(w, httpx.NewError(502, 502, "The reverse zone could not be read or changed"))
}

// joinZoneProjects fills in the project names of one or more zones with one read.
func (h *Handler) joinZoneProjects(ctx context.Context, zones ...[]reversedns.ZoneName) error {
	projects := map[string]string{}
	for _, names := range zones {
		for _, n := range names {
			if n.ProjectID != "" {
				projects[n.ProjectID] = ""
			}
		}
	}
	if len(projects) == 0 {
		return nil
	}
	var rows []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := h.repo.c("project").Find(ctx, pgdoc.M{"_id": pgdoc.M{"$in": slices.Collect(maps.Keys(projects))}}, &rows); err != nil {
		return err
	}
	for _, p := range rows {
		projects[p.ID] = p.Name
	}
	for _, names := range zones {
		for i := range names {
			names[i].ProjectName = projects[names[i].ProjectID]
		}
	}
	return nil
}

func (h *Handler) reverseZonesList(w http.ResponseWriter, r *http.Request) {
	s := h.zoneService(w, r, "admin:service:read")
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	var rows []reversedns.Zone
	if zoneError(w, h.reverseDNS.Zones.Find(ctx, pgdoc.M{}, &rows)) {
		return
	}
	slices.SortFunc(rows, func(a, b reversedns.Zone) int { return strings.Compare(a.ID, b.ID) })
	out, err := s.Views(ctx, rows)
	if zoneError(w, err) {
		return
	}
	names := make([][]reversedns.ZoneName, len(out))
	for i := range out {
		names[i] = out[i].Names
	}
	if zoneError(w, h.joinZoneProjects(ctx, names...)) {
		return
	}
	httpx.OK(w, out)
}

func zoneInput(w http.ResponseWriter, r *http.Request) (in reversedns.ZoneInput, ok bool) {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Enter the block, public network and DNS provider"))
		return in, false
	}
	return in, true
}

func (h *Handler) reverseZonePreview(w http.ResponseWriter, r *http.Request) {
	s := h.zoneService(w, r, externalServiceManagePerm)
	if s == nil {
		return
	}
	in, ok := zoneInput(w, r)
	if !ok {
		return
	}
	view, err := s.Check(r.Context(), in)
	if zoneError(w, err) || zoneError(w, h.joinZoneProjects(r.Context(), view.Names)) {
		return
	}
	audit.NoEvent(r.Context())
	httpx.OK(w, view)
}

func (h *Handler) reverseZoneCreate(w http.ResponseWriter, r *http.Request) {
	s := h.zoneService(w, r, externalServiceManagePerm)
	if s == nil {
		return
	}
	in, ok := zoneInput(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 85*time.Second)
	defer cancel()
	view, err := s.Create(ctx, in)
	if zoneError(w, err) || zoneError(w, h.joinZoneProjects(ctx, view.Names)) {
		return
	}
	audit.RecordResource(ctx, "REVERSE_ZONE", view.ID)
	audit.RecordSnapshots(ctx, nil, pgdoc.M{"block": view.Block, "zone": view.Zone.Zone, "serviceId": view.ServiceID, "networkId": view.NetworkID, "dnsServiceId": view.DNSServiceID})
	httpx.OK(w, view)
}

func (h *Handler) reverseZoneCheck(w http.ResponseWriter, r *http.Request) {
	s := h.zoneService(w, r, externalServiceManagePerm)
	if s == nil {
		return
	}
	ctx := r.Context()
	view, err := s.CheckNow(ctx, chi.URLParam(r, "id"))
	if zoneError(w, err) || zoneError(w, h.joinZoneProjects(ctx, view.Names)) {
		return
	}
	audit.RecordResource(ctx, "REVERSE_ZONE", view.ID)
	audit.RecordAction(ctx, audit.ActionUpdate)
	httpx.OK(w, view)
}

func (h *Handler) reverseZoneDelete(w http.ResponseWriter, r *http.Request) {
	s := h.zoneService(w, r, externalServiceManagePerm)
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 85*time.Second)
	defer cancel()
	id := chi.URLParam(r, "id")
	if zoneError(w, s.Delete(ctx, id)) {
		return
	}
	audit.RecordResource(ctx, "REVERSE_ZONE", id)
	httpx.Empty(w)
}

// lockReverseZones keeps reverse zones from changing until the transaction ends. It does not wait: a check of a zone may
// hold the lock for more than a minute, and what the caller has locked before would be held as long.
func (h *Handler) lockReverseZones(ctx context.Context) error {
	free, err := h.repo.db.TryLockXact(ctx, reversedns.ZonesLock)
	if err == nil && !free {
		err = httpx.NewError(409, 409, "A reverse zone is being checked or changed. Try again in a minute")
	}
	return err
}

// reverseProviderFree and checkReverseRepoint run under the same database lock
// as reverse zone creation and network switch changes.
func (h *Handler) reverseProviderFree(ctx context.Context, id string) error {
	use, err := h.reverseDNS.ProviderInUse(ctx, id)
	if err != nil {
		return err
	}
	if use != "" {
		return httpx.NewError(409, 409, "This DNS provider is in use by "+use)
	}
	return nil
}

func (h *Handler) checkReverseRepoint(ctx context.Context, before, after *externalservice.ExternalService) error {
	if !before.IsPowerDNS() || after.IsPowerDNS() &&
		strings.TrimRight(str(before.Config["apiUrl"]), "/") == strings.TrimRight(str(after.Config["apiUrl"]), "/") &&
		str(before.Config["serverId"]) == str(after.Config["serverId"]) {
		return nil
	}
	use, err := h.reverseDNS.ProviderInUse(ctx, before.ID)
	if err != nil || use == "" {
		return err
	}
	refuse := httpx.NewError(409, 409, "The new server must have the same authoritative reverse zone before moving "+use)
	if !after.IsPowerDNS() || h.esSvc == nil {
		return refuse
	}
	var rows []reversedns.Zone
	if err := h.reverseDNS.Zones.Find(ctx, pgdoc.M{"dnsServiceId": before.ID}, &rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		return refuse
	}
	left, err := h.esSvc.Decrypt(before).PowerDNSService()
	if err != nil {
		return refuse
	}
	right, err := h.esSvc.Decrypt(after).PowerDNSService()
	if err != nil {
		return refuse
	}
	ask, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, row := range rows {
		b, err := right.ReverseZone(ask, dnsnames.Site, row.Zone)
		if err != nil || b == nil {
			return refuse
		}
		old, cancel := context.WithTimeout(ask, 3*time.Second)
		a, err := left.ReverseZone(old, dnsnames.Site, row.Zone)
		cancel()
		if err == nil {
			if a == nil || !sameReverseZone(a, b) {
				return refuse
			}
			continue
		}
		// Ownership errors, bad API responses and bad credentials are not outages. A redirect, which is not followed, is
		// one: the operator now enters the final address.
		f, ok := errors.AsType[powerdns.Failure](err)
		if !ok || f.Op != http.MethodGet || f.Status != 0 && f.Status/100 != 3 && f.Status/100 != 5 || !validReverseSOA(b) {
			return refuse
		}
		ip, err := h.reverseDNS.DifferentPTR(ask, row, b.RRSets)
		if err != nil {
			return err
		}
		if ip != "" {
			return httpx.NewError(409, 409, "The new server has a different PTR set at "+ip+" than the portal published")
		}
	}
	return nil
}

func validReverseSOA(z *powerdns.Zone) bool {
	soa, found := powerdns.Find(z.RRSets, z.Name, "SOA")
	if !found || len(soa.Records) != 1 || soa.Records[0].Disabled {
		return false
	}
	rr, err := dns.NewRR(z.Name + " IN SOA " + soa.Records[0].Content)
	_, ok := rr.(*dns.SOA)
	return err == nil && ok
}

func sameReverseZone(a, b *powerdns.Zone) bool {
	if !validReverseSOA(a) || len(a.RRSets) != len(b.RRSets) {
		return false
	}
	for _, r := range a.RRSets {
		other, found := powerdns.Find(b.RRSets, r.Name, r.Type)
		if !found || r.TTL != other.TTL {
			return false
		}
		ordered := func(recs []powerdns.Record) []powerdns.Record {
			return slices.SortedFunc(slices.Values(recs), func(a, b powerdns.Record) int {
				if a.Disabled != b.Disabled {
					if a.Disabled {
						return 1
					}
					return -1
				}
				return strings.Compare(a.Content, b.Content)
			})
		}
		if !reflect.DeepEqual(ordered(r.Records), ordered(other.Records)) {
			return false
		}
	}
	return true
}
