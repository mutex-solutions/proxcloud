package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// rebuildCluster fakes VM 101 on pve1 (pool tp-p1) with the given snapshots, and records every config write.
func rebuildCluster(t *testing.T, snapshots string, writes *[]url.Values, stopped *[]string) *Service {
	_, c := fakePVE(t, rebuildRoutes(snapshots, writes, stopped))
	return &Service{C: c, PoolPrefix: "tp-"}
}

func rebuildRoutes(snapshots string, writes *[]url.Values, stopped *[]string) map[string]func(http.ResponseWriter, *http.Request) {
	const upid = "UPID:pve1:0:0:0:x:101:u:"
	task := func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"data":%q}`, upid) }
	cfg101 := `{"scsi0":"local-zfs:vm-101-disk-0,discard=on,size=8G","smbios1":"uuid=11111111-1111-4111-8111-111111111111","tags":"fl-a;img-old;pc-c-100;proxcloud"}`
	return map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","name":"web","status":"running"}]}`)
		},
		"GET /api2/json/nodes/pve1/qemu/101/status/current": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"status":"running","qmpstatus":"running","name":"web"}}`)
		},
		"GET /api2/json/nodes/pve1/qemu/101/snapshot": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"data":[%s]}`, snapshots)
		},
		"GET /api2/json/nodes/pve1/qemu/101/snapshot/s2/config": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"cores":4,"memory":"8192","scsi0":"local-zfs:vm-101-disk-0,size=8G"}}`)
		},
		"GET /api2/json/nodes/pve1/qemu/101/snapshot/s1/config": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"cores":4,"memory":"8192","scsi0":"local-zfs:vm-101-disk-0,size=8G"}}`)
		},
		"GET /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"data":%s}`, cfg101)
		},
		"POST /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			*writes = append(*writes, r.PostForm)
			task(w, r)
		},
		"POST /api2/json/nodes/pve1/qemu/101/status/stop": func(w http.ResponseWriter, r *http.Request) {
			*stopped = append(*stopped, "101")
			task(w, r)
		},
		"POST /api2/json/nodes/pve1/qemu/101/status/start": task,
		"GET /api2/json/nodes/pve1/tasks/" + upid + "/status": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
		},
	}
}

// busyStore reports an acquire that found the project's lease taken.
type busyStore struct {
	*memHolderStore
	busy chan struct{}
}

func (b busyStore) Acquire(ctx context.Context, n, owner string, ttl time.Duration) (*lock.Lease, error) {
	x, err := b.memHolderStore.Acquire(ctx, n, owner, ttl)
	if x == nil && err == nil {
		select {
		case b.busy <- struct{}{}:
		default:
		}
	}
	return x, err
}

func TestSnapshotGuards(t *testing.T) {
	var writes []url.Values
	var stopped []string
	s := rebuildCluster(t, `{"name":"current","parent":"s2"},{"name":"s2","snaptime":2},{"name":"s1","snaptime":1},{"name":"__replicate_x","snaptime":3}`, &writes, &stopped)
	ctx := context.Background()

	got, err := s.ListServerSnapshots(ctx, "p1", "101")
	if err != nil || len(got) != 2 || got[0].Name != "s2" || !got[0].Latest || got[1].Latest {
		t.Fatalf("list %v %v", got, err)
	}
	var ce *ConflictError
	if err := s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(st string) bool { return st == "local-zfs" }, func(context.Context, VMConfig, VMConfig) error { return nil }); !errors.As(err, &ce) {
		t.Fatalf("older snapshot on ZFS must be refused, got %v", err)
	}
	// The guard sees what the rollback would produce, and its refusal stops it (no rollback route in this fake).
	refused := errors.New("quota")
	err = s.RollbackServerSnapshot(ctx, "p1", "101", "s2", func(string) bool { return false }, func(_ context.Context, cur, target VMConfig) error {
		if v, r, _ := RestoreDemand(cur, target); v != 3 || r != 7680 {
			t.Errorf("demand %d %d", v, r)
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("the guard's refusal must come back: %v", err)
	}
	if err := s.CreateServerSnapshot(ctx, "p1", "101", "s3", "", nil, 10, nil); !errors.As(err, &ce) || !strings.Contains(ce.Msg, "no snapshots") {
		t.Fatalf("a storage without snapshots must refuse, got %v", err)
	}
	if err := s.DeleteServerSnapshot(ctx, "p1", "101", "__replicate_x"); !errors.As(err, &ce) {
		t.Fatalf("a replication snapshot must be refused, got %v", err)
	}
	// The snapshot list is read, but no delete or rollback task is submitted for a missing snapshot.
	var nf *NotFoundError
	if err := s.DeleteServerSnapshot(ctx, "p1", "101", "gone"); !errors.As(err, &nf) {
		t.Fatalf("deleting a missing snapshot: want not found, got %v", err)
	}
	if err := s.RollbackServerSnapshot(ctx, "p1", "101", "gone", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil }); !errors.As(err, &nf) {
		t.Fatalf("rolling back to a missing snapshot: want not found, got %v", err)
	}
	for _, bad := range []string{"", "1a", "a", "current", "pending", "Pending", "__x", "vzdump", "has space"} {
		if ValidSnapshotName(bad) {
			t.Fatalf("%q must be invalid", bad)
		}
	}
	if !ValidSnapshotName("before-upgrade_1") {
		t.Fatal("a plain name must be valid")
	}
}

