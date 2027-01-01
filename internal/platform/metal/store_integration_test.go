package metal_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func metalDB(t *testing.T) (context.Context, *pgdoc.DB) {
	t.Helper()
	dsn := cmp.Or(os.Getenv("METAL_TEST_PG"), os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")) // the second is set in CI
	if dsn == "" {
		t.Skip("set METAL_TEST_PG to an owned disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	base, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close(context.Background()) })
	schema := pgx.Identifier{"metal_test_" + pgdoc.NewID()}.Sanitize()
	if _, err := base.Pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := base.Pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	pgcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pgcfg.ConnConfig.RuntimeParams["search_path"] = schema
	pgcfg.MaxConns = 16 // Keep the concurrent order test below PostgreSQL's connection cap.
	pool, err := pgxpool.NewWithConfig(ctx, pgcfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// pgdoc.Connect put it into the public schema, which is not on this pool's path.
	if _, err := pool.Exec(ctx, `CREATE FUNCTION pgdoc_ts(text) RETURNS timestamptz LANGUAGE sql IMMUTABLE AS 'SELECT $1::timestamptz'`); err != nil {
		t.Fatal(err)
	}
	return ctx, &pgdoc.DB{Pool: pool}
}

func metalFixture(t *testing.T) (context.Context, *pgdoc.DB, *metal.Store, *project.Repo, *project.Service) {
	t.Helper()
	ctx, db := metalDB(t)
	m := metal.New(db)
	if err := m.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Ensure(ctx); err != nil {
		t.Fatalf("repeat schema installation: %v", err)
	}
	p := project.NewRepo(db)
	if err := p.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	p.SetMetalBlockingLease(m.BlockingLease)
	return ctx, db, m, p, project.NewService(p, nil, nil, nil, nil)
}

func metalProject(t *testing.T, ctx context.Context, db *pgdoc.DB, id string) {
	t.Helper()
	if _, err := db.C("project").InsertOne(ctx, pgdoc.M{"_id": id, "status": project.StatusEnabled}); err != nil {
		t.Fatal(err)
	}
}

func metalEnrollment(n int) metal.Enrollment {
	return metal.Enrollment{
		Identity: metal.Identity{Site: "site", Serial: fmt.Sprintf("chassis-%d", n), SystemID: "System.Embedded.1",
			DataMAC: fmt.Sprintf("02:00:00:00:00:%02x", n), DiskSerials: []string{fmt.Sprintf("disk-%d-b", n), fmt.Sprintf("disk-%d-a", n)},
			Switch: "sw", SwitchPort: fmt.Sprintf("port-%d", n), WireVLAN: n + 2000, ProxmoxNode: "node"},
		QualificationRef: "SITE-QUALIFIED",
	}
}

func metalEnroll(t *testing.T, ctx context.Context, s *metal.Store, n int) metal.Machine {
	t.Helper()
	m, err := s.Enroll(ctx, metalEnrollment(n), "operator")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMetalALifecycleAndDeletionHold(t *testing.T) {
	ctx, db, s, repo, projectSvc := metalFixture(t)
	metalProject(t, ctx, db, "p")
	metalProject(t, ctx, db, "other")
	m := metalEnroll(t, ctx, s, 1)
	duplicate := metalEnrollment(2)
	duplicate.Identity.DiskSerials[0] = m.Identity.DiskSerials[0]
	if _, err := s.Enroll(ctx, duplicate, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("shared disk enrollment: %v", err)
	}
	m2 := metalEnroll(t, ctx, s, 2) // failed disk insert rolled back the rest of enrollment
	in := metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req-1", ApprovalRef: "APPROVED-1"}
	l, created, err := s.Reserve(ctx, in, "operator")
	if err != nil || !created || l.State != metal.Reserved || l.Generation <= 0 || l.Revision != 1 {
		t.Fatalf("reserve: %+v %v %v", l, created, err)
	}
	if again, created, err := s.Reserve(ctx, in, "operator"); err != nil || created || again.ID != l.ID {
		t.Fatalf("repeat reserve: %+v %v %v", again, created, err)
	}
	bad := in
	bad.MachineID = m2.ID
	if _, _, err := s.Reserve(ctx, bad, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("different payload with same request ID: %v", err)
	}
	bad.RequestID = "req-2"
	if _, _, err := s.Reserve(ctx, bad, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("project got a second active lease: %v", err)
	}
	blocked := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), l.ID) {
			t.Fatalf("deletion did not identify holding lease %s: %v", l.ID, err)
		}
	}
	blocked(projectSvc.ScheduleDeletionByOperator(ctx, "p", project.StatusEnabled))
	_, _, err = projectSvc.DeleteNowIdempotent(ctx, "p")
	blocked(err)
	blocked(repo.Delete(ctx, "p"))
	if p, err := projectSvc.GetProjectByID(ctx, "p"); err != nil || p.Status != project.StatusEnabled {
		t.Fatalf("blocked deletion mutated project: %+v %v", p, err)
	}
	// Also simulate a legacy deletion write that bypassed the fence. The sweep
	// must not final-bill, cascade, or remove this project.
	past := time.Now().Add(-time.Hour)
	if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": project.StatusDeleteInProgress, "scheduledForDeletionAt": past}, nil); err != nil {
		t.Fatal(err)
	}
	job := project.NewDeletionJob(repo, nil, nil)
	job.SetFinalCharger(func(context.Context, *project.Project) error { t.Fatal("charged a held project"); return nil })
	if count, err := job.ExecuteAll(ctx); count != 0 || err != nil {
		t.Fatalf("held sweep = %d, %v", count, err)
	}
	if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	handover := metal.Transition{ProjectID: in.ProjectID, Generation: l.Generation, Revision: 1, Action: metal.VerifyHandover, EvidenceRef: "OPS-1",
		Observation: &metal.Observation{Identity: m.Identity, ForwardingClosed: true, PoweredOff: true, PreviousPathGone: true}}
	if _, _, err := s.Advance(ctx, l.ID, handover, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("disabled handover: %v", err)
	}
	if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
		t.Fatal(err)
	}
	wrong := handover
	wrong.Generation++
	if _, _, err := s.Advance(ctx, l.ID, wrong, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("wrong generation: %v", err)
	}
	wrong = handover
	wrong.ProjectID = "other"
	if _, _, err := s.Advance(ctx, l.ID, wrong, "operator"); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("wrong project: %v", err)
	}
	advance := func(in metal.Transition, state metal.State) {
		t.Helper()
		got, applied, err := s.Advance(ctx, l.ID, in, "operator")
		if err != nil || !applied || got.State != state || got.Revision != in.Revision+1 || got.RecordedBy != "operator" {
			t.Fatalf("advance %s: %+v %v %v", in.Action, got, applied, err)
		}
	}
	advance(handover, metal.HandoverVerified)
	advance(metal.Transition{ProjectID: "p", Generation: l.Generation, Revision: 2, Action: metal.Quarantine, EvidenceRef: "OPS-2"}, metal.Quarantined)
	if got, applied, err := s.Advance(ctx, l.ID, handover, "other-operator"); err != nil || applied || got.State != metal.HandoverVerified || got.RecordedBy != "operator" {
		t.Fatalf("historical replay = %+v %v %v", got, applied, err)
	}
	blocked(projectSvc.ScheduleDeletionByOperator(ctx, "p", project.StatusEnabled))
	advance(metal.Transition{ProjectID: "p", Generation: l.Generation, Revision: 3, Action: metal.BeginReturn, EvidenceRef: "OPS-3"}, metal.Returning)
	retire := handover
	retire.Revision, retire.Action, retire.EvidenceRef = 4, metal.Retire, "OPS-4"
	retire.Observation.SanitizationRefs = map[string]string{m.Identity.DiskSerials[0]: "SAN-1"}
	if _, _, err := s.Advance(ctx, l.ID, retire, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("missing disk evidence: %v", err)
	}
	retire.Observation.SanitizationRefs[m.Identity.DiskSerials[1]] = "SAN-2"
	advance(retire, metal.Retired)
	if rr, err := s.Receipts(ctx, l.ID, 0, 10); err != nil || len(rr) != 4 || rr[3].State != metal.Retired {
		t.Fatalf("receipt history: %+v %v", rr, err)
	}
	if err := projectSvc.ScheduleDeletionByOperator(ctx, "p", project.StatusEnabled); err != nil {
		t.Fatalf("retirement did not release deletion hold: %v", err)
	}
	bad = metal.Reservation{ProjectID: "other", MachineID: m.ID, RequestID: "req-3", ApprovalRef: "APPROVED-3"}
	if _, _, err := s.Reserve(ctx, bad, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("retired machine could be reassigned: %v", err)
	}
}

