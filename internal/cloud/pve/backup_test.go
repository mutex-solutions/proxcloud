package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
)

// heldVolumes is a guard over the fake VM's volumes: on the server since before any archive.
func heldVolumes(context.Context, VMConfig, VMConfig) (map[string]RestoreVolume, error) {
	return map[string]RestoreVolume{
		"z:vm-101-disk-0": {Name: "web-scsi0", Since: time.Unix(1, 0)},
		"z:vm-101-disk-1": {Name: "web-scsi1", Since: time.Unix(1, 0)},
	}, nil
}

// backupCluster fakes VM 101 on pve1 (pool tp-p1) with one archive of p1 and one of another project on nas-backup.
type backupCluster struct {
	mu        sync.Mutex // held by every request
	s         *Service
	vzdump    url.Values
	restored  url.Values
	deleted   []string
	stopped   int
	started   int
	cfg       string
	archive   string
	deny      string // the route answering 403
	taskErr   string // what a task ends with, "" = OK
	active    string // the active qmrestore tasks, as JSON
	leftovers string // the VM's volumes on storage z, as JSON
	order     []string
	qmp       string // qmpstatus the VM reports, running when empty
	storeDown bool   // the backup store answers its listing with an error
	replica   int    // how many more listings still show job 101-0 being removed
	afterCfg  string // the config a restore leaves, when it is not what Proxmox makes of the archive (pvetest.Restore)
	backups   string // the archives vzdump made, as JSON rows with a leading comma
	noNotes   bool   // vzdump cannot write the notes, which is a warning of its task
	taskLog   string // the log of every task, as JSON rows
	// groups are the security groups the cluster holds, fw the rules of VM 101's firewall file as it is now, archiveFW
	// the file a restore writes (nil = the archive has none), and startFW what the file said at the last start.
	groups                 []string
	fw, archiveFW, startFW []FirewallRule
	// requestHook optionally observes/answers one fake HTTP request; nil preserves every existing route.
	requestHook func(http.ResponseWriter, *http.Request) bool
	// destroyedAfter is how many archives were gone when the VM was destroyed, -1 while it stands.
	destroyedAfter int
}

func newBackupCluster(t *testing.T) *backupCluster {
	const upid = "UPID:pve1:0:0:0:x:101:u:"
	b := &backupCluster{
		destroyedAfter: -1,
		active:         "[]",
		leftovers:      "[]",
		cfg:            `{"scsi0":"z:vm-101-disk-0,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1","ide2":"z:vm-101-cloudinit,media=cdrom"}`,
		archive:        "scsi0: z:vm-101-disk-0,size=8G\nnet0: virtio=AA:BB,bridge=v1,firewall=1\n#qmdump#map:scsi0:drive-scsi0:z:raw:\n\n[snap]\nscsi5: z:old\n",
	}
	task := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":%q}`, upid) }
	guard := func(route string, next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if b.deny == route {
				http.Error(w, "Permission check failed", http.StatusForbidden)
				return
			}
			next(w, r)
		}
	}
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/nextid": nextIDOf(false),
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("type") == "storage" {
				fmt.Fprint(w, `{"data":[{"type":"storage","storage":"z","node":"pve1","status":"available","maxdisk":100,"disk":1}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","name":"web","status":"running"}]}`)
		},
		"GET /api2/json/storage": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":[{"storage":"z","type":"zfspool","content":"images"}]}`)
		},
		"GET /api2/json/nodes/pve1/storage/z/content": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":%s}`, b.leftovers)
		},
		"POST /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.order = append(b.order, "config "+r.PostForm.Encode())
			task(w, r)
		},
		"GET /api2/json/nodes/pve1/qemu/101/status/current": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":{"status":"running","qmpstatus":%q,"name":"web"}}`, b.qmp)
		},
		"GET /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":%s}`, b.cfg)
		},
		"GET /api2/json/nodes/pve1/qemu/101/pending":  say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/qemu/101/snapshot": say(`{"data":[{"name":"current","description":"You are here!"}]}`),
		"GET /api2/json/nodes/pve1/storage/nas-backup/content": func(w http.ResponseWriter, _ *http.Request) {
			if b.storeDown {
				http.Error(w, "storage 'nas-backup' is not online", http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, `{"data":[
				{"volid":"nas-backup:backup/old","ctime":10,"size":5,"notes":"proxcloud project=p1 server=web"},
				{"volid":"nas-backup:backup/new","ctime":20,"size":6,"notes":"proxcloud project=p1 server=web"},
				{"volid":"nas-backup:backup/theirs","ctime":30,"size":7,"notes":"proxcloud project=p11 server=web"},
				{"volid":"nas-backup:backup/manual","ctime":40,"size":8}`+b.backups+`]}`)
		},
		"POST /api2/json/nodes/pve1/vzdump": guard("vzdump", func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.vzdump = r.PostForm
			notes := strings.ReplaceAll(r.PostForm.Get("notes-template"), "{{guestname}}", "web")
			if b.noNotes {
				notes = ""
			}
			b.backups += fmt.Sprintf(`,{"volid":"nas-backup:backup/vzdump-qemu-101-made.vma.zst","ctime":50,"size":9,"notes":%q}`, notes)
			task(w, r)
		}),
		"GET /api2/json/nodes/pve1/vzdump/extractconfig": guard("extract", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":%q}`, b.archive)
		}),
		"POST /api2/json/nodes/pve1/qemu": guard("restore", func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.restored = r.PostForm
			b.order = append(b.order, "restore")
			if b.afterCfg != "" {
				b.cfg = b.afterCfg
			} else if b.taskErr == "" {
				raw, _ := json.Marshal(pvetest.Restore(101, stringConfig(VMConfig(configOf(b.cfg))), stringConfig(parseVMConf(b.archive))))
				b.cfg = string(raw)
			}
			if b.archiveFW != nil {
				b.fw = slices.Clone(b.archiveFW)
			}
			task(w, r)
		}),
		"GET /api2/json/cluster/replication": func(w http.ResponseWriter, _ *http.Request) {
			if b.replica == 0 {
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			b.replica--
			fmt.Fprint(w, `{"data":[{"id":"101-0","guest":101,"target":"pve2","remove_job":"full"}]}`)
		},
		"DELETE /api2/json/nodes/pve1/qemu/101": func(w http.ResponseWriter, r *http.Request) {
			b.destroyedAfter = len(b.deleted)
			task(w, r)
		},
		"POST /api2/json/nodes/pve1/qemu/101/status/stop": guard("stop", func(w http.ResponseWriter, r *http.Request) {
			b.stopped++
			b.order = append(b.order, "stop")
			task(w, r)
		}),
		"GET /api2/json/nodes/pve1/tasks": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("source") != "active" || r.URL.Query().Get("vmid") != "101" || r.URL.Query().Get("typefilter") != "qmrestore" {
				t.Errorf("task query %v", r.URL.Query())
			}
			fmt.Fprintf(w, `{"data":%s}`, b.active)
		},
		"POST /api2/json/nodes/pve1/qemu/101/status/start": func(w http.ResponseWriter, r *http.Request) {
			b.started++
			b.startFW = slices.Clone(b.fw)
			task(w, r)
		},
		"DELETE /api2/json/nodes/pve1/storage/nas-backup/content/nas-backup:backup/old": guard("delete", func(w http.ResponseWriter, r *http.Request) {
			b.deleted = append(b.deleted, "old")
			b.order = append(b.order, "archive")
			task(w, r)
		}),
		"DELETE /api2/json/nodes/pve1/storage/nas-backup/content/nas-backup:backup/new": func(w http.ResponseWriter, r *http.Request) {
			b.deleted = append(b.deleted, "new")
			task(w, r)
		},
		"DELETE /api2/json/nodes/pve1/storage/nas-backup/content/nas-backup:backup/vzdump-qemu-101-made.vma.zst": guard("delete made", func(w http.ResponseWriter, r *http.Request) {
			b.deleted = append(b.deleted, "made")
			b.backups, b.taskErr = "", ""
			task(w, r)
		}),
		"GET /api2/json/nodes/pve1/tasks/" + upid + "/log": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":[%s]}`, b.taskLog)
		},
		"GET /api2/json/nodes": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":[{"node":"pve2","status":"offline"},{"node":"pve1","status":"online"}]}`)
		},
		"GET /api2/json/pools/tp-p1": say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","vmid":101,"node":"pve1"},{"id":"storage/pve1/z","type":"storage","storage":"z","node":"pve1"}]}}`),
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Query().Get("path")
			reply(w, map[string]any{path: map[string]int{map[string]string{"/storage/nas-backup": "Datastore.AllocateSpace", "/vms/101": "VM.Backup"}[path]: 1}})
		},
		"GET /api2/json/nodes/pve1/storage":                    say(`{"data":[{"storage":"nas-backup","active":1,"enabled":1}]}`),
		"GET /api2/json/nodes/pve2/storage":                    say(`{"data":[{"storage":"nas-backup","active":0,"enabled":1}]}`),
		"GET /api2/json/nodes/pve2/storage/nas-backup/content": say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/tasks/" + upid + "/status": func(w http.ResponseWriter, _ *http.Request) {
			if b.taskErr != "" {
				fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, b.taskErr)
				return
			}
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
		},
	}
	const rules = "/api2/json/nodes/pve1/qemu/101/firewall/rules"
	routes["GET /api2/json/cluster/firewall/groups"] = func(w http.ResponseWriter, _ *http.Request) {
		rows := []FirewallGroup{}
		for _, g := range b.groups {
			rows = append(rows, FirewallGroup{Group: g, Comment: "st:p1:" + g})
		}
		reply(w, rows)
	}
	routes["GET /api2/json/cluster/firewall/ipset"] = func(w http.ResponseWriter, _ *http.Request) { reply(w, []any{}) }
	routes["GET "+rules] = func(w http.ResponseWriter, _ *http.Request) {
		rows := slices.Clone(b.fw)
		for i := range rows {
			rows[i].Pos, rows[i].Digest = i, fmt.Sprint(len(rows))
		}
		reply(w, rows)
	}
	routes["POST "+rules] = func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f := r.PostForm
		rule := FirewallRule{Type: f.Get("type"), Action: f.Get("action"), Iface: f.Get("iface"), Comment: f.Get("comment")}
		if f.Get("enable") == "1" {
			rule.Enable = 1
		}
		b.fw = append([]FirewallRule{rule}, b.fw...)
		reply(w, nil)
	}
	for pos := range 8 {
		routes[fmt.Sprintf("DELETE %s/%d", rules, pos)] = func(w http.ResponseWriter, _ *http.Request) {
			b.fw = slices.Delete(b.fw, pos, pos+1)
			reply(w, nil)
		}
		routes[fmt.Sprintf("PUT %s/%d", rules, pos)] = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.fw = putRule(b.fw, pos, r.PostForm)
			reply(w, nil)
		}
	}
	for path, route := range routes {
		routes[path] = func(w http.ResponseWriter, r *http.Request) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.requestHook != nil && b.requestHook(w, r) {
				return
			}
			route(w, r)
		}
	}
	_, c := fakePVE(t, routes)
	b.s = &Service{C: c, ServiceID: "svc", PoolPrefix: "tp-"}
	return b
}

