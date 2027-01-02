package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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

// countQueries keeps the statements that a database runs (countedDB).
type countQueries struct {
	mu   sync.Mutex
	sqls []string
}

func (c *countQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sqls = append(c.sqls, q.SQL)
	return ctx
}

func (*countQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *countQueries) of(text string) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sql := range c.sqls {
		if strings.Contains(sql, text) {
			n++
		}
	}
	return n
}

func countedDB(t *testing.T, db *pgdoc.DB) (*pgdoc.DB, *countQueries) {
	t.Helper()
	cfg, count := db.Pool.Config(), &countQueries{}
	cfg.ConnConfig.Tracer = count
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &pgdoc.DB{Pool: pool}, count
}

// The list and the requests read the addresses, the projects, the zones and the DNS provider once, however many names there are.
func TestReverseListsReadOnce(t *testing.T) {
	s := newReverseAdmin(t)
	ctx := t.Context()
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zone := "2.0.192.in-addr.arpa."
		if strings.Contains(r.URL.Path, "113.0.203") {
			zone = "113.0.203.in-addr.arpa."
		}
		fmt.Fprintf(w, `{"name":%q,"account":"proxcloud:site","rrsets":[{"name":"7.%s","type":"PTR","ttl":300,"records":[{"content":"a.example.org."}]},{"name":"8.%s","type":"PTR","ttl":300,"records":[{"content":"b.example.org."}]}]}`, zone, zone, zone)
	}))
	defer srv.Close()
	db, count := countedDB(t, s.repo.c("project").DB())
	s.repo = NewRepo(db)
	names := reversedns.New(db)
	addresses, opened := 0, 0
	names.Addresses = func(context.Context) ([]reversedns.Address, error) {
		addresses++
		return []reversedns.Address{{ServiceID: "svc", NetworkID: "wan", IP: "192.0.2.7", ProjectID: "p1"}, {ServiceID: "svc", NetworkID: "wan", IP: "192.0.2.8", ProjectID: "gone"},
			{ServiceID: "svc", NetworkID: "other", IP: "203.0.113.7", ProjectID: "p1"}, {ServiceID: "svc", NetworkID: "wan", IP: "203.0.113.8", ProjectID: "p2"}}, nil
	}
	names.Writer = &reversedns.Zones{Service: names, OpenPowerDNS: func(context.Context, string) (*powerdns.Service, string, error) {
		opened++
		ds, err := powerdns.New(srv.URL, "", "key", []string{"ns.site.example"})
		return ds, "DNS", err
	}}
	s.SetReverseDNS(names)
	for id, name := range map[string]string{"p1": "Shop", "p2": "Blog"} {
		s.must(s.repo.c("project").Upsert(ctx, id, pgdoc.M{"name": name}))
	}
	for id, block := range map[string]string{"2.0.192.in-addr.arpa.": "192.0.2.0/24", "113.0.203.in-addr.arpa.": "203.0.113.0/24"} {
		s.must(names.Zones.Upsert(ctx, id, reversedns.Zone{ServiceID: "svc", NetworkID: "wan", DNSServiceID: "dns", Block: block, Zone: id, State: reversedns.Live, CopiedAt: &now}))
	}
	before := count.of(`FROM "project"`)
	var zones struct{ Data []reversedns.ZoneView }
	s.must(json.Unmarshal([]byte(s.call("GET", reverseBase+"/zones", "", 200)), &zones))
	got := ""
	for _, z := range zones.Data {
		for _, n := range z.Names {
			got += n.IP + "=" + n.ProjectID + "/" + n.ProjectName + " "
		}
	}
	if got != "203.0.113.7=/ 203.0.113.8=p2/Blog 192.0.2.7=p1/Shop 192.0.2.8=gone/ " {
		t.Errorf("names: %s", got)
	}
	if n := count.of(`FROM "project"`) - before; n != 1 || addresses != 1 {
		t.Errorf("projects read %d times, addresses %d times", n, addresses)
	}

	for i := range 5 {
		ip := fmt.Sprintf("203.0.113.%d", i+20)
		s.must(names.Names.Upsert(ctx, "svc/"+ip, reversedns.Name{ServiceID: "svc", NetworkID: "wan", IP: ip, State: reversedns.Removing, Remove: []string{"old.example.org"}}))
	}
	before, opened = count.of(`FROM "dns_reverse_zone"`), 0
	if got := s.call("GET", requestsURL, "", 200); strings.Count(got, `"REMOVE"`) != 5 {
		t.Errorf("requests: %s", got)
	}
	if n := count.of(`FROM "dns_reverse_zone"`) - before; n != 1 || opened != 1 {
		t.Errorf("zones read %d times, the DNS provider %d times", n, opened)
	}
}
