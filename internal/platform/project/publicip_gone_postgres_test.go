package project

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func goneAddress(projectID, server string, at time.Time) PublicIP {
	return PublicIP{ID: "s/vmbr1/198.51.100.5", ServiceID: "s", NetworkID: "vmbr1", IP: "198.51.100.5", Prefix: 24,
		ProjectID: projectID, ServerID: server, NIC: publicNIC, VMGone: true, CreatedAt: &at}
}

// While one replica waits for the share access of a deleted server's project, another frees the address, and it is given
// out and marked again. The first replica has proved nothing about that allocation and leaves it.
func TestReleaseGoneLeavesALaterAllocation(t *testing.T) {
	ctx := t.Context()
	r := NewPublicIPRepo(projectPostgresDB(t, "gone"))
	at := time.Now().UTC().Add(-time.Hour)
	for name, later := range map[string]PublicIP{
		"another project":                  goneAddress("p2", "102", at.Add(time.Minute)),
		"the same project":                 goneAddress("p1", "102", at.Add(time.Minute)),
		"the same server, a moment later":  goneAddress("p1", "101", at.Add(time.Nanosecond)),
		"another project at the same time": goneAddress("p2", "101", at),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := r.col.DeleteMany(ctx, pgdoc.M{}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.col.InsertOne(ctx, goneAddress("p1", "101", at)); err != nil {
				t.Fatal(err)
			}
			r.guard = func(_ context.Context, projectID string, rows []PublicIP, release func() error) error {
				if projectID != "p1" || len(rows) != 1 {
					t.Errorf("guard of %s over %v", projectID, rows)
				}
				if err := r.col.Upsert(ctx, later.ID, later); err != nil {
					return err
				}
				return release()
			}
			if err := r.ReleaseGone(ctx, "s", "p1"); err != nil {
				t.Fatal(err)
			}
			var left PublicIP
			if found, err := r.col.Get(ctx, later.ID, &left); err != nil || !found || left.ProjectID != later.ProjectID || left.ServerID != later.ServerID {
				t.Fatalf("the later allocation: %v %v %+v", found, err, left)
			}
			r.guard = nil
			if err := r.ReleaseGone(ctx, "s", later.ProjectID); err != nil {
				t.Fatal(err)
			}
			if n, err := r.col.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
				t.Fatalf("a marked address stays: %d %v", n, err)
			}
		})
	}
}

// A mark that the database refuses is no reason to keep an address that can go, and one that cannot go is marked as soon
// as the database takes it, without another delete.
func TestReleaseOfAnUnmarkedAddress(t *testing.T) {
	defer func(d time.Duration) { markRetryWait = d }(markRetryWait)
	markRetryWait = 50 * time.Millisecond
	ctx := t.Context()
	db := projectPostgresDB(t, "unmarked")
	r := NewPublicIPRepo(db)
	insert := func() {
		t.Helper()
		a := goneAddress("p1", "101", time.Now().UTC().Add(-time.Hour))
		a.VMGone = false
		if _, err := r.col.InsertOne(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	insert()
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
		CREATE TRIGGER no BEFORE UPDATE ON "pvePublicIp" FOR EACH ROW EXECUTE FUNCTION no()`); err != nil {
		t.Fatal(err)
	}
	marked := func() (rows, marked int64) {
		t.Helper()
		rows, err := r.col.Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		if marked, err = r.col.Count(ctx, pgdoc.M{"vmGone": true}); err != nil {
			t.Fatal(err)
		}
		return rows, marked
	}
	if err := r.ReleaseServerBefore(ctx, "s", "p1", "101", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rows, _ := marked(); rows != 0 {
		t.Fatal("the address stays, although only its mark was refused")
	}

	insert()
	busy := errors.New("busy")
	r.guard = func(context.Context, string, []PublicIP, func() error) error { return busy }
	if err := r.ReleaseServerBefore(ctx, "s", "p1", "101", time.Now().UTC()); !errors.Is(err, busy) || errors.Is(err, errReleaseLater) {
		t.Fatalf("an address neither marked nor released: %v", err)
	}
	if rows, n := marked(); rows != 1 || n != 0 {
		t.Fatalf("%d rows, %d marked", rows, n)
	}
	if _, err := db.Pool.Exec(ctx, `DROP TRIGGER no ON "pvePublicIp"`); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, n := marked(); n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the address was not marked once the database took it")
		}
	}
	r.guard = nil
	if err := r.ReleaseGone(ctx, "s", "p1"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := marked(); rows != 0 {
		t.Fatal("the marked address stays")
	}
}

// An address that an app has on record waits for the app's delete: it is not marked with the other addresses of its
// destroyed VM, so it stays the app's in the list and on the bill until then.
func TestReleaseLeavesTheAddressOfAnApp(t *testing.T) {
	ctx := t.Context()
	db := projectPostgresDB(t, "appheld")
	r := NewPublicIPRepo(db)
	public := goneAddress("p1", "101", time.Now().UTC().Add(-time.Hour))
	public.VMGone = false
	private := public
	private.ID, private.NetworkID, private.IP, private.NIC = "s/v1/10.0.0.5", "v1", "10.0.0.5", privateNIC
	for _, a := range []PublicIP{public, private} {
		if _, err := r.col.InsertOne(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	held := []appAddress{{ID: public.ID, CreatedAt: *public.CreatedAt}}
	app := &cloud.CloudResource{ProjectID: "p1", ServiceID: "s", ExternalID: "app-a1", Type: cloud.TypeApp, Data: map[string]any{}}
	if err := setAppRow(app, &appRow{ID: "a1", Roles: []appRole{{Addresses: held}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cloud.NewRepo(db).Insert(ctx, app); err != nil {
		t.Fatal(err)
	}
	busy := errors.New("busy")
	r.leave = func(context.Context, string, string, []string) error { return busy }
	if err := r.ReleaseServerBefore(ctx, "s", "p1", "101", time.Now().UTC()); !errors.Is(err, errReleaseLater) {
		t.Fatalf("release while the member sets are busy: %v", err)
	}
	if rows, err := r.ForServer(ctx, "s", "101"); err != nil || len(rows) != 1 || rows[0].ID != public.ID {
		t.Fatalf("unmarked: %+v %v, want the app's address alone", rows, err)
	}
	r.leave = nil
	if err := r.ReleaseGone(ctx, "s", "p1"); err != nil {
		t.Fatal(err)
	}
	if rows, err := r.ForProject(ctx, "s", "p1"); err != nil || len(rows) != 1 || rows[0].ID != public.ID {
		t.Fatalf("left: %+v %v, want the app's address alone", rows, err)
	}
	if err := r.ReleaseExact(ctx, "p1", "", held); err != nil {
		t.Fatal(err)
	}
	if n, err := r.col.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("the app's delete left %d addresses: %v", n, err)
	}
}
