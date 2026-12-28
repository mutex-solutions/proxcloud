package pve

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCloneVMExplicitLinkedMode(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{
		"POST /api2/json/nodes/pve1/qemu/9000/clone": func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if want := "full=0&name=build&newid=500&pool=appliances&target=pve1"; err != nil || string(body) != want {
				t.Errorf("clone body = %q, %v; want %q", body, err, want)
			}
			fmt.Fprintf(w, `{"data":%q}`, buildUPID)
		},
	})
	if _, err := c.CloneVM(t.Context(), "pve1", 9000, CloneOpts{
		NewID: 500, Name: "build", Pool: "appliances", Target: "pve1", Storage: "ignored",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateServerCloneModes(t *testing.T) {
	shortCloneBackoff(t)
	const clonePath = "POST /api2/json/nodes/pve1/qemu/9000/clone"
	for _, tc := range []struct {
		name, storageType, failure       string
		lock, inactive, otherDisk, moved bool
	}{
		{name: "tenant full clone"},
		{name: "LVM-thin retries a lock", storageType: "lvmthin", lock: true},
		{name: "ZFS", storageType: "zfspool"},
		{name: "unsupported source", storageType: "rbd", failure: `storage "source" for template 9000 disk scsi0 does not support linked clones`},
		{name: "inactive source", storageType: "zfspool", inactive: true, failure: `storage "source" for template 9000 disk scsi0 is not active on pve1`},
		{name: "unsupported data disk", storageType: "lvmthin", otherDisk: true, failure: `storage "local" for template 9000 disk scsi1 does not support linked clones`},
		{name: "source moves after a lock", storageType: "lvmthin", lock: true, moved: true, failure: `storage "ceph" for template 9000 disk scsi0 does not support linked clones`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &buildCluster{disk: "source:vm-500-disk-0,size=20G"}
			routes := fakeRoutes{}
			req := buildReq
			req.BuildName, req.TargetNode, req.Storage = "pc-build-1700000000-0123456789ab", "pve1", "other"
			want := "full=1&name=" + req.BuildName + "&newid=500&pool=tp-p1&storage=other&target=pve1"
			var calls atomic.Int32
			if tc.storageType != "" {
				req.Linked, req.Pool = true, "appliances"
				want = "full=0&name=" + req.BuildName + "&newid=500&pool=appliances&target=pve1"
				disk := ""
				if tc.otherDisk {
					disk = `,"scsi1":"local:base-9000-disk-1.qcow2"`
				}
				routes["GET /api2/json/nodes/pve1/qemu/9000/config"] = func(w http.ResponseWriter, _ *http.Request) {
					store := "source"
					if tc.moved && calls.Load() != 0 {
						store = "ceph"
					}
					fmt.Fprintf(w, `{"data":{"template":1,"scsi0":"%s:base-9000-disk-0","ide2":"local:vm-9000-cloudinit,media=cdrom"%s}}`, store, disk)
				}
				routes["GET /api2/json/storage"] = say(fmt.Sprintf(`{"data":[{"storage":"source","type":%q},{"storage":"local","type":"dir"},{"storage":"ceph","type":"rbd"}]}`, tc.storageType))
				status := "available"
				if tc.inactive {
					status = "unknown"
				}
				routes["GET /api2/json/cluster/resources"] = say(fmt.Sprintf(`{"data":[{"type":"storage","node":"pve1","storage":"source","status":%q}]}`, status))
			}
			checks := 0
			req.SourceOK = func(context.Context) error {
				checks++
				return nil
			}
			clone := b.routes()[clonePath]
			routes[clonePath] = func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != want {
					t.Errorf("clone body = %q, %v; want %q", body, err, want)
				}
				if calls.Add(1) == 1 && tc.lock {
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"errors":{"lock":"can't lock file '/var/lock/qemu-server/lock-9000.conf' - got timeout"}}`)
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				clone(w, r)
			}
			cr, err := b.service(t, routes).CreateServer(t.Context(), req)
			if tc.failure != "" {
				var wantCalls int32
				if tc.moved {
					wantCalls = 1
				}
				if err == nil || !strings.Contains(err.Error(), tc.failure) || calls.Load() != wantCalls || b.started != 0 {
					t.Fatalf("create = %v after %d clone calls and %d starts; want %q after %d clone calls and no starts", err, calls.Load(), b.started, tc.failure, wantCalls)
				}
				return
			}
			var wantCalls int32 = 1
			if tc.lock {
				wantCalls++
			}
			if err != nil || cr == nil || calls.Load() != wantCalls || b.started != 1 {
				t.Fatalf("create = %v after %d clone calls and %d starts; want %d clone calls and one start", err, calls.Load(), b.started, wantCalls)
			}
			if checks != int(wantCalls) {
				t.Fatalf("caller checked the source %d times; want %d", checks, wantCalls)
			}
		})
	}
}
