package pve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// What each kind of storage says of a cloud-init drive that is there already (docs/cloud-integration.md, "A volume left
// under a free VM ID"), for number %[1]d.
var leftOn = map[string]string{
	"files": "disk image '/mnt/pve/nas/images/%[1]d/vm-%[1]d-cloudinit.qcow2' already exists",
	"btrfs": "disk image '/pool/images/%[1]d/vm-%[1]d-cloudinit' already exists",
	"lvm":   `lvcreate 'pve/vm-%[1]d-cloudinit' error:   Logical Volume "vm-%[1]d-cloudinit" already exists in volume group "pve"`,
	"zfs":   "zfs error: cannot create 'rpool/data/vm-%[1]d-cloudinit': dataset already exists",
	"rbd":   "rbd create 'vm-%[1]d-cloudinit' error: rbd: create error: (17) File exists",
	"librbd": "rbd create 'vm-%[1]d-cloudinit' error: 2026-01-02T03:04:05.678+0000 7f00aa -1 librbd: " +
		"rbd image vm-%[1]d-cloudinit already exists",
}

func TestLeftVolume(t *testing.T) {
	ended := func(exit string) error { return fmt.Errorf("wait: %w", &TaskFailedError{ExitStatus: exit}) }
	for kind, text := range leftOn {
		for _, before := range []string{"", "clone failed: "} { // a config write, a clone
			exit := before + fmt.Sprintf(text, 118)
			if got := LeftVolume(ended(exit), 118); !strings.HasPrefix(got, "vm-118-cloudinit") {
				t.Errorf("%s: %q names %q", kind, exit, got)
			}
			// Another number's volume says nothing about this one.
			for _, other := range []int{11, 18, 1180, 119} {
				if got := LeftVolume(ended(exit), other); got != "" {
					t.Errorf("%s: %q names %q for VM %d", kind, exit, got, other)
				}
			}
		}
	}
	for _, exit := range []string{
		"OK",
		"",
		"clone failed: unable to create image: '/mnt/pve/nas/images/118/vm-118-disk-0.qcow2' already exists",
		"clone failed: cfs-lock 'storage-nas' error: got lock request timeout",
		"clone failed: lvcreate 'pve/vm-118-cloudinit' error: Volume group \"pve\" has insufficient free space",
		"clone failed: zfs error: cannot create 'rpool/data/vm-118-cloudinit': out of space",
		"clone failed: rbd create 'vm-118-cloudinit' error: rbd: create error: (28) No space left on device",
		"clone failed: disk image '/mnt/pve/nas/images/118/vm-118-cloudinit.qcow2' already exists, and more",
		"it said: disk image '/mnt/pve/nas/images/118/vm-118-cloudinit.qcow2' already exists",
		"unable to create VM 118: config file already exists",
	} {
		if got := LeftVolume(ended(exit), 118); got != "" {
			t.Errorf("%q names %q", exit, got)
		}
	}
	// A wait that failed says nothing of the task, whatever its words.
	if got := LeftVolume(errors.New(fmt.Sprintf(leftOn["files"], 118)), 118); got != "" || LeftVolume(nil, 118) != "" {
		t.Errorf("no ended task names %q", got)
	}
}

