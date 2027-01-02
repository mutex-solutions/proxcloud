//go:build integration

package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// gpuFake is a Proxmox cluster of one node with GPU mappings, enough to place a server.
type gpuFake struct {
	mu    sync.Mutex
	cards []string       // "<bus> <socket>" of the mapping gpu-<bus>
	pool  []string       // "<bus>" of the mapping k8s-p40, for Kubernetes nodes
	vms   map[int]string // vmid → hostpci0
	// listed runs once, right before the VMs are listed; nodes, before the nodes are; task, without the lock, while a task
	// is waited for; posted, without the lock, right before a restore begins.
	listed, nodes, task, posted func()
	back                        string   // hostpci0 in the backup and the snapshot of a VM
	archiveUUID                 string   // optional UUID in a legacy backup
	nic, archiveNIC, startedNIC string   // optional card, the archived card, and the card at start
	id, model                   string   // the PCI id of the cards ("" = 10de:2204) and the name the node has for them
	ids                         []string // ids of the next reads of the mappings, one each, before id
	far                         string   // the PCI id of each mapping's entry on another node, pve2 ("" = there is none)
	hidden                      bool     // the mappings have no entry on pve1
	silent                      bool     // the node does not answer for its hardware
	fails                       bool     // tasks end with an error
	cloned                      func()   // runs once, when a template is cloned
	did                         []string // what was done to VMs: "POST 101/status/stop"
	clones                      int      // how many were asked for
	rebuildDonor                string
	built                       bool   // the last clone is a create's server, not a rebuild's donor
	name                        string // of the last clone
	refuse                      string // the path that answers an error
}

// cutDown is the hostpci0 of a VM that a restore works on, or a failed one left: its config says nothing.
const cutDown = "cut down"

