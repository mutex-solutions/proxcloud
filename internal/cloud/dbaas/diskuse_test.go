package dbaas

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

const gib = 1 << 30

// filled is a volume of 5 GiB with percent of it in use.
func filled(percent int64) VolumeUse {
	return VolumeUse{Used: percent * 5 * gib / 100, Free: (100 - percent) * 5 * gib / 100}
}

// failedWrite is a line of an instance's log as CloudNativePG writes it.
func failedWrite(ago time.Duration, code, message string) string {
	return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) + ` {"level":"info","logger":"postgres","msg":"record","record":{"error_severity":"ERROR","sql_state_code":"` +
		code + `","message":"` + message + `"}}` + "\n"
}

const noSpace = `could not extend file \"base/5/16384\": No space left on device`

// diskRow is a database as its row says it, with 20 GiB.
func diskRow(id, engine string, replicas float64, was map[string]any) DiskDatabase {
	return DiskDatabase{ID: id, Was: was, Data: map[string]any{"database": map[string]any{"engine": engine, "replicas": replicas, "storage_gib": 20.0}}}
}

func TestDiskUse(t *testing.T) {
	const a, b, c = 40, 50, 60 // -2 is the primary (stuckDatabase)
	type use = map[int]VolumeUse
	type M = map[string]any
	all := func(p int64) use { return use{1: filled(a), 2: filled(p), 3: filled(c)} }
	free := func(n int64) use { return use{1: filled(a), 2: {Used: 5*gib - n, Free: n}, 3: filled(c)} }
	status := func(c M) M { return c["status"].(M) }
	stop := func(c M) { status(c)["phase"] = phaseDiskFull }
	grown := func(ago time.Duration) M {
		return M{"state": "unknown", "storage_gib": 20.0, "grown_at": stamp(time.Now().Add(-ago))}
	}
	failed := failedWrite(time.Minute, "53100", noSpace)
	warned, full := M{"state": "almost_full", "warned": true}, M{"state": "full", "warned": true}
	for name, tc := range map[string]struct {
		volumes use
		was     M
		log     string
		change  func(cluster M)
		gone    bool // the Cluster cannot be read
		logGone bool
		state   string
		percent any
		says    string
		listed  string // the instances of the reading, "" = one for each volume, "-" = none
	}{
		"room enough":                         {volumes: all(b), state: "ok", percent: 60},
		"under the border":                    {volumes: all(84), state: "ok", percent: 84},
		"at the border":                       {volumes: all(85), state: "almost_full", percent: 85, says: "-2 is 85 % full"},
		"a warning stays a little under it":   {volumes: all(82), was: warned, state: "almost_full", percent: 82, says: "82 %"},
		"and ends":                            {volumes: all(81), was: warned, state: "ok", percent: 81},
		"it stays over a reading that failed": {volumes: all(82), was: M{"state": "unknown", "warned": true}, state: "almost_full", percent: 82, says: "82 %"},
		"no reading":                          {state: "unknown"},
		"no reading, warned before":           {was: warned, state: "unknown"},
		"one instance not read":               {volumes: use{1: filled(a), 2: filled(b)}, state: "unknown"},
		"one not read, another almost full":   {volumes: use{1: filled(a), 2: filled(90)}, state: "almost_full", percent: 90, says: "90 %"},
		"not a page left on the primary":      {volumes: free(4096), state: "full", percent: 99, says: "writes that need more room fail"},
		"a little left, and no write failed":  {volumes: free(12 << 20), state: "almost_full", percent: 99, says: "before writes fail"},
		"no room on another instance":         {volumes: use{1: {Used: 5 * gib}, 2: filled(b), 3: filled(c)}, state: "almost_full", percent: 100, says: "-1 is 100 % full"},
		"full, and a checkpoint gave a bit":   {volumes: free(40 << 20), was: full, state: "full", percent: 99, says: "can fail again"},
		"full, and there is more free now":    {volumes: free(70 << 20), was: full, state: "almost_full", percent: 98, says: "98 %"},
		"the Cluster cannot be read":          {volumes: free(0), gone: true, state: "unknown", listed: "-"},
		"the full primary hands over":         {volumes: free(0), log: failed, change: func(c M) { status(c)["targetPrimary"] = "another" }, state: "almost_full", percent: 100, says: "100 %"},
		"an instance was replaced": {volumes: all(b), change: func(c M) {
			n := status(c)["instanceNames"].([]any)
			n[2] = strings.TrimSuffix(n[2].(string), "3") + "4"
		}, state: "unknown", listed: "1 2"},
		"a full one that was replaced": {volumes: use{1: filled(a), 2: filled(b), 3: filled(99)}, change: func(c M) {
			n := status(c)["instanceNames"].([]any)
			n[2] = strings.TrimSuffix(n[2].(string), "3") + "4"
		}, state: "unknown", listed: "1 2"},
		"more instances asked for than made":     {volumes: use{2: filled(b)}, change: func(c M) { status(c)["instanceNames"] = status(c)["instanceNames"].([]any)[1:2] }, state: "unknown"},
		"a write failed, and it is full":         {volumes: free(1 << 20), log: failed, state: "full", percent: 99, says: "The disk is full: a write failed at "},
		"a write failed, and there is some":      {volumes: all(86), log: failed, state: "almost_full", percent: 86, says: "A write failed at "},
		"a write failed, no reading":             {log: failed, state: "full", says: "How much is free now is not known"},
		"it failed, and there is room now":       {volumes: all(b), log: failed, state: "ok", percent: 60},
		"it failed, and only another is full":    {volumes: use{1: filled(90), 2: filled(b), 3: filled(c)}, log: failed, state: "almost_full", percent: 90, says: "The disk of instance"},
		"it failed long ago":                     {log: failedWrite(20*time.Minute, "53100", noSpace), state: "unknown"},
		"it failed before the storage grew":      {log: failedWrite(5*time.Minute, "53100", noSpace), was: grown(2 * time.Minute), state: "unknown"},
		"it failed right after the growth":       {log: failed, was: grown(2 * time.Minute), state: "unknown"},
		"the same, and it is full still":         {volumes: free(0), log: failed, was: grown(2 * time.Minute), state: "unknown", listed: "-"},
		"the same, read when that is over":       {log: failedWrite(4*time.Minute, "53100", noSpace), was: grown(12 * time.Minute), state: "unknown"},
		"the same, read much later":              {log: failedWrite(14*time.Minute, "53100", noSpace), was: grown(17 * time.Minute), state: "unknown"},
		"it failed long after the growth":        {log: failed, was: grown(12 * time.Minute), state: "full", says: "A write failed at "},
		"it failed, and the row has just more":   {log: failed, was: M{"state": "full", "storage_gib": 10.0}, state: "unknown"},
		"grown, and the volume has not yet":      {volumes: all(91), was: grown(time.Minute), state: "unknown", listed: "-"},
		"grown, and the volume is full still":    {volumes: free(0), was: grown(time.Minute), state: "unknown", listed: "-"},
		"grown, seen by the size alone":          {volumes: all(91), was: M{"state": "almost_full", "warned": true, "storage_gib": 10.0}, state: "unknown", listed: "-"},
		"grown, and the volume has":              {volumes: all(b), was: grown(time.Minute), state: "ok", percent: 60},
		"grown long enough ago, and full":        {volumes: free(0), was: grown(11 * time.Minute), state: "full", percent: 100, says: "fail"},
		"a sort had no room, and gave it back":   {log: failedWrite(time.Minute, "53100", `could not write to file \"base/pgsql_tmp/pgsql_tmp1.0\": No space left on device`), state: "unknown"},
		"a customer's text about it":             {log: failedWrite(time.Minute, "P0001", noSpace+` \"sql_state_code\":\"53100\"`), state: "unknown"},
		"the log cannot be read":                 {volumes: all(97), log: failed, logGone: true, state: "almost_full", percent: 97, says: "97 %"},
		"it has stopped: the row says it":        {change: stop, state: "full"},
		"it has stopped, and was measured":       {volumes: free(0), change: stop, state: "full", percent: 100},
		"it has stopped, and seems to have room": {volumes: all(b), change: stop, state: "full", percent: 60},
		"it has stopped, and has just grown":     {volumes: free(0), change: stop, was: grown(2 * time.Minute), state: "unknown", listed: "-"},
	} {
		for _, engine := range []string{EnginePostgreSQL, EngineFerretDB} {
			api, s, spec, cr, cluster := stuckDatabase(t, engine)
			volumes, want := Volumes{}, []string{}
			for _, n := range slices.Sorted(maps.Keys(tc.volumes)) {
				volumes.Add("pc-db-p1", fmt.Sprintf("%s-%d", cluster, n), tc.volumes[n])
				want = append(want, fmt.Sprint(n))
			}
			if tc.listed != "" {
				want = strings.Fields(strings.Trim(tc.listed, "-"))
			}
			volumes.Add("pc-db-p2", cluster+"-2", filled(100)) // another project's
			volumes.Add("pc-db-p1", cluster+"-b-staging-1", filled(100))
			api.logs = map[string]string{key("pc-db-p1", cluster+"-2"): tc.log}
			api.failDelete = map[string]bool{cluster + "-2": tc.logGone}
			if tc.change != nil {
				tc.change(cr)
			}
			if tc.gone {
				delete(api.crs, "clusters")
			}
			got := s.DiskUse(t.Context(), "p1", []DiskDatabase{diskRow(spec.ID, engine, 3, tc.was)}, volumes, time.Now())[0]
			var listed []string
			instances, _ := got["instances"].([]any)
			for _, i := range instances {
				listed = append(listed, strings.TrimPrefix(digStr(i.(M), "name"), cluster+"-"))
			}
			if got["state"] != tc.state || got["used_percent"] != tc.percent || (tc.says == "") != (got["message"] == nil) || !strings.Contains(digStr(got, "message"), tc.says) ||
				!slices.Equal(listed, want) || got["read_at"] == nil || got["storage_gib"] != 20.0 || got["replicas"] != 3.0 {
				t.Errorf("%s, %s: %v", name, engine, got)
			}
		}
	}
}

