package runners

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func candidate() Candidate {
	image := pve.ClusterResource{Type: "qemu", Node: "local", VMID: 9010, Template: 1, Pool: pve.TemplatePool, Tags: "pc-runner-image;pc-img-ubuntu-2404-runner;pc-v-202612301200", MaxDisk: 10 << 30}
	return Candidate{Node: image.Node, MaxCreating: 2, Images: []pve.ClusterResource{image}, HeadroomBytes: 10 << 30, RootStore: pve.StorageCapability{Storage: "local", LinkedClone: true, Type: "lvmthin", Content: []string{"images"}, Nodes: map[string]pve.StorageNodeState{"local": {Active: true, Avail: 70 << 30}}}}
}

func TestRunnerImageIsolation(t *testing.T) {
	c := candidate()
	p := fixture(t)
	for _, suffix := range []string{";pc-public", ";pc-tu-withdrawn"} {
		other := candidate()
		other.Images[0].Tags += suffix
		if _, err := other.place(p, nil); err == nil || len(pve.DiscoverTemplates(other.Images)) != 0 {
			t.Fatalf("accepted %s", suffix)
		}
	}
	for _, bad := range []func(*Candidate){func(c *Candidate) { c.RootStore.Type = "rbd" }, func(c *Candidate) { c.Images[0].Pool = "tenant" }, func(c *Candidate) { c.Images[0].NodeDown = true }, func(c *Candidate) { c.RootStore.LinkedClone = false }, func(c *Candidate) { c.RootStore.Shared = true }, func(c *Candidate) { c.Images[0].MaxDisk = 41 << 30 }} {
		x := candidate()
		bad(&x)
		if _, err := x.place(p, nil); err == nil {
			t.Fatalf("invalid candidate %+v", x)
		}
	}
	v, err := p.Reserve("slot", 0, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if v.Placement, err = c.place(p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = c.place(p, []VM{v}); !errors.Is(err, ErrBlocked) || ShortageOf(err) != ShortStorage {
		t.Fatal("overcommitted store", err)
	}
	if opts, err := v.CloneOptions(p, c); err != nil || opts.Storage != "" || opts.Pool != "proxcloud-runners" || opts.Full || opts.Target != "local" {
		t.Fatalf("%+v, %v", opts, err)
	}
	c.Images[0].VMID++
	if _, err = v.CloneOptions(p, c); err == nil {
		t.Fatal("changed generation")
	}
	c.RootStore.Type = "zfspool"
	c.MaxCreating = 1
	c.RootStore.Nodes[c.Node] = pve.StorageNodeState{Active: true, Avail: 120 << 30}
	if _, err = c.place(p, []VM{v}); err == nil || ShortageOf(err) != "" {
		t.Fatal("create cap", err)
	}
	v.State = Removing
	if _, err = c.place(p, []VM{v}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerDiskDelta(t *testing.T) {
	a := pve.VMStatus{DiskRead: new(int64(1024)), DiskWrite: new(int64(0)), Uptime: 4}
	b := pve.VMStatus{DiskRead: new(int64(2048)), DiskWrite: new(int64(1)), Uptime: 6}
	if d := DiskDelta(a, b); d == nil || d.ReadBytes != 1024 || d.WrittenBytes != 1 {
		t.Fatal(d)
	}
	if DiskDelta(b, a) != nil || DiskDelta(pve.VMStatus{}, b) != nil {
		t.Fatal("unknown should stay unknown")
	}
}

func TestRunnerPending(t *testing.T) {
	p := fixture(t)
	v, err := p.Reserve("slot", 0, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	v.Placement, err = candidate().place(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if held, ok := v.Pending(nil); !ok || held.MaxMem != 8192<<20 || held.MaxCPU != 2 {
		t.Fatal(held)
	}
	if v.RecordClone(123, "") != nil || v.Online(3) == nil {
		t.Fatal("accepted number alone")
	}
	row := pve.ClusterResource{Pool: VMGroup, Node: "local", Name: v.BuildName, MaxCPU: 1, MaxMem: 1024 << 20}
	if held, ok := v.Pending(map[int]pve.ClusterResource{123: row}); !ok || held.MaxMem != 7168<<20 || held.MaxCPU != 1 {
		t.Fatal(held)
	}
	row.Name = "other"
	if held, _ := v.Pending(map[int]pve.ClusterResource{123: row}); held.MaxCPU != 2 {
		t.Fatal("reused number")
	}
	if v.RecordClone(123, "uuid") != nil {
		t.Fatal("generation")
	}
	row.Name = v.RunnerName
	row.MaxCPU = 2
	row.MaxMem = 8192 << 20
	if _, ok := v.Pending(map[int]pve.ClusterResource{123: row}); ok {
		t.Fatal("counted whole VM twice")
	}
}
