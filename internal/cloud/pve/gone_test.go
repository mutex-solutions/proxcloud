package pve

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// nextIDOf answers GET /cluster/nextid?vmid= as Proxmox does, from the whole guest list and not from what the token sees.
func nextIDOf(held bool) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("vmid")
		if held {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"errors":{"vmid":"VM %s already exists"}}`, id)
			return
		}
		fmt.Fprintf(w, `{"data":%q}`, id)
	}
}

// Only a proof makes a VM gone: a list that lacks it is what the token may see, not what the cluster has.
func TestAVMIsGoneOnlyWithAProof(t *testing.T) {
	const ours, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	listed := `{"type":"qemu","vmid":101,"node":"pve1","pool":"pc-p2","status":"running"}`
	refused := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	for _, tc := range []struct {
		name, list, uuid string
		smbios           string // of the guest that is listed
		nextid           func(http.ResponseWriter, *http.Request)
		gone, unseen     bool
	}{
		{name: "the number is free", nextid: nextIDOf(false), gone: true},
		{name: "the token does not see the guest that holds the number", nextid: nextIDOf(true), unseen: true},
		{name: "Proxmox does not say whether the number is free", nextid: refused},
		{name: "another VM has the number", list: listed, uuid: ours, smbios: other, nextid: nextIDOf(true), gone: true},
		{name: "the VM is in another pool", list: listed, uuid: ours, smbios: ours, nextid: nextIDOf(true)},
		{name: "the row has no UUID to compare", list: listed, smbios: other, nextid: nextIDOf(true)},
		{name: "the guest has no UUID to compare", list: listed, uuid: ours, nextid: nextIDOf(true)},
		{name: "a container has the number", list: strings.Replace(listed, "qemu", "lxc", 1), uuid: ours, nextid: nextIDOf(true), gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/resources":           say(`{"data":[` + tc.list + `]}`),
				"GET /api2/json/cluster/nextid":              tc.nextid,
				"GET /api2/json/nodes/pve1/qemu/101/config":  say(`{"data":{"name":"x","smbios1":"uuid=` + tc.smbios + `"}}`),
				"GET /api2/json/nodes/pve1/qemu/101/pending": say(`{"data":[]}`),
			})
			s := &Service{C: c, PoolPrefix: "pc-"}
			check := func(what string, err error) {
				t.Helper()
				var unseen *VMUnseenError
				if (err == nil) != tc.gone || errors.As(err, &unseen) != tc.unseen {
					t.Errorf("%s: %v, want gone %v, unseen %v", what, err, tc.gone, tc.unseen)
				}
				var refusal *ConflictError
				if tc.unseen && (!strings.Contains(err.Error(), "/vms/101") || !errors.As(err, &refusal) || !strings.Contains(refusal.Msg, "cannot see the VM") || !strings.Contains(refusal.Msg, "101")) {
					t.Errorf("%s: the refusal does not say what to look at: %v", what, err)
				}
			}
			rows, err := c.ClusterResources(t.Context(), "vm")
			if err != nil {
				t.Fatal(err)
			}
			check("VMGone", s.VMGone(t.Context(), rows, 101, tc.uuid))
			check("RowsGone of a server", s.RowsGone(t.Context(), "pc-p1", []cloud.CloudResource{{Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{"pveUUID": tc.uuid}}}))
			if tc.list == "" { // a listed VM of another pool is refused as before
				vm, err := s.ResolveVM(t.Context(), "p1", "101")
				check("ResolveVM", err)
				if vm != nil {
					t.Errorf("ResolveVM found %+v", vm)
				}
			}
		})
	}
}

// RowsGone asks nothing about a VM of the pool, a row that never got a VM, or a row of another kind.
func TestRowsOfThePoolNeedNoProof(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/cluster/resources": say(`{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"pc-p1","status":"running"}]}`),
		"GET /api2/json/cluster/nextid":    nextIDOf(true),
	})
	s := &Service{C: c, PoolPrefix: "pc-"}
	rows := []cloud.CloudResource{
		{Type: cloud.TypeServer, ExternalID: "101"},
		{Type: cloud.TypeServer, ExternalID: "pc-build-x"},
		{Type: cloud.TypeVolume, ExternalID: "z:vm-101-disk-0", Data: map[string]any{"volume": map[string]any{"vmid": 101}}},
		{Type: cloud.TypeNetwork, ExternalID: "102"},
	}
	if err := s.RowsGone(t.Context(), "pc-p1", rows); err != nil {
		t.Fatal(err)
	}
	err := s.RowsGone(t.Context(), "pc-p1", append(rows,
		cloud.CloudResource{Type: cloud.TypeImage, ExternalID: "103"},
		cloud.CloudResource{Type: cloud.TypeVolume, ExternalID: "z:vm-104-disk-0", Data: map[string]any{"volume": map[string]any{"vmid": 104}}}))
	if err == nil || !strings.Contains(err.Error(), "number 103") || !strings.Contains(err.Error(), "number 104") {
		t.Fatalf("hidden template and hidden carrier: %v", err)
	}

	_, c = fakePVE(t, fakeRoutes{"GET /api2/json/cluster/resources": func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"data":null}`) }})
	if err := (&Service{C: c, PoolPrefix: "pc-"}).RowsGone(t.Context(), "pc-p1", rows); err == nil {
		t.Fatal("an answer without a list was taken for an empty one")
	}
}

