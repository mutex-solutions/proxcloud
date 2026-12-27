//go:build integration

package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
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

	fault, command                       string
	consumed                             bool
	boots, shutdowns, attaches, detaches int
	inspections, repairs                 int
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
	switch {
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
		reply("101")
	case p == "/pools/proxcloud-migration":
		if f.failPool {
			if m, err := f.h.Migration(r.Context(), f.id); err == nil && m.VM.Task.Action == "create" {
				w.WriteHeader(503)
				return
			}
		}
		pool := pve.PoolInfo{PoolID: "proxcloud-migration", Comment: "ProxCloud migration pool " + migrationPoolID, Members: []pve.PoolMember{}}
		if f.cfg != nil {
			pool.Members = append(pool.Members, pve.PoolMember{ID: "qemu/101", VMID: 101, Type: "qemu", Node: "n"})
		}
		reply(pool)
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
		reply(f.cfg)
	case p == "/nodes/n/qemu/101/pending":
		reply([]any{})
	case p == "/nodes/n/qemu/101/status/current":
		if f.running {
			reply(pve.VMStatus{Status: "running"})
			return
		}
		reply(pve.VMStatus{Status: "stopped"})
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
		ps.FirewallLock = lock.New(db).Hold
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
		j, err := jobs.ClaimKinds(ctx, migrationLease, []string{durablejobs.Migration})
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
			if m.State == "ready" || m.State == "cancelled" || m.State == "attention" {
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
	expectHTTP := func(t *testing.T, err error, status int) {
		t.Helper()
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != status {
			t.Fatalf("want %d, got %v", status, err)
		}
	}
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
		advance(t, "attention")
		f.failPool = false
		if m.VM.Task.Result != "not-sent" || f.creates != 0 {
			t.Fatal(m, f.creates)
		}
		action(t, false)
		advance(t, "cancelled")
		if f.deletes != 0 || f.copies != 0 || h.svc.CanScheduleDeletion(ctx, "p") != nil {
			t.Fatal(m)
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
		f.copyStatus = "unavailable"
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
	t.Run("lost copy reply is not retried or reaped", func(t *testing.T) {
		start(t, req)
		f.lost = true
		advance(t, "attention")
		for _, retry := range []bool{false, true} {
			_, err := h.MigrationAction(ctx, m.ID, m.Revision, retry)
			expectHTTP(t, err, 409)
		}
		if err := h.expireMigrations(ctx, m.UpdatedAt.Add(30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		load(t)
		if !m.unresolved() || m.State != "attention" || f.copies != 1 || f.deletes != 0 {
			t.Fatal(m)
		}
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
			if n == 2 || n == 4 || n == 8 || n == 14 {
				advance(t, "attention")
			} else {
				if n <= 12 {
					advance(t, "ready")
					action(t, false)
				}
				advance(t, "cancelled")
			}
			wantTags, wantCopies, wantDeletes := 1, 1, 1
			switch n {
			case 2:
				wantTags, wantCopies, wantDeletes = 0, 0, 0
			case 4:
				wantCopies, wantDeletes = 0, 0
			case 8:
				wantDeletes = 0
			}
			if f.creates != 1 || f.tags != wantTags || f.copies != wantCopies || f.deletes != wantDeletes {
				t.Fatalf("create %d tag %d copy %d delete %d", f.creates, f.tags, f.copies, f.deletes)
			}
		})
	}

	// A provider pin is opt-in. Jobs already copying keep their original plan.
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
	})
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
}
