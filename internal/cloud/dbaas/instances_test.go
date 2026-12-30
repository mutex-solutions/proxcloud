package dbaas

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// stuckDatabase is a database of three instances after a failover from <cluster>-1 to <cluster>-2: the old primary has an
// hour of no readiness behind it and says in its log that its history is another one.
func stuckDatabase(t *testing.T, engine string) (*fakeAPI, *Service, DatabaseSpec, map[string]any, string) {
	t.Helper()
	api := newFakeAPI()
	s := NewWithAPI(api, testConfig(), "svc-dbaas")
	spec := testSpec(engine, testConfig().Engines[engine].Default)
	if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	api.ops = nil
	name := cnpgClusterName(engine, spec.ID)
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	reported := map[string]any{}
	var names []any
	api.pvcs = map[string]map[string]any{}
	for i, timeline := range []float64{4, 5, 5} {
		n := fmt.Sprintf("%s-%d", name, i+1)
		names = append(names, n)
		reported[n] = map[string]any{"timeLineID": timeline}
		status := "True"
		if i == 0 {
			status = "False"
		}
		api.pods[key("pc-db-p1", n)] = map[string]any{"metadata": map[string]any{"name": n, "uid": "pod-" + n}, "status": map[string]any{"phase": "Running",
			"conditions": []any{map[string]any{"type": "Ready", "status": status, "lastTransitionTime": ago(time.Hour)}}}}
		api.pvcs[key("pc-db-p1", n)] = map[string]any{"metadata": map[string]any{"name": n, "uid": "pvc-" + n, "labels": map[string]any{"cnpg.io/cluster": name}}}
	}
	api.logs = map[string]string{key("pc-db-p1", name+"-1"): ago(2*time.Hour) + " started\n" + ago(5*time.Second) +
		` {"record":{"error_severity":"FATAL","message":"requested timeline 5 is not a child of this server's history"}}` + "\n" + ago(time.Second) + " retrying\n"}
	cluster := map[string]any{"metadata": map[string]any{"name": name}, "spec": map[string]any{"instances": 3.0},
		"status": map[string]any{"currentPrimary": name + "-2", "targetPrimary": name + "-2", "currentPrimaryTimestamp": ago(time.Hour),
			"readyInstances": 2.0, "instanceNames": names, "instancesReportedState": reported}}
	api.crs["clusters"] = map[string]map[string]any{key("pc-db-p1", name): cluster}
	return api, s, spec, cluster, name
}

func setReady(api *fakeAPI, name, status string, since time.Duration) {
	cond := readyCondition(api.pods[key("pc-db-p1", name)])
	cond["status"], cond["lastTransitionTime"] = status, time.Now().Add(-since).UTC().Format(time.RFC3339)
}