// leftSite is a cluster of node pve1 with template 9000 and server 200. As Proxmox it hands out the lowest number no
// guest has, whatever is on its storages, and ends the task of a clone or a config write that finds its cloud-init drive
// there already; such a clone leaves nothing. A clone that runs is not in its pool yet: it has its number, and the token
// neither lists nor reads it.
type leftSite struct {
	mu       sync.Mutex
	vms      map[int]string // number → name
	left     map[int]bool   // numbers whose cloud-init drive is on the storage without a VM
	text     string         // what the storage says of it
	taken    int            // another VM wins this number just before the clone
	lockRace int            // another create holds this number's lock but has no config yet: nextid still returns it
	backup   bool           // the source is locked by a backup: no clone task is started
	activeID string         // VM with an active task on the node
	node2    int            // this VM is on pve2, not pve1
	lxc      int            // this number is a container's
	seeded   bool           // the source has no cloud-init drive, so only the config write after the clone makes one
	cloning  time.Duration  // how long the task of a clone runs, its number held
	running  map[int]bool   // the clones at work
	then     string         // the VM that has the number of the first clone once that has ended
	locked   bool           // it is locked: Proxmox refuses every write to it
	rules    []FirewallRule // of the one clone
	mute     bool           // whether a number is free is not answered
	keeps    string         // a destroy: "refused", or "failed" in its task
	next     string         // the datacenter's next-id option
	after    func()         // runs once the task of the first clone has ended
	uuid     string         // server 200's
	asked    int            // how often it was asked whether a number is free
	clones   []int          // the number of every clone and create, in order
	deletes  []url.Values   // every destroy's parameters, its number as "vmid"
	configs  map[int]VMConfig
	writes   []string
	exits    map[string]string
	n        int
	busy     []string // how the tasks of the first clones end, which make nothing
}

func newLeftSite(left ...int) *leftSite {
	f := &leftSite{configs: map[int]VMConfig{}, vms: map[int]string{9000: "debian", 200: "web"}, left: map[int]bool{}, text: leftOn["files"], exits: map[string]string{}, running: map[int]bool{}, uuid: "u-web"}
	for i := 100; i < 118; i++ {
		f.vms[i] = "someone's"
	}
	for _, id := range left {
		f.left[id] = true
	}
	return f
}

func (f *leftSite) task(exit string) string {
	f.n++
	up := fmt.Sprintf("UPID:pve1:0:0:%X:qm:1:u:", f.n)
	f.exits[up] = exit
	return up
}

