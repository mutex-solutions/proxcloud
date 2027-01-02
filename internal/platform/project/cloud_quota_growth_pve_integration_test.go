//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	taken     map[string]any // the config at the last snapshot
	blind     bool           // the snapshots cannot be listed
	detached  string         // the detached disk as it was attached
	running   bool           // a task runs on the server
	// during runs once, without the lock, while Proxmox is asked for the change; refuse answers that change with an error.
	during func()
	refuse bool
	broken func(method, path string) bool // such a request fails
}

// breaks makes the requests that broken picks fail, nil for none.
func (f *growthPVE) breaks(broken func(method, path string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = broken
}

func (f *growthPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	number := func(key string) int {
		n, _ := strconv.Atoi(fmt.Sprint(f.config[key]))
		return n
	}
	bootDisk := func() int64 {
		_, size, _ := strings.Cut(fmt.Sprint(f.config["scsi0"]), "size=")
		gib, _ := strconv.Atoi(strings.TrimSuffix(size, "G"))
		return int64(gib) << 30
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
	if f.broken != nil && f.broken(r.Method, p) {
		http.Error(w, "no", http.StatusInternalServerError)
		return
	}
	switch {
	case p == "/cluster/resources" && r.URL.Query().Get("type") == "storage":
		say([]any{map[string]any{"type": "storage", "storage": "local", "node": "n1", "status": "available", "maxdisk": int64(9000) << 30, "disk": 0}})
	case p == "/cluster/resources":
		say([]any{map[string]any{"id": "qemu/101", "type": "qemu", "vmid": 101, "node": "n1", "pool": "pc-p1", "name": "web", "status": "stopped", "tags": f.config["tags"],
			"maxcpu": number("cores"), "maxmem": int64(number("memory")) << 20, "maxdisk": bootDisk()}})
	case p == "/storage":
		say([]any{map[string]any{"storage": "local", "type": "zfspool", "content": "images"}})
	case p == "/nodes":
		say([]any{map[string]any{"node": "n1", "status": "online"}})
	case p == "/pools/pc-p1":
		say(map[string]any{"poolid": "pc-p1", "members": []any{map[string]any{"type": "qemu", "id": "qemu/101", "vmid": 101, "node": "n1"}}})
	case p == "/access/permissions":
		say(map[string]any{r.URL.Query().Get("path"): map[string]int{"VM.Audit": 1, "Sys.Audit": 1}})
	case p == "/nodes/n1/storage/local/content" && f.config["unused0"] != nil:
		_, size, _ := strings.Cut(f.detached, "size=")
		gib, _ := strconv.Atoi(strings.TrimSuffix(size, "G"))
		say([]any{map[string]any{"volid": f.config["unused0"], "size": int64(gib) << 30, "vmid": 101, "content": "images"}})
	case strings.HasSuffix(p, "/status/current"):
		say(map[string]any{"status": "stopped", "qmpstatus": "stopped", "name": "web", "tags": f.config["tags"], "cpus": number("cores"),
			"maxmem": int64(number("memory")) << 20, "maxdisk": bootDisk()})
	case p == "/nodes/n1/tasks" && f.running:
		say([]any{map[string]any{"upid": upid, "type": "qmrollback", "id": "101"}})
	case strings.Contains(p, "/tasks/UPID"):
		say(map[string]any{"status": "stopped", "exitstatus": "OK"})
	case p == "/nodes/n1/qemu/101/config" && r.Method == http.MethodGet:
		say(f.config)
	case p == "/nodes/n1/qemu/101/config":
		for key := range r.PostForm {
			value := r.PostForm.Get(key)
			if key == "delete" { // a detach: the disk stays as an unused one, whose entry names no size
				f.detached = f.config[value].(string)
				f.config["unused0"], _, _ = strings.Cut(f.detached, ",")
				delete(f.config, value)
				continue
			}
			if storage, size, ok := strings.Cut(value, ":"); ok && strings.HasPrefix(key, "scsi") {
				if value == f.config["unused0"] {
					value = f.detached
					delete(f.config, "unused0")
				} else {
					value = fmt.Sprintf("%s:vm-101-disk-%s,size=%sG", storage, key[4:], size)
				}
			}
			f.config[key] = value
		}
		say(upid)
	case p == "/nodes/n1/qemu/101/snapshot" && r.Method == http.MethodGet && f.blind:
		http.Error(w, "no", http.StatusInternalServerError)
	case p == "/nodes/n1/qemu/101/snapshot" && r.Method == http.MethodGet:
		current := map[string]any{"name": "current"}
		if n := len(f.snapshots); n > 0 {
			current["parent"] = f.snapshots[n-1].(map[string]any)["name"]
		}
		say(append([]any{current}, f.snapshots...))
	case strings.HasPrefix(p, "/nodes/n1/qemu/101/snapshot/") && strings.HasSuffix(p, "/config"):
		say(f.taken)
	case strings.HasPrefix(p, "/nodes/n1/qemu/101/snapshot/") && strings.HasSuffix(p, "/rollback"):
		f.config = maps.Clone(f.taken)
		say(upid)
	case p == "/nodes/n1/qemu/101/snapshot":
		f.taken = maps.Clone(f.config)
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
	if release, herr = h.pveRollbackQuota(ctx, proj, es, "101", cur, then); herr != nil {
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
	for range 2 {
		(<-passed)()
	}

	// Every snapshot of a server counts at the size of the disks that the server has now: what adds disk to a server with
	// one holds it twice, as the usage has it afterwards.
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "deep", "slug": "deep", "name": "deep", "vcpus": 2, "ramMb": 1024, "diskGb": 20, "active": true}); err != nil {
		t.Fatal(err)
	}
	if server, err = h.cloud.FindByID(ctx, server.ID); err != nil || server == nil { // as a request does
		t.Fatal(server, err)
	}
	proj.Quota["diskGb"] = 1000
	free := func(gib int) pveQuotaDemand { return pveQuotaDemand{DiskGb: gib, VCPUs: 6, RAMMb: 3072} }
	run("snapshot of 90", action(server, "CREATE_SNAPSHOT", map[string]any{"name": "later"}), free(910), free(820))
	run("extend under a snapshot", action(volume(), "EXTEND", map[string]any{"size": 90}), free(820), free(800))
	run("create under a snapshot", create, free(800), free(700))
	added, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", "local:vm-101-disk-2")
	if err != nil || added == nil {
		t.Fatal(added, err)
	}
	w = httptest.NewRecorder()
	if action(added, "DETACH", nil)(w); w.Code != http.StatusOK {
		t.Fatalf("detach: %d %s", w.Code, w.Body)
	}
	run("attach under a snapshot", action(added, "ATTACH", nil), free(750), free(700))
	proj.Quota["diskGb"] = 319 // 300 in use: 10 more on the boot disk are 20
	w = httptest.NewRecorder()
	if action(server, "RESIZE", map[string]any{"flavorId": "deep"})(w); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "diskGb") {
		t.Fatalf("resize over the quota under a snapshot: %d %s", w.Code, w.Body)
	}

	// The row of the server keeps the old size of its snapshots when they cannot be read after the change. What the change
	// added stays held then, until a sync has read them. Not readable before it, they refuse the change.
	proj.Quota["diskGb"] = 1000
	fake.mu.Lock()
	fake.blind = true
	fake.mu.Unlock()
	w = httptest.NewRecorder()
	if action(volume(), "EXTEND", map[string]any{"size": 100})(w); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("extend with an unknown number of snapshots: %d %s", w.Code, w.Body)
	}
	fake.mu.Lock()
	fake.blind, fake.during = false, func() { fake.mu.Lock(); fake.blind = true; fake.mu.Unlock() }
	fake.mu.Unlock()
	w = httptest.NewRecorder()
	if action(volume(), "EXTEND", map[string]any{"size": 100})(w); w.Code != http.StatusOK {
		t.Fatalf("extend: %d %s", w.Code, w.Body)
	}
	if h.enforcePVEQuota(ctx, proj, es, pveQuotaDemand{DiskGb: 681}) == nil {
		t.Error("the growth of the snapshot is not counted while the snapshots cannot be read")
	}
	fake.mu.Lock()
	fake.blind = false
	fake.mu.Unlock()
	if !h.pveCounted(ctx, ps, es, proj, "101", server) {
		t.Fatal("the server was not read")
	}
	if _, err := db.C("pveQuotaReservation").SetFields(ctx, pgdoc.M{}, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	room("extend, read later", free(680))
	empty("extend, read later")
}

// A rollback attaches the disks again that were detached since the snapshot, and the snapshot then counts with them.
func TestPVERollbackNeedsRoomForReattachedDisks(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 100})
	fake := &growthPVE{config: map[string]any{"name": "web", "tags": "proxcloud", "cores": "2", "memory": "4096",
		"smbios1": "uuid=11111111-1111-4111-8111-111111111111", "scsi0": "local:vm-101-disk-0,size=10G", "scsi1": "local:vm-101-disk-1,size=50G", "boot": "order=scsi0"}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox"}}
	proj := &Project{ID: "p1", Status: StatusEnabled, Quota: map[string]any{"diskGb": 120}}
	server, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "web", "status": "SHUTOFF", "flavor": map[string]any{"vcpus": 2, "ram": 4096, "disk": 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	h.pveSyncVolumes(ctx, es, proj)
	do := func(cr *cloud.CloudResource, name string, data map[string]any, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		if h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, proj, es, cr, name, data); w.Code != want {
			t.Fatalf("%s: %d %s, want %d", name, w.Code, w.Body, want)
		}
		return w.Body.String()
	}
	used := func(want int) {
		t.Helper()
		u, err := h.pveQuotaUsage(ctx, "p1", "svc")
		if err != nil || u.DiskGb != want {
			t.Fatalf("%d GB in use, want %d: %v", u.DiskGb, want, err)
		}
	}
	snapshot := map[string]any{"name": "test"}
	do(server, "CREATE_SNAPSHOT", snapshot, http.StatusOK)
	used(120)
	volume, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", "local:vm-101-disk-1")
	if err != nil || volume == nil {
		t.Fatal(volume, err)
	}
	do(volume, "DETACH", nil, http.StatusOK)
	used(70)
	spent, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeVolume, ExternalID: "local:elsewhere",
		Data: map[string]any{"volume": map[string]any{"size": 50}}})
	if err != nil {
		t.Fatal(err)
	}
	if body := do(server, "ROLLBACK_SNAPSHOT", snapshot, http.StatusConflict); !strings.Contains(body, "diskGb") {
		t.Fatalf("refused for another reason: %s", body)
	}
	if err := h.cloud.DeleteAndArchive(ctx, spent, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	do(server, "ROLLBACK_SNAPSHOT", snapshot, http.StatusOK)
	used(120)
	if n, err := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Errorf("%d reservations left, %v", n, err)
	}
}

