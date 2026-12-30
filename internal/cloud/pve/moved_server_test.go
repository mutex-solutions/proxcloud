package pve

import (
	"maps"
	"strings"
	"testing"
)

func TestMovedServerDisks(t *testing.T) {
	t.Run("attach beside virtio boot", func(t *testing.T) {
		f, s := newPendingCluster(t, pendingPage()[:1])
		maps.Copy(f.cfg[101], VMConfig{"tags": TagMoved, "boot": "order=virtio0", "virtio0": "z:vm-101-disk-0,size=8G", "unused0": "z:vm-101-disk-1"})
		slot, err := s.AttachVolume(t.Context(), "p1", 101, "z:vm-101-disk-1", "")
		if err != nil || slot != "scsi1" || bootSlot(f.cfg[101]) != "virtio0" {
			t.Fatal(slot, err, f.cfg[101])
		}
	})
	t.Run("restore virtio boot", func(t *testing.T) {
		b := newBackupCluster(t)
		b.cfg = `{"tags":"pc-moved","boot":"order=virtio0","virtio0":"z:vm-101-disk-0,size=8G","net0":"virtio=AA:BB,bridge=v1,firewall=1"}`
		b.archive = "tags: pc-moved\nboot: order=virtio0\n" + strings.ReplaceAll(b.archive, "scsi0", "virtio0")
		if _, err := b.s.RestoreServerBackup(t.Context(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes); err != nil || b.restored == nil {
			t.Fatal(err)
		}
	})
}