// The row names the instance that does not follow its primary, since when and why, whether its pod is Ready or not, and
// nothing while it may still catch up.
func TestInstanceThatDoesNotFollowIsNamed(t *testing.T) {
	for _, engine := range []string{EnginePostgreSQL, EngineFerretDB} {
		for name, tc := range map[string]struct {
			change func(api *fakeAPI, c map[string]any, name string)
			why    string // "" = nothing is named
			manual bool   // named, and a rebuild is not offered
		}{
			"history went another way": {func(*fakeAPI, map[string]any, string) {}, "another way", false},
			"up, and on the old timeline": {func(api *fakeAPI, c map[string]any, name string) {
				setReady(api, name+"-1", "True", time.Hour)
				c["status"].(map[string]any)["readyInstances"] = 3.0
			}, "another way", false},
			"the primary dropped the changes": {func(api *fakeAPI, _ map[string]any, name string) {
				api.logs[key("pc-db-p1", name+"-1")] = time.Now().UTC().Format(time.RFC3339Nano) + " ERROR: requested WAL segment 0000 has already been removed"
			}, "no longer has the changes", false},
			"ahead of the primary on its timeline": {func(api *fakeAPI, _ map[string]any, name string) {
				api.logs[key("pc-db-p1", name+"-1")] = time.Now().UTC().Format(time.RFC3339) + " requested starting point 0/5000000 is ahead of the WAL flush position of this server 0/4000000"
			}, "another way", false},
			"pg_rewind could not reach the primary": {func(api *fakeAPI, _ map[string]any, name string) {
				api.logs[key("pc-db-p1", name+"-1")] = time.Now().UTC().Format(time.RFC3339) + ` pg_rewind: error: connection to server at "pc-d-1-rw", port 5432 failed: Connection refused`
			}, "does not say why", true},
			"no reason in the log": {func(api *fakeAPI, _ map[string]any, _ string) { api.logs = nil }, "does not say why", true},
			"no reason, and it may still be starting": {func(api *fakeAPI, _ map[string]any, name string) {
				api.logs = nil
				setReady(api, name+"-1", "False", 10*time.Minute)
			}, "", false},
			"just after the failover": {func(api *fakeAPI, _ map[string]any, name string) { setReady(api, name+"-1", "False", time.Minute) }, "", false},
			"the reason is old, it follows again": {func(api *fakeAPI, _ map[string]any, name string) {
				setReady(api, name+"-1", "True", time.Hour)
				api.logs[key("pc-db-p1", name+"-1")] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) + " requested timeline 5 is not a child of this server's history"
			}, "", false},
			"handing over": {func(_ *fakeAPI, c map[string]any, name string) {
				c["status"].(map[string]any)["targetPrimary"] = name + "-3"
			}, "", false},
			"waits for a node": {func(api *fakeAPI, _ map[string]any, name string) {
				api.pods[key("pc-db-p1", name+"-1")]["status"].(map[string]any)["phase"] = "Pending"
			}, "", false},
			"the primary itself": {func(api *fakeAPI, c map[string]any, name string) {
				c["status"].(map[string]any)["currentPrimary"], c["status"].(map[string]any)["targetPrimary"] = name+"-1", name+"-1"
			}, "", false},
		} {
			api, s, _, c, cluster := stuckDatabase(t, engine)
			tc.change(api, c, cluster)
			rows, err := s.SyncProvider("RegionOne", "p1").List(t.Context())
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows %v, %v", rows, err)
			}
			got, _ := rows[0].Data["database"].(map[string]any)["stuck_instances"].([]any)
			if tc.why == "" {
				if got != nil {
					t.Errorf("%s, %s: %v", engine, name, got)
				}
				continue
			}
			if len(got) != 1 {
				t.Errorf("%s, %s: %v", engine, name, got)
				continue
			}
			one := got[0].(map[string]any)
			since, err := time.Parse(time.RFC3339, digStr(one, "since"))
			if one["name"] != cluster+"-1" || !strings.Contains(digStr(one, "reason"), tc.why) || one["rebuild"] != !tc.manual || err != nil || time.Since(since).Round(time.Minute) != time.Hour {
				t.Errorf("%s, %s: %v", engine, name, one)
			}
		}
	}
}

