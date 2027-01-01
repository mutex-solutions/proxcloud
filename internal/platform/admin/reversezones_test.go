package admin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestReverseZoneRoutesRequireOperator(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	r.Route("/admin", h.routeReverseZones)
	for _, rt := range []struct{ method, path string }{
		{"GET", "/admin/reverse-dns/zones"},
		{"POST", "/admin/reverse-dns/zones"},
		{"POST", "/admin/reverse-dns/zones/check"},
		{"POST", "/admin/reverse-dns/zones/id/check"},
		{"DELETE", "/admin/reverse-dns/zones/id"},
	} {
		if w := tuDo(r, rt.method, rt.path, "{}", &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as tenant: %d", rt.method, rt.path, w.Code)
		}
		if w := tuDo(r, rt.method, rt.path, "{}", &httpx.RequestContext{SigV4KeyID: "operator"}); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with no zone service: %d", rt.method, rt.path, w.Code)
		}
	}
}

func TestReverseZoneIdentityAndSafeFailure(t *testing.T) {
	const zone = "2.0.192.in-addr.arpa."
	original := &powerdns.Zone{Name: zone, RRSets: []powerdns.RRSet{{Name: zone, Type: "SOA", TTL: 300, Records: []powerdns.Record{{Content: "ns.example.org. hostmaster.example.org. 1 120 60 3600 300"}}}}}
	same := *original
	other := &powerdns.Zone{Name: zone, RRSets: []powerdns.RRSet{{Name: zone, Type: "SOA", TTL: 300, Records: []powerdns.Record{{Content: "ns.other.example.org. hostmaster.example.org. 1 120 60 3600 300"}}}}}
	if !sameReverseZone(original, &same) || sameReverseZone(original, other) {
		t.Fatal("matched the zone name without matching its SOA")
	}
	w := httptest.NewRecorder()
	zoneError(w, errors.Join(errors.New("upstream sentinel secret"), powerdns.Failure{Op: "PATCH"}))
	if w.Code != 502 || strings.Contains(w.Body.String(), "sentinel") {
		t.Fatalf("unsafe answer: %d %s", w.Code, w.Body.String())
	}
}
