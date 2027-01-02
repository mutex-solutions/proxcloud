package pve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	stageDisk    = "data:vm-101-disk-0,size=4G"
	stageISO     = "media:iso/tools.iso"
	stageDriver  = "media:iso/drivers.iso"
	stagePoolID  = "7ef64a04-6407-4094-95f9-0458edf64fc3"
	stageComment = "ProxCloud migration pool " + stagePoolID
)

var nextCopy = StagingCopy{Source: "source:dc/store/disk.vmdk", Storage: "data", Slot: "virtio1", Bytes: 4 << 30}

// Keep the durable record separate from the worker so a restart can only see
// what was committed. The transport checks the write ordering at dispatch.
type stageFake struct {
	Staging
	saved                              StagedVM
	cfg, merged                        VMConfig
	pending                            []VMConfig
	node, pool, powerState, exit, lose string
	active                             []NodeTask
	writes                             []string
	avail, held, allocation            int64
	store, backend, poolComment        string
	noPool, hidePool                   bool
	projectMembers                     []PoolMember
	lockKey, pendingPool               string
	locked, busy, denyLock             bool
	wrongOwner, shared                 bool
	lists                              int
	gone                               bool // the VM number is free
	left                               string
	hidden                             bool // the token cannot see the VM with the number
}

func newStage(t *testing.T) *stageFake {
	t.Helper()
	f := &stageFake{
		node: "n", pool: stagingPool, powerState: "stopped", exit: "OK", avail: 20 << 30,
		store: "data", backend: "zfspool", allocation: 4 << 30, poolComment: stageComment,
		active: []NodeTask{}, pending: []VMConfig{},
		cfg: VMConfig{"name": "mig-one", "smbios1": "uuid=one", "tags": "pc-mig-one", "digest": "d", "virtio0": stageDisk, "boot": "order=virtio0"},
	}
	f.saved = StagedVM{Node: "n", VMID: 101, Name: "mig-one", UUID: "one", Tag: "pc-mig-one", PoolUUID: stagePoolID, Disks: map[string]string{"virtio0": stageDisk}, Task: StagingTask{Action: "copy", Result: "ok"}}
	f.VM = f.saved
	f.Save = func(_ context.Context, v StagedVM) error { f.saved = v; return nil }
	f.Pending = func(_ context.Context, pool, store, node string) (int64, bool, error) {
		if !f.locked || store != f.store || f.saved.Task.Copy.Storage != store || f.saved.Task.TargetBytes <= 0 || (node == "") != f.shared || !f.shared && node != f.node {
			t.Fatal("pending read without the store lock and saved allocation")
		}
		f.pendingPool = pool
		return f.held, f.busy, nil
	}
	c := &Client{bases: []string{"https://fake"}, http: &http.Client{}}
	f.Service = &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	f.Service.FirewallLock = func(ctx context.Context, key string, _, _ time.Duration) (context.Context, func(), bool, error) {
		want := "pve-migration-" + f.VM.PoolUUID + "-" + f.store
		if !f.shared {
			want += ":" + f.VM.Node
		}
		if key != want || f.locked {
			t.Fatalf("unexpected lock %q", key)
		}
		f.lockKey = key
		f.locked = !f.denyLock
		return ctx, func() { f.locked = false }, f.locked, nil
	}
	c.http.Transport = holderRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		path := r.URL.Path
		if r.Method != "GET" {
			if f.lose == "dial" {
				return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
			}
			f.writes = append(f.writes, path)
		}
		task := f.saved.Task
		accepted := func(kind string) {
			if task.Action == "" || task.UPID != "" || task.Result != "" {
				t.Fatalf("dispatch without intent: %+v", task)
			}
			switch f.lose {
			case "answer":
				w.WriteHeader(502)
			case "refused":
				w.WriteHeader(403)
			case "foreign":
				reply(w, "UPID:n:1:2:3:qmconfig:102:u:")
			default:
				reply(w, "UPID:n:1:2:3:"+kind+":101:u:")
			}
		}
		switch {
		case path == "/pools" && r.Method == "POST":
			if r.FormValue("poolid") != "proxcloud-migration" {
				t.Fatal("wrong staging pool")
			}
			if f.noPool {
				f.poolComment, f.noPool = r.FormValue("comment"), false
			}
			reply(w, nil)
		case path == "/cluster/nextid":
			if r.FormValue("vmid") != "" && !f.gone {
				w.WriteHeader(400)
				_, _ = w.WriteString(`{"errors":{"vmid":"VM 101 already exists"}}`)
				break
			}
			reply(w, "101")
		case path == "/nodes/n/qemu" && r.Method == "POST":
			if r.FormValue("tags") != "" { // PVE 9 checks tags before pool permissions apply.
				w.WriteHeader(403)
				break
			}
			if r.FormValue("vmid") != "101" || r.FormValue("pool") != stagingPool || r.FormValue("onboot") != "" || r.FormValue("net0") != "" || task.Action != "create" || r.FormValue("smbios1") != "uuid="+f.saved.UUID {
				t.Fatalf("bad create: %v", r.PostForm)
			}
			f.cfg = VMConfig{"digest": "d", "smbios1": r.FormValue("smbios1"), "name": r.FormValue("name"), "tags": r.FormValue("tags")}
			f.pool = stagingPool
			accepted("qmcreate")
		case path == "/cluster/replication":
			reply(w, []ReplicationJob{})
		case path == "/cluster/resources":
			vm := map[string]any{"type": "qemu", "vmid": 101, "node": f.node}
			if !f.hidePool {
				vm["pool"] = f.pool
			}
			if f.hidden {
				reply(w, []map[string]any{})
				break
			}
			reply(w, []map[string]any{vm})
		case strings.HasPrefix(path, "/pools/") && r.Method == "GET":
			pool := PoolInfo{PoolID: strings.TrimPrefix(path, "/pools/"), Members: []PoolMember{}}
			if pool.PoolID == stagingPool {
				if f.noPool {
					w.WriteHeader(404)
					break
				}
				pool.Comment = f.poolComment
			} else {
				pool.Members = append(pool.Members, f.projectMembers...)
			}
			if f.pool == pool.PoolID {
				pool.Members = append(pool.Members, PoolMember{ID: "qemu/101", Type: "qemu", VMID: 101, Node: f.node})
			}
			reply(w, pool)
		case path == "/nodes/"+f.node+"/qemu/101/config" && r.Method == "GET":
			cfg := maps.Clone(f.cfg)
			if r.URL.Query().Get("current") != "1" {
				maps.Copy(cfg, f.merged)
			}
			reply(w, cfg)
		case path == "/nodes/n/qemu/101/pending":
			reply(w, f.pending)
		case path == "/nodes/n/qemu/101/status/current":
			reply(w, VMStatus{Status: f.powerState})
		case path == "/nodes/n/storage":
			row := NodeStorage{Storage: f.store}
			if f.shared {
				row.Shared = 1
			}
			reply(w, []NodeStorage{row})
		case path == "/nodes/n/storage/"+f.store+"/status":
			if !f.locked {
				t.Fatal("capacity read outside the store lock")
			}
			reply(w, NodeStorage{Type: f.backend, Total: 100 << 30, Avail: f.avail, Active: 1, Enabled: 1})
		case path == "/nodes/n/storage/data/content/data:spare":
			reply(w, StorageContent{Size: 4 << 30})
		case path == "/nodes/n/storage/"+f.store+"/content":
			id := 101
			if f.wrongOwner {
				id++
			}
			var rows []StorageContent
			if vol := diskVol(f.cfg.Str(task.Copy.Slot)); vol != "" {
				rows = append(rows, StorageContent{VolID: vol, Size: f.allocation, VMID: id})
			}
			if f.left != "" {
				rows = append(rows, StorageContent{VolID: f.left, VMID: 101})
			}
			reply(w, rows)
		case path == "/nodes/"+f.node+"/qemu/101/config" && r.Method == "PUT":
			if f.pool != "pc-p" || r.FormValue("digest") != "d" || len(r.PostForm) != 2 || !HasTag(f.cfg.Str("tags"), f.saved.Tag) {
				t.Fatalf("unexpected tag update: %v", r.PostForm)
			}
			if r.FormValue("delete") == "tags" {
				delete(f.cfg, "tags")
			} else {
				f.cfg["tags"] = r.FormValue("tags")
			}
			if f.lose == "tag" {
				w.WriteHeader(504)
			} else {
				reply(w, nil)
			}
		case path == "/nodes/n/qemu/101/config" && r.Method == "POST":
			if r.FormValue("digest") != "d" {
				t.Fatal("missing digest")
			}
			switch task.Action {
			case "tag":
				if f.pool != stagingPool || f.cfg.Str("tags") != "" || r.FormValue("tags") != f.saved.Tag || len(r.PostForm) != 2 {
					t.Fatalf("bad staging tag: %v", r.PostForm)
				}
				f.cfg["tags"] = f.saved.Tag
			case "copy":
				d := task.Copy
				if !f.locked || r.FormValue(d.Slot) != f.store+":0,import-from="+d.Source || len(r.PostForm) != 2 {
					t.Fatalf("bad import: %v", r.PostForm)
				}
				f.cfg[d.Slot] = fmt.Sprintf("%s:vm-101-disk-%s,size=%d", f.store, strings.TrimPrefix(d.Slot, "virtio"), f.allocation)
			case "tools":
				for key := range r.PostForm {
					f.cfg[key] = r.FormValue(key)
				}
			default:
				t.Fatalf("unexpected config write: %v", task)
			}
			accepted("qmconfig")
		case path == "/nodes/n/qemu/101/migrate" && r.Method == "POST":
			reply(w, "UPID:n:1:2:3:qmmigrate:101:u:")
		case path == "/nodes/n/tasks/UPID:n:1:2:3:qmmigrate:101:u:/status":
			reply(w, TaskStatus{Status: "stopped", ExitStatus: "OK"})
		case path == "/nodes/n/qemu/101/status/start":
			if f.pool != stagingPool || (task.Action != "start" && task.Action != "tool-start") {
				t.Fatal("unexpected start")
			}
			if f.lose == "" && f.exit == "OK" {
				f.powerState = "running"
			}
			accepted("qmstart")
		case path == "/nodes/n/tasks":
			f.lists++
			if r.FormValue("source") != "active" || r.FormValue("vmid") != "101" || r.FormValue("typefilter") != "" {
				t.Fatalf("wrong task filter %s", r.URL)
			}
			reply(w, f.active)
		case strings.HasPrefix(path, "/nodes/n/tasks/"):
			if task.UPID == "" || path != "/nodes/n/tasks/"+string(task.UPID)+"/status" {
				t.Fatalf("polled without saved task ID: %s", path)
			}
			reply(w, TaskStatus{Status: "stopped", ExitStatus: f.exit})
		case path == "/pools" && r.Method == "PUT":
			if f.saved.ProjectPool != "pc-p" || f.pool != stagingPool || r.FormValue("poolid") != "pc-p" || r.FormValue("allow-move") != "1" || r.FormValue("vms") != "101" || len(r.PostForm) != 3 {
				t.Fatalf("unexpected move %v", r.PostForm)
			}
			if f.lose != "before" {
				f.pool = "pc-p"
			}
			if f.lose != "" {
				w.WriteHeader(504)
			} else {
				reply(w, nil)
			}
		default:
			t.Fatalf("unexpected call: %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	})
	return f
}

func TestStagingCreateCopyAndToolBoot(t *testing.T) {
	ctx := t.Context()
	f := newStage(t)
	f.VM, f.noPool, f.pool = StagedVM{}, true, ""
	lock := f.Service.FirewallLock
	f.Service.FirewallLock = nil // takeVMID with no other creator
	if err := f.Create(ctx, "n", "one"); err != nil {
		t.Fatal(err)
	}
	f.Service.FirewallLock = lock
	if f.saved.UUID == "" || f.saved.Name != "mig-one" || f.saved.Tag != "pc-mig-one" || len(f.saved.Disks) != 0 {
		t.Fatal(f.saved)
	}
	first := StagingCopy{Source: "files:import/disk.qcow2", Storage: "data", Slot: "virtio0", Bytes: 4 << 30}
	for _, d := range []StagingCopy{first, nextCopy, nextCopy} {
		if err := f.CopyDisk(ctx, d, 10); err != nil {
			t.Fatal(err)
		}
		if f.locked || f.saved.Task.UPID == "" || f.saved.Task.Result != "ok" || f.saved.Disks[d.Slot] != f.cfg.Str(d.Slot) {
			t.Fatal(f.saved)
		}
	}
	for range 2 {
		if err := f.BootTools(ctx, stageISO, stageDriver); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.writes) != 7 || f.cfg.Str("boot") != "order=ide2" || f.cfg.Str("ide2") != stageISO+",media=cdrom" || f.cfg.Str("ide3") != stageDriver+",media=cdrom" || f.cfg.Str("net0") != "" || f.cfg.Str("agent") != "1" || f.cfg.Int("cores") < 2 || f.cfg.Int("memory") < 4096 || f.cfg.Str("onboot") != "" {
		t.Fatalf("tool boot: %v %v", f.writes, f.cfg)
	}
	if err := f.MoveToProject(ctx, "p"); err == nil || f.pool != stagingPool {
		t.Fatal("handed over the tool boot")
	}
}

func TestStagingExistingPool(t *testing.T) {
	for _, change := range []string{"unchanged", "replaced", "id taken"} {
		t.Run(change, func(t *testing.T) {
			f := newStage(t)
			f.VM, f.pool, f.Service.FirewallLock = StagedVM{}, "", nil
			save := f.Save
			f.Save = func(ctx context.Context, v StagedVM) error {
				if v.PoolUUID != stagePoolID {
					t.Fatalf("did not pin the existing pool: %+v", v)
				}
				if v.Task.UPID == "" {
					switch change {
					case "replaced":
						f.poolComment = "another pool"
					case "id taken":
						f.pool = stagingPool
					}
				}
				return save(ctx, v)
			}
			err := f.Create(t.Context(), "n", "one")
			if change == "unchanged" {
				if err != nil || !slices.Equal(f.writes, []string{"/nodes/n/qemu", "/nodes/n/qemu/101/config"}) {
					t.Fatalf("reuse: %v, %v", err, f.writes)
				}
			} else if err == nil || f.saved.Task.Result != "not-sent" || f.Remove(t.Context()) != nil || f.lists != 0 || len(f.writes) != 0 {
				t.Fatalf("pool changed: %v, %v", err, f.writes)
			}
		})
	}
}

func TestStagingTagChecks(t *testing.T) {
	for _, change := range []string{"uuid", "tags", "disk", "running", "missing tag"} {
		t.Run(change, func(t *testing.T) {
			f := newStage(t)
			f.VM, f.pool, f.Service.FirewallLock = StagedVM{}, "", nil
			f.Save = func(_ context.Context, v StagedVM) error {
				f.saved = v
				if v.Task.Action == "tag" && v.Task.UPID == "" {
					switch change {
					case "uuid":
						f.cfg["smbios1"] = "uuid=foreign"
					case "tags":
						f.cfg["tags"] = "other"
					case "disk":
						f.cfg["virtio0"] = stageDisk
					case "running":
						f.powerState = "running"
					}
				} else if v.Task.Action == "tag" && change == "missing tag" {
					delete(f.cfg, "tags")
				}
				return nil
			}
			err := f.Create(t.Context(), "n", "one")
			if err == nil || f.saved.Task.Action != "tag" || f.saved.Task.Result == "ok" {
				t.Fatalf("accepted changed VM: %+v %v", f.saved, err)
			}
			if change != "missing tag" && (len(f.writes) != 1 || f.saved.Task.Result != "not-sent") {
				t.Fatalf("unexpected tag: %v %+v", f.writes, f.saved)
			}
		})
	}
}

func TestStagingDottedStores(t *testing.T) {
	f := newStage(t)
	d := nextCopy
	d.Source, d.Storage = "source.one:import/disk.raw", "target.two"
	f.store = d.Storage
	if err := f.CopyDisk(t.Context(), d, 10); err != nil {
		t.Fatal(err)
	}
	if err := f.BootTools(t.Context(), "iso.three:iso/tools.iso", "iso.four:iso/drivers.iso"); err != nil {
		t.Fatal(err)
	}
}

func TestStagingInvalidInputs(t *testing.T) {
	f := newStage(t)
	ctx := t.Context()
	for _, d := range []StagingCopy{
		{Source: "files:import/disk.raw,backup=0", Storage: "data", Slot: "virtio1", Bytes: 4 << 30},
		{Source: nextCopy.Source, Storage: "data", Slot: "virtio0", Bytes: 4 << 30},
		{Source: nextCopy.Source, Storage: "data", Slot: "boot", Bytes: 4 << 30},
		{Source: nextCopy.Source, Storage: "data", Slot: "virtio1"},
		{Source: nextCopy.Source, Storage: "data", Slot: "virtio1", Bytes: 4 << 30, EFI: true},
		{Source: nextCopy.Source, Storage: "data", Slot: "virtio1", Bytes: 1<<63 - 1},
	} {
		if err := f.CopyDisk(ctx, d, 10); err == nil || f.saved.Task.Result != "ok" {
			t.Fatalf("accepted %+v", d)
		}
	}
	if err := f.BootTools(ctx, "media:import/disk.iso", ""); err == nil {
		t.Fatal("accepted a non-ISO volume")
	}
	f.cfg["net0"] = "virtio=02:00:00:00:00:01"
	if err := f.BootTools(ctx, stageISO, ""); err == nil || len(f.writes) != 0 {
		t.Fatalf("unsafe tool boot: %v %v", err, f.writes)
	}
}

func TestStagingOwnership(t *testing.T) {
	for name, change := range map[string]func(*stageFake){
		"uuid":            func(f *stageFake) { f.cfg["smbios1"] = "uuid=other" },
		"node":            func(f *stageFake) { f.node = "other" },
		"pool":            func(f *stageFake) { f.pool = "pc-other" },
		"pool replaced":   func(f *stageFake) { f.poolComment = stageComment[:len(stageComment)-1] + "4" },
		"name":            func(f *stageFake) { f.cfg["name"] = "other" },
		"tag":             func(f *stageFake) { f.cfg["tags"] = "pc-mig-one-more" },
		"two owners":      func(f *stageFake) { f.cfg["tags"] = "pc-mig-one;pc-mig-two" },
		"onboot":          func(f *stageFake) { f.cfg["onboot"] = 1 },
		"lock":            func(f *stageFake) { f.cfg["lock"] = "backup" },
		"missing digest":  func(f *stageFake) { delete(f.cfg, "digest") },
		"extra":           func(f *stageFake) { f.cfg["scsi0"] = "data:other,size=1G" },
		"EFI":             func(f *stageFake) { f.cfg["efidisk0"] = "data:other,size=4M" },
		"TPM":             func(f *stageFake) { f.cfg["tpmstate0"] = "data:other,size=4M" },
		"unused":          func(f *stageFake) { f.cfg["unused0"] = "data:other" },
		"CD":              func(f *stageFake) { f.cfg["ide2"] = "media:iso/x.iso,media=cdrom" },
		"missing":         func(f *stageFake) { delete(f.cfg, "virtio0") },
		"volume":          func(f *stageFake) { f.cfg["virtio0"] = "data:other,size=4G" },
		"size":            func(f *stageFake) { f.cfg["virtio0"] = "data:vm-101-disk-0,size=4095M" },
		"pending":         func(f *stageFake) { f.pending = []VMConfig{{"key": "efidisk0", "pending": "data:new"}} },
		"pending delete":  func(f *stageFake) { f.pending = []VMConfig{{"key": "virtio0", "delete": 1}} },
		"merged":          func(f *stageFake) { f.merged = VMConfig{"tpmstate0": "data:other"} },
		"pending unknown": func(f *stageFake) { f.pending = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStage(t)
			ctx := WithPassReads(t.Context())
			if _, err := f.Check(ctx); err != nil {
				t.Fatal(err)
			}
			change(f)
			if _, err := f.Check(ctx); err == nil {
				t.Fatal("accepted a change")
			}
			var conflict *ConflictError
			err := f.MoveToProject(ctx, "p")
			wantConflict := name != "lock" && name != "pending unknown" && name != "missing digest"
			if err == nil || errors.As(err, &conflict) != wantConflict || f.Start(ctx) == nil || f.CopyDisk(ctx, nextCopy, 10) == nil || len(f.writes) != 0 {
				t.Fatalf("changed VM: %v, want conflict %t, writes %v", err, wantConflict, f.writes)
			}
		})
	}
}

func TestStagingRecordedAuxiliaryDisks(t *testing.T) {
	f := newStage(t)
	f.cfg["unused0"] = "data:spare"
	f.VM.Disks["unused0"] = "data:spare,size=4G"
	for _, slot := range []string{"efidisk0", "tpmstate0"} {
		f.cfg[slot] = "data:" + slot + ",size=4M"
		f.VM.Disks[slot] = f.cfg.Str(slot)
	}
	if _, err := f.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.VM.Disks["unused0"] = "data:spare,size=5G"
	if err := f.Start(t.Context()); err == nil || len(f.writes) != 0 {
		t.Fatal("accepted a different unused disk size")
	}
}

func TestStagingRecheckAfterIntent(t *testing.T) {
	for _, action := range []string{"copy", "tools", "start"} {
		t.Run(action, func(t *testing.T) {
			f := newStage(t)
			f.Save = func(_ context.Context, v StagedVM) error {
				f.saved = v
				if action == "tools" {
					f.cfg["net0"] = "virtio=02:00:00:00:00:01"
				} else {
					f.pool = "pc-other"
				}
				return nil
			}
			var err error
			switch action {
			case "copy":
				err = f.CopyDisk(t.Context(), nextCopy, 10)
			case "tools":
				err = f.BootTools(t.Context(), stageISO, "")
			case "start":
				err = f.Start(t.Context())
			}
			want := action
			if action == "start" { // not sent, so the copy is as before it
				want = "configure"
			}
			if err == nil || f.saved.Task.Action != want || len(f.writes) != 0 {
				t.Fatalf("stale write: %v, %v", f.writes, err)
			}
		})
	}
}

func TestStagingToolGuards(t *testing.T) {
	for _, key := range []string{"net1", "hostpci0", "usb0", "args", "agent", "vga", "memory", "cores", "boot", "ide2", "virtio0", "bios", "efidisk0"} {
		t.Run(key, func(t *testing.T) {
			f := newStage(t)
			if err := f.BootTools(t.Context(), stageISO, ""); err != nil {
				t.Fatal(err)
			}
			f.cfg[key] = "changed"
			if f.CheckTools(t.Context(), stageISO) == nil || f.FinishTools(t.Context(), false) == nil || len(f.writes) != 2 {
				t.Fatal("accepted changed tool boot", f.writes)
			}
		})
	}
	for _, action := range []string{"tool-stop", "tool-remove"} {
		t.Run(action, func(t *testing.T) {
			f := newStage(t)
			if err := f.BootTools(t.Context(), stageISO, ""); err != nil {
				t.Fatal(err)
			}
			if action == "tool-remove" {
				f.powerState = "stopped"
			}
			f.Save = func(_ context.Context, v StagedVM) error {
				f.saved = v
				f.pool = "pc-other"
				return nil
			}
			if f.FinishTools(t.Context(), false) == nil || f.saved.Task.Action != action || len(f.writes) != 2 {
				t.Fatal("changed the wrong VM", f.writes)
			}
		})
	}
}

func TestStagingLostCopy(t *testing.T) {
	for n := 0; n <= 2; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := newStage(t)
			f.lose = "answer"
			for range n {
				f.active = append(f.active, NodeTask{ID: "101", Type: "qmconfig"})
			}
			for range 2 {
				f.VM = f.saved
				if err := f.CopyDisk(t.Context(), nextCopy, 10); !errors.Is(err, ErrStagingUnresolved) {
					t.Fatal(err)
				}
			}
			other := nextCopy
			other.Slot = "virtio2"
			if f.CopyDisk(t.Context(), other, 10) == nil || f.Start(t.Context()) == nil || f.MoveToProject(t.Context(), "p") == nil || f.BootTools(t.Context(), stageISO, "") == nil {
				t.Fatal("advanced unresolved copy")
			}
			if len(f.writes) != 1 || f.lists != 0 || f.saved.Task.UPID != "" || f.saved.Task.Result != "" || len(f.saved.Disks) != 1 {
				t.Fatalf("%v lists=%d vm=%+v", f.writes, f.lists, f.saved)
			}
		})
	}
}