// A rebuild deletes the volume and the pod of the one instance that cannot follow, by their uids, and nothing in every
// other case: the primary, one that follows, a primary that is not ready, a handover, a volume that is another's.
func TestRebuildInstance(t *testing.T) {
	for _, engine := range []string{EnginePostgreSQL, EngineFerretDB} {
		for name, tc := range map[string]struct {
			instance string
			change   func(api *fakeAPI, c map[string]any, name string)
			err      string
		}{
			"the one that cannot follow": {"-1", nil, ""},
			"the primary":                {"-2", nil, "is the primary"},
			"one that follows":           {"-3", nil, "Nothing says now"},
			"another database's":         {"-9", nil, "no instance"},
			"the primary is not ready":   {"-1", func(api *fakeAPI, _ map[string]any, name string) { setReady(api, name+"-2", "False", time.Second) }, "last good copy"},
			"the primary has no pod":     {"-1", func(api *fakeAPI, _ map[string]any, name string) { delete(api.pods, key("pc-db-p1", name+"-2")) }, "last good copy"},
			"no reason in the log":       {"-1", func(api *fakeAPI, _ map[string]any, _ string) { api.logs = nil }, "Nothing says now"},
			"about to be the primary": {"-1", func(_ *fakeAPI, c map[string]any, name string) {
				c["status"].(map[string]any)["targetPrimary"] = name + "-1"
			}, "is the primary"},
			"handing over": {"-1", func(_ *fakeAPI, c map[string]any, name string) {
				c["status"].(map[string]any)["targetPrimary"] = name + "-3"
			}, "handing over"},
			"a volume of another database": {"-1", func(api *fakeAPI, _ map[string]any, name string) {
				api.pvcs[key("pc-db-p1", name+"-1")]["metadata"].(map[string]any)["labels"] = map[string]any{"cnpg.io/cluster": "pc-d-other"}
			}, "nothing was deleted"},
			"an older role of the provider": {"-1", func(api *fakeAPI, _ map[string]any, _ string) {
				api.refuse = &kamajik8s.APIError{Status: http.StatusForbidden}
			}, "no permission"},
		} {
			api, s, spec, c, cluster := stuckDatabase(t, engine)
			if tc.change != nil {
				tc.change(api, c, cluster)
			}
			err := s.RebuildInstance(t.Context(), "p1", spec.ID, engine, cluster+tc.instance)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || len(api.ops) != 0 {
					t.Errorf("%s, %s: %v, did %v", engine, name, err, api.ops)
				}
				continue
			}
			one := cluster + "-1"
			if want := []string{"del:persistentvolumeclaims/" + one + "@pvc-" + one, "del:pods/" + one + "@pod-" + one}; err != nil || !slices.Equal(api.ops, want) {
				t.Errorf("%s, %s: %v, did %v, want %v", engine, name, err, api.ops, want)
			}
		}
		api, s, spec, _, cluster := stuckDatabase(t, engine)
		if err := s.RebuildInstance(t.Context(), "p2", spec.ID, engine, cluster+"-1"); err == nil || len(api.ops) != 0 {
			t.Errorf("%s: another project's database: %v, did %v", engine, err, api.ops)
		}
	}
}

