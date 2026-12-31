package metal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A binding passes the gate only on a node qualified with the setup it has now. The fake cluster has no SDN network, so
// the check behind the gate answers next: that answer proves the gate opened.
func TestMetalNodeQualificationGate(t *testing.T) {
	ctx, db, s, _, projectSvc := metalFixture(t)
	var firewall, port, ca, hook atomic.Value
	var booted atomic.Int64       // by the clock of the node, which is an hour ahead
	var restartInRead atomic.Bool // restarts the node after its uptime was read
	clock := func() int64 { return time.Now().Add(time.Hour).Unix() }
	firewall.Store("1.2.7")
	port.Store("eno2")
	ca.Store(strings.Repeat("a", 64))
	hook.Store("post-up wire-login fixture-one")
	booted.Store(clock() - 3600)
	proxmox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "/nodes":
			w.Write([]byte(`{"data":[{"node":"node","status":"online"}]}`))
		case "/nodes/node/status":
			fmt.Fprintf(w, `{"data":{"uptime":%d}}`, clock()-booted.Load())
		case "/nodes/node/time":
			fmt.Fprintf(w, `{"data":{"time":%d}}`, clock())
		case "/nodes/node/network":
			w.Write([]byte(`{"data":[{"iface":"vmbr9","active":1,"bridge_ports":"` + port.Load().(string) + `","options":["` + hook.Load().(string) + `"]}]}`))
		case "/nodes/node/certificates/info":
			w.Write([]byte(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":"` + ca.Load().(string) + `"}]}`))
		case "/nodes/node/apt/versions":
			if restartInRead.CompareAndSwap(true, false) {
				booted.Add(3000)
			}
			w.Write([]byte(`{"data":[{"Package":"pve-manager","CurrentState":"Installed","OldVersion":"9.3.1"},{"Package":"proxmox-firewall","CurrentState":"Installed","OldVersion":"` + firewall.Load().(string) + `"}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	}))
	defer proxmox.Close()
	for col, row := range map[string]pgdoc.M{
		"project": {"_id": "p", "status": project.StatusEnabled, "services": []any{pgdoc.M{"serviceId": "pve-1"}}},
		"externalService": {"_id": "pve-1", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "proxmox", "apiUrl": proxmox.URL,
			"tokenId": "fake", "region": "site", "network": pgdoc.M{"isolation": pve.IsolationEVPN, "cidrPool": "10.2.0.0/16"}}, "secret": pgdoc.M{"tokenSecret": "fixture"}},
		"cloudResource": {"_id": "r1", "projectId": "p", "serviceId": "pve-1", "externalId": "v1", "region": "site", "type": cloud.TypeNetwork},
	} {
		if err := db.C(col).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C(col).InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
	h := project.NewHandler(projectSvc, nil, nil, nil, nil, nil, cloud.NewRepo(db), esSvc, nil, nil, "site")
	h.SetMetalNetwork(s)
	h.SetSDNLock(lock.New(db))
	h.SetIdempotency(db.C("cloudIdempotency"), "a-fixture-key")
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		c, err := pve.New(es.PVEConfig())
		return &pve.Service{C: c}, err
	})
	m := metalEnroll(t, ctx, s, 1)
	l, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req", ApprovalRef: "OK"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	bind := func(want string) {
		t.Helper()
		_, _, err := h.BindMetalNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve-1", VNet: "v1", CIDR: "10.2.3.0/24", IP: "10.2.3.9"}, "operator")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("binding: %v, want %q", err, want)
		}
	}
	const passed = "target VNet is not present"
	bind(passed) // no site file: the ledger works as before
	in := metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-1"}
	if _, err := h.QualifyMetalNode(ctx, in, "operator"); err == nil {
		t.Fatal("qualified without a site file")
	}
	wire := metal.Wiring{Site: "site", ServiceID: "pve-1", Bridge: "vmbr9", MTU: 1450, PortTemplate: "debian-13", PortStorage: "local"}
	h.SetMetalSite(wire)
	bind("node node is not qualified")
	if _, err := h.QualifyMetalNode(ctx, metal.QualificationRequest{Node: "other", EvidenceRef: "OPS-1"}, "operator"); err == nil {
		t.Fatal("qualified a node the cluster does not have")
	}
	qualify := func() {
		t.Helper()
		if q, err := h.QualifyMetalNode(ctx, in, "operator"); err != nil || q.Setup.Packages["pve-manager"] != "9.3.1" || q.QualifiedBy != "operator" {
			t.Fatalf("qualify: %+v %v", q, err)
		}
		bind(passed)
	}
	provider := func(set pgdoc.M) {
		t.Helper()
		if _, err := db.C("externalService").SetByID(ctx, "pve-1", set, nil); err != nil {
			t.Fatal(err)
		}
	}
	for want, drift := range map[string][2]func(){ // each is undone at once: the qualification stays ended
		"the Proxmox packages on the node changed": {func() { firewall.Store("1.2.8") }, func() { firewall.Store("1.2.7") }},
		"the wire bridge on the node changed":      {func() { port.Store("eno3") }, func() { port.Store("eno2") }},
		"the Proxmox provider changed":             {func() { ca.Store(strings.Repeat("b", 64)) }, func() { ca.Store(strings.Repeat("a", 64)) }},
		"the node was restarted":                   {func() { booted.Add(3000) }, func() { booted.Add(-3000) }},
	} {
		qualify()
		drift[0]()
		bind(want)
		drift[1]()
		bind(want)
	}
	qualify()
	hook.Store("post-up wire-login fixture-two")
	bind("the wire bridge on the node changed")

	restartInRead.Store(true)
	if q, err := h.QualifyMetalNode(ctx, in, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "the node was restarted") {
		t.Fatalf("a restart while the node was read: %+v %v", q, err)
	}
	bind("must be qualified again") // the one before is still over, nothing was saved

	// Neither answer nor the record holds a hook command. The routes write these values as they are.
	q, err := h.QualifyMetalNode(ctx, in, "operator")
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.Qualifications(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var record string
	if err := db.Pool.QueryRow(ctx, `SELECT record::text FROM metal_qualifications`).Scan(&record); err != nil {
		t.Fatal(err)
	}
	answers, err := json.Marshal([]any{q, list})
	if err != nil {
		t.Fatal(err)
	}
	if all := record + string(answers); strings.Contains(all, "fixture-") || strings.Contains(all, "post-up") || strings.Count(all, "bridge_options_mac") != 3 {
		t.Fatalf("hook command saved or shown: %s", all)
	}
	for _, set := range []pgdoc.M{{"config.apiUrls": []any{proxmox.URL}}, {"config.insecureTls": true}} {
		qualify()
		provider(set)
		bind("the Proxmox provider changed")
	}

	// A check that read the qualification before a newer one was saved ends only what it read.
	qualify()
	rows, err := s.Qualifications(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stale := rows[0].Setup
	stale.ProviderRevision = "other"
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE metal_qualifications SET record=record||'{"evidence_ref":"OPS-2"}'`); err != nil {
		t.Fatal(err)
	}
	refused := make(chan error, 1)
	go func() { refused <- s.CheckQualified(ctx, "node", stale, false) }() // reads OPS-1, then waits for the row
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'UPDATE metal_qualifications%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-refused; !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("stale check: %v", err)
	}
	bind(passed)

	wire.Bridge = "vmbr8"
	h.SetMetalSite(wire)
	bind("the wire settings of the site file changed")
	qualify()
	if rows, err := s.Qualifications(ctx); err != nil || len(rows) != 1 || rows[0].Setup.Bridge != "vmbr8" || rows[0].Setup.BridgeConfig != nil || rows[0].Ended != "" {
		t.Fatalf("list: %+v %v", rows, err)
	}

	// The port of a machine in maintenance opens behind the same gate, only for that maintenance, and asks for the
	// power last.
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	m2 := metalEnroll(t, ctx, s, 2)
	if _, err := s.ConfigureEngine(ctx, "site", m2.ID, metal.EngineSettings{Class: "c", BMCAddress: "https://bmc.example", BMCUsername: "u", BMCPassword: "p", RootDisk: m2.Identity.DiskSerials[0]},
		externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))); err != nil {
		t.Fatal(err)
	}
	service := metal.ServiceNetwork{Bridge: "vmbr7", CIDR: netip.MustParsePrefix("192.0.2.0/24"), Gateway: netip.MustParseAddr("192.0.2.1"), First: netip.MustParseAddr("192.0.2.20"), Last: netip.MustParseAddr("192.0.2.20")}
	maintainer := metal.Maintainer{Store: s, Jobs: jobs, Wiring: wire, Network: service, Qualified: h.CheckMetalMachine}
	firewall.Store("1.2.9")
	if _, _, err := maintainer.Begin(ctx, m2.ID, "", "operator"); err == nil || !strings.Contains(err.Error(), "the Proxmox packages on the node changed") {
		t.Fatalf("prepared on an untested node: %v", err)
	}
	qualify()
	hold, created, err := maintainer.Begin(ctx, m2.ID, "", "operator")
	if err != nil || !created {
		t.Fatal(err)
	}
	opens := func(hold metal.Maintenance, want string) *pve.MetalPort {
		t.Helper()
		p, err := h.MetalMaintenancePort(ctx, service, m2, hold, func(context.Context) error { return errors.New("asked for the power") })
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Admit(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("maintenance port: %v, want %q", err, want)
		}
		return p
	}
	port2 := opens(hold, "asked for the power")
	if spec := port2.MetalPortSpec; spec.ProjectID != "" || spec.VNet != "vmbr7" || spec.IP != "192.0.2.20" || spec.LeaseID != m2.ID || spec.Generation != hold.Generation || port2.Maintenance == nil {
		t.Fatalf("maintenance port %+v", spec)
	}
	old := hold
	old.Generation--
	if _, err := h.MetalMaintenancePort(ctx, service, m2, old, nil); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("a port for another maintenance: %v", err)
	}
	if err := port2.Journal.SavePortIdentity(ctx, pve.MetalPortIdentity{MetalPortSpec: port2.MetalPortSpec, Pool: pve.MetalPortPool, VMID: 210, UUID: "u", Stamp: "1", Disks: map[string]string{"scsi0": "d"}}); err != nil {
		t.Fatal(err)
	}
	wire.MTU = 1400
	h.SetMetalSite(wire)
	if p := opens(hold, "changed after the port VM was made"); p.MTU != 1450 {
		t.Fatal("a recorded port is not closed as it was recorded")
	}

	wire.ServiceID = "pve-2"
	h.SetMetalSite(wire)
	bind("not at the site and provider")
	if _, err := h.QualifyMetalNode(ctx, in, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("unknown provider: %v", err)
	}
}
