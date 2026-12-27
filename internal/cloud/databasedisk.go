package cloud

import (
	"maps"
	"time"
)

// databaseDiskFor is how long a reading is shown when none follows (the job reads every five minutes).
const databaseDiskFor = 20 * time.Minute

// ShowDatabaseDisk puts the last reading of a database's disk (DatabaseDisk) on the row a client gets, as
// data.database.disk and data.database.storage_shortfall. A reading ends by its age also while nothing
// refreshes the row. It is for the answer alone: a row that is stored again must not have been through here.
func (r *CloudResource) ShowDatabaseDisk(now time.Time) {
	ShowDatabaseDisk(r.Data, r.DatabaseDisk, now)
	r.DatabaseDisk = nil
}

// ShowDatabaseDisk is the method of that name for a row read as a plain document. A reading that is too old, or of
// another size or number of instances than the row says now, is not known: neither fine nor full.
func ShowDatabaseDisk(data, reading map[string]any, now time.Time) {
	db, _ := data["database"].(map[string]any)
	if db == nil || reading == nil {
		return
	}
	stamp, _ := reading["read_at"].(string)
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil || now.Sub(at) > databaseDiskFor || reading["storage_gib"] != db["storage_gib"] || reading["replicas"] != db["replicas"] {
		if reading["state"] != nil {
			db["disk"] = map[string]any{"state": "unknown", "read_at": stamp}
		}
		return
	}
	if capacity, _ := reading["capacity"].(map[string]any); capacity["message"] != nil {
		db["storage_shortfall"] = capacity
	}
	if reading["state"] == nil { // engines with capacity only
		return
	}
	disk := maps.Clone(reading)
	for _, own := range []string{"storage_gib", "replicas", "warned", "capacity"} {
		delete(disk, own)
	}
	db["disk"] = disk
}
