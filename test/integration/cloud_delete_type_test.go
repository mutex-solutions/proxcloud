//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A delete that names a type takes only a row of that type: a security group's id sent as a server's answers 409, a
// type that is not the name of one answers 400, and neither reaches Proxmox. With the row's own type it deletes.
func TestCloudDeleteRefusesAnotherType(t *testing.T) {
	fake := &groupUsersPVE{refs: map[int]bool{}}
	g, _ := newSGRigOn(t, fake.service(t))
	del := func(query string) (int, string) {
		req := httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+g.rowID+query, nil)
		req = req.WithContext(httpx.WithRC(context.Background(), &httpx.RequestContext{Sub: "owner-sub"}))
		w := httptest.NewRecorder()
		g.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	if code, body := del("?type=SERVER"); code != http.StatusConflict || !strings.Contains(body, "SECURITY_GROUP") || len(fake.writes) != 0 {
		t.Fatalf("delete of a security group as a server: %d %s, wrote %v, want 409 and no write", code, body, fake.writes)
	}
	for _, query := range []string{"?type=", "?type=security_group"} {
		if code, body := del(query); code != http.StatusBadRequest || len(fake.writes) != 0 {
			t.Fatalf("delete with %s: %d %s, wrote %v, want 400 and no write", query, code, body, fake.writes)
		}
	}
	if code, body := del("?type=SECURITY_GROUP"); code != http.StatusAccepted || len(fake.writes) != 1 {
		t.Fatalf("delete of a security group as a security group: %d %s, wrote %v", code, body, fake.writes)
	}
}