// putRule is Proxmox's update of a rule: a move ignores every setting, and a setting that is not sent stays.
func putRule(rules []FirewallRule, pos int, f url.Values) []FirewallRule {
	r := rules[pos]
	if f.Get("moveto") != "" {
		to, _ := strconv.Atoi(f.Get("moveto"))
		rules = slices.Delete(rules, pos, pos+1)
		if to > pos {
			to--
		}
		return slices.Insert(rules, to, r)
	}
	for key, field := range map[string]*string{"iface": &r.Iface, "comment": &r.Comment} {
		if f.Has(key) {
			*field = f.Get(key)
		}
		if slices.Contains(strings.Split(f.Get("delete"), ","), key) {
			*field = ""
		}
	}
	if f.Has("enable") {
		r.Enable, _ = strconv.Atoi(f.Get("enable"))
	}
	rules[pos] = r
	return rules
}

func configOf(raw string) VMConfig {
	cfg := VMConfig{}
	_ = json.Unmarshal([]byte(raw), &cfg)
	return cfg
}

func stringConfig(cfg VMConfig) map[string]string {
	out := map[string]string{}
	for k := range cfg {
		out[k] = cfg.Str(k)
	}
	return out
}

func wantConflict(t *testing.T, err error, part string) {
	t.Helper()
	var ce *ConflictError
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, part) {
		t.Fatalf("want a conflict with %q, got %v", part, err)
	}
}

var goodStore = StorageCapability{Shared: true, Content: []string{"backup"}, Nodes: map[string]StorageNodeState{"pve1": {Active: true, Total: 100 << 30, Avail: 90 << 30}}}

func TestBackupOwnership(t *testing.T) {
	b := newBackupCluster(t)
	ctx := context.Background()
	got, err := b.s.ListServerBackups(ctx, "p1", "101", "nas-backup")
	if err != nil || len(got) != 2 || got[0].ID != "nas-backup:backup/new" || got[1].SizeBytes != 5 {
		t.Fatalf("only this project's archives, newest first: %+v %v", got, err)
	}
	for _, id := range []string{"nas-backup:backup/theirs", "nas-backup:backup/manual", "nas-backup:backup/none", ""} {
		var del, res *NotFoundError
		_, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", id, heldVolumes)
		if derr := b.s.DeleteServerBackup(ctx, "p1", "101", "nas-backup", id); !errors.As(derr, &del) || !errors.As(err, &res) {
			t.Fatalf("backup %q is not this server's: want not found, got delete %v, restore %v", id, derr, err)
		}
	}
	if b.stopped != 0 || b.restored != nil || len(b.deleted) != 0 {
		t.Fatalf("a foreign archive must touch nothing: %+v", b)
	}
	// A VM in another project's pool does not resolve at all.
	if _, err := b.s.ListServerBackups(ctx, "p2", "101", "nas-backup"); err == nil {
		t.Fatal("another project's server must not resolve")
	}
	if err := b.s.CreateServerBackup(ctx, "p2", "101", "nas-backup", goodStore, 10); err == nil || b.vzdump != nil {
		t.Fatalf("another project's server must not be backed up: %v", err)
	}
	if err := b.s.DeleteServerBackup(ctx, "p2", "101", "nas-backup", "nas-backup:backup/old"); err == nil || len(b.deleted) != 0 {
		t.Fatalf("another project's archive must not go: %v", err)
	}
}

