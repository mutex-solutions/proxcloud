//go:build integration

package integration

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A lock that a dead task left is named to the operator: on the provider's page, in the audit trail and in the metrics,
// once every sample of five minutes has seen it with no task at work. A backup that runs is never named, and billing goes on.
func TestLockLeftByADeadTaskIsNamed(t *testing.T) {
	ctx := t.Context()
	locked, fine := &meterVM{id: 101, node: "n1", status: "stopped"}, &meterVM{id: 102, node: "n1", status: "running"}
	s := newMeterSite(t, oct(10, 10, 0), locked, fine)
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	h := admin.NewHandler(admin.NewRepo(s.db), nil, nil, nil, nil, nil, s.cloud, nil, nil, nil, "", "", "")
	router := chi.NewRouter()
	h.Routes(router)
	page := func() (locks []map[string]any) {
		t.Helper()
		req := httptest.NewRequest("GET", "/admin/service/svc-x", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub"})))
		var out struct {
			Data struct {
				LeftLocks     []map[string]any `json:"leftLocks"`
				MeteringWaits []any            `json:"meteringWaits"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || len(out.Data.MeteringWaits) != 0 {
			t.Fatalf("%d %v %s", w.Code, err, w.Body)
		}
		return out.Data.LeftLocks
	}
	c, reg := metricReadings(s.db.Pool, s.job.Readings(true)...)
	check := func(minute int, want bool) {
		t.Helper()
		s.sample(oct(10, 10, minute))
		locks := page()
		c.Refresh(ctx)
		if n := metricValues(t, reg)["provider_left_locks svc-x"]; (n == 1) != want || (len(locks) == 1) != want {
			t.Fatalf("10:%02d: %d in the metrics, page %v, want named = %v", minute, int(n), locks, want)
		}
		if want && !reflect.DeepEqual(locks[0], map[string]any{"vmid": 101.0, "name": "vm-101", "node": "n1", "lock": "backup",
			"projectId": "p101", "project": "project 101", "since": "2026-10-10T10:12:00Z"}) {
			t.Fatalf("page: %v", locks[0])
		}
	}
	// A long backup: its task is at work, alone or as the site's own job of several VMs.
	locked.lock, s.tasks = "backup", []any{map[string]any{"type": "vzdump", "id": "101", "node": "n1"}}
	check(0, false)
	s.tasks = []any{map[string]any{"type": "vzdump", "id": "", "node": "n1"}}
	check(5, false)
	// The task is gone and the lock stays. A sample that cannot read the tasks starts the time again.
	s.tasks = []any{}
	check(8, false)
	s.tasks = nil
	check(10, false)
	s.tasks = []any{}
	check(12, false)
	check(16, false)
	check(17, true)
	s.tasks = nil // what was announced stays while nothing says otherwise
	check(18, true)
	s.tasks = []any{}
	check(19, true)
	// Nor does a task that came later end it while the VM has the lock: the customer's console, a start that Proxmox refuses,
	// the site's nightly backup job.
	for i, task := range []map[string]any{{"type": "vncproxy", "id": "101"}, {"type": "qmtermproxy", "id": "101"}, {"type": "qmstart", "id": "101"}, {"type": "vzdump", "id": ""}} {
		task["node"] = "n1"
		s.tasks = []any{task}
		check(20+i, true)
	}
	s.tasks = []any{}
	check(24, true)
	s.audits("VM_LOCK_LEFT p101 <nil>")
	s.run(oct(10, 10, 30), oct(10, 11, 0))
	s.wantBilled("the project of the locked VM", locked.profile, s.now, "1")
	locked.lock = ""
	check(61, false)
	s.audits("VM_LOCK_GONE p101 <nil>", "VM_LOCK_LEFT p101 <nil>")
}

// The project of a locked VM is named whatever its status, so that the operator does not take a customer's VM for nobody's.
// Only a VM whose pool belongs to no project of the portal is in none.
func TestLeftLockNamesAProjectThatIsNotEnabled(t *testing.T) {
	ctx := t.Context()
	status := map[string]string{"101": project.StatusEnabled, "102": project.StatusDisabled, "103": project.StatusScheduledForDeletion,
		"104": project.StatusDeleteInProgress, "105": ""}
	var vms []*meterVM
	for id := 101; id <= 105; id++ {
		vms = append(vms, &meterVM{id: id, node: "n1", status: "stopped", lock: "backup"})
	}
	s := newMeterSite(t, oct(10, 10, 0), vms...)
	s.tasks = []any{}
	for id, st := range status {
		if st != "" {
			s.set("project", "p"+id, pgdoc.M{"status": st})
		} else if _, err := s.db.C("project").DeleteMany(ctx, pgdoc.M{"_id": "p" + id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, minute := range []int{0, 2, 4, 6} {
		s.sample(oct(10, 10, minute))
	}
	state, err := s.cloud.MeterState(ctx, "svc-x")
	if err != nil {
		t.Fatal(err)
	}
	for id, st := range status {
		wantID, wantName := "p"+id, "project "+id
		if st == "" {
			wantID, wantName = "", ""
		}
		if l, left := state.LeftLock(id); !left || l.ProjectID != wantID || l.Project != wantName {
			t.Errorf("VM %s of a project with status %q: announced %v, project %q %q", id, st, left, l.ProjectID, l.Project)
		}
	}
}

// The end of a project that waits for something after its VMs are gone says at the project what it waits for.
func TestTeardownNamesWhatHoldsItUpAfterTheVMs(t *testing.T) {
	ctx := t.Context()
	g, _ := unseenRig(t)
	g.hidden = ""
	if _, err := g.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"serviceId": "k8s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{
		pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	discs, rows := media.NewRepo(g.db), cloud.NewRepo(g.db)
	if err := discs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	g.h.SetPVEMedia(discs, "")
	g.ps.Media = discs
	gone, err := rows.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ServiceID: "pve", ProjectID: "p1", ExternalID: "300"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.DeleteAndArchive(ctx, gone, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := discs.Insert(ctx, &media.Row{ID: "disc", ServiceID: "pve", ProjectID: "p1", State: media.Ready, Volume: "iso:iso/pc-disc-1.iso", UsedBy: []string{gone.ID}}); err != nil {
		t.Fatal(err)
	}
	lock, disc := "", `,"sata4":"iso:iso/pc-disc-1.iso,media=cdrom"`
	g.mu.Lock()
	g.answer = func(read string) (string, bool) {
		if strings.HasPrefix(read, "/cluster/resources?type=vm") {
			return `{"data":[{"id":"qemu/8","type":"qemu","vmid":8,"node":"pve1","name":"other","pool":"pc-p2","status":"stopped","lock":"` + lock + `"}]}`, true
		}
		if strings.HasPrefix(read, "/nodes/pve1/qemu/8/config") {
			return `{"data":{"name":"other","lock":"` + lock + `"` + disc + `}}`, true
		}
		return "", false
	}
	g.mu.Unlock()
	teardown := func(as string) (string, string) {
		t.Helper()
		g.mu.Lock()
		lock = as
		g.mu.Unlock()
		_ = g.h.TeardownProject(ctx, "p1")
		p, err := project.NewRepo(g.db).FindByID(ctx, "p1")
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		return p.Status, p.ProvisionFailures["pve"].Message
	}
	if status, why := teardown("backup"); status != project.StatusDeleteInProgress || !strings.Contains(why, "guest 8 on node pve1 has the ISO in its config") {
		t.Fatalf("status %s, reason %q", status, why)
	}
	g.mu.Lock()
	disc = ""
	g.mu.Unlock()
	// The lock of another project's server holds nobody up. The file itself cannot be proved here, and that is said too.
	if status, why := teardown("clone"); status != project.StatusDeleteInProgress || why == "" || strings.Contains(why, "locked") {
		t.Fatalf("status %s, reason %q", status, why)
	}
	if row, err := discs.Get(ctx, "pve", "p1", "disc"); err != nil || row.HasClaims() {
		t.Fatalf("claims left: %v %v", row.UsedBy, err)
	}
	if _, err := g.db.C("pveCustomerMedia").DeleteMany(ctx, pgdoc.M{"projectId": "p1"}); err != nil {
		t.Fatal(err)
	}
	if status, why := teardown("backup"); status != project.StatusDeleted || why != "" {
		t.Fatalf("status %s, reason %q", status, why)
	}
}