func TestStagingLostRequestSettles(t *testing.T) {
	gone := func(f *stageFake) { f.gone, f.pool = true, "" }
	reused := func(f *stageFake) {
		f.pool, f.cfg = "pc-other", VMConfig{"name": "web", "smbios1": "uuid=other", "digest": "d"}
	}
	hidden := func(f *stageFake) { f.pool, f.hidden = "", true }
	for _, tc := range []struct {
		name, action string
		after        func(*stageFake)
		early        bool
		result       string // of the record after one turn
		want         error
	}{
		{name: "copy within the grace time", action: "copy", early: true, want: ErrStagingUnresolved},
		{name: "copy with a running task", action: "copy", after: func(f *stageFake) { f.active = []NodeTask{{ID: "101"}} }, want: ErrStagingRunning},
		{name: "copy that ran", action: "copy", result: "failed"},
		{name: "copy that did not run", action: "copy", after: func(f *stageFake) { delete(f.cfg, "virtio1") }, result: "not-sent", want: ErrStagingRunning},
		{name: "copy that left a volume", action: "copy", after: func(f *stageFake) { delete(f.cfg, "virtio1"); f.left = "data:vm-101-disk-9" }},
		{name: "copy of another size", action: "copy", after: func(f *stageFake) { f.cfg["virtio1"] = "data:vm-101-disk-1,size=9G" }},
		{name: "copy on a changed VM", action: "copy", after: func(f *stageFake) { f.cfg["smbios1"] = "uuid=two" }},
		{name: "create that ran", action: "create", result: "ok"},
		{name: "create that did not run", action: "create", after: gone, result: "not-sent", want: ErrStagingRunning},
		{name: "tag that ran", action: "tag", result: "ok"},
		{name: "tag that did not run", action: "tag", after: func(f *stageFake) { f.cfg["tags"] = "" }, result: "not-sent", want: ErrStagingRunning},
		{name: "remove that ran", action: "remove", after: gone, result: "ok"},
		{name: "remove that did not run", action: "remove", result: "not-sent", want: ErrStagingRunning},
		{name: "create whose number another VM has", action: "create", after: reused, result: "not-sent", want: ErrStagingRunning},
		{name: "remove whose number another VM has", action: "remove", after: reused, result: "ok"},
		{name: "create that a crash cut off", action: "create", after: hidden},
		{name: "remove whose number a hidden VM has", action: "remove", after: hidden},
		{name: "create moved out of its pool", action: "create", after: func(f *stageFake) { f.pool = "pc-other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage(t)
			f.Poll = true
			v := f.saved
			v.Task = StagingTask{Action: tc.action}
			step := func() error { return f.Remove(t.Context()) }
			switch tc.action {
			case "copy":
				v.Task.Copy, v.Task.TargetBytes = nextCopy, nextCopy.TargetBytes()
				f.cfg["virtio1"] = "data:vm-101-disk-1,size=4G"
				step = func() error { return f.CopyDisk(t.Context(), nextCopy, 10) }
			case "create", "tag":
				v.Disks, v.Untagged = nil, true
				delete(f.cfg, "virtio0")
				if tc.action == "create" {
					f.cfg["tags"] = ""
				}
				step = func() error { return f.finishCreate(t.Context()) }
			}
			if tc.action == "create" {
				step = func() error { // the tag is the next request
					if err := f.wait(t.Context()); err != nil {
						return err
					}
					return f.finish(t.Context(), "ok", nil)
				}
			}
			f.saved, f.VM, f.Saved = v, v, time.Now().Add(-time.Hour)
			if tc.early {
				f.Saved = time.Now()
			}
			if tc.after != nil {
				tc.after(f)
			}
			err := step()
			if f.saved.Task.Result != tc.result || tc.want != nil && !errors.Is(err, tc.want) || tc.want == nil && (err == nil) != (tc.result == "ok") || len(f.writes) != 0 {
				t.Fatalf("result %q, err %v, writes %v", f.saved.Task.Result, err, f.writes)
			}
			if tc.result == "failed" && f.saved.Disks["virtio1"] == "" {
				t.Fatal("the disk to remove is not recorded")
			}
			if f.left != "" && !strings.Contains(err.Error(), "pvesm free "+f.left) {
				t.Fatal(err)
			}
			if f.hidden && tc.action == "create" && (!strings.Contains(err.Error(), "qm unlock 101, then qm destroy 101") || !strings.Contains(err.Error(), "UUID one")) {
				t.Fatal(err)
			}
		})
	}
}

