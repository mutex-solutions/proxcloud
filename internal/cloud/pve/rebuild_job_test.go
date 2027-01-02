package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
)

// rebuildSite is a Proxmox with server 101 (boot disk, one data disk) and the image 9000. It keeps what each write did,
// as Proxmox does: a detached disk is parked as unusedN and leaves the boot order, and a stale digest is refused.
type rebuildSite struct {
	t  *testing.T
	mu sync.Mutex

	node, status string
	cfg          VMConfig
	digest       int
	gone         bool // the server was deleted

	next       int // the first id Proxmox calls free
	other      int // an id another VM has
	donorID    int
	donor      VMConfig
	snapshots  []string
	donorNode  string
	newVol     string   // volume name allocated by storage on reassign
	seed       string   // the instance-id the server would boot with ("" = it has no seed)
	boots      []string // "disk seed" of each start
	did        []string // every change that was accepted
	exits      map[string]string
	hold       string // the change whose task runs until release
	release    func()
	before     func(change string)      // an edit from outside, right before a change is served
	served     func(change string) bool // true: the answer to the change is lost
	refuse     int                      // so many clones are refused by the template's lock
	noTaskList bool
	ha         []HAResource // requested state, independent of the QEMU process
	crmState   string       // HA's runtime state can lag the requested stop
	denyHA     bool
	noPower    bool
	denyStop   bool
	noStart    string // starts have no effect: "task fails", "refused", or "no effect" for a task that ends well
	bios       string // the image's firmware
	starting   bool   // a power task visible before the QEMU process
	hidden     bool   // the donor is in no pool, so the token does not see it
	lostLog    bool   // the node lost the logs of its tasks
	cloning    bool   // a clone of the image runs

	imageDisk    string
	storageDefs  []StorageDef
	cloneRefusal string
	busy         map[string]int // so many times the VM's lock is not had for a change: at once, or in its task (busyInTask)
	busyInTask   bool
	busyText     string // what is said then ("" = busyLockFile, "595" = no connection to the node)
	pollLost     int    // so many looks at a resize's task get no answer
}

const (
	siteOld   = "store:vm-101-disk-0"
	siteNew   = "store:vm-101-disk-1"
	siteData  = "store:vm-101-disk-2,size=2G"
	siteUUID  = "uuid=11111111-1111-4111-8111-111111111111"
	siteOrder = "order=scsi0;scsi1"
)

var rebuildReq = RebuildReq{ProjectID: "p1", ServerID: "101", TemplateVMID: 9000, TemplateNode: "pve1", ImageSlug: "new"}

func newRebuildSite(t *testing.T) *rebuildSite {
	return &rebuildSite{t: t, node: "pve1", status: "running", next: 200, newVol: siteNew, seed: "old", exits: map[string]string{}, ha: []HAResource{}, crmState: "stopped",
		cfg: VMConfig{"smbios1": siteUUID, "name": "web", "scsi0": siteOld + ",size=8G", "scsi1": siteData, "boot": siteOrder,
			"tags": "proxcloud;img-old;pc-c-100"}}
}

func (f *rebuildSite) service() *Service {
	f.t.Helper()
	srv := httptest.NewServer(pvetest.StoreTags(f))
	f.t.Cleanup(srv.Close)
	c, err := New(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"})
	if err != nil {
		f.t.Fatal(err)
	}
	return &Service{C: c, PoolPrefix: "tp-"}
}

// request is rebuildReq with a seed that the site boots with.
func (f *rebuildSite) request() RebuildReq {
	req := rebuildReq
	req.Reseed = func(_ context.Context, node string, _ int, restore bool) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		want := "new"
		if restore {
			want = "old"
		}
		if f.seed == want || f.seed == "" {
			return nil
		}
		if node != f.node {
			f.t.Errorf("seed written on %s, the server is on %s", node, f.node)
		}
		if f.exits["seed "+want] != "" {
			return ErrRebuildSeedFailed
		}
		f.seed = want
		f.did = append(f.did, "seed "+want)
		if f.served != nil && f.served("seed "+want) {
			return context.Canceled
		}
		return nil
	}
	return req
}