// What a reading leaves for the next one: that a warning stands, through readings that failed, and since when the size is new.
func TestDiskReadingCarriesOn(t *testing.T) {
	now := time.Now()
	row := diskRow("x", EnginePostgreSQL, 1, nil).Data
	for name, tc := range map[string]struct {
		was    map[string]any
		warned any
		grown  string
	}{
		"first":              {nil, nil, ""},
		"warned":             {map[string]any{"warned": true, "storage_gib": 20.0}, true, ""},
		"smaller before":     {map[string]any{"storage_gib": 10.0}, nil, stamp(now)},
		"grown a while ago":  {map[string]any{"storage_gib": 20.0, "grown_at": stamp(now.Add(-24 * time.Minute))}, nil, stamp(now.Add(-24 * time.Minute))},
		"grown long ago":     {map[string]any{"storage_gib": 20.0, "grown_at": stamp(now.Add(-26 * time.Minute))}, nil, ""},
		"noted, row not yet": {map[string]any{"storage_gib": 40, "grown_at": stamp(now)}, nil, stamp(now)},
	} {
		got := UnknownDisk(row, tc.was, now)
		if got["state"] != "unknown" || got["warned"] != tc.warned || digStr(got, "grown_at") != tc.grown || got["storage_gib"] != 20.0 {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := GrownDisk(row, nil, 40, now); got["state"] != "unknown" || got["storage_gib"] != 40 || digStr(got, "grown_at") != stamp(now) {
		t.Errorf("a growth with no reading before: %v", got)
	}
}

// countingAPI counts the reads that a look at a disk makes, and notes the longest that one waits for a log. slow is the pod
// whose log does not come before the reader gives up.
type countingAPI struct {
	*fakeAPI
	lists, logs int
	slow        string
	longest     time.Duration
}

func (c *countingAPI) ListCRs(ctx context.Context, group, version, plural, ns, sel string) ([]map[string]any, error) {
	c.lists++
	return c.fakeAPI.ListCRs(ctx, group, version, plural, ns, sel)
}

func (c *countingAPI) PodLogs(ctx context.Context, ns, pod, container string, tail int) (string, error) {
	c.logs++
	if end, ok := ctx.Deadline(); ok {
		c.longest = max(c.longest, time.Until(end))
	}
	if pod == c.slow {
		return "", context.DeadlineExceeded
	}
	return c.fakeAPI.PodLogs(ctx, ns, pod, container, tail)
}

func oneInstance(id string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": id}, "status": map[string]any{"instanceNames": []any{id + "-1"}, "currentPrimary": id + "-1", "targetPrimary": id + "-1"}}
}

// A project of many databases lists the Clusters once, and reads the log of none that has room.
func TestDiskUseOfManyDatabasesIsCheap(t *testing.T) {
	api := &countingAPI{fakeAPI: newFakeAPI()}
	api.crs["clusters"] = map[string]map[string]any{}
	s, volumes, dbs := NewWithAPI(api, testConfig(), "svc-dbaas"), Volumes{}, []DiskDatabase{}
	for i := range 50 {
		id := fmt.Sprintf("pc-d-%d", i)
		api.crs["clusters"][key("pc-db-p1", id)] = oneInstance(id)
		dbs = append(dbs, diskRow(id, EnginePostgreSQL, 1, nil))
		volumes.Add("pc-db-p1", id+"-1", filled(40))
	}
	if got := s.DiskUse(t.Context(), "p1", dbs, volumes, time.Now()); len(got) != 50 || got[49]["state"] != "ok" || api.lists != 1 || api.logs != 0 {
		t.Errorf("%d answers, the last %v, %d lists and %d logs", len(got), got[len(got)-1], api.lists, api.logs)
	}
}

// A log that does not come leaves time for the database after it.
func TestSlowLogLeavesTimeForTheNextDatabase(t *testing.T) {
	api := &countingAPI{fakeAPI: newFakeAPI(), slow: "pc-d-1-1"}
	api.crs["clusters"] = map[string]map[string]any{key("pc-db-p1", "pc-d-1"): oneInstance("pc-d-1"), key("pc-db-p1", "pc-d-2"): oneInstance("pc-d-2")}
	api.fakeAPI.logs = map[string]string{key("pc-db-p1", "pc-d-2-1"): failedWrite(time.Minute, "53100", noSpace)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	got := NewWithAPI(api, testConfig(), "svc-dbaas").DiskUse(ctx, "p1", []DiskDatabase{diskRow("pc-d-1", EnginePostgreSQL, 1, nil), diskRow("pc-d-2", EnginePostgreSQL, 1, nil)}, nil, time.Now())
	if got[0]["state"] != "unknown" || got[1]["state"] != "full" || api.longest > 5*time.Second {
		t.Errorf("%v, a log was waited for %v", got, api.longest)
	}
}

// A MariaDB is measured by the same volumes. Its log is not read.
func TestDiskUseOfMariaDB(t *testing.T) {
	const id = "pc-d-m"
	for name, tc := range map[string]struct {
		uses     []VolumeUse
		replicas float64
		status   map[string]any
		target   any
		state    string
	}{
		"room":                        {[]VolumeUse{filled(40)}, 1, nil, nil, "ok"},
		"almost full":                 {[]VolumeUse{filled(90)}, 1, nil, nil, "almost_full"},
		"full, the only instance":     {[]VolumeUse{{Used: 5 * gib}}, 1, nil, nil, "full"},
		"no reading":                  {nil, 1, nil, nil, "unknown"},
		"the primary is full":         {[]VolumeUse{filled(40), {Used: 5 * gib}}, 2, map[string]any{"currentPrimary": id + "-1"}, 1.0, "full"},
		"another is full":             {[]VolumeUse{{Used: 5 * gib}, filled(40)}, 2, map[string]any{"currentPrimary": id + "-1"}, 1.0, "almost_full"},
		"the full primary hands over": {[]VolumeUse{filled(40), {Used: 5 * gib}}, 2, map[string]any{"currentPrimary": id + "-1"}, 0.0, "almost_full"},
	} {
		api := &countingAPI{fakeAPI: newFakeAPI()}
		api.crs["mariadbs"] = map[string]map[string]any{key("pc-db-p1", id): {"metadata": map[string]any{"name": id}, "status": tc.status,
			"spec": map[string]any{"replicas": tc.replicas, "replication": map[string]any{"primary": map[string]any{"podIndex": tc.target}}}}}
		volumes := Volumes{}
		for i, use := range tc.uses {
			volumes.Add("pc-db-p1", fmt.Sprintf("storage-%s-%d", id, i), use)
		}
		got := NewWithAPI(api, testConfig(), "svc-dbaas").DiskUse(t.Context(), "p1", []DiskDatabase{diskRow(id, EngineMariaDB, tc.replicas, nil)}, volumes, time.Now())[0]
		if got["state"] != tc.state || api.logs != 0 || (tc.replicas == 1 && strings.Contains(digStr(got, "message"), "instance")) {
			t.Errorf("%s: %v, %d logs", name, got, api.logs)
		}
	}
	for engine, want := range map[string]bool{EnginePostgreSQL: true, EngineFerretDB: true, EngineMariaDB: true, EngineMySQL: false, EngineValkey: false, EngineOpenSearch: false, EngineKafka: false} {
		if MeasuresDisk(engine) != want {
			t.Errorf("%s is measured: %v", engine, !want)
		}
	}
}

// A volume without a size is no reading, and the reserve of a file system is no room.
func TestVolumesAdd(t *testing.T) {
	v := Volumes{}
	v.Add("n", "db-1", VolumeUse{})
	v.Add("n", "db-2", VolumeUse{Used: -1, Free: 5})
	if len(v) != 0 {
		t.Errorf("%v", v)
	}
	if p := (VolumeUse{Used: 95, Free: 0}).percent(); p != 100 {
		t.Errorf("95 of 100 used and 5 reserved: %d %%", p)
	}
}