func (f *leftSite) client(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	t.Cleanup(leftNumbers.Clear) // the next test's server can have the same address
	c, err := New(Config{APIURL: srv.URL, TokenID: "proxcloud@pve!t1", Secret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *leftSite) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	if f.then != "" && len(f.clones) == 1 && len(f.deletes) == 0 && f.vms[f.clones[0]] == "" {
		f.vms[f.clones[0]] = f.then
	}
	if f.after != nil && len(f.clones) == 1 && f.vms[f.clones[0]] == "" {
		f.after()
		f.after = nil
	}
	up := func(exit string) { fmt.Fprintf(w, `{"data":%q}`, f.task(exit)) }
	drive := func(id int) string { // what a cloud-init drive for id ends with
		if f.left[id] {
			return fmt.Sprintf(f.text, id)
		}
		return "OK"
	}
	switch {
	case path == "/cluster/nextid" && r.Form.Get("vmid") != "":
		if f.asked++; f.mute {
			http.Error(w, "cluster not ready", http.StatusInternalServerError)
			return
		}
		id, _ := strconv.Atoi(r.Form.Get("vmid"))
		if _, held := f.vms[id]; held {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"errors":{"vmid":"VM %d already exists"}}`, id)
			return
		}
		fmt.Fprintf(w, `{"data":"%d"}`, id)
	case path == "/cluster/nextid":
		id := 100
		for f.vms[id] != "" {
			id++
		}
		fmt.Fprintf(w, `{"data":"%d"}`, id)
	case path == "/cluster/options":
		fmt.Fprintf(w, `{"data":{"keyboard":"de"%s}}`, f.next)
	case path == "/cluster/resources":
		rows := []string{}
		for id, name := range f.vms {
			if name != "someone's" && !f.running[id] { // what the token has no right on is not listed
				kind, node := "qemu", "pve1"
				if id == f.lxc {
					kind = "lxc"
				}
				if id == f.node2 {
					node = "pve2"
				}
				rows = append(rows, fmt.Sprintf(`{"type":%q,"vmid":%d,"node":%q,"pool":"tp-p1","name":%q}`, kind, id, node, name))
			}
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	case strings.HasSuffix(path, "/firewall/rules"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": append([]FirewallRule{}, f.rules...)})
	case strings.Contains(path, "/firewall/rules/") && r.Method == http.MethodDelete:
		pos, _ := strconv.Atoi(path[strings.LastIndex(path, "/")+1:])
		f.rules = slices.Delete(f.rules, pos, pos+1)
		fmt.Fprint(w, `{"data":null}`)
	case path == "/nodes/pve1/tasks" && f.activeID != "":
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, f.activeID)
	case strings.HasPrefix(path, "/nodes/pve1/tasks/"):
		exit := f.exits[strings.TrimSuffix(strings.TrimPrefix(path, "/nodes/pve1/tasks/"), "/status")]
		if exit == "" {
			fmt.Fprint(w, `{"data":{"status":"running"}}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, exit)
	case strings.HasSuffix(path, "/clone"):
		if f.backup {
			http.Error(w, `{"errors":{"lock":"VM is locked (backup)"}}`, http.StatusInternalServerError)
			return
		}
		id, _ := strconv.Atoi(r.PostForm.Get("newid"))
		if len(f.busy) > 0 {
			f.clones = append(f.clones, id)
			up(f.busy[0])
			f.busy = f.busy[1:]
			return
		}
		if id == f.lockRace {
			f.clones = append(f.clones, id)
			up(fmt.Sprintf("can't lock file '/var/lock/qemu-server/lock-%d.conf' - got timeout", id))
			return
		}
		f.clones, f.vms[id] = append(f.clones, id), r.PostForm.Get("name")
		if id == f.taken {
			f.vms[id] = "someone's"
			up(fmt.Sprintf("VM %d already exists", id))
			return
		}
		cfg := VMConfig{"name": f.vms[id], "smbios1": fmt.Sprintf("uuid=u-%d", id), "boot": "order=scsi0", "scsi0": fmt.Sprintf("tank:vm-%d-disk-0,size=4G", id), "ide2": "nas:cloudinit,media=cdrom"}
		if f.seeded {
			cfg["ide2"] = "iso:iso/" + testSeedName + ",media=cdrom"
			cfg["smbios1"] = smbiosWithSerial(cfg.Str("smbios1"), "private-seed")
			cfg["tags"] = "proxcloud;pc-c-123"
			cfg["cipassword"], cfg["sshkeys"], cfg["ipconfig0"], cfg["ipconfig1"] = "**********", "ssh-ed25519%20AAAA", "ip=192.0.2.9/24", "ip=dhcp"
		}
		f.configs[id] = cfg
		exit := "OK"
		if f.left[id] && !f.seeded {
			exit = "clone failed: " + drive(id)
		}
		if f.cloning == 0 {
			if exit != "OK" {
				delete(f.vms, id)
			}
			up(exit)
			return
		}
		task := f.task("")
		f.running[id] = true
		time.AfterFunc(f.cloning, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.running, id)
			if f.exits[task] = exit; exit != "OK" {
				delete(f.vms, id)
			}
		})
		fmt.Fprintf(w, `{"data":%q}`, task)
	case path == "/nodes/pve1/qemu":
		id, _ := strconv.Atoi(r.PostForm.Get("vmid"))
		f.clones, f.vms[id] = append(f.clones, id), r.PostForm.Get("name")
		up("OK")
	case strings.HasPrefix(path, "/nodes/pve1/qemu/"), strings.HasPrefix(path, "/nodes/pve2/qemu/"):
		parts := strings.Split(path, "/")
		id, _ := strconv.Atoi(parts[4])
		if f.vms[id] == "" || id == f.lxc || (id == f.node2) != (parts[2] == "pve2") {
			http.Error(w, "Configuration file does not exist", http.StatusInternalServerError)
			return
		}
		if f.running[id] || f.vms[id] == "someone's" {
			http.Error(w, "Permission check failed", http.StatusForbidden)
			return
		}
		if f.locked && f.vms[id] == f.then && r.Method != http.MethodGet {
			http.Error(w, "VM is locked (clone)", http.StatusInternalServerError)
			return
		}
		switch r.Method + " " + strings.Join(parts[5:], "/") {
		case "GET config":
			if cfg := f.configs[id]; cfg != nil {
				cfg["name"] = f.vms[id]
				_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
				return
			}
			ci := `,"ide2":"nas:9000/vm-9000-cloudinit.qcow2,media=cdrom"`
			if f.seeded {
				ci = `,"ide2":"iso:iso/` + testSeedName + `,media=cdrom"`
			}
			uuid := fmt.Sprintf("u-%d", id)
			if id == 200 {
				uuid = f.uuid
			}
			fmt.Fprintf(w, `{"data":{"name":%q,"smbios1":"uuid=%s","boot":"order=scsi0","scsi0":"tank:vm-%d-disk-0,size=4G"%s}}`, f.vms[id], uuid, id, ci)
		case "POST template":
			f.writes = append(f.writes, "template")
			f.configs[id]["template"] = float64(1)
			up("OK")
		case "POST config":
			f.writes = append(f.writes, "config")
			if strings.HasSuffix(r.PostForm.Get("ide2"), ":cloudinit") && f.left[id] {
				up(drive(id))
				return
			}
			if cfg := f.configs[id]; cfg != nil {
				for key := range strings.SplitSeq(r.PostForm.Get("delete"), ",") {
					delete(cfg, key)
				}
				for key := range r.PostForm {
					if key != "delete" && key != "digest" {
						cfg[key] = r.PostForm.Get(key)
					}
				}
				if cfg.Str("ide2") == "tank:cloudinit" {
					cfg["ide2"] = "tank:cloudinit,media=cdrom"
				}
				f.vms[id] = cfg.Str("name")
			}
			up("OK")
		case "DELETE ":
			r.Form.Set("vmid", parts[4])
			f.deletes = append(f.deletes, r.Form)
			switch f.keeps {
			case "refused":
				http.Error(w, "can't lock file", http.StatusInternalServerError)
			case "failed":
				up("storage 'nas' is not online")
			default:
				delete(f.vms, id)
				up("OK")
			}
		default:
			up("OK")
		}
	default:
		fmt.Fprint(w, `{"data":[]}`)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logged
}

