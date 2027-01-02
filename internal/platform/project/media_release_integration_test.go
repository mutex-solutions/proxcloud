//go:build integration

package project

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

// The teardown frees the discs of every server of the project, also of one whose row the sync archived earlier: else the disc
// cannot be removed and the project's deletion never ends. A catalog disc that a server of another project still uses does
// not hold it up.
func TestTeardownReleasesTheDiscsOfRetiredServers(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/cluster/resources":
			_, _ = w.Write([]byte(`{"data":[{"id":"qemu/8","type":"qemu","vmid":8,"node":"pve1","pool":"pc-p2","name":"db"}]}`))
		case "/api2/json/nodes/pve1/qemu/8/config":
			_, _ = w.Write([]byte(`{"data":{"name":"db","sata4":"iso:iso/pc-catalog-1.iso,media=cdrom"}}`))
		case "/api2/json/nodes/pve1/qemu/8/pending":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.mediaRepo = media.NewRepo(db)
	if err := h.mediaRepo.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	ps, err := h.pveFor(nil)
	if err != nil {
		t.Fatal(err)
	}
	ps.Media = h.mediaRepo
	var ids []string
	for _, vmid := range []string{"101", "102"} {
		cr, err := h.cloud.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ServiceID: "svc", ProjectID: "p1", ExternalID: vmid})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, cr.ID)
		if vmid == "101" {
			if err := h.cloud.DeleteAndArchive(ctx, cr, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.mediaRepo.Insert(ctx, &media.Row{ID: "disc", ServiceID: "svc", ProjectID: "p1", State: media.Ready, Volume: "iso:iso/pc-disc-1.iso", UsedBy: ids}); err != nil {
		t.Fatal(err)
	}
	if err := h.mediaRepo.Insert(ctx, &media.Row{ID: "catalog", ServiceID: "svc", State: media.Ready, Volume: "iso:iso/pc-catalog-1.iso", UsedBy: append([]string{"other"}, ids...)}); err != nil {
		t.Fatal(err)
	}
	if err := h.releaseProjectDiscs(ctx, ps, "svc", "p1"); err != nil {
		t.Fatal(err)
	}
	if row, err := h.mediaRepo.Get(ctx, "svc", "p1", "disc"); err != nil || row.HasClaims() {
		t.Fatalf("claims left: %v %v", row.UsedBy, err)
	}
	if row, err := h.mediaRepo.Get(ctx, "svc", "", "catalog"); err != nil || len(row.UsedBy) != 1 || row.UsedBy[0] != "other" {
		t.Fatalf("claims on the catalog disc: %v %v, want the other project's alone", row.UsedBy, err)
	}
}