// growthSite is a project with a quota of disk and one server, its disks as in config, and what a test does with them.
type growthSite struct {
	*testing.T
	h      *Handler
	ps     *pve.Service
	es     *externalservice.ExternalService
	proj   *Project
	fake   *growthPVE
	server *cloud.CloudResource
}

func newGrowthSite(t *testing.T, diskGb int, disks map[string]any) *growthSite {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 100})
	s := &growthSite{T: t, fake: &growthPVE{config: map[string]any{"name": "web", "tags": "proxcloud", "cores": "2", "memory": "4096",
		"smbios1": "uuid=11111111-1111-4111-8111-111111111111", "boot": "order=scsi0"}}}
	maps.Copy(s.fake.config, disks)
	srv := httptest.NewServer(s.fake)
	t.Cleanup(srv.Close)
	s.h = serverJobHandler(ctx, t, db, jobs, srv.URL)
	s.h.SetPVEFlavors(pveflavor.New(db))
	if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "deep", "slug": "deep", "name": "deep", "vcpus": 2, "ramMb": 4096, "diskGb": 120, "active": true}); err != nil {
		t.Fatal(err)
	}
	s.es = &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox",
		"storageProfiles": map[string]any{"std": map[string]any{"label": "Standard", "storages": map[string]any{"*": "local"}}}}}
	s.proj = &Project{ID: "p1", Status: StatusEnabled, Quota: map[string]any{"diskGb": diskGb}}
	var err error
	if s.ps, err = s.h.pveFor(s.es); err != nil {
		t.Fatal(err)
	}
	if s.server, err = s.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "web", "status": "SHUTOFF", "flavor": map[string]any{"vcpus": 2, "ram": 4096, "disk": 100}}}}); err != nil {
		t.Fatal(err)
	}
	if !s.h.pveSyncVolumes(ctx, s.es, s.proj) {
		t.Fatal("no volume rows")
	}
	return s
}

