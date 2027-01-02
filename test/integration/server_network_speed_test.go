//go:build integration

package integration

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestFlavorNetworkSpeed(t *testing.T) {
	ctx := t.Context()
	s := newRestoredSite(t)
	db := s.db
	flavors := pveflavor.New(db)
	read := project.NetworkSpeeds(db, flavors, "s")
	mustInsert(t, db, "flavor", pgdoc.M{"_id": "old", "slug": "old", "active": true, "vcpus": 1, "ramMb": 512})
	if old, err := flavors.Get(ctx, "old"); err != nil || old == nil || old.NetworkMbps != nil {
		t.Fatal(old, err)
	}
	if lookup, err := read(ctx); err != nil || lookup != nil {
		t.Fatalf("unmanaged catalog: lookup=%t, %v", lookup != nil, err)
	}
	if err := flavors.Delete(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if found, err := db.C("flavor").Exists(ctx, pgdoc.M{"_id": "old"}); err != nil || found {
		t.Fatal("unmanaged flavor left behind", err)
	}

	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "", "")
	h.SetPVEFlavors(flavors)
	router := chi.NewRouter()
	h.Routes(router)
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "reader", "role": "SUPPORT"})
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "writer", "role": "SUPER_ADMIN"})
	const catalog, item = "/admin/flavors", "/admin/flavors/fast"
	const base = `{"slug":"fast","vcpus":1,"ramMb":512,"active":true`
	call := func(method, path, body string, status int) string {
		t.Helper()
		w := doAdmin(router, &httpx.RequestContext{Sub: "writer"}, method, path, body)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if w := doAdmin(router, &httpx.RequestContext{Sub: "reader"}, "PUT", item, base+`,"networkMbps":100}`); w.Code != 403 {
		t.Fatalf("read-only PUT: %d %s", w.Code, w.Body)
	}
	for _, invalid := range []string{"-1", "100001", "1.5"} {
		call("PUT", item, base+`,"networkMbps":`+invalid+`}`, 400)
	}
	call("POST", catalog, base+`,"networkMbps":100,"deletedAt":"ignored"}`, 200)
	// A second flavor with the slug is refused and changes nothing of the first.
	if got := call("POST", catalog, `{"slug":"fast","vcpus":7,"ramMb":1024,"active":true}`, 409); !strings.Contains(got, "exists already") {
		t.Fatal(got)
	}
	if f, err := flavors.Get(ctx, "fast"); err != nil || f == nil || f.VCPUs != 1 || f.NetworkMbps == nil || *f.NetworkMbps != 100 {
		t.Fatal("a refused create changed the flavor", f, err)
	}
	for _, suffix := range []string{`}`, `,"networkMbps":null}`} {
		if got := call("PUT", item, base+suffix, 200); !strings.Contains(got, `"networkMbps":100`) || strings.Contains(got, "deletedAt") {
			t.Fatal(got)
		}
	}
	const action = `{"type":"SERVER","action":"LIST_FLAVORS"}`
	customer := func() string {
		t.Helper()
		code, body := s.do("POST", "p1", "/cloud/action", action)
		if code != http.StatusOK {
			t.Fatal(code, body)
		}
		return body
	}
	mustInsert(t, db, "project", pgdoc.M{"_id": "other", "name": "other", "status": project.StatusEnabled, "organizationId": "other", "services": []any{pgdoc.M{"serviceId": "s"}}})
	if code, body := s.do("POST", "other", "/cloud/action", action); code != 404 || strings.Contains(body, "networkMbps") {
		t.Fatal("another project", code, body)
	}
	const categories = "/admin/flavor-categories/flavors"
	for _, got := range []string{customer(), call("GET", catalog, "", 200), call("GET", categories, "", 200)} {
		if !strings.Contains(got, `"networkMbps":100`) {
			t.Fatal("missing speed", got)
		}
	}

	// Delete between selection and the hardware write. The tag must still resolve.
	call("DELETE", item, "", 202)
	if f, err := flavors.Get(ctx, "fast"); err != nil || f != nil {
		t.Fatal(f, err)
	}
	for _, got := range []string{customer(), call("GET", catalog, "", 200), call("GET", categories, "", 200)} {
		if strings.Contains(got, "fast") {
			t.Fatal("deleted flavor visible", got)
		}
	}
	var deleted pveflavor.Flavor
	if found, err := db.C("flavor").Get(ctx, "fast", &deleted); err != nil || !found || deleted.DeletedAt == nil || deleted.Active {
		t.Fatal(deleted, err)
	}
	lookup, err := read(ctx)
	if err != nil || lookup == nil {
		t.Fatal("lost speed", err)
	}
	if speed := lookup("p1", 101, "", "proxcloud;fl-fast"); speed == nil || *speed != 100 || lookup("p1", 101, "", "fl-old") != nil {
		t.Fatal("wrong speed for deleted flavor", speed)
	}
	before := s.f.config(101, "net0")
	s.f.mu.Lock()
	s.f.vms[101].tags = "proxcloud;fl-fast"
	s.f.mu.Unlock()
	s.attach("p1", 101)
	if nic := s.f.config(101, "net1"); !strings.HasSuffix(nic, ",bridge=vmbr1,firewall=1,rate=11.920929") || s.f.config(101, "net0") != before {
		t.Fatal("attached card", nic)
	}
	row, err := cloud.NewRepo(db).FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil || row.Data["pveNetworkSpeed"] != "mixed" || row.Data["server"].(map[string]any)["networkMbps"] != nil {
		t.Fatal("different private and public rates", row, err)
	}
	// A form opened before the delete does not bring the flavor back, whatever it sends.
	for _, speed := range []string{``, `,"networkMbps":null`, `,"networkMbps":200`} {
		call("PUT", item, base+`,"name":"stale"`+speed+`}`, 404)
	}
	if speeds, err := flavors.Speeds(ctx); err != nil || speeds["fast"] != 100 {
		t.Fatal("a stale edit changed a deleted flavor", speeds, err)
	}
	if f, err := flavors.Get(ctx, "fast"); err != nil || f != nil {
		t.Fatal("a stale edit brought the flavor back", f, err)
	}
	if got := call("POST", catalog, base+`}`, 200); !strings.Contains(got, `"networkMbps":0`) {
		t.Fatal("recreated slug", got)
	}
	call("PUT", item, base+`,"networkMbps":100000}`, 200)
	code, body := s.do("POST", "p1", "/cloud/"+row.ID+"/action", `{"action":"RESIZE","data":{"flavorId":"fast","networkMbps":1}}`)
	if code != 200 || !strings.Contains(body, `"networkMbps":100000`) || s.f.config(101, "net0") != before+",rate=11920.928955" {
		t.Fatal("resize must use the flavor, not customer input", code, body)
	}
	call("PUT", item, base+`,"networkMbps":0}`, 200)
	if got := call("PUT", item, base+`}`, 200); !strings.Contains(got, `"networkMbps":0`) || strings.Contains(customer(), "networkMbps") || strings.Contains(call("GET", categories, "", 200), "networkMbps") {
		t.Fatal("unlimited flavor", got)
	}
	call("DELETE", item, "", 202)
	if speeds, err := flavors.Speeds(ctx); err != nil || len(speeds) != 1 || speeds["fast"] != 0 {
		t.Fatal(speeds, err)
	}
}

