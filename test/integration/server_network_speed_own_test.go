//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const ownSpeeds = "server_network_speeds"

func newSpeedAdmin(s *restoredSite) *chi.Mux {
	es := externalservice.NewService(externalservice.NewRepo(s.db), textcrypt.New("test-key"))
	h := admin.NewHandler(admin.NewRepo(s.db), nil, nil, nil, nil, nil, cloud.NewRepo(s.db), nil,
		audit.NewService(audit.NewRepo(s.db), slog.Default()), es, "r", operatorRealm, operatorClient)
	ps := *s.ps
	ps.FirewallLock = lock.New(s.db).HoldWork
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return &ps, nil })
	h.SetPVEFlavors(pveflavor.New(s.db))
	h.SetServerRebuilding(func(ctx context.Context, serviceID, vmid string) (bool, error) {
		return s.db.C("pveServerRebuild").Exists(ctx, pgdoc.M{"serviceId": serviceID, "externalId": vmid})
	})
	r := chi.NewRouter()
	h.Routes(r)
	return r
}

func speedActor(sub string) *httpx.RequestContext {
	return &httpx.RequestContext{Sub: sub, Issuer: operatorRealm, Azp: operatorClient}
}

func speedRow(t *testing.T, s *restoredSite, id string) *cloud.CloudResource {
	t.Helper()
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(t.Context(), "s", id)
	if err != nil || row == nil {
		t.Fatalf("server %s: %v %v", id, row, err)
	}
	return row
}

func speedPath(rowID string) string { return "/admin/cloud-resource/" + rowID + "/network-speed" }

func putSpeed(t *testing.T, h http.Handler, rowID, body string, code int) string {
	t.Helper()
	w := doAdmin(h, speedActor("operator"), http.MethodPut, speedPath(rowID), body)
	if w.Code != code {
		t.Fatalf("PUT %s: got %d %s, want %d", body, w.Code, w.Body, code)
	}
	return w.Body.String()
}

