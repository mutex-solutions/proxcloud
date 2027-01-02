//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const openOpUPID = "UPID:n1:00000001:00000002:00000003:qmmove:101:portal@pve:"

func holderJournal(t *testing.T, db *pgdoc.DB) *pve.HolderOperationRepo {
	t.Helper()
	ops := pve.NewHolderOperationRepo(db)
	if err := ops.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	return ops
}

// holderOp writes one row of the journal. state "OBSERVING" is an open operation, any other a settled one.
func holderOp(t *testing.T, db *pgdoc.DB, scope, state, proof string, at time.Time) {
	t.Helper()
	if _, err := db.Pool.Exec(context.Background(), `INSERT INTO "pveHolderOperation" (id,scope,owner,epoch,state,upid,proof,created_at,settled_at)
		VALUES ($1,$2,$3,1,$4,$5,$6,$7::timestamptz,CASE WHEN $4='OBSERVING' THEN NULL ELSE $7::timestamptz END)`,
		uuid.NewString(), scope, uuid.NewString(), state, openOpUPID, proof, at); err != nil {
		t.Fatal(err)
	}
}

// A volume operation that stays open for hours (a long copy, or an API that died during one) does not stop the billing
// of the project: its servers are read all the same. Before, all of it was written off after 30 minutes.
func TestOpenVolumeOperationKeepsTheProjectBilled(t *testing.T) {
	vm := &meterVM{id: 101, node: "n1", status: "running"}
	s := newMeterSite(t, oct(10, 10, 0), vm)
	s.ops = holderJournal(t, s.db)
	created := oct(10, 10, 0)
	if _, err := s.cloud.Insert(t.Context(), &cloud.CloudResource{ExternalID: "z:vm-101-disk-1", ServiceID: "svc-x", ProjectID: vm.project, Region: "r",
		Type: cloud.TypeVolume, CreatedAt: &created, UpdatedAt: &created,
		Data: map[string]any{"volume": map[string]any{"vmid": 101, "pveUUID": meterUUID(101), "size": 2}}}); err != nil {
		t.Fatal(err)
	}
	s.run(oct(10, 10, 0), oct(10, 10, 0))
	holderOp(t, s.db, "pve-holders/svc-x/pc-p101", "OBSERVING", `{"kind":"retype"}`, oct(10, 10, 1))
	s.run(oct(10, 10, 10), oct(10, 14, 0))
	s.wantBilled("4 hours of a server and 2 GiB", vm.profile, s.now, "12")
	s.audits() // nothing went stale
}

type opVM struct {
	name, tags string
	cfg        map[string]any
}

// opSite is a one-node cluster with the project p, whose journal and volume rows the tests write.
type opSite struct {
	t       *testing.T
	db      *pgdoc.DB
	repo    *cloud.Repo
	ops     *pve.HolderOperationRepo
	svc     *pve.Service
	job     *syncjob.Job
	vms     map[int]opVM
	task    string // the state of openOpUPID
	running []any  // the node's running tasks
	writes  []string
}