// A request that never left is sent again, without a wait for its lost task.
func TestStagingUnsentRequests(t *testing.T) {
	for _, cause := range []string{"dial", "closed node"} {
		t.Run(cause, func(t *testing.T) {
			f := newStage(t)
			var closed []string
			f.Service.C.closedNodes = func(context.Context) ([]string, error) { return closed, nil }
			if cause == "dial" {
				f.lose = "dial"
			} else {
				closed = []string{"n"}
			}
			err := f.CopyDisk(t.Context(), nextCopy, 10)
			if err == nil || errors.Is(err, ErrStagingUnresolved) || Unanswered(err) != (cause == "dial") || f.saved.Task.Result != "not-sent" || len(f.writes) != 0 {
				t.Fatal(err, f.saved.Task)
			}
			f.lose, closed = "", nil
			if err := f.CopyDisk(t.Context(), nextCopy, 10); err != nil || len(f.writes) != 1 {
				t.Fatal(err, f.writes)
			}
		})
	}
	t.Run("start", func(t *testing.T) {
		f := newStage(t)
		f.lose = "dial"
		if err := f.Start(t.Context()); !Unanswered(err) || errors.Is(err, ErrStagingUnresolved) || f.saved.Task != (StagingTask{Action: "configure", Result: "ok"}) {
			t.Fatal(err, f.saved.Task)
		}
		f.VM, f.lose = f.saved, ""
		if err := f.Start(t.Context()); err != nil || len(f.writes) != 1 || f.saved.Task.Result != "ok" {
			t.Fatal(err, f.writes, f.saved.Task)
		}
	})
	t.Run("create", func(t *testing.T) {
		f := newStage(t)
		lock := f.Service.FirewallLock
		f.Service.FirewallLock = nil
		defer func() { f.Service.FirewallLock = lock }()
		f.VM, f.pool, f.lose = StagedVM{}, "", "dial"
		if err := f.Create(t.Context(), "n", "one"); !Unanswered(err) || f.saved.Task.Result != "not-sent" {
			t.Fatal(err, f.saved.Task)
		}
		f.lose = ""
		if err := f.Create(t.Context(), "n", "one"); err != nil || len(f.writes) != 2 {
			t.Fatal(err, f.writes)
		}
	})
}