// A wait of the metering names the VMs it waits for.
func TestInventoryNamesTheVMsMissingFromThePage(t *testing.T) {
	s, _ := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Pool: "pc-p1", Name: "a", Tags: "proxcloud"}}, map[int]VMConfig{}, fakeRoutes{
		"GET /api2/json/pools/pc-p1": say(`{"data":{"poolid":"pc-p1","members":[{"id":"qemu/103","type":"qemu","vmid":103,"node":"n1"},{"id":"qemu/101","type":"qemu","vmid":101,"node":"n1"},{"id":"qemu/102","type":"qemu","vmid":102,"node":"n1"}]}}`),
	})
	_, err := s.readVMInventory(t.Context(), "p1", cloud.TypeServer, nil, false)
	if err == nil || !strings.Contains(err.Error(), "pool pc-p1 contains a VM missing from the page: 102, 103 (") {
		t.Fatalf("%v", err)
	}
}

// A failed create gives back what it holds only once it is older than any create and nothing of it can be left.
func TestABuildIsGoneOnlyWithAProof(t *testing.T) {
	const ours, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	old, young := newBuildName(nowUTC().Add(-buildingGrace-time.Minute)), NewBuildName()
	vm := func(vmid int, name string) string {
		return fmt.Sprintf(`{"type":"qemu","vmid":%d,"node":"pve1","name":%q}`, vmid, name)
	}
	for _, tc := range []struct {
		name, build, list, uuid string
		vmid                    int
		config                  string // of the guest under 101
		held, gone              bool
	}{
		{name: "the number is free", build: old, vmid: 101, uuid: ours, gone: true},
		{name: "no number is known", build: old, gone: true},
		{name: "a create can still be at work", build: young, vmid: 101, uuid: ours},
		{name: "no build name", vmid: 101, uuid: ours},
		{name: "the clone is there under a number that is not known", build: old, list: vm(102, old)},
		{name: "a hidden guest has the number", build: old, vmid: 101, uuid: ours, held: true},
		{name: "the VM got its server's name", build: old, list: vm(101, "web"), vmid: 101, uuid: ours, config: `"name":"web","smbios1":"uuid=` + ours + `"`, held: true},
		{name: "another VM has the number", build: old, list: vm(101, "web"), vmid: 101, uuid: ours, config: `"name":"web","smbios1":"uuid=` + other + `"`, held: true, gone: true},
		{name: "another VM has the number of a clone that did not end", build: old, list: vm(101, "web"), vmid: 101, config: `"name":"web"`, held: true, gone: true},
		{name: "a clone that was cut off has the number", build: old, list: vm(101, ""), vmid: 101, config: `"lock":"clone"`, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/resources":           say(`{"data":[` + tc.list + `]}`),
				"GET /api2/json/cluster/nextid":              nextIDOf(tc.held),
				"GET /api2/json/nodes/pve1/qemu/101/config":  say(`{"data":{` + tc.config + `}}`),
				"GET /api2/json/nodes/pve1/qemu/101/pending": say(`{"data":[]}`),
			})
			rows, err := c.ClusterResources(t.Context(), "vm")
			if err != nil {
				t.Fatal(err)
			}
			s := &Service{C: c, PoolPrefix: "pc-"}
			if err := s.BuildGone(t.Context(), rows, tc.build, tc.vmid, tc.uuid); (err == nil) != tc.gone {
				t.Errorf("%v, want gone %v", err, tc.gone)
			}
			if s.BuildGone(t.Context(), nil, old, 0, "") == nil {
				t.Error("no list at all counts as a proof")
			}
		})
	}
}