// The acceptance of #1314, rehearsed offline with the fakes: while a replica falls behind, the primary goes on with its
// writes, and what the primary keeps for that replica stays bounded where it can. With backups the log kept for one that
// does not read has the limit of the chart (max_slot_wal_keep_size), and the page names the instance with the way out and
// no warning of a full disk; without them nothing keeps the log, and the page says the disk can fill and what helps.
// PostgreSQL 18 does not stream again to a slot the primary dropped, even after the backups: the way out is the rebuild,
// which is TestRebuildInstance; one that reads the archive and streams again (PostgreSQL 15 to 17) is
// TestInstanceThatLostItsPlaceIsNamed's "it streams again". The stop at a full disk and the growth that ends it are
// TestFullDiskIsOnTheRow and the ResizeStorage tests. FerretDB shares these paths (cnpgClusterName); the rehearsal
// reads one engine. What it cannot replace stays owed to a lab: the bounded log under sustained writes on a real
// primary, with the backup-on and backup-off controls.
func TestStuckReplicaControlsWithAndWithoutBackups(t *testing.T) {
	line := func(ago time.Duration, text string) string {
		return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) + ` {"record":{"message":"` + text + `"}}` + "\n"
	}
	const lost18 = `could not start WAL streaming: ERROR:  can no longer access replication slot \"_cnpg_x_3\"`
	api, s, spec, c, cluster := stuckDatabase(t, EnginePostgreSQL)
	st := c["status"].(map[string]any)
	// -1 followed the failover, so that only -3, up on the primary's timeline, falls behind.
	st["readyInstances"] = 3.0
	st["instancesReportedState"].(map[string]any)[cluster+"-1"] = map[string]any{"timeLineID": 5.0}
	setReady(api, cluster+"-1", "True", time.Hour)
	row := func(s *Service) map[string]any {
		t.Helper()
		rows, err := s.SyncProvider("RegionOne", "p1").List(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows %v, %v", rows, err)
		}
		return rows[0].Data["database"].(map[string]any)
	}
	one := func(d map[string]any, cluster string, wantSince time.Duration) map[string]any {
		t.Helper()
		stuck, _ := d["stuck_instances"].([]any)
		if len(stuck) != 1 {
			t.Fatalf("stuck %v", stuck)
		}
		one := stuck[0].(map[string]any)
		if one["name"] != cluster+"-3" || one["rebuild"] != true {
			t.Fatalf("stuck %v", one)
		}
		since, err := time.Parse(time.RFC3339, digStr(one, "since"))
		if err != nil || time.Since(since).Round(time.Minute) != wantSince {
			t.Fatalf("stuck %v", one)
		}
		return one
	}

	// With backups: the limit of the chart is on the Cluster, and the page names -3 with the way out of the backups and
	// no warning of a full disk.
	c["spec"].(map[string]any)["plugins"] = []any{map[string]any{"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true}}
	c["spec"].(map[string]any)["postgresql"] = map[string]any{"parameters": map[string]any{slotLimitParam: "5120MB"}}
	api.logs[key("pc-db-p1", cluster+"-3")] = line(4*time.Minute, lost18) + line(time.Minute, lost18)
	d := row(s)
	if d["disk_full"] != nil {
		t.Fatalf("disk_full %v", d)
	}
	if reason := digStr(one(d, cluster, 4*time.Minute), "reason"); !strings.Contains(reason, "reads them from the backups") || strings.Contains(reason, "the disk can fill") {
		t.Fatalf("reason %q", reason)
	}

	// PostgreSQL 18 does not stream to the dropped slot again: the rebuild deletes the volume and the pod of -3, and the
	// new copy of the primary leaves the page naming nothing.
	api.ops = nil
	if err := s.RebuildInstance(t.Context(), "p1", spec.ID, EnginePostgreSQL, cluster+"-3"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"del:persistentvolumeclaims/" + cluster + "-3@pvc-" + cluster + "-3", "del:pods/" + cluster + "-3@pod-" + cluster + "-3"}; !slices.Equal(api.ops, want) {
		t.Fatalf("rebuild did %v, want %v", api.ops, want)
	}
	delete(api.pods, key("pc-db-p1", cluster+"-3"))
	delete(api.logs, key("pc-db-p1", cluster+"-3"))
	if d := row(s); d["stuck_instances"] != nil {
		t.Fatalf("after the rebuild: %v", d["stuck_instances"])
	}

	// Without backups: nothing limits what the primary keeps for -3, and the page says the disk can fill and what
	// helps. One whose changes the primary has dropped already ("the removed" log of a slot that is gone) is named for
	// the lost writes instead: nothing keeps those, so no disk warning follows (TestInstanceThatLostItsPlaceIsNamed).
	api2, s2, _, c2, cluster2 := stuckDatabase(t, EnginePostgreSQL)
	st2 := c2["status"].(map[string]any)
	st2["readyInstances"] = 3.0
	st2["instancesReportedState"].(map[string]any)[cluster2+"-1"] = map[string]any{"timeLineID": 5.0}
	setReady(api2, cluster2+"-1", "True", time.Hour)
	setReady(api2, cluster2+"-3", "False", 6*time.Minute)
	api2.logs[key("pc-db-p1", cluster2+"-3")] = line(5*time.Minute, `{"record":{"message":"requested timeline 5 is not a child of this server's history"}}`) + line(time.Minute, "retrying")
	d = row(s2)
	reason := digStr(one(d, cluster2, 6*time.Minute), "reason")
	for _, want := range []string{"another way", "the disk can fill", "rebuild it, or grow the storage"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("reason %q lacks %q", reason, want)
		}
	}
	if limitsSlots(c2) {
		t.Fatal("a database without backups has no limit")
	}

	// Left unfixed without backups, the primary's disk fills: the row says the disk is full and to grow the storage, and
	// the naming of the instances waits for the primary to be back.
	st2["phase"] = phaseDiskFull
	d = row(s2)
	if d["disk_full"] != true || !strings.Contains(digStr(d, "status_message"), "The disk is full. Grow the storage") || d["stuck_instances"] != nil {
		t.Fatalf("full: %v", d)
	}
}
