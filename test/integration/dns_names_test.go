//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// patchZone writes sets the way an operator does, past the portal: also a record that is switched off.
func patchZone(t *testing.T, s *powerdns.Service, zone string, sets ...powerdns.RRSet) {
	t.Helper()
	for i := range sets {
		sets[i].ChangeType = "REPLACE"
	}
	body, _ := json.Marshal(map[string]any{"rrsets": sets})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, s.URL+"/api/v1/servers/localhost/zones/"+zone, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", s.APIKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("patch: %s", res.Status)
	}
}

// zoneText is the zone in one line per set, without its NS records: an x stands before a record that is off.
func zoneText(t *testing.T, s *powerdns.Service, zone string) string {
	t.Helper()
	rows, err := s.Records(t.Context(), "p1", zone)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.Type == "NS" {
			continue
		}
		var v []string
		for _, x := range r.Records {
			c := powerdns.Canonical(r.Type, x.Content)
			if x.Disabled {
				c = "x" + c
			}
			v = append(v, c)
		}
		slices.Sort(v)
		out = append(out, fmt.Sprintf("%s %s %d %s", r.Name, r.Type, r.TTL, strings.Join(v, "|")))
	}
	return strings.Join(out, "\n")
}

// The names engine and the customer's editor on a real PowerDNS, behind the real routes.
func TestDNSNamesOnARealPowerDNS(t *testing.T) {
	for version, image := range powerDNSImages {
		t.Run(version, func(t *testing.T) {
			f := newDNSFixture(t)
			f.addProject(t, "p2")
			s, _ := startPowerDNS(t, image)
			ctx := t.Context()
			// Two providers show the one server, so the zone has two rows. The sync has found that of the second one only.
			address := func(url string) {
				t.Helper()
				for _, id := range []string{"dns", "dns2"} {
					if _, err := f.db.C("externalService").SetFields(ctx, pgdoc.M{"_id": id}, pgdoc.M{"config.apiUrl": url}, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			synced := func(id string) {
				t.Helper()
				mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "z-" + id, "projectId": "p1", "serviceId": id, "externalId": "example.org.", "type": cloud.TypeDNSZone})
			}
			address(s.URL)
			synced("dns2")
			if _, err := s.Create(ctx, "p1", "example.org"); err != nil {
				t.Fatal(err)
			}
			r := func(name, typ string, records ...powerdns.Record) powerdns.RRSet {
				return powerdns.RRSet{Name: name, Type: typ, TTL: 600, Records: records}
			}
			on := func(c string) powerdns.Record { return powerdns.Record{Content: c} }
			dkim := "v=DKIM1; k=rsa; p=" + strings.Repeat("MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A", 12)
			patchZone(t, s, "example.org.",
				r("example.org.", "MX", on("10 old.example.net.")), r("www.example.org.", "CNAME", on("old.example.net.")),
				r("example.org.", "TXT", on(`"v=spf1 include:news.example -all"`), on(`"his \"own\" text"`), powerdns.Record{Content: `"dark"`, Disabled: true}),
				r("_imaps._tcp.example.org.", "SRV", on("0 1 993 his.example.org.")))
			before := zoneText(t, s, "example.org.")

			names := f.h.DNSNames()
			wants := []dnsnames.Want{
				{FQDN: "example.org", Type: "MX", Values: []string{"10 mail.example.org"}, Replace: []string{"10 old.example.net."}},
				{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"old.example.net."}},
				{FQDN: "mail.example.org", Type: "A", Values: []string{"192.0.2.1"}},
				{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all"}, Replace: []string{"v=spf1 include:news.example -all"}},
				{FQDN: "k1._domainkey.example.org", Type: "TXT", Values: []string{dkim}},
				{FQDN: "_imaps._tcp.example.org", Type: "SRV", Values: []string{"0 1 993 mail.example.org"}},
			}
			ensure := func() {
				t.Helper()
				items, err := names.Ensure(ctx, "p1", "app/1", wants)
				if err != nil {
					t.Fatal(err)
				}
				for _, it := range items {
					if it.State != dnsnames.Ready {
						t.Errorf("%s: %s %s", it.Title, it.State, it.Message)
					}
				}
			}
			ensure()
			serial := soaOf(t, s, "example.org.")
			// The row of the project's first provider comes later, and an operator writes the address of the server another way: it is
			// still the same zone, with the same lock and owners.
			synced("dns")
			other := strings.Replace(s.URL, "localhost", "127.0.0.1", 1)
			if other == s.URL {
				other = strings.Replace(s.URL, "127.0.0.1", "localhost", 1)
			}
			address(other)
			ensure() // the long text came back in two parts, and is still the same
			if again := soaOf(t, s, "example.org."); again != serial {
				t.Errorf("asked for the same again, and the zone changed: %q, then %q", serial, again)
			}
			after := strings.Join([]string{
				"_imaps._tcp.example.org. SRV 600 0 1 993 his.example.org.|0 1 993 mail.example.org.",
				"example.org. MX 300 10 mail.example.org.",
				`example.org. TXT 600 his "own" text|v=spf1 include:news.example ip4:192.0.2.1 -all|xdark`,
				"k1._domainkey.example.org. TXT 300 " + dkim,
				"mail.example.org. A 300 192.0.2.1",
				"www.example.org. A 300 192.0.2.1"}, "\n")
			if got := zoneText(t, s, "example.org."); got != after {
				t.Errorf("after ensure:\n%s\nwant\n%s", got, after)
			}

			// The records say what the portal looks after, by either provider's row.
			for _, row := range []string{"z-dns", "z-dns2"} {
				code, body := f.request(suspendedSub, "GET", "/project/p1/cloud/"+row+"/records", nil)
				if code != 200 || strings.Count(body, `"owner":"app/1"`) != 6 || !strings.Contains(body, `"values":["10 mail.example.org."]`) {
					t.Errorf("%s: %d %s", row, code, body)
				}
				var got, action struct {
					Data any `json:"data"`
				}
				_ = json.Unmarshal([]byte(body), &got)
				code, body = f.request(suspendedSub, "POST", "/project/p1/cloud/"+row+"/action", map[string]any{"action": "LIST_RECORDS"})
				_ = json.Unmarshal([]byte(body), &action)
				if code != 200 || !reflect.DeepEqual(action.Data, map[string]any{"result": got.Data}) {
					t.Errorf("%s: LIST_RECORDS answers something else than GET: %d %s", row, code, body)
				}
			}
			edit := func(row, action, name, typ string, records ...string) (int, string) {
				return f.request(suspendedSub, "POST", "/project/p1/cloud/"+row+"/action", map[string]any{"action": action,
					"data": map[string]any{"name": name, "type": typ, "ttl": 600, "records": records}})
			}
			// What has an owner is changed there. The rest is his.
			for _, row := range []string{"z-dns", "z-dns2"} {
				for _, action := range []string{"SET_RECORD", "DELETE_RECORD"} {
					if code, body := edit(row, action, "@", "MX", "10 his.example.net."); code != 409 || !strings.Contains(body, `"owner":"app/1"`) {
						t.Errorf("%s %s of a managed MX: %d %s", row, action, code, body)
					}
				}
			}
			if code, body := edit("z-dns2", "DELETE_RECORD", "_imaps._tcp", "SRV"); code != 200 || !strings.Contains(body, `"kept":["0 1 993 mail.example.org."]`) {
				t.Errorf("delete beside ours: %d %s", code, body)
			}
			if code, body := edit("z-dns", "SET_RECORD", "@", "TXT", "new", `"dark"`); code != 200 || !strings.Contains(body, `"kept":["v=spf1 include:news.example ip4:192.0.2.1 -all"]`) {
				t.Errorf("a list without ours: %d %s", code, body)
			}
			if code, body := edit("z-dns", "SET_RECORD", "free", "A", "192.0.2.77"); code != 200 || !strings.Contains(body, `"result":{}`) {
				t.Errorf("a record that is only his: %d %s", code, body)
			}
			after = strings.NewReplacer("0 1 993 his.example.org.|", "", `his "own" text`, "new", "k1._domainkey", "free.example.org. A 600 192.0.2.77\nk1._domainkey").Replace(after)
			if got := zoneText(t, s, "example.org."); got != after {
				t.Errorf("after his edits:\n%s\nwant\n%s", got, after)
			}

			// Put back, by who may change records.
			var listed struct {
				Data []dnsnames.NameView `json:"data"`
			}
			if code, body := f.request(suspendedSub, "GET", "/project/p1/dns-names", nil); code != 200 || json.Unmarshal([]byte(body), &listed) != nil || len(listed.Data) != 6 {
				t.Fatalf("names: %d %s", code, body)
			}
			if code, body := f.request(suspendedSub, "GET", "/project/p2/dns-names", nil); code != 200 || !strings.Contains(body, `"data":[]`) {
				t.Errorf("another project's names: %d %s", code, body)
			}
			for _, n := range listed.Data {
				if n.Type != "MX" && n.Type != "A" || n.Name == "mail.example.org" {
					continue
				}
				if code, _ := f.request(suspendedSub, "POST", "/project/p2/dns-names/"+n.ID+"/put-back", nil); code != 404 {
					t.Errorf("put back from another project: %d", code)
				}
				if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-names/"+n.ID+"/put-back", nil); code != 200 {
					t.Errorf("put back %s: %d %s", n.Title, code, body)
				}
			}
			if err := names.Release(ctx, "p1", "app/1"); err != nil {
				t.Fatal(err)
			}
			want := strings.Join([]string{"example.org. MX 600 10 old.example.net.", "example.org. TXT 600 new|v=spf1 include:news.example -all|xdark",
				"free.example.org. A 600 192.0.2.77", "www.example.org. CNAME 600 old.example.net."}, "\n")
			if got := zoneText(t, s, "example.org."); got != want {
				t.Errorf("released:\n%s\nwant\n%s\nbefore\n%s", got, want, before)
			}

			// His alias gives way to two addresses and a text, these to another alias, and that to two addresses again: each time in one
			// change, which the server takes. Then his alias comes back in place of all of them.
			at := func(typ string, values ...string) dnsnames.Want {
				return dnsnames.Want{FQDN: "www.example.org", Type: typ, Values: values, Replace: []string{"old.example.net."}}
			}
			two := []dnsnames.Want{at("A", "192.0.2.1"), at("AAAA", "2001:db8::1"), {FQDN: "www.example.org", Type: "TXT", Values: []string{"v=spf1 -all", "token"}}}
			for i, list := range [][]dnsnames.Want{two, {at("CNAME", "new.example.net")}, two} {
				items, err := names.Ensure(ctx, "p1", "app/3", list)
				if err != nil {
					t.Fatal(err)
				}
				for _, it := range items {
					if it.State != dnsnames.Ready {
						t.Errorf("list %d: %s: %s %s", i, it.Title, it.State, it.Message)
					}
				}
				got := zoneText(t, s, "example.org.")
				if strings.Contains(got, "www.example.org. CNAME") != (len(list) == 1) || strings.Count(got, "www.example.org. ") != len(list) {
					t.Errorf("list %d:\n%s", i, got)
				}
			}
			l, err := names.List(ctx, "p1")
			if err != nil || len(l) != 4 {
				t.Fatalf("%d names, %v", len(l), err)
			}
			for _, p := range []struct {
				typ  string
				code int
			}{{"AAAA", 409}, {"A", 200}} {
				i := slices.IndexFunc(l, func(v dnsnames.NameView) bool { return v.Type == p.typ })
				if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-names/"+l[i].ID+"/put-back", nil); code != p.code {
					t.Errorf("put back the %s record: %d %s", p.typ, code, body)
				}
			}
			if got := zoneText(t, s, "example.org."); got != want {
				t.Errorf("his alias is back:\n%s\nwant\n%s", got, want)
			}
			if err := names.Release(ctx, "p1", "app/3"); err != nil {
				t.Fatal(err)
			}
			if got := zoneText(t, s, "example.org."); got != want {
				t.Errorf("released:\n%s\nwant\n%s", got, want)
			}

			// Two owners and the editor, by both rows, at one name.
			const rounds = 25
			for i := range rounds {
				var wg sync.WaitGroup
				for o, owner := range []string{"cert/1", "app/2"} {
					wg.Go(func() {
						if it, err := names.AddTXT(ctx, "p1", owner, "_acme-challenge.example.org", fmt.Sprintf("v%d", o)); err != nil || it.State != dnsnames.Ready {
							t.Errorf("%s: %+v %v", owner, it, err)
						}
					})
				}
				wg.Go(func() {
					if code, body := edit([]string{"z-dns", "z-dns2"}[i%2], "SET_RECORD", "_acme-challenge", "TXT", "his"); code != 200 {
						t.Errorf("edit: %d %s", code, body)
					}
				})
				wg.Wait()
				if got := zoneText(t, s, "example.org."); !strings.Contains(got, "_acme-challenge.example.org. TXT 600 his|v0|v1") && !strings.Contains(got, "_acme-challenge.example.org. TXT 60 his|v0|v1") {
					t.Fatalf("round %d lost a value:\n%s", i, got)
				}
				for o, owner := range []string{"cert/1", "app/2"} {
					if err := names.RemoveTXT(ctx, "p1", owner, "_acme-challenge.example.org", fmt.Sprintf("v%d", o)); err != nil {
						t.Fatal(err)
					}
				}
				if code, body := edit("z-dns", "DELETE_RECORD", "_acme-challenge", "TXT"); code != 200 {
					t.Fatalf("%d %s", code, body)
				}
			}

			// The zone goes: what somebody still wants there is a to-do afterwards. Then the project goes, and its rows.
			if _, err := names.Ensure(ctx, "p1", "app/1", wants[2:3]); err != nil {
				t.Fatal(err)
			}
			if code, body := f.request(suspendedSub, "DELETE", "/project/p1/cloud/z-dns", nil); code >= 300 {
				t.Fatalf("delete the zone: %d %s", code, body)
			}
			if all, err := s.All(ctx); err != nil || len(all) != 0 {
				t.Errorf("zones %v %v", all, err)
			}
			if l, err := names.List(ctx, "p1"); err != nil || len(l) != 1 || l[0].State != dnsnames.Waiting {
				t.Errorf("after the zone: %+v %v", l, err)
			}
			// The row of the second provider, which the sync removes.
			if _, err := f.db.C("cloudResource").DeleteByID(ctx, "z-dns2"); err != nil {
				t.Fatal(err)
			}
			if err := f.h.TeardownProject(context.Background(), "p1"); err != nil {
				t.Fatal(err)
			}
			if n, err := f.db.C("dns_name").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
				t.Errorf("%d rows after the project, %v", n, err)
			}
		})
	}
}