func TestSnapshotSpaceAndCount(t *testing.T) {
	store := func(free int64) StorageCapability {
		return StorageCapability{Snapshots: true, Nodes: map[string]StorageNodeState{"pve1": {Active: true, Total: 100 << 30, Avail: free << 30}}}
	}
	for _, tc := range []struct {
		count int
		free  int64
		want  string
	}{
		{maxServerSnapshots - 1, 22, "quota"}, // platform snapshots do not count
		{maxServerSnapshots, 22, "limit"},
		{maxServerSnapshots + 1, 22, "limit"},
		{0, 21, "headroom"}, // room for either disk on z but not both
	} {
		snaps := `{"name":"current"},{"name":"__replicate_x"},{"name":"vzdump"}`
		for i := range tc.count {
			snaps += fmt.Sprintf(`,{"name":"s%d","snaptime":1}`, i)
		}
		routes := rebuildRoutes(snaps, nil, nil)
		routes["GET /api2/json/nodes/pve1/qemu/101/config"] = func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":{"scsi0":"z:disk0,size=8G","scsi1":"z:disk1,size=4G","scsi2":"other:disk2,size=6G"}}`)
		}
		_, client := fakePVE(t, routes)
		s := &Service{C: client, PoolPrefix: "tp-"}
		caps := map[string]StorageCapability{"z": store(tc.free), "other": store(16)}
		err := s.CreateServerSnapshot(t.Context(), "p1", "101", "new", "", caps, 10, func(size int) error {
			if size != 18 {
				t.Fatalf("holding %d GiB instead of 18", size)
			}
			return errors.New("quota")
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

// The provider reads the snapshot list once and does not send a DELETE for a missing name.
// The HTTP handler separately rejects an empty name before calling the provider.
func TestDeleteServerSnapshotMissingIsNotFound(t *testing.T) {
	var writes []url.Values
	var stopped []string
	routes := rebuildRoutes(`{"name":"current","parent":"s1"},{"name":"s1","snaptime":1}`, &writes, &stopped)
	deletes := 0
	for _, name := range []string{"gone", "", ".."} {
		routes["DELETE /api2/json/nodes/pve1/qemu/101/snapshot/"+name] = func(w http.ResponseWriter, _ *http.Request) {
			deletes++
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":{"snapname":"snapshot does not exist"}}`)
		}
	}
	_, c := fakePVE(t, routes)
	s := &Service{C: c, PoolPrefix: "tp-"}
	for _, name := range []string{"gone", "", ".."} {
		var nf *NotFoundError
		deletes = 0
		if err := s.DeleteServerSnapshot(context.Background(), "p1", "101", name); !errors.As(err, &nf) || deletes != 0 {
			t.Errorf("deleting the missing snapshot %q: want not found and no DELETE at PVE, got %v after %d", name, err, deletes)
		}
	}
}

// PVE refuses to delete a snapshot until the VM's replication job has run, and while it runs, before it changed anything:
// a conflict that names the wait. Without a job that will run (being removed, or a move holds the lock) the server is
// busy. Any other failed task stays PVE's failure. None is asked again.
func TestDeleteServerSnapshotNeededByReplication(t *testing.T) {
	const (
		upid = "UPID:pve1:0:0:0:qmdelsnapshot:101:u:"
		// PVE 9's own sentences, the first with this fixture's names.
		needed  = "snapshot 'before-upgrade' needed by replication job '101-0' - run replication first"
		running = "Failed to obtain guest migration lock - replication running?"
		live    = `{"data":[{"id":"101-0","guest":101,"target":"pve2"}]}`
		removed = `{"data":[{"id":"101-0","guest":101,"target":"pve2","remove_job":"full"}]}`
		others  = `{"data":[{"id":"200-0","guest":200,"target":"pve2"}]}`

		wait = "Snapshot before-upgrade cannot be deleted until the server's next copy to the second node is done. See Protection for its state"
		busy = "The server is busy with another operation. Try again in a moment"
	)
	for _, tt := range []struct {
		name, exit, jobs, conflict string
	}{
		{"not replicated yet", needed, live, wait},
		{"the copy is running", running, live, wait},
		{"the job is being removed", needed, removed, busy},
		{"the replica is being removed", running, removed, busy},
		{"a move holds the lock", running, others, busy},
		{"the jobs cannot be read", running, "", busy},
		// Made up: the refusals' words in another failure.
		{"another failure", "zfs error: dataset is busy, guest migration, replication job or lock left it so", live, ""},
		{"another delete is running", "VM is locked (snapshot-delete)", live, "A snapshot delete is already running. Try again in a moment"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes []url.Values
			var stopped []string
			deletes := 0
			routes := rebuildRoutes(`{"name":"current","parent":"before-upgrade"},{"name":"before-upgrade","snaptime":1}`, &writes, &stopped)
			routes["DELETE /api2/json/nodes/pve1/qemu/101/snapshot/before-upgrade"] = func(w http.ResponseWriter, _ *http.Request) {
				deletes++
				fmt.Fprintf(w, `{"data":%q}`, upid)
			}
			routes["GET /api2/json/nodes/pve1/tasks/"+upid+"/status"] = func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, tt.exit)
			}
			if tt.jobs != "" {
				routes["GET /api2/json/cluster/replication"] = func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tt.jobs) }
			}
			_, c := fakePVE(t, routes)
			err := (&Service{C: c, PoolPrefix: "tp-"}).DeleteServerSnapshot(context.Background(), "p1", "101", "before-upgrade")
			var ce *ConflictError
			var tf *TaskFailedError
			if tt.conflict != "" && (!errors.As(err, &ce) || ce.Msg != tt.conflict) {
				t.Errorf("want the conflict %q, got %v", tt.conflict, err)
			}
			if tt.conflict == "" && (!errors.As(err, &tf) || tf.ExitStatus != tt.exit) {
				t.Errorf("want the failed task, got %v", err)
			}
			if deletes != 1 {
				t.Errorf("%d deletes at PVE, want 1", deletes)
			}
		})
	}
}