// A clone that finds its cloud-init drive on the storage is made again under another number, the drive stays, and the
// operator can read which one it is. The next clones of the process do not try that number, and one does again an hour on.
func TestACloneGoesPastALeftVolume(t *testing.T) {
	for kind, text := range leftOn {
		t.Run(kind, func(t *testing.T) {
			logged := captureLog(t)
			f := newLeftSite(118)
			f.text = text
			c := f.client(t)
			s := &Service{C: c, PoolPrefix: "tp-"}
			clone := func() (int, []int) {
				t.Helper()
				var accepted []int
				f.clones = nil
				id, _, err := s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: NewBuildName(), Full: true}, nil,
					func(id int, _ UPID) error { accepted = append(accepted, id); return nil })
				if err != nil || !slices.Equal(accepted, f.clones) {
					t.Fatalf("VM %d, %v; clones under %v, recorded %v", id, err, f.clones, accepted)
				}
				return id, f.clones
			}
			if id, tried := clone(); id != 119 || !slices.Equal(tried, []int{118, 119}) {
				t.Fatalf("VM %d after clones under %v, want 119 after 118", id, tried)
			}
			if out := logged.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "vmid=118") || !strings.Contains(out, "volume=vm-118-cloudinit") ||
				!strings.Contains(out, "storage=nas") || !strings.Contains(out, "node=pve1") || !strings.Contains(out, "A volume left under a free VM ID") ||
				!strings.Contains(out, "the delete of that server takes the volume along") {
				t.Errorf("the log says:\n%s", out)
			}
			if id, tried := clone(); id != 120 || len(tried) != 1 {
				t.Errorf("the next one: VM %d after clones under %v, want 120 at once", id, tried)
			}
			leftNumbers.Store(c.leftKey(118), time.Now().Add(-time.Second))
			if id, tried := clone(); id != 121 || !slices.Equal(tried, []int{118, 121}) {
				t.Errorf("once the hour is over: VM %d after clones under %v, want 121 after 118", id, tried)
			}
			if len(f.deletes) != 0 {
				t.Errorf("destroyed: %v", f.deletes)
			}
		})
	}
}