// On a store that two clusters share, both have a server 101 of the same project. Each one's archives name its provider,
// and neither lists, restores or deletes the other's. An older archive needs the server's UUID instead.
func TestBackupsOfTheOtherClusterOnASharedStore(t *testing.T) {
	ctx := context.Background()
	shared := func(t *testing.T) *backupCluster {
		b := newBackupCluster(t)
		b.s.CheckBackupUUID = true
		b.cfg = `{"smbios1":"uuid=11111111-1111-4111-8111-000000000101"}`
		b.archive = "smbios1: uuid=11111111-1111-4111-8111-000000000101\n"
		b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content") {
				return false
			}
			fmt.Fprint(w, `{"data":[
				{"volid":"nas-backup:backup/old","ctime":10,"size":5,"notes":"proxcloud project=p1 server=web"},
				{"volid":"nas-backup:backup/new","ctime":20,"size":6,"notes":"proxcloud project=p1 service=svc server=web"},
				{"volid":"nas-backup:backup/theirs","ctime":30,"size":7,"notes":"proxcloud project=p1 service=svc2 server=web"}]}`)
			return true
		}
		return b
	}
	b := shared(t)
	got, err := b.s.ListServerBackups(ctx, "p1", "101", "nas-backup")
	if err != nil || len(got) != 2 || got[0].ID != "nas-backup:backup/new" || got[1].ID != "nas-backup:backup/old" {
		t.Fatalf("list: %+v %v, want this cluster's archive and the one that names none", got, err)
	}
	var notFound *NotFoundError
	if _, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/theirs", heldVolumes); !errors.As(err, &notFound) || b.stopped != 0 {
		t.Fatalf("restore of the other cluster's archive: %v, %d stops", err, b.stopped)
	}
	for _, id := range []string{"", "broken", "00000000-0000-0000-0000-000000000000"} {
		b := shared(t)
		b.cfg = `{"smbios1":"uuid=` + id + `"}`
		b.archive = "smbios1: uuid=" + id + "\n"
		if err := b.s.DeleteServerBackups(ctx, "p1", "101", "nas-backup"); err != nil || !slices.Equal(b.deleted, []string{"new"}) {
			t.Errorf("unusable UUID %q: deleted %v, want only the stamped backup: %v", id, b.deleted, err)
		}
	}
	for name, remove := range map[string]func(*Service) error{
		"server":  func(s *Service) error { return s.DeleteServerBackups(ctx, "p1", "101", "nas-backup") },
		"project": func(s *Service) error { return s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup") },
	} {
		b := shared(t) // a delete of theirs finds no route and fails
		if err := remove(b.s); err != nil || len(b.deleted) != 2 {
			t.Fatalf("delete with the %s: %v, gone %v, want this cluster's two", name, err, b.deleted)
		}
	}
}

func TestRetryVerifiedLegacyBackupAfterRestoreFailure(t *testing.T) {
	const (
		old         = "nas-backup:backup/old"
		original    = "11111111-1111-4111-8111-000000000101"
		replacement = "11111111-1111-4111-8111-000000000102"
	)
	ctx := context.Background()
	b := newBackupCluster(t)
	b.s.CheckBackupUUID = true // two providers share the backup store and the VM number
	b.cfg = `{"name":"web","smbios1":"uuid=` + original + `"}`
	b.archive = "smbios1: uuid=" + original + "\n"
	b.afterCfg = `{"memory":"128"}`
	var saved string
	b.s.SaveBackupRestoreProof = func(_ context.Context, proof string) error {
		saved = proof
		return nil
	}
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/qemu") {
			if saved == "" {
				t.Error("the verified archive must be recorded before the restore is sent")
			}
			b.taskErr = "restore interrupted"
		}
		return false
	}
	_, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", old, heldVolumes)
	wantConflict(t, err, "failed and its disks are gone")

	// A new request reads the recorded proof, not any state left on the previous service.
	retry := &Service{C: b.s.C, ServiceID: b.s.ServiceID, PoolPrefix: b.s.PoolPrefix, CheckBackupUUID: true, BackupRestoreProof: saved}
	list := func(s *Service, want ...string) {
		t.Helper()
		got, err := s.ListServerBackups(ctx, "p1", "101", "nas-backup")
		ids := []string{}
		for _, a := range got {
			ids = append(ids, a.ID)
		}
		if err != nil || !slices.Equal(ids, want) {
			t.Errorf("listed %v, want %v: %v", ids, want, err)
		}
	}
	list(b.s)        // no verified restore record
	list(retry, old) // the other archive has a matching UUID but was never verified for this restore
	retry.SaveBackupRestoreProof = b.s.SaveBackupRestoreProof
	const stamped = "nas-backup:backup/stamped"
	b.taskErr = ""
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content"):
			fmt.Fprint(w, `{"data":[
				{"volid":"nas-backup:backup/old","ctime":10,"size":5,"notes":"proxcloud project=p1 server=web"},
				{"volid":"nas-backup:backup/stamped","ctime":30,"size":7,"notes":"proxcloud project=p1 service=svc server=web"}]}`)
			return true
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/qemu"):
			b.taskErr = "restore interrupted"
		}
		return false
	}
	_, err = retry.RestoreServerBackup(ctx, "p1", "101", "nas-backup", stamped, heldVolumes)
	wantConflict(t, err, "failed and its disks are gone")
	if saved != retry.BackupRestoreProof {
		t.Fatal("a failed stamped restore discarded the verified legacy archive")
	}
	retry.BackupRestoreProof = saved // reload the value written by the stamped restore request
	list(retry, stamped, old)
	b.requestHook = nil
	b.cfg = `{"name":"web","memory":"128"}`
	list(retry) // lacking a UUID does not mean a VM is cut down
	b.cfg = `{"memory":"128"}`
	b.restored, b.taskErr, b.afterCfg = nil, "", `{"name":"web","smbios1":"uuid=`+original+`"}`
	if _, err := retry.RestoreServerBackup(ctx, "p1", "101", "nas-backup", old, heldVolumes); err != nil || b.restored.Get("archive") != old {
		t.Fatalf("retry: %v, request %v", err, b.restored)
	}

	if saved != "" {
		t.Fatal("a successful restore must clear its recovery proof")
	}

	// Even the same storage volume ID is not proof when it holds a backup of another server.
	refused := func() {
		t.Helper()
		list(retry)
		b.restored = nil
		var notFound *NotFoundError
		if _, err := retry.RestoreServerBackup(ctx, "p1", "101", "nas-backup", old, heldVolumes); !errors.As(err, &notFound) || b.restored != nil {
			t.Errorf("wrong server archive: restore %v, err %v", b.restored, err)
		}
	}
	b.cfg = `{"memory":"128"}`
	b.archive = "smbios1: uuid=" + replacement + "\n"
	refused()
	b.cfg = `{"name":"another","smbios1":"uuid=` + replacement + `"}`
	b.archive = "smbios1: uuid=" + original + "\n"
	refused()

	b.cfg = `{"name":"web","smbios1":"uuid=` + original + `"}`
	unavailable := errors.New("restore proof store unavailable")
	b.s.SaveBackupRestoreProof = func(context.Context, string) error { return unavailable }
	if _, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", old, heldVolumes); !errors.Is(err, unavailable) || b.restored != nil {
		t.Fatalf("failed proof write: restore %v, err %v", b.restored, err)
	}
}