func (f *gpuFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if during := f.task; during != nil && strings.Contains(r.URL.Path, "/tasks/UPID") {
		f.task = nil
		f.mu.Unlock()
		during()
		f.mu.Lock()
	}
	if before := f.posted; before != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/nodes/pve1/qemu") {
		f.posted = nil
		f.mu.Unlock()
		before()
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	const upid = "UPID:pve1:0:0:0:x:101:u:"
	if vm, ok := strings.CutPrefix(r.URL.Path, "/api2/json/nodes/pve1/qemu/"); ok && r.Method != http.MethodGet {
		f.did = append(f.did, r.Method+" "+vm)
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
	case f.refuse != "" && p == f.refuse:
		http.Error(w, "no", http.StatusInternalServerError)
	case p == "/access/permissions":
		say(map[string]map[string]int{"/vms/101": {"VM.PowerMgmt": 0}, "/vms/102": {"VM.PowerMgmt": 0}})
	case strings.HasPrefix(p, "/nodes/pve1/tasks/UPID"):
		if f.fails {
			say(map[string]any{"status": "stopped", "exitstatus": "no space left"})
			return
		}
		if f.vms[101] == cutDown {
			f.vms[101] = f.back
			if f.archiveNIC != "" {
				f.nic = f.archiveNIC
			}
		}
		say(map[string]any{"status": "stopped", "exitstatus": "OK"})
	case p == "/nodes/pve1/storage/nas/content":
		say([]any{map[string]any{"volid": "nas:backup/a", "ctime": 10, "size": 5, "notes": "proxcloud project=p1 server=g"}})
	case p == "/nodes/pve1/vzdump/extractconfig":
		cfg := "scsi0: local:vm-disk-0,size=10G\nhostpci0: " + f.back + "\n"
		if f.archiveUUID != "" {
			cfg += "smbios1: uuid=" + f.archiveUUID + "\n"
		}
		if f.archiveNIC != "" {
			cfg += "net0: " + f.archiveNIC + "\n"
		}
		say(cfg)
	case r.Method == http.MethodPost && p == "/nodes/pve1/qemu":
		f.vms[101] = cutDown
		say(upid)
	case p == "/cluster/nextid":
		say("200")
	case p == "/nodes/pve1/qemu/9000/clone":
		f.clones++
		name := r.FormValue("name")
		f.name = name
		if f.built = !strings.HasPrefix(name, "pc-img-build-rjob-"); !f.built {
			f.rebuildDonor = name
		}
		if f.cloned != nil {
			f.cloned()
			f.cloned = nil
		}
		say(upid)
	case p == "/nodes/pve1/qemu/101/snapshot" && f.back != "":
		say([]any{map[string]any{"name": "s1", "snaptime": 1}, map[string]any{"name": "current", "parent": "s1"}})
	case p == "/nodes/pve1/qemu/101/snapshot/s1/config":
		say(map[string]any{"scsi0": "local:vm-disk-0,size=10G", "hostpci0": f.back})
	case p == "/nodes/pve1/qemu/101/snapshot/s1/rollback":
		say(upid)
	case f.rebuildDonor != "" && p == "/nodes/pve1/qemu/200/config":
		say(map[string]any{"name": f.rebuildDonor, "scsi0": "local:vm-200-disk-0,size=10G"})
	case r.Method == http.MethodGet && p == "/nodes/pve1/qemu/200/config" && r.URL.Query().Get("current") == "1" && !f.built:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodDelete && p == "/nodes/pve1/qemu/200" && f.rebuildDonor != "":
		f.rebuildDonor = ""
		say(upid)
	case r.Method == http.MethodDelete && p == "/nodes/pve1/qemu/101":
		delete(f.vms, 101)
		say(nil)
	case p == "/nodes":
		if f.nodes != nil {
			f.nodes()
			f.nodes = nil
		}
		say([]any{map[string]any{"node": "pve1", "status": "online", "maxcpu": 64, "maxmem": int64(256) << 30}})
	case p == "/nodes/pve1/hardware/pci":
		if f.silent {
			w.WriteHeader(595)
			return
		}
		rows := []any{}
		for _, c := range f.cards {
			rows = append(rows, map[string]any{"id": "0000:" + c[:2] + ":00.0", "device_name": f.model})
		}
		say(rows)
	case p == "/cluster/mapping/pci":
		rows, id := []any{}, cmp.Or(f.id, "10de:2204")
		if len(f.ids) > 0 {
			id, f.ids = f.ids[0], f.ids[1:]
		}
		for _, c := range f.cards {
			bus, socket, _ := strings.Cut(c, " ")
			entries := []string{}
			if !f.hidden {
				entries = append(entries, fmt.Sprintf(
					"node=pve1,path=0000:%[1]s:00.0,id=%[3]s,iommugroup=%[1]s,description=proxcloud socket=%[2]s at=pci0000:%[1]s/0000:%[1]s:00.0", bus, socket, id))
			}
			if f.far != "" {
				entries = append(entries, fmt.Sprintf("node=pve2,path=0000:%[1]s:00.0,id=%[2]s,iommugroup=%[1]s", bus, f.far))
			}
			rows = append(rows, map[string]any{"id": "gpu-" + bus, "map": entries})
		}
		if len(f.pool) > 0 {
			entries := []string{}
			for _, bus := range f.pool {
				entries = append(entries, fmt.Sprintf("node=pve1,path=0000:%[1]s:00.0,id=10de:2204,iommugroup=%[1]s", bus))
			}
			rows = append(rows, map[string]any{"id": "k8s-p40", "map": entries})
		}
		say(rows)
	case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
		if f.listed != nil {
			f.listed()
			f.listed = nil
		}
		rows := []any{map[string]any{"type": "qemu", "vmid": 9000, "node": "pve1", "template": 1, "name": "debian", "status": "stopped"}}
		for id := range f.vms {
			rows = append(rows, map[string]any{"type": "qemu", "vmid": id, "node": "pve1", "pool": "pc-p1", "name": fmt.Sprint("g-", id), "status": "running"})
		}
		say(rows)
	case f.nic != "" && r.Method == http.MethodPost && p == "/nodes/pve1/qemu/101/config" && r.FormValue("net0") != "":
		if r.FormValue("digest") != f.nic {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.nic = r.FormValue("net0")
		say(upid)
	case f.nic != "" && r.Method == http.MethodPost && p == "/nodes/pve1/qemu/101/status/start":
		f.startedNIC = f.nic
		say(upid)
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/config") && strings.HasPrefix(p, "/nodes/pve1/qemu/"):
		var id int
		_, _ = fmt.Sscanf(p, "/nodes/pve1/qemu/%d/config", &id)
		cfg := map[string]any{"scsi0": "local:vm-disk-0,size=10G", "smbios1": fmt.Sprintf("uuid=11111111-1111-4111-8111-%012d", id)}
		if id == 101 && f.nic != "" {
			cfg["net0"], cfg["digest"] = f.nic, f.nic
		}
		if id == 9000 {
			cfg["template"] = 1
		}
		if id == 200 {
			cfg["name"] = f.name
		}
		if v := f.vms[id]; v == cutDown {
			cfg = map[string]any{"memory": "128"}
		} else if v != "" {
			cfg["hostpci0"] = v
		}
		say(cfg)
	case strings.HasSuffix(p, "/status/current"):
		var id int
		_, _ = fmt.Sscanf(p, "/nodes/pve1/qemu/%d/", &id)
		tags := ""
		if strings.HasPrefix(f.vms[id], "mapping=") {
			tags = "g-nvidia-p40x1"
		}
		say(map[string]any{"status": "running", "qmpstatus": "running", "maxdisk": int64(10) << 30, "tags": tags})
	case p == "/cluster/sdn/vnets":
		say([]any{map[string]any{"vnet": "v1", "zone": "z1"}})
	case p == "/cluster/sdn/zones":
		say([]any{map[string]any{"zone": "z1", "type": "simple", "dhcp": "dnsmasq"}})
	case r.Method == http.MethodGet:
		say([]any{})
	default:
		say(nil)
	}
}

// gpuPortal is an API process on a gpuFake, with flavors g1 to g4 of as many GPUs.
type gpuPortal struct {
	db   *pgdoc.DB
	h    *Handler
	es   *externalservice.ExternalService
	proj *Project
	ps   *pve.Service
}

// create plans a server with n GPUs, up to the point where its cards are held.
func (g *gpuPortal) create(n int, more map[string]any) (*pveServerPlan, func(), error) {
	data := map[string]any{"name": "g", "imageId": "debian", "flavorId": fmt.Sprint("g", n), "networkIds": []any{"net"}}
	for k, v := range more {
		data[k] = v
	}
	plan, _, release, err := g.h.pvePlanServer(context.Background(), nil, g.proj, g.es, data, nil)
	return plan, release, err
}

func errStatus(err error) int {
	var he *httpx.HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

func newGPUPortal(ctx context.Context, t *testing.T, fake *gpuFake) *gpuPortal {
	t.Helper()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 100})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetSDNLock(lock.New(db))
	flavors := pveflavor.New(db)
	h.SetPVEFlavors(flavors)
	for n := 1; n <= 4; n++ {
		if _, err := db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": fmt.Sprint("g", n), "slug": fmt.Sprint("g", n), "name": "g", "vcpus": 1, "ramMb": 512, "diskGb": 10,
			"gpuModel": "NVIDIA_P40", "gpuCount": n, "active": true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.C("cloudResource").InsertOne(ctx, pgdoc.M{"_id": "net", "serviceId": "svc", "projectId": "p1", "type": cloud.TypeNetwork, "externalId": "net",
		"data": pgdoc.M{"network": pgdoc.M{"vnet": "v1"}}}); err != nil {
		t.Fatal(err)
	}
	gpus := map[string]any{}
	for _, c := range fake.cards {
		gpus["gpu-"+c[:2]] = map[string]any{"alias": "Nvidia-P40"} // as an operator typed it
	}
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox", "gpus": gpus, "backupStorage": "nas",
		"templates": map[string]any{"debian": map[string]any{"vmid": 9000, "node": "pve1"}}}}
	ps, err := h.pveFor(es)
	if err != nil {
		t.Fatal(err)
	}
	g := &gpuPortal{db: db, h: h, es: es, proj: &Project{ID: "p1", Status: StatusEnabled}, ps: ps}
	g.save(ctx, t, gpus)
	return g
}