// One create tries a bounded number of them, and the next one goes on where it stopped.
func TestACloneStopsAfterSomeLeftVolumes(t *testing.T) {
	f := newLeftSite()
	for id := 118; id < 118+MaxLeftVolumes+3; id++ {
		f.left[id] = true
	}
	s := &Service{C: f.client(t), PoolPrefix: "tp-"}
	_, up, err := s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: "b"}, nil, nil)
	if err == nil || up != "" || !strings.Contains(err.Error(), "already exists") || len(f.clones) != MaxLeftVolumes+1 {
		t.Fatalf("%v (task %q) after clones under %v", err, up, f.clones)
	}
	if id, _, err := s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: "b"}, nil, nil); err != nil || id != 118+MaxLeftVolumes+3 {
		t.Fatalf("the next create: VM %d, %v after clones under %v", id, err, f.clones)
	}
}

// Nothing is cloned a second time before the first number is proven to hold nothing of this create: it is free, or its VM
// has another name. The list alone proves neither. What stays of this create's own goes without the volume.
func TestALeftVolumesNumberIsProvenFree(t *testing.T) {
	wait := LeftVolumeWait
	LeftVolumeWait = 0
	t.Cleanup(func() { LeftVolumeWait = wait })
	mine := NewBuildName()
	for name, c := range map[string]struct {
		then         string
		locked, mute bool
		on, left     bool // the create goes on under 119; its VM is left to the sweep
		destroyed    int
	}{
		"free":                                   {on: true},
		"another create's":                       {then: NewBuildName(), locked: true, on: true},
		"one the token may not see":              {then: "someone's"},
		"no answer":                              {mute: true},
		"the clone's own, locked":                {then: mine, locked: true, left: true},
		"the clone's own":                        {then: mine, destroyed: 118},
		"the clone's own, and no answer whether": {then: mine, mute: true, destroyed: 118},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			f := newLeftSite(118)
			f.then, f.locked, f.mute = c.then, c.locked, c.mute
			s := &Service{C: f.client(t), PoolPrefix: "tp-"}
			id, up, err := s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: mine}, nil, nil)
			if err != nil && up != "" { // as its callers do
				err = s.undoClone(t.Context(), id, up, mine, err)
			}
			var stays *VMLeftError
			if errors.As(err, &stays) != c.left || c.left && stays.VMID != 118 {
				t.Errorf("%v, want VM 118 left to the sweep: %v", err, c.left)
			}
			if c.on && (err != nil || id != 119) || !c.on && (err == nil || !slices.Equal(f.clones, []int{118})) {
				t.Errorf("VM %d, %v after clones under %v, want it to go on: %v", id, err, f.clones, c.on)
			}
			// Only then is the volume known to be without a VM.
			if out := logged.String(); strings.Contains(out, "free it") != c.on || strings.Contains(out, "not proven gone") == c.on {
				t.Errorf("the log says:\n%s", out)
			}
			if want := min(c.destroyed, 1); len(f.deletes) != want || want == 1 && (f.deletes[0].Get("vmid") != "118" || f.deletes[0].Has("destroy-unreferenced-disks")) {
				t.Errorf("destroyed: %v", f.deletes)
			}
			// Whatever became of it, the next create does not meet the volume first.
			f.mute, f.then = false, ""
			if id, _, err := s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: "next"}, nil, nil); err != nil || id == 118 || f.clones[len(f.clones)-2] != map[bool]int{true: 119, false: 118}[c.on] {
				t.Errorf("the next one: VM %d, %v after clones under %v", id, err, f.clones)
			}
		})
	}
}

