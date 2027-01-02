//go:build integration

package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

const migrationPoolID = "7ef64a04-6407-4094-95f9-0458edf64fc3"
const migrationEFI = "data:vm-101-disk-16,efitype=4m,size=528K"

// A stopped VM and its import store. The fake checks the committed intent
// from another connection on every mutation, not just the final record.
type migrationFake struct {
	t                                     *testing.T
	h                                     *Handler
	id                                    string
	cfg                                   pve.VMConfig
	creates, tags, copies, deletes, stops int
	cancelOnCreate                        bool
	avail, virtual                        int64
	storeType, copyStatus                 string
	hold, lost, change, cancelOnCopy      bool
	ctime                                 int
	failPool, running, startOnSpace       bool
	shared                                int

	starts, moves, configs, moveStatus, puts        int
	peer                                            *pve.ClusterResource
	group, secure, refuseStart, loseStart, loseMove bool
	noFirewall, otherVnet, dhcp, interruptStart     bool
	stagingDown, delayStart                         bool
	projectPoolErr                                  *pve.APIError
	filter, rate                                    string

	uploads                              map[string]bool
	fault, command                       string
	consumed                             bool
	boots, shutdowns, attaches, detaches int
	inspections, repairs                 int
	leftover                             string
	silent                               map[string]int // "GET /path" -> how often the node does not hear it (595)
}