func TestMetalAConcurrentExclusivityAndDeletion(t *testing.T) {
	ctx, db, s, _, projectSvc := metalFixture(t)
	for i := 1; i <= 100; i++ {
		m := metalEnroll(t, ctx, s, i)
		p1, p2 := fmt.Sprintf("first-%d", i), fmt.Sprintf("second-%d", i)
		metalProject(t, ctx, db, p1)
		metalProject(t, ctx, db, p2)
		start := make(chan struct{})
		out := make(chan error, 2)
		reserve := func(id string) {
			<-start
			_, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: id, MachineID: m.ID, RequestID: "req", ApprovalRef: "APPROVED"}, "operator")
			out <- err
		}
		go reserve(p1)
		if i%2 == 0 {
			go reserve(p2)
		} else {
			go func() {
				<-start
				out <- projectSvc.ScheduleDeletionByOperator(ctx, p1, project.StatusEnabled)
			}()
		}
		close(start)
		a, b := <-out, <-out
		if a != nil && b == nil {
			a, b = b, a
		}
		if a != nil || b == nil || !errors.Is(b, metal.ErrConflict) && !strings.Contains(b.Error(), "blocked by Metal lease") && !strings.Contains(b.Error(), "changed meanwhile") {
			t.Fatalf("race %d: want one winner and one conflict, got %v / %v", i, a, b)
		}
		p, err := projectSvc.GetProjectByID(ctx, p1)
		held, herr := s.BlockingLease(ctx, p1)
		if err != nil || herr != nil || p.Deleting() && held != "" {
			t.Fatalf("race %d: inconsistent project or hold: %+v %s %v %v", i, p, held, err, herr)
		}
	}
}

