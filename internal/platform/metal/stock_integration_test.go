package metal_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestMetalStockUpgradeKeepsDedicatedLease(t *testing.T) {
	ctx, db := metalDB(t)
	// Bootstrap the previous schema before running the new Ensure, including
	// the index that an older API replica attempts to create on startup.
	const oldIndex = `CREATE UNIQUE INDEX IF NOT EXISTS metal_live_project ON metal_leases (project_id) WHERE state <> 'retired'`
	_, err := db.Pool.Exec(ctx, `CREATE TABLE metal_machines (
  id text PRIMARY KEY, identity jsonb NOT NULL, qualification_ref text NOT NULL, enrolled_at timestamptz NOT NULL, enrolled_by text NOT NULL
);
CREATE TABLE metal_leases (
  id text PRIMARY KEY, project_id text NOT NULL, machine_id text NOT NULL UNIQUE REFERENCES metal_machines(id),
  request_id text NOT NULL, approval_ref text NOT NULL, generation bigint GENERATED ALWAYS AS IDENTITY,
  revision bigint NOT NULL DEFAULT 1, state text NOT NULL CHECK (state IN ('reserved','offline_handover_verified','returning','quarantined','retired')),
  created_at timestamptz NOT NULL, created_by text NOT NULL, UNIQUE (project_id,request_id)
);
CREATE TABLE metal_deliveries (
  lease_id text PRIMARY KEY REFERENCES metal_leases(id), site text NOT NULL, node_uuid text NOT NULL, instance_uuid text NOT NULL UNIQUE,
  phase text NOT NULL CHECK (phase IN ('awaiting_boot_proof','delivered','return_held','isolated','quarantined','permanently_retired')), UNIQUE(site,node_uuid)
);
`+oldIndex+`;
INSERT INTO metal_machines VALUES ('m','{"site":"site","serial":"legacy"}','qualification',now(),'operator');
INSERT INTO metal_leases (id,project_id,machine_id,request_id,approval_ref,revision,state,created_at,created_by)
VALUES ('l','p','m','req','approved',7,'offline_handover_verified',now(),'operator');
INSERT INTO metal_deliveries VALUES ('l','site','node','instance','delivered');`)
	if err != nil {
		t.Fatal(err)
	}
	s := metal.New(db)
	for range 2 {
		if err := s.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	metalProject(t, ctx, db, "p")
	m := metalEnroll(t, ctx, s, 1)
	if _, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req2", ApprovalRef: "approved"}, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("second dedicated assignment: %v", err)
	}
	l, err := s.Lease(ctx, "l")
	if err != nil || l.Mode != metal.Dedicated || l.Generation != 1 || l.Revision != 7 || l.State != metal.HandoverVerified {
		t.Fatalf("upgraded lease = %+v, %v", l, err)
	}
	if id, err := s.BlockingLease(ctx, "p"); err != nil || id != l.ID {
		t.Fatalf("upgraded hold = %q, %v", id, err)
	}
	if m, err := s.Machine(ctx, "m"); err != nil || m.StockState != metal.StockLeased || m.Class != "" {
		t.Fatalf("upgraded machine = %+v, %v", m, err)
	}
	var phase string
	if err := db.Pool.QueryRow(ctx, `SELECT phase FROM metal_deliveries WHERE lease_id='l' AND node_uuid='node'`).Scan(&phase); err != nil || phase != "delivered" {
		t.Fatalf("upgraded delivery = %q, %v", phase, err)
	}
	for _, query := range []string{oldIndex, `UPDATE metal_leases SET state='returning' WHERE id='l'`} {
		var pgErr *pgconn.PgError
		if _, err := db.Pool.Exec(ctx, query); !errors.As(err, &pgErr) || pgErr.Code != "42703" {
			t.Fatalf("old writer did not fail closed: %v", err)
		}
	}
}

