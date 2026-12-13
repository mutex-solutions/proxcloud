package templateupdates

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// Placement: per node only the ACTIVE storages with import / images content, the provider's configured
// import storage first, nodes sorted; a placement not in that list is refused (fail closed).
func TestPlacementOptionsAndAllowed(t *testing.T) {
	up := pve.StorageNodeState{Active: true}
	caps := map[string]pve.StorageCapability{
		"a-import":   {Content: []string{"import"}, Nodes: map[string]pve.StorageNodeState{"pve1": up}},
		"nas-import": {Content: []string{"import", "iso"}, Nodes: map[string]pve.StorageNodeState{"pve1": up, "pve2": up}},
		"local-zfs":  {Content: []string{"images", "rootdir"}, Nodes: map[string]pve.StorageNodeState{"pve2": up, "pve1": up, "pve3": {}}},
		"ceph":       {Content: []string{"images"}, Nodes: map[string]pve.StorageNodeState{"pve1": up}},
		"iso-only":   {Content: []string{"iso"}, Nodes: map[string]pve.StorageNodeState{"pve4": up}},
	}
	got := PlacementOptions(caps, "nas-import")
	want := []PlacementOption{
		{Node: "pve1", ImportStorages: []string{"nas-import", "a-import"}, DiskStorages: []string{"ceph", "local-zfs"}},
		{Node: "pve2", ImportStorages: []string{"nas-import"}, DiskStorages: []string{"local-zfs"}},
		{Node: "pve4", ImportStorages: []string{}, DiskStorages: []string{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options:\n got %+v\nwant %+v", got, want)
	}
	if out := PlacementOptions(nil, ""); out == nil || len(out) != 0 {
		t.Fatalf("no storage: %#v (must be an empty list, not null)", out)
	}
	for _, c := range []struct {
		node, imp, disk string
		ok              bool
	}{
		{"pve1", "nas-import", "local-zfs", true},
		{"pve1", "a-import", "ceph", true},
		{"pve2", "a-import", "local-zfs", false},   // import storage not on that node
		{"pve2", "nas-import", "ceph", false},      // disk storage not on that node
		{"pve3", "nas-import", "local-zfs", false}, // inactive there
		{"pve1", "local-zfs", "nas-import", false}, // contents swapped
		{"pve4", "", "", false},
		{"pve9", "nas-import", "local-zfs", false}, // unknown node
	} {
		if PlacementAllowed(got, c.node, c.imp, c.disk) != c.ok {
			t.Errorf("PlacementAllowed(%s, %s, %s) != %v", c.node, c.imp, c.disk, c.ok)
		}
	}
}

// A list served from the cache answers the time GitHub was asked, not the time of the read; Check now, other sandbox
// names and an expired cache ask GitHub again and answer the time of that call.
func TestDiscoverCachedListKeepsCheckedAt(t *testing.T) {
	asked := 0
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := t0
	s := &Service{Token: func(context.Context) (string, string, error) { return "fake-token", "int-1", nil },
		now: func() time.Time { return clock }}
	s.SetRegistryFactory(func(string) (Registry, error) { asked++; return &fakeRegistry{}, nil })
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		at        time.Duration
		sandbox   string
		refresh   bool
		asked     int
		checkedAt time.Duration
	}{
		{"first read", 0, "ubuntu", false, 1, 0},
		{"cached read", time.Minute, "ubuntu", false, 1, 0},
		{"check now", 90 * time.Second, "ubuntu", true, 2, 90 * time.Second},
		{"other sandbox names", 100 * time.Second, "debian", false, 3, 100 * time.Second},
		{"cache about to expire", 100*time.Second + cacheTTL - time.Second, "debian", false, 3, 100 * time.Second},
		{"cache expired", 100*time.Second + cacheTTL, "debian", false, 4, 100*time.Second + cacheTTL},
	} {
		clock = t0.Add(c.at)
		d, err := s.Discover(ctx, nil, []string{c.sandbox}, c.refresh)
		if err != nil {
			t.Fatal(err)
		}
		if want := t0.Add(c.checkedAt); asked != c.asked || !d.CheckedAt.Equal(want) {
			t.Fatalf("%s: asked GitHub %d times, checkedAt %v, want %d and %v", c.name, asked, d.CheckedAt, c.asked, want)
		}
	}
}

// What EnqueueVM refuses for the request itself is ErrRefused, so a caller that retries knows not to.
func TestEnqueueVMRefusalIsErrRefused(t *testing.T) {
	s := &Service{VMEnabled: true}
	if _, err := s.EnqueueVM(context.Background(), VMRequest{Digest: "pending", ConfirmDigest: "pending"}, "a"); !errors.Is(err, ErrRefused) ||
		err.Error() != "confirm the exact digest to import" {
		t.Fatalf("err %v", err)
	}
}
