package project

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A guarded delete destroys a server only when each of its disks is a row of this server that nothing else is moving. A
// delete that takes the volumes along (cascade) writes no mark, so this check is all that holds it.
func TestGuardedDeleteNeedsEveryDiskOnRecord(t *testing.T) {
	ctx, db := t.Context(), kamajiGroupsLeaseDB(t)
	h := &Handler{cloud: cloud.NewRepo(db)}
	if err := db.C("cloudResource").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	server := &cloud.CloudResource{ServiceID: "svc", ExternalID: "101", Type: cloud.TypeServer, Data: map[string]any{"pveUUID": "u1"}}
	boot := pve.VMDisk{Slot: "scsi0", VolID: "store:vm-101-disk-0", Boot: true}
	data := pve.VMDisk{Slot: "scsi1", VolID: "store:vm-101-disk-1"}
	for name, tc := range map[string]struct {
		row   pgdoc.M // changes of the data volume's row; nil = no row
		disks []pve.VMDisk
		ok    bool
	}{
		"on record":                   {pgdoc.M{}, []pve.VMDisk{boot, data}, true},
		"a move is open":              {pgdoc.M{"movingSince": time.Now().UTC()}, []pve.VMDisk{boot, data}, false},
		"the disk is gone":            {pgdoc.M{}, []pve.VMDisk{boot}, false},
		"of an earlier server":        {pgdoc.M{"data": pgdoc.M{"volume": pgdoc.M{"vmid": 101, "pveUUID": "u0"}}}, []pve.VMDisk{boot, data}, false},
		"a disk that no row is about": {nil, []pve.VMDisk{boot, data}, false},
	} {
		for _, cascade := range []bool{true, false} {
			project := pgdoc.NewID()
			if tc.row != nil {
				row := pgdoc.M{"_id": pgdoc.NewID(), "projectId": project, "serviceId": "svc", "type": cloud.TypeVolume, "externalId": data.VolID,
					"data": pgdoc.M{"volume": pgdoc.M{"vmid": 101, "pveUUID": "u1"}}}
				for k, v := range tc.row {
					row[k] = v
				}
				if _, err := db.C("cloudResource").InsertOne(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			marked := map[string]*keptMark{}
			err := h.pveGuardVolumeRows(ctx, &Project{ID: project}, server, tc.disks, cascade, marked)
			if (err == nil) != tc.ok || (len(marked) == 1) != (tc.ok && !cascade) {
				t.Errorf("%s, cascade %t: %v, %d rows marked", name, cascade, err, len(marked))
			}
		}
	}
}
