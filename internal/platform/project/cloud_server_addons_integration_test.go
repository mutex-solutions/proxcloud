//go:build integration

package project

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The refresh after a portal action reads the server's snapshots and protection best-effort. A failed read used to
// leave the row without them, which now would end them on the bill: the row keeps what it had until a read can tell.
func TestPVEServerRefreshEndsAddonsOnlyOnAGoodRead(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("srv"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	bad, body := "", "" // the read (a path suffix) that goes wrong, and its 200 answer ("": a 500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bad != "" && strings.HasSuffix(r.URL.Path, bad) {
			if body == "" {
				w.WriteHeader(http.StatusInternalServerError)
			}
			fmt.Fprint(w, body)
			return
		}
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "GET /cluster/resources":
			fmt.Fprint(w, `{"data":[{"id":"qemu/111","type":"qemu","vmid":111,"node":"pve","name":"web","status":"stopped","pool":"pc-p1","template":0,"tags":"proxcloud","maxcpu":2,"maxmem":4294967296,"maxdisk":21474836480}]}`)
		case "GET /nodes/pve/qemu/111/status/current":
			fmt.Fprint(w, `{"data":{"status":"stopped","qmpstatus":"stopped","name":"web","vmid":111}}`)
		case "GET /nodes/pve/qemu/111/config":
			fmt.Fprint(w, `{"data":{"name":"web","tags":"proxcloud","scsi0":"local-lvm:vm-111-disk-0,size=20G"}}`)
		case "GET /nodes/pve/qemu/111/snapshot":
			fmt.Fprint(w, `{"data":[{"name":"current"}]}`)
		case "GET /cluster/replication":
			fmt.Fprint(w, `{"data":[]}`)
		default:
			t.Errorf("reached PVE: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
		}
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cloud: cloud.NewRepo(db)}
	started := time.Now().UTC().Add(-time.Minute)
	stamp := started.Format(time.RFC3339)
	cr, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "111",
		Data: map[string]any{"server": map[string]any{"name": "web", "status": "ACTIVE",
			"snapshots":  map[string]any{"diskGb": 20, "items": []any{map[string]any{"name": "s1", "createdAt": stamp}}},
			"protection": map[string]any{"state": "active", "diskGb": 20, "since": stamp}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name, bad, body        string
		snapshots, protections bool // still on the row
		ended                  int
	}{
		{"snapshot read fails", "/snapshot", "", true, false, 1},
		{"snapshot read says nothing", "/snapshot", `{"data":null}`, true, false, 1},
		{"both readable", "", "", false, false, 2},
	} {
		bad, body = step.bad, step.body
		h.pveRefreshServerRow(ctx, ps, &Project{ID: "p1"}, cr)
		checkAddons(t, h, cr.ID, started, step.name, step.snapshots, step.protections, step.ended)
	}

	cr.Data["server"].(map[string]any)["protection"] = map[string]any{"state": "active", "diskGb": 20, "since": time.Now().UTC().Format(time.RFC3339)}
	if cr, err = h.cloud.Insert(ctx, cr); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name, bad, body string
		protection      bool
		ended           int
	}{
		{"protection read fails", "/cluster/replication", "", true, 2},
		{"protection read says nothing", "/cluster/replication", `{"data":null}`, true, 2},
		{"protection readable", "", "", false, 3},
	} {
		bad, body = step.bad, step.body
		h.pveRefreshServerRow(ctx, ps, &Project{ID: "p1"}, cr)
		checkAddons(t, h, cr.ID, started, step.name, false, step.protection, step.ended)
	}
}

func checkAddons(t *testing.T, h *Handler, id string, since time.Time, when string, snapshots, protection bool, ended int) {
	t.Helper()
	row, err := h.cloud.FindByID(context.Background(), id)
	if err != nil || row == nil {
		t.Fatalf("%s: stored row: %v", when, err)
	}
	server, _ := row.Data["server"].(map[string]any)
	if server["status"] != "SHUTOFF" {
		t.Fatalf("%s: the row was not refreshed: %v", when, server)
	}
	if (server["snapshots"] != nil) != snapshots || (server["protection"] != nil) != protection {
		t.Errorf("%s: snapshots %v, protection %v on the row; want %v, %v", when, server["snapshots"], server["protection"], snapshots, protection)
	}
	if got, err := h.cloud.FindArchivedSince(context.Background(), "p1", "svc", since); err != nil || len(got) != ended {
		t.Errorf("%s: %d ended lifetimes on record (%v), want %d", when, len(got), err, ended)
	}
}
