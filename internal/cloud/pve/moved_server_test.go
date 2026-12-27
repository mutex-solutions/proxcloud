package pve

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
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
	t.Run("rebuild just the boot disk", func(t *testing.T) {
		var writes []url.Values
		var stopped []string
		routes := rebuildRoutes(t, "running", `{"name":"current"}`, false, &writes, &stopped)
		routes["GET /api2/json/nodes/pve1/qemu/101/config"] = func(w http.ResponseWriter, _ *http.Request) {
			if len(writes) > 1 {
				fmt.Fprint(w, `{"data":{"virtio0":"local-zfs:vm-101-disk-2,size=8G","unused0":"local-zfs:vm-101-disk-0","virtio1":"local-zfs:vm-101-disk-1,size=4G","tags":"pc-moved"}}`)
				return
			}
			fmt.Fprint(w, `{"data":{"boot":"order=virtio0","virtio0":"local-zfs:vm-101-disk-0,size=8G","virtio1":"local-zfs:vm-101-disk-1,size=4G","tags":"pc-moved"}}`)
		}
		_, c := fakePVE(t, routes)
		gone, err := (&Service{C: c, PoolPrefix: "tp-"}).RebuildServer(t.Context(), rebuildReq)
		if err != nil || gone != "local-zfs:vm-101-disk-0" || writes[0].Get("delete") != "virtio0" {
			t.Fatal(gone, err, writes)
		}
		final := writes[len(writes)-1]
		if !HasTag(final.Get("tags"), TagMoved) || final.Get("boot") != "order=virtio0" {
			t.Fatal(final)
		}
	})
}