// What a stopped create left is removed without a volume that stood under its number before.
func TestARemovedBuildLeavesTheVolume(t *testing.T) {
	old := newBuildName(time.Now().Add(-2 * buildingGrace))
	for name, remove := range map[string]func(*Service) error{
		"the next run": func(s *Service) error { _, err := s.RemoveBuild(t.Context(), "p1", old, 118); return err },
		"the sweep":    func(s *Service) error { return s.RemoveStaleBuilds(t.Context(), "p1", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLeftSite(118)
			f.vms[118] = old
			if err := remove(&Service{C: f.client(t), PoolPrefix: "tp-"}); err != nil || len(f.deletes) != 1 || f.deletes[0].Has("destroy-unreferenced-disks") {
				t.Errorf("%v, destroyed %v", err, f.deletes)
			}
		})
	}
}

// A holder VM is made without a disk, so nothing keeps it from getting the number a left volume stands under. That volume
// stays when the holder goes, empty or with its own disks. A server takes it along, as the log and the docs tell the operator.
func TestAHolderLeavesTheVolume(t *testing.T) {
	drop := func(s *Service) error {
		ctx, release, err := s.beginHolders(t.Context(), "p1")
		if err == nil {
			s.dropEmptyHolder(ctx, &ClusterResource{Node: "pve1", VMID: 118})
			release()
		}
		return err
	}
	teardown := func(s *Service) error { return s.TeardownProjectPool(t.Context(), "tp-p1") }
	const up = "UPID:pve1:0:0:0:qmdestroy:118:u:"
	for name, c := range map[string]struct {
		cfg       string
		plain     bool // without HolderOperations; production sets it
		remove    func(*Service) error
		takesMore bool
	}{
		"an empty holder":        {`"tags":"pc-holder;proxcloud"`, false, drop, false},
		"an empty holder, plain": {`"tags":"pc-holder;proxcloud"`, true, drop, false},
		"a holder with a volume": {`"tags":"pc-holder;proxcloud","unused0":"nas:118/vm-118-disk-0.raw"`, false, teardown, false},
		"a server":               {`"tags":"proxcloud","scsi0":"tank:vm-118-disk-0,size=8G"`, false, teardown, true},
	} {
		t.Run(name, func(t *testing.T) {
			var destroyed []url.Values
			_, client := fakePVE(t, fakeRoutes{
				"GET /api2/json/pools/tp-p1": func(w http.ResponseWriter, _ *http.Request) {
					if destroyed != nil {
						fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[]}}`)
						return
					}
					fmt.Fprint(w, `{"data":{"poolid":"tp-p1","members":[{"id":"qemu/118","type":"qemu","node":"pve1","vmid":118}]}}`)
				},
				"DELETE /api2/json/pools/tp-p1":                     say(`{"data":null}`),
				"GET /api2/json/nodes/pve1/qemu/118/config":         say(`{"data":{"smbios1":"uuid=owned",` + c.cfg + `}}`),
				"GET /api2/json/nodes/pve1/qemu/118/pending":        say(`{"data":[]}`),
				"GET /api2/json/nodes/pve1/qemu/118/status/current": say(`{"data":{"status":"stopped"}}`),
				"GET /api2/json/cluster/replication":                say(`{"data":[]}`),
				"GET /api2/json/cluster/ha/resources":               say(`{"data":[]}`),
				"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"data":{%q:{"Pool.Audit":1}}}`, r.URL.Query().Get("path"))
				},
				"DELETE /api2/json/nodes/pve1/qemu/118": func(w http.ResponseWriter, r *http.Request) {
					destroyed = append(destroyed, r.URL.Query())
					fmt.Fprintf(w, `{"data":%q}`, up)
				},
				"GET /api2/json/nodes/pve1/tasks/" + up + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
			})
			s := &Service{C: client, PoolPrefix: "tp-"}
			if !c.plain {
				s.HolderOperations, s.HolderBudgets = newMemHolder(), smallHolderBudgets()
			}
			if err := c.remove(s); err != nil {
				t.Fatal(err)
			}
			if len(destroyed) != 1 || destroyed[0].Get("purge") != "1" || destroyed[0].Has("destroy-unreferenced-disks") != c.takesMore {
				t.Errorf("destroyed with %v, want every volume of the number: %v", destroyed, c.takesMore)
			}
		})
	}
}