func speedRecord(t *testing.T, s *restoredSite, providerAndID string) pgdoc.M {
	t.Helper()
	var doc pgdoc.M
	if _, err := s.db.C(ownSpeeds).Get(t.Context(), providerAndID, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func speedFlavor(t *testing.T, s *restoredSite, slug string, mbps int) {
	t.Helper()
	if err := pveflavor.New(s.db).Save(t.Context(), &pveflavor.Flavor{Slug: slug, VCPUs: 2, RAMMb: 1024, DiskGb: 8, Active: true, NetworkMbps: &mbps}); err != nil {
		t.Fatal(err)
	}
}

func rateOn(card string) string {
	_, rate, _ := strings.Cut(card, ",rate=")
	rate, _, _ = strings.Cut(rate, ",")
	return rate
}

func TestOwnNetworkSpeedOperator(t *testing.T) {
	s := newRestoredSite(t)
	h := newSpeedAdmin(s)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "operator", "role": "SUPER_ADMIN"})
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "reader", "role": "SPEED_READER"})
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "SPEED_READER", "permissions": []string{"admin:cloud_resource:read"}})
	speedFlavor(t, s, "fast", 100)
	speedFlavor(t, s, "larger", 500)
	s.f.mu.Lock()
	s.f.vms[101].tags += ";fl-fast"
	s.f.mu.Unlock()
	s.sync()
	row := speedRow(t, s, "101")
	s.attach("p1", 101)
	path := speedPath(row.ID)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		anon := httptest.NewRecorder()
		auth.New(slog.Default()).Enforce(h).ServeHTTP(anon, httptest.NewRequest(method, path, nil))
		if anon.Code != 401 {
			t.Fatalf("anonymous %s: %d", method, anon.Code)
		}
		customer := &httpx.RequestContext{Sub: "owner-sub", Issuer: "customer", Azp: "console"}
		if w := doAdmin(h, customer, method, path, `{"mbps":999}`); w.Code != 403 {
			t.Fatalf("customer %s: %d", method, w.Code)
		}
	}
	if w := doAdmin(h, speedActor("reader"), http.MethodPut, path, `{"mbps":999}`); w.Code != 403 {
		t.Fatal(w.Code, w.Body)
	}
	// GET works even while the node cannot read the config.
	s.f.mu.Lock()
	s.f.unreadable = 101
	s.f.mu.Unlock()
	if w := doAdmin(h, speedActor("reader"), http.MethodGet, path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"appliedMbps":100`) {
		t.Fatal(w.Code, w.Body)
	}
	s.f.mu.Lock()
	s.f.unreadable = 0
	s.f.mu.Unlock()

	want := func(mode string, mbps int, rate, body string, recorded bool) {
		t.Helper()
		var env httpx.Response[project.ServerNetworkSpeed]
		if err := json.Unmarshal([]byte(body), &env); err != nil || env.Data == nil {
			t.Fatal(body, err)
		}
		v := env.Data
		if v.Mode != mode || v.Mbps == nil || *v.Mbps != mbps || !v.Applied || v.AppliedMbps == nil || *v.AppliedMbps != mbps ||
			recorded != (v.By == "operator" && v.At != nil) {
			t.Fatal(body)
		}
		for _, nic := range []string{"net0", "net1"} {
			if got := rateOn(s.f.config(101, nic)); got != rate {
				t.Fatalf("%s: rate %q, want %q", nic, got, rate)
			}
		}
		doc := speedRecord(t, s, "s/101")
		if recorded && (doc["mbps"] != float64(mbps) || doc["projectId"] != "p1" || doc["vmUuid"] != row.Data["pveUUID"]) || !recorded && doc != nil {
			t.Fatal(doc)
		}
		row := speedRow(t, s, "101")
		customer := row.Data["server"].(map[string]any)["networkMbps"]
		if row.Data["pveNetworkSpeed"] != fmt.Sprint(mbps) || mbps > 0 && customer != float64(mbps) || mbps == 0 && customer != nil {
			t.Fatal(row.Data)
		}
	}
	want("own", 200, "23.841858", putSpeed(t, h, row.ID, `{"mbps":200}`, 200), true)
	putSpeed(t, h, row.ID, `{"mbps":200}`, 200) // no audit or Proxmox write on a repeat
	counts, err := project.NetworkSpeedServers(t.Context(), s.db, map[string]int{"fast": 100})
	if err != nil || counts["fast"] != (project.NetworkServers{Total: 1, Own: 1}) {
		t.Fatal(counts, err)
	}
	if code, body := s.do("POST", "p1", "/cloud/"+row.ID+"/action", `{"action":"RESIZE","data":{"flavorId":"larger"}}`); code != 200 {
		t.Fatal(code, body)
	}
	want("own", 200, "23.841858", doAdmin(h, speedActor("reader"), http.MethodGet, path, "").Body.String(), true)
	if code, body := s.do("GET", "p1", "/cloud/"+row.ID, ""); code != 200 || !strings.Contains(body, `"networkMbps":200`) ||
		strings.Contains(body, `"mode":"own"`) || strings.Contains(body, `"by":"operator"`) {
		t.Fatal(code, body)
	}
	if code, body := s.do("GET", "p2", "/cloud/"+row.ID, ""); code != http.StatusNotFound {
		t.Fatal("other project", code, body)
	}
	mustInsert(t, s.db, "users", pgdoc.M{"sub": "foreign-owner", "email": "foreign@example.invalid"})
	mustInsert(t, s.db, "organization", pgdoc.M{"_id": "o2", "name": "Other"})
	mustInsert(t, s.db, "organization_members", pgdoc.M{"organizationId": "o2", "sub": "foreign-owner", "roles": []string{"OWNER"}})
	customer := chi.NewRouter()
	s.h.Routes(customer)
	req := httptest.NewRequest(http.MethodGet, "/project/p1/cloud/"+row.ID, nil)
	denied := httptest.NewRecorder()
	customer.ServeHTTP(denied, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "foreign-owner"})))
	if (denied.Code != http.StatusForbidden && denied.Code != http.StatusNotFound) || strings.Contains(denied.Body.String(), `"networkMbps"`) {
		t.Fatal("other organization", denied.Code, denied.Body)
	}
	if _, err := s.db.C("project").SetByID(t.Context(), "p1", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	starts := s.f.wrote("POST /nodes/n1/qemu/101/status/start")
	want("unlimited", 0, "", putSpeed(t, h, row.ID, `{"mbps":0}`, 200), true)
	want("flavor", 500, "59.604645", putSpeed(t, h, row.ID, `{"mbps":null}`, 200), false)
	if s.f.wrote("POST /nodes/n1/qemu/101/status/start") != starts {
		t.Fatal("network speed change started a suspended server")
	}
	filter := audit.Filter{Action: "UPDATE_NETWORK_SPEED"}
	events := auditRows(t, s.db, filter, 3)
	for _, ev := range events {
		if ev.Actor == nil || ev.Actor.ID != "operator" || ev.ResourceType != "CLOUD_RESOURCE" || ev.ResourceID != row.ID || len(ev.Changes) != 2 {
			t.Fatal(ev)
		}
	}
	var found bool
	for _, ev := range events {
		changes := map[string]audit.PropertyChange{}
		for _, change := range ev.Changes {
			changes[change.Field] = change
		}
		if changes["mode"].OldValue == "flavor" && changes["mode"].NewValue == "own" &&
			fmt.Sprint(changes["mbps"].OldValue) == "100" && fmt.Sprint(changes["mbps"].NewValue) == "200" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing audit change from flavor 100 to own 200", events)
	}
}

func TestOwnNetworkSpeedDeferredAndInherited(t *testing.T) {
	s := newRestoredSite(t)
	h := newSpeedAdmin(s)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "operator", "role": "SUPER_ADMIN"})
	row := speedRow(t, s, "101")
	prefix := "POST /nodes/n1/qemu/101/config"
	s.f.mu.Lock()
	s.f.cfg[101]["net0"] += ",rate=7"
	s.f.mu.Unlock()
	before := s.f.wrote(prefix)
	for range 2 {
		putSpeed(t, h, row.ID, `{"mbps":null}`, 200)
	}
	if s.f.wrote(prefix) != before || rateOn(s.f.config(101, "net0")) != "7" || speedRecord(t, s, "s/101") != nil {
		t.Fatal("inherit without a policy changed a manual rate")
	}
	s.f.mu.Lock()
	s.f.vms[101].lock = "backup"
	s.f.mu.Unlock()
	if body := putSpeed(t, h, row.ID, `{"mbps":200}`, 200); !strings.Contains(body, `"applied":false`) ||
		speedRecord(t, s, "s/101")["mbps"] != float64(200) || speedRow(t, s, "101").Data["pveNetworkSpeed"] != nil {
		t.Fatal(body)
	}
	putSpeed(t, h, row.ID, `{"mbps":null}`, 409)
	if speedRecord(t, s, "s/101") == nil || s.f.wrote(prefix) != before {
		t.Fatal("locked VM lost its record or took a change")
	}
	s.f.mu.Lock()
	s.f.vms[101].lock = ""
	s.f.mu.Unlock()
	s.sync()
	if rateOn(s.f.config(101, "net0")) != "23.841858" {
		t.Fatal("sync did not apply override", s.f.config(101, "net0"))
	}

	exec := func(sql string) {
		t.Helper()
		if _, err := s.db.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE FUNCTION reject_speed_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'unavailable'; END $$;
		CREATE TRIGGER reject_speed_delete BEFORE DELETE ON server_network_speeds FOR EACH ROW EXECUTE FUNCTION reject_speed_delete()`)
	putSpeed(t, h, row.ID, `{"mbps":null}`, 500)
	if rateOn(s.f.config(101, "net0")) != "" || speedRecord(t, s, "s/101") == nil {
		t.Fatal("inherit did not apply before attempting to remove the record")
	}
	s.sync()
	if rateOn(s.f.config(101, "net0")) != "23.841858" {
		t.Fatal("sync did not repair the interrupted inherit")
	}
	exec(`DROP TRIGGER reject_speed_delete ON server_network_speeds`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.f.mu.Lock()
	s.f.beforeConfigWrite = func(int, map[string]string) { cancel() }
	s.f.mu.Unlock()
	req := httptest.NewRequestWithContext(httpx.WithRC(ctx, speedActor("operator")), http.MethodPut, speedPath(row.ID), strings.NewReader(`{"mbps":null}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	data := speedRow(t, s, "101").Data
	if w.Code != 200 || ctx.Err() == nil || speedRecord(t, s, "s/101") != nil || rateOn(s.f.config(101, "net0")) != "" ||
		data["pveNetworkSpeed"] != nil || data["server"].(map[string]any)["networkMbps"] != nil {
		t.Fatal(w.Code, w.Body, data)
	}
}

func TestOwnNetworkSpeedRejectsUnverifiedServers(t *testing.T) {
	s := newRestoredSite(t)
	h := newSpeedAdmin(s)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "operator", "role": "SUPER_ADMIN"})
	row := speedRow(t, s, "101")
	prefix := "POST /nodes/n1/qemu/101/config"
	before := s.f.wrote(prefix)
	for _, body := range []string{`{}`, `{"mbps":"5"}`, `{"mbps":1.5}`, `{"mbps":-1}`, `{"mbps":100001}`, `{"mbps":1}[]`} {
		putSpeed(t, h, row.ID, body, 400)
	}
	putSpeed(t, h, "missing", `{"mbps":200}`, 404)
	mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": "volume", "type": cloud.TypeVolume, "serviceId": "s"})
	mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": "build", "type": cloud.TypeServer, "serviceId": "s", "externalId": cloud.BuildNamePrefix + "1"})
	mustInsert(t, s.db, "cloudResource", pgdoc.M{"_id": "no-uuid", "type": cloud.TypeServer, "serviceId": "s", "externalId": "999"})
	putSpeed(t, h, "volume", `{"mbps":200}`, 404)
	putSpeed(t, h, "build", `{"mbps":200}`, 409)
	putSpeed(t, h, "no-uuid", `{"mbps":200}`, 409)
	mustInsert(t, s.db, "pveServerRebuild", pgdoc.M{"_id": "rebuild", "serviceId": "s", "externalId": "101"})
	putSpeed(t, h, row.ID, `{"mbps":200}`, 409)
	if _, err := s.db.C("pveServerRebuild").DeleteByID(t.Context(), "rebuild"); err != nil {
		t.Fatal(err)
	}
	// Teardown can still leave a readable VM; an override must not outlive the project.
	for _, status := range []string{project.StatusDeleteInProgress, project.StatusDeleted, project.StatusEnabled} {
		if _, err := s.db.C("project").SetByID(t.Context(), "p1", pgdoc.M{"status": status}, nil); err != nil {
			t.Fatal(err)
		}
		if status != project.StatusEnabled {
			putSpeed(t, h, row.ID, `{"mbps":200}`, 409)
		}
	}
	for _, tc := range []struct {
		tags, uuid string
		unreadable int
	}{
		{tags: "proxcloud;pc-k8s-example"}, {tags: "proxcloud;pc-lb-example"}, {uuid: "uuid=22222222-2222-4222-8222-000000000101"}, {unreadable: 101},
	} {
		s.f.mu.Lock()
		s.f.vms[101].tags, s.f.cfg[101]["smbios1"], s.f.unreadable = tc.tags, tc.uuid, tc.unreadable
		if tc.uuid == "" {
			delete(s.f.cfg[101], "smbios1")
		}
		s.f.mu.Unlock()
		putSpeed(t, h, row.ID, `{"mbps":200}`, 409)
	}
	if s.f.wrote(prefix) != before || speedRecord(t, s, "s/101") != nil {
		t.Fatal("refused changes wrote a record or card")
	}

	// A replacement after preflight, at the first write, must refuse the old digest. Its UUID and another
	// project's identity never pick up the old record even though it has the same VMID.
	s.f.mu.Lock()
	s.f.unreadable, s.f.vms[101].tags = 0, "proxcloud"
	s.f.beforeConfigWrite = func(_ int, cfg map[string]string) { cfg["smbios1"] = "uuid=22222222-2222-4222-8222-000000000101" }
	s.f.mu.Unlock()
	if body := putSpeed(t, h, row.ID, `{"mbps":200}`, 200); !strings.Contains(body, `"applied":false`) || rateOn(s.f.config(101, "net0")) != "" {
		t.Fatal(body, s.f.config(101, "net0"))
	}
	lookup, err := s.ps.NetworkSpeeds(t.Context())
	old, _ := row.Data["pveUUID"].(string)
	if err != nil || lookup == nil || lookup("p1", 101, "22222222-2222-4222-8222-000000000101", "") != nil || lookup("p2", 101, old, "") != nil || lookup("p1", 101, "", "") != nil {
		t.Fatal("override used without matching identity", err)
	}
	s.sync()
	if speedRecord(t, s, "s/101") != nil || rateOn(s.f.config(101, "net0")) != "" {
		t.Fatal("replacement inherited the old record")
	}
}

func TestOwnNetworkSpeedSharesServerAdmission(t *testing.T) {
	s := newRestoredSite(t)
	if err := s.h.SetServerJobs(t.Context(), durablejobs.New(s.db), s.db); err != nil {
		t.Fatal(err)
	}
	a, b := newSpeedAdmin(s), newSpeedAdmin(s)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "operator", "role": "SUPER_ADMIN"})
	row := speedRow(t, s, "101")
	pair := func(a, b func()) {
		var wg sync.WaitGroup
		wg.Go(a)
		wg.Go(b)
		wg.Wait()
	}
	write := func(h http.Handler, body string) func() {
		return func() {
			if w := doAdmin(h, speedActor("operator"), http.MethodPut, speedPath(row.ID), body); w.Code != 200 {
				t.Errorf("%s: %d %s", body, w.Code, w.Body)
			}
		}
	}
	assertRates := func(rate string) {
		t.Helper()
		for _, nic := range []string{"net0", "net1"} {
			if got := s.f.config(101, nic); got == "" || rateOn(got) != rate {
				t.Fatalf("%s = %q, want rate %q", nic, got, rate)
			}
		}
	}
	putSpeed(t, a, row.ID, `{"mbps":200}`, 200)
	pair(func() {
		if code, body := s.do("POST", "p1", "/cloud/"+row.ID+"/action", `{"action":"ATTACH_PUBLIC_NETWORK","data":{"networkId":"vmbr1"}}`); code != 200 {
			t.Errorf("attach: %d %s", code, body)
		}
	}, write(b, `{"mbps":null}`))
	assertRates("")
	speedFlavor(t, s, "small", 100)
	resize := func() {
		if code, body := s.do("POST", "p1", "/cloud/"+row.ID+"/action", `{"action":"RESIZE","data":{"flavorId":"small"}}`); code != 200 {
			t.Errorf("resize: %d %s", code, body)
		}
	}
	pair(resize, write(a, `{"mbps":200}`))
	assertRates("23.841858")
	pair(resize, write(b, `{"mbps":null}`))
	assertRates("11.920929")
	pair(write(a, `{"mbps":200}`), write(b, `{"mbps":400}`))
	rates := map[any]string{float64(200): "23.841858", float64(400): "47.683716"}
	rate, ok := rates[speedRecord(t, s, "s/101")["mbps"]]
	if !ok {
		t.Fatal("missing last override")
	}
	assertRates(rate)
}

func TestOwnNetworkSpeedCleanupProof(t *testing.T) {
	s := newRestoredSite(t)
	uuid := func(id int) string { return fmt.Sprintf("11111111-1111-4111-8111-%012d", id) }
	seed := func(service, project string, id int, vmUUID string) string {
		t.Helper()
		key := fmt.Sprintf("%s/%d", service, id)
		mustInsert(t, s.db, ownSpeeds, pgdoc.M{"_id": key, "serviceId": service, "projectId": project,
			"serverId": fmt.Sprint(id), "vmUuid": vmUUID, "mbps": 200, "by": "operator", "at": time.Now().UTC()})
		return key
	}
	free := seed("s", "p1", 901, uuid(901))
	replaced := seed("s", "p1", 900, uuid(666))
	// Same UUID outside the original project pool is not proof of deletion.
	moved := seed("s", "p1", 102, uuid(102))
	other := seed("s", "p2", 902, uuid(902))
	if _, err := s.db.C("project").SetByID(t.Context(), "p2", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	s.sync()
	for _, key := range []string{free, replaced} {
		if speedRecord(t, s, key) != nil {
			t.Fatalf("obsolete override %s was kept", key)
		}
	}
	for _, key := range []string{moved, other} {
		if speedRecord(t, s, key) == nil {
			t.Fatalf("override %s was removed without proof", key)
		}
	}
	unreadable := seed("s", "p1", 900, uuid(666))
	s.f.mu.Lock()
	s.f.unreadable = 900
	s.f.mu.Unlock()
	s.sync()
	if speedRecord(t, s, unreadable) == nil {
		t.Fatal("unreadable VM lost its record")
	}
}
