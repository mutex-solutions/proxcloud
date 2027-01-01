package metal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// orderFixture is project p, its members, a network and one machine in stock, behind the customer API. The engine and
// Proxmox are fakes; the machine job, the port controller and the database are the real ones.
type orderFixture struct {
	*portFixture
	b      *bench
	router chi.Router
}

func newOrderFixture(t *testing.T) *orderFixture {
	t.Helper()
	f := &orderFixture{portFixture: newPortFixture(t), router: chi.NewRouter()}
	if err := durablejobs.New(f.db).Ensure(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		col string
		doc pgdoc.M
	}{
		{"organization", pgdoc.M{"_id": "org", "name": "org"}},
		{"roleDefinition", pgdoc.M{"_id": "r1", "organizationId": "org", "name": "VIEWER", "permissions": []string{"project:cloud_resource:read"}}},
		{"organization_members", pgdoc.M{"organizationId": "org", "sub": "owner", "roles": []string{"MEMBER"}}},
		{"organization_members", pgdoc.M{"organizationId": "org", "sub": "viewer", "roles": []string{"VIEWER"}}},
		{"project", pgdoc.M{"_id": "other", "status": project.StatusEnabled, "organizationId": "org", "memberships": []any{pgdoc.M{"sub": "owner", "role": "OWNER"}}}},
	} {
		if err := f.db.C(row.col).Ensure(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.C(row.col).InsertOne(f.ctx, row.doc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.C("project").SetByID(f.ctx, "p", pgdoc.M{"organizationId": "org", "memberships": []any{pgdoc.M{"sub": "owner", "role": "OWNER"}, pgdoc.M{"sub": "viewer", "role": "MEMBER"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("cloudResource").SetByID(f.ctx, "r1", pgdoc.M{"data": pgdoc.M{"network": pgdoc.M{"name": "private", "cidr": "10.2.3.0/24"}}}, nil); err != nil {
		t.Fatal(err)
	}
	f.b = newBench(t, f.ctx, f.db, f.s, 2)
	r := f.b.runner
	classes := []metal.Class{{Slug: "standard", Name: "Standard", VCPUs: 16, RAMMB: 65536, DiskGB: 960}}
	r.Wiring.ServiceID, r.Wiring.MTU = "pve-1", 1430
	r.Images = map[string]ironic.Image{"debian": {Source: "file:///artifacts/os-images/debian.qcow2", SHA256: strings.Repeat("a", 64), Format: "qcow2"}}
	r.Rows = metal.CloudRows{Cloud: cloud.NewRepo(f.db), Classes: classes}
	r.Customer = func(ctx context.Context, _ metal.Machine, n metal.NetworkBinding, off func(context.Context) error) (metal.CustomerPort, error) {
		return f.h.MetalRentalPort(ctx, n, off)
	}
	r.Renew = f.h.RenewMetalPort
	f.h.SetMetalRentals(project.MetalRentals{Runner: r, Classes: classes, Images: []project.MetalImage{{ID: "debian", Name: "Debian"}}, Orders: true})
	f.h.Routes(f.router)
	f.b.begin("")
	f.b.stock(f.b.drain())
	return f
}

const orderBody = `{"name":"db-1","class":"standard","image":"debian","networkId":"v1","sshPublicKey":"` + sshKey + `"}`

// call answers the data of a response, or its error message.
func (f *orderFixture) call(want int, sub, method, path, body, key string) (map[string]any, string) {
	f.t.Helper()
	r := httptest.NewRequest(method, "/project/"+path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r.WithContext(httpx.WithRC(f.ctx, &httpx.RequestContext{Sub: sub, Email: sub + "@example.org"})))
	raw := w.Body.String()
	if w.Code != want {
		f.t.Fatalf("%s %s %s: %d %s, want %d", sub, method, path, w.Code, raw, want)
	}
	// Nothing of the hardware, the site or the engine is for a customer, in an answer or in a refusal.
	for _, id := range []metal.Machine{f.b.m, f.m} {
		for _, secret := range []string{id.ID, id.Identity.Serial, id.Identity.DataMAC, id.Identity.DiskSerials[0], id.Identity.SwitchPort, "vmbr", "bmc", "Metal", "agent", `"node`, "node_uuid", "wire", "disk-"} {
			if strings.Contains(raw, secret) {
				f.t.Fatalf("%s %s tells %q: %s", method, path, secret, raw)
			}
		}
	}
	var out struct {
		Data   any
		Errors struct{ Message string }
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		f.t.Fatal(err, raw)
	}
	switch v := out.Data.(type) {
	case map[string]any:
		return v, raw
	case []any:
		return map[string]any{"list": v}, raw
	}
	return nil, out.Errors.Message
}

func (f *orderFixture) refused(want int, why, sub, method, path, body, key string) {
	f.t.Helper()
	if _, msg := f.call(want, sub, method, path, body, key); !strings.Contains(msg, why) {
		f.t.Fatalf("%s %s: %q, want %q", method, path, msg, why)
	}
}

func (f *orderFixture) order(key string) string {
	f.t.Helper()
	x, _ := f.call(202, "owner", "POST", "p/baremetal", orderBody, key)
	return x["id"].(string)
}

func (f *orderFixture) shows(id string, want map[string]any) map[string]any {
	f.t.Helper()
	x, _ := f.call(200, "viewer", "GET", "p/baremetal/"+id, "", "")
	for k, v := range want {
		if x[k] != v {
			f.t.Fatalf("%s is %v, want %v: %v", k, x[k], v, x)
		}
	}
	return x
}

func (f *orderFixture) reconcile(id string) {
	f.t.Helper()
	if err := f.h.ReconcileMetalPort(f.ctx, id); err != nil {
		f.t.Fatal(err)
	}
}

func (f *orderFixture) nothingTaken(when string) {
	f.t.Helper()
	m, err := f.s.Machine(f.ctx, f.b.m.ID)
	var leases int
	if err == nil {
		err = f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM metal_leases WHERE assignment_mode='rental' AND assignment_state<>'returned'`).Scan(&leases)
	}
	if err != nil || m.StockState != metal.StockAvailable || leases != 0 {
		f.t.Fatalf("%s: machine %s, %d leases %v", when, m.StockState, leases, err)
	}
}

func TestBareMetalOrderToReturn(t *testing.T) {
	f := newOrderFixture(t)
	f.refused(403, "not approved", "owner", "GET", "p/baremetal/offers", "", "")
	f.refused(403, "not approved", "owner", "POST", "p/baremetal", orderBody, "k")
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	offer, _ := f.call(200, "viewer", "GET", "p/baremetal/offers", "", "")
	class, network := offer["classes"].([]any)[0].(map[string]any), offer["networks"].([]any)[0].(map[string]any)
	if class["id"] != "standard" || class["available"] != true || network["id"] != "v1" || network["name"] != "private" || offer["limit"] != 1.0 || offer["used"] != 0.0 {
		t.Fatalf("offer %v", offer)
	}

	// Who may not, and what is not valid. Nothing of it takes a machine.
	f.refused(403, "permission", "viewer", "POST", "p/baremetal", orderBody, "k")
	f.refused(404, "not found", "stranger", "GET", "p/baremetal", "", "")
	f.refused(400, "Idempotency-Key", "owner", "POST", "p/baremetal", orderBody, "")
	for old, new := range map[string][2]string{
		`db-1`: {`DB 1`, "host name"}, `"standard"`: {`"huge"`, "class"}, `"debian"`: {`"plan9"`, "image"}, `"v1"`: {`"v2"`, "network"}, `ssh-ed25519`: {`ssh-x`, "public key"},
		`"sshPublicKey":"` + sshKey + `"`: {`"keyName":"laptop"`, "Keypair not found"}, `"networkId"`: {`"node"`, "invalid request body"},
	} {
		f.refused(400, new[1], "owner", "POST", "p/baremetal", strings.Replace(orderBody, old, new[0], 1), "bad")
	}
	f.nothingTaken("refused")

	x, _ := f.call(202, "owner", "POST", "p/baremetal", orderBody, "k")
	id := x["id"].(string)
	if x["state"] != "installing" || x["step"] != "checking" || x["ip"] != "10.2.3.10" || x["gateway"] != "10.2.3.1" || x["class"] != "standard" || x["networkId"] != "v1" {
		t.Fatalf("ordered %v", x)
	}
	if again := f.order("k"); again != id {
		t.Fatalf("a repeat is another server: %s", again)
	}
	f.refused(422, "different request", "owner", "POST", "p/baremetal", strings.Replace(orderBody, "db-1", "db-2", 1), "k")
	f.refused(409, "as many", "owner", "POST", "p/baremetal", orderBody, "k2")
	if err := f.s.SetProjectLimit(f.ctx, "p", 5); err != nil {
		t.Fatal(err)
	}
	f.refused(409, "No server of this class is free", "owner", "POST", "p/baremetal", orderBody, "k2")
	f.refused(409, "delivered", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"off"}`, "")
	f.refused(404, "not found", "owner", "GET", "other/baremetal/"+id, "", "") // a member of both projects, the wrong one
	f.refused(404, "not found", "owner", "DELETE", "other/baremetal/"+id+"?name=db-1", "", "")

	f.b.drain()
	x = f.shows(id, map[string]any{"state": "delivered", "power": "on", "ip": "10.2.3.10", "fault": nil})
	if x["deliveredAt"] == nil || f.pve.closed() {
		t.Fatalf("delivered %v, port closed %t", x, f.pve.closed())
	}
	billed := func(want int) {
		t.Helper()
		rows, err := cloud.NewRepo(f.db).FindByProjectAndType(f.ctx, "p", cloud.TypeBaremetalServer)
		if err != nil || len(rows) != want {
			t.Fatalf("%d billed rows, want %d: %v", len(rows), want, err)
		}
	}
	billed(1)
	f.reconcile(id) // the port controller has it now

	// Suspended: no network, one graceful shutdown. Resumed: the network first, then the machine.
	f.project(project.StatusDisabled)
	f.reconcile(id)
	if !f.pve.closed() {
		t.Fatal("a suspended project keeps its server on the network")
	}
	f.b.engine.calls = nil
	f.b.sweep()
	f.b.drain()
	f.shows(id, map[string]any{"state": "suspended", "power": "off"})
	f.refused(409, "suspended", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"on"}`, "")
	f.refused(409, "suspended", "owner", "POST", "p/baremetal", orderBody, "k3")
	f.project(project.StatusEnabled)
	f.reconcile(id)
	f.b.sweep()
	f.b.drain()
	f.shows(id, map[string]any{"state": "delivered", "power": "on", "fault": nil})
	if got := fmt.Sprint(f.b.engine.calls); got != "[soft power off power on]" || f.pve.closed() {
		t.Fatalf("calls %s", got)
	}

	f.refused(403, "permission", "viewer", "POST", "p/baremetal/"+id+"/power", `{"action":"off"}`, "")
	f.refused(400, "action must be", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"soft"}`, "")
	if x, _ := f.call(202, "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"off"}`, ""); x["operation"] != "off" {
		t.Fatalf("%v", x)
	}
	f.refused(409, "not finished", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"on"}`, "")
	f.b.drain()
	f.shows(id, map[string]any{"state": "delivered", "power": "off", "operation": nil})
	billed(1)

	f.refused(403, "permission", "viewer", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	f.refused(400, "Confirm", "owner", "DELETE", "p/baremetal/"+id+"?name=db-2", "", "")
	billed(1)
	f.project(project.StatusDisabled) // also then
	if x, _ := f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", ""); x["state"] != "returning" || x["returnedAt"] == nil {
		t.Fatalf("%v", x)
	}
	f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	billed(0)
	f.b.stock(f.b.drain())
	f.shows(id, map[string]any{"state": "returned", "fault": nil})
	if list, _ := f.call(200, "owner", "GET", "p/baremetal", "", ""); len(list["list"].([]any)) != 0 || f.pve.cfg != nil || f.addresses() != 1 { // of the other lease
		t.Fatalf("left behind: %v, port VM %v, %d addresses", list, f.pve.cfg, f.addresses())
	}
	f.project(project.StatusEnabled)
	if again := f.order("k"); again != id {
		t.Fatal("the key of a returned server orders another one")
	}
	f.nothingTaken("returned")
	want := map[string]int{"CLOUD_RESOURCE_CREATE": 1, "CLOUD_RESOURCE_ACTION": 1, "CLOUD_RESOURCE_DELETE": 1}
	for action, n := range want { // written in the background
		var got int
		for range 100 {
			if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "auditEvent" WHERE doc->>'action'=$1 AND doc->>'resourceId'=$2`, action, id).Scan(&got); err == nil && got >= n {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if got != n {
			t.Errorf("%d audit events %s, want %d", got, action, n)
		}
	}
}

// A move to a profile that cannot pay ends the charge, so a server holds it from the order to the return.
func TestBareMetalHoldsABillingMove(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	for col, doc := range map[string]pgdoc.M{
		"billingConfiguration": {"_id": "c", "baseCurrency": "USD", "defaultConfiguration": true}, "billingProfile": {"_id": "new", "status": "NEW", "organizationId": "org"},
	} {
		if err := f.db.C(col).Ensure(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.C(col).InsertOne(f.ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	move := func(when, held string) {
		t.Helper()
		disable, err := f.h.HoldForOperatorMove(f.ctx, "p", &billing.BillingProfile{ID: "new", Status: billing.StatusNew})
		if held == "" && (err != nil || !disable) || held != "" && (err == nil || !strings.Contains(err.Error(), held)) {
			t.Fatalf("%s: disable %t, %v, want %q", when, disable, err, held)
		}
	}
	move("nothing rented", "")
	id := f.order("k")
	move("ordered", "being installed")
	f.b.until("install_first_boot")
	move("running, not delivered", "being installed")
	f.b.drain()
	move("delivered", "a rented physical server")
	f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	move("returned", "")
}

// An order that cannot be completed takes neither a machine nor an address, nor does it leave work.
func TestBareMetalOrderTakesAllOrNothing(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	order := func(want int, why string) {
		f.t.Helper()
		f.refused(want, why, "owner", "POST", "p/baremetal", orderBody, "k")
	}

	for _, status := range []string{externalservice.StatusDisabled, externalservice.StatusPublic} {
		if ok, err := f.db.C("externalService").SetByID(f.ctx, "pve-1", pgdoc.M{"status": status}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if status == externalservice.StatusDisabled {
			order(503, "This location takes no new work now.")
			f.nothingTaken("location off")
		}
	}

	f.exec(`INSERT INTO "pvePublicIp" (id,doc) SELECT 'pve-1/v1/10.2.3.'||n, jsonb_build_object('serviceId','pve-1','networkId','v1','ip','10.2.3.'||n,'fill',true) FROM generate_series(2,254) n WHERE n<>50`)
	order(409, "no free address")
	f.nothingTaken("full network")
	f.exec(`DELETE FROM "pvePublicIp" WHERE doc->>'fill'='true'`)

	f.b.runner.Network.First = f.b.runner.Network.Last.Next()
	order(409, "as many servers as it can")
	f.nothingTaken("full site")
	f.b.runner.Network.First = f.b.runner.Network.CIDR.Addr().Next().Next()

	f.pve.do(func() { f.pve.down = true })
	order(409, "cannot be connected")
	f.pve.do(func() { f.pve.down = false })
	f.exec(`UPDATE metal_qualifications SET record=record||'{"ended":"fixture"}'`)
	order(409, "No server of this class is free")
	f.exec(`UPDATE metal_qualifications SET record=record-'ended'`)
	f.nothingTaken("not qualified")

	// Billed, and nobody has set a price for the class.
	for col, doc := range map[string]pgdoc.M{
		"billingConfiguration": {"_id": "c", "baseCurrency": "USD", "defaultConfiguration": true}, "billingProfile": {"_id": "bp", "status": "ACTIVE", "currency": "USD"},
		"pricePlan": {"_id": "plan", "enabled": true, "accessMode": "PUBLIC"}, "pricePlanRule": {"_id": "rule", "pricePlanId": "plan", "timeUnit": "hour", "resourceType": "instance",
			"filters": []any{pgdoc.M{"attributeName": "instance_type", "operator": "equals", "value": "another"}},
			"prices":  []any{pgdoc.M{"attributeName": "vcpus", "tiers": []any{pgdoc.M{"from": 0, "value": 1}}}}},
	} {
		if err := f.db.C(col).Ensure(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.C(col).InsertOne(f.ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE project SET doc=doc||'{"billingProfileId":"bp"}'`)
	order(409, "no price")
	if x, _ := f.call(200, "owner", "GET", "p/baremetal/offers", "", ""); len(x["classes"].([]any)) != 0 {
		t.Fatalf("offered without a price: %v", x)
	}
	f.nothingTaken("no price")
	f.exec(`UPDATE "pricePlanRule" SET doc=doc-'filters'`)
	if x, _ := f.call(200, "owner", "GET", "p/baremetal/offers", "", ""); x["classes"].([]any)[0].(map[string]any)["monthlyPrice"] != 11520.0 {
		t.Fatalf("offered at another price: %v", x)
	}
	f.order("k")
}

// After a port fault the operator can give the server back to its customer: same machine, disks and address. The time
// without it is not charged, and nothing but a delivered rental with a port fault comes back this way.
func TestBareMetalRestoredAfterPortFault(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	id := f.order("k")
	restore := func(evidence string) (metal.Receipt, bool, error) {
		return f.b.runner.Restore(f.ctx, id, "p", evidence, "operator")
	}
	refused := func(when, evidence, why string) {
		t.Helper()
		if _, _, err := restore(evidence); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), why) {
			t.Fatalf("%s: %v, want %q", when, err, why)
		}
	}
	refused("installing", "OPS-1", "only a delivered rental")
	f.b.drain()
	f.reconcile(id)
	refused("delivered", "OPS-1", "only a delivered rental")
	ip := f.shows(id, nil)["ip"]

	// Proxmox does not answer: the customer sees it, and nothing ends.
	f.pve.do(func() { f.pve.down = true })
	f.reconcile(id)
	f.shows(id, map[string]any{"state": "network_down", "power": "on", "returnedAt": nil})
	f.pve.do(func() { f.pve.down = false })
	f.reconcile(id)
	f.shows(id, map[string]any{"state": "delivered", "fault": nil})

	f.b.engine.calls = nil
	for n := 1; n <= 2; n++ { // also a second time
		f.pve.do(func() { f.pve.cfg["net0"] = strings.Replace(f.pve.cfg["net0"].(string), "bridge=v1", "bridge=v2", 1) })
		f.reconcile(id)
		f.shows(id, map[string]any{"state": "failed"})
		if n == 1 {
			f.b.sweep() // the second time the restore itself ends the charge
			f.project(project.StatusDisabled)
			refused("disabled project", "OPS-1", "not enabled")
			f.project(project.StatusEnabled)
			was := f.b.engine.node["instance_uuid"]
			f.b.engine.node["instance_uuid"] = "21259988-4acf-4321-84c3-d364c4ef8054"
			refused("another installation", "OPS-1", "engine's record")
			f.b.engine.node["instance_uuid"] = was
			f.exec(`UPDATE metal_qualifications SET record=record||'{"ended":"fixture"}'`)
			refused("node is not qualified", "OPS-1", "fixture")
			f.exec(`UPDATE metal_qualifications SET record=record-'ended'`)
			if _, _, err := f.b.runner.Restore(f.ctx, id, "other", "OPS-1", "operator"); !errors.Is(err, metal.ErrNotFound) {
				t.Fatalf("another project: %v", err)
			}
		}
		if n == 2 {
			refused("the reference of the first restore", "OPS-1", "Send a new one")
			f.shows(id, map[string]any{"state": "failed"})
		}
		evidence := fmt.Sprintf("OPS-%d", n)
		r, created, err := restore(evidence)
		if err != nil || !created || r.State != metal.HandoverVerified || r.Delivery.Phase != metal.Delivered || r.RecordedBy != "operator" {
			t.Fatalf("restore %d: %+v %t %v", n, r, created, err)
		}
		f.shows(id, map[string]any{"state": "network_down"})
		f.reconcile(id)
		f.shows(id, map[string]any{"state": "delivered", "power": "on", "fault": nil, "ip": ip, "returnedAt": nil})
		if again, created, err := restore(evidence); err != nil || created || again.Revision != r.Revision || f.pve.closed() {
			t.Fatalf("a repeat: %+v %t %v", again, created, err)
		}
		// One row runs since the restore. The others ended when their fault was seen.
		var running, ended int
		var started time.Time
		if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*),min((doc->>'createdAt')::timestamptz) FROM "cloudResource" WHERE doc->>'externalId'=$1`, id).Scan(&running, &started); err != nil {
			t.Fatal(err)
		}
		if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "cloudResourceHistory" c WHERE doc->>'externalId'=$1 AND EXISTS
(SELECT 1 FROM metal_receipts r WHERE r.lease_id=$1 AND r.action='port_fault' AND abs(extract(epoch FROM r.recorded_at-(c.doc->>'deletedAt')::timestamptz))<0.001)`, id).Scan(&ended); err != nil {
			t.Fatal(err)
		}
		if running != 1 || ended != n || started.Sub(r.RecordedAt).Abs() > time.Millisecond {
			t.Fatalf("charge after restore %d: %d rows since %s, want %s, %d ended", n, running, started, r.RecordedAt, ended)
		}
	}
	if len(f.b.engine.calls) != 0 || f.b.engine.power != "power on" {
		t.Fatalf("the machine was touched: %v, %s", f.b.engine.calls, f.b.engine.power)
	}
	f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	refused("returned", "OPS-3", "only a delivered rental")
	f.b.stock(f.b.drain())
}

// A port that was changed in Proxmox cuts the server off. Its customer sees that, no longer pays, and can return it.
func TestBareMetalPortFault(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	id := f.order("k")
	f.b.drain()
	f.reconcile(id)
	f.pve.do(func() { f.pve.cfg["net0"] = strings.Replace(f.pve.cfg["net0"].(string), "bridge=v1", "bridge=v2", 1) })
	f.reconcile(id)
	if x := f.shows(id, map[string]any{"state": "failed"}); !strings.Contains(x["fault"].(string), "cut off") || !f.pve.closed() {
		t.Fatalf("%v", x)
	}
	f.refused(409, "without a fault", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"on"}`, "")
	f.b.sweep()
	f.b.sweep()
	var ended, seen time.Time
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT (SELECT (doc->>'deletedAt')::timestamptz FROM "cloudResourceHistory" WHERE doc->>'externalId'=$1),(SELECT recorded_at FROM metal_receipts WHERE lease_id=$1 AND action='port_fault')`, id).Scan(&ended, &seen); err != nil || ended.Sub(seen).Abs() > time.Millisecond {
		t.Fatalf("the charge ended at %s, the fault was seen at %s: %v", ended, seen, err)
	}
	f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	f.b.stock(f.b.drain())
	if f.pve.cfg != nil || f.addresses() != 1 {
		t.Fatal("the return left the port VM or the address")
	}
}

// Behind a closed fence a customer still sees what they rent and can return it. Nothing new is taken, and the job cannot
// move the port of the rental either.
func TestBareMetalBehindTheFence(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 2); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE metal_fence SET server='before '||server`)
	f.refused(409, "on hold", "owner", "POST", "p/baremetal", orderBody, "k")
	f.nothingTaken("closed")
	f.exec(`UPDATE metal_fence SET server=substr(server,8)`)
	id := f.order("k")
	f.b.drain()
	f.reconcile(id)

	f.exec(`UPDATE metal_fence SET server='before'`)
	n, err := f.s.Network(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.h.MetalRentalPort(f.ctx, n, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetStage(f.ctx, metal.PortClosed); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "/metal/fence") || f.pve.closed() {
		t.Fatalf("the port was changed behind the fence: %v", err)
	}
	f.refused(409, "on hold", "owner", "POST", "p/baremetal/"+id+"/power", `{"action":"off"}`, "")
	f.shows(id, map[string]any{"state": "delivered", "power": "on"})
	f.call(200, "viewer", "GET", "p/baremetal", "", "")
	f.call(200, "viewer", "GET", "p/baremetal/offers", "", "")
	if x, _ := f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", ""); x["state"] != "returning" || f.pve.closed() {
		t.Fatalf("%v, port closed %t", x, f.pve.closed())
	}
}

// Two equal orders at the same moment: the second one waits while the first takes a machine, and answers with it, also
// when another machine is free.
func TestBareMetalOrderRepeatedSideBySide(t *testing.T) {
	for _, free := range []int{1, 2} {
		t.Run(fmt.Sprint(free, " free"), func(t *testing.T) {
			f := newOrderFixture(t)
			if err := f.s.SetProjectLimit(f.ctx, "p", 3); err != nil {
				t.Fatal(err)
			}
			if free == 2 {
				m := metalEnroll(t, f.ctx, f.s, 3)
				if _, err := f.db.Pool.Exec(f.ctx, `UPDATE metal_machines SET class='standard',stock_state='available',node_uuid='spare' WHERE id=$1`, m.ID); err != nil {
					t.Fatal(err)
				}
			}
			_, release, ok, err := lock.New(f.db).HoldWork(f.ctx, project.SDNApplyLockName, time.Minute, 0)
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			type answer struct {
				code     int
				replayed string
				body     string
			}
			answers := make(chan answer, 2)
			for range 2 {
				go func() {
					r := httptest.NewRequest("POST", "/project/p/baremetal", strings.NewReader(orderBody))
					r.Header.Set("Idempotency-Key", "k")
					w := httptest.NewRecorder()
					f.router.ServeHTTP(w, r.WithContext(httpx.WithRC(f.ctx, &httpx.RequestContext{Sub: "owner", Email: "owner@example.org"})))
					answers <- answer{w.Code, w.Header().Get(project.IdempotencyReplayedHeader), w.Body.String()}
				}()
			}
			select {
			case a := <-answers:
				t.Fatalf("an order did not wait: %+v", a)
			case <-time.After(time.Second):
			}
			release()
			a, b := <-answers, <-answers
			if a.code != 202 || b.code != 202 || a.body != b.body || a.replayed+b.replayed != "true" {
				t.Fatalf("one order, sent twice: %+v and %+v", a, b)
			}
			var left, events int
			if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM metal_machines WHERE stock_state='available'`).Scan(&left); err != nil || left != free-1 {
				t.Fatalf("%d machines left, want %d: %v", left, free-1, err)
			}
			time.Sleep(time.Second) // written in the background
			if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "auditEvent" WHERE doc->>'action'='CLOUD_RESOURCE_CREATE'`).Scan(&events); err != nil || events != 1 {
				t.Fatalf("%d audit events of one order: %v", events, err)
			}
		})
	}
}