// Creates that start together each end with a number of their own, whatever was left between those numbers.
func TestCreatesTogetherGoPastLeftVolumes(t *testing.T) {
	f := newLeftSite(118, 120, 121)
	f.cloning = 100 * time.Millisecond
	turn := make(chan struct{}, 1)
	s := &Service{C: f.client(t), PoolPrefix: "tp-", ServiceID: "s1", FirewallLock: func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		turn <- struct{}{}
		return ctx, func() { <-turn }, true, nil
	}}
	shortCloneBackoff(t)
	const creates = 6
	ids := make([]int, creates)
	var wg sync.WaitGroup
	for i := range creates {
		wg.Go(func() {
			var err error
			if ids[i], _, err = s.cloneRetry(t.Context(), "pve1", 9000, CloneOpts{Name: NewBuildName()}, nil, nil); err != nil {
				t.Errorf("create %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != creates || slices.ContainsFunc(ids, func(id int) bool { return f.left[id] || id < 118 }) || len(f.deletes) != 0 {
		t.Errorf("VMs %v after clones under %v, destroys %v", ids, f.clones, f.deletes)
	}
}

// A number that is passed over is followed by any run of taken ones, few questions each time, and the answer stays inside the
// range the datacenter gives out.
func TestNextIDPastTakenNumbers(t *testing.T) {
	for name, c := range map[string]struct {
		taken []int // from, to, from, to …
		next  string
		want  int
		asks  int
	}{
		"the next one is free":            {want: 119, asks: 1},
		"the lowest of two gaps":          {taken: []int{119, 121, 123, 140}, want: 122, asks: 4},
		"a thousand are taken":            {taken: []int{119, 1119}, want: 1120, asks: 60},
		"up to the end of the range":      {taken: []int{119, 1119}, next: `,"next-id":{"lower":"100","upper":"1121"}`, want: 1120, asks: 60},
		"none is free in the range":       {taken: []int{119, 1119}, next: `,"next-id":{"upper":1120}`},
		"the range as one text":           {taken: []int{119, 1119}, next: `,"next-id":"lower=100,upper=1120"`},
		"one gap in a range that is full": {taken: []int{119, 159, 161, 170}, next: `,"next-id":{"upper":171}`, want: 160, asks: 100},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLeftSite()
			delete(f.vms, 200)
			for i := 0; i < len(c.taken); i += 2 {
				for id := c.taken[i]; id <= c.taken[i+1]; id++ {
					f.vms[id] = "someone's"
				}
			}
			f.next = c.next
			client := f.client(t)
			leftNumbers.Store(client.leftKey(118), time.Now().Add(time.Minute))
			id, err := client.NextID(t.Context())
			if c.want == 0 && (err == nil || !strings.Contains(err.Error(), "from 119 to 1119")) || c.want != 0 && (err != nil || id != c.want || f.asked > c.asks) {
				t.Errorf("%d, %v after %d questions, want %d", id, err, f.asked, c.want)
			}
		})
	}
}

func TestAnImageTakesAFreshVMID(t *testing.T) {
	f := newLeftSite()
	f.taken = 118
	s := &Service{C: f.client(t), PoolPrefix: "tp-"}
	id, err := s.CreateImage(t.Context(), "p1", "200", "golden")
	if err != nil || id != 119 || !slices.Equal(f.clones, []int{118, 119}) || len(f.deletes) != 0 || f.vms[118] != "someone's" {
		t.Fatalf("image %d: %v, clones %v, deletes %v, VM 118 %q", id, err, f.clones, f.deletes, f.vms[118])
	}
}

// A lock collision can leave nextid handing out the same id again because the
// competitor has not written its config yet; the image retry must skip it.
func TestAnImageSkipsLostIDWhenNextIDRepeats(t *testing.T) {
	shortCloneBackoff(t)
	f := newLeftSite()
	f.lockRace = 118
	s := &Service{C: f.client(t), PoolPrefix: "tp-"}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	id, err := s.CreateImage(ctx, "p1", "200", "golden")
	if err != nil || id != 119 || !slices.Equal(f.clones, []int{118, 119}) || len(f.deletes) != 0 || f.vms[119] == "" {
		t.Fatalf("image %d: %v, clones %v, deletes %v, VM 119 %q", id, err, f.clones, f.deletes, f.vms[119])
	}
}

// An image of a server: the clone finds the drive, or, for a server with a seed CD, the write that gives the clone a drive
// does. The clone made for nothing goes without the volume that was there before it.
func TestAnImageGoesPastALeftVolume(t *testing.T) {
	for name, seeded := range map[string]bool{"in the clone": false, "in the config": true} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			f := newLeftSite()
			for id := 118; id < 118+MaxLeftVolumes+3; id++ {
				f.left[id] = true
			}
			f.seeded = seeded
			s := &Service{C: f.client(t), PoolPrefix: "tp-"}
			// A bounded number of them, and the next image goes on where this one stopped.
			if _, err := s.CreateImage(t.Context(), "p1", "200", "golden"); LeftVolume(err, 118+MaxLeftVolumes) == "" || len(f.clones) != MaxLeftVolumes+1 {
				t.Fatalf("%v after clones under %v", err, f.clones)
			}
			f.clones = nil
			if id, err := s.CreateImage(t.Context(), "p1", "200", "golden"); err != nil || id != 118+MaxLeftVolumes+3 || len(f.clones) != 3 {
				t.Fatalf("template %d, %v after clones under %v", id, err, f.clones)
			}
			storage := "storage=nas"
			if seeded {
				storage = "storage=tank"
			}
			if !strings.Contains(logged.String(), storage) {
				t.Errorf("want %s in the log:\n%s", storage, logged)
			}
			for _, d := range f.deletes {
				if d.Has("destroy-unreferenced-disks") {
					t.Errorf("a destroy took the left volume along: %v", d)
				}
			}
			if want := map[bool]int{true: MaxLeftVolumes + 3}[seeded]; len(f.deletes) != want {
				t.Errorf("%d destroys, want %d", len(f.deletes), want)
			}
		})
	}
}

