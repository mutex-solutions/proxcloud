//go:build integration

package project

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// A server that a dead task left locked says so, and that trying again does not help. Only a lock that the sampler has
// announced and that the VM still has answers this, and only where the lock is in the way.
func TestActionsOnAServerLeftLocked(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	fake := &buildFake{vms: map[int]*buildFakeVM{101: {name: "web", pool: "pc-p1", status: "stopped", tags: "proxcloud", lock: "backup"}},
		tasks: map[string]int{}, exits: map[string]string{}, holdPower: true}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetServerPowerJobs(jobs)
	h.SetSDNLock(lock.New(db))
	row := powerServerRow(t, ctx, h, "web")
	volume, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Region: "r1", Type: cloud.TypeVolume, ExternalID: "z:vm-101-disk-1",
		Data: map[string]any{"volume": map[string]any{"vmid": 101, "name": "data", "size": 8}}})
	if err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	act := func(cr *cloud.CloudResource, action string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		if !h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, &Project{ID: "p1"}, es, cr, action, map[string]any{}) {
			t.Fatalf("%s was not handled", action)
		}
		return w.Code, w.Body.String()
	}
	const left = "A backup of server web was cut off and left the server locked"
	setLock := func(l cloud.LeftLock) {
		t.Helper()
		l.Node, l.Since = "pve1", time.Now()
		if err := h.cloud.SetMeterFields(ctx, "svc", pgdoc.M{"locks": map[string]cloud.LeftLock{"101": l}}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	setLock(cloud.LeftLock{Lock: "backup"}) // seen once, not announced: a task may be at work
	if _, body := act(row, "START"); strings.Contains(body, left) {
		t.Fatalf("START before the lock is known to be left: %s", body)
	}
	fake.set(func(f *buildFake) { f.vms[101].status = "stopped" }) // the fake starts a locked VM all the same
	setLock(cloud.LeftLock{Lock: "backup", AlertedAt: &now})
	for _, action := range []string{"START", "RESIZE", "CREATE_SNAPSHOT", "DELETE_BACKUP"} {
		if code, body := act(row, action); code != http.StatusConflict || !strings.Contains(body, left) || !strings.Contains(body, "contact support") {
			t.Errorf("%s: %d %s", action, code, body)
		}
	}
	if code, body := act(volume, "DETACH"); code != http.StatusConflict || !strings.Contains(body, left) {
		t.Errorf("detach of its volume: %d %s", code, body)
	}
	for _, cr := range []*cloud.CloudResource{row, volume} {
		if err := h.pveDeleteResource(ctx, es, &Project{ID: "p1"}, cr, false); err == nil || !strings.Contains(err.Error(), left) {
			t.Errorf("delete of the %s: %v", cr.Type, err)
		}
	}
	if err := h.pveDeleteServerResource(ctx, es, &Project{ID: "p1"}, row, false, true, nil); err == nil || !strings.Contains(err.Error(), left) {
		t.Errorf("delete only without backups: %v", err)
	}
	if code, body := act(row, "STOP"); code != http.StatusOK { // it is off
		t.Errorf("STOP of a server that is off: %d %s", code, body)
	}
	fake.set(func(f *buildFake) { f.vms[101].status = "running" })
	if code, body := act(row, "STOP"); code != http.StatusConflict || !strings.Contains(body, left) {
		t.Errorf("STOP of a server that runs: %d %s", code, body)
	}
	// The operator has unlocked it, and the next sample has not come yet.
	fake.set(func(f *buildFake) { f.vms[101].status, f.vms[101].lock = "stopped", "" })
	if code, body := act(row, "START"); code != http.StatusOK {
		t.Errorf("START after the unlock: %d %s", code, body)
	}
}