func TestUnanswered(t *testing.T) {
	for err, want := range map[error]bool{
		&APIError{Status: 503}: true, &APIError{Status: 595}: true,
		&url.Error{Op: "Get", Err: io.EOF}: true,
		&APIError{Status: 500}:             false, &APIError{Status: 403}: false,
		conflictf("changed"): false, ErrStagingUnresolved: false, ErrStorageFull: false,
	} {
		if Unanswered(fmt.Errorf("read: %w", err)) != want {
			t.Errorf("%v: want %v", err, want)
		}
	}
	if Unanswered(nil) {
		t.Error("nil")
	}
}

func TestStagingCopyRecovery(t *testing.T) {
	d := nextCopy
	d.Bytes = 4097 << 20
	for _, point := range []string{"intent", "uncertain", "upid", "result", "foreign", "owner", "failed"} {
		t.Run(point, func(t *testing.T) {
			f := newStage(t)
			f.backend, f.allocation = "lvm", 4100<<20
			save := f.Save
			f.Save = func(ctx context.Context, v StagedVM) error {
				if point == "uncertain" {
					f.saved = v
					return errors.New("lost checkpoint reply")
				}
				if point == "intent" && v.Task.UPID == "" || point == "upid" && v.Task.UPID != "" || point == "result" && v.Task.Result == "ok" {
					return errors.New("interrupted")
				}
				return save(ctx, v)
			}
			switch point {
			case "foreign":
				f.lose = "foreign"
			case "owner":
				f.wrongOwner = true
			case "failed":
				f.exit = "failed"
			}
			if err := f.CopyDisk(t.Context(), d, 10); err == nil {
				t.Fatal("accepted interrupted copy")
			}
			if point == "intent" && len(f.writes) != 0 {
				t.Fatal("sent before saving intent")
			}
			f.Save, f.VM = save, f.saved
			err := f.CopyDisk(t.Context(), d, 10)
			if point == "uncertain" {
				if !errors.Is(err, ErrStagingUnresolved) || len(f.writes) != 0 {
					t.Fatalf("uncertain checkpoint: writes=%v err=%v", f.writes, err)
				}
			} else if (err == nil) != (point == "intent" || point == "result") || len(f.writes) != 1 {
				t.Fatalf("writes %v err %v saved %+v", f.writes, err, f.saved)
			}
		})
	}
}

