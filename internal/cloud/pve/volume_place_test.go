package pve

import (
	"errors"
	"maps"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestMatchVolumes(t *testing.T) {
	row := func(id, name, node, slot string, size int) *cloud.CloudResource {
		return &cloud.CloudResource{ID: id, Type: cloud.TypeVolume, ExternalID: name, Data: map[string]any{"volume": map[string]any{"availability_zone": node, "slot": slot, "size": size}}}
	}
	disk := func(slot, name string, size int) VMDisk {
		return VMDisk{Slot: slot, VolID: name, Storage: slotStorage(name), SizeGiB: size}
	}
	one, two := row("one", "s:d1", "a", "scsi2", 1), row("two", "s:d2", "a", "scsi1", 2)
	for name, c := range map[string]struct {
		rows  []*cloud.CloudResource
		node  string
		disks []VMDisk
		away  error // nil = it went away and came back, errNo = it did not
		want  map[string]string
	}{
		"moved, names swapped":         {rows: []*cloud.CloudResource{one, two}, node: "b", disks: []VMDisk{disk("scsi1", "s:d1", 2), disk("scsi2", "s:d2", 1)}, want: map[string]string{"one": "s:d2", "two": "s:d1"}},
		"moved, a disk grown since":    {rows: []*cloud.CloudResource{one, two}, node: "b", disks: []VMDisk{disk("scsi1", "s:d1", 5), disk("scsi2", "s:d2", 1)}, want: map[string]string{"one": "s:d2", "two": "s:d1"}},
		"moved, slots swapped before":  {rows: []*cloud.CloudResource{one, two}, node: "b", disks: []VMDisk{disk("scsi1", "s:d1", 1), disk("scsi2", "s:d2", 2)}},
		"moved, size not known":        {rows: []*cloud.CloudResource{one}, node: "b", disks: []VMDisk{disk("scsi2", "s:d1", 0)}},
		"moved, detached before":       {rows: []*cloud.CloudResource{one, two}, node: "b", disks: []VMDisk{disk("scsi1", "s:d1", 2), disk("unused0", "s:d2", 1)}},
		"moved, disk removed before":   {rows: []*cloud.CloudResource{one, two}, node: "b", disks: []VMDisk{disk("scsi1", "s:d1", 2)}, want: map[string]string{"two": "s:d1"}},
		"moved, shared keeps its name": {rows: []*cloud.CloudResource{row("one", "nfs:d1", "a", "scsi2", 1), row("two", "nfs:d2", "a", "scsi1", 1)}, node: "b", disks: []VMDisk{disk("scsi1", "nfs:d1", 1), disk("scsi2", "nfs:d2", 1)}, want: map[string]string{"one": "nfs:d1", "two": "nfs:d2"}},
		"not moved, another slot":      {rows: []*cloud.CloudResource{one, two}, node: "a", disks: []VMDisk{disk("scsi1", "s:d2", 2), disk("unused0", "s:d1", 1)}, away: errNo, want: map[string]string{"one": "s:d1", "two": "s:d2"}},
		"not moved, slots swapped":     {rows: []*cloud.CloudResource{one, two}, node: "a", disks: []VMDisk{disk("scsi1", "s:d1", 1), disk("scsi2", "s:d2", 2)}, away: errNo, want: map[string]string{"one": "s:d1", "two": "s:d2"}},
		"there and back":               {rows: []*cloud.CloudResource{one, two}, node: "a", disks: []VMDisk{disk("scsi1", "s:d1", 2), disk("scsi2", "s:d2", 1)}, want: map[string]string{"one": "s:d2", "two": "s:d1"}},
		"there and back, a free name":  {rows: []*cloud.CloudResource{two}, node: "a", disks: []VMDisk{disk("scsi1", "s:d1", 2)}, want: map[string]string{"two": "s:d1"}},
		"task list not readable":       {rows: []*cloud.CloudResource{one, two}, node: "a", disks: []VMDisk{disk("scsi1", "s:d1", 2), disk("scsi2", "s:d2", 1)}, away: errors.New("no answer")},
		"a cluster's disk is no match": {rows: []*cloud.CloudResource{one}, node: "b", disks: []VMDisk{disk("scsi2", "s:vm-9999-pvc-x", 1)}, want: map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := matchVolumes(c.rows, c.node, c.disks, func(storage string) (bool, error) { return storage == "nfs", nil }, func() (bool, error) {
				if errors.Is(c.away, errNo) {
					return false, nil
				}
				return c.away == nil, c.away
			})
			if (err != nil) != (c.want == nil) {
				t.Fatalf("%v, %v", got, err)
			}
			names := map[string]string{}
			for id, d := range got {
				names[id] = d.VolID
			}
			if err == nil && !maps.Equal(names, c.want) {
				t.Fatalf("got %v, want %v", names, c.want)
			}
		})
	}
}

var errNo = errors.New("no")
