//go:build integration

package project

import (
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A new function goes to the project's one place for functions without being told, a second place makes the request name
// it, and the list can be of one location.
func TestFunctionLocations(t *testing.T) {
	e := newFnEnv(t)
	base := "/project/p/functions"
	want := func(what string, status int, part string) func(int, string) {
		return func(code int, body string) {
			t.Helper()
			if code != status || !strings.Contains(body, part) {
				t.Fatalf("%s: %d %s, want %d with %q", what, code, body, status, part)
			}
		}
	}
	provider := func(id string, functions bool) {
		t.Helper()
		block := fnBlock()
		block["enabled"] = functions
		if err := e.db.C("externalService").Upsert(e.ctx, id, &externalservice.ExternalService{ID: id, Type: "CLOUD", Status: externalservice.StatusPublic,
			Config: map[string]any{"provider": "sandbox", "region": id, "sandbox": map[string]any{"domain": "fn2.example", "proxmoxServiceId": "pve2", "functions": block}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"pve", "pve2"} {
		if err := e.db.C("externalService").Upsert(e.ctx, id, &externalservice.ExternalService{ID: id, Type: "CLOUD", Status: externalservice.StatusPublic, Config: map[string]any{"provider": "proxmox"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.db.C("externalService").SetByID(e.ctx, "svc", pgdoc.M{"config.sandbox.proxmoxServiceId": "pve"}, nil); err != nil {
		t.Fatal(err)
	}
	provider("svc2", false)
	var on []any
	for _, id := range []string{"pve", "pve2", "svc", "svc2"} {
		on = append(on, map[string]any{"serviceId": id})
	}
	e.project(pgdoc.M{"services": on})

	// Sandboxes in two places and functions in one: nothing to name, and a service of another kind changes nothing.
	want("one place", 200, `"serviceId":"svc"`)(e.raw("owner-p", "POST", base, `{"name":"one","image":"nginx:1"}`))
	want("one place, with the Proxmox service", 200, `"serviceId":"svc"`)(e.raw("owner-p", "POST", base+"?serviceId=pve2", `{"name":"two","image":"nginx:1"}`))
	want("a place without functions", 403, "not offered here")(e.raw("owner-p", "POST", base+"?serviceId=svc2", `{"name":"no","image":"nginx:1"}`))

	provider("svc2", true)
	want("two places", 400, "svc, svc2")(e.raw("owner-p", "POST", base, `{"name":"three","image":"nginx:1"}`))
	want("a place that is not the project's", 400, "not attached")(e.raw("owner-p", "POST", base+"?serviceId=other", `{"name":"three","image":"nginx:1"}`))
	want("the second", 200, `"serviceId":"svc2"`)(e.raw("owner-p", "POST", base+"?serviceId=svc2", `{"name":"three","image":"nginx:1"}`))
	// The first is switched off: a request that names none does not go to the second instead.
	e.provider(externalservice.StatusDisabled, fnBlock())
	want("two places, one switched off", 400, "svc, svc2")(e.raw("owner-p", "POST", base, `{"name":"four","image":"nginx:1"}`))
	e.provider(externalservice.StatusPublic, fnBlock())
	if _, err := e.db.C("externalService").SetByID(e.ctx, "svc", pgdoc.M{"config.sandbox.proxmoxServiceId": "pve"}, nil); err != nil {
		t.Fatal(err)
	}

	for query, names := range map[string]string{"": "one three two", "?location=pve": "one two", "?location=pve2": "three"} {
		code, body := e.raw("owner-p", "GET", base+query, "")
		var got []string
		for _, n := range []string{"one", "three", "two"} {
			if strings.Contains(body, `"name":"`+n+`"`) {
				got = append(got, n)
			}
		}
		if code != 200 || strings.Join(got, " ") != names {
			t.Errorf("list%s: %d %v, want %s", query, code, got, names)
		}
	}
	want("a list of no location", 400, "location")(e.raw("owner-p", "GET", base+"?location=elsewhere", ""))
}