func TestMetalPortIdentityHoldsAddress(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	metalProject(t, ctx, db, "p")
	m := metalEnroll(t, ctx, s, 1)
	l, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req", ApprovalRef: "ok"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "operator", func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.PortIdentity(ctx, l.ID); err != nil || got != nil {
		t.Fatalf("new binding: %v %v", got, err)
	}
	id := pve.MetalPortIdentity{MetalPortSpec: pve.MetalPortSpec{LeaseID: l.ID, ProjectID: "p", Generation: l.Generation, ServiceID: b.ServiceID, Node: m.Identity.ProxmoxNode, ClusterCA: "ca", MAC: m.Identity.DataMAC, WireVLAN: m.Identity.WireVLAN, VNet: b.VNet, CIDR: b.CIDR, IP: b.IP, Gateway: b.Gateway}, Pool: pve.MetalPortPool, VMID: 210, UUID: "21259988-4acf-4321-84c3-d364c4ef8054", Stamp: "123", Disks: map[string]string{"scsi0": "disks:vm-210-disk-0"}}
	if err := s.SavePortIdentity(ctx, id); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("before handover: %v", err)
	}
	obs := &metal.Observation{Identity: m.Identity, PoweredOff: true, ForwardingClosed: true, PreviousPathGone: true}
	step := func(action metal.Action, rev int64, o *metal.Observation) error {
		_, _, err := s.Advance(ctx, l.ID, metal.Transition{ProjectID: "p", Generation: l.Generation, Revision: rev, Action: action, EvidenceRef: string(action), Observation: o}, "operator")
		return err
	}
	if err := step(metal.VerifyHandover, 1, obs); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePortIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	other := id
	other.UUID = "another"
	if err := s.SavePortIdentity(ctx, other); !errors.Is(err, metal.ErrConflict) {
		t.Fatal("overwrote assignment", err)
	}
	if err := s.ForgetPortIdentity(ctx, other); !errors.Is(err, metal.ErrConflict) {
		t.Fatal("forgot wrong assignment", err)
	}
	if got, err := metal.New(db).PortIdentity(ctx, l.ID); err != nil || !reflect.DeepEqual(got, &id) {
		t.Fatalf("restart: %v %v", got, err)
	}
	if err := step(metal.BeginReturn, 2, nil); err != nil {
		t.Fatal(err)
	}
	obs.SanitizationRefs = map[string]string{m.Identity.DiskSerials[0]: "SAN-1", m.Identity.DiskSerials[1]: "SAN-2"}
	if err := step(metal.Retire, 3, obs); !errors.Is(err, metal.ErrConflict) {
		t.Fatal("retired with port", err)
	}
	if err := s.ForgetPortIdentity(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := step(metal.Retire, 3, obs); err != nil {
		t.Fatal(err)
	}
}
