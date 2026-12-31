//go:build integration

package integration

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The price preview says "no price" only when it read that there is none. A document it cannot read, or a rule that
// cannot rate the resource, is an error: the customer decides on the answer, and high availability has no way back.
func TestPricePreviewTellsNoPriceFromAFailedRead(t *testing.T) {
	r := newQuotaRig(t, pgdoc.M{"servers": 5})
	ctx := context.Background()
	const single, list = "/pricing/p1/service/k8s", "/pricing/p1/service/k8s/types"
	const cluster = `{"resourceId":"a","resourceType":"kubernetes_cluster","values":{"cp_replicas":3}}`
	set := func(coll, id string, fields pgdoc.M, unset ...string) {
		t.Helper()
		if _, err := r.db.C(coll).SetByID(ctx, id, fields, unset); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(name string, code int, one, many string) {
		t.Helper()
		if got, body := r.call(http.MethodPost, single, cluster); got != code || !strings.Contains(body, one) {
			t.Errorf("%s: %d %s, want %d with %s", name, got, body, code, one)
		}
		if got, body := r.call(http.MethodPost, list, `{"billingResources":[`+cluster+`]}`); got != code || !strings.Contains(body, many) {
			t.Errorf("%s, list: %d %s, want %d with %s", name, got, body, code, many)
		}
	}
	none := func(name string) { t.Helper(); expect(name, http.StatusOK, `"billingCycles":[]`, `"data":[]`) }
	priced := func(name string) {
		t.Helper()
		expect(name, http.StatusOK, `"value":21.6`, `"value":21.6`) // 3 replicas, 0.01 an hour, 720 hours
	}

	none("billing is not set up")
	mustInsert(t, r.db, "billingConfiguration", pgdoc.M{"_id": "bc", "baseCurrency": "USD"})
	none("the profile does not exist")
	mustInsert(t, r.db, "billingProfile", pgdoc.M{"_id": "bp1", "currency": "USD"})
	expect("no plan", http.StatusOK, `"billingCycles":[]`, `"billingCycles":[]`)
	mustInsert(t, r.db, "pricePlan", pgdoc.M{"_id": "pp", "accessMode": "PUBLIC", "enabled": true})
	mustInsert(t, r.db, "pricePlanRule", pgdoc.M{"_id": "rule", "pricePlanId": "pp", "timeUnit": "hour", "resourceType": "kubernetes_cluster",
		"prices": []pgdoc.M{{"attributeName": "cp_replicas", "tiers": []pgdoc.M{{"value": "0.01"}}}}})
	priced("priced")

	for _, tc := range []struct {
		coll, id, field string
		broken, whole   any
	}{
		{"billingConfiguration", "bc", "baseCurrency", 5, "USD"},
		{"billingConfiguration", "bc", "settings", "x", nil},
		{"organization", "o1", "name", 5, "o"},
		{"externalService", "k8s", "name", 5, "k8s"},
		{"billingProfile", "bp1", "pricePlanConfig", "x", nil},
		{"pricePlan", "pp", "name", 5, nil},
		{"pricePlanRule", "rule", "name", 5, nil},
	} {
		set(tc.coll, tc.id, pgdoc.M{tc.field: tc.broken})
		expect(tc.coll+"."+tc.field, 500, `"errors"`, `"errors"`)
		if tc.whole == nil {
			set(tc.coll, tc.id, nil, tc.field)
		} else {
			set(tc.coll, tc.id, pgdoc.M{tc.field: tc.whole})
		}
		priced("after " + tc.coll + "." + tc.field)
	}
	// A rule that cannot rate one resource of a list says so on that resource and leaves the others their price.
	const unratable = `{"resourceId":"b","resourceType":"kubernetes_cluster","values":{"cp_replicas":"many"}}`
	if code, body := r.call(http.MethodPost, single, unratable); code != 422 || !strings.Contains(body, `"errors"`) {
		t.Errorf("a resource a rule cannot rate: %d %s, want 422", code, body)
	}
	if code, body := r.call(http.MethodPost, list, `{"billingResources":[`+unratable+`,`+cluster+`]}`); code != 200 ||
		!strings.Contains(body, `"resourceId":"b","billingCycles":[],"error":"The price plan cannot rate this resource`) ||
		!strings.Contains(body, `"value":21.6`) {
		t.Errorf("a list with one resource a rule cannot rate: %d %s, want its error and the other's price", code, body)
	}
	if code, body := r.call(http.MethodPost, "/pricing/not-mine/service/k8s/types", `{"billingResources":[]}`); code != 404 {
		t.Errorf("a project that is not the caller's: %d %s, want 404", code, body)
	}
	// A server named by its id alone is rated by its cached flavor. Unreadable is an error, not the price without vCPUs; a
	// server that is not there still gets the fee.
	mustInsert(t, r.db, "pricePlanRule", pgdoc.M{"_id": "fee", "pricePlanId": "pp", "timeUnit": "hour", "resourceType": "instance",
		"prices": []pgdoc.M{{"attributeName": "existence", "tiers": []pgdoc.M{{"value": "0.01"}}}, {"attributeName": "vcpus", "tiers": []pgdoc.M{{"value": "0.01"}}}}})
	mustInsert(t, r.db, "cloudResource", pgdoc.M{"_id": "srv", "type": "SERVER", "projectId": "p1", "serviceId": "pve", "region": "r1",
		"data": pgdoc.M{"server": pgdoc.M{"flavor": pgdoc.M{"vcpus": 2, "ram": 1024, "disk": 10}}}})
	server := func(name, id string, code int, want string) {
		t.Helper()
		one := `{"resourceId":"` + id + `","resourceType":"instance"}`
		const compute = "/pricing/p1/service/pve"
		for path, req := range map[string]string{compute: one, compute + "/types": `{"billingResources":[` + one + `]}`} {
			if got, body := r.call(http.MethodPost, path, req); got != code || !strings.Contains(body, want) {
				t.Errorf("%s, %s: %d %s, want %d with %s", name, path, got, body, code, want)
			}
		}
	}
	server("a server by its id", "srv", 200, `"value":21.6`) // the fee and 2 vCPUs
	server("a server that is not there", "gone", 200, `"value":7.2`)
	set("cloudResource", "srv", pgdoc.M{"region": 5})
	server("a server that cannot be read", "srv", 500, `"errors"`)
	// A plan the profile names is read by its id, not in the list of the public ones.
	set("billingProfile", "bp1", pgdoc.M{"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"own"}}})
	mustInsert(t, r.db, "pricePlan", pgdoc.M{"_id": "own", "accessMode": "SCOPED", "enabled": true, "name": 5})
	expect("the profile's own plan", 500, `"errors"`, `"errors"`)
}

// Charge a full 720 hours. The second location adds a region fee and a provider fee to the same two CPUs.
func TestPricePreviewDetailAndBillByLocation(t *testing.T) {
	for _, site := range []string{"one location", "two locations"} {
		t.Run(site, func(t *testing.T) {
			r := newQuotaRig(t, nil)
			ctx, db := context.Background(), r.db
			mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp1", "status": billing.StatusActive, "currency": "USD",
				"pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
			mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "plan", Enabled: true, AccessMode: pricing.AccessPublic})
			for _, rule := range []struct{ id, value, price, rate string }{
				{"base", "", "vcpus", "0.01"}, {"region", "r2", "existence", "0.01"}, {"service_id", "pve2", "existence", "0.02"},
			} {
				row := pgdoc.M{"_id": rule.id, "pricePlanId": "plan", "timeUnit": "hour", "resourceType": "instance",
					"prices": []pgdoc.M{{"attributeName": rule.price, "tiers": []pgdoc.M{{"value": rule.rate}}}}}
				if rule.id == "base" { // written for VMs only: the preview has to say that it rates one
					row["filters"] = []pgdoc.M{{"attributeName": "is_bareMetal", "operator": "eq", "value": "false"}}
				}
				if rule.value != "" {
					row["filters"] = []pgdoc.M{{"attributeName": rule.id, "operator": "eq", "value": rule.value}}
				}
				mustInsert(t, db, "pricePlanRule", row)
			}
			type server struct{ vm, service, region, number, price string }
			servers := []server{{"vm-pve", "pve", "r1", "101", "14.4"}}
			if site == "two locations" {
				mustInsert(t, db, "externalService", proxmoxRow("pve2", "r2"))
				// Older bindings have no region. Use the provider's, not the request's r1 header.
				if _, err := project.NewRepo(db).AppendBinding(ctx, "p1", pgdoc.M{"serviceId": "pve2", "provider": "proxmox"}, nil); err != nil {
					t.Fatal(err)
				}
				servers = append(servers, server{"vm-pve2", "pve2", "r2", "101", "36"},
					server{"vm-legacy", "pve2", "", "102", "28.8"}) // no region fee on the saved row
			}
			for _, s := range servers {
				mustInsert(t, db, "cloudResource", pgdoc.M{"_id": s.vm, "projectId": "p1", "serviceId": s.service, "region": s.region,
					"type": cloud.TypeServer, "externalId": s.number, "createdAt": oct(1, 0, 0),
					"data": pgdoc.M{"server": pgdoc.M{"status": "ACTIVE", "flavor": pgdoc.M{"vcpus": 2, "ram": 2048, "disk": 20}}}})
			}
			driver := billingjob.New(billingjob.Deps{
				DB: db, Billing: billing.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")),
				Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Pricing: pricing.NewRepo(db), Engine: pricing.NewEngine(pricing.SystemClock()),
				Cloud: cloud.NewRepo(db), Registry: map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(metrics.NewRepo(db))},
			})
			if err := driver.Charge(ctx, pricing.TimeUnitHour, oct(31, 0, 0)); err != nil {
				t.Fatal(err)
			}
			bills := billsOf(t, db, "bp1")
			if len(bills) != 1 {
				t.Fatalf("got %d bills, want one", len(bills))
			}
			if got := len(bills[0].Items); got != len(servers) {
				t.Fatalf("got %d bill items, want one per server", got)
			}
			charged := map[string]string{}
			for _, item := range bills[0].Items {
				charged[item.ResourceID] = item.NetAmount.String()
			}
			for _, s := range servers {
				if charged[s.vm] != s.price {
					t.Fatalf("%s: charged %v, want %s", s.vm, charged, s.price)
				}
				check := func(method, path, body string) {
					t.Helper()
					code, data := r.call(method, path, body)
					if code != 200 || !strings.Contains(data, `"type":"month","value":`+charged[s.vm]+`}`) {
						t.Errorf("%s %s: %d %s, want billed %s", s.vm, path, code, data, charged[s.vm])
					}
				}
				path := "/pricing/p1/service/" + s.service
				if s.region != "" { // a new server gets today's region
					check("POST", path+"/types", `{"billingResources":[{"resourceType":"instance","values":{"vcpus":2}}]}`)
					check("POST", path, `{"resourceType":"instance","values":{"vcpus":2,"region":"r1","service_id":"pve"}}`)
				}
				saved := `{"resourceType":"instance","resourceId":"` + s.vm + `","values":{"region":"r2","service_id":"pve2"}}`
				check("POST", path, saved)
				check("POST", path+"/types", `{"billingResources":[`+saved+`]}`)
				check("GET", "/project/p1/cloud/"+s.vm, "")
				if s.service == "pve2" {
					if code, data := r.call("POST", "/pricing/p1/service/pve", saved); code != 409 {
						t.Errorf("%s on the wrong provider: %d %s, want 409", s.vm, code, data)
					}
				}
			}
			if code, data := r.call("POST", "/pricing/p1/service/other", `{"resourceType":"instance"}`); code != 400 {
				t.Errorf("unattached provider: %d %s, want 400", code, data)
			}
		})
	}
}