func TestStagingStorage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		held             int64
		busy, locked, ok bool
	}{
		{"just fits", 6<<30 - 128<<20, false, false, true}, {"one byte short", 6<<30 - 128<<20 + 1, false, false, false},
		{"worker died", 0, true, false, false}, {"busy", 0, false, true, false}, {"invalid", -1, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage(t)
			f.held, f.busy, f.denyLock = tc.held, tc.busy, tc.locked
			err := f.CopyDisk(t.Context(), nextCopy, 10)
			if (err == nil) != tc.ok || (len(f.writes) == 1) != tc.ok || f.locked {
				t.Fatalf("writes=%v err=%v", f.writes, err)
			}
			if tc.name == "one byte short" && !errors.Is(err, ErrStorageFull) {
				t.Fatal(err)
			}
		})
	}
}

func TestStagingCopyAfterCheckpoint(t *testing.T) {
	for _, change := range []string{"available", "held", "busy", "pool read", "digest"} {
		t.Run(change, func(t *testing.T) {
			f := newStage(t)
			save := f.Save
			f.Save = func(ctx context.Context, v StagedVM) error {
				switch change {
				case "available":
					f.avail = 13 << 30
				case "held":
					f.held = 7 << 30
				case "busy":
					f.busy = true
				case "pool read":
					f.noPool = true
				case "digest":
					f.cfg["digest"] = "changed"
				}
				return save(ctx, v)
			}
			err := f.CopyDisk(t.Context(), nextCopy, 10)
			full := change == "available" || change == "held"
			if err == nil || full != errors.Is(err, ErrStorageFull) || len(f.writes) != 0 || f.saved.Task.Result != "not-sent" || f.saved.Task.UPID != "" {
				t.Fatalf("writes=%v task=%+v err=%v", f.writes, f.saved.Task, err)
			}
			f.VM, f.Save, f.avail, f.held, f.busy = f.saved, save, 20<<30, 0, false
			f.noPool, f.cfg["digest"] = false, "d"
			if err := f.CopyDisk(t.Context(), nextCopy, 10); err != nil || len(f.writes) != 1 {
				t.Fatalf("retry: writes=%v err=%v", f.writes, err)
			}
		})
	}
}

