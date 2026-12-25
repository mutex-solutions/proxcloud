package cloud

import (
	"testing"
	"time"
)

// A reading is shown while it is young and of what the row says now. Otherwise the use is not known, whatever it said.
func TestShowDatabaseDisk(t *testing.T) {
	now := time.Now()
	reading := func(state string, ago time.Duration, size, replicas any) map[string]any {
		return map[string]any{"state": state, "read_at": now.Add(-ago).UTC().Format(time.RFC3339), "storage_gib": size, "replicas": replicas, "warned": true, "message": "m"}
	}
	for name, tc := range map[string]struct {
		reading map[string]any
		state   any
	}{
		"young":                   {reading("almost_full", 5*time.Minute, 20.0, 1.0), "almost_full"},
		"an old ok":               {reading("ok", time.Hour, 20.0, 1.0), "unknown"},
		"an old full":             {reading("full", time.Hour, 20.0, 1.0), "unknown"},
		"without a time":          {map[string]any{"state": "ok", "storage_gib": 20.0, "replicas": 1.0}, "unknown"},
		"of the smaller disk":     {reading("full", time.Minute, 10.0, 1.0), "unknown"},
		"the growth, row not yet": {reading("ok", time.Minute, 40.0, 1.0), "unknown"},
		"of fewer instances":      {reading("ok", time.Minute, 20.0, 3.0), "unknown"},
		"never read":              {nil, nil},
	} {
		row := &CloudResource{DatabaseDisk: tc.reading, Data: map[string]any{"database": map[string]any{"name": "a", "storage_gib": 20.0, "replicas": 1.0}}}
		row.ShowDatabaseDisk(now)
		db := row.Data["database"].(map[string]any)
		disk, _ := db["disk"].(map[string]any)
		if disk["state"] != tc.state || disk["storage_gib"] != nil || disk["warned"] != nil || row.DatabaseDisk != nil || (disk["message"] != nil) != (tc.state == "almost_full") {
			t.Errorf("%s: %v", name, db)
		}
	}
	(&CloudResource{Data: map[string]any{"server": map[string]any{}}, DatabaseDisk: reading("ok", 0, nil, nil)}).ShowDatabaseDisk(now) // no database
}