// The clone of an image that cannot be removed ends the image, and its number is in the error: no sync shows such a VM.
func TestAnImageStopsWhenItsCloneStays(t *testing.T) {
	for _, keeps := range []string{"refused", "failed"} {
		t.Run(keeps, func(t *testing.T) {
			wait := LeftVolumeWait
			LeftVolumeWait = 0
			t.Cleanup(func() { LeftVolumeWait = wait })
			f := newLeftSite(118)
			f.seeded, f.keeps = true, keeps
			_, err := (&Service{C: f.client(t), PoolPrefix: "tp-"}).CreateImage(t.Context(), "p1", "200", "golden")
			var stays *VMLeftError
			if !errors.As(err, &stays) || stays.VMID != 118 || !slices.Equal(f.clones, []int{118}) {
				t.Errorf("%v after clones under %v, want VM 118 named and nothing cloned beside it", err, f.clones)
			}
		})
	}
}

// The server can go while a try runs, and its number to another VM: that one is not made an image of.
func TestAnImageIsOfTheServerItWasAskedFor(t *testing.T) {
	for name, after := range map[string]func(*leftSite){
		"deleted":          func(f *leftSite) { delete(f.vms, 200) },
		"another's number": func(f *leftSite) { f.uuid = "u-other" },
		"not to be read":   func(f *leftSite) { f.vms[200] = "someone's" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLeftSite(118)
			f.after = func() { after(f) }
			_, err := (&Service{C: f.client(t), PoolPrefix: "tp-"}).CreateImage(t.Context(), "p1", "200", "golden")
			var changed *ConflictError
			if !errors.As(err, &changed) || !slices.Equal(f.clones, []int{118}) {
				t.Errorf("%v after clones under %v, want no second clone", err, f.clones)
			}
		})
	}
}