func (f *rebuildSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	fail := func(code int, message string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": message, "errors": map[string]string{"vmid": message}})
	}
	if r.Method != http.MethodGet && f.before != nil {
		f.before(f.name(r, p))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, donor := "/nodes/"+f.node+"/qemu/101", fmt.Sprintf("/nodes/%s/qemu/%d", f.donorNode, f.donorID)
	// change serves a write: its task ends at once, unless it is held or fails.
	change := func(effect func()) {
		name := f.name(r, p)
		if f.busy[name] > 0 {
			f.busy[name]--
			text := cmp.Or(f.busyText, busyLockFile)
			switch {
			case f.busyInTask:
				f.exits["busy"] = text
				say("UPID:pve1:1:2:3:busy:101:u:")
			case text == "595":
				w.WriteHeader(595)
			default:
				dies(text)(w, r)
			}
			return
		}
		f.did = append(f.did, name)
		switch {
		case f.hold == name && f.release == nil:
			f.release = effect
		case f.exits[name] == "" || name == "start":
			effect()
		}
		if f.served != nil && f.served(name) {
			panic(http.ErrAbortHandler) // the answer is lost
		}
		say("UPID:pve1:1:2:3:" + strings.ReplaceAll(name, ":", "=") + ":101:u:")
	}
	switch {
	case p == "/cluster/resources":
		rows := []map[string]any{}
		if !f.gone {
			rows = append(rows, map[string]any{"vmid": 101, "type": "qemu", "pool": "tp-p1", "node": f.node, "name": "web"})
		}
		if f.donor != nil && !f.hidden {
			rows = append(rows, map[string]any{"vmid": f.donorID, "type": "qemu", "pool": "tp-p1", "node": f.donorNode, "name": f.donor.Str("name")})
		}
		say(rows)
	case p == "/cluster/nextid" && r.Form.Get("vmid") != "":
		id, _ := strconv.Atoi(r.Form.Get("vmid"))
		if id == 101 && !f.gone || f.donor != nil && id == f.donorID || id == f.other {
			fail(http.StatusBadRequest, fmt.Sprintf("VM %d already exists", id))
			return
		}
		say(r.Form.Get("vmid"))
	case p == "/cluster/nextid":
		say(strconv.Itoa(f.next))
	case p == "/cluster/options":
		say(map[string]any{})
	case p == "/access/permissions" && r.Form.Get("path") == "/vms/101":
		privs := map[string]int{"VM.Audit": 0}
		if !f.noPower {
			privs["VM.PowerMgmt"] = 0 // effective on this VM, with no propagation required
		}
		say(map[string]any{"/vms/101": privs})
	case p == "/cluster/ha/resources" && r.Method == http.MethodGet:
		if f.denyHA {
			fail(http.StatusForbidden, "cannot read HA")
			return
		}
		say(f.ha)
	case strings.HasSuffix(p, "/tasks"):
		rows := []NodeTask{}
		if f.starting {
			rows = append(rows, NodeTask{ID: "101", Type: "qmstart"})
		}
		if f.release != nil {
			rows = append(rows, NodeTask{ID: fmt.Sprintf("%d-scsi0>101-scsi0", f.donorID), Type: "qmmove"})
		}
		if f.cloning {
			rows = append(rows, NodeTask{ID: "9000", Type: "qmclone"})
		}
		if f.noTaskList {
			say(nil)
			return
		}
		say(rows)
	case strings.Contains(p, "/tasks/UPID") && f.lostLog:
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"data":null,"errors":{"upid":"no such task"}}`)
	case strings.Contains(p, "/tasks/UPID"):
		name := strings.ReplaceAll(strings.Split(p, ":")[5], "=", ":")
		if name == "resize" && f.pollLost > 0 {
			f.pollLost--
			w.WriteHeader(595)
			return
		}
		st := map[string]string{"status": "stopped", "exitstatus": "OK"}
		if f.release != nil && name == f.hold {
			st = map[string]string{"status": "running"}
		} else if exit := f.exits[name]; exit != "" {
			st["exitstatus"] = exit
		}
		say(st)
	case p == "/storage":
		say(f.storageDefs)
	case p == "/nodes/pve1/qemu/9000/config":
		say(VMConfig{"template": 1, "bios": f.bios, "scsi0": f.imageDisk})
	case p == "/nodes/pve1/qemu/9000/clone":
		if f.cloneRefusal != "" {
			dies(f.cloneRefusal)(w, r)
			return
		}
		if f.refuse > 0 {
			f.refuse--
			fail(http.StatusInternalServerError, "can't lock file '/var/lock/qemu-server/lock-9000.conf' - got timeout")
			return
		}
		if r.Form.Get("storage") != "store" {
			f.t.Errorf("the copy goes to storage %q, not the old disk's", r.Form.Get("storage"))
		}
		change(func() {
			f.donorID, _ = strconv.Atoi(r.Form.Get("newid"))
			f.donorNode = f.node
			f.donor = VMConfig{"name": r.Form.Get("name"), "digest": "original", "sata0": fmt.Sprintf("store:vm-%d-disk-0,size=4G", f.donorID), "scsi0": "store:vm-0-disk-9,size=1G", "boot": "order=sata0"}
		})
	case f.donor != nil && f.hidden && strings.HasPrefix(p, donor):
		fail(http.StatusForbidden, "Permission check failed (/vms/200, VM.Audit)")
	case f.donor != nil && f.donor.Str("lock") != "" && p == donor && r.Method == http.MethodDelete:
		f.t.Error("a locked donor was sent a destroy, which Proxmox refuses")
		fail(http.StatusInternalServerError, "VM is locked ("+f.donor.Str("lock")+")")
	case f.donor != nil && p == donor+"/config" && r.Method == http.MethodGet:
		say(f.donor)
	case f.donor != nil && p == donor+"/config":
		if r.Form.Get("digest") != f.donor.Str("digest") || diskVol(r.Form.Get("sata0")) != diskVol(f.donor.Str("sata0")) {
			f.t.Error("donor edit did not bind the original drive and digest")
		}
		change(func() { f.donor["sata0"], f.donor["digest"] = r.Form.Get("sata0"), "marked" })
	case f.donor != nil && p == donor+"/move_disk":
		if r.Form.Get("digest") != f.donor.Str("digest") || r.Form.Get("target-digest") != strconv.Itoa(f.digest) {
			fail(http.StatusInternalServerError, "detected modified configuration")
			return
		}
		if r.Form.Get("disk") != "sata0" || f.node != f.donorNode {
			f.t.Errorf("moved %s from %s to %s", r.Form.Get("disk"), f.donorNode, f.node)
		}
		change(func() {
			if slot := r.Form.Get("target-disk"); f.cfg.Str(slot) != "" || f.status != "stopped" {
				f.t.Errorf("a disk was moved onto %s of a server that is %s: %v", slot, f.status, f.cfg)
			} else {
				// PVE re-parses the source drive for the destination bus and replaces only its file.
				_, opts, _ := strings.Cut(f.donor.Str("sata0"), ",")
				f.cfg[slot] = f.newVol + "," + opts
				f.digest++
			}
			delete(f.donor, "sata0")
		})
	case f.donor != nil && p == donor && r.Method == http.MethodDelete:
		if r.URL.Query().Has("destroy-unreferenced-disks") {
			f.t.Error("the donor went with volumes that are not its own")
		}
		change(func() { f.donor = nil })
	case f.gone || !strings.HasPrefix(p, vm+"/"):
		fail(http.StatusInternalServerError, "Configuration file does not exist: "+r.Method+" "+p)
	case p == vm+"/status/current":
		if f.status == "unreadable" {
			fail(http.StatusInternalServerError, "status unavailable")
			return
		}
		status := map[string]any{"status": f.status, "name": "web", "ha": map[string]string{"state": f.crmState}}
		switch f.status {
		case "running":
			status["qmpstatus"] = "running"
		case "missing-qmp":
			status["status"] = "running"
		case "paused":
			status["status"], status["qmpstatus"] = "running", "paused"
		case "locked":
			status["status"], status["qmpstatus"], status["lock"] = "running", "running", "migrate"
		}
		say(status)
	case p == vm+"/snapshot":
		rows := []map[string]string{{"name": "current"}}
		for _, name := range f.snapshots {
			rows = append(rows, map[string]string{"name": name})
		}
		say(rows)
	case p == vm+"/status/stop":
		if f.denyStop {
			fail(http.StatusForbidden, "cannot stop HA resource")
			return
		}
		change(func() { f.status = "stopped" })
	case p == vm+"/status/start":
		if f.noStart == "refused" {
			f.did = append(f.did, "start")
			fail(http.StatusInternalServerError, "no")
			return
		}
		change(func() {
			if f.noStart != "" {
				return
			}
			slot := bootSlot(f.cfg)
			f.boots = append(f.boots, diskVol(f.cfg.Str(slot))+" "+f.seed)
			if vol := diskVol(f.cfg.Str(slot)); slot == "" || f.seed != "" && (vol == siteOld && f.seed != "old" || vol == f.newVol && f.seed != "new") {
				f.t.Errorf("started %v with the seed %s", f.cfg, f.seed)
			}
			if exit := f.exits["start"]; exit == "" {
				f.status = "running"
			} else if diskVol(f.cfg.Str(slot)) == f.newVol {
				return // only the new disk does not start
			}
			f.status = "running"
			delete(f.exits, "start")
		})
	case p == vm+"/resize":
		change(func() {
			slot := r.Form.Get("disk")
			f.cfg[slot] = strings.Replace(f.cfg.Str(slot), ",size=4G", ",size="+r.Form.Get("size"), 1)
		})
	case p == vm+"/config" && r.Method == http.MethodGet:
		f.cfg["digest"] = strconv.Itoa(f.digest)
		say(f.cfg)
	case p == vm+"/config":
		if r.Form.Get("digest") != strconv.Itoa(f.digest) {
			fail(http.StatusInternalServerError, "detected modified configuration - file changed by other user? Try again.")
			return
		}
		change(func() { f.write(r) })
	default:
		fail(http.StatusInternalServerError, "no fake for "+r.Method+" "+p)
	}
}

// name says what a write does: "clone 200", "stop", "detach <volume>", "erase <volume>", "attach <volume>", "set <boot>".
func (f *rebuildSite) name(r *http.Request, p string) string {
	f.t.Helper()
	form := r.Form
	switch {
	case strings.HasSuffix(p, "/clone"):
		return "clone " + form.Get("newid")
	case strings.HasSuffix(p, "/config"):
		if !strings.HasSuffix(p, "/101/config") {
			return "mark donor"
		}
		if form.Has("boot") {
			return "set " + form.Get("boot")
		}
		if slot := form.Get("delete"); strings.HasPrefix(slot, "unused") {
			return "erase " + f.cfg.Str(slot)
		} else if slot != "" {
			return "detach " + diskVol(f.cfg.Str(slot))
		}
		for k := range form {
			if _, disk := diskSlotPrefix(k); disk {
				return "attach " + diskVol(form.Get(k))
			}
		}
		return "set " + form.Get("boot")
	case r.Method == http.MethodDelete:
		return "destroy"
	}
	return p[strings.LastIndex(p, "/")+1:]
}

func (f *rebuildSite) write(r *http.Request) {
	f.digest++
	if slot := r.Form.Get("delete"); slot != "" {
		vol := diskVol(f.cfg.Str(slot))
		delete(f.cfg, slot)
		if strings.HasPrefix(slot, "unused") {
			if vol == siteOld && (f.status != "running" || diskVol(f.cfg.Str(bootSlot(f.cfg))) != f.newVol ||
				len(f.boots) == 0 || f.boots[len(f.boots)-1] != f.newVol+" "+f.seed) {
				f.t.Errorf("the old disk was destroyed while the server is %s: %v, boots %v", f.status, f.cfg, f.boots)
			}
			return
		}
		for n := 0; ; n++ {
			if free := fmt.Sprintf("unused%d", n); f.cfg.Str(free) == "" {
				f.cfg[free] = vol
				break
			}
		}
		order := strings.Split(strings.TrimPrefix(f.cfg.Str("boot"), "order="), ";")
		f.cfg["boot"] = "order=" + strings.Join(slices.DeleteFunc(order, func(s string) bool { return s == slot }), ";")
		return
	}
	for k := range r.Form {
		if k == "digest" {
			continue
		}
		f.cfg[k] = r.Form.Get(k)
		if _, disk := diskSlotPrefix(k); disk {
			maps.DeleteFunc(f.cfg, func(slot string, v any) bool {
				return strings.HasPrefix(slot, "unused") && v == diskVol(f.cfg.Str(k))
			})
		}
	}
}

// runRebuild plans a rebuild and claims it until it is done, each claim with only what the last one saved.
func runRebuild(ctx context.Context, s *Service, req RebuildReq) (RebuildState, error) {
	return runRebuildWithCheckpoint(ctx, s, req, nil)
}

func runRebuildWithCheckpoint(ctx context.Context, s *Service, req RebuildReq, saved func(RebuildState)) (RebuildState, error) {
	var st RebuildState
	vm, err := s.ResolveVM(ctx, req.ProjectID, req.ServerID)
	if err == nil && vm == nil {
		err = errors.New("no server")
	}
	if err == nil {
		st, err = s.PlanRebuild(ctx, req, vm, "nonce")
	}
	if err != nil {
		return st, err
	}
	for range 200 {
		run := st
		err := s.ResumeRebuild(ctx, req, &run, func(context.Context) error {
			st = run
			if saved != nil {
				saved(st)
			}
			return nil
		})
		var ae *APIError // a write that was refused: the next claim looks at what is there
		if err != nil && !errors.Is(err, ErrRebuildUnsettled) && !errors.As(err, &ae) {
			return st, err
		}
		if st.Step == "done" {
			if st.Fault != "" {
				return st, errors.New(st.Fault)
			}
			return st, nil
		}
	}
	return st, fmt.Errorf("did not settle: %+v", st)
}

// settled checks that one set of disks is left and the server is as it was (old) or boots the new disk.
func (f *rebuildSite) settled(old bool) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	want, boot, image, seed := siteNew, "order=scsi0", "img-new", "new"
	if old {
		want, boot, image, seed = siteOld, siteOrder, "img-old", "old"
	}
	if f.donor != nil || f.status != "running" || f.cfg.Str("scsi0") != want+",size=8G" || f.cfg.Str("scsi1") != siteData || f.cfg.Str("unused0")+f.cfg.Str("unused1") != "" ||
		f.cfg.Str("boot") != boot || !HasTag(f.cfg.Str("tags"), image) || strings.Count(f.cfg.Str("tags"), "img-") != 1 || !HasTag(f.cfg.Str("tags"), "pc-c-100") || f.seed != seed {
		f.t.Fatalf("server %s, seed %s, donor %v: %v after %v", f.status, f.seed, f.donor, f.cfg, f.did)
	}
}

func TestDurableRebuildDonorIsHiddenButNotSwept(t *testing.T) {
	name := rebuildJobDonor("c1fad42f49c8c1fad42f49c8")
	if !ReservedName(name) || !ValidVMName(name) {
		t.Fatal("donor could enter inventory")
	}
	if _, swept := donorSince(name); swept {
		t.Fatal("inventory sweep could destroy a live rebuild donor")
	}
	if ReservedName("rjob-worker") {
		t.Fatal("an ordinary name was taken from the tenants")
	}
}

func TestRebuildServer(t *testing.T) {
	t.Run("swaps the disk, retags, drops the old disk", func(t *testing.T) {
		f := newRebuildSite(t)
		if st, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || !st.OldRemoved || st.NewDisk != siteNew {
			t.Fatalf("%+v, %v", st, err)
		}
		f.settled(false)
		want := []string{"clone 200", "mark donor", "stop", "detach " + siteOld, "move_disk", "set order=scsi0", "resize", "seed new", "start", "erase " + siteOld, "destroy"}
		if !slices.Equal(f.did, want) {
			t.Fatalf("did %v\nwant %v", f.did, want)
		}
	})
	t.Run("a paused server stops before its disk is detached", func(t *testing.T) {
		f := newRebuildSite(t)
		f.status = "paused"
		if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || f.did[2] != "stop" {
			t.Fatal(err, f.did)
		}
		f.settled(false)
	})
	t.Run("a boot disk on another slot", func(t *testing.T) {
		f := newRebuildSite(t)
		f.cfg = VMConfig{"smbios1": siteUUID, "virtio0": siteOld + ",size=8G", "virtio1": siteData, "boot": "order=virtio0", "tags": "pc-moved"}
		if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil {
			t.Fatal(err)
		}
		if f.cfg.Str("virtio0") != siteNew+",size=8G" || f.cfg.Str("virtio1") != siteData || f.cfg.Str("boot") != "order=virtio0" || !HasTag(f.cfg.Str("tags"), TagMoved) {
			t.Fatal(f.cfg)
		}
	})
	t.Run("snapshots refuse it before anything happens", func(t *testing.T) {
		f := newRebuildSite(t)
		f.snapshots = []string{"s1"}
		var ce *ConflictError
		if _, err := runRebuild(t.Context(), f.service(), f.request()); !errors.As(err, &ce) || len(f.did) != 0 {
			t.Fatalf("want a conflict and nothing done, got %v, %v", err, f.did)
		}
	})
}

func TestRebuildImagePlacement(t *testing.T) {
	for _, tc := range []struct {
		name, node, conflict    string
		imageShared, bootShared int
	}{
		{name: "same node local", node: "pve1"},
		{name: "other node local image", node: "pve2", bootShared: 1, conflict: "image is stored on another node"},
		{name: "other node local boot disk", node: "pve2", imageShared: 1, conflict: "destination storage is not shared"},
		{name: "other node shared", node: "pve2", imageShared: 1, bootShared: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebuildSite(t)
			f.node, f.imageDisk = tc.node, "images:base-9000-disk-0,size=4G"
			f.storageDefs = []StorageDef{{Storage: "images", Shared: tc.imageShared}, {Storage: "store", Shared: tc.bootShared}}
			st, err := runRebuild(t.Context(), f.service(), f.request())
			if tc.conflict != "" {
				var refused *ConflictError
				if !errors.As(err, &refused) || !strings.Contains(refused.Msg, tc.conflict) ||
					!strings.Contains(refused.Msg, "Create a new server") || st.Step != "" || len(f.did) != 0 {
					t.Fatalf("want placement conflict before writes, got %v, step %q, writes %v", err, st.Step, f.did)
				}
				f.settled(true)
				return
			}
			if err != nil || !st.OldRemoved {
				t.Fatalf("valid placement did not rebuild: %v, step %q", err, st.Step)
			}
			f.settled(false)
		})
	}
}

func TestRebuildExplainsClonePlacementRefusalAfterAdmission(t *testing.T) {
	f := newRebuildSite(t)
	f.node, f.imageDisk = "pve2", "store:base-9000-disk-0,size=4G"
	f.storageDefs = []StorageDef{{Storage: "store", Shared: 1}}
	f.cloneRefusal = "can't clone to non-shared storage" // storage changed after the admission read
	st, err := runRebuild(t.Context(), f.service(), f.request())
	if err == nil || st.Step != "done" || !strings.Contains(st.Fault, "cannot be cloned here without shared storage") || len(f.did) != 0 {
		t.Fatalf("want a placement fault and no writes, got %q, error %v, writes %v", st.Fault, err, f.did)
	}
	f.settled(true)
}

func TestRebuildChecksHABeforeWriting(t *testing.T) {
	for _, mode := range []string{"HA read denied", "protected HA read denied", "power denied", "missing protected row", "ignored", "disabled", "CRM error"} {
		t.Run(mode, func(t *testing.T) {
			f := newRebuildSite(t)
			s, req := f.service(), f.request()
			vm, err := s.ResolveVM(t.Context(), req.ProjectID, req.ServerID)
			if err != nil || vm == nil {
				t.Fatalf("resolve VM: %v", err)
			}
			st, err := s.PlanRebuild(t.Context(), req, vm, "nonce")
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			want := "Sys.Audit on /"
			switch mode {
			case "HA read denied", "protected HA read denied":
				f.denyHA = true
				if mode == "protected HA read denied" {
					f.cfg["tags"] = f.cfg.Str("tags") + ";" + tagProtected
				}
			case "power denied":
				f.noPower, want = true, "VM.PowerMgmt"
			case "missing protected row":
				f.cfg["tags"], want = f.cfg.Str("tags")+";"+tagProtected, "HA state could not be verified"
			case "CRM error":
				f.ha, f.crmState, want = []HAResource{{SID: "vm:101", State: "started"}}, "error", "resource error"
			default:
				f.ha, want = []HAResource{{SID: "vm:101", State: mode}}, "requested state started or stopped"
			}
			f.mu.Unlock()
			var refused *ConflictError
			if plan, err := s.PlanRebuild(t.Context(), req, vm, "nonce"); plan.Step != "" || !errors.As(err, &refused) || !strings.Contains(refused.Msg, want) {
				t.Fatalf("unexpected admission result: %+v, %v", plan, err)
			}
			if err := s.ResumeRebuild(t.Context(), req, &st, func(context.Context) error { return nil }); err != nil || st.Step != "done" || !strings.Contains(st.Fault, want) || len(f.did) != 0 || f.status != "running" {
				t.Fatalf("job admitted before the change: %+v, %v, writes %v", st, err, f.did)
			}
		})
	}
}

func TestRebuildStopsWithDefaultHARequest(t *testing.T) {
	for _, state := range []string{"", "enabled"} {
		t.Run("state="+state, func(t *testing.T) {
			f := newRebuildSite(t)
			f.ha = []HAResource{{SID: "vm:101", State: state}}
			f.status, f.crmState = "stopped", "request_start" // HA wants to start it, but QEMU has not started
			f.served = func(change string) bool {
				if change == "stop" {
					f.ha[0].State, f.crmState = "stopped", "stopped"
				}
				return false
			}
			if st, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || !st.RequireHA || st.Step != "done" || len(f.did) < 4 || f.did[2] != "stop" || f.did[3] != "detach "+siteOld {
				t.Fatalf("HA stop must precede detach: %+v, %v, writes %v", st, err, f.did)
			}
			f.settled(false)
		})
	}
}

func TestRebuildSeedBootOrder(t *testing.T) {
	const cd = "iso:iso/" + testSeedName + ",media=cdrom,size=4M"
	t.Run("provider appends the attached seed", func(t *testing.T) {
		f := newRebuildSite(t)
		f.served = func(change string) bool {
			if change == "seed new" {
				f.cfg["ide2"], f.cfg["boot"] = cd, f.cfg.Str("boot")+";ide2"
			}
			return false
		}
		st, err := runRebuild(t.Context(), f.service(), f.request())
		if err != nil || !st.OldRemoved || f.cfg.Str("boot") != "order=scsi0;ide2" || !slices.Equal(f.boots, []string{siteNew + " new"}) {
			t.Fatalf("%v: boots %v, did %v", err, f.boots, f.did)
		}
	})
	for name, edit := range map[string]VMConfig{
		"CD first":        {"boot": "order=ide2;scsi0"},
		"network first":   {"boot": "order=net0;scsi0;ide2"},
		"other disk":      {"boot": "order=scsi1;ide2"},
		"extra disk":      {"boot": "order=scsi0;ide2;scsi1"},
		"missing CD":      {"ide2": ""},
		"unmanaged CD":    {"ide2": "iso:iso/installer.iso,media=cdrom"},
		"non-CD drive":    {"ide2": "iso:iso/" + testSeedName},
		"replaced volume": {"scsi0": "store:vm-101-disk-7,size=8G"},
		"disk is a CD":    {"scsi0": siteNew + ",media=cdrom", "boot": "order=scsi0"},
		"changed image":   {"tags": "pc-c-100;img-other"},
		"legacy journal":  {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRebuildSite(t)
			s := f.service()
			st, err := s.PlanRebuild(t.Context(), rebuildReq, &ClusterResource{VMID: 101, Node: f.node}, "nonce")
			if err != nil {
				t.Fatal(err)
			}
			st.NewDisk, st.SeedDisk, st.SeedVolume = siteNew, siteNew, diskVol(cd)
			if name != "legacy journal" {
				st.MoveDisks = map[string]string{"unused0": siteOld, "scsi1": siteData}
			}
			f.cfg["scsi0"], f.cfg["unused0"], f.cfg["tags"] = siteNew+",size=8G", siteOld, "pc-c-100;img-new"
			f.cfg["boot"], f.cfg["ide2"] = "order=scsi0;ide2", cd
			maps.Copy(f.cfg, edit)
			for _, step := range []string{"seed", "start", "remove-old"} {
				st.Step, f.status = step, "stopped"
				if step == "remove-old" {
					f.status = "running"
				}
				err := s.rebuildStep(t.Context(), f.request(), &st, func(context.Context) error { return nil })
				if !errors.Is(err, ErrRebuildUnsettled) || st.Step != step || st.Pending || len(f.did) != 0 {
					t.Fatalf("%s advanced: %+v, %v after %v", step, st, err, f.did)
				}
			}
		})
	}
}

// The worker dies at every step, each time at another moment: once the step is recorded and nothing was sent, once the
// change was made and its answer is lost, and once the next worker saw it and could not record that.
func TestRebuildSurvivesCuts(t *testing.T) {
	forward := []string{"mark-donor", "stop", "detach", "move", "stop-configure", "configure", "stop-resize", "resize", "stop-seed", "seed", "stop-start", "start", "remove-old", "donor-cleanup"}
	back := []string{"stop-restore-detach", "restore-detach", "stop-restore-disk", "restore-disk", "stop-restore-boot", "restore-boot", "stop-restore-seed", "restore-seed", "stop-restore-start", "restore-start", "restore-cleanup", "donor-cleanup"}
	for _, step := range append([]string{"clone"}, forward...) {
		t.Run(step, func(t *testing.T) { cutRebuild(t, newRebuildSite(t), step).settled(false) })
	}
	for _, step := range back {
		t.Run("failed start/"+step, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["start"] = "start failed"
			cutRebuild(t, f, step).settled(true)
		})
	}
	for _, step := range []string{"stop-move", "stop-restore-disk", "stop-restore-cleanup", "stop-donor-cleanup"} {
		t.Run("HA stop/"+step, func(t *testing.T) {
			f := newRebuildSite(t)
			f.ha = []HAResource{{SID: "vm:101", State: "stopped"}}
			if step != "stop-move" {
				f.exits["start"] = "start failed"
			}
			if strings.HasSuffix(step, "cleanup") {
				f.exits["seed old"] = "restore failed"
			}
			cutRebuild(t, f, step)
			if strings.HasSuffix(step, "cleanup") {
				if f.status != "stopped" || f.ha[0].State != "stopped" || !slices.Equal(f.boots, []string{siteNew + " new"}) || f.donor != nil {
					t.Fatalf("unsafe cleanup: %s %v %v", f.status, f.ha, f.did)
				}
			} else {
				f.settled(step != "stop-move")
			}
		})
	}
	for _, step := range []string{"restore-disk", "restore-boot", "restore-start"} {
		t.Run("failed move/"+step, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["move_disk"] = "storage full"
			cutRebuild(t, f, step).settled(true)
		})
	}
}

func cutRebuild(t *testing.T, f *rebuildSite, cut string) *rebuildSite {
	t.Helper()
	s, req := f.service(), f.request()
	vm, err := s.ResolveVM(t.Context(), "p1", "101")
	if err != nil || vm == nil {
		t.Fatal(vm, err)
	}
	journal, err := s.PlanRebuild(t.Context(), req, vm, "nonce")
	if err != nil {
		t.Fatal(err)
	}
	var cancel context.CancelFunc
	var early, lost, late bool
	var made []string
	f.served = func(change string) bool { // under f.mu, while the worker waits for the answer
		if cut == "stop-restore-start" && change == "seed old" {
			f.status = "running"
		}
		if len(f.ha) != 0 && change == "stop" {
			f.ha[0].State = "stopped"
		}
		if journal.Step != cut {
			return false
		}
		made = append(made, change)
		if lost {
			return false
		}
		lost = true
		cancel()
		return true
	}
	for round := 0; round < 60 && journal.Step != "done"; round++ {
		var ctx context.Context
		ctx, cancel = context.WithCancel(t.Context())
		st := journal
		err := s.ResumeRebuild(ctx, req, &st, func(ctx context.Context) error {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case !early && st.Step == cut && journal.Step != cut:
				early, journal = true, st
				cancel()
				return context.Canceled
			case lost && !late && journal.Step == cut:
				late = true
				cancel()
				return context.Canceled
			}
			journal = st
			if !early && cut == "stop-"+st.Step && !st.Pending {
				f.mu.Lock()
				if len(f.ha) != 0 {
					f.ha[0].State = "started" // request only: no running process or task
				} else {
					f.status = "running"
				}
				f.mu.Unlock()
			}
			return nil
		})
		dead := ctx.Err() != nil // the lost answer shows as a canceled request or as an EOF
		cancel()
		if err != nil && !dead && !errors.Is(err, ErrRebuildUnsettled) {
			t.Fatal(err)
		}
	}
	if journal.Step != "done" || !late || !early && cut != "clone" || len(made) != 1 {
		t.Fatalf("%s made %v, cuts %t %t %t: %+v", cut, made, early, lost, late, journal)
	}
	return f
}

func TestRebuildPutsTheOldDiskBack(t *testing.T) {
	for change, exit := range map[string]string{"move_disk": "storage full", "start": "no space", "resize": "failed", "set order=scsi0": "failed", "seed new": "failed"} {
		t.Run(change, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits[change] = exit
			if st, err := runRebuild(t.Context(), f.service(), f.request()); err == nil || st.Step != "done" || st.OldRemoved {
				t.Fatalf("%+v, %v", st, err)
			}
			f.settled(true)
		})
	}
	// Its first-boot setup would run again on its data.
	t.Run("but does not start it with the new disk's seed", func(t *testing.T) {
		f := newRebuildSite(t)
		f.exits["start"], f.exits["seed old"] = "no space", "failed"
		st, err := runRebuild(t.Context(), f.service(), f.request())
		if err == nil || st.Step != "done" || !strings.Contains(err.Error(), "left stopped") || f.status != "stopped" || f.cfg.Str("scsi0") != siteOld+",size=8G" || len(f.boots) != 1 {
			t.Fatalf("%v: %s %v after %v", err, f.status, f.cfg, f.did)
		}
	})
}

// The host can have no room left for the server, even on its old disk. The rebuild ends all the same.
func TestRebuildEndsWhenTheServerNoLongerStarts(t *testing.T) {
	for _, tt := range []struct {
		name, noStart string
		protected     bool
		starts        int
	}{
		{"task fails", "task fails", false, 2},
		{"refused", "refused", false, 1 + maxRebuildStarts + 1},
		{"HA takes the start of the new disk", "no effect", true, 2 * (maxRebuildStarts + 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRebuildSite(t)
			f.noStart = tt.noStart
			if tt.noStart == "task fails" {
				f.exits["start"] = "not enough memory"
			}
			if tt.protected {
				f.cfg["tags"] = f.cfg.Str("tags") + ";" + tagProtected
				f.ha = []HAResource{{SID: "vm:101", State: "stopped"}}
			}
			st, err := runRebuild(t.Context(), f.service(), f.request())
			starts := 0
			for _, change := range f.did {
				if change == "start" {
					starts++
				}
			}
			if err == nil || st.Step != "done" || !strings.Contains(st.Fault, "did not start again") || st.OldRemoved || !st.NewRemoved || starts != tt.starts {
				t.Fatalf("%+v, %v, %d starts", st, err, starts)
			}
			if f.status != "stopped" {
				t.Fatalf("server %s", f.status)
			}
			f.status = "running" // settled looks at the disks, the boot order and the seed
			f.settled(true)
		})
	}
}

func TestRebuildRefusesAUEFIImageOnABIOSServer(t *testing.T) {
	for _, tt := range []struct {
		image, server string
		refused       bool
	}{{"ovmf", "", true}, {"ovmf", "seabios", true}, {"ovmf", "ovmf", false}, {"", "ovmf", false}} {
		f := newRebuildSite(t)
		f.bios, f.cfg["bios"] = tt.image, tt.server
		var refused *ConflictError
		_, err := runRebuild(t.Context(), f.service(), f.request())
		if errors.As(err, &refused) != tt.refused || !tt.refused && err != nil || tt.refused && len(f.did) != 0 {
			t.Fatalf("image %q on server %q: %v, did %v", tt.image, tt.server, err, f.did)
		}
	}
}

func TestRebuildKeepsFailedSeedRestoreStopped(t *testing.T) {
	for _, at := range []string{"restore-start", "restore-cleanup", "donor-cleanup", "stop-done", "stop fails"} {
		t.Run(at, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["start"], f.exits["seed old"] = "start failed", "seed failed"
			restarted := false
			st, err := runRebuildWithCheckpoint(t.Context(), f.service(), f.request(), func(saved RebuildState) {
				if restarted || saved.Pending || !strings.Contains(saved.Fault, "left stopped") ||
					saved.Step != at && !(at == "stop fails" && saved.Step == "restore-start") {
					return
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.status != "stopped" || f.seed != "new" || diskVol(f.cfg.Str(bootSlot(f.cfg))) != siteOld {
					t.Fatalf("bad checkpoint: %s, %s, %v", f.status, f.seed, f.cfg)
				}
				f.status, restarted = "running", true // HA restarted it after the stopped checkpoint
				if at == "stop fails" {
					f.exits["stop"] = "cannot stop"
				}
			})
			if !restarted || err == nil || st.OldRemoved || !slices.Equal(f.boots, []string{siteNew + " new"}) {
				t.Fatalf("%+v, %v, boots %v, writes %v", st, err, f.boots, f.did)
			}
			if at == "stop fails" {
				if st.Step != "stop-restore-start" || f.status != "running" || f.did[len(f.did)-1] != "stop" {
					t.Fatalf("unsafe rollback completed: %+v, %v", st, f.did)
				}
			} else if st.Step != "done" || !st.NewRemoved || !strings.Contains(st.Fault, "left stopped") || f.status != "stopped" || f.donor != nil {
				t.Fatalf("%+v, status %s after %v", st, f.status, f.did)
			}
		})
	}
}

func TestRebuildPendingHAStartAfterFailedSeed(t *testing.T) {
	stopped := HAResource{SID: "vm:101", State: "stopped"}
	started := HAResource{SID: "vm:101", State: "started"}
	other := HAResource{SID: "vm:102", State: "started"}
	for _, tt := range []struct {
		name   string
		ha     []HAResource
		step   string
		writes []string
	}{
		{"no queued start", []HAResource{other, stopped}, "done", nil},
		{"queued start", []HAResource{other, started}, "done", []string{"stop"}},
		{"stop not applied", []HAResource{started}, "done", []string{"stop", "stop"}},
		{"untagged HA", []HAResource{started}, "done", []string{"stop"}},
		{"missing resource", []HAResource{other}, "stop-done", nil},
		{"missing list", nil, "stop-done", nil},
		{"read denied", []HAResource{stopped}, "stop-done", nil},
		{"unknown state", []HAResource{{SID: "vm:101", State: "unrecognized"}}, "stop-done", nil},
		{"conflicting states", []HAResource{started, stopped}, "stop-done", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRebuildSite(t)
			if tt.name != "untagged HA" {
				f.cfg["tags"] = f.cfg.Str("tags") + ";" + tagProtected
			}
			f.ha = []HAResource{stopped}
			f.exits["start"], f.exits["seed old"] = "start failed", "restore failed"
			at := -1
			f.served = func(change string) bool {
				if at >= 0 && change == "stop" {
					if tt.name == "stop not applied" && len(f.did) == at+1 {
						return false // successful task, but HA still wants the server started
					}
					f.ha = []HAResource{stopped}
				}
				return false
			}
			st, err := runRebuildWithCheckpoint(t.Context(), f.service(), f.request(), func(saved RebuildState) {
				if saved.Step == "stop-done" && !saved.Pending && at < 0 {
					f.mu.Lock()
					defer f.mu.Unlock()
					// hastart can finish before HA launches QEMU or even queues a qmstart task.
					at, f.ha = len(f.did), tt.ha
					f.denyHA = tt.name == "read denied"
				}
			})
			if err == nil || at < 0 || st.Step != tt.step || !strings.Contains(st.Fault, "left stopped") ||
				f.status != "stopped" || f.seed != "new" || diskVol(f.cfg.Str(bootSlot(f.cfg))) != siteOld ||
				!slices.Equal(f.did[at:], tt.writes) || !slices.Equal(f.boots, []string{siteNew + " new"}) {
				t.Fatalf("%+v, %v: HA %v, boots %v, writes %v", st, err, f.ha, f.boots, f.did)
			}
		})
	}
}

// A completed hastart has no live task, and QEMU need not be running yet.
// Exercise both the gap between claims and the last checkpoint before a write.
func TestRebuildHoldsHAThroughDiskAndSeed(t *testing.T) {
	for _, step := range []string{"detach", "move", "configure", "resize", "seed", "restore-detach", "restore-disk", "restore-boot", "restore-seed"} {
		for _, intent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/intent=%t", step, intent), func(t *testing.T) {
				f := newRebuildSite(t)
				if !intent { // a VM can also be under HA without the platform tag
					f.cfg["tags"] = f.cfg.Str("tags") + ";" + tagProtected
				}
				other := HAResource{SID: "vm:102", State: "started"}
				f.ha = []HAResource{other, {SID: "vm:101", State: "stopped"}}
				back := strings.HasPrefix(step, "restore-")
				if back {
					f.exits["start"] = "failed to start"
				}
				queued, stops := false, 0
				f.served = func(change string) bool {
					if !queued || f.ha[1].State == "stopped" {
						return false
					}
					if change == "stop" {
						stops++
						if stops == 2 { // the first successful task did not change HA's request
							f.ha[1].State = "stopped"
						}
					} else {
						t.Errorf("%s with a queued HA start", change)
						if change == "set "+siteOrder {
							f.status = "running"
							f.boots = append(f.boots, diskVol(f.cfg.Str(bootSlot(f.cfg)))+" "+f.seed)
						}
					}
					return false
				}
				st, err := runRebuildWithCheckpoint(t.Context(), f.service(), f.request(), func(saved RebuildState) {
					if saved.Step == step && saved.Pending == intent && !queued {
						f.mu.Lock()
						defer f.mu.Unlock()
						queued, f.ha[1].State = true, "started"
					}
				})
				want := []string{siteNew + " new"}
				if back {
					want = append(want, siteOld+" old")
				}
				if !queued || stops != 2 || f.ha[0] != other || st.Step != "done" || (err != nil) != back || !slices.Equal(f.boots, want) {
					t.Fatalf("%+v, %v: HA %v, boots %v, writes %v", st, err, f.ha, f.boots, f.did)
				}
				f.settled(back)
			})
		}
	}
}

func TestRebuildRechecksBootPairAfterRollback(t *testing.T) {
	for _, change := range []string{"disk", "order", "seed", "replaced seed", "at start intent"} {
		t.Run(change, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["start"] = "start failed"
			f.served = func(write string) bool {
				if write == "seed old" {
					f.cfg["ide2"] = "iso:iso/" + testSeedName + ",media=cdrom"
				}
				return false
			}
			at := -1
			st, err := runRebuildWithCheckpoint(t.Context(), f.service(), f.request(), func(saved RebuildState) {
				if saved.Step != "restore-start" || saved.Pending != (change == "at start intent") || at >= 0 {
					return
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				at = len(f.did)
				switch change {
				case "disk":
					f.cfg["scsi0"], f.cfg["scsi1"] = f.cfg["scsi1"], f.cfg["scsi0"]
				case "order":
					f.cfg["boot"] = "order=scsi1;scsi0"
				case "seed":
					delete(f.cfg, "ide2")
				case "replaced seed", "at start intent":
					f.cfg["ide2"] = strings.ReplaceAll(f.cfg.Str("ide2"), "bbbb", "cccc")
				}
			})
			if at < 0 || err == nil || st.Step == "done" || len(f.did) != at || f.status != "stopped" || !slices.Equal(f.boots, []string{siteNew + " new"}) {
				t.Fatalf("%+v, %v: boots %v, writes %v", st, err, f.boots, f.did)
			}
		})
	}
}

func TestRebuildWaitsBeforeRestoringDisk(t *testing.T) {
	for _, fault := range []string{"read denied", "stop denied", "stop failed", "no list", "missing", "unknown", "duplicate", "active start", "CRM starting", "CRM unknown", "lost untagged row"} {
		t.Run(fault, func(t *testing.T) {
			f := newRebuildSite(t)
			if fault != "lost untagged row" {
				f.cfg["tags"] = f.cfg.Str("tags") + ";" + tagProtected
			}
			stopped := HAResource{SID: "vm:101", State: "stopped"}
			f.ha = []HAResource{stopped}
			f.exits["start"] = "start failed"
			s, req := f.service(), f.request()
			at := -1
			st, err := runRebuildWithCheckpoint(t.Context(), s, req, func(saved RebuildState) {
				if saved.Step != "restore-disk" || at != -1 {
					return
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				at = len(f.did)
				switch fault {
				case "read denied":
					f.denyHA = true
				case "stop denied":
					f.ha[0].State, f.denyStop = "started", true
				case "stop failed":
					f.ha[0].State, f.exits["stop"] = "started", "HA refused"
				case "no list":
					f.ha = nil
				case "missing", "lost untagged row":
					f.ha = []HAResource{}
				case "unknown":
					f.ha[0].State = "ignored"
				case "duplicate":
					f.ha = append(f.ha, stopped)
				case "active start":
					f.starting = true
				case "CRM starting":
					f.crmState = "request_start" // the stop request is recorded, but the CRM has not caught up
				case "CRM unknown":
					f.crmState = ""
				}
			})
			if err == nil || at < 0 || st.Step == "done" || f.cfg.Str("scsi0") != "" || f.cfg.Str("unused0") != siteOld || f.seed != "new" || !slices.Equal(f.boots, []string{siteNew + " new"}) {
				t.Fatalf("%+v, %v: HA %v, boots %v, writes %v", st, err, f.ha, f.boots, f.did)
			}
			for _, write := range f.did[at:] {
				if write != "stop" {
					t.Fatalf("unexpected write %s without a hold", write)
				}
			}
			f.mu.Lock()
			f.denyHA, f.denyStop, f.starting, f.ha, f.crmState = false, false, false, []HAResource{stopped}, "stopped"
			delete(f.exits, "stop")
			f.mu.Unlock()
			for range 20 {
				if err = s.ResumeRebuild(t.Context(), req, &st, func(context.Context) error { return nil }); !errors.Is(err, ErrRebuildUnsettled) {
					break
				}
			}
			if err != nil || st.Step != "done" || !slices.Equal(f.boots, []string{siteNew + " new", siteOld + " old"}) {
				t.Fatalf("%+v, %v after %v", st, err, f.did)
			}
			f.settled(true)
		})
	}
}

// While the move runs nothing else is done, whether its answer came or not.
func TestRebuildWaitsForARunningMove(t *testing.T) {
	for _, lost := range []bool{false, true} {
		for _, kind := range []string{"block", "file", "data", "unmarked", "preexisting", "extra disk"} {
			t.Run(fmt.Sprintf("answer lost %t/%s", lost, kind), func(t *testing.T) {
				f := newRebuildSite(t)
				if kind == "file" {
					f.newVol = "store:101/vm-101-disk-19.qcow2"
				}
				f.hold = "move_disk"
				s, req := f.service(), f.request()
				vm, err := s.ResolveVM(t.Context(), "p1", "101")
				if err != nil || vm == nil {
					t.Fatal(vm, err)
				}
				const nonce = "c1fad42f49c8c1fad42f49c8"
				st, err := s.PlanRebuild(t.Context(), req, vm, nonce)
				if err != nil {
					t.Fatal(err)
				}
				f.served = func(change string) bool {
					if change == "clone 200" && kind == "file" {
						f.donor["sata0"] = "store:200/vm-200-disk-7.qcow2,size=4G,discard=on,serial=original%20id"
					}
					return lost && change == "move_disk"
				}
				claim := func() {
					run := st
					err = s.ResumeRebuild(t.Context(), req, &run, func(context.Context) error { st = run; return nil })
				}
				for range 10 {
					claim()
				}
				if st.Step != "move" || !st.Pending || (st.Task == "") != lost || !errors.Is(err, ErrRebuildUnsettled) ||
					f.did[len(f.did)-1] != "move_disk" || f.release == nil || !slices.Contains(strings.Split(f.donor.Str("sata0"), ","), "serial="+nonce[4:]) {
					t.Fatalf("%+v, %v after %v", st, err, f.did)
				}
				// A different worker gets only the persisted state, not the live drive or the reply.
				journal, err := json.Marshal(st)
				if err != nil {
					t.Fatal(err)
				}
				st = RebuildState{}
				if err := json.Unmarshal(journal, &st); err != nil {
					t.Fatal(err)
				}
				f.release()
				f.release, f.hold = nil, ""
				switch kind {
				case "data": // the moved disk is parked and an existing data disk occupies its slot
					f.cfg["unused1"], f.cfg["scsi0"] = siteNew, f.cfg.Str("scsi1")
					delete(f.cfg, "scsi1")
				case "unmarked": // a new, same-size volume with the right storage and owner
					f.cfg["scsi0"] = "store:vm-101-disk-17,size=4G"
				case "preexisting": // the drive option survived a backing-volume edit
					f.cfg["scsi0"] = strings.Replace(f.cfg.Str("scsi0"), siteNew, diskVol(siteData), 1)
				case "extra disk":
					f.cfg["unused1"] = "store:vm-101-disk-17"
				}
				for range 10 {
					claim()
				}
				if kind != "block" && kind != "file" {
					if !errors.Is(err, ErrRebuildUnsettled) || st.Step != "move" || st.NewDisk != "" || st.OldRemoved || f.cfg.Str("unused0") != siteOld || len(f.boots) != 0 || f.did[len(f.did)-1] != "move_disk" {
						t.Fatalf("ambiguous move advanced: %+v, %v, boots %v, writes %v", st, err, f.boots, f.did)
					}
					return
				}
				if err != nil || st.Step != "done" || st.Fault != "" || !st.OldRemoved || st.NewDisk != f.newVol || !slices.Equal(f.boots, []string{f.newVol + " new"}) {
					t.Fatalf("%+v, %v, boots %v, writes %v", st, err, f.boots, f.did)
				}
				if kind == "block" {
					f.settled(false)
				} else if f.cfg.Str("scsi0") != f.newVol+",size=8G,discard=on,serial=original%20id" || f.cfg.Str("scsi1") != siteData {
					t.Fatalf("drive options changed: %v", f.cfg)
				}
			})
		}
	}
}

// A guest that went off again has not proven its new disk. It is started again before the old disk goes.
func TestRebuildKeepsTheOldDiskOfAServerThatWentOff(t *testing.T) {
	f := newRebuildSite(t)
	s, req := f.service(), f.request()
	vm, _ := s.ResolveVM(t.Context(), "p1", "101")
	st, err := s.PlanRebuild(t.Context(), req, vm, "nonce")
	if err != nil {
		t.Fatal(err)
	}
	off := false
	for range 30 {
		ctx, cut := context.WithCancel(t.Context())
		run := st
		_ = s.ResumeRebuild(ctx, req, &run, func(context.Context) error {
			st = run
			if st.Step == "remove-old" && !off {
				off = true
				f.mu.Lock()
				f.status = "stopped"
				f.mu.Unlock()
				cut()
				return context.Canceled
			}
			return nil
		})
		cut()
	}
	if !off || st.Step != "done" || len(f.boots) != 2 {
		t.Fatalf("%+v, boots %v", st, f.boots)
	}
	f.settled(false)
}

// The guest can go off while the intent to erase the old disk is being saved.
// A power change alone does not invalidate the config digest.
func TestRebuildRechecksPowerAtRemoveOldIntent(t *testing.T) {
	for _, status := range []string{"stopped", "paused", "locked", "unknown", "unreadable", "missing-qmp"} {
		t.Run(status, func(t *testing.T) {
			f := newRebuildSite(t)
			var interrupted, retried bool
			st, err := runRebuildWithCheckpoint(t.Context(), f.service(), f.request(), func(saved RebuildState) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if !interrupted && saved.Step == "remove-old" && saved.Pending && saved.Task == "" {
					interrupted = true
					f.status = status
				} else if interrupted && !retried {
					if saved.Step != "remove-old" || saved.Pending || saved.Task != "" || f.cfg.Str("unused0") != siteOld {
						t.Fatalf("expected a clean retry with the old disk intact: %+v, writes %v", saved, f.did)
					}
					retried = true
					if status != "stopped" {
						f.status = "running"
					}
				}
			})
			boots := 1
			if status == "stopped" {
				boots++ // restart only after a confirmed stop
			}
			if err != nil || !retried || !st.OldRemoved || len(f.boots) != boots {
				t.Fatalf("%+v, %v, boots %v, writes %v", st, err, f.boots, f.did)
			}
			f.settled(false)
		})
	}
}

// The donor clone of a rebuild queues on the template's clone lock as a create does.
func TestRebuildWaitsForTheCloneLock(t *testing.T) {
	f := newRebuildSite(t)
	f.refuse = 5
	if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || f.refuse != 0 {
		t.Fatal(err)
	}
	f.settled(false)
}

// A rebuild sends a change again that did not get the lock of its VM: each is made once, in the same order.
func TestRebuildWaitsForABusyVM(t *testing.T) {
	quiet := newRebuildSite(t)
	if _, err := runRebuild(t.Context(), quiet.service(), quiet.request()); err != nil {
		t.Fatal(err)
	}
	type refusal struct {
		text   string
		inTask bool
	}
	for _, change := range quiet.did {
		if strings.HasPrefix(change, "seed ") {
			continue // the platform's own write
		}
		refusals := []refusal{{busyLockFile, false}, {busyLockFile, true}, {"595", false}}
		if change == "resize" {
			const storage = "can't lock file '/var/lock/pve-manager/pve-storage-store' - got timeout"
			refusals = append(refusals, refusal{storage, false}, refusal{storage, true})
		}
		if change == "start" {
			refusals = append(refusals, refusal{busyNoTask, false})
		}
		for _, no := range refusals {
			t.Run(fmt.Sprintf("%s/%s/task=%t", change, no.text, no.inTask), func(t *testing.T) {
				f := newRebuildSite(t)
				f.busy, f.busyText, f.busyInTask = map[string]int{change: 2}, no.text, no.inTask
				if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil {
					t.Fatal(err, f.did)
				}
				if f.busy[change] != 0 || !slices.Equal(f.did, quiet.did) {
					t.Fatalf("busy %d more times, did %v; want %v", f.busy[change], f.did, quiet.did)
				}
				f.settled(false)
			})
		}
	}
	// That task was taken on: it is looked at until it can be seen, and nothing is sent a second time meanwhile.
	t.Run("the resize's task cannot be seen", func(t *testing.T) {
		f := newRebuildSite(t)
		f.pollLost = 3
		if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || f.pollLost != 0 || !slices.Equal(f.did, quiet.did) {
			t.Fatalf("%v, %d looks left, did %v; want %v", err, f.pollLost, f.did, quiet.did)
		}
	})
	// The node said that it began no task, and began it: the server runs, and is neither stopped nor started again.
	t.Run("the refused start took place", func(t *testing.T) {
		f := newRebuildSite(t)
		f.busy, f.busyText = map[string]int{"start": 1}, busyNoTask
		f.before = func(change string) {
			if change == "start" {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.status, f.boots = "running", append(f.boots, siteNew+" new")
			}
		}
		want := slices.DeleteFunc(slices.Clone(quiet.did), func(s string) bool { return s == "start" })
		if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil || f.busy["start"] != 0 || !slices.Equal(f.did, want) {
			t.Fatalf("%v, did %v; want %v", err, f.did, want)
		}
		f.settled(false)
	})
	t.Run("no start is ever begun", func(t *testing.T) {
		const many = 1000
		f := newRebuildSite(t)
		f.busy, f.busyText = map[string]int{"start": many}, busyNoTask
		st, err := runRebuild(t.Context(), f.service(), f.request())
		if sent := many - f.busy["start"]; err == nil || st.Step != "done" || !strings.Contains(st.Fault, "did not start again") || sent != 2*(maxRebuildStarts+1) {
			t.Fatalf("%+v, %v after %d starts", st, err, sent)
		}
		f.status = "running" // settled looks at the disks, the boot order and the seed
		f.settled(true)
	})
	t.Run("for as long as it lasts", func(t *testing.T) {
		f := newRebuildSite(t)
		f.busy, f.busyInTask = map[string]int{"stop": 1 << 30}, true
		if st, err := runRebuild(t.Context(), f.service(), f.request()); err == nil || st.Step == "done" || f.status != "running" || f.cfg.Str("scsi0") != siteOld+",size=8G" {
			t.Fatalf("%+v, %v; want the job waiting and the server as it was", st, err)
		}
	})
}

// A rebuild's donor is cloned as a server is: a vmid another create took, or one a volume stands under, costs it a second
// clone, not the rebuild. Any other failure of the clone ends the rebuild before the server is touched.
func TestRebuildTakesAFreshVMIDWhenItsCloneTaskLostIt(t *testing.T) {
	lost := takenVMID(199)
	lost["a cloud-init drive that a failed clone left"] = "clone failed: " + fmt.Sprintf(leftOn["lvm"], 199)
	for name, exit := range lost {
		t.Run(name, func(t *testing.T) {
			f := newRebuildSite(t)
			f.next, f.exits["clone 199"] = 199, exit
			f.served = func(change string) bool {
				if change == "clone 199" && !strings.HasPrefix(exit, "clone failed") {
					f.other, f.next = 199, 200
				}
				return false
			}
			if _, err := runRebuild(t.Context(), f.service(), f.request()); err != nil {
				t.Fatal(err, f.did)
			}
			if !slices.Equal(f.did[:4], []string{"clone 199", "clone 200", "mark donor", "stop"}) {
				t.Fatal(f.did)
			}
			f.settled(false)
		})
	}
	untouched := func(t *testing.T, f *rebuildSite, req RebuildReq) {
		t.Helper()
		if st, err := runRebuild(t.Context(), f.service(), req); err == nil || st.Step != "done" || !slices.Equal(f.did, []string{"clone 199"}) {
			t.Fatalf("%v, did %v; want one clone and the server untouched", err, f.did)
		}
		f.settled(true)
	}
	t.Run("the image went away meanwhile", func(t *testing.T) {
		f := newRebuildSite(t)
		f.next, f.exits["clone 199"] = 199, takenVMID(199)["its clone runs"]
		req, checks := f.request(), 0
		req.SourceOK = func(context.Context) error {
			f.other = 199 // on another node, so its config is not to be had on this one
			if checks++; checks == 2 {
				return errors.New("the image is no longer available")
			}
			return nil
		}
		untouched(t, f, req)
	})
	t.Run("clone failed", func(t *testing.T) {
		f := newRebuildSite(t)
		f.next, f.exits["clone 199"] = 199, "clone failed: storage full on /provider/path"
		st, err := runRebuild(t.Context(), f.service(), f.request())
		want := "There was not enough storage space to copy the image; the original boot disk was kept"
		if err == nil || st.Step != "done" || st.Fault != want || !slices.Equal(f.did, []string{"clone 199"}) {
			t.Fatalf("got fault %q, error %v, writes %v; want %q and the server untouched", st.Fault, err, f.did, want)
		}
		f.settled(true)
	})
}

// PVE hands a freed vmid to the next VM, which may be another project's: the rebuild must not stop it, write its config
// or move a disk in. Either mark alone tells the VMs apart: a VM made before the created stamp has only its uuid.
func TestRebuildLeavesAVMThatTookTheVMIDAlone(t *testing.T) {
	const otherUUID = "uuid=22222222-2222-4222-8222-222222222222"
	for name, other := range map[string]VMConfig{
		"both":       {"smbios1": otherUUID, "tags": "img-other;pc-c-200;proxcloud"},
		"uuid only":  {"smbios1": otherUUID, "tags": "img-other;pc-c-100;proxcloud"},
		"stamp only": {"smbios1": siteUUID, "tags": "img-other;pc-c-200;proxcloud"},
		"deleted":    nil,
	} {
		for _, at := range []string{"clone 200", "stop", "detach " + siteOld} {
			t.Run(name+"/"+at, func(t *testing.T) {
				f := newRebuildSite(t)
				f.served = func(change string) bool {
					if change == at {
						f.gone, f.cfg = other == nil, maps.Clone(other)
						if other != nil {
							f.cfg["scsi0"] = "store:vm-101-disk-0,size=32G"
						}
					}
					return false
				}
				st, err := runRebuild(t.Context(), f.service(), f.request())
				after := f.did[slices.Index(f.did, at)+1:]
				if err == nil || st.Step != "done" || !slices.Equal(after, []string{"destroy"}) || f.donor != nil {
					t.Fatalf("%v, then %v; want only the donor destroyed", err, after)
				}
			})
		}
	}
}

// The project's lease does not hold off an edit in Proxmox. When the VM no longer boots from the disk the rebuild chose,
// the rebuild must leave that disk and the edit alone. So it must when the VM got a card that the image does not go with.
// The detach carries the digest of the config it was decided on, for an edit still later.
func TestRebuildStopsWhenTheBootDiskChanged(t *testing.T) {
	order := func(f *rebuildSite) { f.cfg["boot"] = "order=scsi1;scsi0" }
	disk := func(f *rebuildSite) { f.cfg["scsi0"] = "store:vm-101-disk-7,size=8G" }
	card := func(f *rebuildSite) { f.cfg["hostpci0"] = "mapping=old" }
	for _, tt := range []struct {
		name, at string
		edit     func(*rebuildSite)
		power    []string // what the rebuild did to the server
	}{
		{"the boot order, during the clone", "clone 200", order, nil},
		{"the disk, during the clone", "clone 200", disk, nil},
		{"a card, during the clone", "clone 200", card, nil},
		{"the boot order, during the stop", "stop", order, []string{"stop", "start"}},
		{"the disk, during the stop", "stop", disk, []string{"stop", "start"}},
		{"a card, during the stop", "stop", card, []string{"stop", "start"}},
		{"after the last look", "detach " + siteOld, order, []string{"stop", "start"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRebuildSite(t)
			var want VMConfig
			f.before = func(change string) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if change == tt.at && want == nil {
					tt.edit(f)
					f.digest++
					want = maps.Clone(f.cfg)
				}
			}
			req := f.request()
			req.CardsOK = func(_ context.Context, _ string, cfg VMConfig) error {
				if cfg.Str("hostpci0") != "" {
					return conflictf("the image does not go with the card")
				}
				return nil
			}
			st, err := runRebuild(t.Context(), f.service(), req)
			did := slices.DeleteFunc(slices.Clone(f.did), func(c string) bool { return c == "clone 200" || c == "mark donor" || c == "destroy" })
			delete(f.cfg, "digest")
			delete(want, "digest")
			if err == nil || st.Step != "done" || !slices.Equal(did, tt.power) || !maps.Equal(f.cfg, want) || f.status != "running" || f.donor != nil {
				t.Fatalf("%v, did %v: %s %v\nwant %v", err, did, f.status, f.cfg, want)
			}
		})
	}
}

// HA, or an operator in Proxmox, moves the server to another node: the rebuild goes on there once the new disk is in, and
// goes back before that, since the donor's disk cannot follow.
func TestRebuildFollowsAServerThatMoved(t *testing.T) {
	for at, back := range map[string]bool{"stop": true, "detach " + siteOld: true, "move_disk": false, "seed new": false, "start": false, "erase " + siteOld: false} {
		t.Run(at, func(t *testing.T) {
			f := newRebuildSite(t)
			f.served = func(change string) bool {
				if change == at {
					f.node = "pve2"
				}
				return false
			}
			st, err := runRebuild(t.Context(), f.service(), f.request())
			if (err != nil) != back || st.Step != "done" || st.Node != "pve2" && at != "erase "+siteOld {
				t.Fatalf("%+v, %v after %v", st, err, f.did)
			}
			f.settled(back)
		})
	}
	t.Run("while it goes back", func(t *testing.T) {
		f := newRebuildSite(t)
		f.exits["move_disk"] = "storage full"
		f.served = func(change string) bool {
			if change == "attach "+siteOld {
				f.node = "pve2"
			}
			return false
		}
		if _, err := runRebuild(t.Context(), f.service(), f.request()); err == nil {
			t.Fatal("want the move's failure")
		}
		f.settled(true)
	})
}

// HA, or an operator in Proxmox, starts the server while its boot disk is out: that guest never booted the new disk. The
// rebuild stops it, and goes on where the new disk is in, else back.
func TestRebuildStopsAServerThatWasStarted(t *testing.T) {
	for _, tt := range []struct {
		name, at, exit, node string
		back                 bool
	}{
		{"once the move is done", "move_disk", "", "pve1", false},
		{"once the move is done, on another node", "move_disk", "", "pve2", false},
		{"after the boot order was set", "set order=scsi0", "", "pve2", false},
		{"after the new disk was resized", "resize", "", "pve2", false},
		{"once the move failed", "move_disk", "storage full", "pve1", true},
		{"before the move", "detach " + siteOld, "", "pve1", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["move_disk"] = tt.exit
			f.served = func(change string) bool {
				if change == tt.at {
					f.status, f.node = "running", tt.node
				}
				return false
			}
			st, err := runRebuild(t.Context(), f.service(), f.request())
			if (err != nil) != tt.back || st.Step != "done" {
				t.Fatalf("%+v, %v after %v", st, err, f.did)
			}
			if i := slices.Index(f.did, tt.at); f.did[i+1] != "stop" || len(f.boots) != 1 {
				t.Fatalf("boots %v, did %v; want a stop after %s", f.boots, f.did, tt.at)
			}
			f.settled(tt.back)
		})
	}
}

func TestRebuildRestartsAfterReseeding(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore=%t", restore), func(t *testing.T) {
			f := newRebuildSite(t)
			want := siteNew + " new"
			if restore {
				f.exits["start"], want = "start failed", siteOld+" old"
			}
			req := f.request()
			reseed := req.Reseed
			req.Reseed = func(ctx context.Context, node string, id int, back bool) error {
				if back == restore { // HA starts it during upload, before the new CD is attached.
					f.mu.Lock()
					f.status = "running"
					f.boots = append(f.boots, diskVol(f.cfg.Str(bootSlot(f.cfg)))+" "+f.seed)
					f.mu.Unlock()
				}
				return reseed(ctx, node, id, back)
			}
			st, err := runRebuild(t.Context(), f.service(), req)
			if (err != nil) != restore || st.Step != "done" || st.OldRemoved == restore || len(f.boots) == 0 || f.boots[len(f.boots)-1] != want {
				t.Fatalf("%+v, %v: boots %v, did %v", st, err, f.boots, f.did)
			}
			f.settled(restore)
		})
	}
}

func TestRebuildStopsBeforeRestoring(t *testing.T) {
	for _, at := range []string{"attach " + siteOld, "set " + siteOrder} {
		t.Run(at, func(t *testing.T) {
			f := newRebuildSite(t)
			f.exits["start"] = "start failed"
			f.served = func(change string) bool {
				if change == at {
					f.status = "running"
				}
				return false
			}
			st, err := runRebuild(t.Context(), f.service(), f.request())
			i := slices.Index(f.did, at)
			if err == nil || st.Step != "done" || i < 0 || f.did[i+1] != "stop" || !slices.Equal(f.boots, []string{siteNew + " new", siteOld + " old"}) {
				t.Fatalf("%v: boots %v, did %v; want a stop after %s", err, f.boots, f.did, at)
			}
			f.settled(true)
		})
	}
}

// A node that does not list its tasks says nothing about a write whose answer was lost.
func TestRebuildWaitsForTheTaskList(t *testing.T) {
	f := newRebuildSite(t)
	f.noTaskList = true
	if st, err := runRebuild(t.Context(), f.service(), f.request()); st.Step != "stop" || !slices.Equal(f.did, []string{"clone 200", "mark donor"}) {
		t.Fatalf("%+v, %v after %v", st, err, f.did)
	}
}

// While a write of the rebuild is on its way, no volume action of the project runs.
func TestRebuildHoldsTheProjectLease(t *testing.T) {
	f := newRebuildSite(t)
	s := f.service()
	store := busyStore{newMemHolder(), make(chan struct{}, 1)}
	s.ServiceID, s.HolderOperations = "s", store
	s.HolderBudgets = HolderBudgets{Acquire: 10 * time.Second, DB: time.Second, Renew: time.Hour}
	var got atomic.Bool
	acquired := make(chan error, 1)
	var once sync.Once
	f.before = func(string) {
		once.Do(func() {
			go func() {
				_, end, err := s.beginHolders(context.Background(), "p1")
				got.Store(true)
				if err == nil {
					end()
				}
				acquired <- err
			}()
			select {
			case <-store.busy:
			case <-acquired:
			}
			if got.Load() {
				t.Error("another action had the project while the donor was cloned")
			}
		})
	}
	if _, err := runRebuild(t.Context(), s, f.request()); err != nil {
		t.Fatal(err)
	}
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
}