func TestStagingCanceledCopyCheck(t *testing.T) {
	for _, path := range []string{"/pools/" + stagingPool, "/nodes/n/storage/data/status"} {
		f := newStage(t)
		ctx, cancel := context.WithCancel(t.Context())
		transport := f.Service.C.http.Transport
		f.Service.C.http.Transport = holderRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == path && f.saved.Task.Copy == nextCopy {
				cancel()
				return nil, context.Canceled
			}
			return transport.RoundTrip(r)
		})
		f.Save = func(ctx context.Context, v StagedVM) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := ctx.Deadline(); v.Task.Result == "not-sent" && !ok {
				t.Fatal("unbounded checkpoint")
			}
			f.saved = v
			return nil
		}
		err := f.CopyDisk(ctx, nextCopy, 10)
		cancel()
		if !errors.Is(err, context.Canceled) || len(f.writes) != 0 || f.saved.Task.Result != "not-sent" || f.saved.Task.UPID != "" {
			t.Fatalf("canceled at %s: writes=%v task=%+v err=%v", path, f.writes, f.saved.Task, err)
		}
	}
}

func TestStagingSharedStore(t *testing.T) {
	first, second := newStage(t), newStage(t)
	first.shared, second.shared = true, true
	second.Service.ServiceID = "another"
	lock := second.Service.FirewallLock
	second.Service.FirewallLock = func(ctx context.Context, key string, lease, wait time.Duration) (context.Context, func(), bool, error) {
		second.denyLock = first.locked && key == first.lockKey
		return lock(ctx, key, lease, wait)
	}
	first.lose = "answer"
	save := first.Save
	first.Save = func(ctx context.Context, v StagedVM) error {
		if err := second.CopyDisk(ctx, nextCopy, 10); err == nil || !second.denyLock {
			t.Fatal("a second registration acquired the same store")
		}
		return save(ctx, v)
	}
	if err := first.CopyDisk(t.Context(), nextCopy, 10); !errors.Is(err, ErrStagingUnresolved) {
		t.Fatal(err)
	}
	// After a lost reply only the pending record remains, not the lock.
	pending := second.Pending
	second.Pending = func(ctx context.Context, pool, store, node string) (int64, bool, error) {
		second.busy = pool == first.saved.PoolUUID && store == first.saved.Task.Copy.Storage && first.saved.Task.Result == ""
		return pending(ctx, pool, store, node)
	}
	if err := second.CopyDisk(t.Context(), nextCopy, 10); err == nil || first.pendingPool != stagePoolID || second.pendingPool != first.pendingPool || len(second.writes) != 0 {
		t.Fatalf("pending pools %q %q, writes=%v err=%v", first.pendingPool, second.pendingPool, second.writes, err)
	}
}

