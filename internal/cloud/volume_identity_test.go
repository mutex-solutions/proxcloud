package cloud

import (
	"testing"
	"time"
)

func uidRow() *CloudResource {
	return &CloudResource{Type: TypeVolume, ID: "row", UID: "stable", VolumeBillingID: "birth", ProjectID: "p", ServiceID: "s", ExternalID: "z:vm-100-disk-1",
		Data: map[string]any{"volume": map[string]any{"vmid": 100, "pveUUID": "vm", "identity": "c-1", "slot": "scsi1"}}}
}

func TestVolumeUIDRefresh(t *testing.T) {
	cur := uidRow()
	fresh := uidRow()
	fresh.ID, fresh.UID, fresh.VolumeBillingID = "", "", ""
	volumeData(fresh)["vmid"] = float64(100)
	volumeData(fresh)["slot"] = "unused0"
	if !volumeRefreshAllowed(cur, fresh) {
		t.Fatal("detach refused")
	}
	for _, field := range []string{"uid", "volumeBillingId"} {
		if _, ok := toDbRecord(cur)[field]; ok {
			t.Fatalf("refresh can set %s", field)
		}
	}
	for key, value := range map[string]any{"vmid": 101, "pveUUID": "replacement", "identity": "c-2", "k8sCluster": "pvc", "holderCarrier": true, "volumeMovingSince": "then"} {
		other := uidRow()
		volumeData(other)[key] = value
		if volumeRefreshAllowed(cur, other) {
			t.Errorf("accepted changed %s", key)
		}
	}
	stamp := time.Now().Add(-2 * MoveKeepFor)
	cur.MovingSince = &stamp
	if !cur.Moving(time.Now()) || eligibleVolume(cur) || volumeRefreshAllowed(cur, fresh) {
		t.Fatal("expired unresolved UID became eligible")
	}
	cur.UID = ""
	if cur.Moving(time.Now()) {
		t.Fatal("legacy expiry changed")
	}
}

func TestVolumeUIDArchive(t *testing.T) {
	cr := uidRow()
	h := historyOf(cr, time.Now())
	if h.CloudResourceID != "row" || h.UID != "stable" || h.VolumeBillingID != "birth" {
		t.Fatal(h)
	}
}

func TestVolumeUIDRestoreCAS(t *testing.T) {
	cr := uidRow()
	now := time.Now().UTC()
	cr.MovingSince = &now
	m := VolumeMove{RowID: cr.ID, UID: cr.UID, Service: cr.ServiceID, Project: cr.ProjectID, Source: cr.ExternalID, VMID: 100, UUID: "vm", Stamp: &now, Revision: InventorySnapshotHash(cr)}
	if !m.restoredRow(cr) || !m.matches(cr) {
		t.Fatal("exact row refused")
	}
	volumeData(cr)["size"] = 16
	if m.restoredRow(cr) {
		t.Fatal("stale snapshot accepted")
	}
	cr.UID = "replacement"
	if m.matches(cr) {
		t.Fatal("reused locator accepted")
	}
}