// row is a row of the site, as a request loads it.
func (s *growthSite) row(externalID string) *cloud.CloudResource {
	s.Helper()
	row, err := s.h.cloud.FindByServiceIDAndExternalID(s.Context(), "svc", externalID)
	if err != nil || row == nil {
		s.Fatal(externalID, row, err)
	}
	return row
}

func (s *growthSite) do(want int, externalID, action string, data map[string]any) {
	s.Helper()
	w := httptest.NewRecorder()
	if s.h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, s.proj, s.es, s.row(externalID), action, data); w.Code != want {
		s.Fatalf("%s: %d %s, want %d", action, w.Code, w.Body, want)
	}
}

func (s *growthSite) create(want, gib int) {
	s.Helper()
	w := httptest.NewRecorder()
	s.h.pveCreateVolume(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, s.proj, s.es, map[string]any{"sizeGiB": gib, "serverId": s.server.ID})
	if w.Code != want {
		s.Fatalf("create %d GB: %d %s, want %d", gib, w.Code, w.Body, want)
	}
}

// counts checks what the rows take of the disk quota, and what is held on top.
func (s *growthSite) counts(rows, held int) {
	s.Helper()
	all, err := s.h.pveQuotaUsage(s.Context(), "p1", "svc")
	if err != nil {
		s.Fatal(err)
	}
	hold, err := s.h.pveReserved(s.Context(), "p1", "svc")
	if err != nil || all.DiskGb-hold.DiskGb != rows || hold.DiskGb != held {
		s.Fatalf("%d GB in rows and %d held, want %d and %d: %v", all.DiskGb-hold.DiskGb, hold.DiskGb, rows, held, err)
	}
}