func TestConcurrentFlavorNetworkSpeed(t *testing.T) {
	db := freshPG(t)
	ctx := t.Context()
	repo := pveflavor.New(db)
	var wg sync.WaitGroup
	for _, n := range []*int{new(1000), nil} {
		wg.Go(func() {
			if err := repo.Save(ctx, &pveflavor.Flavor{Slug: "small", VCPUs: 1, RAMMb: 512, NetworkMbps: n}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if speeds, err := repo.Speeds(ctx); err != nil || speeds["small"] != 1000 {
		t.Fatal("concurrent save lost the limit", speeds, err)
	}
}

// The servers of a flavor follow its speed with the full sync alone, and the operator's list says how many still have to.
func TestServersFollowTheirFlavorsSpeed(t *testing.T) {
	ctx := t.Context()
	s := newRestoredSite(t)
	flavors := pveflavor.New(s.db)
	save := func(slug string, mbps *int) {
		t.Helper()
		if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: slug, VCPUs: 1, RAMMb: 512, Active: true, NetworkMbps: mbps}); err != nil {
			t.Fatal(err)
		}
	}
	h := admin.NewHandler(admin.NewRepo(s.db), nil, nil, nil, nil, nil, cloud.NewRepo(s.db), nil, nil, nil, "", "", "")
	h.SetPVEFlavors(flavors)
	router := chi.NewRouter()
	h.Routes(router)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "reader", "role": "SUPPORT"})
	counts := func(slug, want string) {
		t.Helper()
		w := doAdmin(router, &httpx.RequestContext{Sub: "reader"}, "GET", "/admin/flavors", "")
		for row := range strings.SplitSeq(w.Body.String(), `"id":"`) {
			if strings.HasPrefix(row, slug+`"`) {
				if w.Code != 200 || strings.Contains(row, "networkServers") != (want != "") || !strings.Contains(row, want) {
					t.Fatalf("flavor %s: %d %s, want %s", slug, w.Code, row, want)
				}
				return
			}
		}
		t.Fatalf("no flavor %s: %d %s", slug, w.Code, w.Body)
	}
	const card = "virtio=BC:24:11:00:00:03,bridge=v1,firewall=1"
	add := func(id int, pool, tags, card string) { s.f.add(id, pool, tags, "net0", card, "ipconfig0", "ip=dhcp") }
	add(103, "pc-p1", "fl-s;proxcloud", card)
	add(104, "pc-p1", "fl-s;proxcloud", strings.Replace(card, ":03", ":04", 1)+",rate=7")
	add(105, "pc-p1", "fl-plain;proxcloud", strings.Replace(card, ":03", ":05", 1)+",rate=7")
	rates := func(id int) string {
		_, rate, _ := strings.Cut(s.f.config(id, "net0"), ",rate=")
		return rate
	}
	wrote := func() (n int) {
		for _, id := range []string{"103", "104", "105"} {
			n += s.f.wrote("POST /nodes/n1/qemu/" + id + "/config")
		}
		return n
	}
	save("s", nil)
	save("plain", nil)
	s.sync()
	if counts("s", ""); wrote() != 0 || rates(104) != "7" {
		t.Fatal("a flavor that was never set changed a server", s.f.writes)
	}

	save("s", new(100))
	mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": "building", "type": "SERVER", "serviceId": "s", "projectId": "p1",
		"externalId": cloud.BuildNamePrefix + "1", "data": pgdoc.M{"server": pgdoc.M{"flavor": pgdoc.M{"id": "s"}}}})
	counts("s", `"networkServers":{"total":2,"pending":2,"own":0}`)
	counts("plain", "")
	sample := func() {
		t.Helper()
		if _, err := s.job.RunPVEState(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sample()
	if counts("s", `"networkServers":{"total":2,"pending":2,"own":0}`); wrote() != 0 {
		t.Fatal("the minute pass wrote to Proxmox", s.f.writes)
	}

	lock := func(id int, by string) { s.f.mu.Lock(); s.f.vms[id].lock = by; s.f.mu.Unlock() }
	lock(105, "backup") // one locked VM holds up the whole project
	s.sync()
	if wrote() != 0 {
		t.Fatal("written from an inventory that is not proved", s.f.writes)
	}
	lock(105, "")
	// A scoped sync reads a suspended project, and one without the provider, and leaves their servers alone.
	project1 := func(set pgdoc.M) {
		t.Helper()
		if _, err := s.db.C("project").SetByID(ctx, "p1", set, nil); err != nil {
			t.Fatal(err)
		}
	}
	scoped := func() {
		t.Helper()
		if err := s.job.SyncOne(ctx, "p1", "s"); err != nil {
			t.Fatal(err)
		}
	}
	services := []any{pgdoc.M{"serviceId": "s", "provider": "proxmox", "region": "r", "pool": "pc-p1"}}
	project1(pgdoc.M{"status": project.StatusDisabled})
	scoped()
	project1(pgdoc.M{"status": project.StatusEnabled, "services": []any{}})
	scoped()
	if wrote() != 0 {
		t.Fatal("a suspended or detached project was written", s.f.writes)
	}
	project1(pgdoc.M{"services": services})
	scoped()
	if wrote() != 2 || rates(103) != "11.920929" || rates(104) != "11.920929" || rates(105) != "7" {
		t.Fatal(s.f.writes, rates(103), rates(104), rates(105))
	}
	s.sync()
	sample()
	if counts("s", `"networkServers":{"total":2,"pending":0,"own":0}`); wrote() != 2 {
		t.Fatal("a second sync wrote again", s.f.writes)
	}

	// Deleted while another operator had its form open: the late edit is refused and the servers keep their limit.
	if err := flavors.Delete(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if err := flavors.Edit(ctx, &pveflavor.Flavor{Slug: "s", Name: "stale", VCPUs: 1, RAMMb: 512, Active: true}); !errors.Is(err, pveflavor.ErrDeleted) {
		t.Fatal("edit of a deleted flavor", err)
	}
	s.sync()
	if wrote() != 2 || rates(103) != "11.920929" || rates(104) != "11.920929" {
		t.Fatal("a stale edit took the limits off", s.f.writes, rates(103), rates(104))
	}

	// The limit taken off just before the flavor is deleted still comes off, also of a server whose project was suspended.
	project1(pgdoc.M{"status": project.StatusDisabled})
	save("s", new(0))
	if err := flavors.Delete(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	s.sync()
	if wrote() != 2 {
		t.Fatal("a suspended project was written", s.f.writes)
	}
	project1(pgdoc.M{"status": project.StatusEnabled})
	s.sync()
	if s.f.config(103, "net0") != card || rates(104) != "" || rates(105) != "7" {
		t.Fatal("the rate of a deleted flavor stayed", rates(103), rates(104), rates(105))
	}
}

func TestNetworkSpeedServers(t *testing.T) {
	db := freshPG(t)
	speeds := map[string]int{"s": 100, "free": 0, "unused": 5}
	if got, err := project.NetworkSpeedServers(t.Context(), db, speeds); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	row := func(id, typ, external, flavor string, speed any) {
		data := pgdoc.M{"server": pgdoc.M{"flavor": pgdoc.M{"id": flavor}}}
		if speed != nil {
			data["pveNetworkSpeed"] = speed
		}
		mustInsert(t, db, "cloudResource", pgdoc.M{"_id": id, "type": typ, "serviceId": "x", "externalId": external, "data": data})
	}
	row("a", "SERVER", "1", "s", "100")
	row("b", "SERVER", "2", "s", "mixed")
	row("c", "SERVER", "3", "s", "none")
	row("d", "SERVER", "4", "s", nil)
	row("e", "SERVER", "5", "s", "0")
	row("f", "SERVER", cloud.BuildNamePrefix+"1", "s", nil)
	row("g", "BAREMETAL_SERVER", "6", "s", nil)
	row("h", "SERVER", "7", "free", "0")
	row("i", "SERVER", "8", "other", "100")
	got, err := project.NetworkSpeedServers(t.Context(), db, speeds)
	if err != nil || len(got) != 2 || got["s"] != (project.NetworkServers{Total: 5, Pending: 3}) || got["free"] != (project.NetworkServers{Total: 1}) {
		t.Fatal(got, err)
	}
	for _, item := range []struct{ id, vmid, uuid, projectID string }{
		{"e", "5", "u-5", "p"}, {"a", "1", "old-1", "p"}, {"b", "2", "u-2", "other"}, {"c", "3", "", "p"},
	} {
		if _, err := db.C("cloudResource").SetByID(t.Context(), item.id,
			pgdoc.M{"projectId": "p", "data.pveUUID": "u-" + item.vmid}, nil); err != nil {
			t.Fatal(err)
		}
		mustInsert(t, db, ownSpeeds, pgdoc.M{"_id": "x/" + item.vmid, "serviceId": "x", "serverId": item.vmid,
			"projectId": item.projectID, "vmUuid": item.uuid, "mbps": 0})
	}
	got, err = project.NetworkSpeedServers(t.Context(), db, speeds)
	if err != nil || got["s"] != (project.NetworkServers{Total: 5, Pending: 2, Own: 1}) {
		t.Fatal(got, err)
	}
}

// Another replica attaches a card, and the operator changes the flavor, while the sync goes round: after one more pass
// every card has the last number.
func TestNetworkSpeedMeetsAnAttachAndAFlavorChange(t *testing.T) {
	ctx := t.Context()
	s := newRestoredSite(t)
	flavors := pveflavor.New(s.db)
	save := func(mbps int) {
		if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "s", VCPUs: 1, RAMMb: 512, Active: true, NetworkMbps: &mbps}); err != nil {
			t.Error(err)
		}
	}
	save(50)
	s.f.mu.Lock()
	s.f.vms[101].tags = "fl-s;proxcloud"
	s.f.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { s.attach("p1", 101) })
	wg.Go(func() { _, _ = s.job.Run(ctx) })
	wg.Go(func() { save(100) })
	wg.Wait()
	s.sync()
	for _, nic := range []string{"net0", "net1"} {
		if got := s.f.config(101, nic); !strings.HasSuffix(got, ",rate=11.920929") {
			t.Fatalf("%s: %s", nic, got)
		}
	}
}