func TestStagingAllocation(t *testing.T) {
	d := nextCopy
	d.Bytes += 512
	limit := d.Bytes + 128<<20
	for _, tc := range []struct {
		backend string
		size    int64
		ok      bool
	}{
		{"other", d.Bytes, true}, {"zfspool", 4097 << 20, true}, {"lvmthin", limit, true},
		{"other", d.Bytes - 1, false}, {"zfspool", limit + 1, false},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.backend, tc.size), func(t *testing.T) {
			f := newStage(t)
			f.backend, f.avail, f.allocation = tc.backend, 10<<30+limit, tc.size
			for range 2 {
				f.VM = f.saved
				err := f.CopyDisk(t.Context(), d, 10)
				if (err == nil) != tc.ok || len(f.writes) != 1 || (f.saved.Disks[d.Slot] != "") != tc.ok || f.saved.Task.TargetBytes != limit || f.saved.Task.Copy != d {
					t.Fatalf("writes=%v task=%+v err=%v", f.writes, f.saved.Task, err)
				}
			}
		})
	}
}

func TestStagingStart(t *testing.T) {
	for _, tc := range []struct {
		mode, state, result string
		failed              bool
	}{
		{"refused", "stopped", "refused", true}, {"failed", "stopped", "failed", true},
		{"answer", "running", "ok", false}, {"completed", "stopped", "off", false},
		{"ok", "running", "ok", false},
	} {
		t.Run(tc.mode+"-"+tc.state, func(t *testing.T) {
			ctx := t.Context()
			f := newStage(t)
			switch tc.mode {
			case "failed":
				f.exit = "failed"
			case "refused", "answer", "completed":
				f.lose = tc.mode
			}
			err := f.Start(ctx)
			if tc.mode == "answer" {
				if !errors.Is(err, ErrStagingUnresolved) {
					t.Fatal(err)
				}
				f.VM = f.saved
				f.active = []NodeTask{{ID: "101", Type: "qmconfig"}}
				if !errors.Is(f.Start(ctx), ErrStagingUnresolved) {
					t.Fatal("ignored a running task")
				}
				f.active = []NodeTask{}
				f.powerState = tc.state
				err = f.Start(ctx)
			}
			if errors.Is(err, ErrStagingStartFailed) != tc.failed || (!tc.failed && err != nil) || f.saved.Task.Result != tc.result {
				t.Fatalf("%+v %v", f.saved, err)
			}
			f.VM = f.saved
			if err = f.Start(ctx); (err != nil) != tc.failed || len(f.writes) != 1 {
				t.Fatalf("replay %v %v", err, f.writes)
			}
			f.lose = ""
			if err = f.MoveToProject(ctx, "p"); (err != nil) != tc.failed || f.saved.HandedOver == tc.failed {
				t.Fatalf("handover %v %v", err, f.writes)
			}
		})
	}
}

func TestStagingDelayedStart(t *testing.T) {
	ctx := t.Context()
	f := newStage(t)
	f.lose = "answer"
	if err := f.Start(ctx); !errors.Is(err, ErrStagingUnresolved) {
		t.Fatal(err)
	}
	// The worker has not registered its task yet. An empty list is not a receipt.
	f.VM = f.saved
	if err := f.Start(ctx); err == nil || f.saved.Task.Result != "" || f.MoveToProject(ctx, "p") == nil {
		t.Fatal("handed over before the start was settled", err, f.saved)
	}
	f.active = []NodeTask{{ID: "101", Type: "qmstart"}}
	if err := f.Start(ctx); !errors.Is(err, ErrStagingUnresolved) || len(f.writes) != 1 || f.pool != stagingPool {
		t.Fatal(err, f.writes, f.pool)
	}
}

func TestStagingPoolGoneAtMove(t *testing.T) {
	for _, e := range []APIError{
		{Status: 500, Message: "pool 'pc-p' does not exist"},
		{Status: 404, Message: "pool 'pc-p' does not exist"},
		{Status: 400, Errors: map[string]string{"poolid": "pool 'pc-p' does not exist"}},
	} {
		f := newStage(t)
		f.GuardMove = func(context.Context, func(context.Context) error) error { return &e }
		wantConflict(t, f.MoveToProject(t.Context(), "p"), "pc-p")
	}
}

func TestStagingPoolMoveRecovery(t *testing.T) {
	for _, mode := range []string{"before", "after", "replaced", "no start"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := newStage(t)
			f.projectMembers = []PoolMember{{Type: "network", ID: "network/vnet/zone1/vnet123/123", Network: "vnet/zone1/vnet123/123"}}
			var want []string
			if mode != "no start" {
				if err := f.Start(ctx); err != nil || f.powerState != "running" {
					t.Fatal(err)
				}
				want = append(want, "/nodes/n/qemu/101/status/start")
			} else {
				f.powerState = "unknown"
				var conflict *ConflictError
				if err := f.MoveToProject(ctx, "p"); err == nil || errors.As(err, &conflict) || len(f.writes) != 0 {
					t.Fatal("unknown power state must wait", err)
				}
				f.powerState = "stopped"
			}
			f.lose = mode
			if err := f.MoveToProject(ctx, "p"); err == nil || f.saved.HandedOver {
				t.Fatal("lost answer was not lost")
			}
			want = append(want, "/pools")
			f.VM, f.lose = f.saved, ""
			if f.Start(ctx) == nil || f.MoveToProject(ctx, "other") == nil {
				t.Fatal("handover did not fence start and redirect")
			}
			wantTags := ""
			switch mode {
			case "before":
				want = append(want, "/pools")
			case "replaced":
				f.cfg["smbios1"] = "uuid=another"
				wantTags = "pc-mig-one"
			default:
				f.powerState = "stopped"
				f.node = "new"
				f.cfg["name"] = "changed"
				f.cfg["scsi1"] = "data:extra,size=8G"
				f.cfg["tags"], wantTags = "keep;pc-mig-one", "keep"
			}
			if mode != "replaced" {
				want = append(want, qemuPath(f.node, 101)+"/config")
			}
			if mode == "after" {
				cfg := f.cfg
				delete(cfg, "digest")
				for _, incomplete := range []VMConfig{nil, cfg} {
					f.cfg = incomplete
					var conflict *ConflictError
					if err := f.MoveToProject(ctx, "p"); err == nil || errors.As(err, &conflict) || f.saved.HandedOver {
						t.Fatal("must wait for a complete config read", err)
					}
				}
				f.cfg["digest"], f.lose = "d", "tag"
				if err := f.MoveToProject(ctx, "p"); err == nil || f.saved.HandedOver {
					t.Fatal("ignored lost tag update reply")
				}
				f.VM, f.lose = f.saved, ""
			}
			for range 2 {
				if err := f.MoveToProject(ctx, "p"); (err != nil) != (mode == "replaced") {
					t.Fatal(err)
				}
				if f.Start(ctx) == nil {
					t.Fatal("post-handover start")
				}
			}
			if !slices.Equal(f.writes, want) || f.saved.HandedOver != (mode != "replaced") || f.cfg.Str("tags") != wantTags {
				t.Fatalf("writes %v tags %q saved %+v", f.writes, f.cfg.Str("tags"), f.saved)
			}
		})
	}
}

