package pve

import (
	"fmt"
	"math"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// Only a running VM that is proved, known by its uuid and has figures that can be true is answered; a real 0 is kept.
func TestServerUse(t *testing.T) {
	const uuid = "00000000-0000-4000-8000-000000000101"
	good := ClusterResource{VMID: 101, Status: "running", CPU: 0.25, MaxCPU: 2, Mem: 1 << 29, MaxMem: 1 << 30, Uptime: 60, HasUse: true}
	want := cloud.ServerUse{ExternalID: "101", UUID: uuid, ProjectID: "p1", CPU: 0.25, VCPUs: 2, Mem: 1 << 29, MaxMem: 1 << 30, Uptime: 60}
	for name, tt := range map[string]struct {
		vm         func(*ClusterResource)
		unverified bool
		noUUID     bool
		row        string // the status of its row
		want       func(*cloud.ServerUse)
	}{
		"running":              {want: func(*cloud.ServerUse) {}},
		"idle":                 {vm: func(r *ClusterResource) { r.CPU, r.Mem, r.Uptime = 0, 0, 0 }, want: func(u *cloud.ServerUse) { u.CPU, u.Mem, u.Uptime = 0, 0, 0 }},
		"over its vCPUs":       {vm: func(r *ClusterResource) { r.CPU = 1.02 }, want: func(u *cloud.ServerUse) { u.CPU = 1 }},
		"not proved":           {unverified: true},
		"no uuid":              {noUUID: true},
		"figures missing":      {vm: func(r *ClusterResource) { r.CPU, r.Mem, r.Uptime, r.HasUse = 0, 0, 0, false }},
		"stopped":              {vm: func(r *ClusterResource) { r.Status = "stopped" }},
		"paused":               {vm: func(r *ClusterResource) { r.Status = "paused" }},
		"paused by its row":    {row: "PAUSED"},
		"started for a backup": {vm: func(r *ClusterResource) { r.Status, r.Lock = "prelaunch", "backup" }},
		"on a dead node":       {vm: func(r *ClusterResource) { r.Status, r.NodeDown = "unknown", true }},
		"no vCPUs":             {vm: func(r *ClusterResource) { r.MaxCPU = 0 }},
		"no memory":            {vm: func(r *ClusterResource) { r.MaxMem = 0 }},
		"CPU below 0":          {vm: func(r *ClusterResource) { r.CPU = -0.1 }},
		"CPU not a number":     {vm: func(r *ClusterResource) { r.CPU = math.NaN() }},
		"endless vCPUs":        {vm: func(r *ClusterResource) { r.MaxCPU = math.Inf(1) }},
		"memory below 0":       {vm: func(r *ClusterResource) { r.Mem = -1 }},
		"uptime below 0":       {vm: func(r *ClusterResource) { r.Uptime = -1 }},
	} {
		t.Run(name, func(t *testing.T) {
			vm, cfg, row := good, VMConfig{"smbios1": "uuid=" + uuid}, "ACTIVE"
			if tt.vm != nil {
				tt.vm(&vm)
			}
			if tt.noUUID {
				cfg = VMConfig{}
			}
			if tt.row != "" {
				row = tt.row
			}
			// No Service: a call to Proxmox would panic.
			p := &ServerSyncProvider{projectID: "p1", listed: []ClusterResource{vm}, cached: map[string]*cloud.CloudResource{"101": serverRow("101", row)},
				inventory: &vmInventory{verified: !tt.unverified, configs: map[int]VMConfig{101: cfg}}}
			var expect []cloud.ServerUse
			if tt.want != nil {
				u := want
				tt.want(&u)
				expect = []cloud.ServerUse{u}
			}
			if got := p.Use(); !reflect.DeepEqual(got, expect) {
				t.Errorf("got %+v, want %+v", got, expect)
			}
		})
	}
	if (&ServerSyncProvider{}).Use() != nil {
		t.Error("figures before any List")
	}
}

// A figure that Proxmox did not send is no 0. The VM stays in the inventory, which is what it is billed by.
func TestServerUseMissingFigures(t *testing.T) {
	for counters, want := range map[string]int{
		`,"cpu":0,"mem":0,"uptime":0`:         1,
		`,"cpu":0.5,"mem":1024,"uptime":60`:   1,
		``:                                    0,
		`,"mem":1024,"uptime":60`:             0,
		`,"cpu":0.5,"uptime":60`:              0,
		`,"cpu":0.5,"mem":1024`:               0,
		`,"cpu":null,"mem":1024,"uptime":60`:  0,
		`,"cpu":0.5,"mem":null,"uptime":60`:   0,
		`,"cpu":0.5,"mem":1024,"uptime":null`: 0,
	} {
		_, c := fakePVE(t, fakeRoutes{"GET /api2/json/cluster/resources": say(fmt.Sprintf(
			`{"data":[{"id":"qemu/101","type":"qemu","vmid":101,"node":"n1","name":"a","pool":"pc-p1","status":"running","maxcpu":2,"maxmem":2048,"maxdisk":1%s}]}`, counters))})
		page, err := c.inventoryVMPage(t.Context(), "pc-p1")
		if err != nil || len(page) != 1 {
			t.Errorf("%s: %d VMs: %v", counters, len(page), err)
			continue
		}
		p := &ServerSyncProvider{projectID: "p1", listed: page, inventory: &vmInventory{verified: true,
			configs: map[int]VMConfig{101: {"smbios1": "uuid=00000000-0000-4000-8000-000000000101"}}}}
		if got := p.Use(); len(got) != want {
			t.Errorf("%s: %+v, want %d samples", counters, got, want)
		}
	}
}
