//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// A snapshot is ready and billed in one write. When its storage row cannot be saved it stays in progress, and the job of the
// next minute finishes it. A ready one that an older version left without its row, or with a size that is too small, is put
// right by the same job.
func TestSnapshotIsNeverReadyWithoutItsStorageRow(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	status := func() string {
		t.Helper()
		var doc struct{ Builds []struct{ Status string } }
		if ok, err := f.db.C("sandbox_templates").FindOne(ctx, pgdoc.M{"name": "keep"}, &doc); err != nil || !ok || len(doc.Builds) != 1 {
			t.Fatal(ok, err, doc)
		}
		return doc.Builds[0].Status
	}
	row := func(when string) cloud.CloudResource {
		t.Helper()
		rows := f.snapshotRows("pa")
		if len(rows) != 1 {
			t.Fatalf("%s: %d storage rows, want 1", when, len(rows))
		}
		return rows[0]
	}
	id := f.e2bCreate(key)
	exec(`CREATE FUNCTION refuse_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	exec(`CREATE TRIGGER refuse_row BEFORE INSERT ON "cloudResource" FOR EACH ROW WHEN (NEW.doc->>'type' = 'SANDBOX_SNAPSHOT') EXECUTE FUNCTION refuse_row()`)
	pc.hold = true
	if c, b := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"keep"}`); c != http.StatusCreated {
		t.Fatal(c, b)
	}
	pc.release()
	f.h.SyncSandboxBuilds(ctx)
	if got := status(); got != sandbox.BuildBuilding {
		t.Fatalf("the snapshot is %s without a storage row", got)
	}
	exec(`DROP TRIGGER refuse_row ON "cloudResource"`)
	f.h.SyncSandboxBuilds(ctx)
	if got := status(); got != sandbox.BuildReady {
		t.Fatalf("the snapshot is %s after the next pass", got)
	}
	first := row("after the next pass")
	size, _ := first.Data["sizeGB"].(float64)
	if size <= 0 {
		t.Fatalf("the row has no size: %v", first.Data)
	}

	if _, err := f.db.C("cloudResource").SetByID(ctx, first.ID, pgdoc.M{"data.sizeGB": size / 2, "data.createdAt": "2026-11-01T00:00:00Z"}, nil); err != nil {
		t.Fatal(err)
	}
	f.h.SyncSandboxBuilds(ctx)
	if got := row("a size that is too small"); got.ID != first.ID || got.Data["sizeGB"] != size || got.Data["createdAt"] != "2026-11-01T00:00:00Z" {
		t.Fatalf("not put right, or a new start: %v, want %v GB", got.Data, size)
	}
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	f.h.SyncSandboxBuilds(ctx)
	row("a row that was lost")

	// A deletion ends the rows before the snapshots: the job does not bring one back in between.
	if _, err := f.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"type": cloud.TypeSandboxSnapshot}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": project.StatusDeleteInProgress}, nil); err != nil {
		t.Fatal(err)
	}
	f.h.SyncSandboxBuilds(ctx)
	if n := len(f.snapshotRows("pa")); n != 0 {
		t.Fatalf("%d storage rows in a project that is being deleted", n)
	}
}