func TestStagingMalformedNetwork(t *testing.T) {
	for _, member := range []PoolMember{
		{Type: "network", ID: "network/"},
		{Type: "network", ID: "qemu/101", Network: "vnet/zone/net"},
		{Type: "network", ID: "network/vnet/zone/net", Network: "vnet/zone/net", VMID: 102},
	} {
		f := newStage(t)
		f.projectMembers = []PoolMember{member}
		if err := f.MoveToProject(t.Context(), "p"); err == nil || len(f.writes) != 0 {
			t.Fatalf("moved with malformed member %+v: %v, %v", member, err, f.writes)
		}
	}
}

func TestStagingPoolCollision(t *testing.T) {
	for _, comment := range []string{"", "ProxCloud migrations", "ProxCloud migration pool not-an-id"} {
		t.Run(comment, func(t *testing.T) {
			f := newStage(t)
			f.poolComment = comment
			delete(f.cfg, "tags")
			ctx := t.Context()
			if err := f.Service.MigrateServer(ctx, 101, "other"); err != nil || len(f.writes) != 1 {
				t.Fatalf("ordinary node move: %v, %v", err, f.writes)
			}
			if _, err := f.Service.ReconcileProtection(ctx, ClusterResource{VMID: 101, Pool: stagingPool, Node: "n"}); err != nil {
				t.Fatal(err)
			}
			f.VM, f.Service.FirewallLock = StagedVM{}, nil
			if err := f.Create(ctx, "n", "one"); err == nil || len(f.writes) != 1 || f.saved.Task.Action == "create" {
				t.Fatalf("used a foreign pool: %v, %v", err, f.writes)
			}
		})
	}
}

func TestStagingMoveWithoutConfig(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		for _, cfg := range []VMConfig{nil, {}} {
			f := newStage(t)
			f.hidePool, f.cfg = hidden, cfg
			if err := f.Service.MigrateServer(t.Context(), 101, "other"); err == nil || len(f.writes) != 0 {
				t.Fatalf("hidden=%t config=%#v: writes=%v err=%v", hidden, cfg, f.writes, err)
			}
		}
	}
}

func TestStagingMoveWithHiddenPool(t *testing.T) {
	f := newStage(t)
	f.cfg["tags"] = "other;pc-mig-one"
	f.hidePool = true
	if err := f.Service.MigrateServer(t.Context(), 101, "other"); err == nil || len(f.writes) != 0 {
		t.Fatalf("moved staged VM: %v, %v", err, f.writes)
	}
	f.cfg["tags"] = "other-pc-mig-one"
	for _, hidden := range []bool{true, false} {
		f.hidePool = hidden
		if err := f.Service.MigrateServer(t.Context(), 101, "other"); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.writes) != 2 {
		t.Fatal(f.writes)
	}
}

func TestStagingCannotMoveBeforeTag(t *testing.T) {
	f := newStage(t)
	delete(f.cfg, "tags")
	delete(f.cfg, "virtio0")
	if err := f.Service.MigrateServer(t.Context(), 101, "other"); err == nil || len(f.writes) != 0 {
		t.Fatal("moved the empty VM before it could be tagged")
	}
}

func TestStagingCannotMigrateOrProtect(t *testing.T) {
	f := newStage(t)
	ctx := t.Context()
	if err := f.Service.MigrateServer(ctx, 101, "other"); err == nil {
		t.Fatal("admin migration accepted")
	}
	if _, err := f.Service.ReconcileProtection(ctx, ClusterResource{VMID: 101, Pool: stagingPool, Node: "n"}); err == nil {
		t.Fatal("protection accepted")
	}
	if _, err := f.Service.ResolveVM(ctx, "p", "101"); !errors.Is(err, ErrNotInProject) {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatal(f.writes)
	}
	f.pool = "pc-p"
	if err := f.Service.MigrateServer(ctx, 101, "other"); err != nil || len(f.writes) != 1 {
		t.Fatalf("project migration: %v, %v", err, f.writes)
	}
}

func TestStagingRemoveRechecksAfterIntent(t *testing.T) {
	for _, change := range []string{"power", "extra disk", "wrong volume", "wrong size", "uuid", "pool"} {
		t.Run(change, func(t *testing.T) {
			f := newStage(t)
			f.Save = func(_ context.Context, v StagedVM) error {
				f.saved = v
				switch change {
				case "power":
					f.powerState = "running"
				case "extra disk":
					f.cfg["efidisk0"] = "data:vm-101-disk-1,size=4M"
				case "wrong volume":
					f.cfg["virtio0"] = "data:vm-101-disk-1,size=4G"
				case "wrong size":
					f.cfg["virtio0"] = "data:vm-101-disk-0,size=8G"
				case "uuid":
					f.cfg["smbios1"] = "uuid=other"
				case "pool":
					f.pool = "other"
				}
				return nil
			}
			if err := f.Remove(t.Context()); err == nil || f.saved.Task.Result != "not-sent" || len(f.writes) != 0 {
				t.Fatalf("remove after change: %+v, %v, %v", f.saved, f.writes, err)
			}
		})
	}
}
