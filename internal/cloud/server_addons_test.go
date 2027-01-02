package cloud

import (
	"fmt"
	"reflect"
	"testing"
)

// The size of a server's snapshots is that of its disks. One that another writer put on the row since this one loaded it
// stays: this one read before, or read nothing and has the size of then.
func TestMergeServerAddonsKeepsAChangedSnapshotSize(t *testing.T) {
	row := func(gib any) map[string]any {
		return map[string]any{"server": map[string]any{"snapshots": map[string]any{"diskGb": gib,
			"items": []any{map[string]any{"name": "s1", "createdAt": "2026-11-07T01:00:00Z"}}}}}
	}
	none := map[string]any{"server": map[string]any{}}
	for name, tc := range map[string]struct {
		before, cur map[string]any
		read, want  int
	}{
		"grew meanwhile":       {row(100), row(float64(120)), 100, 120},
		"unchanged, read anew": {row(float64(100)), row(100), 120, 120},
		"new since":            {none, row(120), 100, 120},
		"first":                {none, none, 100, 100},
	} {
		fresh := row(tc.read)
		MergeServerAddons(tc.before, tc.cur, fresh)
		snaps := fresh["server"].(map[string]any)["snapshots"].(map[string]any)
		if fmt.Sprint(snaps["diskGb"]) != fmt.Sprint(tc.want) || len(snaps["items"].([]any)) != 1 {
			t.Errorf("%s: %v, want %d GB", name, snaps, tc.want)
		}
	}
}

// A rollback takes the VM's protection tags back for a moment: the protection is up with another start or none. It runs on.
// One that has no sync yet is a new one, and so is the old one's end.
func TestMergeServerAddonsKeepsTheStartOfARunningProtection(t *testing.T) {
	row := func(pr map[string]any) map[string]any {
		return map[string]any{"server": map[string]any{"protection": pr}}
	}
	stored := map[string]any{"state": "active", "diskGb": 8, "since": "2026-11-07T01:00:00Z"}
	for name, tc := range map[string]struct{ read, want map[string]any }{
		"up, no start":           {map[string]any{"state": "degraded", "diskGb": 9}, map[string]any{"state": "degraded", "diskGb": 9, "since": "2026-11-07T01:00:00Z"}},
		"up, another start":      {map[string]any{"state": "active", "diskGb": 8, "since": "2026-11-05T01:00:00Z"}, stored},
		"syncing, no sync yet":   {map[string]any{"state": "syncing", "diskGb": 8, "lastSync": 0}, map[string]any{"state": "syncing", "diskGb": 8, "lastSync": 0}},
		"syncing, synced before": {map[string]any{"state": "syncing", "diskGb": 8, "lastSync": 9}, map[string]any{"state": "syncing", "diskGb": 8, "lastSync": 9, "since": "2026-11-07T01:00:00Z"}},
		"gone":                   {nil, nil},
		"on shared storage":      {map[string]any{"state": "active", "mode": "shared"}, map[string]any{"state": "active", "mode": "shared"}},
	} {
		fresh := row(tc.read)
		if tc.read == nil {
			delete(fresh["server"].(map[string]any), "protection")
		}
		MergeServerAddons(row(stored), row(stored), fresh)
		if got := fresh["server"].(map[string]any)["protection"]; tc.want == nil && got != nil || tc.want != nil && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: protection %v, want %v", name, got, tc.want)
		}
	}
}