func TestRestoreRechecksLegacyBackupBeforeDispatch(t *testing.T) {
	const (
		old         = "nas-backup:backup/old"
		original    = "11111111-1111-4111-8111-000000000101"
		replacement = "11111111-1111-4111-8111-000000000102"
	)
	for _, change := range []string{"VM", "VM and archive"} {
		t.Run(change, func(t *testing.T) {
			b := newBackupCluster(t)
			b.s.CheckBackupUUID = true
			b.cfg = `{"name":"web","smbios1":"uuid=` + original + `"}`
			b.archive = "smbios1: uuid=" + original + "\n"
			reads := 0
			b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/vzdump/extractconfig") && r.URL.Query().Get("volume") == old {
					reads++
					if reads == 2 { // the first read established ownership; now the restore extracts the archive
						b.cfg = `{"name":"web","smbios1":"uuid=` + replacement + `"}`
						if change == "VM and archive" {
							b.archive = "smbios1: uuid=" + replacement + "\n"
						}
					}
				}
				return false
			}
			var notFound *NotFoundError
			if _, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", old, heldVolumes); !errors.As(err, &notFound) || b.restored != nil {
				t.Fatalf("changed %s: restore %v, err %v", change, b.restored, err)
			}
		})
	}
}

func TestCreateServerBackup(t *testing.T) {
	b := newBackupCluster(t)
	ctx := context.Background()
	if err := b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", goodStore, 10); err != nil {
		t.Fatal(err)
	}
	if b.vzdump.Get("notes-template") != "proxcloud project=p1 service=svc server={{guestname}}" || b.vzdump.Get("storage") != "nas-backup" || b.vzdump.Get("vmid") != "101" {
		t.Fatalf("%v", b.vzdump)
	}
	if b.vzdump.Get("remove") != "0" || b.vzdump.Has("prune-backups") {
		t.Fatalf("the store's retention must not touch tenant archives: %v", b.vzdump)
	}
	b.vzdump = nil
	local := goodStore
	local.Shared = false
	wantConflict(t, b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", local, 10), "shared")
	images := goodStore
	images.Content = []string{"images"}
	wantConflict(t, b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", images, 10), "backup content")
	full := goodStore
	full.Nodes = map[string]StorageNodeState{"pve1": {Active: true, Total: 100 << 30, Avail: 12 << 30}}
	wantConflict(t, b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", full, 10), "no room")
	if b.vzdump != nil {
		t.Fatalf("a refused backup must not start: %v", b.vzdump)
	}
	b.deny = "vzdump"
	wantConflict(t, b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", goodStore, 10), "VM.Backup")
}

func TestCreateServerBackupRefusesUnavailableStorage(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		nodes         map[string]StorageNodeState
	}{
		{name: "inactive on every node", message: "active on at least one node", nodes: map[string]StorageNodeState{"pve1": {}}},
		{name: "active only on another node", message: "not available on this server's node", nodes: map[string]StorageNodeState{"pve2": {Active: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBackupCluster(t)
			store := goodStore
			store.Nodes = tc.nodes
			wantConflict(t, b.s.CreateServerBackup(context.Background(), "p1", "101", "nas-backup", store, 10), tc.message)
			if b.vzdump != nil {
				t.Fatal("a refused backup started")
			}
		})
	}
}

// A restore brings back the archive's tags, and those of a protection since removed would bring back its bill line.
func TestRestoreKeepsProtectionTags(t *testing.T) {
	b := newBackupCluster(t)
	b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1","tags":"proxcloud"}`
	b.afterCfg = `{"scsi0":"z:vm-101-disk-0,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1","tags":"pc-protected;pc-p-9;proxcloud"}`
	if _, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(b.order, "config tags=proxcloud") {
		t.Fatalf("order %v", b.order)
	}
}

// pvesr removes a replica from the VM's config as it is then, so the volumes move only once it has.
func TestRetireServerWaitsForTheReplica(t *testing.T) {
	defer func(d time.Duration) { replicaRemovePoll = d }(replicaRemovePoll)
	replicaRemovePoll = time.Millisecond
	b := newBackupCluster(t)
	b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","scsi1":"z:vm-101-disk-1,size=4G"}` // moving the disk finds no route
	b.replica = 3
	if _, err := b.s.RetireServer(context.Background(), "p1", "101", "nas-backup", true); err == nil || !strings.Contains(err.Error(), "keep the server's volumes") {
		t.Fatalf("got %v", err)
	}
	if b.replica != 0 {
		t.Fatalf("volumes moved with the replica still there, %d listings early", b.replica)
	}
}

func wantRestoreRefused(t *testing.T, b *backupCluster, part string) {
	t.Helper()
	_, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
	wantConflict(t, err, part)
}

func TestRestoreServerBackup(t *testing.T) {
	b := newBackupCluster(t)
	ctx := context.Background()
	at, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
	if err != nil || at.Unix() != 10 {
		t.Fatal(at, err)
	}
	if b.restored.Get("archive") != "nas-backup:backup/old" || b.restored.Get("force") != "1" || b.restored.Get("vmid") != "101" {
		t.Fatalf("%v", b.restored)
	}
	if b.stopped != 1 || b.started != 1 {
		t.Fatalf("a running server comes back running: stop %d start %d", b.stopped, b.started)
	}

	// A paused server has to stop as well, or PVE refuses to restore over it, and it does not come back running.
	b = newBackupCluster(t)
	b.qmp = "paused"
	if _, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes); err != nil {
		t.Fatal(err)
	}
	if b.stopped != 1 || b.started != 0 {
		t.Fatalf("paused: stop %d start %d", b.stopped, b.started)
	}

	// Without the privilege: refused at the config read, and the server was not even stopped.
	b = newBackupCluster(t)
	b.deny = "extract"
	wantRestoreRefused(t, b, "VM.Backup")
	if b.stopped != 0 || b.restored != nil {
		t.Fatalf("nothing may change: %+v", b)
	}

	// Refused by the restore itself: the server goes back up.
	b = newBackupCluster(t)
	b.deny = "restore"
	wantRestoreRefused(t, b, "VM.Backup")
	if b.stopped != 1 || b.started != 1 {
		t.Fatalf("stop %d start %d", b.stopped, b.started)
	}

	// A disk the archive lacks would be destroyed.
	b = newBackupCluster(t)
	b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","scsi1":"z:vm-101-disk-1,size=4G","net0":"virtio=AA:BB,bridge=v1"}`
	wantRestoreRefused(t, b, "web-scsi1")
	b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","unused0":"z:vm-101-disk-1","net0":"virtio=AA:BB,bridge=v1"}`
	wantRestoreRefused(t, b, "web-scsi1")
	b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","net0":"virtio=CC:DD,bridge=v1"}`
	wantRestoreRefused(t, b, "network interfaces")
	if b.stopped != 0 || b.restored != nil {
		t.Fatalf("a refused restore changes nothing: %+v", b)
	}

	b = newBackupCluster(t)
	if cfg := parseVMConf(b.archive); cfg["scsi5"] != nil || cfg["scsi0"] == nil {
		t.Fatalf("a snapshot's section is not the current config: %+v", cfg)
	}
}

// The archive has scsi1=V1. V1 left, and V2 took its slot: all the forms of that must refuse by name.
func TestRestoreConflictVolumeIdentity(t *testing.T) {
	const archivedAt = 1000
	before, after, later := time.Unix(archivedAt-5, 0), time.Unix(archivedAt+5, 0), time.Unix(archivedAt+9, 0)
	archive := parseVMConf("scsi0: z:vm-101-disk-0,size=8G\nscsi1: z:vm-101-disk-1,size=4G\nscsi2: z:vm-101-disk-2,backup=0,size=4G\n")
	boot := map[string]any{"scsi0": "z:vm-101-disk-0,size=8G"}
	with := func(kv ...string) VMConfig {
		cfg := VMConfig{}
		for k, v := range boot {
			cfg[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			cfg[kv[i]] = kv[i+1]
		}
		return cfg
	}
	for _, tt := range []struct {
		name string
		cur  VMConfig
		vols map[string]RestoreVolume
		want string // part of the refusal, "" = allowed
	}{
		{"same volume, row older than the backup", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-data", Since: before}}, ""},
		{"same volume in another slot", with("scsi7", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-data", Since: before}}, ""},
		{"other volid on the archive's slot", with("scsi1", "z:vm-101-disk-3,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-3": {Name: "new-data", Since: before}}, "new-data"},
		{"PVE reused the name for a disk made after the backup", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "new-data", Since: after}}, "new-data"},
		{"a disk the portal has no row for", with("scsi1", "z:vm-101-disk-1,size=4G"), nil, "scsi1"},
		{"a disk with backup=0 is not in the archive", with("scsi2", "z:vm-101-disk-2,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-2": {Name: "scratch", Since: before}}, "scratch"},
		{"a detached disk stays refused", with("unused0", "z:vm-101-disk-1"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-data", Since: before}}, "web-data"},
		{"the boot disk rolls back, even rebuilt", VMConfig{"scsi0": "z:vm-101-disk-9,size=8G"}, nil, ""},
		{"a boot disk the archive lacks", with("virtio0", "z:vm-101-disk-8,size=8G"), nil, "virtio0"},
		// V1 left after the backup, and a disk retyped onto this storage took its name: the row follows the disk and is old,
		// so only the time it took the name tells them apart (pveRestoreVolumes dates it from the retype).
		{"a disk retyped into a name the archive holds", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "moved-in", Since: before, NamedSince: &after}}, "moved-in"},
		// An earlier restore gave V1 another name. The backup is from before it, and names V1 as it was called then.
		{"a disk that a restore renamed", with("scsi1", "z:vm-101-disk-5,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-5": {Name: "web-data", Since: before, NamedSince: &after,
				Former: []cloud.FormerID{{ExternalID: "z:vm-101-disk-1", Until: after}}}}, ""},
		{"a disk that a restore gave the name of another one in the archive", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-other", Since: before, NamedSince: &after,
				Former: []cloud.FormerID{{ExternalID: "z:vm-101-disk-7", Until: after}}}}, "web-other"},
		{"a disk that was retyped after the backup and then renamed", with("scsi1", "z:vm-101-disk-5,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-5": {Name: "moved-in", Since: before, NamedSince: &later,
				Former: []cloud.FormerID{{ExternalID: "z:vm-101-disk-1", From: &after, Until: later}}}}, "moved-in"},
		// The server was moved: V1 had one name until then, and the portal knows the other one only from later. With both names
		// in the backup, neither says which disk is V1.
		{"a backup from between a move and its match", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-data", Since: before, NamedSince: &after,
				Former: []cloud.FormerID{{ExternalID: "z:vm-101-disk-1", Until: time.Unix(archivedAt-1, 0)}}}}, "cannot tell which disk of the backup"},
		// A restore brought V1 back from this backup, or from an older one: of the time between that one and its row nothing
		// is known, and another disk can have had its name.
		{"a disk that a restore brought back from this backup", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-data", Since: time.Unix(archivedAt, 0), Created: after}}, ""},
		{"a disk that a restore brought back from an older backup", with("scsi1", "z:vm-101-disk-1,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "web-back", Since: before, Created: after}}, "web-back"},
		{"and that a later restore renamed", with("scsi1", "z:vm-101-disk-5,size=4G"),
			map[string]RestoreVolume{"z:vm-101-disk-5": {Name: "web-back", Since: before, Created: after, NamedSince: &later,
				Former: []cloud.FormerID{{ExternalID: "z:vm-101-disk-1", Until: later}}}}, "web-back"},
		{"what a failed restore left: no NICs to compare, nothing to lose", VMConfig{"memory": "128"}, nil, ""},
		{"and with its leftovers listed", VMConfig{"memory": "128", "unused0": "z:vm-101-disk-0"}, nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := restoreConflict(tt.cur, archive, archivedAt, tt.vols)
			if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// A boot disk is let through only when the archive brings a boot disk back on its slot: a slot that is only named in the
// archive's config (backup=0), or that held a data disk then, is no copy of it.
func TestRestoreConflictBootDisk(t *testing.T) {
	cur := parseVMConf("boot: order=sata0\nsata0: z:vm-101-disk-9,size=8G\n")
	for _, tt := range []struct{ name, archive, want string }{
		{"rebuilt since", "boot: order=sata0\nsata0: z:vm-101-disk-0,size=8G\n", ""},
		{"left out of the backup", "boot: order=sata0\nsata0: z:vm-101-disk-9,backup=0,size=8G\nscsi1: z:vm-101-disk-1,size=4G\n", "sata0"},
		{"the slot held a data disk", "boot: order=scsi0\nscsi0: z:vm-101-disk-0,size=8G\nsata0: z:vm-101-disk-1,size=4G\n", "sata0"},
	} {
		got := restoreConflict(cur, parseVMConf(tt.archive), 1000, nil)
		if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestRestoreGuard(t *testing.T) {
	ctx := context.Background()
	// A quota refusal arrives as is, with nothing stopped.
	b := newBackupCluster(t)
	refused := errors.New("quota")
	_, err := b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/old", func(context.Context, VMConfig, VMConfig) (map[string]RestoreVolume, error) {
		return nil, refused
	})
	if !errors.Is(err, refused) || b.stopped != 0 || b.restored != nil {
		t.Fatalf("%v stopped=%d restored=%v", err, b.stopped, b.restored)
	}
	// What changed while the server stopped refuses too, and the server comes back.
	b = newBackupCluster(t)
	calls := 0
	_, err = b.s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/old", func(ctx context.Context, cur, a VMConfig) (map[string]RestoreVolume, error) {
		if calls++; calls == 2 {
			return nil, refused
		}
		return heldVolumes(ctx, cur, a)
	})
	if !errors.Is(err, refused) || b.restored != nil || b.stopped != 1 || b.started != 1 {
		t.Fatalf("%v restored=%v stop %d start %d", err, b.restored, b.stopped, b.started)
	}
}

func TestRestoreDemand(t *testing.T) {
	cur := VMConfig{"cores": float64(2), "memory": "2048", "scsi0": "z:a,size=8G", "scsi1": "z:b,size=4G"}
	archive := parseVMConf("cores: 4\nsockets: 2\nmemory: current=8192\nscsi0: z:a,size=8G\nscsi1: z:c,size=20G\nscsi2: z:d,backup=0,size=100G\nunused0: z:e\n")
	if v, r, d := RestoreDemand(cur, archive); v != 6 || r != 6144 || d != 16 {
		t.Fatalf("vcpus %d ram %d disk %d", v, r, d)
	}
	if v, r, d := RestoreDemand(archive, cur); v != -6 || r != -6144 || d != -116 {
		t.Fatalf("a smaller archive frees: vcpus %d ram %d disk %d", v, r, d)
	}
}

// A retry first frees what a killed restore left on the storage, or the restore fails on those volumes. The token can only
// do that by listing the volume as a detached disk and dropping the entry.
func TestRestoreRetryPurgesLeftovers(t *testing.T) {
	retry := func(b *backupCluster) error {
		_, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", func(context.Context, VMConfig, VMConfig) (map[string]RestoreVolume, error) {
			return nil, nil
		})
		return err
	}
	b := newBackupCluster(t)
	b.cfg = `{"memory":"128","unused0":"z:vm-101-disk-0"}`
	b.leftovers = `[{"volid":"z:vm-101-cloudinit"}]`
	if err := retry(b); err != nil {
		t.Fatal(err)
	}
	want := []string{"stop", "config delete=unused0", "config unused0=z%3Avm-101-cloudinit", "config delete=unused0", "restore"}
	if strings.Join(b.order, "|") != strings.Join(want, "|") {
		t.Fatalf("%v", b.order)
	}
	// Never under a restore still running: those volumes are its own.
	b = newBackupCluster(t)
	b.cfg = `{"memory":"128"}`
	b.leftovers = `[{"volid":"z:vm-101-disk-0"}]`
	b.active = `[{"upid":"u","type":"qmrestore","id":"101","status":"running"}]`
	wantConflict(t, retry(b), "being restored")
	if b.restored != nil || strings.Contains(strings.Join(b.order, "|"), "config") {
		t.Fatalf("%v", b.order)
	}
	// A VM that is not cut down has no leftovers to look for.
	b = newBackupCluster(t)
	b.leftovers = `[{"volid":"z:vm-101-other"}]`
	if _, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes); err != nil {
		t.Fatal(err)
	}
	if strings.Join(b.order, "|") != "stop|restore" {
		t.Fatalf("%v", b.order)
	}
}

func TestRestoreDemandOver(t *testing.T) {
	archive := parseVMConf("cores: 2\nmemory: 2048\nscsi0: z:a,size=8G\nscsi1: z:b,size=4G\n")
	if v, r, d := RestoreDemandOver(2, 2048, 12, archive); v != 0 || r != 0 || d != 0 {
		t.Fatalf("rows still counting the server: %d %d %d", v, r, d)
	}
	if v, r, d := RestoreDemandOver(1, 128, 0, archive); v != 1 || r != 1920 || d != 12 {
		t.Fatalf("rows gone: %d %d %d", v, r, d)
	}
}

// How a restore ended is read off the server. A task can fail before Proxmox touches a disk, and then the server is whole.
func TestRestoreTaskFails(t *testing.T) {
	const cutDown, noDisk = `{"memory":"128"}`, `{"name":"web","net0":"virtio=AA:BB,bridge=v1,firewall=1"}`
	config := func(gen, disk string) string {
		return `{"name":"web","vmgenid":"` + gen + `","scsi0":"z:vm-101-` + disk + `,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1"}`
	}
	for _, tt := range []struct {
		name     string
		cfg      string // before
		after    string // what the restore left
		taskErr  string
		lost     bool // nobody can read the task any more
		unread   bool // only restoreEnd can read the restored config
		running  bool // and it is still in the list of the tasks that run
		end      cloud.RestoreEnd
		message  string
		restarts bool
	}{
		{name: "before it touched a disk", cfg: config("g1", "disk-0"), taskErr: "storage 'old' does not exist", end: cloud.RestoreNotBegun, message: "failed before it changed anything", restarts: true},
		{name: "the same without a vmgenid", taskErr: "storage 'old' does not exist", end: cloud.RestoreNotBegun, message: "failed before it changed anything", restarts: true},
		{name: "after it freed the disks", cfg: config("g1", "disk-0"), after: cutDown, taskErr: "no space left", end: cloud.RestoreLostDisks, message: "Restore a backup again"},
		{name: "with other disks", cfg: config("g1", "disk-0"), after: config("g2", "disk-1"), taskErr: "interrupted by signal", message: "does not know how the restore"},
		{name: "the answer lost, restored", cfg: config("g1", "disk-0"), after: config("g2", "disk-0"), lost: true, end: cloud.RestoreDone, restarts: true},
		{name: "the answer lost, config unreadable after confirmation", cfg: config("g1", "disk-0"), after: config("g2", "disk-0"), lost: true, unread: true, end: cloud.RestoreDone, message: "could not yet match its volumes"},
		{name: "the answer lost, nothing done", cfg: config("g1", "disk-0"), after: config("g1", "disk-0"), lost: true, end: cloud.RestoreNotBegun, message: "failed before it changed anything", restarts: true},
		{name: "the answer lost, no vmgenid to tell", after: config("", "disk-0"), lost: true, message: "does not know how the restore"},
		{name: "a retry with no disks, the answer lost, restored", cfg: cutDown, after: config("g2", "disk-0"), lost: true, end: cloud.RestoreDone, restarts: true},
		{name: "the same from a backup without a vmgenid", cfg: cutDown, after: config("", "disk-0"), lost: true, end: cloud.RestoreDone, restarts: true},
		{name: "a retry with no disks, the answer lost, nothing done", cfg: cutDown, after: cutDown, lost: true, end: cloud.RestoreLostDisks, message: "Restore a backup again"},
		{name: "no disk before, the answer lost, nothing done", cfg: noDisk, after: noDisk, lost: true, end: cloud.RestoreNotBegun, message: "failed before it changed anything", restarts: true},
		{name: "the answer lost, still running", cfg: config("g1", "disk-0"), after: cutDown, lost: true, running: true, message: "does not know how the restore"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newBackupCluster(t)
			if tt.cfg != "" {
				b.cfg = tt.cfg
			}
			if tt.name == "the answer lost, no vmgenid to tell" {
				b.cfg = config("", "disk-0")
			}
			b.afterCfg = tt.after
			posted, read := false, false
			b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case tt.unread && b.restored != nil && strings.HasSuffix(r.URL.Path, "/config"):
					if read {
						http.Error(w, "config unavailable", http.StatusForbidden)
						return true
					}
					read = true
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/nodes/pve1/qemu"):
					posted = true
					b.taskErr = tt.taskErr
					if tt.running {
						b.active = `[{"upid":"u","type":"qmrestore","id":"101","status":"running"}]`
					}
				case posted && tt.lost && strings.Contains(r.URL.Path, "/tasks/UPID"):
					posted = false
					http.Error(w, "no such task", http.StatusInternalServerError)
					return true
				case strings.HasSuffix(r.URL.Path, "/status/start"):
					b.taskErr = ""
				}
				return false
			}
			end := cloud.RestoreUnknown
			b.s.FinishRestoreVolumes = func(_ context.Context, how cloud.RestoreEnd, _ VMConfig, _ bool) error {
				end = how
				return nil
			}
			at, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
			if tt.message != "" {
				wantConflict(t, err, tt.message)
			} else if err != nil {
				t.Fatal(err)
			}
			if at.IsZero() != (tt.end != cloud.RestoreDone) || end != tt.end || (b.started == 1) != tt.restarts {
				t.Fatalf("restored at %v, volumes settled as %v (want %v), started %d", at, end, tt.end, b.started)
			}
		})
	}
}