func (f *migrationFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	_ = r.ParseForm()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	intent := func(action string) *Migration {
		m, err := f.h.Migration(r.Context(), f.id)
		if err != nil || m.VM.Task.Action != action || m.VM.Task.Result != "" || (m.VM.Task.UPID != "" && !m.VM.Task.Stopping) {
			f.t.Errorf("write without intent: %s: %+v %v", action, m, err)
		}
		return m
	}
	key := r.Method + " " + p
	if p == "/nodes/n/qemu/101/config" {
		if m, err := f.h.Migration(r.Context(), f.id); err == nil {
			key += " " + m.VM.Task.Action
		}
	}
	if f.silent[key] > 0 {
		f.silent[key]--
		w.WriteHeader(595)
		return
	}
	switch {
	case p == "/storage":
		reply([]pve.StorageDef{{Storage: "files", Type: f.storeType, Content: "iso,import"}, {Storage: "data", Type: "dir", Content: "images"}})
	case p == "/cluster/resources" && r.Form.Get("type") == "storage":
		reply([]pve.ClusterResource{{Type: "storage", Storage: "files", Node: "n", MaxDisk: 100 << 30, Status: "available"}, {Type: "storage", Storage: "data", Node: "n", MaxDisk: 100 << 30, Status: "available"}})
	case p == "/nodes/n/dns":
		reply(map[string]string{"dns1": "192.0.2.53", "dns2": "::1"})
	case p == "/nodes/n/status":
		reply(map[string]any{"rootfs": map[string]int64{"total": 100 << 30, "avail": 50 << 30}})
	case p == "/nodes/n/storage/files/upload":
		// While a browser sends a disk, no task ID is available for cleanup.
		if f.fault == "cancel upload" {
			m, err := f.h.Migration(r.Context(), f.id)
			if err != nil || m.State != "uploading" || !m.Disks[0].Uploading || m.Disks[0].UploadTask != "" {
				f.t.Error("missing browser upload intent", m, err)
			} else {
				_, err := f.h.MigrationAction(r.Context(), f.id, m.Revision, false)
				var he *httpx.HTTPError
				if !errors.As(err, &he) || he.Status != 409 {
					f.t.Error("allowed cancellation during upload", err)
				}
			}
			f.fault = ""
		}
		file, head, err := r.FormFile("filename")
		if err != nil {
			w.WriteHeader(400)
			return
		}
		defer file.Close()
		b, err := io.ReadAll(file)
		if err != nil || string(b) != "disk" || !strings.HasPrefix(head.Filename, "pc-customer-"+f.id+"-") || r.FormValue("content") != "import" || f.uploads[head.Filename] {
			f.t.Errorf("unexpected upload: %s", head.Filename)
		}
		f.uploads[head.Filename] = true
		reply("UPID:n:1:2:3:imgcopy:files:u:")
	case strings.HasPrefix(p, "/nodes/n/storage/files/content/import/pc-customer-") && r.Method == "DELETE":
		name := strings.TrimPrefix(p, "/nodes/n/storage/files/content/import/")
		if !f.uploads[name] {
			f.t.Error("removed another file", name)
		}
		delete(f.uploads, name)
		reply("UPID:n:1:2:3:imgdel:files:u:")
	case strings.HasPrefix(p, "/nodes/n/storage/files/content/files:import/pc-customer-"):
		reply(pve.StorageContent{Size: f.virtual})
	case p == "/nodes/n/storage":
		reply([]pve.NodeStorage{{Storage: "files", Type: f.storeType, Active: 1, Enabled: 1, Content: "iso,import", Shared: f.shared}, {Storage: "data", Active: 1, Enabled: 1, Content: "images", Shared: f.shared}})
	case p == "/nodes/n/storage/files/content":
		if r.Form.Get("content") == "iso" {
			sum := strings.Repeat("a", 64)
			if f.fault == "checksum" {
				sum = strings.Repeat("b", 64)
			}
			reply([]pve.StorageContent{{VolID: "files:iso/tools.iso", Content: "iso", Size: 4096, SHA256: sum}})
			return
		}
		if r.Form.Get("content") != "import" {
			f.t.Error("not an import query")
		}
		var rows []any
		for name := range f.uploads {
			_, format, _ := strings.Cut(name, ".")
			rows = append(rows, map[string]any{"volid": "files:import/" + name, "content": "import", "size": 4, "ctime": f.ctime, "format": format})
		}
		for _, ext := range []string{"raw", "vmdk", "qcow2"} {
			rows = append(rows, map[string]any{"volid": "files:import/a." + ext, "content": "import", "size": 128, "ctime": f.ctime, "format": ext})
		}
		reply(rows)
	case strings.HasPrefix(p, "/nodes/n/storage/files/content/files:import/a."):
		reply(pve.StorageContent{Size: f.virtual})
	case p == "/nodes/n/storage/data/status":
		if f.startOnSpace {
			f.running = true
		}
		reply(pve.NodeStorage{Total: 100 << 30, Avail: f.avail, Enabled: 1, Active: 1, Shared: f.shared})
	case p == "/nodes/n/storage/data/content":
		var rows []pve.StorageContent
		if f.leftover != "" {
			rows = append(rows, pve.StorageContent{VMID: 101, VolID: f.leftover, Size: 4 << 30})
		}
		if f.cfg.Str("efidisk0") != "" && f.fault != "unowned EFI" {
			rows = append(rows, pve.StorageContent{VMID: 101, VolID: "data:vm-101-disk-16", Size: 528 << 10})
		}
		for slot := range f.cfg {
			if strings.HasPrefix(slot, "virtio") {
				rows = append(rows, pve.StorageContent{VMID: 101, VolID: "data:vm-101-disk-" + slot[6:], Size: 4 << 30})
			}
		}
		reply(rows)
	case p == "/cluster/nextid":
		if r.Form.Get("vmid") != "" && f.cfg != nil {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": map[string]string{"vmid": "VM 101 already exists"}})
			return
		}
		reply("101")
	case p == "/pools/proxcloud-migration":
		if f.failPool || f.interruptStart {
			if m, err := f.h.Migration(r.Context(), f.id); err == nil && (f.failPool && m.VM.Task.Action == "create" || f.interruptStart && m.VM.Task.Action == "start") {
				w.WriteHeader(503)
				return
			}
		}
		pool := pve.PoolInfo{PoolID: "proxcloud-migration", Comment: "ProxCloud migration pool " + migrationPoolID, Members: []pve.PoolMember{}}
		if f.cfg != nil && f.moves == 0 {
			pool.Members = append(pool.Members, pve.PoolMember{ID: "qemu/101", VMID: 101, Type: "qemu", Node: "n"})
		}
		reply(pool)
	case p == "/pools/pc-p":
		if e := f.projectPoolErr; e != nil {
			w.WriteHeader(e.Status)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": e.Errors})
			return
		}
		pool := pve.PoolInfo{PoolID: "pc-p", Members: []pve.PoolMember{}}
		if f.peer != nil {
			pool.Members = append(pool.Members, pve.PoolMember{ID: f.peer.ID, VMID: f.peer.VMID, Type: "qemu", Node: f.peer.Node})
		}
		if f.moves > 0 && f.cfg != nil {
			pool.Members = append(pool.Members, pve.PoolMember{ID: "qemu/101", VMID: 101, Type: "qemu", Node: "n"})
		}
		reply(pool)
	case p == "/cluster/sdn/vnets":
		owner := "p"
		if f.otherVnet {
			owner = "other"
		}
		reply([]pve.SDNVnet{{Vnet: "private", Zone: "z", Alias: "st:" + owner + ":test"}})
	case p == "/cluster/sdn/zones":
		z := pve.SDNZone{Zone: "z"}
		if f.dhcp {
			z.DHCP = "dnsmasq"
		}
		reply([]pve.SDNZone{z})
	case p == "/cluster/sdn/vnets/private/subnets":
		sub := pve.SDNSubnet{Subnet: "z-test", CIDR: "192.0.2.0/24", Gateway: "192.0.2.1"}
		other := pve.SDNSubnet{Subnet: "z-other", CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}
		switch f.fault {
		case "no subnet":
			reply([]pve.SDNSubnet{})
			return
		case "other subnet":
			sub = other
		case "prefix":
			sub.CIDR = "192.0.2.0/25"
		case "no usable hosts":
			sub.CIDR, sub.Gateway = "192.0.2.20/31", "192.0.2.21"
		case "gateway":
			sub.Gateway = "192.0.2.2"
		case "second subnet":
			reply([]pve.SDNSubnet{other, sub})
			return
		}
		reply([]pve.SDNSubnet{sub})
	case p == "/nodes":
		nodes := []pve.Node{{Node: "n", Status: "online", MaxCPU: 16, MaxMem: 32 << 30}}
		if f.stagingDown {
			nodes[0].Status = "offline"
		}
		if f.peer != nil {
			nodes = append(nodes, pve.Node{Node: f.peer.Node, Status: "online"})
		}
		reply(nodes)
	case p == "/cluster/replication" || p == "/cluster/ha/resources":
		reply([]any{})
	case p == "/cluster/firewall/options":
		on := 1
		if f.noFirewall {
			on = 0
		}
		reply(map[string]int{"enable": on})
	case p == "/nodes/n/firewall/options":
		reply(map[string]int{"nftables": 1})
	case p == "/cluster/resources":
		pool := "proxcloud-migration"
		if f.moves > 0 {
			pool = "pc-p"
		}
		page := []pve.ClusterResource{{VMID: 101, ID: "qemu/101", Type: "qemu", Node: "n", Pool: pool, Name: f.cfg.Str("name"), Tags: f.cfg.Str("tags"), Status: "running", MaxCPU: 2, MaxMem: 2048 << 20, MaxDisk: 4 << 30}}
		if f.moves > 0 && f.cfg == nil {
			page = []pve.ClusterResource{}
		}
		if f.peer != nil {
			page = append(page, *f.peer)
		}
		reply(page)
	case p == "/access/permissions":
		reply(map[string]any{r.Form.Get("path"): map[string]int{"VM.Audit": 1, "Sys.Audit": 1}})
	case p == "/cluster/status":
		nodes := []any{map[string]any{"type": "node", "name": "n", "online": 1, "local": 1}}
		if f.peer != nil {
			nodes = append(nodes, map[string]any{"type": "node", "name": f.peer.Node, "online": 1})
		}
		reply(nodes)
	case p == "/nodes/other/qemu/102/config" && f.peer != nil:
		cfg := pve.VMConfig{"name": f.peer.Name, "tags": f.peer.Tags, "smbios1": "uuid=" + migrationPoolID, "digest": "d"}
		if f.fault == "peer" {
			cfg["net0"], cfg["ipconfig0"] = "virtio=02:ab:cd:00:00:66,bridge=private", "ip=192.0.2.20/24,gw=192.0.2.1"
		}
		reply(cfg)
	case p == "/nodes/other/qemu/102/pending":
		reply([]any{})
	case p == "/cluster/firewall/groups":
		reply([]pve.FirewallGroup{{Group: "g", Comment: "st:p:default"}})
	case p == "/cluster/firewall/groups/g" || p == "/cluster/firewall/ipset":
		reply([]any{})
	case strings.HasPrefix(p, "/nodes/n/qemu/101/firewall/"):
		if f.running || f.moves > 0 {
			f.t.Error("changed firewall after start")
		}
		if r.Method == "GET" {
			reply([]any{})
			return
		}
		if r.Form.Get("action") == "g" {
			f.group = true
		}
		if r.Form.Get("enable") == "1" && r.Form.Get("policy_in") == "DROP" && r.Form.Get("ipfilter") == "1" {
			f.secure = true
		}
		if strings.HasSuffix(p, "/ipfilter-net0") {
			f.filter = r.Form.Get("cidr")
		}
		reply(nil)
	case p == "/nodes/n/qemu/101/agent/network-get-interfaces":
		reply(map[string]any{"result": []any{}})
	case p == "/nodes/n/qemu/101/config" && r.Method == "POST" && r.Form.Has("name"):
		m := intent("configure")
		nic := "virtio"
		mac := "02:00:00:00:00:01"
		if n := m.Repair.Network; n != nil {
			nic += "=" + n.MAC
			if f.fault != "wrong MAC" {
				mac = strings.ToUpper(n.MAC)
			}
		}
		if f.running || f.moves > 0 || !pve.HasTag(r.Form.Get("tags"), m.VM.Tag) || r.Form.Get("digest") != "d" || r.Form.Get("net0") != nic+",bridge=private,firewall=1"+f.rate {
			f.t.Error("bad configure", r.Form)
		}
		for k := range r.Form {
			f.cfg[k] = r.Form.Get(k)
		}
		f.cfg["net0"] = "virtio=" + mac + ",bridge=private,firewall=1" + f.rate
		f.configs++
		reply("UPID:n:b:2:3:qmconfig:101:u:")
	case p == "/nodes/n/qemu/101/status/start" && r.Method == "POST" && f.cfg.Str("boot") != "order=ide2":
		m := intent("start")
		if f.moves != 0 || !f.secure || !f.group || f.filter != m.Address.IP+"/32" || m.ServerID != "" || f.cfg.Str("boot") != "order=virtio0" {
			f.t.Error("start without staging checks")
		}
		if row, err := f.h.cloud.FindByServiceIDAndExternalID(r.Context(), "svc", "101"); err != nil || row != nil {
			f.t.Error("row before start", row, err)
		}
		f.starts++
		if f.refuseStart {
			w.WriteHeader(403)
			return
		}
		f.running = !f.delayStart && f.fault != "failed start"
		if f.loseStart || f.delayStart {
			w.WriteHeader(502)
			return
		}
		reply("UPID:n:c:2:3:qmstart:101:u:")
	case p == "/pools" && r.Method == "PUT":
		m, err := f.h.Migration(r.Context(), f.id)
		if err != nil || m.ServerID == "" || m.VM.ProjectPool != "pc-p" || r.Form.Get("poolid") != "pc-p" || r.Form.Get("allow-move") != "1" || r.Form.Get("vms") != "101" {
			f.t.Error("move before row", m, err)
		}
		if row, err := f.h.cloud.FindByServiceIDAndExternalID(r.Context(), "svc", "101"); err != nil || row == nil || row.ID != m.ServerID {
			f.t.Error("missing row before pool move", row, err)
		}
		f.puts++
		if f.moveStatus != 0 && !f.loseMove {
			// A disable must not pass the final check and start its suspension walk here.
			var unlocked bool
			if err := f.h.migrations.DB().Pool.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM project WHERE id='p' FOR UPDATE SKIP LOCKED)`).Scan(&unlocked); err != nil || unlocked {
				f.t.Error("project not locked across move", err)
			}
			w.WriteHeader(f.moveStatus)
			return
		}
		f.moves++
		if f.loseMove {
			f.running = false
			if f.moveStatus != 0 {
				w.WriteHeader(f.moveStatus)
				return
			}
			w.WriteHeader(502)
			return
		}
		reply(nil)
	case p == "/nodes/n/qemu/101/config" && r.Method == "PUT":
		if f.moves != 1 || r.Form.Get("digest") != "d" || !pve.HasTag(r.Form.Get("tags"), pve.TagMoved) {
			f.t.Error("unexpected handover edit", r.Form)
		}
		f.cfg["tags"] = r.Form.Get("tags")
		reply(nil)
	case p == "/nodes/n/qemu" && r.Method == "POST":
		m := intent("create")
		if r.Form.Has("tags") {
			w.WriteHeader(403)
			return
		}
		if r.Form.Get("pool") != "proxcloud-migration" || r.Form.Get("smbios1") != "uuid="+m.VM.UUID || f.cfg != nil {
			f.t.Errorf("unexpected create: %v", r.Form)
		}
		f.creates++
		if f.cancelOnCreate {
			if _, err := f.h.MigrationAction(r.Context(), m.ID, m.Revision, false); err != nil {
				f.t.Error(err)
			}
		}
		f.cfg = pve.VMConfig{"digest": "d", "smbios1": r.Form.Get("smbios1"), "name": r.Form.Get("name"), "tags": r.Form.Get("tags")}
		reply("UPID:n:1:2:3:qmcreate:101:u:")
	case p == "/nodes/n/qemu/101/config" && r.Method == "GET":
		if f.stagingDown {
			w.WriteHeader(503)
			return
		}
		reply(f.cfg)
	case p == "/nodes/n/qemu/101/pending":
		reply([]any{})
	case p == "/nodes/n/qemu/101/status/current":
		if f.running {
			reply(pve.VMStatus{Status: "running", Tags: f.cfg.Str("tags")})
			return
		}
		reply(pve.VMStatus{Status: "stopped", Tags: f.cfg.Str("tags")})
	case p == "/nodes/n/qemu/101/config" && r.Method == "POST":
		if r.Form.Has("tags") {
			m := intent("tag")
			if r.Form.Get("digest") != "d" || r.Form.Get("tags") != m.VM.Tag || f.cfg.Str("tags") != "" || f.cfg.Str("smbios1") != "uuid="+m.VM.UUID {
				f.t.Errorf("unexpected tag: %v", r.Form)
			}
			f.tags++
			f.cfg["tags"] = m.VM.Tag
			reply("UPID:n:a:2:3:qmconfig:101:u:")
			return
		}
		if r.Form.Has("ide2") || r.Form.Has("delete") {
			if f.running || r.Form.Get("digest") != "d" {
				f.t.Error("tool config write without digest or while running")
			}
			if r.Form.Has("ide2") {
				intent("tools")
				f.attaches++
				for key := range r.PostForm {
					f.cfg[key] = r.Form.Get(key)
				}
			} else {
				intent("tool-remove")
				f.detaches++
				if f.fault == "refuse detach" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				for key := range strings.SplitSeq(r.Form.Get("delete"), ",") {
					if key != f.fault {
						delete(f.cfg, key)
					}
				}
			}
			reply("UPID:n:b:2:3:qmconfig:101:u:")
			return
		}
		m := intent("copy")
		if f.cfg.Str("tags") != m.VM.Tag || m.VM.Untagged {
			f.t.Error("copy before tag")
		}
		d := m.VM.Task.Copy
		if r.Form.Get(d.Slot) != "data:0,import-from="+d.Source || r.Form.Get("digest") != "d" || f.cfg.Str(d.Slot) != "" {
			f.t.Errorf("unexpected copy: %v", r.Form)
		}
		if m.Firmware == "uefi" && d.Slot == "virtio0" {
			if r.Form.Get("bios") != "ovmf" || r.Form.Get("efidisk0") != "data:0,efitype=4m,pre-enrolled-keys=0" || m.VM.Task.TargetBytes < d.Bytes+128<<20+4<<20 {
				f.t.Errorf("missing EFI allocation or hold: %v %+v", r.Form, m.VM.Task)
			}
			f.cfg["bios"], f.cfg["efidisk0"] = r.Form.Get("bios"), migrationEFI
		} else if r.Form.Has("bios") || r.Form.Has("efidisk0") {
			f.t.Errorf("unexpected firmware change: %v", r.Form)
		}
		f.copies++
		if f.cancelOnCopy {
			if _, err := f.h.MigrationAction(r.Context(), m.ID, m.Revision, false); err != nil {
				f.t.Error(err)
			}
		}
		if !f.hold {
			f.cfg[d.Slot] = "data:vm-101-disk-" + d.Slot[6:] + ",size=4G"
		}
		if f.change {
			f.ctime++
		}
		if f.lost {
			w.WriteHeader(502)
			return
		}
		reply(fmt.Sprintf("UPID:n:%x:2:3:qmconfig:101:u:", f.copies))
	case p == "/nodes/n/qemu/101/status/start":
		m := intent("tool-start")
		if m.Firmware == "uefi" && (f.cfg.Str("bios") != "ovmf" || f.cfg.Str("efidisk0") != migrationEFI || m.VM.Disks["efidisk0"] != migrationEFI) {
			f.t.Error("booted without the recorded EFI variables disk")
		}
		if f.running || f.cfg.Str("net0") != "" || f.cfg.Str("boot") != "order=ide2" || f.cfg.Str("ide2") != "files:iso/tools.iso,media=cdrom" || f.cfg.Int("agent") != 1 || f.cfg.Int("memory") != 4096 || f.cfg.Int("cores") != 2 || f.cfg.Str("vga") != "std" {
			f.t.Errorf("unexpected boot: %v", f.cfg)
		}
		if f.fault == "refuse tool start" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.running = true
		f.boots++
		reply("UPID:n:c:2:3:qmstart:101:u:")
	case p == "/nodes/n/qemu/101/status/shutdown":
		intent("tool-stop")
		if !f.running || f.cfg.Str("boot") != "order=ide2" || r.Form.Get("forceStop") != "1" {
			f.t.Errorf("unexpected shutdown: %v", r.Form)
		}
		f.running = false
		f.shutdowns++
		reply("UPID:n:d:2:3:qmshutdown:101:u:")
	case p == "/nodes/n/qemu/101/agent/ping":
		if f.fault == "wait" {
			w.WriteHeader(500)
			return
		}
		reply(nil)
	case p == "/nodes/n/qemu/101/agent/exec":
		m, err := f.h.Migration(r.Context(), f.id)
		args := r.Form["command"]
		if err != nil || len(args) != 3 || args[0] != "/usr/local/bin/pc-migrate" || args[1] != m.Repair.Status || m.Repair.PID != 0 || m.State != "repairing" || m.VM.Task.Result != "ok" || m.VM.Task.Action != "tool-start" || !f.running || f.cfg.Str("smbios1") != "uuid="+m.VM.UUID || f.cfg.Str("net0") != "" {
			f.t.Errorf("exec without intent or isolation: %v, %+v", args, m)
			w.WriteHeader(500)
			return
		}
		f.command, f.consumed = args[1], false
		var got, want map[string]any
		input := map[string]any{"version": 1, "disks": len(m.Disks)}
		if m.Customer != nil && len(f.uploads) != len(m.Disks) {
			f.t.Error("discarded source files before repair")
		}
		if f.command == "inspect" {
			f.inspections++
		} else {
			f.repairs++
			if m.Repair.Inspection == nil || m.Repair.Inspection.OS != "linux" || m.Repair.Network.MAC == "" {
				f.t.Error("missing inspection or network")
			}
			input["os"], input["network"] = "linux", m.Repair.Network
			if f.fault == "cancel" {
				if _, err := f.h.MigrationAction(r.Context(), m.ID, m.Revision, false); err != nil {
					f.t.Error(err)
				}
			}
			if f.fault == "lost pid" {
				w.WriteHeader(502)
				return
			}
		}
		b, _ := json.Marshal(input)
		if json.Unmarshal(b, &want) != nil || json.Unmarshal([]byte(args[2]), &got) != nil || !reflect.DeepEqual(want, got) {
			f.t.Errorf("bad CD input %s; want %s", args[2], b)
		}
		reply(map[string]int{"pid": 42})
	case p == "/nodes/n/qemu/101/agent/exec-status":
		m, err := f.h.Migration(r.Context(), f.id)
		if err != nil || m.Repair.PID != 42 || r.Form.Get("pid") != "42" || f.command != m.Repair.Status {
			f.t.Error("poll without the saved PID")
		}
		if f.consumed {
			w.WriteHeader(500)
			return
		}
		out, exit := inspectOK, 0
		if f.command == "repair" {
			out = repairOK
			switch f.fault {
			case "dirty":
				out, exit = `{"version":1,"error":"dirty"}`, 3
			case "oversize":
				out += strings.Repeat(" ", 65536)
			case "malformed":
				out = `{`
			case "working":
				reply(map[string]int{"exited": 0})
				return
			}
		} else if f.fault == "windows" || f.fault == "unknown" {
			out = strings.Replace(out, "linux", f.fault, 1)
		}
		f.consumed = true
		reply(map[string]any{"exited": 1, "exitcode": exit, "out-data": out, "out-truncated": f.fault == "truncated", "err-data": "ignored"})
	case p == "/nodes/n/tasks":
		reply([]any{})
	case strings.HasPrefix(p, "/nodes/n/tasks/") && r.Method == "DELETE":
		m := intent("copy")
		if !m.VM.Task.Stopping || !strings.HasSuffix(p, string(m.VM.Task.UPID)) {
			f.t.Error("wrong stop")
		}
		f.stops++
		f.hold = false
		reply(nil)
	case strings.HasPrefix(p, "/nodes/n/tasks/") && strings.HasSuffix(p, "/status"):
		if strings.HasPrefix(f.fault, "hold-") {
			m, err := f.h.Migration(r.Context(), f.id)
			if err != nil || m.VM.Task.UPID == "" || !strings.HasSuffix(p, string(m.VM.Task.UPID)+"/status") {
				f.t.Error("poll without task receipt")
			}
			if "hold-"+m.VM.Task.Action == f.fault {
				reply(pve.TaskStatus{Status: "running"})
				return
			}
		}
		if f.fault == "failed start" && f.starts != 0 && strings.Contains(p, ":qmstart:") {
			reply(pve.TaskStatus{Status: "stopped", ExitStatus: "failed"})
			return
		}
		if strings.Contains(p, ":qmconfig:") && !strings.Contains(p, "UPID:n:a:") {
			if f.copyStatus == "unavailable" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if f.copyStatus != "" {
				reply(pve.TaskStatus{Status: f.copyStatus})
				return
			}
			if f.hold {
				reply(pve.TaskStatus{Status: "running"})
				return
			}
			if f.stops > 0 {
				reply(pve.TaskStatus{Status: "stopped", ExitStatus: "aborted"})
				return
			}
		}
		reply(pve.TaskStatus{Status: "stopped", ExitStatus: "OK"})
	case p == "/nodes/n/qemu/101" && r.Method == "DELETE" && f.moves == 1:
		m, err := f.h.Migration(r.Context(), f.id)
		if err != nil || !m.VM.HandedOver || f.running {
			f.t.Error("tenant delete before durable handover", m, err)
		}
		f.cfg = nil
		f.deletes++
		reply("UPID:n:1:2:3:qmdestroy:101:u:")
	case p == "/nodes/n/qemu/101" && r.Method == "DELETE":
		m := intent("remove")
		if f.running || f.cfg == nil || f.cfg.Str("smbios1") != "uuid="+m.VM.UUID || r.Form.Has("destroy-unreferenced-disks") || f.hold {
			f.t.Error("unsafe removal")
		}
		f.cfg = nil
		f.deletes++
		reply("UPID:n:1:2:3:qmdestroy:101:u:")
	default:
		f.t.Errorf("unexpected %s %s", r.Method, p)
		w.WriteHeader(404)
	}
}

func TestMigrationJob(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p": 1})
	if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}}, nil); err != nil {
		t.Fatal(err)
	}
	var f *migrationFake
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.ServeHTTP(w, r) }))
	defer ts.Close()
	newHandler := func(t *testing.T) *Handler {
		h := serverJobHandler(ctx, t, db, jobs, ts.URL)
		ps, _ := h.pveFor(nil)
		ps.FirewallLock = lock.New(db).HoldWork
		h.SetSDNLock(lock.New(db))
		h.SetPVEFlavors(pveflavor.New(db))
		h.publicIPs.shown = h.shownAddresses
		return h
	}
	req := MigrationRequest{ServiceID: "svc", ProjectID: "p", Node: "n", Storage: "data", Disks: []string{"files:import/a.raw"}}
	sql := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sql(t, `CREATE TABLE stop_after (revision int);
	CREATE FUNCTION stop_migration() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	IF EXISTS (SELECT 1 FROM stop_after WHERE revision=(OLD.doc->>'revision')::int) THEN RAISE EXCEPTION 'portal stopped'; END IF; RETURN NEW; END $$;`)
	var m *Migration
	var h *Handler
	start := func(t *testing.T, request MigrationRequest) {
		t.Helper()
		h = newHandler(t)
		sql(t, `TRUNCATE "pveMigration", durable_job, stop_after`)
		f = &migrationFake{t: t, h: h, avail: 50 << 30, virtual: 4 << 30, storeType: "dir", ctime: 1}
		var err error
		m, err = h.CreateMigration(ctx, request)
		if err != nil || m.State != "checking" || m.Revision != 1 {
			t.Fatalf("create: %+v %v", m, err)
		}
		f.id = m.ID
	}
	h = newHandler(t)
	sql(t, `CREATE TRIGGER stop_migration BEFORE UPDATE ON "pveMigration" FOR EACH ROW EXECUTE FUNCTION stop_migration()`)
	load := func(t *testing.T) {
		t.Helper()
		var err error
		m, err = h.Migration(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	step := func(t *testing.T) error {
		t.Helper()
		sql(t, `UPDATE durable_job SET next_at=now(),lease_until=now()-interval '1 second' WHERE id=$1 AND state IN ('pending','running')`, m.JobID)
		j, err := jobs.ClaimKinds(ctx, migrationLease, []string{durablejobs.Migration, durablejobs.ServerImport})
		if err != nil || j == nil || j.ID != m.JobID {
			t.Fatalf("claim %s: %+v %v", m.State, j, err)
		}
		err = h.runMigration(ctx, j)
		load(t)
		return err
	}
	advance := func(t *testing.T, state string) {
		t.Helper()
		for range 20 {
			if m.State == state {
				return
			}
			if m.State == "ready" || m.State == "cancelled" || m.State == "attention" || m.State == "live" {
				break
			}
			if err := step(t); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatalf("want %s, got %+v", state, m)
	}
	action := func(t *testing.T, retry bool) {
		t.Helper()
		var err error
		m, err = h.MigrationAction(ctx, m.ID, m.Revision, retry)
		if err != nil || m.State != "cancelling" {
			t.Fatalf("action: %+v %v", m, err)
		}
	}
	// The time in which a lost request could still start its task is over.
	age := func(t *testing.T) {
		t.Helper()
		m.UpdatedAt = time.Now().UTC().Add(-time.Hour)
		if _, err := h.migrations.Replace(ctx, m.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	expectHTTP := func(t *testing.T, err error, status int) {
		t.Helper()
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != status {
			t.Fatalf("want %d, got %v", status, err)
		}
	}
	t.Run("open in a restored dump", func(t *testing.T) {
		start(t, req)
		advance(t, "copying")
		copies := f.copies
		stopRestoredCreates(t, db)
		if err := step(t); err != nil || m.State != "cancelled" || f.copies != copies || f.deletes != 0 {
			t.Fatalf("%v, %+v, %d copies, %d deletes", err, m, f.copies, f.deletes)
		}
		if j, err := jobs.ClaimKinds(ctx, migrationLease, []string{durablejobs.Migration}); err != nil || j != nil {
			t.Fatalf("the job is still open: %+v %v", j, err)
		}
	})
	t.Run("files, quota, revision and explicit removal", func(t *testing.T) {
		r := req
		r.Disks = []string{"files:import/a.raw", "files:import/a.qcow2", "files:import/a.vmdk"}
		start(t, r)
		if _, err := h.CreateMigration(ctx, req); err == nil {
			t.Fatal("pending server not counted")
		} else {
			expectHTTP(t, err, 409)
		}
		if _, err := h.Migration(ctx, "missing"); err == nil {
			t.Fatal("unknown id accepted")
		} else {
			expectHTTP(t, err, 404)
		}
		if rows, err := h.Migrations(ctx); err != nil || len(rows) != 1 || rows[0].ID != m.ID {
			t.Fatal(rows, err)
		}
		if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held.Servers != 1 || held.DiskGb != 12 {
			t.Fatal(held, err)
		}
		if NewDeletionJob(h.svc.repo, nil, nil).deleteProject(ctx, &Project{ID: "p", Status: StatusDeleteInProgress}) {
			t.Fatal("sweep deleted a project with an open migration")
		}
		expectHTTP(t, h.svc.CanScheduleDeletion(ctx, "p"), 409)
		_, err := h.svc.DeleteNow(ctx, "p")
		expectHTTP(t, err, 409)
		p, err := h.svc.GetProjectByID(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.svc.ScheduleDeletion(ctx, p, false)
		expectHTTP(t, err, 409)
		advance(t, "copying")
		_, err = h.MigrationAction(ctx, m.ID, 1, false)
		expectHTTP(t, err, 409)
		advance(t, "ready")
		if m.Repair.Status != "skipped" || !m.WasReady || len(m.VM.Disks) != 3 || f.copies != 3 || m.diskGiB() != 12 {
			t.Fatal(m)
		}
		for _, d := range m.Disks {
			if d.Bytes != 4<<30 || d.UPID == "" || d.Result != "ok" || m.VM.Disks[d.Slot] == "" {
				t.Fatal(d)
			}
		}
		_, err = h.MigrationAction(ctx, m.ID, m.Revision, true)
		expectHTTP(t, err, 409)
		action(t, false)
		advance(t, "cancelled")
		if err := h.svc.CanScheduleDeletion(ctx, "p"); err != nil {
			t.Fatal(err)
		}
		if f.deletes != 1 {
			t.Fatal(f.deletes)
		}
		if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held.Servers != 0 || held.DiskGb != 0 {
			t.Fatal(held, err)
		}
	})
	const expireNewerPayload = `UPDATE durable_job SET payload='{"version":2}', created_at=clock_timestamp()-interval '24 hours' WHERE id=$1`
	t.Run("operator can cancel after newer payload timeout", func(t *testing.T) {
		start(t, req)
		sql(t, expireNewerPayload, m.JobID)
		advance(t, "attention")
		action(t, false)
		advance(t, "cancelled")
	})
	t.Run("file imports only and bounded virtual size", func(t *testing.T) {
		start(t, req)
		f.storeType = "esxi"
		_, err := h.CreateMigration(ctx, req)
		expectHTTP(t, err, 400)
		f.storeType = "dir"
		f.virtual = (pve.MaxImportDiskGiB << 30) + 1
		_, err = h.CreateMigration(ctx, req)
		expectHTTP(t, err, 400)
		f.virtual = 5 << 30
		advance(t, "attention")
		if f.copies != 0 || m.Reason != errMigrationSource.Error() {
			t.Fatal(m)
		}
	})
	t.Run("recheck space before the next disk", func(t *testing.T) {
		r := req
		r.Disks = []string{"files:import/a.raw", "files:import/a.vmdk"}
		start(t, r)
		advance(t, "copying")
		if err := step(t); err != nil {
			t.Fatal(err)
		}
		if f.copies != 1 || m.Disks[0].Result != "ok" {
			t.Fatal(m)
		}
		f.avail = 18 << 30
		advance(t, "attention")
		if f.copies != 1 || !strings.Contains(m.Reason, "space") {
			t.Fatal(m)
		}
		m.Disks[0].CopiedAt = time.Now().Add(-2 * time.Minute)
		if _, err := h.migrations.Replace(ctx, m.ID, m); err != nil {
			t.Fatal(err)
		}
		if held, busy, err := h.migrationPending(ctx, m, migrationPoolID, "data", "n"); err != nil || busy || held != 0 {
			t.Fatal(held, busy, err)
		}
	})
	disable := func(t *testing.T) {
		if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"status": "DISABLED"}, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"status": "PUBLIC"}, nil) })
	}
	t.Run("disabled provider allows cleanup but not a new copy", func(t *testing.T) {
		start(t, req)
		advance(t, "ready")
		disable(t)
		rows, err := h.Migrations(ctx)
		if err != nil || len(rows) != 1 || !rows[0].ProviderDisabled || rows[0].ProjectInactive || rows[0].State != "ready" || rows[0].Revision != m.Revision {
			t.Fatalf("disabled provider: %+v, %v", rows, err)
		}
		action(t, false)
		advance(t, "cancelled")
		if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held.Servers != 0 || held.DiskGb != 0 || f.deletes != 1 {
			t.Fatal(held, err, f.deletes)
		}
	})
	t.Run("disabled provider cannot recreate on retry", func(t *testing.T) {
		start(t, req)
		f.avail = 0
		advance(t, "attention")
		disable(t)
		action(t, true)
		advance(t, "attention")
		if f.creates != 1 || f.deletes != 1 || m.VM.VMID != 0 {
			t.Fatal(m, f.creates, f.deletes)
		}
	})
	t.Run("disabled provider does not create a VM", func(t *testing.T) {
		start(t, req)
		disable(t)
		_, err := h.CreateMigration(ctx, req)
		expectHTTP(t, err, 400)
		advance(t, "attention")
		if f.creates != 0 {
			t.Fatal("created a VM")
		}
	})
	t.Run("pool failure before create releases quota on cancel", func(t *testing.T) {
		start(t, req)
		f.failPool = true
		for range 3 {
			if err := step(t); err != nil || m.State != "checking" {
				t.Fatal(m, err)
			}
		}
		f.failPool = false
		if m.VM.Task.Result != "not-sent" || m.Reason != migrationSilent || f.creates != 0 {
			t.Fatal(m, f.creates)
		}
		action(t, false)
		advance(t, "cancelled")
		if f.deletes != 0 || f.copies != 0 || h.svc.CanScheduleDeletion(ctx, "p") != nil {
			t.Fatal(m)
		}
	})
	t.Run("a create that was not sent goes on after an outage", func(t *testing.T) {
		start(t, req)
		f.failPool = true
		for range 2 {
			if err := step(t); err != nil {
				t.Fatal(err)
			}
		}
		f.failPool = false
		advance(t, "ready")
		if m.Reason != "" || f.creates != 1 || f.copies != 1 {
			t.Fatal(m, f.creates, f.copies)
		}
	})
	t.Run("a copy outlives unanswered reads", func(t *testing.T) {
		start(t, req)
		f.hold = true
		advance(t, "copying")
		for _, status := range []string{"", "unavailable", "unavailable", ""} {
			f.copyStatus = status
			if err := step(t); err != nil {
				t.Fatal(err)
			}
			if silent := status != ""; m.State != "copying" || !m.unresolved() || (m.Reason == migrationSilent) != silent {
				t.Fatalf("status %q: %+v", status, m)
			}
		}
		// The task ended during the next outage, in which the VM cannot be read.
		f.hold, f.cfg["virtio0"], f.stagingDown = false, "data:vm-101-disk-0,size=4G", true
		if err := step(t); err != nil || m.State != "copying" || m.Reason != migrationSilent {
			t.Fatal(m, err)
		}
		f.stagingDown = false
		advance(t, "ready")
		if f.copies != 1 || f.deletes != 0 || m.Reason != "" {
			t.Fatal(m, f.copies, f.deletes)
		}
	})
	t.Run("cancel waits for an answer", func(t *testing.T) {
		start(t, req)
		f.hold = true
		advance(t, "copying")
		if err := step(t); err != nil {
			t.Fatal(err)
		}
		action(t, false)
		f.copyStatus = "unavailable"
		for range 2 {
			if err := step(t); err != nil || m.State != "cancelling" || m.Reason != migrationSilent || f.stops != 0 {
				t.Fatal(m, err)
			}
		}
		f.copyStatus = ""
		advance(t, "cancelled")
		if f.stops != 1 || f.deletes != 1 {
			t.Fatal(f.stops, f.deletes)
		}
	})
	t.Run("power changes during space check", func(t *testing.T) {
		start(t, req)
		f.startOnSpace = true
		advance(t, "attention")
		if f.copies != 0 || m.VM.Task.Result != "not-sent" || m.Disks[0].Result != "not-sent" {
			t.Fatal(m, f.copies)
		}
	})
	t.Run("cancel before the first dispatch", func(t *testing.T) {
		start(t, req)
		action(t, false)
		advance(t, "cancelled")
		if f.creates != 0 || f.copies != 0 || f.deletes != 0 {
			t.Fatal("changed Proxmox")
		}
	})
	t.Run("cancel during create only settles and removes the empty VM", func(t *testing.T) {
		start(t, req)
		f.cancelOnCreate = true
		advance(t, "cancelling")
		disable(t)
		advance(t, "cancelled")
		if f.creates != 1 || f.tags != 0 || f.copies != 0 || f.deletes != 1 {
			t.Fatal(f.creates, f.tags, f.copies, f.deletes)
		}
	})
	t.Run("running copy survives a new acquisition", func(t *testing.T) {
		start(t, req)
		f.hold = true
		advance(t, "copying")
		for range 2 {
			if err := step(t); err != nil {
				t.Fatal(err)
			}
		}
		if m.State != "copying" || f.copies != 1 || m.VM.Task.UPID == "" {
			t.Fatal(m)
		}
		action(t, false)
		advance(t, "cancelled")
		if f.copies != 1 || f.stops != 1 || f.deletes != 1 {
			t.Fatal(f.copies, f.stops, f.deletes)
		}
	})
	t.Run("cancel while copy is being submitted", func(t *testing.T) {
		start(t, req)
		f.cancelOnCopy = true
		f.hold = true
		advance(t, "cancelling")
		if m.VM.Task.UPID == "" || m.Disks[0].UPID == "" {
			t.Fatal("lost the receipt on cancel")
		}
		advance(t, "cancelled")
		if f.stops != 1 || f.copies != 1 || f.deletes != 1 {
			t.Fatalf("stop %d copy %d delete %d", f.stops, f.copies, f.deletes)
		}
	})
	t.Run("store full, retry from a clean VM", func(t *testing.T) {
		r := req
		r.Disks = []string{"files:import/a.raw", "files:import/a.vmdk"}
		start(t, r)
		f.avail = 18 << 30
		advance(t, "attention")
		if f.copies != 0 || m.VM.Task.Result != "not-sent" || !strings.Contains(m.Reason, "space") {
			t.Fatal(m)
		}
		f.avail = 50 << 30
		action(t, true)
		advance(t, "ready")
		if f.creates != 2 || f.copies != 2 || f.deletes != 1 {
			t.Fatal(f.creates, f.copies, f.deletes)
		}
	})
	t.Run("foreign VM stays after cancel and expiry", func(t *testing.T) {
		start(t, req)
		advance(t, "ready")
		f.cfg["smbios1"] = "uuid=foreign"
		action(t, false)
		advance(t, "attention")
		if err := h.expireMigrations(ctx, m.UpdatedAt.Add(30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		load(t)
		if f.deletes != 0 || m.State != "attention" || !m.WasReady {
			t.Fatal(m)
		}
	})
	t.Run("changed source, seven days in attention", func(t *testing.T) {
		start(t, req)
		f.change = true
		advance(t, "attention")
		if m.Disks[0].Result != "ok" || m.Reason != errMigrationSource.Error() {
			t.Fatal(m)
		}
		for i, state := range []string{"attention", "cancelling"} {
			if err := h.expireMigrations(ctx, m.UpdatedAt.Add(7*24*time.Hour+time.Duration(i*2-1)*time.Second)); err != nil {
				t.Fatal(err)
			}
			load(t)
			if m.State != state {
				t.Fatal(m)
			}
		}
		advance(t, "cancelled")
	})
	t.Run("expiry rechecks a saved copy task", func(t *testing.T) {
		start(t, req)
		f.copyStatus = "stopped" // without an exit status
		advance(t, "attention")
		if !m.unresolved() || m.VM.Task.UPID == "" {
			t.Fatal(m)
		}
		disable(t)
		expired, revision := m.UpdatedAt.Add(8*24*time.Hour), m.Revision
		for _, status := range []string{"unavailable", "running", "stopped", ""} {
			f.copyStatus = status // only the default reply includes an exit status
			if err := h.expireMigrations(ctx, expired); err != nil {
				t.Fatal(err)
			}
			load(t)
			if status != "" && (m.State != "attention" || m.Revision != revision) {
				t.Fatalf("changed on %s without a result: %+v", status, m)
			}
		}
		advance(t, "cancelled")
		if f.copies != 1 || f.stops != 0 || f.deletes != 1 || m.Disks[0].Result != "ok" {
			t.Fatal(m, f.copies, f.stops, f.deletes)
		}
		if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held.Servers != 0 || held.DiskGb != 0 {
			t.Fatal(held, err)
		}
	})
	lose := func(t *testing.T) {
		t.Helper()
		start(t, req)
		f.lost = true
		advance(t, "copying")
		for range 3 {
			if err := step(t); err != nil || m.State != "copying" || !m.VM.Task.Lost() || f.copies != 1 {
				t.Fatal("lost reply not waited for", m, err)
			}
		}
	}
	busy := func(t *testing.T) bool {
		t.Helper()
		_, busy, err := h.migrationPending(ctx, &Migration{ID: "other"}, migrationPoolID, "data", "n")
		if err != nil {
			t.Fatal(err)
		}
		return busy
	}
	t.Run("lost copy reply, disk copied", func(t *testing.T) {
		lose(t)
		if !busy(t) {
			t.Fatal("another copy may start beside a lost one")
		}
		age(t)
		advance(t, "attention")
		if m.VM.Task.Result != "failed" || m.VM.Disks["virtio0"] == "" || f.copies != 1 || f.deletes != 0 || busy(t) {
			t.Fatal(m)
		}
		action(t, false)
		advance(t, "cancelled")
		if f.deletes != 1 {
			t.Fatal(f.deletes)
		}
	})
	t.Run("lost copy reply, then an outage", func(t *testing.T) {
		lose(t)
		age(t)
		sent := m.UpdatedAt
		f.silent = map[string]int{"GET /nodes/n/tasks": 3}
		for range 3 {
			if err := step(t); err != nil || m.State != "copying" || m.Reason != migrationSilent || m.UpdatedAt.Sub(sent).Abs() > time.Second {
				t.Fatal("the wait started again or its reason went away", m, err)
			}
		}
		advance(t, "attention")
		if m.VM.Task.Result != "failed" {
			t.Fatal(m)
		}
	})
	t.Run("lost copy request, never started", func(t *testing.T) {
		start(t, req)
		f.lost, f.hold = true, true
		advance(t, "copying")
		if err := step(t); err != nil {
			t.Fatal(err)
		}
		f.lost, f.hold = false, false
		age(t)
		advance(t, "ready")
		if f.copies != 2 {
			t.Fatal(f.copies)
		}
	})
	t.Run("stuck copy from an older version", func(t *testing.T) {
		lose(t)
		delete(f.cfg, "virtio0")
		f.leftover = "data:vm-101-disk-7"
		m.State = "attention"
		age(t)
		if err := h.expireMigrations(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		load(t)
		if !m.VM.Task.Lost() || !busy(t) {
			t.Fatal("settled around an unknown volume", m)
		}
		// Cancel makes the same checks, and names the volume.
		action(t, false)
		age(t)
		advance(t, "attention")
		if !strings.Contains(m.Reason, "pvesm free data:vm-101-disk-7") || f.deletes != 0 {
			t.Fatal(m)
		}
		f.leftover = ""
		age(t)
		if err := h.expireMigrations(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		load(t)
		if m.State != "attention" || m.VM.Task.Result != "not-sent" || busy(t) || f.deletes != 0 {
			t.Fatal(m)
		}
		action(t, true)
		f.lost = false
		advance(t, "ready")
	})
	for _, tc := range []struct {
		name   string
		shared int
		state  string
	}{
		{"node-local stores have separate capacity", 0, "ready"},
		{"shared stores count pending bytes across nodes", 1, "attention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start(t, req)
			advance(t, "copying")
			other := *m
			other.ID, other.Node, other.VM.Node = "other", "n2", "n2"
			if _, err := h.migrations.InsertOne(ctx, other); err != nil {
				t.Fatal(err)
			}
			f.shared, f.avail = tc.shared, 18<<30
			advance(t, tc.state)
			if tc.shared == 1 && (f.copies != 0 || !strings.Contains(m.Reason, "space")) {
				t.Fatal(m)
			}
		})
	}
	t.Run("other jobs on the same cluster hold the store", func(t *testing.T) {
		start(t, req)
		advance(t, "copying")
		other := *m
		other.ID = "other"
		other.ServiceID = "alias"
		if _, err := h.migrations.InsertOne(ctx, other); err != nil {
			t.Fatal(err)
		}
		f.avail = 18 << 30
		advance(t, "attention")
		if f.copies != 0 || !strings.Contains(m.Reason, "space") {
			t.Fatal(m)
		}
		other.VM.Task = pve.StagingTask{Action: "copy", Copy: other.Disks[0].StagingCopy}
		if _, err := h.migrations.Replace(ctx, other.ID, other); err != nil {
			t.Fatal(err)
		}
		if _, busy, err := h.migrationPending(ctx, m, migrationPoolID, "data", "n"); err != nil || !busy {
			t.Fatal(busy, err)
		}
	})
	// Fail the *next* write, lose the process, then re-claim with a fresh
	// handler. The four intent-only checkpoints cannot prove a dispatch.
	for n := 1; n <= 16; n++ {
		t.Run(fmt.Sprintf("stop after revision %d", n), func(t *testing.T) {
			start(t, req)
			sql(t, `INSERT INTO stop_after VALUES ($1)`, n)
			for range 10 {
				if m.State == "ready" {
					if n == 12 {
						break
					}
					action(t, false)
				}
				if err := step(t); err != nil {
					if !strings.Contains(err.Error(), "portal stopped") {
						t.Fatal(err)
					}
					break
				}
			}
			if m.Revision != int64(n) {
				t.Fatalf("missed checkpoint %d: %+v", n, m)
			}
			sql(t, `TRUNCATE stop_after`)
			h = newHandler(t)
			f.h = h
			if lost := n == 2 || n == 4 || n == 8 || n == 14; m.VM.Task.Lost() != lost {
				t.Fatal(m.VM.Task)
			} else if lost {
				// The request may still be on its way. Nothing is sent again yet.
				writes := f.creates + f.tags + f.copies + f.deletes
				if err := step(t); err != nil || !m.VM.Task.Lost() || writes != f.creates+f.tags+f.copies+f.deletes {
					t.Fatal(m, err)
				}
				age(t)
			}
			if n <= 12 {
				want := "ready"
				if n == 8 { // copied, but without the task's own result
					want = "attention"
				}
				advance(t, want)
				action(t, false)
			}
			advance(t, "cancelled")
			if f.creates != 1 || f.tags != 1 || f.copies != 1 || f.deletes != 1 {
				t.Fatalf("create %d tag %d copy %d delete %d", f.creates, f.tags, f.copies, f.deletes)
			}
		})
	}

	if err := h.pveFlavors.Save(ctx, &pveflavor.Flavor{Slug: "small", VCPUs: 2, RAMMb: 2048, DiskGb: 4, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", ExternalID: "private", Type: cloud.TypeNetwork, Data: pve.NetworkData("private", "test", "z", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := h.publicIPs.col.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	ready := func(t *testing.T) GoLiveRequest {
		t.Helper()
		sql(t, `TRUNCATE "pvePublicIp"; DELETE FROM "cloudResource" WHERE doc->>'type' != 'NETWORK'`)
		start(t, req)
		advance(t, "copying")
		want := "copy"
		if m.Repair.ISO != "" {
			advance(t, "repairing")
			want = "tool-remove"
		}
		advance(t, "ready")
		if m.VM.Task.Action != want || m.VM.Task.Result != "ok" {
			t.Fatal(m.VM.Task)
		}
		return GoLiveRequest{ID: m.ID, Revision: m.Revision, ProjectID: "p", Name: "demo", FlavorID: "small", NetworkID: "private"}
	}
	reg := map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(metrics.NewRepo(db)), cloud.TypeVolume: billingresource.NewVolumeProvider()}
	bills := func(t *testing.T, count int) {
		t.Helper()
		rows, err := billingresource.GetBillingResources(ctx, h.cloud, reg, "p", "svc", billingapi.BillingContext{})
		if err != nil || len(rows) != count {
			t.Fatalf("bills: %+v %v, want %d", rows, err, count)
		}
		for _, b := range rows {
			row, err := h.cloud.FindByID(ctx, b.ResourceID)
			if err != nil || row == nil || row.CreatedAt == nil || b.CreatedAt == nil || b.NotEligibleForBilling {
				t.Fatalf("unexpected bill: %+v %+v %v", row, b, err)
			}
			want := *row.CreatedAt // an unrelated server keeps its own clock
			if row.ID == m.ServerID || row.Type == cloud.TypeVolume {
				want = m.UpdatedAt
			}
			if !b.CreatedAt.Equal(want) {
				t.Errorf("%s bill starts at %v, want %v", b.ResourceType, b.CreatedAt, want)
			}
		}
	}
	// Simulate three hours in staging. Rate the first hour after confirmation
	// through the real meter, with a cycle that also covers the wait.
	billAfterDelay := func(t *testing.T) {
		t.Helper()
		created := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
		old := pgdoc.M{"createdAt": created, "info": cloud.Info{CreatedAt: &created}}
		if n, err := db.C("cloudResource").SetFields(ctx, pgdoc.M{"pendingMigration": m.ID}, old, nil); err != nil || int(n) != 1+len(m.Disks) {
			t.Fatal(n, err)
		}
		advance(t, "live")
		rows, err := billingresource.GetBillingResources(ctx, h.cloud, reg, "p", "svc", billingapi.BillingContext{})
		if err != nil || len(rows) != 1+len(m.Disks) {
			t.Fatal(rows, err)
		}
		bill := &pricing.Bill{BillingCycle: &pricing.BillBillingCycle{StartDate: &created}}
		cutoff := m.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
		rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitHour, CycleTimestamp: cutoff}
		rate := []pricing.PricePlanRuleResult{{Amounts: []pricing.PricePlanRuleResultAmount{{NetAmount: decimal.NewFromInt(1)}}}}
		for _, b := range rows {
			row, err := h.cloud.FindByID(ctx, b.ResourceID)
			if err != nil || row == nil || row.CreatedAt == nil || !row.CreatedAt.Equal(created) ||
				row.Info == nil || row.Info.CreatedAt == nil || !row.Info.CreatedAt.Equal(created) {
				t.Fatal("changed creation time", row, err)
			}
			pricing.SaveChargingToBill(rc, pricing.BillingContext{}, bill, pricing.FromAPIResource(b), rate, cutoff)
		}
		if len(bill.Items) != len(rows) {
			t.Fatalf("got %d bill items for %d resources", len(bill.Items), len(rows))
		}
		for _, item := range bill.Items {
			if hours := *item.TimeUnits.Hour; hours != 1 {
				t.Errorf("%s billed %d hours, want 1", item.ResourceType, hours)
			}
		}
	}
	goLive := func(t *testing.T, q GoLiveRequest) {
		t.Helper()
		var err error
		m, err = h.GoLiveMigration(ctx, q)
		if err != nil || m.State != "going-live" || m.Address == nil {
			t.Fatalf("go live: %+v %v", m, err)
		}
		expectHTTP(t, h.checkMigrationNetwork(ctx, "svc", "private"), 409)
		_, cancelErr := h.MigrationAction(ctx, m.ID, m.Revision, false)
		expectHTTP(t, cancelErr, 409)
		disk := 4 * len(m.Disks)
		if m.Firmware == "uefi" {
			disk++
		}
		if u, err := h.pveQuotaUsage(ctx, "p", "svc"); err != nil || u.Servers != 1 || u.VCPUs != 2 || u.RAMMb != 2048 || u.DiskGb != disk {
			t.Fatal(u, err)
		}
		bills(t, 0)
	}
	live := func(t *testing.T, starts int) {
		t.Helper()
		advance(t, "live")
		if !m.VM.HandedOver || f.starts != starts || f.moves != 1 || f.configs != 1 || f.deletes != 0 || pve.HasTag(f.cfg.Str("tags"), m.VM.Tag) {
			t.Fatalf("starts=%d moves=%d configs=%d deletes=%d: %+v", f.starts, f.moves, f.configs, f.deletes, m)
		}
		if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 1 || rows[0].IP != m.Address.IP {
			t.Fatal(rows, err)
		}
		if u, err := h.pveQuotaUsage(ctx, "p", "svc"); err != nil || u.Servers != 1 || u.VCPUs != 2 || u.RAMMb != 2048 || u.DiskGb != 4*len(m.Disks) {
			t.Fatal(u, err)
		}
		if err := h.svc.CanScheduleDeletion(ctx, "p"); err != nil {
			t.Fatal(err)
		}
		if err := h.checkMigrationNetwork(ctx, "svc", "private"); err != nil {
			t.Fatal(err)
		}
		_, err := h.MigrationAction(ctx, m.ID, m.Revision, false)
		expectHTTP(t, err, 409)
		bills(t, 1+len(m.Disks))
	}
	t.Run("go live holds the network and all disks", func(t *testing.T) {
		r := req
		r.Disks = []string{"files:import/a.raw", "files:import/a.vmdk"}
		sql(t, `TRUNCATE "pvePublicIp"; DELETE FROM "cloudResource" WHERE doc->>'type' != 'NETWORK'`)
		start(t, r)
		advance(t, "ready")
		goLive(t, GoLiveRequest{ID: m.ID, Revision: m.Revision, ProjectID: "p", Name: "demo", FlavorID: "small", NetworkID: "private"})
		ps, _ := h.pveFor(nil)
		ps.ApplyGuardOff = true
		es, _ := h.esSvc.Get(ctx, "svc")
		cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", "private")
		if err != nil || cr == nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		if h.pveDeleteNetwork(ctx, w, es, &Project{ID: "p"}, cr) || w.Code != 409 {
			t.Fatal(w.Code, w.Body.String())
		}
		w = httptest.NewRecorder()
		if !h.pveSubnetAction(t.Context(), w, httptest.NewRequest("POST", "/", nil), nil, &Project{ID: "p"}, es, cr, "REMOVE_SUBNET", map[string]any{"cidr": "192.0.2.0/24"}) || w.Code != 409 {
			t.Fatal(w.Code, w.Body.String())
		}
		live(t, 1)
	})
	t.Run("go live interrupted before the power request", func(t *testing.T) {
		goLive(t, ready(t))
		f.interruptStart = true
		sql(t, `INSERT INTO stop_after VALUES ($1)`, m.Revision+4)
		if err := step(t); err == nil || m.VM.Task.Action != "start" || m.VM.Task.UPID != "" || f.starts != 0 {
			t.Fatal(m, err)
		}
		f.interruptStart = false
		sql(t, `TRUNCATE stop_after`)
		h = newHandler(t)
		f.h = h
		advance(t, "attention")
		if m.Reason == "" || m.ServerID != "" || f.starts != 0 || f.moves != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	t.Run("go live with a network limit", func(t *testing.T) {
		q := ready(t)
		f.rate = ",rate=11.920929"
		ps, _ := h.pveFor(nil)
		ps.NetworkSpeeds = func(context.Context) (pve.SpeedLookup, error) {
			return func(projectID string, _ int, uuid, tags string) *int {
				if projectID != "p" || pve.FlavorOfTags(tags) != q.FlavorID {
					t.Fatalf("unexpected lookup: %s %s", projectID, tags)
				}
				return new(100)
			}, nil
		}
		goLive(t, q)
		live(t, 1)
		if !strings.HasSuffix(m.VM.Hardware["net0"], f.rate) {
			t.Errorf("staged card: %s", m.VM.Hardware["net0"])
		}
	})
	t.Run("go live stopped", func(t *testing.T) {
		q := ready(t)
		off := false
		q.Start = &off
		goLive(t, q)
		live(t, 0)
		if f.running {
			t.Error("unexpected start")
		}
	})
	t.Run("go live lost start and lost move reply", func(t *testing.T) {
		goLive(t, ready(t))
		f.loseStart, f.loseMove = true, true
		live(t, 1)
		if f.running {
			t.Error("undid customer's stop")
		}
	})
	t.Run("go live refused start", func(t *testing.T) {
		for _, cancel := range []bool{false, true} {
			q := ready(t)
			goLive(t, q)
			f.refuseStart = true
			advance(t, "ready")
			if m.Reason == "" || m.ServerID != "" {
				t.Fatal(m)
			}
			bills(t, 0)
			if cancel {
				action(t, false)
				advance(t, "cancelled")
				if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 0 {
					t.Fatal(rows, err)
				}
			} else {
				f.refuseStart = false
				q.Revision = m.Revision
				goLive(t, q)
				live(t, 2)
			}
		}
	})
	for _, key := range []string{
		"GET /cluster/sdn/vnets",
		"GET /cluster/firewall/options",
		"POST /nodes/n/qemu/101/config configure",
		"GET /nodes/n/tasks/UPID:n:b:2:3:qmconfig:101:u:/status",
		"GET /nodes/n/qemu/101/config start", // the start is recorded, not sent
		"POST /nodes/n/qemu/101/status/start",
	} {
		t.Run("go live without an answer to "+key, func(t *testing.T) {
			for _, cancel := range []bool{false, true} {
				q := ready(t)
				goLive(t, q)
				f.silent = map[string]int{key: 1}
				advance(t, "ready")
				if !strings.Contains(m.Reason, "not started") || f.silent[key] != 0 || f.starts != 0 || m.Address == nil {
					t.Fatal(m, f.silent)
				}
				if cancel {
					action(t, false)
					advance(t, "cancelled")
					if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 0 || f.deletes != 1 || f.starts != 0 {
						t.Fatal(rows, err, f.deletes)
					}
					continue
				}
				q.Revision = m.Revision
				goLive(t, q)
				live(t, 1)
			}
		})
	}
	t.Run("go live checks", func(t *testing.T) {
		q := ready(t)
		bad := q
		bad.Revision--
		_, err := h.GoLiveMigration(ctx, bad)
		expectHTTP(t, err, 409)
		bad = q
		bad.ProjectID = "other"
		_, err = h.GoLiveMigration(ctx, bad)
		expectHTTP(t, err, 409)
		bad = q
		bad.FlavorID = "missing"
		_, err = h.GoLiveMigration(ctx, bad)
		expectHTTP(t, err, 400)
		if err := h.pveFlavors.Save(ctx, &pveflavor.Flavor{Slug: "gpu", GPUModel: "card", GPUCount: 1, VCPUs: 2, RAMMb: 2048, Active: true}); err != nil {
			t.Fatal(err)
		}
		bad.FlavorID = "gpu"
		_, err = h.GoLiveMigration(ctx, bad)
		expectHTTP(t, err, 400)
		f.otherVnet = true
		_, err = h.GoLiveMigration(ctx, q)
		expectHTTP(t, err, 400)
		f.otherVnet, f.dhcp = false, true
		_, err = h.GoLiveMigration(ctx, q)
		expectHTTP(t, err, 400)
		f.dhcp = false
		other := *m
		other.ID = "other"
		other.Target = &q
		if _, err := h.migrations.InsertOne(ctx, other); err != nil {
			t.Fatal(err)
		}
		_, err = h.GoLiveMigration(ctx, q)
		expectHTTP(t, err, 409)
		if !strings.Contains(err.Error(), "name") {
			t.Fatal(err)
		}
		if _, err := h.migrations.DeleteByID(ctx, "other"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"quota.vcpus": 1}, nil); err != nil {
			t.Fatal(err)
		}
		_, err = h.GoLiveMigration(ctx, q)
		expectHTTP(t, err, 409)
		if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"quota.vcpus": 2}, nil); err != nil {
			t.Fatal(err)
		}
		if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 0 {
			t.Fatal(rows, err)
		}
		goLive(t, q)
		f.noFirewall = true
		advance(t, "attention")
		if f.starts != 0 || f.configs != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	t.Run("go live versus cancel", func(t *testing.T) {
		for range 20 {
			q := ready(t)
			ch := make(chan error, 2)
			go func() { _, err := h.GoLiveMigration(ctx, q); ch <- err }()
			go func() { _, err := h.MigrationAction(ctx, q.ID, q.Revision, false); ch <- err }()
			a, b := <-ch, <-ch
			if (a == nil) == (b == nil) {
				t.Fatal(a, b)
			}
			expectHTTP(t, errors.Join(a, b), 409)
			load(t)
			if m.State == "going-live" {
				live(t, 1)
			} else {
				advance(t, "cancelled")
				if f.starts != 0 || f.deletes != 1 {
					t.Fatal(m)
				}
				if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 0 {
					t.Fatal(rows, err)
				}
			}
		}
	})
	stopLive := func(t *testing.T, n int64) {
		t.Helper()
		goLive(t, ready(t))
		stop := m.Revision + n
		sql(t, `INSERT INTO stop_after VALUES ($1)`, stop)
		if err := step(t); err == nil || !strings.Contains(err.Error(), "portal stopped") || m.Revision != stop {
			t.Fatalf("missed stop %d: %+v %v", n, m, err)
		}
		sql(t, `TRUNCATE stop_after`)
	}
	t.Run("go live missing project pool", func(t *testing.T) {
		stopLive(t, 7) // rows committed, no move sent
		for _, e := range []pve.APIError{
			{Status: http.StatusGatewayTimeout},
			{Status: http.StatusNotFound},
			{Status: 500, Errors: map[string]string{"poolid": "pool 'pc-other' does not exist"}},
		} {
			f.projectPoolErr = &e
			if err := step(t); err != nil || m.State != "going-live" || m.ServerID == "" || f.starts != 1 || f.puts != 0 {
				t.Fatal("unconfirmed pool read", e, m, err)
			}
			bills(t, 0)
		}
		f.projectPoolErr = &pve.APIError{Status: 500, Errors: map[string]string{"poolid": "pool 'pc-p' does not exist"}}
		if err := step(t); err != nil || m.State != "attention" || m.Reason == "" || m.VM.HandedOver || f.starts != 1 || f.puts != 0 || f.deletes != 0 {
			t.Fatal(m, err, f.starts, f.puts, f.deletes)
		}
		bills(t, 0)
	})
	for _, change := range []string{"pool", "UUID", "hardware"} {
		t.Run("go live handover conflict "+change, func(t *testing.T) {
			goLive(t, ready(t))
			f.moveStatus = http.StatusBadGateway
			f.loseMove = change != "hardware" // hardware must still match while in staging
			if err := step(t); err != nil || m.State != "going-live" || m.ServerID == "" || f.puts != 1 {
				t.Fatal(m, err)
			}
			switch change {
			case "pool":
				f.cfg = nil // neither pool claims the VM
			case "UUID":
				f.cfg["smbios1"] = "uuid=" + migrationPoolID
			case "hardware":
				f.cfg["cores"] = "8"
			}
			if err := step(t); err != nil || m.State != "attention" || m.Reason == "" || m.VM.HandedOver || f.starts != 1 || f.puts != 1 || f.deletes != 0 {
				t.Fatal(m, err, f.starts, f.puts, f.deletes)
			}
			_, err := h.MigrationAction(ctx, m.ID, m.Revision, true)
			expectHTTP(t, err, 409)
			bills(t, 0)
		})
	}
	t.Run("go live tenant deletes after lost move reply", func(t *testing.T) {
		goLive(t, ready(t))
		f.loseMove = true
		if err := step(t); err != nil || f.moves != 1 || m.VM.HandedOver || m.ServerID == "" {
			t.Fatal(m, err)
		}
		proj := &Project{ID: "p"}
		es, _ := h.esSvc.Get(ctx, "svc")
		ps, _ := h.pveFor(es)
		// The normal sampler and an inline volume refresh can win this race too.
		page, err := ps.C.ClusterResources(ctx, "vm")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := providers.Reconcile(ctx, ps.SampledServerProvider("", "p", page, nil), h.cloud, "svc", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		h.pveSyncVolumes(ctx, es, proj)
		bills(t, 0)
		f.cfg["smbios1"] = "uuid=" + migrationPoolID
		if _, err := h.ownedResource(ctx, m.ServerID, proj); err == nil {
			t.Fatal("accepted another generation")
		}
		f.cfg["smbios1"] = "uuid=" + m.VM.UUID
		sql(t, `INSERT INTO stop_after VALUES ($1)`, m.Revision)
		if _, err := h.ownedResource(ctx, m.ServerID, proj); err == nil {
			t.Fatal("allowed delete without a durable receipt")
		}
		bills(t, 0)
		sql(t, `TRUNCATE stop_after`)
		row, err := h.ownedResource(ctx, m.ServerID, proj)
		if err != nil || row == nil {
			t.Fatal(row, err)
		}
		load(t) // the tenant request saved the receipt
		bills(t, 2)
		if err := h.pveDeleteResource(ctx, es, proj, row, true); err != nil {
			t.Fatal(err)
		}
		if err := h.cloud.DeleteAndArchive(ctx, row, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		h = newHandler(t)
		f.h = h
		if err := step(t); err != nil || m.State != "live" || !m.VM.HandedOver || f.deletes != 1 || f.starts != 1 || f.puts != 1 {
			t.Fatal(m, err)
		}
		bills(t, 0)
		archived, err := billingresource.GetArchivedBillingResources(ctx, h.cloud, reg, "p", "svc", m.CreatedAt, billingapi.BillingContext{})
		if err != nil || len(archived) != 2 {
			t.Fatal(archived, err)
		}
		for _, bill := range archived {
			if bill.CreatedAt == nil || !bill.CreatedAt.Equal(m.UpdatedAt) || bill.DeletedAt == nil || !bill.DeletedAt.After(*bill.CreatedAt) || bill.NotEligibleForBilling {
				t.Fatal(bill)
			}
		}
		if ips, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(ips) != 0 {
			t.Fatal(ips, err)
		}
	})
	retryMove := func(t *testing.T) {
		t.Helper()
		before := m
		var err error
		m, err = h.MigrationAction(ctx, m.ID, m.Revision, true)
		if err != nil || m.State != "going-live" || m.HandoverRefused || m.Retry || m.Reason != "" ||
			m.ServerID != before.ServerID || m.VM.UUID != before.VM.UUID || m.JobID == before.JobID {
			t.Fatalf("retry handover: %+v %v", m, err)
		}
		_, err = h.MigrationAction(ctx, m.ID, before.Revision, true)
		expectHTTP(t, err, 409)
	}
	t.Run("go live refused move", func(t *testing.T) {
		goLive(t, ready(t))
		f.moveStatus = http.StatusForbidden
		advance(t, "attention")
		if f.puts != 1 || f.moves != 0 || f.starts != 1 || !f.running || !m.HandoverRefused || m.Reason == "" {
			t.Fatal(f.puts, f.moves, f.starts, m)
		}
		bills(t, 0)
		if u, err := h.pveQuotaUsage(ctx, "p", "svc"); err != nil || u.Servers != 1 || u.DiskGb != 4 {
			t.Fatal(u, err)
		}
		_, err := h.MigrationAction(ctx, m.ID, m.Revision, false)
		expectHTTP(t, err, 409)
		_, err = h.MigrationAction(ctx, m.ID, m.Revision-1, true)
		expectHTTP(t, err, 409)
		f.moveStatus = 0
		retryMove(t)
		billAfterDelay(t)
		live(t, 1)
		if f.puts != 2 || f.copies != 1 {
			t.Fatal(f.puts, f.copies)
		}
	})
	t.Run("go live retry checks the staged identity again", func(t *testing.T) {
		goLive(t, ready(t))
		f.moveStatus = http.StatusForbidden
		advance(t, "attention")
		f.moveStatus = 0
		f.cfg["smbios1"] = "uuid=" + migrationPoolID
		retryMove(t)
		advance(t, "attention")
		_, err := h.MigrationAction(ctx, m.ID, m.Revision, true)
		expectHTTP(t, err, 409)
		if m.HandoverRefused || f.puts != 1 || f.starts != 1 || f.copies != 1 || f.deletes != 0 {
			t.Fatal(f.puts, f.starts, f.copies, f.deletes)
		}
		bills(t, 0)
	})
	t.Run("go live refusal after a prior move landed", func(t *testing.T) {
		goLive(t, ready(t))
		f.loseMove, f.moveStatus = true, http.StatusForbidden
		live(t, 1)
		if f.running || f.puts != 1 {
			t.Fatal("did not honor the confirmed move and customer stop")
		}
	})
	for _, n := range []int64{7, 8} {
		t.Run(fmt.Sprintf("go live disabled at %d", n), func(t *testing.T) {
			stopLive(t, n)
			if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": StatusDisabled}, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.C("project").SetByID(ctx, "p", pgdoc.M{"status": StatusEnabled}, nil) })
			if n == 7 {
				advance(t, "attention")
				if f.puts != 0 || f.starts != 1 {
					t.Fatal(f.puts, f.starts)
				}
				bills(t, 0)
				if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": StatusEnabled}, nil); err != nil {
					t.Fatal(err)
				}
				// An operator upgrading with a refused move has only the old reason.
				legacy := pgdoc.M{"reason": "The VM is still in staging. Check the project and pool permissions"}
				if _, err := h.migrations.SetByID(ctx, m.ID, legacy, []string{"handoverRefused"}); err != nil {
					t.Fatal(err)
				}
				if list, err := h.Migrations(ctx); err != nil || len(list) != 1 || !list[0].HandoverRefused {
					t.Fatal(list, err)
				}
				retryMove(t)
				live(t, 1)
			} else {
				f.running = false // already in the project, power belongs to the suspension walk
				live(t, 1)
				if f.running || f.puts != 1 {
					t.Fatal("repeated a move or start")
				}
			}
		})
	}
	for _, typ := range []string{cloud.TypeServer, cloud.TypeImage} {
		t.Run("go live reused number "+typ, func(t *testing.T) {
			stopLive(t, 6)
			// The previous generation was sampled after admission, but before VMID allocation.
			at, previous := m.CreatedAt.Add(time.Microsecond), migrationPoolID
			if typ == cloud.TypeImage {
				previous = m.VM.UUID // identical UUID still cannot turn an image row into a server
			}
			for _, row := range []cloud.CloudResource{
				{ExternalID: "101", Type: typ, Data: map[string]any{"pveUUID": previous}},
				{ExternalID: "data:vm-101-disk-0", Type: cloud.TypeVolume, Data: map[string]any{"volume": map[string]any{"vmid": 101, "pveUUID": migrationPoolID}}},
			} {
				row.ProjectID, row.ServiceID, row.CreatedAt, row.UpdatedAt = "p", "svc", &at, &at
				if _, err := h.cloud.Insert(ctx, &row); err != nil {
					t.Fatal(err)
				}
			}
			oldPolicy := serverEgress{ID: egressID("svc", "101"), ServiceID: "svc", ProjectID: "p", ServerID: "101", VMUUID: migrationPoolID, At: at, Enforced: true}
			if err := egressStore(db).Upsert(ctx, oldPolicy.ID, &oldPolicy); err != nil {
				t.Fatal(err)
			}
			live(t, 1)
			server, err := h.cloud.FindByID(ctx, m.ServerID)
			if err != nil || server == nil {
				t.Fatal(server, err)
			}
			h.stampServerEgress(ctx, "p", []*cloud.CloudResource{server})
			srv := server.Data["server"].(map[string]any)
			if srv["egressPolicy"] != egressAllow || srv["egressEnforced"] != nil {
				t.Fatal("inherited outbound policy from the old VM", srv)
			}
			archived, err := h.cloud.FindArchivedSince(ctx, "p", "svc", at)
			if err != nil || len(archived) != 2 {
				t.Fatal(archived, err)
			}
			for _, old := range archived {
				row, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", old.ExternalID)
				if err != nil || row == nil || row.ID == old.CloudResourceID || !row.CreatedAt.After(at) {
					t.Fatal(row, old, err)
				}
			}
		})
	}
	t.Run("go live unknown disk generation rolls back all rows", func(t *testing.T) {
		stopLive(t, 6)
		other, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "other", Type: cloud.TypeVolume, ExternalID: "data:vm-101-disk-0", Data: map[string]any{"volume": map[string]any{"vmid": 101, "pveUUID": "invalid"}}})
		if err != nil {
			t.Fatal(err)
		}
		advance(t, "attention")
		if row, err := h.cloud.FindByID(ctx, other.ID); err != nil || row == nil || row.ProjectID != "other" || f.puts != 0 || m.ServerID != "" {
			t.Fatal(row, err, m)
		}
		if row, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", "101"); err != nil || row != nil {
			t.Fatal(row, err)
		}
		bills(t, 0)
	})
	t.Run("go live delayed move keeps project meter healthy", func(t *testing.T) {
		goLive(t, ready(t))
		f.moveStatus = http.StatusOK // accepted but not visible yet
		if err := step(t); err != nil || m.ServerID == "" || m.State != "going-live" || f.moves != 0 {
			t.Fatal(m, err)
		}
		if _, err := h.ownedResource(ctx, m.ServerID, &Project{ID: "p"}); err == nil || f.puts != 1 {
			t.Fatal("tenant advanced the pool move", err, f.puts)
		}
		f.peer = &pve.ClusterResource{VMID: 102, ID: "qemu/102", Type: "qemu", Node: "other", Pool: "pc-p", Name: "peer", Status: "running", MaxCPU: 1, MaxMem: 1024 << 20, MaxDisk: 4 << 30, Tags: pve.TagManaged}
		now := time.Now().UTC()
		peer, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeServer, ExternalID: "102", CreatedAt: &now, UpdatedAt: &now, Data: map[string]any{"pveUUID": migrationPoolID}})
		if err != nil {
			t.Fatal(err)
		}
		ps, _ := h.pveFor(nil)
		page, err := ps.C.ClusterResources(ctx, "vm")
		if err != nil {
			t.Fatal(err)
		}
		f.stagingDown = true
		if err := step(t); err != nil || m.State != "going-live" || f.puts != 1 || f.starts != 1 {
			t.Fatal("a failed config read is not a conflict", m, err)
		}
		sample := ps.SampledServerProvider("", "p", page, map[string]*cloud.CloudResource{"102": peer})
		later := now.Add(time.Hour) // beyond both the vanish grace and the stale-meter window
		st, err := providers.Reconcile(ctx, sample, h.cloud, "svc", later)
		if err != nil || st.Updated != 1 || st.Deleted != 0 {
			t.Fatal(st, err)
		}
		vols, err := h.cloud.FindByServiceProjectAndType(ctx, "svc", "p", cloud.TypeVolume)
		if err != nil || len(vols) != 1 {
			t.Fatal(vols, err)
		}
		if gone, err := sample.GoneDisks(ctx, vols); err != nil || len(gone) != 0 {
			t.Fatal(gone, err)
		}
		if err := h.cloud.DeleteAndArchive(ctx, &vols[0], later); err == nil {
			t.Fatal("archived an unconfirmed disk")
		}
		if st, err := providers.Reconcile(ctx, ps.VolumeSyncProvider("", "p", nil), h.cloud, "svc", later); err != nil || st.Deleted != 0 {
			t.Fatal(st, err)
		}
		bills(t, 1)
		f.stagingDown = false
		for k, changed := range map[string]string{"smbios1": "uuid=" + migrationPoolID, "tags": pve.TagManaged} {
			original := f.cfg[k]
			f.cfg[k] = changed
			if st, err := providers.Reconcile(ctx, sample, h.cloud, "svc", later); err != nil || st.Deleted != 0 {
				t.Fatal("staging drift affected project inventory", k, st, err)
			}
			f.cfg[k] = original
		}
		original := f.cfg["virtio0"]
		f.cfg["virtio0"] = "data:vm-101-disk-1,size=4G"
		if gone, err := sample.GoneDisks(ctx, vols); err != nil || len(gone) != 0 {
			t.Fatal("sampler retired a pending disk", gone, err)
		}
		if st, err := providers.Reconcile(ctx, ps.VolumeSyncProvider("", "p", nil), h.cloud, "svc", later); err != nil || st.Deleted != 0 {
			t.Fatal("staging drift affected project disks", st, err)
		}
		bills(t, 1)
		f.cfg["virtio0"] = original
		staged, err := h.cloud.FindByID(ctx, m.ServerID)
		if err != nil || staged == nil || staged.PendingMigration != m.ID {
			t.Fatal(staged, err)
		}
		if u, err := h.pveQuotaUsage(ctx, "p", "svc"); err != nil || u.Servers != 2 || u.DiskGb != 8 { // 4 GiB per VM
			t.Fatal(u, err)
		}
		staged.PendingMigration = ""
		if err := sample.VerifyInventory(ctx, []cloud.CloudResource{*staged}, nil); err == nil {
			t.Fatal("a regular server outside its project passed verification")
		}
		f.moveStatus = 0
		advance(t, "live")
		if f.starts != 1 || f.moves != 1 || f.puts != 2 {
			t.Fatal(f.starts, f.moves, f.puts)
		}
		bills(t, 3)
	})
	t.Run("go live sync and row time", func(t *testing.T) {
		goLive(t, ready(t))
		sql(t, `INSERT INTO stop_after VALUES ($1)`, m.Revision+6)
		if err := step(t); err == nil || !f.running || m.VM.Task.Result != "ok" || m.ServerID != "" {
			t.Fatal(err, m)
		}
		sql(t, `TRUNCATE stop_after`)
		ps, _ := h.pveFor(nil)
		if rows, err := ps.ServerSyncProvider("", "p", nil).List(ctx); err != nil || len(rows) != 0 {
			t.Fatal("sync adopted staged server", rows, err)
		}
		if rows, err := ps.VolumeSyncProvider("", "p", nil).List(ctx); err != nil || len(rows) != 0 {
			t.Fatal("sync adopted staged disks", rows, err)
		}
		bills(t, 0)
		// If a sampler wrote the VM first, take its row and bill, not another one.
		now := time.Now().UTC()
		data := pve.ServerData(pve.ClusterResource{VMID: 101, Name: "demo", Tags: f.cfg.Str("tags"), Status: "running", MaxCPU: 2, MaxMem: 2048 << 20, MaxDisk: 4 << 30}, nil, nil)
		data["pveUUID"] = m.VM.UUID
		early, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeServer, ExternalID: "101", CreatedAt: &now, UpdatedAt: &now, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		policy := serverEgress{ID: egressID("svc", "101"), ServiceID: "svc", ProjectID: "p", ServerID: "101", VMUUID: m.VM.UUID, At: now}
		if err := egressStore(db).Upsert(ctx, policy.ID, &policy); err != nil {
			t.Fatal(err)
		}
		live(t, 1)
		if ok, err := egressStore(db).Exists(ctx, pgdoc.M{"_id": policy.ID, "vmUuid": m.VM.UUID}); err != nil || !ok {
			t.Fatal("lost the current VM's policy", err)
		}
		row, err := h.cloud.FindByID(ctx, m.ServerID)
		if err != nil || early.ID != m.ServerID || row.CreatedAt == nil || !row.CreatedAt.Equal(now) || row.Data["pveUUID"] != m.VM.UUID {
			t.Fatal(row, err)
		}
		w := httptest.NewRecorder()
		es, _ := h.esSvc.Get(ctx, "svc")
		if !h.pvePublicNetworkAction(w, httptest.NewRequest("POST", "/", nil), nil, &Project{ID: "p"}, es, row, "ATTACH_PUBLIC_NETWORK", nil) || w.Code != 409 {
			t.Fatalf("public network: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("go live keeps the handover floor after refresh and snapshot removal", func(t *testing.T) {
		goLive(t, ready(t))
		live(t, 1)
		row, err := h.cloud.FindByID(ctx, m.ServerID)
		if err != nil || row == nil {
			t.Fatal(row, err)
		}
		if _, err := metrics.NewRepo(db).GetMetric(ctx, row, m.CreatedAt, m.CreatedAt.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		server := row.Data["server"].(map[string]any)
		server["snapshots"] = map[string]any{"diskGb": 4, "items": []any{map[string]any{"name": "early", "createdAt": m.CreatedAt.Format(time.RFC3339)}}}
		row.Info, row.HandedOverAt = nil, nil // a fresh inventory reading has neither clock
		if _, err := h.cloud.Update(ctx, row); err != nil {
			t.Fatal(err)
		}
		rows, err := billingresource.GetBillingResources(ctx, h.cloud, reg, "p", "svc", billingapi.BillingContext{CycleStart: m.CreatedAt})
		if err != nil || len(rows) != 4 { // instance, volume, traffic and snapshot
			t.Fatal(rows, err)
		}
		for _, b := range rows {
			if b.CreatedAt == nil || !b.CreatedAt.Equal(m.UpdatedAt) || b.Values["createdAt"] != m.UpdatedAt {
				t.Fatalf("%s did not start at handover: %v", b.ResourceType, b.CreatedAt)
			}
		}
		delete(server, "snapshots")
		if _, err := h.cloud.Update(ctx, row); err != nil {
			t.Fatal(err)
		}
		ended, err := billingresource.GetArchivedBillingResources(ctx, h.cloud, reg, "p", "svc", m.CreatedAt, billingapi.BillingContext{})
		if err != nil || len(ended) != 1 {
			t.Fatal(ended, err)
		}
		if ended[0].CreatedAt == nil || !ended[0].CreatedAt.Equal(m.UpdatedAt) {
			t.Fatalf("archived snapshot starts at %v, want %v", ended[0].CreatedAt, m.UpdatedAt)
		}
	})
	t.Run("go live delayed start stays in staging", func(t *testing.T) {
		goLive(t, ready(t))
		f.delayStart = true
		if err := step(t); err != nil || m.State != "going-live" || m.VM.Task.UPID != "" || f.starts != 1 {
			t.Fatal(m, err)
		}
		advance(t, "attention") // no active task yet, VM still stopped
		f.running = true        // the original request finally takes effect
		if m.Reason == "" || m.ServerID != "" || f.moves != 0 || f.starts != 1 || m.VM.Task.Result != "" {
			t.Fatal(m)
		}
		_, err := h.MigrationAction(ctx, m.ID, m.Revision, false)
		expectHTTP(t, err, 409)
		bills(t, 0)
	})
	t.Run("go live loses the final acknowledgement", func(t *testing.T) {
		goLive(t, ready(t))
		live(t, 1)
		before := m.Revision
		f.running = false
		// A move finished before upgrade has no billing receipt. Redelivery must
		// not change its billing start to the migration's last update.
		sql(t, `UPDATE "cloudResource" SET doc=doc-'handedOverAt' WHERE doc ? 'handedOverAt'`)
		sql(t, `UPDATE durable_job SET state='pending',finished_at=NULL WHERE id=$1`, m.JobID)
		h = newHandler(t)
		f.h = h
		if err := step(t); err != nil || m.Revision != before || f.running || f.starts != 1 || f.moves != 1 {
			t.Fatal(m, err)
		}
		rows, err := billingresource.GetBillingResources(ctx, h.cloud, reg, "p", "svc", billingapi.BillingContext{})
		if err != nil || len(rows) != 2 {
			t.Fatal(rows, err)
		}
		for _, b := range rows {
			row, err := h.cloud.FindByID(ctx, b.ResourceID)
			if err != nil || row == nil || row.CreatedAt == nil || b.CreatedAt == nil || !b.CreatedAt.Equal(*row.CreatedAt) {
				t.Fatal("changed billing on an earlier move", b, err)
			}
		}
	})
	t.Run("go live rechecks quota", func(t *testing.T) {
		goLive(t, ready(t))
		if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"quota.ramMb": 1024}, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.C("project").SetByID(ctx, "p", pgdoc.M{"quota.ramMb": 2048}, nil) })
		advance(t, "attention")
		if f.starts != 0 || f.moves != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	t.Run("go live lists a suspended project without changing the ready copy", func(t *testing.T) {
		q := ready(t)
		t.Cleanup(func() { _, _ = db.C("project").SetByID(ctx, q.ProjectID, pgdoc.M{"status": StatusEnabled}, nil) })
		for _, status := range []string{StatusDisabled, StatusEnabled} {
			if _, err := db.C("project").SetByID(ctx, q.ProjectID, pgdoc.M{"status": status}, nil); err != nil {
				t.Fatal(err)
			}
			if status == StatusDisabled {
				_, err := h.GoLiveMigration(ctx, q)
				expectHTTP(t, err, 409)
			}
			rows, err := h.Migrations(ctx)
			if err != nil || len(rows) != 1 || rows[0].ProviderDisabled || rows[0].ProjectInactive != (status == StatusDisabled) || rows[0].State != "ready" || rows[0].Revision != q.Revision || rows[0].Address != nil {
				t.Fatalf("project %s: %+v, %v", status, rows, err)
			}
		}
	})
	t.Run("go live rechecks disabled project", func(t *testing.T) {
		goLive(t, ready(t))
		if _, err := db.C("project").SetByID(ctx, "p", pgdoc.M{"status": StatusDisabled}, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.C("project").SetByID(ctx, "p", pgdoc.M{"status": StatusEnabled}, nil) })
		advance(t, "attention")
		if f.starts != 0 || f.moves != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	t.Run("go live checks for drift after configure", func(t *testing.T) {
		goLive(t, ready(t))
		sql(t, `INSERT INTO stop_after VALUES ($1)`, m.Revision+3)
		if err := step(t); err == nil || m.VM.Task.Action != "configure" || m.VM.Task.Result != "ok" {
			t.Fatal(m, err)
		}
		sql(t, `TRUNCATE stop_after`)
		f.cfg["cores"] = "8"
		advance(t, "attention")
		if f.starts != 0 || f.moves != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	t.Run("go live checks allocation again", func(t *testing.T) {
		goLive(t, ready(t))
		sql(t, `TRUNCATE "pvePublicIp"`)
		advance(t, "attention")
		if f.starts != 0 || f.moves != 0 {
			t.Fatal(m)
		}
		bills(t, 0)
	})
	// Fail the next checkpoint after each durable transition, then replace
	// the handler. The provider may already have acted on the last intent.
	for n := 0; n <= 8; n++ {
		t.Run(fmt.Sprintf("go live stop %d", n), func(t *testing.T) {
			stopLive(t, int64(n))
			bills(t, 0)
			if f.moves > 0 {
				f.running = false
			}
			h = newHandler(t)
			f.h = h
			if n == 1 {
				advance(t, "attention") // no config UPID
				if f.starts != 0 || f.configs != 1 {
					t.Fatal(m)
				}
				bills(t, 0)
				return
			}
			live(t, 1)
			if f.running != (n < 8) {
				t.Fatal("changed customer power state", n)
			}
		})
	}

	// A provider pin is opt-in. Jobs already copying keep their original plan.
	sql(t, `TRUNCATE "pvePublicIp"; DELETE FROM "cloudResource" WHERE doc->>'type' != 'NETWORK'`)
	start(t, req)
	advance(t, "copying")
	config := pgdoc.M{"provider": "proxmox", "isoStorage": "files", "migration": pgdoc.M{"toolISO": "tools.iso", "toolISOSHA256": strings.Repeat("a", 64)}}
	if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": config}, nil); err != nil {
		t.Fatal(err)
	}
	advance(t, "ready")
	if m.Repair.Status != "skipped" || f.boots != 0 {
		t.Fatal("changed an existing job", m)
	}
	t.Run("legacy ready copy", func(t *testing.T) {
		sql(t, `UPDATE "pveMigration" SET doc=doc-'repair'-'firmware'`)
		load(t)
		rows, err := h.Migrations(ctx)
		if err != nil || len(rows) != 1 || m.State != "ready" || m.Repair.Status != "skipped" || rows[0].Repair.Status != "skipped" || m.Firmware != "bios" || rows[0].Firmware != "bios" {
			t.Fatal(m, rows, err)
		}
		goLive(t, GoLiveRequest{ID: m.ID, Revision: m.Revision, ProjectID: "p", Name: "demo", FlavorID: "small", NetworkID: "private"})
		live(t, 1)
		if f.boots != 0 || m.Address.IP != "192.0.2.10" || f.cfg.Str("ipconfig0") != "ip=192.0.2.10/24,gw=192.0.2.1" {
			t.Fatal(m, f.cfg)
		}
	})
	sql(t, `TRUNCATE "pvePublicIp"; DELETE FROM "cloudResource" WHERE doc->>'type' != 'NETWORK'`)
	req.Network = &MigrationNetwork{Address: "192.0.2.20", Prefix: 24, Gateway: "192.0.2.1", DNS: []string{"192.0.2.53"}}
	checkClean := func(t *testing.T) {
		t.Helper()
		want := len(m.Disks)
		if m.Firmware == "uefi" {
			want++
			if f.cfg.Str("bios") != "ovmf" || f.cfg.Str("efidisk0") != migrationEFI || m.VM.Disks["efidisk0"] != migrationEFI {
				t.Fatal("lost the guest firmware or EFI disk", m)
			}
		}
		if f.running || len(m.VM.Disks) != want || m.VM.Disks["virtio0"] == "" || f.attaches != f.detaches || f.boots != f.shutdowns {
			t.Fatal("tool VM or CD remains", m)
		}
		for _, key := range []string{"ide2", "agent", "memory", "cores", "boot", "vga", "net0"} {
			if _, ok := f.cfg[key]; ok {
				t.Fatalf("tool key %s remains: %v", key, f.cfg)
			}
		}
	}
	t.Run("unknown firmware", func(t *testing.T) {
		r := req
		r.Firmware = "unknown"
		_, err := h.CreateMigration(ctx, r)
		expectHTTP(t, err, 400)
	})
	uefi := req
	uefi.Firmware = "uefi"
	t.Run("UEFI Linux repair keeps the variables disk", func(t *testing.T) {
		r := uefi
		r.Disks = []string{"files:import/a.raw", "files:import/a.vmdk"}
		start(t, r)
		advance(t, "copying")
		f.fault = "hold-copy"
		if err := step(t); err != nil || m.VM.Task.UPID == "" || len(m.VM.Disks) != 0 {
			t.Fatal("adopted disks before task completion", m, err)
		}
		h = newHandler(t)
		f.h, f.fault = h, ""
		advance(t, "ready")
		checkClean(t)
		if m.Firmware != "uefi" || m.diskGiB() != 9 || f.copies != 2 || f.repairs != 1 || f.boots != 1 || m.Repair.Status != "repaired" {
			t.Fatal(m)
		}
		f.cfg["efidisk0"] = "data:other,size=528K"
		action(t, false)
		advance(t, "attention")
		if f.deletes != 0 {
			t.Fatal("removed a different EFI disk")
		}
	})
	for _, fault := range []string{"unowned EFI", "wrong EFI type", "enrolled keys", "missing OVMF"} {
		t.Run(fault, func(t *testing.T) {
			start(t, uefi)
			advance(t, "copying")
			f.fault = "hold-copy"
			if err := step(t); err != nil {
				t.Fatal(err)
			}
			f.fault = fault
			switch fault {
			case "wrong EFI type":
				f.cfg["efidisk0"] = strings.Replace(migrationEFI, "4m", "2m", 1)
			case "enrolled keys":
				f.cfg["efidisk0"] = migrationEFI + ",pre-enrolled-keys=1"
			case "missing OVMF":
				delete(f.cfg, "bios")
			}
			advance(t, "attention")
			if f.boots != 0 || len(m.VM.Disks) != 0 || f.deletes != 0 {
				t.Fatal(m)
			}
		})
	}
	t.Run("changed firmware before boot", func(t *testing.T) {
		start(t, uefi)
		advance(t, "repairing")
		f.cfg["bios"] = "seabios"
		advance(t, "attention")
		if f.boots != 0 {
			t.Fatal("booted under the wrong firmware")
		}
	})
	t.Run("wrong checksum before staging", func(t *testing.T) {
		start(t, uefi)
		f.fault = "checksum"
		advance(t, "attention")
		if f.creates != 0 || f.copies != 0 || f.boots != 0 || f.cfg != nil || m.Reason != errToolISO.Error() || m.Repair.Status != "failed" {
			t.Fatal("bad ISO left a staged VM or disk", m)
		}
		f.fault = ""
		action(t, true)
		advance(t, "ready")
		checkClean(t)
		if f.copies != 1 || f.repairs != 1 || f.deletes != 0 {
			t.Fatal(m)
		}
	})
	const readyRevision = 31 // one disk, including both command intents and receipts
	t.Run("Linux repair and delayed agent", func(t *testing.T) {
		start(t, req)
		f.shared, f.fault = 1, "wait"
		advance(t, "repairing")
		for range 2 {
			if err := step(t); err != nil || f.boots != 1 || f.inspections != 0 || m.State != "repairing" {
				t.Fatal(err, m)
			}
		}
		f.fault = ""
		advance(t, "ready")
		if m.Revision != readyRevision {
			t.Fatalf("check crash coverage: ready at revision %d", m.Revision)
		}
		// Reclaim after the ready checkpoint but before the job completed.
		sql(t, `UPDATE durable_job SET state='pending', finished_at=NULL WHERE id=$1`, m.JobID)
		h = newHandler(t)
		f.h = h
		if err := step(t); err != nil || m.State != "ready" || m.Revision != readyRevision {
			t.Fatal(m, err)
		}
		checkClean(t)
		if m.Repair.Status != "repaired" || m.Repair.Agent != "firstBoot" || m.Repair.Inspection.NICs[0].Name != "ens33" || f.inspections != 1 || f.repairs != 1 || f.boots != 1 || !m.WasReady {
			t.Fatal(m)
		}
	})
	for _, tc := range []struct {
		fault, reason  string
		boots, repairs int
	}{
		{"checksum", "SHA-256", 0, 0}, {"windows", "Windows", 1, 0}, {"unknown", "unknown", 1, 0},
		{"dirty", "dirty", 1, 1}, {"malformed", "invalid", 1, 1}, {"oversize", "invalid", 1, 1},
		{"lost pid", "process ID", 1, 1}, {"truncated", "unknown", 1, 0},
	} {
		t.Run("repair "+tc.fault, func(t *testing.T) {
			start(t, req)
			if tc.fault == "checksum" {
				advance(t, "repairing") // the ISO changed during the copy
			}
			f.fault = tc.fault
			advance(t, "attention")
			checkClean(t)
			if !strings.Contains(m.Reason, tc.reason) || f.boots != tc.boots || f.repairs != tc.repairs || m.WasReady || m.Repair.Status != "failed" {
				t.Fatal(m, f.boots, f.repairs)
			}
			old := m.VM.UUID
			f.fault = ""
			action(t, true)
			advance(t, "ready")
			if m.VM.UUID == old || f.copies != 2 || f.deletes != 1 || f.repairs != tc.repairs+1 {
				t.Fatal("retry did not start fresh", m)
			}
		})
	}
	for _, key := range []string{"boot", "cores", "memory", "vga", "ide2", "agent"} {
		t.Run("failed to remove "+key, func(t *testing.T) {
			start(t, req)
			f.fault = key
			advance(t, "attention")
			if f.detaches != 1 || m.WasReady || f.running {
				t.Fatal(m)
			}
			old := m.VM.UUID
			f.fault = ""
			action(t, true)
			advance(t, "ready")
			checkClean(t)
			if m.VM.UUID == old || f.deletes != 1 || f.copies != 2 || f.repairs != 2 {
				t.Fatal("did not discard the failed copy", m)
			}
		})
	}
	for _, state := range []string{"cancelled", "checking"} {
		t.Run("refused CD removal then "+state, func(t *testing.T) {
			start(t, req)
			f.fault = "refuse detach"
			advance(t, "attention")
			if m.VM.Task.Result != "refused" || m.WasReady || f.running || f.cfg.Str("ide2") == "" {
				t.Fatal(m)
			}
			action(t, state == "checking")
			advance(t, state)
			if f.detaches != 1 || f.deletes != 1 {
				t.Fatal("expected one detach attempt and one destroy", f.detaches, f.deletes)
			}
		})
	}
	for _, slot := range []string{"virtio1", "ide2", "efidisk0"} {
		t.Run("retry after incomplete cleanup refuses foreign "+slot, func(t *testing.T) {
			start(t, uefi)
			f.fault = "agent"
			advance(t, "attention")
			f.cfg[slot] = "data:other,size=4G"
			action(t, true)
			advance(t, "attention")
			if f.deletes != 0 || f.copies != 1 {
				t.Fatal(m)
			}
		})
	}
	t.Run("recovered repair start refusal is not ready", func(t *testing.T) {
		start(t, req)
		advance(t, "repairing")
		f.fault = "refuse tool start"
		sql(t, `INSERT INTO stop_after VALUES ($1)`, m.Revision+5) // after saving the refusal
		if err := step(t); err == nil || m.VM.Task.Action != "tool-start" || m.VM.Task.Result != "refused" {
			t.Fatal(m, err)
		}
		sql(t, `TRUNCATE stop_after`)
		advance(t, "attention")
		if m.WasReady || f.boots != 0 || f.starts != 0 {
			t.Fatal(m)
		}
	})
	for _, task := range []string{"tools", "tool-start"} {
		t.Run("cancel during "+task, func(t *testing.T) {
			start(t, req)
			f.fault = "hold-" + task
			advance(t, "repairing")
			if err := step(t); err != nil || m.VM.Task.Action != task || !m.unresolved() {
				t.Fatal(m, err)
			}
			boots := f.boots
			action(t, false)
			if err := step(t); err != nil || m.State != "cancelling" || f.deletes != 0 || f.shutdowns != 0 || f.detaches != 0 {
				t.Fatal(m, err)
			}
			f.fault = ""
			advance(t, "cancelled")
			if f.boots != boots || f.shutdowns != boots || f.inspections != 0 || f.deletes != 1 || f.detaches != 1 {
				t.Fatalf("unexpected work during cleanup: %+v", f)
			}
		})
	}
	t.Run("cancel during guest repair", func(t *testing.T) {
		start(t, req)
		f.fault = "cancel"
		advance(t, "cancelling")
		advance(t, "cancelled")
		if f.repairs != 1 || f.deletes != 1 || f.shutdowns != 1 || f.running {
			t.Fatal(m)
		}
	})
	t.Run("repair timed out", func(t *testing.T) {
		start(t, req)
		f.fault = "working"
		advance(t, "repairing")
		for range 5 {
			if err := step(t); err != nil {
				t.Fatal(err)
			}
		}
		if m.Repair.Status != "repair" || f.repairs != 1 {
			t.Fatal(m)
		}
		m.Repair.Deadline = time.Now().Add(-time.Second)
		if _, err := h.migrations.Replace(ctx, m.ID, m); err != nil {
			t.Fatal(err)
		}
		advance(t, "attention")
		checkClean(t)
		if !strings.Contains(m.Reason, "timed out") || f.repairs != 1 {
			t.Fatal(m)
		}
	})
	t.Run("identity changed before repair", func(t *testing.T) {
		start(t, req)
		advance(t, "repairing")
		for range 2 {
			if err := step(t); err != nil {
				t.Fatal(err)
			}
		}
		if m.Repair.Status != "inspected" {
			t.Fatal(m)
		}
		f.cfg["smbios1"] = "uuid=foreign"
		advance(t, "attention")
		if f.repairs != 0 || f.shutdowns != 0 || f.deletes != 0 {
			t.Fatal("wrote to a different VM")
		}
	})
	for n := int64(12); n < readyRevision; n++ {
		t.Run(fmt.Sprintf("repair stop after revision %d", n), func(t *testing.T) {
			start(t, uefi)
			advance(t, "repairing")
			sql(t, `INSERT INTO stop_after VALUES ($1)`, n)
			for range 15 {
				if err := step(t); err != nil {
					if !strings.Contains(err.Error(), "portal stopped") {
						t.Fatal(err)
					}
					break
				}
			}
			if m.Revision != n {
				t.Fatalf("missed checkpoint %d: %+v", n, m)
			}
			lostTask := m.unresolved() && m.VM.Task.UPID == ""
			lostAgent := (m.Repair.Status == "inspect" || m.Repair.Status == "repair") && (m.Repair.PID == 0 || f.consumed)
			sql(t, `TRUNCATE stop_after`)
			h = newHandler(t)
			f.h = h
			if lostTask || lostAgent {
				advance(t, "attention")
			} else {
				advance(t, "ready")
			}
			if !lostTask {
				checkClean(t)
			}
			if f.copies != 1 || f.inspections > 1 || f.repairs > 1 || f.boots > 1 || f.shutdowns > 1 || f.attaches > 1 || f.detaches > 1 {
				t.Fatalf("replayed a mutation: %+v", f)
			}
		})
	}

	req = uefi
	t.Run("go live after repair", func(t *testing.T) {
		q := ready(t)
		checkClean(t)
		mac := m.Repair.Network.MAC
		f.fault = "second subnet"
		goLive(t, q)
		if m.Address.IP != "192.0.2.20" || m.Address.Prefix != 24 || m.Address.NetworkID != "private" || m.Address.NIC != privateNIC {
			t.Errorf("did not reserve the guest address: %+v", m.Address)
		}
		live(t, 1)
		if f.boots != 1 || f.repairs != 1 || f.shutdowns != 1 || f.cfg.Str("efidisk0") != migrationEFI ||
			f.cfg.Str("ipconfig0") != "ip=192.0.2.20/24,gw=192.0.2.1" || f.filter != "192.0.2.20/32" ||
			!strings.EqualFold(f.cfg.Str("net0"), "virtio="+mac+",bridge=private,firewall=1") {
			t.Fatal(m, f.cfg, f.filter)
		}
	})
	for _, fault := range []string{"other subnet", "no subnet", "dhcp", "prefix", "no usable hosts", "gateway", "reserved", "taken", "peer", "missing plan"} {
		t.Run("go live repair conflict "+fault, func(t *testing.T) {
			if fault == "reserved" {
				req.Network.Address = "192.0.2.5"
				defer func() { req.Network.Address = "192.0.2.20" }()
			}
			q := ready(t)
			f.fault = fault
			switch fault {
			case "missing plan":
				sql(t, `UPDATE "pveMigration" SET doc=doc #- '{repair,network}'`)
			case "dhcp":
				f.dhcp = true
			case "peer": // a VM has the address and the table does not know it, as after a restore of an older database
				f.peer = &pve.ClusterResource{VMID: 102, ID: "qemu/102", Type: "qemu", Node: "other", Pool: "pc-p", Name: "peer", Status: "running", MaxCPU: 1, MaxMem: 1024 << 20, MaxDisk: 4 << 30, Tags: pve.TagManaged}
			case "taken":
				ps, _ := h.pveFor(nil)
				pool, err := h.serverIPPool(ctx, ps, "private", "")
				if err != nil {
					t.Fatal(err)
				}
				pool.Ranges = []string{req.Network.Address}
				if _, err := h.publicIPs.Allocate(ctx, "svc", "p", "102", privateNIC, *pool); err != nil {
					t.Fatal(err)
				}
			}
			_, err := h.GoLiveMigration(ctx, q)
			expectHTTP(t, err, 409)
			load(t)
			if !strings.Contains(err.Error(), "address") || m.State != "ready" || m.Revision != q.Revision || m.Address != nil || f.configs != 0 || f.starts != 0 {
				t.Fatal(m, err)
			}
			if rows, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			if fault == "taken" {
				if rows, err := h.publicIPs.ForServer(ctx, "svc", "102"); err != nil || len(rows) != 1 || rows[0].IP != req.Network.Address {
					t.Fatal(rows, err)
				}
			}
		})
	}
	t.Run("go live repair address taken before a retry", func(t *testing.T) {
		q := ready(t)
		goLive(t, q)
		f.refuseStart = true
		advance(t, "ready")
		if _, err := h.publicIPs.col.SetByID(ctx, m.Address.ID, pgdoc.M{"serverId": "102"}, nil); err != nil {
			t.Fatal(err)
		}
		q.Revision = m.Revision
		_, err := h.GoLiveMigration(ctx, q)
		expectHTTP(t, err, 409)
		load(t)
		if !strings.Contains(err.Error(), "address") || m.State != "ready" || f.starts != 1 || f.moves != 0 {
			t.Fatal(m, err)
		}
	})
	for _, fault := range []string{"gateway", "wrong MAC"} {
		t.Run("go live repair drift "+fault, func(t *testing.T) {
			req.Network.MAC = "02:ab:cd:00:00:20"
			goLive(t, ready(t))
			f.fault = fault
			advance(t, "attention")
			if f.starts != 0 || f.moves != 0 || m.ServerID != "" {
				t.Fatal(m)
			}
			bills(t, 0)
		})
	}
	for _, scenario := range []string{"default start", "stopped", "dirty", "huge disk", "short upload", "timeout", "newer payload timeout", "internal link", "mixed sources", "slow link", "refused move", "refused start", "failed start", "compute disabled", "delayed start", "lost copy reply", "silent copy", "silent for too long", "silent cleanup", "silent after a short upload", "silent after cancel", "silent once at each step", "start not sent for too long", "disk quota"} {
		t.Run("customer files "+scenario, func(t *testing.T) {
			sql(t, `TRUNCATE "pvePublicIp", "pveMigration",durable_job,stop_after; DELETE FROM "cloudResource" WHERE doc->>'type'!='NETWORK'`)
			h = newHandler(t)
			h.SetServerFileKeys(fnTestKeys(t))
			f = &migrationFake{t: t, h: h, avail: 50 << 30, virtual: 4 << 30, storeType: "dir", ctime: 1, uploads: map[string]bool{}}
			config["storageProfiles"] = map[string]any{"ssd": map[string]any{"storages": map[string]any{"*": "data"}}}
			config["importStorage"] = "files"
			config["network"] = pgdoc.M{"blockedCidrs": []string{"203.0.113.0/24"}}
			config["migration"] = map[string]any{"toolISO": "tools.iso", "toolISOSHA256": strings.Repeat("a", 64)}
			if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": config}, nil); err != nil {
				t.Fatal(err)
			}
			proj, err := h.svc.GetProjectByID(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			es, err := h.esSvc.Get(ctx, "svc")
			if err != nil {
				t.Fatal(err)
			}
			customer := &user.User{Sub: "user"}
			spec := map[string]any{"disks": []serverDisk{{Format: "qcow2", UploadBytes: 4}, {Format: "vmdk", UploadBytes: 4}}}
			data := map[string]any{"name": "demo", "flavorId": "small", "networkIds": []string{"private"}, "import": spec}
			if h.offersFileServers(ctx, es) {
				t.Fatal("ISO alone enabled customer disks")
			}
			_, err = h.queueFileServer(ctx, customer, proj, es, data)
			expectHTTP(t, err, 403)
			setOffer := func(on bool) {
				if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.migration.customerFiles": on}, nil); err != nil {
					t.Fatal(err)
				}
				es, err = h.esSvc.Get(ctx, "svc")
				if err != nil {
					t.Fatal(err)
				}
			}
			setOffer(true)
			es.Config["services"] = pgdoc.M{"compute": pgdoc.M{"region": false}}
			if h.offersFileServers(ctx, es) {
				t.Fatal("offered an unmetered server")
			}
			_, err = h.queueFileServer(ctx, customer, proj, es, data)
			expectHTTP(t, err, 403)
			delete(es.Config, "services")
			f.fault = "checksum"
			if h.offersFileServers(ctx, es) {
				t.Fatal("offered import with wrong CD")
			}
			f.fault = ""
			if !h.offersFileServers(ctx, es) {
				t.Fatal("enabled location hidden")
			}
			if err := h.pveFlavors.Save(ctx, &pveflavor.Flavor{Slug: "gpu", GPUModel: "card", GPUCount: 1, VCPUs: 2, RAMMb: 2048, Active: true}); err != nil {
				t.Fatal(err)
			}
			data["flavorId"] = "gpu"
			_, err = h.queueFileServer(ctx, customer, proj, es, data)
			expectHTTP(t, err, 400)
			data["flavorId"] = "small"
			f.otherVnet = true
			_, err = h.queueFileServer(ctx, customer, proj, es, data)
			expectHTTP(t, err, 400)
			f.otherVnet = false
			if scenario == "mixed sources" || scenario == "slow link" {
				const link = "https://example.invalid/image?temporary=private"
				spec["disks"] = []serverDisk{{Format: "qcow2", URL: link}, {Format: "vmdk", UploadBytes: 4}}
				old, stall := openServerDisk, importStall
				t.Cleanup(func() { openServerDisk, importStall = old, stall })
				openServerDisk = func(ctx context.Context, raw string, blocked func(netip.Addr) bool) (*safeurl.Source, error) {
					if raw != link || !blocked(netip.MustParseAddr("203.0.113.5")) {
						t.Fatal("lost the link or provider exclusions")
					}
					if scenario == "slow link" {
						importStall = 50 * time.Millisecond
						reader, writer := io.Pipe()
						context.AfterFunc(ctx, func() { writer.CloseWithError(ctx.Err()) })
						return &safeurl.Source{Body: reader, Size: 4}, nil
					}
					return &safeurl.Source{Body: io.NopCloser(strings.NewReader("disk")), Size: 4}, nil
				}
			}
			if scenario == "internal link" {
				spec["disks"] = []serverDisk{{Format: "qcow2", URL: ts.URL + "/not-a-disk"}}
			}
			if scenario == "mixed sources" {
				spec["firmware"] = "uefi"
			}
			if scenario == "stopped" {
				spec["start"] = false
			}
			row, err := h.queueFileServer(ctx, customer, proj, es, data)
			if err != nil || !row.PendingCreate() {
				t.Fatal(row, err)
			}
			if _, err = h.queueFileServer(ctx, customer, proj, es, data); err == nil {
				t.Fatal("server quota not held")
			} else {
				expectHTTP(t, err, 409)
			}
			rows, err := h.Migrations(ctx)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			m = &rows[0]
			f.id = m.ID
			if other, err := h.ownedResource(ctx, row.ID, &Project{ID: "other"}); err != nil || other != nil {
				t.Fatal("other project could read the pending server")
			}
			if _, err := h.CreateMigration(ctx, MigrationRequest{ServiceID: "svc", ProjectID: "p", Node: "n", Storage: "data", Disks: []string{m.Disks[0].Source}}); err == nil {
				t.Fatal("customer files can be selected for another import")
			} else {
				expectHTTP(t, err, 400)
			}
			pending, err := h.pveQueuedServers(ctx, es)
			if err != nil {
				t.Fatal(err)
			}
			if vms := pending(nil); len(vms) != 1 || vms[0].Node != "n" || vms[0].MaxCPU != 2 || vms[0].MaxMem != 4096<<20 {
				t.Fatal("missing repair capacity", vms)
			}
			if old, err := jobs.ClaimKinds(ctx, migrationLease, []string{durablejobs.Migration}); err != nil || old != nil {
				t.Fatal("old worker claimed file import", err)
			}
			setOffer(false) // Existing work must still finish.
			bills(t, 0)
			upload := func(p string, i int, b string) error {
				return h.receiveServerDisk(ctx, p, row.ID, i, 4, strings.NewReader(b))
			}
			expectHTTP(t, upload("other", 0, "disk"), 404)
			if scenario == "default start" {
				ps, _ := h.pveFor(es)
				ps.FirewallLock = lock.New(db).HoldWork
				_, release, err := ps.LockImportUpload(ctx)
				if err != nil {
					t.Fatal(err)
				}
				busy := upload("p", 0, "disk")
				release()
				expectHTTP(t, busy, 409)
				if !reflect.DeepEqual(busy.(*httpx.HTTPError).Details, map[string]any{"reason": "upload_busy"}) {
					t.Fatal("the client cannot tell that it may retry", busy)
				}
				if len(f.uploads) != 0 {
					t.Fatal("overlapping uploads")
				}
				f.fault = "cancel upload"
			}
			switch scenario {
			case "newer payload timeout":
				if err := upload("p", 0, "disk"); err != nil {
					t.Fatal(err)
				}
				sql(t, expireNewerPayload, m.JobID)
			case "timeout":
				name := strings.TrimPrefix(m.Disks[0].Source, "files:import/")
				f.uploads[name] = true
				expectHTTP(t, upload("p", 0, "disk"), 409)
				if !f.uploads[name] {
					t.Fatal("removed a pre-existing file")
				}
				delete(f.uploads, name)
				m.CreatedAt = time.Now().Add(-20 * time.Hour)
				if _, err = h.migrations.Replace(ctx, m.ID, m); err != nil {
					t.Fatal(err)
				}
			case "huge disk":
				f.virtual = 201 << 30
				expectHTTP(t, upload("p", 0, "disk"), 409)
			case "short upload", "silent after a short upload":
				expectHTTP(t, upload("p", 0, "di"), 409)
			case "internal link": // fetched only by the worker
			case "mixed sources", "slow link":
				expectHTTP(t, upload("p", 0, "disk"), 404)
				f.silent = map[string]int{"GET /storage": 1}
				if err = upload("p", 1, "disk"); err == nil || strings.Contains(err.Error(), "595") {
					t.Fatal("no answer, or an internal error for the customer", err)
				}
				expectHTTP(t, err, 502)
				if err = upload("p", 1, "disk"); err != nil {
					t.Fatal(err)
				}
				if scenario == "mixed sources" { // the worker asks again before it sends the link's file
					f.silent = map[string]int{"GET /nodes/n/status": 1, "GET /storage": 1, "GET /nodes/n/storage/files/content": 1}
				}
				if len(f.uploads) != 1 {
					t.Fatal("link was not left for the job")
				}
				var plain bool
				if err = db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM durable_job WHERE payload::text LIKE '%private%') OR EXISTS(SELECT 1 FROM "pveMigration" WHERE doc::text LIKE '%temporary=%')`).Scan(&plain); err != nil || plain {
					t.Fatal("unsealed link", err)
				}
			case "disk quota":
				if _, err = db.C("project").SetByID(ctx, "p", pgdoc.M{"quota.diskGb": 6}, nil); err != nil {
					t.Fatal(err)
				}
				if err = upload("p", 0, "disk"); err != nil {
					t.Fatal(err)
				}
				expectHTTP(t, upload("p", 1, "disk"), 409)
			default:
				for _, i := range []int{0, 0, 1} {
					if err = upload("p", i, "disk"); err != nil {
						t.Fatal(err)
					}
				}
				if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held.Servers != 1 || held.DiskGb != 8 || held.RAMMb != 2048 || held.VCPUs != 2 {
					t.Fatal(held, err)
				}
				if scenario == "dirty" {
					f.fault = "dirty"
				}
			}
			load(t)
			// The import has failed for the customer, and its cleanup waits for the node.
			failsAtOnce := func(t *testing.T) {
				t.Helper()
				advance(t, "cancelling")
				for range 2 {
					if err := step(t); err != nil || m.State != "cancelling" {
						t.Fatal(m, err)
					}
				}
				if row, err := h.cloud.FindByID(ctx, row.ID); err != nil || row == nil || !serverCreateFailedRow(row) || row.Data["createUncertain"] != true {
					t.Fatal(row, err)
				}
			}
			switch scenario {
			case "lost copy reply":
				f.lost = true
				advance(t, "copying")
				if err := step(t); err != nil || !m.VM.Task.Lost() {
					t.Fatal(m, err)
				}
				f.leftover = "data:vm-101-disk-7"
				delete(f.cfg, "virtio0")
				age(t)
				advance(t, "attention")
				if !m.unresolved() || !strings.Contains(m.Reason, "task ID") || f.deletes != 0 || f.starts != 0 {
					t.Fatal(m)
				}
				row, err = h.cloud.FindByID(ctx, row.ID)
				if err != nil || row == nil || !serverCreateFailedRow(row) {
					t.Fatal(row, err)
				}
				fault := row.Data["server"].(map[string]any)["fault"].(map[string]any)
				if !strings.Contains(strAny(fault["message"]), "contact support") {
					t.Fatal("operator instructions on the customer row", fault)
				}
				bills(t, 0)
				// The hourly pass ends the import once its copy is settled.
				f.leftover = ""
				age(t)
				if err := h.expireMigrations(ctx, time.Now()); err != nil {
					t.Fatal(err)
				}
				load(t)
			case "silent copy":
				f.hold = true
				advance(t, "copying")
				if err := step(t); err != nil {
					t.Fatal(err)
				}
				f.copyStatus = "unavailable"
				for range 2 {
					if err := step(t); err != nil || m.State != "copying" {
						t.Fatal(m, err)
					}
				}
				row, err = h.cloud.FindByID(ctx, row.ID)
				if err != nil || row == nil || serverCreateFailedRow(row) {
					t.Fatal("an unanswered read failed the import", row, err)
				}
				f.hold, f.copyStatus, f.cfg["virtio0"] = false, "", "data:vm-101-disk-0,size=4G"
			case "silent for too long":
				f.hold = true
				advance(t, "copying")
				if err := step(t); err != nil {
					t.Fatal(err)
				}
				f.copyStatus = "unavailable"
				m.CreatedAt = time.Now().Add(-20 * time.Hour)
				age(t)
				failsAtOnce(t)
				f.hold, f.copyStatus, f.cfg["virtio0"] = false, "", "data:vm-101-disk-0,size=4G"
			case "silent cleanup":
				m.CreatedAt = time.Now().Add(-20 * time.Hour)
				age(t)
				f.silent = map[string]int{"GET /nodes/n/storage/files/content": 2}
				failsAtOnce(t)
			case "silent after a short upload": // long before its limit
				f.silent = map[string]int{"GET /nodes/n/storage/files/content": 2}
				failsAtOnce(t)
				if f.silent["GET /nodes/n/storage/files/content"] != 0 || m.Reason != errFileTransfer.Error() {
					t.Fatal("the cleanup did not ask, or lost the cause", m, f.silent)
				}
			case "silent after cancel":
				h.SetIdempotency(db.C("cloudIdempotency"), "k")
				if err := h.idempotency.Ensure(ctx); err != nil {
					t.Fatal(err)
				}
				if err := h.idempotency.Upsert(ctx, "key", pgdoc.M{"jobId": m.JobID, "state": idempotencyStateDone}); err != nil {
					t.Fatal(err)
				}
				advance(t, "copying")
				action(t, false)
				f.silent = map[string]int{"GET /nodes/n/storage/files/content": 2}
				failsAtOnce(t)
				if m.Reason != migrationSilent {
					t.Fatal(m.Reason)
				}
				// The customer may delete the failed row meanwhile. The cleanup still frees the key.
				if row, err = h.cloud.FindByID(ctx, row.ID); err != nil {
					t.Fatal(err)
				}
				if err := h.cloud.DeleteAndArchive(ctx, row, time.Now()); err != nil {
					t.Fatal(err)
				}
				advance(t, "cancelled")
				var key idempotencyDoc
				if ok, err := h.idempotency.Get(ctx, "key", &key); err != nil || ok {
					t.Fatal("the key stays taken", key, err)
				}
				if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held != (pveQuotaDemand{}) || len(f.uploads) != 0 || f.cfg != nil {
					t.Fatal(held, err, f.uploads)
				}
				return
			case "silent once at each step":
				f.silent = map[string]int{
					"GET /cluster/sdn/vnets": 1, "GET /cluster/firewall/options": 1,
					"POST /nodes/n/qemu/101/config tag": 1, "POST /nodes/n/qemu/101/config copy": 1,
					"POST /nodes/n/qemu/101/config tools": 1, "POST /nodes/n/qemu/101/config tool-remove": 1,
					"POST /nodes/n/qemu/101/config configure": 1,
					"POST /nodes/n/qemu/101/status/start":     1, "POST /nodes/n/qemu/101/status/shutdown": 1,
					"POST /nodes/n/qemu/101/agent/exec": 1, "GET /nodes/n/qemu/101/agent/exec-status": 1,
				}
				advance(t, "copying")
				advance(t, "repairing")
				advance(t, "going-live")
				f.silent["GET /cluster/firewall/options"]++
				f.silent["GET /cluster/sdn/vnets"]++
				f.silent["GET /nodes/n/qemu/101/config start"]++
				f.silent["POST /nodes/n/qemu/101/status/start"]++
			case "start not sent for too long":
				advance(t, "going-live")
				f.silent = map[string]int{"POST /nodes/n/qemu/101/status/start": 1}
				for f.silent["POST /nodes/n/qemu/101/status/start"] != 0 {
					if err := step(t); err != nil || m.State != "going-live" {
						t.Fatal(m, err)
					}
				}
				m.CreatedAt = time.Now().Add(-20 * time.Hour)
				age(t)
			case "refused start":
				f.refuseStart = true
			case "failed start":
				f.fault = scenario
			case "compute disabled":
				advance(t, "going-live")
				if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.services": pgdoc.M{"compute": pgdoc.M{es.PVERegion(): false}}}, nil); err != nil {
					t.Fatal(err)
				}
			case "delayed start":
				advance(t, "going-live")
				f.delayStart = true
				for range 2 { // lost reply, then no task visible yet
					if err := step(t); err != nil || m.State != "going-live" || !m.unresolved() || f.starts != 1 || f.deletes != 0 {
						t.Fatal(m, err)
					}
				}
				f.running = true // the original start takes effect
			case "refused move":
				f.moveStatus = http.StatusForbidden
				advance(t, "going-live")
				if err = step(t); err != nil || m.State != "going-live" || m.ServerID == "" || !f.running || m.Reason == "" {
					t.Fatal(m, err)
				}
				bills(t, 0)
				_, err = h.MigrationAction(ctx, m.ID, m.Revision, true)
				expectHTTP(t, err, 409)
				f.moveStatus = 0
				billAfterDelay(t)
			}
			if scenario == "default start" || scenario == "stopped" || scenario == "mixed sources" || scenario == "refused move" || scenario == "delayed start" || scenario == "silent copy" || scenario == "silent once at each step" {
				advance(t, "live")
				for key, n := range f.silent {
					if n != 0 {
						t.Error("never asked", key)
					}
				}
				if m.ServerID != row.ID || f.running != (scenario != "stopped") || f.starts > 1 || f.moves != 1 || f.repairs != 1 || f.copies != 2 || m.Address.IP != m.Repair.Network.Address || !reflect.DeepEqual(m.Repair.Network.DNS, []string{"192.0.2.53"}) {
					t.Fatal(m, f)
				}
				bills(t, 3)
				saved, err := h.cloud.FindByID(ctx, row.ID)
				if err != nil || saved.PendingCreate() || saved.PendingMigration != "" {
					t.Fatal(saved, err)
				}
				w := httptest.NewRecorder()
				h.pvePublicNetworkAction(w, httptest.NewRequest("POST", "/", nil), customer, proj, es, saved, "ATTACH_PUBLIC_NETWORK", nil)
				if w.Code != 409 || !strings.Contains(w.Body.String(), "load balancer") {
					t.Fatal(w.Code, w.Body.String())
				}
			} else {
				advance(t, "cancelled")
				wantStarts := 0
				if scenario == "refused start" || scenario == "failed start" {
					wantStarts = 1
					if !strings.Contains(m.Reason, "did not start") {
						t.Fatal(m.Reason)
					}
				}
				if f.starts != wantStarts || f.moves != 0 || f.cfg != nil || m.ServerID != "" || m.Address != nil {
					t.Fatal("failed import was handed over or not removed", m)
				}
				if ips, err := h.publicIPs.ForServer(ctx, "svc", "101"); err != nil || len(ips) != 0 {
					t.Fatal(ips, err)
				}
				row, err = h.cloud.FindByID(ctx, row.ID)
				if err != nil || row == nil || !serverCreateFailedRow(row) || m.State != "cancelled" {
					t.Fatal(row, m, err)
				}
				fault, _ := row.Data["server"].(map[string]any)["fault"].(map[string]any)
				if fault["message"] != cmp.Or(m.Reason, serverCreateFailed) || strings.Contains(m.Reason, "Go live") || strings.Contains(m.Reason, "staged VM") {
					t.Fatal("missing or operator-only reason", fault)
				}
				if scenario == "slow link" && m.Reason != errImportSourceSlow.Error() {
					t.Fatal(m.Reason)
				}
				if scenario == "dirty" && !strings.Contains(m.Reason, "dirty") {
					t.Fatal(m.Reason)
				}
				if scenario == "newer payload timeout" {
					if j, err := jobs.Get(ctx, m.JobID); err != nil || j.State != "dead" || j.LastError != durablejobs.PayloadTimeout {
						t.Fatal(j, err)
					}
				}
				if scenario == "timeout" && m.Reason != errFileTimeout.Error() {
					t.Fatal(m.Reason)
				}
				if scenario == "disk quota" && m.Reason != errFileQuota.Error() {
					t.Fatal(m.Reason)
				}
				bills(t, 0)
			}
			if len(f.uploads) != 0 {
				t.Fatal("leaked files", f.uploads)
			}
			if held, err := h.pveReserved(ctx, "p", "svc"); err != nil || held != (pveQuotaDemand{}) {
				t.Fatal(held, err)
			}
		})
	}
}

func TestMigrationDiskQuotaIncludesStorageRounding(t *testing.T) {
	m := Migration{Disks: []migrationDisk{{StagingCopy: pve.StagingCopy{Slot: "virtio0", Bytes: 4 << 30}}}}
	if m.diskGiB() != 4 {
		t.Fatal(m.diskGiB())
	}
	m.VM.Disks = map[string]string{"virtio0": "data:disk,size=4100M"}
	if m.diskGiB() != 5 {
		t.Fatal(m.diskGiB())
	}
}