func TestMetalStockConcurrentOrdersAndReturn(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	for _, p := range []string{"p1", "p2", "unapproved"} {
		metalProject(t, ctx, db, p)
	}
	selection := metal.RentalSelection{Site: "site", Class: "standard"}
	if _, _, err := s.ReserveClass(ctx, "unapproved", selection, "req", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("unapproved project: %v", err)
	}
	for _, p := range []string{"p1", "p2"} {
		if err := s.SetProjectLimit(ctx, p, 3); err != nil {
			t.Fatal(err)
		}
	}

	enc := textcrypt.New("test-key")
	es := externalservice.NewService(externalservice.NewRepo(db), enc)
	for i := 1; i <= 3; i++ {
		m := metalEnroll(t, ctx, s, i)
		settings := metal.EngineSettings{Class: "standard", RootDisk: m.Identity.DiskSerials[0], BMCAddress: "https://bmc.example", BMCUsername: "operator", BMCPassword: "fixture-write-only"}
		if i == 1 {
			noKey := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
			if _, err := s.ConfigureEngine(ctx, "site", m.ID, settings, noKey); err == nil {
				t.Fatal("accepted plaintext fallback")
			}
			var saved string
			if err := db.Pool.QueryRow(ctx, `SELECT bmc_secret FROM metal_machines WHERE id=$1`, m.ID).Scan(&saved); err != nil || saved != "" {
				t.Fatal("failed encryption changed persisted credentials")
			}
		}
		configured, err := s.ConfigureEngine(ctx, "site", m.ID, settings, es)
		if err != nil || configured.StockState != metal.StockEnrolled || configured.Class != "standard" || configured.RootDisk != settings.RootDisk {
			t.Fatalf("configured machine = %+v, %v", configured, err)
		}
		var saved string
		if err := db.Pool.QueryRow(ctx, `SELECT bmc_secret FROM metal_machines WHERE id=$1`, m.ID).Scan(&saved); err != nil || saved == settings.BMCPassword || enc.Decrypt(saved) != settings.BMCPassword {
			t.Fatal("BMC credential was not encrypted and readable with the configured key")
		}
		response, err := json.Marshal(configured)
		if err != nil || strings.Contains(string(response), settings.BMCPassword) || strings.Contains(string(response), saved) || strings.Contains(string(response), settings.BMCAddress) {
			t.Fatal("exposed engine credentials in the machine DTO")
		}
		if i == 1 {
			if _, _, err := s.ReserveClass(ctx, "p1", selection, "before-clean", "operator"); !errors.Is(err, metal.ErrConflict) {
				t.Fatalf("reserved unprepared machine: %v", err)
			}
			if _, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p1", MachineID: m.ID, RequestID: "dedicated", ApprovalRef: "approved"}, "operator"); !errors.Is(err, metal.ErrConflict) {
				t.Fatalf("dedicated writer reserved configured rental stock: %v", err)
			}
		}
		// Simulate the later preparation job's successful clean and node mapping.
		if _, err := db.Pool.Exec(ctx, `UPDATE metal_machines SET stock_state='available',node_uuid=$2 WHERE id=$1`, m.ID, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}

	type result struct {
		lease   metal.Lease
		created bool
		err     error
	}
	start, results := make(chan struct{}), make(chan result, 100)
	for i := range cap(results) {
		go func() {
			<-start
			l, created, err := s.ReserveClass(ctx, fmt.Sprintf("p%d", i%2+1), selection, fmt.Sprintf("order-%d", i), "operator")
			results <- result{l, created, err}
		}()
	}
	close(start)
	winners := make(map[string]metal.Lease)
	var returned metal.Lease
	for range cap(results) {
		r := <-results
		if errors.Is(r.err, metal.ErrConflict) {
			continue
		}
		if r.err != nil || !r.created || r.lease.Mode != metal.Rental || r.lease.State != metal.Reserved {
			t.Fatalf("order result: %+v, created=%t, %v", r.lease, r.created, r.err)
		}
		if _, duplicate := winners[r.lease.MachineID]; duplicate {
			t.Fatal("duplicate machine assignment")
		}
		winners[r.lease.MachineID] = r.lease
		returned = r.lease
	}
	if len(winners) != 3 {
		t.Fatalf("concurrent assignments = %d, want 3", len(winners))
	}
	if err := s.SetProjectISO(ctx, "p1", true); err != nil {
		t.Fatal(err)
	}
	limits, err := s.ProjectLimits(ctx, "p1", 1) // one page from this marker
	if err != nil || len(limits) != 1 || !limits[0].ISO || limits[0].ProjectID != "p1" || limits[0].MaxMachines != 3 {
		t.Fatalf("project limits = %+v, %v", limits, err)
	}
	var held int64
	for _, l := range winners {
		if l.ProjectID == "p1" {
			held++
		}
	}
	if limits[0].Rentals != held {
		t.Fatalf("p1 rents %d machines, the list says %d", held, limits[0].Rentals)
	}
	if _, applied, err := s.Advance(ctx, returned.ID, metal.Transition{ProjectID: returned.ProjectID, Generation: returned.Generation, Revision: returned.Revision, Action: metal.BeginReturn, EvidenceRef: "dedicated-only"}, "operator"); !errors.Is(err, metal.ErrConflict) || applied {
		t.Fatalf("Stage A transition reached rental: applied=%t, %v", applied, err)
	}

	m, err := s.Machine(ctx, returned.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	set := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	set(`UPDATE metal_leases SET assignment_state='returning' WHERE id=$1`, returned.ID)
	set(`UPDATE metal_machines SET stock_state='cleaning' WHERE id=$1`, m.ID)
	set(`INSERT INTO metal_deliveries VALUES ($1,$2,$3,$4,'isolated')`, returned.ID, selection.Site, m.NodeUUID, uuid.NewString())
	const ip, addressID = "198.51.100.20", "service/vnet/198.51.100.20"
	binding := metal.NetworkBinding{LeaseID: returned.ID, NetworkRequest: metal.NetworkRequest{ProjectID: returned.ProjectID, Generation: returned.Generation, IP: ip, ServiceID: "service", VNet: "vnet"}}
	set(`INSERT INTO metal_network_bindings VALUES ($1,'service','vnet',$2)`, returned.ID, binding)
	if _, err := db.C("pvePublicIp").InsertOne(ctx, pgdoc.M{"_id": addressID, "projectId": returned.ProjectID, "serviceId": "service", "networkId": "vnet", "ip": ip, "serverId": "other-owner", "nic": metal.AddressNIC}); err != nil {
		t.Fatal(err)
	}
	if err := metal.FinishRentalReturnForTest(s, ctx, returned); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("return released a foreign hold: %v", err)
	}
	var phase metal.DeliveryPhase
	if err := db.Pool.QueryRow(ctx, `SELECT phase FROM metal_deliveries WHERE lease_id=$1`, returned.ID).Scan(&phase); err != nil || phase != metal.Isolated {
		t.Fatalf("failed release changed phase: %s, %v", phase, err)
	}
	if id, err := s.BlockingNetwork(ctx, "service", "vnet"); err != nil || id != returned.ID {
		t.Fatalf("returning hold = %q, %v", id, err)
	}
	if _, err := db.C("pvePublicIp").SetByID(ctx, addressID, pgdoc.M{"serverId": metal.AddressOwner(returned.ID)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := metal.FinishRentalReturnForTest(s, ctx, returned); err != nil {
		t.Fatal(err)
	}
	if id, err := s.BlockingNetwork(ctx, "service", "vnet"); err != nil || id != "" {
		t.Fatalf("returned lease still holds network: %q, %v", id, err)
	}
	if m, err := s.Machine(ctx, m.ID); err != nil || m.StockState != metal.StockAvailable {
		t.Fatalf("returned machine not available: %+v, %v", m, err)
	}
	var doc pgdoc.M
	if found, err := db.C("pvePublicIp").Get(ctx, addressID, &doc); err != nil || found {
		t.Fatalf("owned address was not released: %t, %v", found, err)
	}
	if err := s.SetProjectLimit(ctx, returned.ProjectID, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReserveClass(ctx, returned.ProjectID, selection, "blocked", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("zero limit did not block stock admission: %v", err)
	}
	if prior, created, err := s.ReserveClass(ctx, returned.ProjectID, selection, returned.RequestID, "operator"); err != nil || created || prior.ID != returned.ID || prior.State != metal.Returned {
		t.Fatalf("return order replay: %+v, %t, %v", prior, created, err)
	}
	changed := selection
	changed.Class = "other"
	if _, _, err := s.ReserveClass(ctx, returned.ProjectID, changed, returned.RequestID, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("request-key reuse with a different class: %v", err)
	}
	if err := s.SetProjectLimit(ctx, returned.ProjectID, 3); err != nil {
		t.Fatal(err)
	}
	next, created, err := s.ReserveClass(ctx, returned.ProjectID, selection, "new-order", "operator")
	if err != nil || !created || next.ID == returned.ID || next.MachineID != m.ID || next.Generation <= returned.Generation {
		t.Fatalf("new assignment = %+v, %t, %v", next, created, err)
	}
	set(`INSERT INTO metal_deliveries VALUES ($1,$2,$3,$4,'awaiting_boot_proof')`, next.ID, selection.Site, m.NodeUUID, uuid.NewString())
	if err := metal.FinishRentalReturnForTest(s, ctx, returned); err != nil {
		t.Fatalf("return replay after reassignment: %v", err)
	}
	if m, err := s.Machine(ctx, m.ID); err != nil || m.StockState != metal.StockLeased {
		t.Fatalf("return replay disturbed new assignment: %+v, %v", m, err)
	}
}
