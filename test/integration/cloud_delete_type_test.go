//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A delete that names a type takes only a row of that type: a security group's id sent as a server's answers 409, a
// type that is not the name of one answers 400, and neither reaches Proxmox. With the row's own type it deletes.
// A row of another project answers 404 whatever type is named: a 409 would tell that the id exists and what it is.
func TestCloudDeleteRefusesAnotherType(t *testing.T) {
	fake := &groupUsersPVE{refs: map[int]bool{}}
	g, db := newSGRigOn(t, fake.service(t))
	del := func(rowID, query string) (int, string) {
		req := httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+rowID+query, nil)
		req = req.WithContext(httpx.WithRC(context.Background(), &httpx.RequestContext{Sub: "owner-sub"}))
		w := httptest.NewRecorder()
		g.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	if code, body := del(g.rowID, "?type=SERVER"); code != http.StatusConflict || !strings.Contains(body, "SECURITY_GROUP") || len(fake.writes) != 0 {
		t.Fatalf("delete of a security group as a server: %d %s, wrote %v, want 409 and no write", code, body, fake.writes)
	}
	for _, query := range []string{"?type=", "?type=security_group"} {
		if code, body := del(g.rowID, query); code != http.StatusBadRequest || len(fake.writes) != 0 {
			t.Fatalf("delete with %s: %d %s, wrote %v, want 400 and no write", query, code, body, fake.writes)
		}
	}

	repo := cloud.NewRepo(db)
	other, err := repo.Insert(context.Background(), &cloud.CloudResource{ExternalID: "vol-other", ServiceID: "pve", ProjectID: "p2",
		Region: "r1", Type: cloud.TypeVolume, Data: map[string]any{"volume": map[string]any{"name": "data"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"?type=SERVER", "?type=VOLUME"} {
		if code, body := del(other.ID, query); code != http.StatusNotFound || strings.Contains(body, "VOLUME") || len(fake.writes) != 0 {
			t.Fatalf("delete of another project's volume with %s: %d %s, wrote %v, want 404 that names no type", query, code, body, fake.writes)
		}
	}
	if row, err := repo.FindByID(context.Background(), other.ID); err != nil || row == nil {
		t.Fatalf("another project's volume after the refused deletes: %v %v, want it kept", row, err)
	}

	if code, body := del(g.rowID, "?type=SECURITY_GROUP"); code != http.StatusAccepted || len(fake.writes) != 1 {
		t.Fatalf("delete of a security group as a security group: %d %s, wrote %v", code, body, fake.writes)
	}
}
