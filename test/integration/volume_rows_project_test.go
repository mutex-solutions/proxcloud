//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A volid names a VM number, and Proxmox gives a freed number to the next VM of any project. Project pA's VM is gone
// (a cluster worker scaled away, a VM destroyed in Proxmox) and its VOLUME row is still on record when project p1's
// VM takes the number: p1's disk has the volid of pA's row. The two inline writes of VOLUME rows found the row by
// service and volid alone. The one after an action put p1's disk on pA's row (pA read and paid for p1's disk, p1's
// disk had no row); the rename after an attach to another server deleted pA's row, with no history record (#692).
// A write for one project leaves the row of another alone, and the tenant's own action still succeeds.
func TestVolumeRowWritesStayInTheirProject(t *testing.T) {
	ctx := context.Background()
	const sub = "owner-sub"
	const boot, vol = "local-zfs:vm-101-disk-0", "local-zfs:vm-101-disk-1"
	es := &externalservice.ExternalService{ID: "svc"}
	owner, writer := &project.Project{ID: "pA"}, &project.Project{ID: "p1"}

	type rig struct {
		db    *pgdoc.DB
		repo  *cloud.Repo
		h     *project.Handler
		ps    *pve.Service
		stale *cloud.CloudResource // pA's row, as stored
		ids   map[string]string    // p1: volid or VM number → row id
		logs  *bytes.Buffer
		act   func(rowID, body string) *httptest.ResponseRecorder
	}
	// setup seeds pA's stale row under staleID (the disk of a VM pA had on vmid, with another SMBIOS UUID than the VM
	// that has the number now), then p1's rows as a sync leaves them.
	setup := func(t *testing.T, staleID string, vmid int, ps *pve.Service, servers ...int) *rig {
		t.Helper()
		db := freshPG(t)
		orgRepo, billingRepo, users, repo := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), cloud.NewRepo(db)
		esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
		h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
			org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(db), slog.Default()), billingRepo, repo, esSvc, nil, nil, "r")
		h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil })
		router := chi.NewRouter()
		h.Routes(router)
		for coll, doc := range map[string]pgdoc.M{
			"users":                {"sub": sub, "email": "o@example.org"},
			"organization":         {"_id": "o1", "name": "o"},
			"organization_members": {"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}},
			"externalService": {"_id": "svc", "name": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
				"config": pgdoc.M{"provider": "proxmox", "storageProfiles": pgdoc.M{"capacity": pgdoc.M{"storages": pgdoc.M{"*": "nas"}}}}},
			"project": {"_id": "p1", "name": "p", "status": project.StatusEnabled, "organizationId": "o1",
				"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
				"services":    []any{pgdoc.M{"serviceId": "svc", "provider": "proxmox", "region": "r", "pool": "pc-p1"}}},
		} {
			mustInsert(t, db, coll, doc)
		}
		past := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
		stale, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "pA", Region: "r", Type: cloud.TypeVolume, ExternalID: staleID,
			CreatedAt: &past, UpdatedAt: &past,
			Data: map[string]any{"volume": map[string]any{"name": "tenant-a-worker-scsi0", pve.VolumeLabel: "tenant-a-data", "size": 40, "status": "in-use",
				"storage": "local-zfs", "availability_zone": "pve1", "vmid": vmid, "slot": "scsi0",
				"pveUUID": fmt.Sprintf("22222222-2222-4222-8222-%012d", vmid)}}})
		if err != nil {
			t.Fatal(err)
		}
		// The scheduled sync's write is the one that was right already: it changes only rows it proved for its project.
		if !h.ReconcileVolumeRows(ctx, ps, es, writer) {
			t.Fatal("p1's reconcile did not run")
		}
		ids := map[string]string{}
		for _, id := range servers {
			row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Region: "r", Type: cloud.TypeServer,
				ExternalID: strconv.Itoa(id), Data: map[string]any{"server": map[string]any{"name": "srv" + strconv.Itoa(id)}, "pveUUID": fmt.Sprintf("11111111-1111-4111-8111-%012d", id)}})
			if err != nil {
				t.Fatal(err)
			}
			ids[row.ExternalID] = row.ID
		}
		rows, err := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			ids[r.ExternalID] = r.ID
		}
		if _, has := ids[staleID]; has {
			t.Fatalf("p1 has a row under %s, which pA's row holds: %v", staleID, ids)
		}
		logs := &bytes.Buffer{}
		was := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		t.Cleanup(func() { slog.SetDefault(was) })
		return &rig{db: db, repo: repo, h: h, ps: ps, stale: stale, ids: ids, logs: logs, act: func(rowID, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/project/p1/cloud/"+rowID+"/action", strings.NewReader(body))
			req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w
		}}
	}
	// untouched fails unless pA's row is as it was seeded: same id, project, volid, data and dates, and the only row
	// under its volid.
	untouched := func(t *testing.T, r *rig) {
		t.Helper()
		got, err := r.repo.FindByID(ctx, r.stale.ID)
		if err != nil || got == nil {
			t.Fatalf("pA's row %s under %s is gone (err %v)", r.stale.ID, r.stale.ExternalID, err)
		}
		was, _ := json.Marshal(r.stale.Data)
		now, _ := json.Marshal(got.Data)
		if got.ProjectID != "pA" || got.ExternalID != r.stale.ExternalID || string(now) != string(was) ||
			got.UpdatedAt == nil || !got.UpdatedAt.Equal(*r.stale.UpdatedAt) || got.CreatedAt == nil || !got.CreatedAt.Equal(*r.stale.CreatedAt) {
			t.Fatalf("pA's row changed:\n got project %s volid %s updated %v data %s\nwant project pA volid %s updated %v data %s",
				got.ProjectID, got.ExternalID, got.UpdatedAt, now, r.stale.ExternalID, r.stale.UpdatedAt, was)
		}
		if n, err := r.db.C("cloudResource").Count(ctx, pgdoc.M{"serviceId": "svc", "externalId": r.stale.ExternalID}); err != nil || n != 1 {
			t.Fatalf("rows under %s: %d, %v, want pA's alone", r.stale.ExternalID, n, err)
		}
	}
	// volumes answers p1's VOLUME rows, volid → volume.
	volumes := func(t *testing.T, r *rig) map[string]map[string]any {
		t.Helper()
		rows, err := r.repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, row := range rows {
			out[row.ExternalID], _ = row.Data["volume"].(map[string]any)
		}
		return out
	}
	// rowsFake is the fake Proxmox of the volume row tests with these VMs in p1's pool.
	rowsFake := func(t *testing.T, vms map[int]map[string]string) *pve.Service {
		f := &rowsPVE{}
		ps := f.service(t)
		f.set(vms)
		return ps
	}
	// A tenant of p1 reads nothing of pA: not in the answer, and the log line for the operator names the row, with
	// the one text the documents give for it.
	answered := func(t *testing.T, r *rig, w *httptest.ResponseRecorder, volID string) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("p1's own action must succeed: %d %s", w.Code, w.Body.String())
		}
		if body := w.Body.String(); strings.Contains(body, "pA") || strings.Contains(body, "tenant-a") {
			t.Fatalf("the answer to p1 names pA's row: %s", body)
		}
		if log := r.logs.String(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "the id is held by a row of another project") ||
			!strings.Contains(log, volID) || !strings.Contains(log, "pA") {
			t.Fatalf("want the warning 'the id is held by a row of another project' that names %s and the project that holds its row, got:\n%s", volID, log)
		}
	}
	// What ends the wait: pA's own sync proves its VM gone (another VM has the number) and retires the row, and p1's
	// next sync gives the disk its row.
	settle := func(t *testing.T, r *rig) {
		t.Helper()
		if !r.h.ReconcileVolumeRows(ctx, r.ps, es, owner) {
			t.Fatal("pA's reconcile did not run")
		}
		if got, err := r.repo.FindByID(ctx, r.stale.ID); err != nil || got != nil {
			t.Fatalf("pA's sync must retire its stale row: %+v, %v", got, err)
		}
		if n, err := r.db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": r.stale.ID, "projectId": "pA"}); err != nil || n != 1 {
			t.Fatalf("pA's row must be archived once, as pA's: %d, %v", n, err)
		}
		if !r.h.ReconcileVolumeRows(ctx, r.ps, es, writer) {
			t.Fatal("p1's reconcile did not run")
		}
	}

	// DETACH ends with the inline write of every disk of the project (pveSyncVolumes), the boot disk among them.
	t.Run("the write after an action", func(t *testing.T) {
		r := setup(t, boot, 101, rowsFake(t, map[int]map[string]string{101: {"scsi0": boot + ",size=10G", "scsi1": vol + ",size=5G"}}), 101)
		w := r.act(r.ids[vol], `{"action":"DETACH","data":{}}`)
		untouched(t, r)
		answered(t, r, w, boot)
		got := volumes(t, r)
		// A row of the writer's own project is refreshed as before: the detached disk reads available.
		if len(got) != 1 || got[vol]["status"] != "available" {
			t.Fatalf("p1's rows %v: want the detached volume alone, available", got)
		}
		settle(t, r)
		if got = volumes(t, r); len(got) != 2 || asFloat(got[boot]["size"]) != 10 || asFloat(got[boot]["vmid"]) != 101 {
			t.Fatalf("p1's rows after both syncs %v: want its boot disk (10 GB on 101) and its volume", got)
		}
	})

	// ATTACH to another server gives the disk a new volid there, and the volume's row is renamed onto it.
	t.Run("the rename after an attach to another server", func(t *testing.T) {
		const moved = "local-zfs:vm-102-disk-1"
		r := setup(t, moved, 102, rowsFake(t, map[int]map[string]string{
			101: {"scsi0": boot + ",size=10G", "unused0": vol + ",size=5G"},
			102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
		}), 101, 102)
		w := r.act(r.ids[vol], `{"action":"ATTACH","data":{"serverId":"`+r.ids["102"]+`"}}`)
		untouched(t, r)
		answered(t, r, w, moved)
		// The disk left its old volid, and its new one is taken: the volume has no row until pA's is retired.
		if got := volumes(t, r); len(got) != 2 || got[boot] == nil || got["local-zfs:vm-102-disk-0"] == nil {
			t.Fatalf("p1's rows %v: want the two boot disks", got)
		}
		if n, err := r.db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": r.ids[vol], "projectId": "p1"}); err != nil || n != 1 {
			t.Fatalf("the row the volume had on its old volid must be archived once: %d, %v", n, err)
		}
		settle(t, r)
		if got := volumes(t, r); len(got) != 3 || asFloat(got[moved]["size"]) != 5 || asFloat(got[moved]["vmid"]) != 102 || got[moved]["status"] != "in-use" {
			t.Fatalf("p1's rows after both syncs %v: want the volume (5 GB, in use on 102) and the two boot disks", got)
		}
	})

	// The project is compared where the row is written. pA's row is committed while p1's write is on its way: the
	// write waits for the id lock that the insert of pA's row holds, and finds the row when it gets the lock. A compare
	// on a read made before the lock saw no row, and the write then put p1's project and disk on pA's row, with pA's
	// label, row id and creation date.
	t.Run("a row committed while the write waits for its id", func(t *testing.T) {
		r := setup(t, boot, 101, rowsFake(t, map[int]map[string]string{101: {"scsi0": boot + ",size=10G", "scsi1": vol + ",size=5G"}}), 101)
		if _, err := r.db.C("cloudResource").DeleteByID(ctx, r.stale.ID); err != nil {
			t.Fatal(err)
		}
		answer := make(chan *httptest.ResponseRecorder, 1)
		err := r.db.WithTx(ctx, func(tc context.Context) error {
			if err := r.db.LockXact(tc, "cloudResource:svc:"+boot); err != nil {
				return err
			}
			id, err := r.db.C("cloudResource").InsertOne(tc, pgdoc.M{"serviceId": "svc", "externalId": boot, "type": cloud.TypeVolume, "region": "r",
				"projectId": "pA", "createdAt": *r.stale.CreatedAt, "updatedAt": *r.stale.UpdatedAt, "data": r.stale.Data})
			if err != nil {
				return err
			}
			r.stale.ID = id
			go func() { answer <- r.act(r.ids[vol], `{"action":"DETACH","data":{}}`) }()
			// Commit only once p1's write waits for the id lock: it has read all it reads before the lock by then.
			for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				var waiting int
				if err := r.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
					WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted`).Scan(&waiting); err != nil {
					return err
				}
				if waiting > 0 {
					return nil
				}
				if time.Now().After(end) {
					return fmt.Errorf("p1's write never waited for the lock of %s", boot)
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		w := <-answer
		untouched(t, r)
		answered(t, r, w, boot)
		if n, err := r.db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": r.stale.ID}); err != nil || n != 0 {
			t.Fatalf("history records of pA's row: %d, %v, want none", n, err)
		}
		if got := volumes(t, r); len(got) != 1 || got[vol]["status"] != "available" || got[vol][pve.VolumeLabel] != nil {
			t.Fatalf("p1's rows %v: want the detached volume alone, available, with no label", got)
		}
	})

	// RETYPE moves the disk to another storage, which gives it a new volid too. The row cannot follow onto an id
	// another project's row holds, and the action's reconcile archives it, as after an attach: left on the old volid
	// it named a disk that is not there, until the next scheduled sync.
	t.Run("the rename after a retype", func(t *testing.T) {
		var done atomic.Bool
		done.Store(true)
		r := setup(t, cutNewVol, 101, cutPVE(t, &done, false, make(chan struct{}, 1)), 101)
		w := r.act(r.ids[cutOldVol], `{"action":"RETYPE","data":{"newType":"capacity"}}`)
		untouched(t, r)
		answered(t, r, w, cutNewVol)
		if got := volumes(t, r); len(got) != 1 || got[boot] == nil {
			t.Fatalf("p1's rows %v: want the boot disk alone, the volume has no row until pA's is retired", got)
		}
		if n, err := r.db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": r.ids[cutOldVol], "projectId": "p1"}); err != nil || n != 1 {
			t.Fatalf("the row the volume had on its old volid must be archived once: %d, %v", n, err)
		}
		settle(t, r)
		if got := volumes(t, r); len(got) != 2 || asFloat(got[cutNewVol]["size"]) != 20 || asFloat(got[cutNewVol]["vmid"]) != 101 {
			t.Fatalf("p1's rows after both syncs %v: want the volume (20 GB on 101, on its new storage) and the boot disk", got)
		}
	})

	// A row an older release already wrote onto: pA's row holds p1's disk and the SMBIOS UUID of p1's VM. No sync
	// repairs it (pA's cannot prove the disk gone), so the operator's queries of docs/billing.md do.
	t.Run("a row written onto before, and the documented queries", func(t *testing.T) {
		r := setup(t, boot, 101, rowsFake(t, map[int]map[string]string{101: {"scsi0": boot + ",size=10G"}, 102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"}}), 101, 102)
		r.stale.Data = map[string]any{"volume": map[string]any{"name": "srv101-scsi0", "size": 10, "status": "in-use", "storage": "local-zfs",
			"availability_zone": "pve1", "vmid": 101, "slot": "scsi0", "pveUUID": "11111111-1111-4111-8111-000000000101"}}
		if _, err := r.repo.Insert(ctx, r.stale); err != nil {
			t.Fatal(err)
		}
		if r.h.ReconcileVolumeRows(ctx, r.ps, es, owner) {
			t.Fatal("pA's sync proved a disk gone whose row names a live VM of another pool")
		}
		if !r.h.ReconcileVolumeRows(ctx, r.ps, es, writer) {
			t.Fatal("p1's reconcile did not run")
		}
		if got := volumes(t, r); len(got) != 1 || got[boot] != nil {
			t.Fatalf("p1's rows %v: want server 102's boot disk alone", got)
		}
		var id, volID, billed, serverProject, vmid string
		rows, err := r.db.Pool.Query(ctx, docQuery(t, "foreign-volume-rows-list"))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			if err := rows.Scan(&id, &volID, &billed, &serverProject, &vmid); err != nil {
				t.Fatal(err)
			}
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil || n != 1 || id != r.stale.ID || volID != boot || billed != "pA" || serverProject != "p1" || vmid != "101" {
			t.Fatalf("the list query: %d rows, last %s %s billed %s server of %s vmid %s, err %v; want pA's row alone", n, id, volID, billed, serverProject, vmid, err)
		}
		if tag, err := r.db.Pool.Exec(ctx, docQuery(t, "foreign-volume-rows-delete")); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("the delete query: %v, %v", tag, err)
		}
		if !r.h.ReconcileVolumeRows(ctx, r.ps, es, owner) || !r.h.ReconcileVolumeRows(ctx, r.ps, es, writer) {
			t.Fatal("both projects' reconciles must run once the row is gone")
		}
		got := volumes(t, r)
		if n, err := r.db.C("cloudResource").Count(ctx, pgdoc.M{"projectId": "pA"}); err != nil || n != 0 || len(got) != 2 || asFloat(got[boot]["size"]) != 10 {
			t.Fatalf("after the queries: pA rows %d (%v), p1's rows %v; want none of pA's and p1's two boot disks", n, err, got)
		}
	})
}

// The two queries of docs/billing.md tell a row that was written onto by the SMBIOS UUID it shares with the server
// row of the other project. A UUID that is not stored is unknown, not shared: the sync stores "" for a config without
// one (a container, a locked config), and "" equals "". Neither query may match such a pair, nor one whose UUIDs
// differ (the stale row of the VM that had the number before).
func TestForeignVolumeRowQueriesNeedAKnownUUID(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := cloud.NewRepo(db)
	past := time.Now().UTC().Add(-48 * time.Hour)
	for vmid, uuids := range map[int][2]any{
		101: {"", ""}, // unknown on both sides
		102: {"11111111-1111-4111-8111-000000000102", "22222222-2222-4222-8222-000000000102"},
		103: {nil, nil}, // rows from before UUIDs were stored
	} {
		n := strconv.Itoa(vmid)
		server := map[string]any{"server": map[string]any{"name": "srv" + n}}
		volume := map[string]any{"name": "tenant-a-worker-scsi0", "size": 40, "vmid": vmid, "slot": "scsi0"}
		if uuids[0] != nil {
			server["pveUUID"], volume["pveUUID"] = uuids[0], uuids[1]
		}
		for _, row := range []*cloud.CloudResource{
			{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: n, Data: server},
			{ProjectID: "pA", Type: cloud.TypeVolume, ExternalID: "local-zfs:vm-" + n + "-disk-0", Data: map[string]any{"volume": volume}},
		} {
			row.ServiceID, row.Region, row.CreatedAt, row.UpdatedAt = "svc", "r", &past, &past
			if _, err := repo.Insert(ctx, row); err != nil {
				t.Fatal(err)
			}
		}
	}
	var listed []string
	rows, err := db.Pool.Query(ctx, docQuery(t, "foreign-volume-rows-list"))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, volID, billed, serverProject, vmid string
		if err := rows.Scan(&id, &volID, &billed, &serverProject, &vmid); err != nil {
			t.Fatal(err)
		}
		listed = append(listed, volID)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(listed) != 0 {
		t.Fatalf("the list query returned %v (err %v), want no row: no pair shares a known UUID", listed, err)
	}
	tag, err := db.Pool.Exec(ctx, docQuery(t, "foreign-volume-rows-delete"))
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("the delete query removed %d rows (err %v), want 0: no pair shares a known UUID", tag.RowsAffected(), err)
	}
}