// Who may read the project sees its names and looks domains up; who may change it puts back.
func TestDNSNameRoutes(t *testing.T) {
	f := newDNSFixture(t)
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "VIEWER", "permissions": []string{"project:cloud_resource:read"}})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": "viewer", "roles": []string{"VIEWER"}})
	mustInsert(t, f.db, "users", pgdoc.M{"sub": "viewer", "email": "viewer@example.org"})
	if _, err := f.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p1"}, pgdoc.M{"memberships": []any{
		pgdoc.M{"sub": suspendedSub, "role": project.RoleOwner}, pgdoc.M{"sub": "viewer", "role": "MEMBER"}}}, nil); err != nil {
		t.Fatal(err)
	}
	// The resolver of the provider is one of the operator's own network. A lookup asks the public ones, and he would hear nothing of that
	// network by it. A certificate for a domain that only that network knows still goes by the provider's.
	public := &dnsFixture{}
	outside := public.listen(t)
	useOutside := func(h *project.Handler) {
		names, inside := h.DNSNames(), h.DNSNames().Resolvers
		if got, err := inside(t.Context(), "p1"); err != nil || !slices.Equal(got, []string{f.resolver}) {
			t.Fatalf("the resolvers of the project: %q %v", got, err)
		}
		if got, err := inside(t.Context(), dnsnames.Site); err != nil || !slices.Equal(got, []string{"1.1.1.1:53", "8.8.8.8:53"}) {
			t.Fatalf("the public resolvers: %q %v", got, err)
		}
		names.Resolvers = func(ctx context.Context, id string) ([]string, error) {
			if id == dnsnames.Site {
				return []string{outside}, nil
			}
			return inside(ctx, id)
		}
	}
	useOutside(f.h)
	for _, tc := range []struct {
		sub, method, path string
		body              any
		want              int
	}{
		{"viewer", "GET", "/project/p1/dns-names", nil, 200},
		{"viewer", "POST", "/project/p1/dns-names/x/put-back", nil, 403},
		{suspendedSub, "POST", "/project/p1/dns-names/x/put-back", nil, 404},
		{"stranger", "GET", "/project/p1/dns-names", nil, 404},
		{"viewer", "POST", "/project/p1/dns-lookup", map[string]string{"name": "http://example.org/"}, 400},
		{"viewer", "POST", "/project/p1/dns-lookup", map[string]string{"name": "example.org"}, 200},
		{"viewer", "POST", "/project/p1/dns-lookup", map[string]string{"name": "intranet.example.org"}, 200},
	} {
		if tc.sub == "stranger" {
			mustInsert(t, f.db, "users", pgdoc.M{"sub": "stranger", "email": "stranger@example.org"})
		}
		if code, body := f.request(tc.sub, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s %s %s: %d %s, want %d", tc.sub, tc.method, tc.path, code, body, tc.want)
		}
	}
	if inside, asked := f.dnsCalls.Load(), public.dnsCalls.Load(); inside != 0 || asked == 0 {
		t.Errorf("a lookup asked the resolver of the operator's network %d times and the public one %d times", inside, asked)
	}
	public.mu.Lock()
	public.failDNS = true
	public.mu.Unlock()
	if code, body := f.request("viewer", "POST", "/project/p1/dns-lookup", map[string]string{"name": "example.org"}); code != 502 || strings.Contains(body, outside) {
		t.Errorf("no resolver answers: %d %s", code, body)
	}
	// Twenty in a minute, whichever replica answers. Those above count, unless a new minute began.
	public.mu.Lock()
	public.failDNS = false
	public.mu.Unlock()
	h2, second := f.replica()
	useOutside(h2)
	routers := []chi.Router{f.router, second}
	for {
		allowed, minute := 0, time.Now().Unix()/60
		for i := range 50 {
			f.router = routers[i%2]
			if code, _ := f.request("viewer", "POST", "/project/p1/dns-lookup", map[string]string{"name": "example.org"}); code != 429 {
				allowed++
			}
		}
		if time.Now().Unix()/60 != minute {
			continue
		}
		if allowed > 20 {
			t.Errorf("%d lookups were answered in one minute", allowed)
		}
		break
	}
	if n, err := f.db.C("dns_lookup").Count(t.Context(), pgdoc.M{"projectId": "p1"}); err != nil || n != 1 {
		t.Errorf("%d counts of the project, %v", n, err)
	}
	// A project that is suspended changes no record this way either.
	if _, err := f.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p1"}, pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-names/x/put-back", nil); code == 200 || code == 404 {
		t.Errorf("put back in a suspended project: %d %s", code, body)
	}
}