// save stores the provider with gpus, as an operator's save does. g.es stays what a request read before.
func (g *gpuPortal) save(ctx context.Context, t *testing.T, gpus map[string]any) {
	t.Helper()
	config := maps.Clone(g.es.Config)
	config["gpus"] = gpus
	if found, err := g.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": config}, nil); err != nil || !found {
		t.Fatal(found, err)
	}
}

// The node and its cards are one decision under one lock: creates sent together never share a card, a build that ends
// between the two reads still counts, and a reservation that is gone fails the create.
func TestServerCreatePlacesGPUs(t *testing.T) {
	ctx := context.Background()
	fake := &gpuFake{cards: []string{"85 1", "03 0", "86 1", "04 0", "87 1"}, vms: map[int]string{}}
	g := newGPUPortal(ctx, t, fake)
	db, h, es, proj, ps, create, status := g.db, g.h, g.es, g.proj, g.ps, g.create, errStatus

	// 3+2: three on one socket, in the order of their addresses; four only on two, which the row says.
	for _, tt := range []struct {
		n      int
		ids    string
		groups string
	}{{3, "gpu-85 gpu-86 gpu-87", "[[0 1 2]]"}, {4, "gpu-03 gpu-04 gpu-85 gpu-86", "[[0 1] [2 3]]"}} {
		plan, release, err := create(tt.n, map[string]any{"networkMbps": 999})
		if err != nil {
			t.Fatal(err)
		}
		if doc, err := json.Marshal(plan); err != nil || strings.Contains(strings.ToLower(string(doc)), "networkmbps") {
			t.Fatalf("customer network speed reached the create job: %v", err)
		}
		if got := strings.Join(plan.Req.GPUMappingIDs, " "); got != tt.ids || fmt.Sprint(plan.Req.GPU["groups"]) != tt.groups {
			t.Fatalf("%d GPUs: %s, %v", tt.n, got, plan.Req.GPU)
		}
		if gpu, _ := pendingServerData(plan.Req, "BUILD", "")["server"].(map[string]any)["gpu"].(map[string]any); gpu["count"] != tt.n {
			t.Fatalf("the row of a server being built says %v", gpu)
		}
		release()
	}
	if _, _, err := create(4, map[string]any{"gpuSameSocket": true}); status(err) != http.StatusConflict || !strings.Contains(err.Error(), "one CPU socket") {
		t.Fatalf("four on one socket: %v", err)
	}
	if _, _, err := create(3, map[string]any{"gpuSameSocket": "true"}); status(err) != http.StatusBadRequest {
		t.Fatalf("gpuSameSocket that is no boolean: %v", err)
	}

	// Twelve creates at once on five cards.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var got []string
	var releases []func()
	for range 12 {
		wg.Go(func() {
			plan, release, err := create(1, nil)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				got, releases = append(got, plan.Req.GPUMappingIDs...), append(releases, release)
			} else if status(err) != http.StatusConflict {
				t.Errorf("a create that finds no card: %v", err)
			}
		})
	}
	wg.Wait()
	slices.Sort(got)
	if strings.Join(got, " ") != "gpu-03 gpu-04 gpu-85 gpu-86 gpu-87" {
		t.Fatalf("12 creates on 5 cards got %v", got)
	}
	for _, release := range releases[1:] {
		release()
	}

	// The one that still builds ends after the reservations were read and before the VMs are: its card stays its own.
	var held []PVEReservation
	if err := db.C("pveQuotaReservation").Find(ctx, pgdoc.M{}, &held); err != nil || len(held) != 1 || held[0].Node != "pve1" {
		t.Fatalf("%v %v", held, err)
	}
	mine := held[0].GPUMappings[0]
	end := func() {
		fake.vms[501] = "mapping=" + mine + ",pcie=1"
		if _, err := db.C("pveQuotaReservation").DeleteByID(ctx, held[0].ID); err != nil {
			t.Error(err)
		}
	}
	fake.mu.Lock()
	fake.listed = end
	fake.mu.Unlock()
	cards, err := h.gpuCards(ctx, ps, es, "nvidia-p40")
	if err != nil {
		t.Fatal(err)
	}
	if _, free := cards.Count("nvidia-p40"); free != 4 {
		t.Fatalf("%d free beside one that was just built", free)
	}

	// A rollback or restore to a card that another server has by now.
	other := &cloud.CloudResource{ExternalID: "502"}
	fake.mu.Lock()
	fake.vms[502] = ""
	fake.mu.Unlock()
	target := pve.VMConfig{"hostpci0": "mapping=" + mine}
	guard := func(cr *cloud.CloudResource) error {
		release := func() {}
		_, err := h.pveRestoreGuard(ps, proj, es, cr, "r", &release)(ctx, pve.VMConfig{"name": "g", "memory": "512"}, target)
		return err
	}
	if err := h.holdGPUsBack(ctx, ps, proj, es, other, nil, target, "r"); status(err) != http.StatusConflict {
		t.Fatalf("a card of server 501: %v", err)
	}
	if err := guard(other); status(err) != http.StatusConflict {
		t.Fatalf("a restore to a card of server 501: %v", err)
	}
	if err := h.holdGPUsBack(ctx, ps, proj, es, &cloud.CloudResource{ExternalID: "501"}, target, target, "r"); err != nil {
		t.Fatalf("its own card: %v", err)
	}

	// The reservation ran out while the create waited: nothing would hold its card.
	fake.mu.Lock()
	fake.nodes = func() {
		if _, err := db.C("pveQuotaReservation").DeleteMany(ctx, pgdoc.M{}); err != nil {
			t.Error(err)
		}
	}
	fake.mu.Unlock()
	if plan, _, err := create(1, nil); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("a create without a reservation got %v (%v)", plan, err)
	}

	caps, err := h.gpuCapacityForService(ctx, es)
	if err != nil || len(caps) != 1 {
		t.Fatalf("%v %v", caps, err)
	}
	if c := caps[0]; c.Model != "nvidia-p40" || c.Total != 5 || c.Available != 4 || c.MaxPerServer != 4 || c.MaxOnOneSocket < 2 {
		t.Fatalf("capacity %+v", c)
	}
}