// What the portal hands on before the restore: where each volume is in the archive. The disks have other names after it.
func TestRestoreSaysWhichSlotAVolumeHas(t *testing.T) {
	b := newBackupCluster(t)
	// Attached in the other order than they were made: disk-2 on scsi1, disk-1 on scsi2.
	b.cfg = `{"name":"web","vmgenid":"g1","scsi0":"z:vm-101-disk-0,size=8G","scsi1":"z:vm-101-disk-2,size=4G","scsi2":"z:vm-101-disk-1,size=4G","net0":"virtio=AA:BB,bridge=v1"}`
	b.archive = "name: web\nvmgenid: g0\nscsi0: z:vm-101-disk-0,size=8G\nscsi1: z:vm-101-disk-2,size=4G\nscsi2: z:vm-101-disk-1,size=4G\nnet0: virtio=AA:BB,bridge=v1\n"
	var slots map[string]string
	var after map[string]cloud.RestoredDisk
	b.s.FenceRestoreVolumes = func(_ context.Context, rec cloud.VolumeRestore, slotOf map[string]string) error {
		if b.restored != nil || rec.GenID != "g1" || rec.Disks["scsi1"] != "z:vm-101-disk-2" {
			t.Errorf("recorded %+v, after the restore: %v", rec, b.restored != nil)
		}
		slots = slotOf
		return nil
	}
	b.s.FinishRestoreVolumes = func(_ context.Context, _ cloud.RestoreEnd, cfg VMConfig, _ bool) error {
		after = RestoredDisks(cfg)
		return nil
	}
	old := time.Unix(1, 0)
	if _, err := b.s.RestoreServerBackup(t.Context(), "p1", "101", "nas-backup", "nas-backup:backup/old", func(context.Context, VMConfig, VMConfig) (map[string]RestoreVolume, error) {
		return map[string]RestoreVolume{"z:vm-101-disk-1": {Name: "a", Since: old}, "z:vm-101-disk-2": {Name: "b", Since: old}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(slots, map[string]string{"z:vm-101-disk-0": "scsi0", "z:vm-101-disk-2": "scsi1", "z:vm-101-disk-1": "scsi2"}) {
		t.Fatalf("slots %v", slots)
	}
	if after["scsi1"].VolID != "z:vm-101-disk-1" || after["scsi2"].VolID != "z:vm-101-disk-2" {
		t.Fatalf("the fake must name the disks in slot order: %v", after)
	}
}

// A backup whose task only warned is a backup, if its archive carries the project's notes: writing them is what warned.
func TestCreateServerBackupWithWarnings(t *testing.T) {
	b := newBackupCluster(t)
	b.taskErr = "WARNINGS: 1"
	if err := b.s.CreateServerBackup(t.Context(), "p1", "101", "nas-backup", goodStore, 10); err != nil {
		t.Fatal(err)
	}
	// Without them nobody could list, count or delete the archive, so it goes. Only the task's log says which one it is: the
	// operator's own ("manual") has no notes either, and every delete but that of "made" has no route.
	const named = `{"n":1,"t":"INFO: starting new backup job: vzdump 101"},{"n":2,"t":"INFO: creating vzdump archive '/mnt/pve/nas-backup/dump/vzdump-qemu-101-made.vma.zst'"}`
	for name, tc := range map[string]struct {
		log, deny string
		deleted   []string
	}{
		"named by its task":     {log: named, deleted: []string{"made"}},
		"the delete is refused": {log: named, deny: "delete made"},
		"not named":             {log: `{"n":1,"t":"INFO: starting new backup job: vzdump 101"}`},
		"another server's":      {log: strings.ReplaceAll(named, "qemu-101", "qemu-102")},
	} {
		b = newBackupCluster(t)
		b.taskErr, b.noNotes, b.taskLog, b.deny = "WARNINGS: 1", true, tc.log, tc.deny
		wantConflict(t, b.s.CreateServerBackup(t.Context(), "p1", "101", "nas-backup", goodStore, 10), "could not be labelled")
		if !slices.Equal(b.deleted, tc.deleted) || (b.backups == "") != (tc.deleted != nil) {
			t.Errorf("%s: deleted %v, want %v; left %s", name, b.deleted, tc.deleted, b.backups)
		}
	}
	b = newBackupCluster(t)
	b.taskLog = `{"n":1,"t":"INFO: creating Proxmox Backup Server archive 'vm/101/2026-12-30T10:00:00Z'"}`
	if id, err := b.s.archiveOfTask(t.Context(), 101, "pbs", "UPID:pve1:0:0:0:x:101:u:"); err != nil || id != "pbs:backup/vm/101/2026-12-30T10:00:00Z" {
		t.Errorf("on a backup server: %q, %v", id, err)
	}
}

// Whatever refuses leaves the archives in place, and the destroy comes after the last of them.
func TestRetireServer(t *testing.T) {
	ctx := context.Background()
	b := newBackupCluster(t)
	if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", true); err != nil {
		t.Fatal(err)
	}
	if b.destroyedAfter != 2 {
		t.Fatalf("archives gone at the destroy: %d", b.destroyedAfter)
	}
	const (
		noMoveOff = `{"scsi0":"z:vm-101-disk-0,size=8G","scsi1":"z:vm-101-disk-1,size=4G"}` // moving the disk finds no route
		protected = `{"scsi0":"z:vm-101-disk-0,size=8G","tags":"pc-protected"}`             // removing HA finds no route
		locked    = `{"scsi0":"z:vm-101-disk-0,size=8G","lock":"backup"}`
	)
	// The stop comes before the first archive goes, and a failed one keeps them.
	b = newBackupCluster(t)
	if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", false); err != nil || b.order[0] != "stop" {
		t.Fatalf("%v order %v", err, b.order)
	}
	b = newBackupCluster(t)
	b.deny = "stop"
	if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", false); err == nil || !strings.Contains(err.Error(), "stop the server") {
		t.Fatalf("a failed stop must refuse: %v", err)
	}
	if len(b.deleted) != 0 || b.destroyedAfter != -1 {
		t.Fatalf("archives %v destroyed %d", b.deleted, b.destroyedAfter)
	}
	// A restore running holds no lock on the cut-down config, and the archives have to stay.
	b = newBackupCluster(t)
	b.cfg = `{"memory":"128"}`
	b.active = `[{"upid":"u","type":"qmrestore","id":"101","status":"running"}]`
	_, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", true)
	wantConflict(t, err, "being restored")
	if len(b.deleted) != 0 || b.destroyedAfter != -1 {
		t.Fatalf("archives %v destroyed %d", b.deleted, b.destroyedAfter)
	}
	// A store that cannot answer refuses before the first change: the server keeps running, with its volumes on it.
	b = newBackupCluster(t)
	b.cfg = noMoveOff
	b.storeDown = true
	if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", true); err == nil || !strings.Contains(err.Error(), "list the server's backups") {
		t.Fatalf("a store down must refuse first: %v", err)
	}
	if b.stopped != 0 || len(b.order) != 0 || b.destroyedAfter != -1 {
		t.Fatalf("stopped %d, changes %v, destroyed %d", b.stopped, b.order, b.destroyedAfter)
	}
	// So does one that answers without a list.
	b = newBackupCluster(t)
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content") {
			return false
		}
		fmt.Fprint(w, `{"data":null}`)
		return true
	}
	for _, keep := range []bool{true, false} {
		if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", keep); !errors.Is(err, ErrBackupInventoryUnknown) || b.stopped != 0 || len(b.order) != 0 || b.destroyedAfter != -1 {
			t.Fatalf("no list, keep %v: %v, stopped %d, changes %v, destroyed %d", keep, err, b.stopped, b.order, b.destroyedAfter)
		}
	}
	// No VM left: a retried delete has nothing to list and must not fail on it.
	b = newBackupCluster(t)
	b.storeDown = true
	if _, err := b.s.RetireServer(ctx, "p1", "999", "nas-backup", true); err != nil {
		t.Fatalf("a VM already gone: %v", err)
	}
	for name, cfg := range map[string]string{"volume move": noMoveOff, "protection": protected, "lock": locked} {
		t.Run(name, func(t *testing.T) {
			b := newBackupCluster(t)
			b.cfg = cfg
			if _, err := b.s.RetireServer(ctx, "p1", "101", "nas-backup", true); err == nil {
				t.Fatal("must refuse")
			}
			if len(b.deleted) != 0 || b.destroyedAfter != -1 {
				t.Fatalf("archives %v destroyed %d", b.deleted, b.destroyedAfter)
			}
		})
	}
}