func TestSubnetHolds(t *testing.T) {
	for _, c := range []struct {
		cidr, within string
		want         bool
	}{
		{"10.0.1.0/24", "10.0.1.0/24", true},
		{"10.0.1.0/24", "10.0.1.9", true},
		{"10.0.1.0/24", "10.0.2.9", false},
		{"10.0.1.0/24", "10.0.2.0/24", false},
	} {
		if got := SubnetHolds(c.cidr, c.within); got != c.want {
			t.Fatalf("SubnetHolds(%s, %s) = %v", c.cidr, c.within, got)
		}
	}
}

// proxmox-csi names every volume vm-9999-pvc-<uuid>: to Proxmox they are unreferenced disks of VM 9999. A product VM
// that ever got that id must be destroyed without the flag that removes them.
func TestDeleteVMKeepsCSIVolumes(t *testing.T) {
	for vmid, want := range map[int]string{101: "1", CSIControllerVMID: ""} {
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			fmt.Sprintf("DELETE /api2/json/nodes/pve1/qemu/%d", vmid): func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				if got := r.Form.Get("destroy-unreferenced-disks"); got != want || r.Form.Get("purge") != "1" {
					t.Errorf("vm %d: destroy-unreferenced-disks=%q purge=%q, want %q and 1", vmid, got, r.Form.Get("purge"), want)
				}
				fmt.Fprint(w, `{"data":"UPID:pve1:0:0:0:qmdestroy:1:u:"}`)
			},
		})
		if _, err := c.DeleteVM(context.Background(), "pve1", vmid); err != nil {
			t.Fatal(err)
		}
	}
}
