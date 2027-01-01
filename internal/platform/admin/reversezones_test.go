package admin

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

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