func TestRetireServerRejectsNewDiskAfterBackupDeletion(t *testing.T) {
	b := newBackupCluster(t)
	b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/pve1/qemu/101/config" && len(b.deleted) == 2 {
			b.cfg = `{"scsi0":"z:vm-101-disk-0,size=8G","scsi1":"z:vm-101-disk-1,size=4G"}`
		}
		return false
	}
	kept, err := b.s.RetireServer(t.Context(), "p1", "101", "nas-backup", true)
	wantConflict(t, err, "disk configuration changed before deleting")
	if len(kept) != 0 || len(b.deleted) != 2 || b.destroyedAfter != -1 {
		t.Fatalf("kept=%v deleted=%v destroyed after=%d", kept, b.deleted, b.destroyedAfter)
	}
}

// While a restore runs the VM has no disks in its config. Their rows must wait, or the bill stops and the row's age is lost.
// Once it has failed the disks are gone: the rows must go, with their bill.
func TestVolumeRowsAcrossARestore(t *testing.T) {
	for _, cfg := range []string{`{"lock":"create","name":"web"}`, `{"memory":"128"}`} {
		b := newBackupCluster(t)
		b.cfg = cfg
		if _, err := b.s.VolumeSyncProvider("r", "p1", nil).List(context.Background()); err == nil {
			t.Fatal("cut-down restore cannot prove inventory, even after a task timeout")
		}
	}
}

