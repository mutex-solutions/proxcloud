//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// growthPVE is a Proxmox with one stopped server, 101 of project p1, whose disks and size can grow.
type growthPVE struct {
	mu        sync.Mutex
	config    map[string]any
	snapshots []any
	// during runs once, without the lock, while Proxmox is asked for the change; refuse answers that change with an error.
	during func()
	refuse bool
}

func (f *growthPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	number := func(key string) int {
		n, _ := strconv.Atoi(fmt.Sprint(f.config[key]))
		return n
	}
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	const upid = "UPID:n1:0:0:0:x:101:u:"
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet {
		if during := f.during; during != nil {
			f.during = nil
			f.mu.Unlock()
			during()
			f.mu.Lock()
		}
		if f.refuse {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
	}
	switch {
	case p == "/cluster/resources" && r.URL.Query().Get("type") == "storage":
		say([]any{map[string]any{"type": "storage", "storage": "local", "node": "n1", "status": "available", "maxdisk": int64(9000) << 30, "disk": 0}})
	case p == "/cluster/resources":
		say([]any{map[string]any{"id": "qemu/101", "type": "qemu", "vmid": 101, "node": "n1", "pool": "pc-p1", "name": "web", "status": "stopped", "tags": f.config["tags"],
			"maxcpu": number("cores"), "maxmem": int64(number("memory")) << 20, "maxdisk": int64(10) << 30}})
	case p == "/storage":
		say([]any{map[string]any{"storage": "local", "type": "zfspool", "content": "images"}})
	case p == "/nodes":
		say([]any{map[string]any{"node": "n1", "status": "online"}})
	case p == "/pools/pc-p1":
		say(map[string]any{"poolid": "pc-p1", "members": []any{map[string]any{"type": "qemu", "id": "qemu/101", "vmid": 101, "node": "n1"}}})
	case p == "/access/permissions":
		say(map[string]any{r.URL.Query().Get("path"): map[string]int{"VM.Audit": 1, "Sys.Audit": 1}})
	case strings.HasSuffix(p, "/status/current"):
		say(map[string]any{"status": "stopped", "qmpstatus": "stopped", "name": "web", "tags": f.config["tags"], "cpus": number("cores"),
			"maxmem": int64(number("memory")) << 20, "maxdisk": int64(10) << 30})
	case strings.Contains(p, "/tasks/UPID"):
		say(map[string]any{"status": "stopped", "exitstatus": "OK"})
	case p == "/nodes/n1/qemu/101/config" && r.Method == http.MethodGet:
		say(f.config)
	case p == "/nodes/n1/qemu/101/config":
		for key := range r.PostForm {
			value := r.PostForm.Get(key)
			if storage, size, ok := strings.Cut(value, ":"); ok && strings.HasPrefix(key, "scsi") {
				value = fmt.Sprintf("%s:vm-101-disk-%s,size=%sG", storage, key[4:], size)
			}
			f.config[key] = value
		}
		say(upid)
	case p == "/nodes/n1/qemu/101/snapshot" && r.Method == http.MethodGet:
		say(append([]any{map[string]any{"name": "current"}}, f.snapshots...))
	case p == "/nodes/n1/qemu/101/snapshot":
		f.snapshots = append(f.snapshots, map[string]any{"name": r.PostForm.Get("snapname"), "snaptime": 1})
		say(upid)
	case p == "/nodes/n1/qemu/101/snapshot/test" && r.Method == http.MethodDelete:
		f.snapshots = nil
		say(upid)
	case p == "/nodes/n1/qemu/101/resize":
		disk, _, _ := strings.Cut(f.config[r.PostForm.Get("disk")].(string), ",")
		f.config[r.PostForm.Get("disk")] = disk + ",size=" + r.PostForm.Get("size")
		say(upid)
	default:
		say([]any{})
	}
}

// What a request adds to a project counts from its check on, not from the row it writes once Proxmox is done: before, all
// requests sent together saw the usage from before the first of them. It counts once when the row is there, and no more
// when Proxmox refused.
func TestPVEGrowthHoldsTheQuotaWhileProxmoxWorks(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 100})
	fake := &growthPVE{config: map[string]any{"name": "web", "tags": "proxcloud", "cores": "2", "memory": "4096",
		"smbios1": "uuid=11111111-1111-4111-8111-111111111111", "scsi0": "local:vm-101-disk-0,size=10G", "boot": "order=scsi0"}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetPVEFlavors(pveflavor.New(db))
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "wide", "slug": "wide", "name": "wide", "vcpus": 6, "ramMb": 1024, "diskGb": 10, "active": true}); err != nil {
		t.Fatal(err)
	}
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox",
		"storageProfiles": map[string]any{"std": map[string]any{"label": "Standard", "storages": map[string]any{"*": "local"}}}}}
	proj := &Project{ID: "p1", Status: StatusEnabled, Quota: map[string]any{"diskGb": 110, "vcpus": 8, "ramMb": 4096, "networks": 1}}
	server, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "web", "status": "SHUTOFF", "flavor": map[string]any{"vcpus": 2, "ram": 4096, "disk": 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	h.pveSyncVolumes(ctx, es, proj)

	// room asks what the next request would: is there room for d, and for no more than it?
	room := func(when string, d pveQuotaDemand) {
		t.Helper()
		if herr := h.enforcePVEQuota(ctx, proj, es, d); herr != nil {
			t.Errorf("%s: no room for %+v: %s", when, d, herr.Msg)
		}
		for _, over := range []pveQuotaDemand{{DiskGb: d.DiskGb + 1}, {VCPUs: d.VCPUs + 1}, {RAMMb: d.RAMMb + 1}} {
			if h.enforcePVEQuota(ctx, proj, es, over) == nil {
				t.Errorf("%s: %+v passed, there is room for %+v", when, over, d)
			}
		}
	}
	empty := func(when string) {
		t.Helper()
		if n, err := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
			t.Errorf("%s: %d reservations left, %v", when, n, err)
		}
	}
	create := func(w http.ResponseWriter) {
		h.pveCreateVolume(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, proj, es, map[string]any{"sizeGiB": 50, "serverId": server.ID})
	}
	action := func(cr *cloud.CloudResource, name string, data map[string]any) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, proj, es, cr, name, data)
		}
	}
	run := func(what string, do func(http.ResponseWriter), before, after pveQuotaDemand) {
		t.Helper()
		room(what+", before", before)
		for _, refuse := range []bool{true, false} {
			asked := false
			fake.mu.Lock()
			fake.refuse, fake.during = refuse, func() { asked = true; room(what+", in Proxmox", after) }
			fake.mu.Unlock()
			w := httptest.NewRecorder()
			do(w)
			if !asked || (w.Code == http.StatusOK) == refuse {
				t.Fatalf("%s, refused %t: %d %s", what, refuse, w.Code, w.Body)
			}
			empty(what)
			if refuse {
				room(what+", refused", before)
			}
		}
		room(what+", done", after)
	}
	volume := func() *cloud.CloudResource {
		t.Helper()
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", "local:vm-101-disk-1")
		if err != nil || row == nil {
			t.Fatal(row, err)
		}
		return row
	}

	proj.Quota["diskGb"] = 20
	run("snapshot", action(server, "CREATE_SNAPSHOT", map[string]any{"name": "test"}), pveQuotaDemand{DiskGb: 10, VCPUs: 6}, pveQuotaDemand{VCPUs: 6})
	second := httptest.NewRecorder()
	action(server, "CREATE_SNAPSHOT", map[string]any{"name": "second"})(second)
	if second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), "diskGb") {
		t.Fatalf("second snapshot: %d %s", second.Code, second.Body)
	}
	proj.Quota["diskGb"] = 10 // existing snapshots can still be deleted above quota
	removed := httptest.NewRecorder()
	action(server, "DELETE_SNAPSHOT", map[string]any{"name": "test"})(removed)
	if removed.Code != http.StatusOK {
		t.Fatalf("delete snapshot: %d %s", removed.Code, removed.Body)
	}
	proj.Quota["diskGb"] = 110
	run("create", create, pveQuotaDemand{DiskGb: 100, VCPUs: 6}, pveQuotaDemand{DiskGb: 50, VCPUs: 6})
	for _, size := range []any{80.5, "80"} { // a size that is not whole is refused, not cut
		w := httptest.NewRecorder()
		if action(volume(), "EXTEND", map[string]any{"size": size})(w); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "size must be a whole number") {
			t.Fatalf("extend to %v: %d %s", size, w.Code, w.Body)
		}
	}
	run("extend", action(volume(), "EXTEND", map[string]any{"size": 80}), pveQuotaDemand{DiskGb: 50, VCPUs: 6}, pveQuotaDemand{DiskGb: 20, VCPUs: 6})

	// A resize that takes RAM away gives it back when it is done, not before. The row it starts from is the one of now:
	// this request read it while the server still had 6 vCPUs.
	stale := *server
	stale.Data = map[string]any{"server": map[string]any{"flavor": map[string]any{"vcpus": 6, "ram": 1024, "disk": 10}}}
	fake.mu.Lock()
	fake.refuse, fake.during = false, func() { room("resize, in Proxmox", pveQuotaDemand{DiskGb: 20, VCPUs: 2}) }
	fake.mu.Unlock()
	w := httptest.NewRecorder()
	if action(&stale, "RESIZE", map[string]any{"flavorId": "wide"})(w); w.Code != http.StatusOK {
		t.Fatalf("resize: %d %s", w.Code, w.Body)
	}
	empty("resize")
	room("resize, done", pveQuotaDemand{DiskGb: 20, VCPUs: 2, RAMMb: 3072})

	// A restore, a rollback and a network hold theirs as well.
	ps, err := h.pveFor(es)
	if err != nil {
		t.Fatal(err)
	}
	cur, then := pve.VMConfig{"name": "web", "cores": "6", "memory": "1024"}, pve.VMConfig{"cores": "7", "memory": "2048"}
	release := func() {}
	guard := h.pveRestoreGuard(ps, proj, es, server, "r", &release)
	// The restore of a running server asks before the stop and after it. There is room for these 2 vCPUs once.
	for _, when := range []string{"restore, before the stop", "restore, after the stop"} {
		if _, err := guard(ctx, cur, pve.VMConfig{"cores": "8", "memory": "2048"}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		room(when, pveQuotaDemand{DiskGb: 20, RAMMb: 2048})
	}
	release()
	release()
	empty("restore")
	var herr *httpx.HTTPError
	if release, herr = h.pveRollbackQuota(ctx, proj, es, cur, then); herr != nil {
		t.Fatal(herr.Msg)
	}
	room("rollback", pveQuotaDemand{DiskGb: 20, VCPUs: 1, RAMMb: 2048})
	release()
	if release, herr = h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{Networks: 1}); herr != nil {
		t.Fatal(herr.Msg)
	}
	if _, herr = h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{Networks: 1}); herr == nil || herr.Status != http.StatusConflict {
		t.Fatalf("a second network passed a quota of one: %v", herr)
	}
	release()
	empty("network")

	// On a provider that is DISABLED nothing grows, whatever the quota. What takes away, stops and deletes goes on.
	off := *es
	off.Status = externalservice.StatusDisabled
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "huge", "slug": "huge", "name": "huge", "vcpus": 8, "ramMb": 1024, "diskGb": 10, "active": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "small", "slug": "small", "name": "small", "vcpus": 2, "ramMb": 1024, "diskGb": 10, "active": true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		cr   *cloud.CloudResource
		data map[string]any
		want int
	}{
		{"EXTEND", volume(), map[string]any{"size": 90}, http.StatusServiceUnavailable},
		{"RESIZE", server, map[string]any{"flavorId": "huge"}, http.StatusServiceUnavailable},
		{"RESIZE", server, map[string]any{"flavorId": "small"}, http.StatusOK},
		{"STOP", server, nil, http.StatusOK},
	} {
		w := httptest.NewRecorder()
		if h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, proj, &off, c.cr, c.name, c.data); w.Code != c.want {
			t.Errorf("%s on a DISABLED provider: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	if _, herr = h.holdPVEGrowth(ctx, proj, &off, pveQuotaDemand{Networks: 1}); herr != errLocationOff {
		t.Errorf("a network on a DISABLED provider: %v", herr)
	}
	empty("DISABLED provider")

	// Ten at once, for a quota with room for two of them.
	var wg sync.WaitGroup
	passed := make(chan func(), 10)
	for range 10 {
		wg.Go(func() {
			if release, herr := h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{DiskGb: 10}); herr == nil {
				passed <- release
			}
		})
	}
	wg.Wait()
	if len(passed) != 2 {
		t.Fatal(strconv.Itoa(len(passed)) + " of 10 parallel requests passed, want 2")
	}
}