func TestPVEAttachOnDisabledProvider(t *testing.T) {
	const disk = "local:vm-101-disk-1"
	s := newGrowthSite(t, 300, map[string]any{"scsi0": "local:vm-101-disk-0,size=100G", "scsi1": disk + ",size=50G"})
	s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", map[string]any{"name": "test"})
	s.es.Status = externalservice.StatusDisabled
	s.do(http.StatusOK, disk, "DETACH", nil)
	s.counts(250, 0)
	s.proj.Quota["diskGb"] = 299
	s.do(http.StatusConflict, disk, "ATTACH", nil)
	s.proj.Quota["diskGb"] = 300
	s.do(http.StatusOK, disk, "ATTACH", nil)
	s.counts(300, 0)
}

// What a change added to the disk of a project stays counted whatever fails after Proxmox has made it: a read back, or a
// later step of the change.
func TestPVEGrowthStaysCountedAfterAFailure(t *testing.T) {
	const disk0, disk1 = "local:vm-101-disk-0", "local:vm-101-disk-1"
	boot := func() map[string]any { return map[string]any{"scsi0": disk0 + ",size=100G"} }
	test := map[string]any{"name": "test"}
	// after fails the requests that broken picks once Proxmox has taken the change at path.
	after := func(s *growthSite, path string, broken func(method, path string) bool) {
		done := false
		s.fake.breaks(func(method, p string) bool {
			if method != http.MethodGet && strings.HasSuffix(p, path) {
				done = true
				return false
			}
			return done && broken(method, p)
		})
	}

	t.Run("a snapshot that could not be read back", func(t *testing.T) {
		t.Parallel()
		s := newGrowthSite(t, 239, boot())
		after(s, "/snapshot", func(_, p string) bool { return strings.HasSuffix(p, "/snapshot") })
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		s.counts(100, 100)
		s.fake.breaks(nil)
		s.do(http.StatusConflict, disk0, "EXTEND", map[string]any{"size": 130}) // 2 * 130
		s.do(http.StatusConflict, "101", "RESIZE", map[string]any{"flavorId": "deep"})
	})
	t.Run("the disks could not be listed", func(t *testing.T) {
		t.Parallel()
		s := newGrowthSite(t, 240, boot())
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		s.counts(200, 0)
		after(s, "/resize", func(_, p string) bool { return strings.HasSuffix(p, "/config") })
		s.do(http.StatusOK, disk0, "EXTEND", map[string]any{"size": 120})
		s.counts(200, 40)
		s.fake.breaks(nil)
		s.create(http.StatusConflict, 10)
	})
	t.Run("a volume that could not be read back", func(t *testing.T) { // no success: the answer has no id
		t.Parallel()
		s := newGrowthSite(t, 150, boot())
		after(s, "/config", func(_, p string) bool { return strings.HasSuffix(p, "/config") })
		s.create(http.StatusBadGateway, 30)
		s.counts(100, 30)
		s.fake.breaks(nil)
		s.create(http.StatusConflict, 30)
	})
	t.Run("a look at the server that began before", func(t *testing.T) {
		t.Parallel()
		s := newGrowthSite(t, 240, boot())
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		before := s.row("101")
		s.do(http.StatusOK, disk0, "EXTEND", map[string]any{"size": 120})
		s.counts(240, 0)
		s.fake.breaks(func(_, p string) bool { return strings.HasSuffix(p, "/snapshot") })
		if _, counted := s.h.pveRefreshServerRow(t.Context(), s.ps, s.proj, before); counted {
			t.Error("counted without a read")
		}
		s.counts(240, 0)
		s.fake.breaks(nil)
		s.create(http.StatusConflict, 10)
	})
	t.Run("two changes at once", func(t *testing.T) { // the row has the size of the first, Proxmox that of both
		t.Parallel()
		s := newGrowthSite(t, 1000, boot())
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		before := s.row("101")
		s.do(http.StatusOK, disk0, "EXTEND", map[string]any{"size": 110})
		s.fake.mu.Lock()
		s.fake.config["scsi0"] = disk0 + ",size=120G"
		s.fake.mu.Unlock()
		if !s.h.pveSyncVolumes(t.Context(), s.es, s.proj) || !s.h.pveCounted(t.Context(), s.ps, s.es, s.proj, "101", before) {
			t.Error("not counted")
		}
		s.counts(240, 0)
	})
	detached := func(t *testing.T) *growthSite {
		s := newGrowthSite(t, 120, map[string]any{"scsi0": disk0 + ",size=10G", "scsi1": disk1 + ",size=50G"})
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		s.do(http.StatusOK, disk1, "DETACH", nil)
		s.counts(70, 0)
		return s
	}
	t.Run("a rollback whose later step failed", func(t *testing.T) {
		t.Parallel()
		s := detached(t)
		failed := false
		after(s, "/rollback", func(_, p string) bool {
			first := !failed && strings.HasSuffix(p, "/config")
			failed = failed || first
			return first
		})
		s.do(http.StatusBadGateway, "101", "ROLLBACK_SNAPSHOT", test)
		s.counts(120, 0)
		s.create(http.StatusConflict, 25)
	})
	t.Run("a rollback that could not be read back either", func(t *testing.T) {
		t.Parallel()
		s := detached(t)
		after(s, "/rollback", func(_, p string) bool { return strings.HasSuffix(p, "/config") })
		s.do(http.StatusBadGateway, "101", "ROLLBACK_SNAPSHOT", test)
		s.counts(70, 50)
	})
	t.Run("a rollback that still runs", func(t *testing.T) {
		t.Parallel()
		s := detached(t)
		s.fake.mu.Lock()
		s.fake.running = true
		s.fake.mu.Unlock()
		after(s, "/rollback", func(_, p string) bool { return strings.Contains(p, "/tasks/UPID") })
		s.do(http.StatusBadGateway, "101", "ROLLBACK_SNAPSHOT", test)
		s.counts(70, 50)
	})
	t.Run("a resize whose later step failed", func(t *testing.T) {
		t.Parallel()
		s := newGrowthSite(t, 240, boot())
		s.do(http.StatusOK, "101", "CREATE_SNAPSHOT", test)
		after(s, "/resize", func(method, _ string) bool { return method != http.MethodGet })
		s.do(http.StatusBadGateway, "101", "RESIZE", map[string]any{"flavorId": "deep"})
		s.counts(240, 0)
	})
	t.Run("a change that never reached Proxmox", func(t *testing.T) { // it holds nothing, readable or not
		t.Parallel()
		s := newGrowthSite(t, 240, boot())
		s.fake.breaks(func(_, p string) bool { return strings.HasSuffix(p, "/config") })
		w := httptest.NewRecorder()
		s.h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, s.proj, s.es, s.row(disk0), "EXTEND", map[string]any{"size": 120})
		if w.Code == http.StatusOK {
			t.Fatal("extended")
		}
		s.counts(100, 0)
	})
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