func TestDeleteBackups(t *testing.T) {
	b := newBackupCluster(t)
	ctx := context.Background()
	if err := b.s.DeleteServerBackups(ctx, "p1", "101", "nas-backup"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(b.deleted, ",") != "new,old" {
		t.Fatalf("every archive of this project and no other: %v", b.deleted)
	}
	b = newBackupCluster(t)
	if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(b.deleted, ",") != "new,old" {
		t.Fatalf("teardown: %v", b.deleted)
	}
	// A failure stops it: the server delete and the teardown must not go on past an archive left behind.
	b = newBackupCluster(t)
	b.deny = "delete"
	wantConflict(t, b.s.DeleteServerBackups(ctx, "p1", "101", "nas-backup"), "VM.Backup")
	if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); err == nil {
		t.Fatal("teardown must report what it could not remove")
	}
	// A node on which the store is not active can list it as empty (pve2): the next node is asked, and none is no empty store.
	bothOnline := func(b *backupCluster, pve1 string) {
		b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/api2/json/nodes":
				fmt.Fprint(w, `{"data":[{"node":"pve2","status":"online"},{"node":"pve1","status":"online"}]}`)
			case "/api2/json/nodes/pve1/storage":
				fmt.Fprint(w, pve1)
			default:
				return false
			}
			return true
		}
	}
	b = newBackupCluster(t)
	bothOnline(b, `{"data":[{"storage":"nas-backup","active":1,"enabled":1}]}`)
	if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); err != nil || !slices.Equal(b.deleted, []string{"new", "old"}) {
		t.Fatalf("inactive on the first node: %v, gone %v", err, b.deleted)
	}
	b = newBackupCluster(t)
	bothOnline(b, `{"data":[{"storage":"nas-backup","active":0,"enabled":1}]}`)
	if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); err == nil || len(b.deleted) != 0 {
		t.Fatalf("a store that is active nowhere passed as empty: gone %v", b.deleted)
	}
	// An answer without a list is none either.
	b = newBackupCluster(t)
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content") {
			return false
		}
		fmt.Fprint(w, `{"data":null}`)
		return true
	}
	for name, remove := range map[string]func(context.Context, string) error{
		"project": func(ctx context.Context, store string) error {
			return b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", store)
		},
		"server": func(ctx context.Context, store string) error { return b.s.DeleteServerBackups(ctx, "p1", "101", store) },
	} {
		if err := remove(ctx, "nas-backup"); !errors.Is(err, ErrBackupInventoryUnknown) {
			t.Fatalf("no list for the %s: %v", name, err)
		}
	}
	// Nor is an empty one when the token may not see the backups of a VM that is there: Proxmox leaves them out.
	for _, hidden := range []string{"/vms/101", "/storage/nas-backup"} {
		b = newBackupCluster(t)
		b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content"):
				reply(w, []any{})
			case r.URL.Query().Get("path") == hidden:
				reply(w, map[string]any{hidden: map[string]int{"VM.Audit": 1}})
			default:
				return false
			}
			return true
		}
		if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); !errors.Is(err, ErrBackupInventoryUnknown) || !strings.Contains(err.Error(), hidden) {
			t.Fatalf("backups hidden by %s: %v", hidden, err)
		}
	}
	// Nor does a pool that answers without its members say that there is no such VM. The next read may list it, and the
	// teardown destroys it then. An empty pool and one that is gone hide nothing.
	for name, c := range map[string]struct {
		pool   string
		status int
		fails  bool
	}{
		"no data":      {`{"data":null}`, 200, true},
		"no members":   {`{"data":{"poolid":"tp-p1"}}`, 200, true},
		"null":         {`{"data":{"poolid":"tp-p1","members":null}}`, 200, true},
		"empty":        {`{"data":{"poolid":"tp-p1","members":[]}}`, 200, false},
		"no pool":      {`{"errors":{"poolid":"pool 'tp-p1' does not exist"}}`, 500, false},
		"no pool, 400": {`{"errors":{"poolid":"pool 'tp-p1' does not exist"}}`, 400, false},
		"another pool": {`{"errors":{"poolid":"pool 'tp-p2' does not exist"}}`, 400, true},
		"other error":  {`{"errors":{"poolid":"got timeout"}}`, 500, true},
	} {
		b = newBackupCluster(t)
		b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content"):
				reply(w, []any{})
			case r.URL.Path == "/api2/json/pools/tp-p1":
				w.WriteHeader(c.status)
				fmt.Fprint(w, c.pool)
			default:
				return false
			}
			return true
		}
		if err := b.s.DeleteProjectBackups(ctx, "p1", "tp-p1", "nas-backup"); (err != nil) != c.fails {
			t.Fatalf("pool with %s: %v", name, err)
		}
	}
}