// A management cluster that does not answer is waited for before the project's quota is locked, not under the lock that
// every other request of the project needs.
func TestPVEGrowthReadsTheClustersBeforeTheQuotaLock(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 100})
	h := serverJobHandler(ctx, t, db, jobs, "http://127.0.0.1:1")
	h.SetSDNLock(lock.New(db))
	for coll, doc := range map[string]pgdoc.M{
		"externalService": {"_id": "k8s", "name": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "kamaji", "cluster": pgdoc.M{"proxmoxServiceId": "svc"}}},
		"cloudResource": {"_id": "c1", "serviceId": "k8s", "projectId": "p1", "type": cloud.TypeKubernetesCluster, "externalId": "pc-c-1",
			"data": pgdoc.M{"cluster": pgdoc.M{}}},
	} {
		if _, err := db.C(coll).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := kamajiScaled(db).Upsert(ctx, "k8s", pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	h.SetKamaji(func(*externalservice.ExternalService) (*kamaji.Service, error) {
		reads++
		if err := db.WithTx(ctx, func(tc context.Context) error {
			if free, err := db.TryLockXact(tc, pveQuotaLock("svc", "p1")); err != nil || !free {
				t.Errorf("read under the quota lock: free %t, %v", free, err)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
		return nil, errors.New("does not answer")
	})
	proj := &Project{ID: "p1", Quota: map[string]any{"vcpus": 8, "diskGb": 100}}
	release, herr := h.holdPVEGrowth(ctx, proj, &externalservice.ExternalService{ID: "svc"}, pveQuotaDemand{DiskGb: 10})
	if herr != nil {
		t.Fatal(herr.Msg)
	}
	release()
	if reads != 1 {
		t.Fatalf("read %d times, want once", reads)
	}
}
