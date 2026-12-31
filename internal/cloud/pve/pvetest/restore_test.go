package pvetest

import (
	"maps"
	"testing"
)

// The fake against what the source of Proxmox does with three configs that real servers have.
func TestRestoreNamesDisksInSlotOrder(t *testing.T) {
	for _, tt := range []struct {
		name               string
		cur, archive, want map[string]string
	}{
		{"attached in the other order",
			map[string]string{"scsi0": "z:vm-1-disk-0", "scsi1": "z:vm-1-disk-2", "scsi2": "z:vm-1-disk-1"},
			map[string]string{"scsi0": "z:vm-1-disk-0", "scsi1": "z:vm-1-disk-2", "scsi2": "z:vm-1-disk-1"},
			map[string]string{"scsi0": "z:vm-1-disk-0", "scsi1": "z:vm-1-disk-1", "scsi2": "z:vm-1-disk-2"}},
		{"ISO server",
			map[string]string{"sata0": "z:vm-1-disk-0", "efidisk0": "z:vm-1-disk-1", "tpmstate0": "z:vm-1-disk-2", "scsi1": "z:vm-1-disk-3"},
			map[string]string{"sata0": "z:vm-1-disk-0", "efidisk0": "z:vm-1-disk-1", "tpmstate0": "z:vm-1-disk-2", "scsi1": "z:vm-1-disk-3"},
			map[string]string{"efidisk0": "z:vm-1-disk-0", "sata0": "z:vm-1-disk-1", "scsi1": "z:vm-1-disk-2", "tpmstate0": "z:vm-1-disk-3"}},
		{"a disk on a slot the backup does not have",
			map[string]string{"scsi0": "z:vm-1-disk-0", "scsi7": "z:vm-1-disk-1", "vmgenid": "g"},
			map[string]string{"scsi0": "z:vm-1-disk-0,size=8G", "scsi1": "z:vm-1-disk-1,size=4G", "ide2": "z:vm-1-cloudinit,media=cdrom", "scsi3": "z:vm-1-disk-5,backup=0"},
			map[string]string{"scsi0": "z:vm-1-disk-0,size=8G", "scsi1": "z:vm-1-disk-2,size=4G", "ide2": "z:vm-1-cloudinit,media=cdrom", "unused0": "z:vm-1-disk-1"}},
	} {
		if got := Restore(1, tt.cur, tt.archive); !maps.Equal(got, tt.want) {
			t.Errorf("%s:\n got %v\nwant %v", tt.name, got, tt.want)
		}
	}
}
