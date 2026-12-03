//go:build integration

package project

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// The create's record, its removal with the server, and the row's stamp, on real PostgreSQL: the record a create
// writes names the server, its uuid and who asked; a server's row shows deny only for its own provider and vmid.
func TestServerEgressRecordAndStamp(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("egress"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	h := &Handler{cloud: cloud.NewRepo(db)}
	es, proj := &externalservice.ExternalService{ID: "pve"}, &Project{ID: "p1"}

	if err := h.egressCreateStep(es, proj, &user.User{Sub: "alice"})(ctx, 101, "uuid-101"); err != nil {
		t.Fatal(err)
	}
	var rec serverEgress
	if found, err := egressStore(db).Get(ctx, "pve/101", &rec); err != nil || !found ||
		rec.ServiceID != "pve" || rec.ProjectID != "p1" || rec.ServerID != "101" || rec.VMUUID != "uuid-101" || rec.By != "alice" || !rec.Enforced {
		t.Fatalf("the create's record: %v %v %+v", found, err, rec)
	}
	// The same vmid on another provider is another server.
	if err := egressStore(db).Upsert(ctx, "other/102", &serverEgress{ID: "other/102", ServiceID: "other", ProjectID: "p1", ServerID: "102"}); err != nil {
		t.Fatal(err)
	}
	row := func(svc, ext string) *cloud.CloudResource {
		return &cloud.CloudResource{ServiceID: svc, ExternalID: ext, Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"egressEnforced": "stale"}}}
	}
	rows := []*cloud.CloudResource{row("pve", "101"), row("pve", "102"), row("other", "102"),
		{ServiceID: "pve", ExternalID: "gaaa", Type: cloud.TypeSecurityGroup, Data: map[string]any{"securityGroup": map[string]any{}}}}
	h.stampServerEgress(ctx, "p1", rows)
	want := [][2]any{{"deny", true}, {"allow", nil}, {"deny", false}}
	for i, w := range want {
		srv := rows[i].Data["server"].(map[string]any)
		if got := [2]any{srv["egressPolicy"], srv["egressEnforced"]}; got != w {
			t.Errorf("row %s/%s: %v, want %v", rows[i].ServiceID, rows[i].ExternalID, got, w)
		}
	}
	if _, stamped := rows[3].Data["securityGroup"].(map[string]any)["egressPolicy"]; stamped {
		t.Error("a group's row was stamped")
	}

	h.forgetEgress(ctx, "pve", "101")
	if found, _ := egressStore(db).Get(ctx, "pve/101", &rec); found {
		t.Fatal("the record outlived its server")
	}
	// A sync pass that listed the record before the server was set back to allow reads it again under the lock: it
	// finds none, and neither writes the server (no Proxmox here) nor brings the record back.
	stale := serverEgress{ID: "pve/101", ServiceID: "pve", ProjectID: "p1", ServerID: "101", VMUUID: "uuid-101", Enforced: true}
	if err := reconcileOneEgress(ctx, db, nil, nil, stale, time.Now()); err != nil {
		t.Fatal(err)
	}
	if found, _ := egressStore(db).Get(ctx, "pve/101", &rec); found {
		t.Fatal("a pass with a stale list brought the record back")
	}
}