func newOpSite(t *testing.T) *opSite {
	db := freshPG(t)
	s := &opSite{t: t, db: db, repo: cloud.NewRepo(db), ops: holderJournal(t, db), task: "stopped", running: []any{}, vms: map[int]opVM{
		101: {"vm-101", "proxcloud", map[string]any{"scsi0": "fast:vm-101-disk-0,size=8G"}},
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.pve))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	s.svc = &pve.Service{C: c, ServiceID: "s", PoolPrefix: "pc-", HolderOperations: s.ops}
	mustInsert(t, db, "project", pgdoc.M{"_id": "p", "name": "p", "status": "ENABLED", "services": []any{pgdoc.M{"serviceId": "s"}}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s", "name": "s", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "proxmox", "region": "r"}})
	s.job = syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")), s.repo, nil).
		WithProxmoxFactory(func(*externalservice.ExternalService) (*pve.Service, error) { return s.svc, nil })
	return s
}

func (s *opSite) pve(w http.ResponseWriter, r *http.Request) {
	write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	if r.Method != http.MethodGet {
		s.writes = append(s.writes, r.Method+" "+path)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	page, disks := []any{}, []any{}
	for id, vm := range s.vms {
		size := int64(0)
		for k, v := range vm.cfg {
			if strings.HasPrefix(k, "scsi") || strings.HasPrefix(k, "unused") {
				size = 8 << 30
				vol, _, _ := strings.Cut(v.(string), ",")
				disks = append(disks, map[string]any{"volid": vol, "size": size})
			}
		}
		page = append(page, map[string]any{"id": fmt.Sprintf("qemu/%d", id), "type": "qemu", "vmid": id, "node": "n1", "pool": "pc-p", "name": vm.name,
			"tags": vm.tags, "status": "stopped", "maxcpu": 1, "maxmem": 1 << 30, "maxdisk": size})
	}
	parts := strings.Split(path, "/")
	switch {
	case path == "/nodes":
		write([]any{map[string]any{"node": "n1", "status": "online"}})
	case path == "/cluster/status":
		write([]any{map[string]any{"type": "cluster", "quorate": 1}, map[string]any{"type": "node", "name": "n1", "online": 1}})
	case path == "/cluster/resources":
		write(page)
	case path == "/pools/pc-p":
		write(map[string]any{"poolid": "pc-p", "members": page})
	case path == "/cluster/nextid":
		id, _ := strconv.Atoi(r.URL.Query().Get("vmid"))
		if _, held := s.vms[id]; held {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"errors":{"vmid":"VM %d already exists"}}`, id)
			return
		}
		write(strconv.Itoa(id))
	case path == "/access/permissions":
		write(map[string]any{r.URL.Query().Get("path"): map[string]int{"VM.Audit": 1, "Sys.Audit": 1, "SDN.Audit": 1, "Pool.Audit": 1}})
	case path == "/nodes/n1/tasks":
		write(s.running)
	case strings.HasPrefix(path, "/nodes/n1/tasks/"):
		write(map[string]any{"status": s.task, "exitstatus": "OK"})
	case strings.HasPrefix(path, "/nodes/n1/storage/"):
		write(disks)
	case strings.HasSuffix(path, "/config") && len(parts) == 6:
		id, _ := strconv.Atoi(parts[4])
		cfg := map[string]any{"smbios1": "uuid=" + meterUUID(id)}
		if !strings.HasPrefix(s.vms[id].name, "VM ") {
			cfg["name"], cfg["tags"] = s.vms[id].name, s.vms[id].tags
		}
		for k, v := range s.vms[id].cfg {
			cfg[k] = v
		}
		write(cfg)
	case strings.HasSuffix(path, "/status/current"):
		write(map[string]any{"status": "stopped", "qmpstatus": "stopped"})
	default:
		write([]any{})
	}
}

func (s *opSite) volume(ext string, vmid int, slot string, marked time.Duration) *cloud.CloudResource {
	s.t.Helper()
	past := time.Now().UTC().Add(-24 * time.Hour)
	storage, _, _ := strings.Cut(ext, ":")
	row, err := s.repo.Insert(s.t.Context(), &cloud.CloudResource{ServiceID: "s", ProjectID: "p", Region: "r", Type: cloud.TypeVolume, ExternalID: ext, CreatedAt: &past, UpdatedAt: &past,
		Data: map[string]any{"volume": map[string]any{"vmid": vmid, "slot": slot, "storage": storage, "size": 8, "pveUUID": meterUUID(vmid), "name": "data", pve.VolumeLabel: "data"}}})
	if err != nil {
		s.t.Fatal(err)
	}
	if marked > 0 {
		at := time.Now().UTC().Add(-marked)
		if err := s.repo.MarkMoving(s.t.Context(), row, &at); err != nil {
			s.t.Fatal(err)
		}
	}
	return row
}

func (s *opSite) sync() {
	s.t.Helper()
	if err := s.job.SyncOne(s.t.Context(), "p", "s"); err != nil {
		s.t.Fatal(err)
	}
	for _, w := range s.writes {
		if strings.Contains(w, "move_disk") || strings.HasPrefix(w, "DELETE") {
			s.t.Fatalf("the sync changed a disk or a VM: %v", s.writes)
		}
	}
}

// want: the row is there under ext, marked or not, with its name.
func (s *opSite) want(row *cloud.CloudResource, ext string, marked bool) {
	s.t.Helper()
	got, err := s.repo.FindByID(s.t.Context(), row.ID)
	if err != nil || got == nil {
		s.t.Fatalf("the row is gone: %v", err)
	}
	v, _ := got.Data["volume"].(map[string]any)
	if got.ExternalID != ext || (got.MovingSince != nil) != marked || v[pve.VolumeLabel] != "data" {
		s.t.Fatalf("row on %s, marked %v, %v; want %s, marked %v", got.ExternalID, got.MovingSince, v, ext, marked)
	}
}

func opEnd(id int) string {
	return fmt.Sprintf(`{"node":"n1","vmid":%d,"uuid":"uuid=%s"}`, id, meterUUID(id))
}
func moveProof(from int, slot, disk string, to int, targetSlot string) string {
	return fmt.Sprintf(`{"kind":"move","pool":"pc-p","source":%s,"target":%s,"slot":%q,"targetSlot":%q,"disk":%q}`, opEnd(from), opEnd(to), slot, targetSlot, disk)
}

const (
	opScope = "pve-holders/s/pc-p"
	oldVol  = "fast:vm-101-disk-1"
	stale   = cloud.MoveKeepFor + time.Hour
)

var retypeProof = fmt.Sprintf(`{"kind":"retype","pool":"pc-p","source":%s,"slot":"scsi1","disk":%q,"params":{"storage":"slow"}}`, opEnd(101), oldVol)

// What a dead API process left open: the sync ends it by itself, on proof only, and the volume's row goes with its disk.
func TestSyncEndsWhatADeadProcessLeftOpen(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().UTC().Add(-d) }
	open := func(s *opSite) bool {
		s.t.Helper()
		op, err := s.ops.Pending(s.t.Context(), opScope)
		if err != nil {
			s.t.Fatal(err)
		}
		return op != nil
	}

	t.Run("a type change that ended", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = "slow:vm-101-disk-0,size=8G"
		row := s.volume(oldVol, 101, "scsi1", stale)
		holderOp(t, s.db, opScope, "OBSERVING", retypeProof, ago(stale))
		s.task = "running"
		s.sync()
		s.want(row, oldVol, true)
		if !open(s) {
			t.Fatal("the operation was settled while its task runs")
		}
		s.task = "stopped"
		s.sync()
		s.want(row, "slow:vm-101-disk-0", false)
		if open(s) {
			t.Fatal("the operation is still open")
		}
		if rows, _ := s.repo.FindByServiceProjectAndType(t.Context(), "s", "p", cloud.TypeVolume); len(rows) != 2 { // and the boot disk
			t.Fatalf("one disk has two rows: %+v", rows)
		}
	})
	t.Run("a move that never began", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = oldVol + ",size=8G"
		row := s.volume(oldVol, 101, "scsi1", stale)
		s.sync()
		s.want(row, oldVol, false)
	})
	t.Run("not proved", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = oldVol + ",size=8G"
		row := s.volume(oldVol, 101, "scsi1", stale)
		s.running = []any{map[string]any{"upid": openOpUPID, "node": "n1", "type": "qmmove", "id": "101", "starttime": 1}}
		s.sync()
		s.want(row, oldVol, true)
		s.running = []any{}
		lease, err := s.ops.Acquire(t.Context(), opScope, uuid.NewString(), time.Minute) // a request is at work on the project's volumes
		if err != nil || lease == nil {
			t.Fatal(err)
		}
		s.sync()
		s.want(row, oldVol, true)
		if err := s.ops.Release(t.Context(), *lease); err != nil {
			t.Fatal(err)
		}
		s.sync()
		s.want(row, oldVol, false)
	})
	t.Run("a young mark", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = oldVol + ",size=8G"
		row := s.volume(oldVol, 101, "scsi1", time.Hour)
		s.sync()
		s.want(row, oldVol, true)
	})
	t.Run("a server's delete that kept the volume", func(t *testing.T) {
		s := newOpSite(t)
		delete(s.vms, 101)
		s.vms[900] = opVM{"pc-holder-n1", "pc-holder;proxcloud", map[string]any{"unused0": "fast:vm-900-disk-0"}}
		row := s.volume(oldVol, 101, "unused0", stale)
		holderOp(t, s.db, opScope, "SUCCEEDED", moveProof(101, "unused0", oldVol, 900, "unused0"), ago(stale))
		s.sync()
		s.want(row, "fast:vm-900-disk-0", false)
	})
	t.Run("an attach through a carrier", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[102] = opVM{"vm-102", "proxcloud", map[string]any{"scsi0": "fast:vm-102-disk-0,size=8G", "scsi1": "fast:vm-102-disk-1,size=8G"}}
		row := s.volume(oldVol, 101, "unused0", stale)
		holderOp(t, s.db, opScope, "SUCCEEDED", moveProof(101, "unused0", oldVol, 901, "unused0"), ago(stale))
		holderOp(t, s.db, opScope, "SUCCEEDED", moveProof(901, "unused0", "fast:vm-901-disk-0", 102, "scsi1"), ago(stale-time.Minute))
		s.sync()
		s.want(row, "fast:vm-102-disk-1", false)
	})
	// Another disk stands where the volume was, and nothing says that it is the same one: no row takes its name.
	t.Run("a disk nobody proved", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = "slow:vm-101-disk-0,size=8G"
		row := s.volume(oldVol, 101, "scsi1", stale)
		s.sync()
		if got, err := s.repo.FindByID(t.Context(), row.ID); err != nil || got != nil {
			t.Fatalf("the row of a disk that is gone: %+v %v", got, err)
		}
		if now, err := s.repo.FindByServiceIDAndExternalID(t.Context(), "s", "slow:vm-101-disk-0"); err != nil || now == nil || now.ID == row.ID {
			t.Fatalf("the disk that is there: %+v %v", now, err)
		}
	})
	t.Run("the disk has a row already", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[101].cfg["scsi1"] = "slow:vm-101-disk-0,size=8G"
		row := s.volume(oldVol, 101, "scsi1", stale)
		seen := s.volume("slow:vm-101-disk-0", 101, "scsi1", 0)
		holderOp(t, s.db, opScope, "SUCCEEDED", retypeProof, ago(stale))
		s.sync()
		s.want(seen, "slow:vm-101-disk-0", false)
		if got, err := s.repo.FindByID(t.Context(), row.ID); err != nil || got != nil {
			t.Fatalf("the disk has two rows: %+v %v", got, err)
		}
	})
	// The API died between the create of a holder and its name: that VM is nobody's and must not hold the project.
	t.Run("a holder without a name", func(t *testing.T) {
		s := newOpSite(t)
		s.vms[950] = opVM{name: "VM 950"}
		s.sync()
		for ext, there := range map[string]bool{"101": true, "fast:vm-101-disk-0": true, "950": false} {
			if got, err := s.repo.FindByServiceIDAndExternalID(t.Context(), "s", ext); err != nil || (got != nil) != there {
				t.Errorf("row %s: %+v %v", ext, got, err)
			}
		}
	})
}

// While a volume operation is open, the sampler retires the row of a server that is proved gone, keeps the rows of its
// disks, and no address is taken for free.
func TestOpenVolumeOperationHoldsDisksAndAddresses(t *testing.T) {
	s := newOpSite(t)
	past := time.Now().UTC().Add(-24 * time.Hour)
	server, err := s.repo.Insert(t.Context(), &cloud.CloudResource{ServiceID: "s", ProjectID: "p", Region: "r", Type: cloud.TypeServer, ExternalID: "101", CreatedAt: &past, UpdatedAt: &past,
		Data: map[string]any{"pveUUID": meterUUID(101), "server": map[string]any{"status": "ACTIVE"}}})
	if err != nil {
		t.Fatal(err)
	}
	disk := s.volume(oldVol, 101, "scsi1", 0)
	delete(s.vms, 101)
	holderOp(t, s.db, opScope, "OBSERVING", `{"kind":"delete"}`, time.Now())
	if _, err := s.job.RunPVEState(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.repo.FindByID(t.Context(), server.ID); err != nil || got != nil {
		t.Fatalf("the server is gone and its row is not: %+v %v", got, err)
	}
	s.want(disk, oldVol, false)
	var held *cloud.InventoryUntrustedError
	if err := s.svc.ProveVMAndAddressUnused(t.Context(), "p", server, "192.0.2.3"); !errors.As(err, &held) || !strings.Contains(err.Error(), "unresolved holder operation") {
		t.Fatalf("an address was proved free under an open operation: %v", err)
	}
	if _, err := s.db.Pool.Exec(t.Context(), `UPDATE "pveHolderOperation" SET settled_at=now(), state='SUCCEEDED'`); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.ProveVMAndAddressUnused(t.Context(), "p", server, "192.0.2.3"); err != nil {
		t.Fatalf("after the operation: %v", err)
	}
}