// The image with the NVIDIA driver: refused at create and rebuild for a card the driver does not support, and for a GeForce
// card until the operator turns it on. Nothing else is refused, whatever the switch says.
func TestNvidiaImageAndItsCards(t *testing.T) {
	ctx := context.Background()
	const mine = "mapping=gpu-03,pcie=1"
	fake := &gpuFake{cards: []string{"03 0", "04 0"}, vms: map[int]string{101: mine, 102: ""}} // card 04 is free
	g := newGPUPortal(ctx, t, fake)
	drivers, images := []string{"ubuntu-2604-nvidia", "ubuntu-2404-nvidia"}, map[string]any{}
	for _, slug := range append([]string{"debian", "debian-13-nvidia", "ubuntu-2204-nvidia"}, drivers...) {
		images[slug] = map[string]any{"vmid": 9000, "node": "pve1"}
	}
	g.es.Config["templates"] = images
	const a6000, p40, rtx3090 = "10de:2230", "10de:1b38", "10de:2204"
	const geForce, old, silent, unread = "has not turned on the driver image for GeForce cards", "The driver image does not support this card",
		"The host of this GPU model does not answer", "The GPUs of this server cannot be read right now"

	set := func(change func()) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		change()
	}
	create := func(flavor, image string) error {
		_, release, err := g.create(1, map[string]any{"flavorId": flavor, "imageId": image})
		if err == nil {
			release()
		}
		return err
	}
	serverRows := map[string]*cloud.CloudResource{}
	for _, id := range []string{"101", "102"} {
		row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ExternalID: id, Type: cloud.TypeServer, ProjectID: "p1", ServiceID: "svc", Data: map[string]any{"server": map[string]any{"status": "ACTIVE"}}})
		if err != nil {
			t.Fatal(err)
		}
		serverRows[id] = row
	}
	rebuild := func(server, image string) error {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		cr := serverRows[server]
		g.h.pveAction(w, r, &user.User{Sub: "alice"}, g.proj, g.es, cr, "REBUILD", map[string]any{"imageId": image})
		if w.Code != http.StatusOK {
			return httpx.NewError(w.Code, w.Code, w.Body.String())
		}
		var late bool
		set(func() { late = fake.cloned != nil })
		if !late {
			if _, err := g.h.serverRebuilds.DeleteByID(ctx, cr.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.Pool.Exec(ctx, `DELETE FROM durable_job WHERE kind=$1`, durablejobs.ServerRebuild); err != nil {
				t.Fatal(err)
			}
			return nil
		}
		runner := &ServerJobRunner{Handler: g.h, Jobs: g.h.serverJobs, Lease: time.Minute}
		for range 4 {
			if _, err := runner.runRebuildOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE kind=$1`, durablejobs.ServerRebuild); err != nil {
				t.Fatal(err)
			}
		}
		fresh, err := g.h.cloud.FindByID(ctx, cr.ID)
		if err != nil || fresh == nil {
			t.Fatalf("finished rebuild: %v", err)
		}
		status, _ := fresh.Data["server"].(map[string]any)
		if fault, ok := status["fault"].(map[string]any); ok {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, strAny(fault["message"]))
		}
		return nil
	}
	check := func(what string, err error, status int, says string) {
		t.Helper()
		if says == "" && err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if says != "" && (errStatus(err) != status || !strings.Contains(err.Error(), says)) {
			t.Errorf("%s: got %v, want %d %q", what, err, status, says)
		}
	}
	untouched := func(what string, cloned bool) { // server 101 was not stopped and has its disk; cloned: the new one was copied by then
		t.Helper()
		set(func() {
			if slices.ContainsFunc(fake.did, func(d string) bool { return strings.Contains(d, " 101/") }) || slices.Contains(fake.did, "POST 9000/clone") != cloned {
				t.Errorf("%s: %v", what, fake.did)
			}
		})
	}
	if _, err := g.db.C("flavor").InsertOne(ctx, pgdoc.M{"_id": "plain", "slug": "plain", "name": "p", "vcpus": 1, "ramMb": 512, "diskGb": 10, "active": true}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, id, model string
		silent          bool
		on              any
		status          int
		says            string // "" = the driver image is not refused
	}{
		{"GeForce, never asked", rtx3090, "GA102 [GeForce RTX 3090]", false, nil, http.StatusConflict, geForce},
		{"GeForce, off", rtx3090, "GA102 [GeForce RTX 3090]", false, false, http.StatusConflict, geForce},
		{"GeForce, on", rtx3090, "GA102 [GeForce RTX 3090]", false, true, 0, ""},
		{"workstation, off", a6000, "GA102GL [RTX A6000]", false, false, 0, ""},
		{"no name, off", a6000, "", false, false, http.StatusConflict, geForce},
		{"no answer, off", a6000, "GA102GL [RTX A6000]", true, false, http.StatusServiceUnavailable, silent},
		{"no answer, on", a6000, "GA102GL [RTX A6000]", true, true, 0, ""},
		{"older than Turing, on", p40, "GP102GL [Tesla P40]", false, true, http.StatusConflict, old},
		{"older than Turing, off", p40, "GP102GL [Tesla P40]", false, false, http.StatusConflict, old},
	} {
		set(func() { fake.id, fake.model, fake.silent = tt.id, tt.model, tt.silent })
		delete(g.es.Config, "nvidiaDriver")
		if tt.on != nil {
			g.es.Config["nvidiaDriver"] = map[string]any{"geforce": tt.on}
		}
		g.save(ctx, t, g.es.Config["gpus"].(map[string]any)) // under the place lock the provider is read again
		for _, driver := range drivers {
			set(func() { fake.did = nil })
			check(tt.name+", create "+driver, create("g1", driver), tt.status, tt.says)
			check(tt.name+", rebuild to "+driver, rebuild("101", driver), tt.status, tt.says)
			if tt.says != "" {
				untouched(tt.name+", rebuild to "+driver, false)
			}
			check(tt.name+", create without a GPU", create("plain", driver), 0, "")
			check(tt.name+", rebuild without a GPU", rebuild("102", driver), 0, "")
		}
		// The same card with any other image, an operator's own of a like name too.
		for _, image := range []string{"debian", "debian-13-nvidia", "ubuntu-2204-nvidia"} {
			check(tt.name+", create "+image, create("g1", image), 0, "")
			check(tt.name+", rebuild to "+image, rebuild("101", image), 0, "")
		}
	}

	// What Proxmox says of the cards changes between two looks. The switch is on: the age of a card counts all the same.
	// The last case stored the switch as off: turned off while a create waits for the place lock.
	g.es.Config["nvidiaDriver"] = map[string]any{"geforce": true}
	set(func() { fake.id, fake.model, fake.silent = rtx3090, "GA102 [GeForce RTX 3090]", false })
	check("create, GeForce turned off meanwhile", create("g1", drivers[0]), http.StatusConflict, geForce)
	g.save(ctx, t, g.es.Config["gpus"].(map[string]any))
	good := func() {
		fake.id, fake.ids, fake.far, fake.hidden, fake.cloned, fake.did, fake.vms[101] = a6000, nil, "", false, nil, nil, mine
	}
	for _, driver := range drivers {
		// The usual mapping has an entry for each node: a rebuild looks at the card of the server's own node.
		set(func() { good(); fake.far = p40 })
		check("rebuild beside an old card on another node", rebuild("101", driver), 0, "")
		check("create, one card of the model is old", create("g1", driver), http.StatusConflict, old)

		// A list without the server's card is no yes, whatever else is in it.
		set(func() { good(); fake.hidden = true })
		check("rebuild, the mapping is not in the list", rebuild("101", driver), http.StatusServiceUnavailable, unread)
		untouched("rebuild, the mapping is not in the list", false)
		set(func() { good(); fake.hidden, fake.far = true, a6000 })
		check("rebuild, the mapping has another node only", rebuild("101", driver), http.StatusServiceUnavailable, unread)
		untouched("rebuild, the mapping has another node only", false)
		check("rebuild without a GPU beside them", rebuild("102", driver), 0, "")

		// While the new disk is copied the mapping gets another card, or the server another mapping.
		set(func() { good(); fake.cloned = func() { fake.id = p40 } })
		check("rebuild, another card in the mapping", rebuild("101", driver), http.StatusConflict, old)
		untouched("rebuild, another card in the mapping", true)
		set(func() {
			good()
			fake.cloned = func() { fake.vms[101] = "mapping=gpu-04,pcie=1"; fake.ids = []string{p40} }
		})
		check("rebuild, another mapping", rebuild("101", driver), http.StatusConflict, old)
		untouched("rebuild, another mapping", true)

		// A create reads the mappings before the placement and for it, and the card can change before either read or after.
		for n := 1; n <= 2; n++ {
			set(func() { good(); fake.id, fake.ids = p40, slices.Repeat([]string{a6000}, n) })
			check(fmt.Sprintf("create, another card after read %d", n), create("g1", driver), http.StatusConflict, old)
		}
		// It waits in the queue, and its disk is copied: the card is looked at right before the server gets it.
		for _, swap := range []bool{false, true} {
			set(good)
			plan, release, err := g.create(1, map[string]any{"imageId": driver})
			if err != nil {
				t.Fatal(err)
			}
			if swap {
				set(func() { fake.cloned = func() { fake.id = p40 } })
			}
			plan.Req.SecurityGroups = nil // the fake has no firewall
			cr, err := g.h.pveRunPlan(ctx, g.ps, g.es, g.proj, plan, nil)
			release()
			if !swap && (err != nil || cr == nil) {
				t.Errorf("a create of %s: %v", driver, err)
			}
			if swap {
				check("a build whose card changed", err, http.StatusConflict, old)
				set(func() {
					if !slices.Contains(fake.did, "DELETE 200") || slices.Contains(fake.did, "POST 200/config") {
						t.Errorf("a build whose card changed: %v", fake.did)
					}
				})
			}
		}
	}
	var held []PVEReservation
	if err := g.db.C("pveQuotaReservation").Find(ctx, pgdoc.M{}, &held); err != nil || len(held) != 0 {
		t.Errorf("holds after creates that were refused or given back: %v %v", held, err)
	}
}

// The cards set apart for Kubernetes nodes go to no server, also when no other is left.
func TestServerCreateLeavesKubernetesGPUs(t *testing.T) {
	ctx := context.Background()
	fake := &gpuFake{cards: []string{"85 1"}, pool: []string{"03", "04"}, vms: map[int]string{501: "mapping=k8s-p40,pcie=1"}}
	g := newGPUPortal(ctx, t, fake)
	gpus := g.es.Config["gpus"].(map[string]any)
	gpus["k8s-p40"] = map[string]any{"alias": "nvidia-p40", "kubernetes": true}
	g.save(ctx, t, gpus)
	plan, _, err := g.create(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Req.GPUMappingIDs; len(got) != 1 || got[0] != "gpu-85" {
		t.Fatalf("the server got %v", got)
	}
	if plan, _, err := g.create(1, nil); errStatus(err) != http.StatusConflict {
		t.Fatalf("a second server on one card got %v (%v)", plan, err)
	}
	delete(gpus, "gpu-85")
	if _, _, err := g.create(1, nil); errStatus(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "has no PCI mapping on this provider") {
		t.Fatalf("a model that only Kubernetes nodes have: %v", err)
	}
}

// k8sMark is a provider's gpus with the pool of a gpuFake, for servers or set apart for Kubernetes nodes.
func k8sMark(apart bool) map[string]any {
	return map[string]any{"k8s-p40": map[string]any{"alias": "nvidia-p40", "kubernetes": apart}}
}

// The operator sets a card apart while a create of a server is on its way. The request that waits for the place lock and
// the job that waits for its turn both know the provider from before.
func TestServerCreateGPUSetApartMeanwhile(t *testing.T) {
	ctx := context.Background()
	fake := &gpuFake{cards: []string{"85 1"}, pool: []string{"03"}, vms: map[int]string{501: "mapping=gpu-85,pcie=1"}}
	g := newGPUPortal(ctx, t, fake)
	g.es.Config["gpus"] = k8sMark(false)
	g.save(ctx, t, k8sMark(false))
	plan, release, err := g.create(1, nil)
	if err != nil || len(plan.Req.GPUMappingIDs) != 1 {
		t.Fatalf("before the mark: %v %v", plan, err)
	}
	release()
	both := k8sMark(true)
	both["gpu-85"] = map[string]any{"alias": "nvidia-p40"}
	g.save(ctx, t, both)
	if plan, _, err := g.create(1, nil); errStatus(err) != http.StatusConflict || !strings.Contains(err.Error(), "No capacity") {
		t.Fatalf("a create that read the provider before the mark, with the other card in use, got %v (%v)", plan, err)
	}
	g.save(ctx, t, k8sMark(true))
	if plan, _, err := g.create(1, nil); errStatus(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "has no PCI mapping on this provider") {
		t.Fatalf("a create that read the provider before the mark got %v (%v)", plan, err)
	}

	runner := &ServerJobRunner{Jobs: g.h.serverJobs, Handler: g.h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	for _, apart := range []bool{true, false} { // false: the same plan goes on to its clone
		g.save(ctx, t, k8sMark(apart))
		row, reservation := queueServerJob(ctx, t, g.h, "p1", "g", func(p *pveServerPlan) { p.Req.GPUMappingIDs = plan.Req.GPUMappingIDs })
		if did, err := runner.RunOnce(ctx); !did || err != nil {
			t.Fatal(did, err)
		}
		row, err := g.h.cloud.FindByID(ctx, row.ID)
		if err != nil || row == nil {
			t.Fatal(row, err)
		}
		if refused := strings.Contains(fmt.Sprint(row.Data), serverCreateGPUGone); refused != apart || (fake.clones == 0) != apart {
			t.Errorf("set apart %v: %d clones, %v", apart, fake.clones, row.Data)
		}
		if n, err := g.db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); err != nil || apart && n != 0 {
			t.Errorf("a create that was refused still holds its card: %d %v", n, err)
		}
	}
}

// A backup and a snapshot name the card a server had then. If it is set apart for Kubernetes nodes by now, neither brings
// it back, whoever has it, and the server is not touched.
func TestNoServerGoesBackToAKubernetesGPU(t *testing.T) {
	ctx := context.Background()
	fake := &gpuFake{pool: []string{"03"}, vms: map[int]string{101: "", 501: "mapping=k8s-p40,pcie=1"}, back: "mapping=k8s-p40,pcie=1"}
	g := newGPUPortal(ctx, t, fake)
	g.es.Config["gpus"] = k8sMark(false) // read before the operator's save
	row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "g", "status": "ACTIVE", "flavor": map[string]any{"vcpus": 1, "ram": 512, "disk": 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		when  string
		apart bool
		held  string // by VM 501
		want  int
	}{{"set apart and in use", true, fake.back, http.StatusConflict}, {"set apart and free", true, "", http.StatusConflict}, {"for servers and free", false, "", http.StatusOK}} {
		g.save(ctx, t, k8sMark(tt.apart))
		for action, do := range map[string]func(http.ResponseWriter, *http.Request, *user.User, *Project, *externalservice.ExternalService, *cloud.CloudResource, string, map[string]any) bool{
			"RESTORE_BACKUP": g.h.pveBackupAction, "ROLLBACK_SNAPSHOT": g.h.pveSnapshotAction} {
			tasks := 0
			fake.mu.Lock()
			fake.vms[101], fake.vms[501], fake.task = "", tt.held, func() { tasks++ }
			fake.mu.Unlock()
			w := httptest.NewRecorder()
			do(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{ID: "u"}, g.proj, g.es, row, action, map[string]any{"id": "nas:backup/a", "name": "s1"})
			if w.Code != tt.want || (tasks != 0) != (tt.want == http.StatusOK) || tt.apart && !strings.Contains(w.Body.String(), "reserved for Kubernetes nodes") {
				t.Errorf("%s, %s: %d %s, %d tasks", tt.when, action, w.Code, w.Body, tasks)
			}
			if n, err := g.db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"vmid": 101}); err != nil || n != 0 {
				t.Errorf("%s, %s: %d holds %v", tt.when, action, n, err)
			}
		}
	}
}

func TestRestoreKeepsOwnNetworkSpeed(t *testing.T) {
	ctx := t.Context()
	const uuid = "11111111-1111-4111-8111-000000000101"
	const nic = "virtio=BC:24:11:00:00:01,bridge=v1,firewall=1"
	fake := &gpuFake{vms: map[int]string{101: ""}, nic: nic + ",rate=23.841858", archiveNIC: nic + ",rate=11.920929"}
	g := newGPUPortal(ctx, t, fake)
	g.ps.NetworkSpeeds = NetworkSpeeds(g.db, g.h.pveFlavors, g.es.ID)
	rec := serverSpeed{ID: speedID(g.es.ID, "101"), ServiceID: g.es.ID, ProjectID: "p1", ServerID: "101", VMUUID: uuid,
		Mbps: 200, At: time.Now().UTC(), By: "operator"}
	if err := speedStore(g.db).Upsert(ctx, rec.ID, rec); err != nil {
		t.Fatal(err)
	}
	row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: g.es.ID, ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"pveUUID": uuid, "server": map[string]any{"name": "g", "status": "ACTIVE"}}})
	if err != nil {
		t.Fatal(err)
	}
	w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil)
	if !g.h.pveBackupAction(w, r, &user.User{ID: "u"}, g.proj, g.es, row, "RESTORE_BACKUP", map[string]any{"id": "nas:backup/a"}) || w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.startedNIC != nic+",rate=23.841858" {
		t.Fatalf("restored server started with %q", fake.startedNIC)
	}
}

// A restore leaves a VM without its cards in the config while it runs, and for good when it fails: they stay the
// server's, so that no create gets them and the next restore can bring them back.
func TestRestoreKeepsTheServersGPUs(t *testing.T) {
	ctx := context.Background()
	const mine = "mapping=gpu-03,pcie=1"
	fake := &gpuFake{cards: []string{"03 0"}, vms: map[int]string{101: mine}, back: mine}
	g := newGPUPortal(ctx, t, fake)
	row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "g", "status": "ACTIVE", "flavor": map[string]any{"vcpus": 1, "ram": 512, "disk": 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	set := func(change func()) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		change()
	}
	refused := func(when string) {
		t.Helper()
		if plan, release, err := g.create(1, nil); errStatus(err) != http.StatusConflict {
			t.Errorf("%s, another server got %v (%v)", when, plan.Req.GPUMappingIDs, err)
			release()
		}
	}
	act := func(action string, want int) {
		t.Helper()
		w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil)
		do := g.h.pveBackupAction
		if action == "ROLLBACK_SNAPSHOT" {
			do = g.h.pveSnapshotAction
		}
		during := false
		set(func() { fake.task = func() { during = true; refused("during " + action) } })
		if !do(w, r, &user.User{ID: "u"}, g.proj, g.es, row, action, map[string]any{"id": "nas:backup/a", "name": "s1"}) || w.Code != want || !during {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body)
		}
	}
	holds := func() (n int64) {
		n, _ = g.db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"vmid": 101})
		return n
	}

	set(func() { fake.fails = true })
	act("RESTORE_BACKUP", http.StatusConflict)
	refused("after a failed restore")
	// However long it waits; and a hold is no second server beside the VM.
	if _, err := g.db.C("pveQuotaReservation").SetFields(ctx, pgdoc.M{"vmid": 101}, pgdoc.M{"createdAt": time.Now().UTC().AddDate(0, -1, 0)}, nil); err != nil {
		t.Fatal(err)
	}
	refused("a month after a failed restore")
	if queued, err := g.h.pveQueuedServers(ctx, g.es); err != nil || len(queued(nil)) != 0 {
		t.Errorf("the server counts twice: %v", err)
	}

	set(func() { fake.fails = false })
	act("RESTORE_BACKUP", http.StatusOK)
	if fake.vms[101] != mine || holds() != 0 {
		t.Fatalf("restored to %q with %d holds", fake.vms[101], holds())
	}
	refused("after the restore")

	// A rollback to a time when it had the card, which nobody has now.
	set(func() { fake.vms[101] = "" })
	act("ROLLBACK_SNAPSHOT", http.StatusOK)
	if holds() != 0 {
		t.Fatal("a rollback that ended still holds")
	}

	// A rollback that comes and goes right before a restore begins leaves the restore its hold.
	set(func() {
		fake.vms[101] = mine
		fake.posted = func() {
			during := fake.task // what the restore's own task asks
			act("ROLLBACK_SNAPSHOT", http.StatusOK)
			if holds() != 1 {
				t.Errorf("%d holds of a restore about to begin", holds())
			}
			set(func() { fake.task = during })
		}
	})
	act("RESTORE_BACKUP", http.StatusOK)
	if holds() != 0 {
		t.Fatalf("%d holds after both", holds())
	}

	// Its delete gives back what a failed restore held.
	set(func() { fake.vms[101], fake.fails = mine, true })
	act("RESTORE_BACKUP", http.StatusConflict)
	set(func() { fake.fails = false })
	if err := g.h.pveDeleteResource(ctx, g.es, g.proj, row, true); err != nil || holds() != 0 {
		t.Fatalf("%v, %d holds", err, holds())
	}
	if _, _, err := g.create(1, nil); err != nil {
		t.Fatalf("the card of a deleted server: %v", err)
	}
}

// The GPUs that a restore or a rollback gives a server are in the project's quota from its start: a node group at another
// location finds them in use before the server's row says so, and after a restore that failed, whose next one brings them back.
func TestRestoreHoldsTheGPUQuota(t *testing.T) {
	ctx := context.Background()
	const mine, over = "mapping=gpu-03,pcie=1", "GPU quota exceeded for nvidia-p40: 1 in use, 1 requested, limit 1"
	fake := &gpuFake{cards: []string{"03 0"}, vms: map[int]string{101: ""}, back: mine}
	g := newGPUPortal(ctx, t, fake)
	g.proj.Quota = map[string]any{"gpu": map[string]any{"nvidia-p40": 1}}
	row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "g", "status": "ACTIVE", "flavor": map[string]any{"vcpus": 1, "ram": 512, "disk": 10, "extra_specs": map[string]any{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	group := func() (func(), error) {
		return g.h.kamajiHoldGPUs(ctx, g.proj, &externalservice.ExternalService{ID: "elsewhere"}, nil, "", []kamaji.NodeGroup{
			{Name: "gpu", Count: 1, GPUs: &kamaji.MachineGPUs{Mapping: "k8s-p40", Count: 1, Model: "nvidia-p40"}}})
	}
	refused := func(when string) {
		t.Helper()
		release, err := group()
		release()
		if err == nil || !strings.Contains(err.Error(), over) {
			t.Errorf("a node group elsewhere, %s: %v", when, err)
		}
	}
	// act runs an action on the server, which has no GPU now, and asks for the group while its task runs.
	act := func(action string, fails bool, want int) (body string, ran bool) {
		t.Helper()
		fake.mu.Lock()
		fake.vms[101], fake.fails, fake.task = "", fails, func() {
			ran = true
			refused("during " + action)
			if action == "ROLLBACK_SNAPSHOT" { // the fake brings the config back after a restore alone
				fake.mu.Lock()
				fake.vms[101] = mine
				fake.mu.Unlock()
			}
		}
		fake.mu.Unlock()
		g.h.pveRefreshServerRow(ctx, g.ps, g.proj, row)
		do := g.h.pveBackupAction
		if action == "ROLLBACK_SNAPSHOT" {
			do = g.h.pveSnapshotAction
		}
		w := httptest.NewRecorder()
		if !do(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{ID: "u"}, g.proj, g.es, row, action, map[string]any{"id": "nas:backup/a", "name": "s1"}) || w.Code != want {
			t.Fatalf("%s: %d %s, want %d", action, w.Code, w.Body, want)
		}
		return w.Body.String(), ran
	}
	for _, action := range []string{"RESTORE_BACKUP", "ROLLBACK_SNAPSHOT"} {
		if _, ran := act(action, false, http.StatusOK); !ran {
			t.Fatalf("%s ran no task", action)
		}
		refused("after " + action)
		// The group first: its request holds the last GPU of the quota, and the server is not touched.
		fake.mu.Lock()
		fake.vms[101] = ""
		fake.mu.Unlock()
		g.h.pveRefreshServerRow(ctx, g.ps, g.proj, row)
		release, err := group()
		if err != nil {
			t.Fatal(err)
		}
		if body, ran := act(action, false, http.StatusConflict); ran || !strings.Contains(body, over) {
			t.Errorf("%s beside a node group that is being written: %s, ran %v", action, body, ran)
		}
		release()
	}
	act("RESTORE_BACKUP", true, http.StatusConflict)
	refused("after a failed restore")
	if _, ran := act("RESTORE_BACKUP", false, http.StatusOK); !ran {
		t.Error("the next restore of the server was refused what it holds itself")
	}
	// It looks only once the check before it has written what it gave: here one that holds the project's lock.
	unlock, herr := g.h.gpuQuotaLock(ctx, "p1")
	if herr != nil {
		t.Fatal(herr)
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		now := time.Now().UTC()
		if _, err := g.db.C("pveQuotaReservation").InsertOne(ctx, PVEReservation{ID: "b", ServiceID: "elsewhere", ProjectID: "p1", GPUModel: "nvidia-p40", GPUCount: 1,
			CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Error(err)
		}
		unlock()
	}()
	if body, ran := act("RESTORE_BACKUP", false, http.StatusConflict); ran || !strings.Contains(body, over) {
		t.Errorf("a restore beside a check that ends later: %s, ran %v", body, ran)
	}
}

// What a request read of another location's clusters for its placement is not what the GPU quota goes by: an edit there may have
// ended since, and given its hold back.
func TestGPUQuotaReadsTheClustersAgain(t *testing.T) {
	ctx := context.Background()
	g := newGPUPortal(ctx, t, &gpuFake{})
	for coll, doc := range map[string]pgdoc.M{
		"externalService": {"_id": "k8s-b", "name": "k8s-b", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji"}},
		"cloudResource": {"_id": "c1", "serviceId": "k8s-b", "projectId": "p1", "type": cloud.TypeKubernetesCluster, "externalId": "pc-c-b",
			"data": pgdoc.M{"cluster": pgdoc.M{}}},
		"kamajiAutoscale": {"_id": kamajiGPUMark("k8s-b")},
	} {
		if _, err := g.db.C(coll).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	g.h.SetKamaji(func(*externalservice.ExternalService) (*kamaji.Service, error) { return nil, errors.New("read again") })
	once := kamajiReadOnce(ctx)
	once.Value(kamajiReadsKey{}).(kamajiReads)["k8s-b"] = kamajiRead{}
	if _, _, err := g.h.gpusUsed(once, "p1", ""); err == nil || !strings.Contains(err.Error(), "read again") {
		t.Errorf("the check went by the earlier read: %v", err)
	}
}
