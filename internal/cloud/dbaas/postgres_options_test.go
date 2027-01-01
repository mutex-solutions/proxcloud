package dbaas

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// optionsFixture is a running PostgreSQL 18 database of three instances with a completed backup, at a location that offers
// every option. use is the answer of the look into the logical databases.
func optionsFixture(t *testing.T, chart string, use ...string) (*Service, *fakeAPI, DatabaseSpec) {
	t.Helper()
	_, api, old, spec := oldDatabase(t)
	cfg := postgresTestConfig(chart)
	cfg.PostgresRuntime = map[string]PostgresRuntimeOption{auditOption: {SQLVersion: pgauditVersion},
		postgisOption: {SQLVersion: "3.7.1", Image: gisImage}, cronOption: {SQLVersion: "1.6", Image: cronImage}}
	spec.Version = "18"
	values := BuildValues(cfg, spec)
	values["postgresql"].(map[string]any)["parameters"] = map[string]any{"work_mem": "8MB"}
	old["spec"] = BuildApplication(cfg, spec, "svc", "", values)["spec"]
	settleOptions(t, api, spec)
	api.crs["backups"] = map[string]map[string]any{key(NamespaceFor(spec.ProjectID), spec.ID+"-1"): {
		"metadata": map[string]any{"name": spec.ID + "-1", "creationTimestamp": "2026-12-30T00:00:00Z"},
		"spec":     map[string]any{"cluster": map[string]any{"name": spec.ID}}, "status": map[string]any{"phase": "completed", "majorVersion": 18.0}}}
	s := NewWithAPI(copyReadAPI{api}, cfg, "svc")
	s.optionUse = func(_ context.Context, _ ConnInfo, _ *x509.CertPool, _ string, gone []string) ([]string, []string, error) {
		for _, name := range gone {
			if slices.Contains(use, name) {
				return nil, []string{optionLabels[name] + " in app"}, nil
			}
		}
		return []string{"app", "reports"}, nil, nil
	}
	api.ops = nil
	return s, api, spec
}

// settleOptions is the moment when ArgoCD and CloudNativePG are done with what the Application asks for.
func settleOptions(t *testing.T, api *fakeAPI, spec DatabaseSpec) {
	t.Helper()
	markApplied(api, spec.ID)
	markLive(api, spec.ID)
	app := api.apps[key("argocd", spec.ID)]
	app["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"}
	values, ns := appValues(app), NamespaceFor(spec.ProjectID)
	cluster, _ := postgresCluster(t, values)
	cluster["metadata"].(map[string]any)["name"] = spec.ID
	cluster["status"] = map[string]any{"phase": phaseHealthy, "readyInstances": 3.0}
	api.crs["clusters"] = map[string]map[string]any{key(ns, spec.ID): cluster}
	var volumes, mounts []any
	for name, option := range optionsOf(values) {
		if pkg, ok := option.(map[string]any); ok {
			volume := "ext-" + strings.ReplaceAll(name, "_", "-")
			volumes = append(volumes, map[string]any{"name": volume, "image": map[string]any{"reference": pkg["image"]}})
			mounts = append(mounts, map[string]any{"name": volume, "mountPath": "/extensions/" + name})
		}
	}
	for i := range 3 {
		name, role := fmt.Sprintf("%s-%d", spec.ID, i+1), "replica"
		if i == 0 {
			role = "primary"
		}
		instancePod(api, spec, name, role, digStr(cluster, "spec", "imageName"), true)
		pod := api.pods[key(ns, name)]
		pod["metadata"].(map[string]any)["labels"].(map[string]any)["app.kubernetes.io/instance"] = spec.ID
		pod["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "True"}}
		pod["spec"].(map[string]any)["volumes"] = volumes
		containerNamed(dig(pod, "spec", "containers"), "postgres")["volumeMounts"] = mounts
	}
}

func wantOptions(t *testing.T, data map[string]any) PostgresOptions {
	t.Helper()
	want, err := ParsePostgresOptions(data)
	if err != nil {
		t.Fatal(err)
	}
	return want
}

func TestParsePostgresOptions(t *testing.T) {
	for _, data := range []map[string]any{
		nil, {"confirm": true}, {"options": []any{"pgaudit"}}, {"options": map[string]any{"pgaudit": nil}}, {"options": map[string]any{"pgaudit": "on"}},
		{"options": map[string]any{"postgis_raster": true}}, {"options": map[string]any{"pgaudit": true}, "image": "x"}, {"cronDatabase": "a,b"},
	} {
		if _, err := ParsePostgresOptions(data); err == nil {
			t.Errorf("accepted %v", data)
		}
	}
}

func TestPostgresOptionsChangeInOneRollout(t *testing.T) {
	s, api, spec := optionsFixture(t, "0.8.0")
	app := func() map[string]any { return api.apps[key("argocd", spec.ID)] }
	before := plainJSON(appValues(app())).(map[string]any)
	set := func(data map[string]any, changed, restarts bool) {
		t.Helper()
		api.ops = nil
		c, r, err := s.SetPostgresOptions(t.Context(), spec.ProjectID, spec.ID, wantOptions(t, data))
		if err != nil || c != changed || r != restarts || (len(api.ops) == 1) != changed {
			t.Fatalf("%v: changed %t, restarts %t, %v, wrote %v", data, c, r, err, api.ops)
		}
	}
	all := map[string]any{"options": map[string]any{"queryStatistics": true, "pgaudit": true, "postgis": true, "pg_cron": true}, "cronDatabase": "reports", "confirm": true}
	set(all, true, true)
	set(all, false, false) // also while the first one is on its way
	delete(all, "confirm")
	set(all, false, false)
	after := plainJSON(appValues(app())).(map[string]any)
	if got, want := optionsOf(after), (map[string]any{"queryStatistics": true, "pgaudit": true, "postgis": gisPackage(), "pg_cron": cronPackage()}); !reflect.DeepEqual(got, want) {
		t.Errorf("options %v, want %v", got, want)
	}
	for _, name := range []string{"queryStatistics", "pgaudit", "extensions"} {
		delete(after["postgresql"].(map[string]any), name)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the change touched other values:\n%v\n%v", before, after)
	}
	settleOptions(t, api, spec)

	// A newer pin at the location moves no database that has the package.
	s.cfg.PostgresRuntime[postgisOption] = PostgresRuntimeOption{SQLVersion: "3.7.1", Image: strings.Replace(gisImage, "aaaa", "cccc", 1)}
	set(map[string]any{"options": map[string]any{"postgis": true}, "confirm": true}, false, false)
	// Pausing the scheduler is a reload.
	set(map[string]any{"cronPaused": true}, true, false)
	settleOptions(t, api, spec)
	set(map[string]any{"cronPaused": true}, false, false)
	api.ops = nil
	if _, _, err := s.SetPostgresOptions(t.Context(), spec.ProjectID, spec.ID, wantOptions(t, map[string]any{"cronPaused": false})); err == nil || !strings.Contains(err.Error(), "jobsReviewed") || len(api.ops) != 0 {
		t.Fatalf("resumed without a review: %v, wrote %v", err, api.ops)
	}
	set(map[string]any{"cronPaused": false, "jobsReviewed": true}, true, false)
	settleOptions(t, api, spec)
	set(map[string]any{"options": map[string]any{"queryStatistics": false, "pgaudit": false, "postgis": false, "pg_cron": false}, "confirm": true}, true, true)
	if got := plainJSON(appValues(app())); !reflect.DeepEqual(got, before) {
		t.Errorf("after all options went: %v, want %v", got, before)
	}
}

func TestPostgresOptionsWriteNothingWhenUnsafe(t *testing.T) {
	audit := map[string]any{"options": map[string]any{"queryStatistics": true, "pgaudit": true}, "confirm": true}
	off := func(name string) map[string]any {
		return map[string]any{"options": map[string]any{name: false}, "confirm": true}
	}
	cron := map[string]any{"options": map[string]any{"pg_cron": true}, "cronDatabase": "nowhere", "confirm": true}
	for name, tc := range map[string]struct {
		chart  string
		data   map[string]any
		change func(s *Service, api *fakeAPI, spec DatabaseSpec)
		want   string
	}{
		"not confirmed": {data: map[string]any{"options": map[string]any{"pgaudit": true}}, want: "confirm:true"},
		"an old chart":  {chart: "0.7.6", data: audit, want: "chart 0.8.0"},
		"not offered": {data: audit, want: "does not offer pgAudit", change: func(s *Service, _ *fakeAPI, _ DatabaseSpec) {
			delete(s.cfg.PostgresRuntime, auditOption)
		}},
		"an earlier change": {data: audit, want: "Wait until", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			appValues(api.apps[key("argocd", spec.ID)])["resources"] = map[string]any{"cpu": 4.0}
		}},
		"a replica that is not ready": {data: audit, want: "All instances", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			api.pods[key(NamespaceFor(spec.ProjectID), spec.ID+"-3")]["status"].(map[string]any)["conditions"] = nil
		}},
		"a replica that is gone": {data: audit, want: "All instances", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			delete(api.pods, key(NamespaceFor(spec.ProjectID), spec.ID+"-3"))
		}},
		"no backup": {data: audit, want: "no completed backup", change: func(_ *Service, api *fakeAPI, _ DatabaseSpec) { delete(api.crs, "backups") }},
		"backups are off": {data: audit, want: "Turn backups on", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			appValues(api.apps[key("argocd", spec.ID)])["backup"] = map[string]any{"enabled": false}
			settleOptions(t, api, spec)
		}},
		"no backup store": {data: audit, want: "Ask your platform operator", change: func(s *Service, api *fakeAPI, spec DatabaseSpec) {
			s.cfg.Backup = BackupConfig{}
			delete(appValues(api.apps[key("argocd", spec.ID)]), "backup")
			settleOptions(t, api, spec)
		}},
		"a backup of the major before": {data: audit, want: "no completed backup", change: func(_ *Service, api *fakeAPI, _ DatabaseSpec) {
			for _, b := range api.crs["backups"] {
				b["status"].(map[string]any)["majorVersion"] = 17.0
			}
		}},
		"a backup that runs": {data: audit, want: "is not complete", change: func(_ *Service, api *fakeAPI, _ DatabaseSpec) {
			for _, b := range api.crs["backups"] {
				b["status"], b["metadata"].(map[string]any)["creationTimestamp"] = map[string]any{"phase": "running"}, nil
			}
		}},
		"another project": {data: audit, want: "not found", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			dig(api.apps[key("argocd", spec.ID)], "metadata", "labels").(map[string]any)[LabelProject] = "p2"
		}},
		"postgis is used":       {data: off(postgisOption), want: "PostGIS in app"},
		"pg_cron is used":       {data: off(cronOption), want: "pg_cron in app"},
		"statistics are used":   {data: off(statisticsOption), want: "query statistics in app"},
		"pg_cron moves":         {data: map[string]any{"cronDatabase": "reports", "confirm": true}, want: "pg_cron in app"},
		"no such cron database": {data: cron, want: `no "nowhere"`, change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) { dropCron(api, spec) }},
		"pg_cron is not there":  {data: map[string]any{"cronPaused": true}, want: "not switched on", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) { dropCron(api, spec) }},
		"the databases are away": {data: off(postgisOption), want: "could not look", change: func(s *Service, _ *fakeAPI, _ DatabaseSpec) {
			s.optionUse = func(context.Context, ConnInfo, *x509.CertPool, string, []string) ([]string, []string, error) {
				return nil, nil, errors.New("closed")
			}
		}},
		"a node of another shape": {data: map[string]any{"options": map[string]any{"queryStatistics": false}, "confirm": true}, want: "amd64", change: func(_ *Service, api *fakeAPI, spec DatabaseSpec) {
			appValues(api.apps[key("argocd", spec.ID)])["scheduling"] = map[string]any{"nodeSelector": map[string]any{nodeArchLabel: "arm64"}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			chart := tc.chart
			if chart == "" {
				chart = "0.8.0"
			}
			s, api, spec := optionsFixture(t, chart, postgisOption, cronOption, statisticsOption)
			if set := tc.data["options"]; set == nil || !reflect.DeepEqual(set, audit["options"]) && set.(map[string]any)["pgaudit"] == nil {
				pg := appValues(api.apps[key("argocd", spec.ID)])["postgresql"].(map[string]any)
				pg["queryStatistics"], pg["extensions"] = true, map[string]any{"postgis": gisPackage(), "pg_cron": map[string]any{"sqlVersion": "1.6", "image": cronImage}}
				settleOptions(t, api, spec)
			}
			if tc.change != nil {
				tc.change(s, api, spec)
			}
			api.ops = nil
			changed, restarts, err := s.SetPostgresOptions(t.Context(), spec.ProjectID, spec.ID, wantOptions(t, tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.want) || changed || restarts || len(api.ops) != 0 {
				t.Errorf("%v (changed %t), want %q; wrote %v", err, changed, tc.want, api.ops)
			}
		})
	}
}

func initPullFailure(name string) map[string]any {
	waiting := func(container, reason string) []any {
		return []any{map[string]any{"name": container, "state": map[string]any{"waiting": map[string]any{"reason": reason}}}}
	}
	return map[string]any{"phase": "Pending", "initContainerStatuses": waiting(name, "ImagePullBackOff"),
		"containerStatuses": waiting("postgres", "PodInitializing")}
}

// An option that did not come up can be taken out while the database is not whole, but never one that something uses, and
// without an answer of the writer only one that no sync has brought.
func TestPostgresOptionsGoBack(t *testing.T) {
	setStatus := func(api *fakeAPI, spec DatabaseSpec, n int, status map[string]any) map[string]any {
		pod := api.pods[key(NamespaceFor(spec.ProjectID), fmt.Sprintf("%s-%d", spec.ID, n))]
		pod["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "postgres", "state": status}}}
		return pod
	}
	waiting := func(reason string) map[string]any {
		return map[string]any{"waiting": map[string]any{"reason": reason}}
	}
	single := func(api *fakeAPI, spec DatabaseSpec) {
		appValues(api.apps[key("argocd", spec.ID)])["instances"] = 1.0
		for n := 2; n < 4; n++ {
			delete(api.pods, key(NamespaceFor(spec.ProjectID), fmt.Sprintf("%s-%d", spec.ID, n)))
		}
	}
	for name, tc := range map[string]struct {
		option  string // PostGIS when empty
		use     string
		applied bool // a sync that succeeded had the package
		change  func(api *fakeAPI, spec DatabaseSpec)
		asked   bool
		want    string // "" when the option goes
	}{
		"a replica cannot get it": {asked: true, change: func(api *fakeAPI, spec DatabaseSpec) { setStatus(api, spec, 3, waiting("ImagePullBackOff")) }},
		"a replica cannot get pg_cron of another database": {asked: true, option: cronOption,
			change: func(api *fakeAPI, spec DatabaseSpec) { setStatus(api, spec, 3, waiting("ImagePullBackOff")) }},
		"a replica cannot get the pg_cron that the writer uses": {asked: true, option: cronOption, use: cronOption, want: "pg_cron in app",
			change: func(api *fakeAPI, spec DatabaseSpec) { setStatus(api, spec, 3, waiting("ImagePullBackOff")) }},
		"a replica cannot get what the writer uses": {asked: true, use: postgisOption, want: "PostGIS in app",
			change: func(api *fakeAPI, spec DatabaseSpec) { setStatus(api, spec, 3, waiting("ImagePullBackOff")) }},
		"a replica cannot get it any more": {asked: true, applied: true, change: func(api *fakeAPI, spec DatabaseSpec) { setStatus(api, spec, 3, waiting("ImagePullBackOff")) }},
		"a replica is away for another reason": {applied: true, want: "All instances", change: func(api *fakeAPI, spec DatabaseSpec) {
			setStatus(api, spec, 3, map[string]any{"running": map[string]any{}})
		}},
		"the sync failed": {asked: true, change: func(api *fakeAPI, spec DatabaseSpec) {
			app := api.apps[key("argocd", spec.ID)]
			status := app["status"].(map[string]any)
			status["sync"] = map[string]any{"status": "OutOfSync"}
			status["operationState"] = map[string]any{"phase": "Failed", "syncResult": map[string]any{"source": plainJSON(dig(app, "spec", "source"))}}
		}},
		"the only instance cannot get it": {change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			setStatus(api, spec, 1, waiting("ErrImagePull"))
		}},
		"the only instance cannot get the package during bootstrap": {change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			api.pods[key(NamespaceFor(spec.ProjectID), spec.ID+"-1")]["status"] = initPullFailure("bootstrap-controller")
		}},
		"the only instance stops each time": {change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			setStatus(api, spec, 1, waiting("CrashLoopBackOff"))
		}},
		"the only instance has no machine": {change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			setStatus(api, spec, 1, nil)["status"] = map[string]any{"phase": "Pending"}
		}},
		"the only instance had it": {applied: true, want: "Wait until", change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			setStatus(api, spec, 1, waiting("ImagePullBackOff"))
		}},
		"a restored database": {want: "Wait until", change: func(api *fakeAPI, spec DatabaseSpec) {
			single(api, spec)
			setStatus(api, spec, 1, waiting("ImagePullBackOff"))
			delete(api.apps[key("argocd", spec.ID)]["status"].(map[string]any), "history")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, api, spec := optionsFixture(t, "0.8.0", tc.use)
			asked, look := false, s.optionUse
			s.optionUse = func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, server string, gone []string) ([]string, []string, error) {
				asked = true
				return look(ctx, conn, roots, server, gone)
			}
			app := api.apps[key("argocd", spec.ID)]
			history := dig(app, "status", "history")
			option, pkg := postgisOption, gisPackage()
			if tc.option == cronOption {
				option, pkg = cronOption, cronPackage()
			}
			appValues(app)["postgresql"].(map[string]any)["extensions"] = map[string]any{option: pkg}
			settleOptions(t, api, spec)
			status := app["status"].(map[string]any)
			if !tc.applied {
				status["history"] = history
			}
			status["health"] = map[string]any{"status": "Degraded"}
			if tc.want == "All instances" {
				status["health"] = map[string]any{"status": "Healthy"}
			}
			tc.change(api, spec)
			if status["sync"].(map[string]any)["status"] == "Synced" { // the number of instances is no change that waits
				status["sync"].(map[string]any)["comparedTo"] = map[string]any{"source": plainJSON(dig(app, "spec", "source"))}
			}
			delete(api.crs, "backups") // of before: none is asked for
			api.ops = nil
			changed, restarts, err := s.SetPostgresOptions(t.Context(), spec.ProjectID, spec.ID, wantOptions(t, map[string]any{"options": map[string]any{option: false}, "confirm": true}))
			if asked != tc.asked || tc.want == "" && (err != nil || !changed || !restarts || len(optionsOf(appValues(api.apps[key("argocd", spec.ID)]))) != 0) ||
				tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || changed || len(api.ops) != 0) {
				t.Errorf("changed %t, asked %t, %v; wrote %v", changed, asked, err, api.ops)
			}
		})
	}
}

// Only a pod that cannot start and mounts what the Cluster no longer has is made anew, by its uid.
func TestReplaceStuckInstances(t *testing.T) {
	s, api, spec := optionsFixture(t, "0.8.0")
	values := appValues(api.apps[key("argocd", spec.ID)])
	pg := values["postgresql"].(map[string]any)
	pg["extensions"] = map[string]any{"postgis": gisPackage()}
	settleOptions(t, api, spec)
	pod := api.pods[key(NamespaceFor(spec.ProjectID), spec.ID+"-3")]
	pod["metadata"].(map[string]any)["uid"] = "u3"
	healthy := pod["status"]
	stuck := map[string]any{"containerStatuses": []any{map[string]any{"name": "postgres", "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}}}}}
	check := func(what string, want ...string) {
		t.Helper()
		api.ops = nil
		if err := s.ReplaceStuckInstances(t.Context(), spec.ProjectID); err != nil || !slices.Equal(api.ops, want) {
			t.Errorf("%s: %v, did %v, want %v", what, err, api.ops, want)
		}
	}
	pod["status"] = stuck
	check("the package is still asked for")
	delete(pg, "extensions")
	check("the Cluster does not have the change yet")
	cluster, _ := postgresCluster(t, values)
	cluster["metadata"].(map[string]any)["name"] = spec.ID
	api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)] = cluster
	check("the package went", "del:pods/"+spec.ID+"-3@u3")
	pod["status"] = initPullFailure("bootstrap-controller")
	check("bootstrap could not pull the removed package", "del:pods/"+spec.ID+"-3@u3")
	pod["status"] = initPullFailure("plugin-barman-cloud")
	check("the backup sidecar cannot start")
	pod["status"] = healthy
	check("the instance runs: CloudNativePG rolls it")
	pod["status"] = stuck
	pod["spec"].(map[string]any)["volumes"] = nil
	containerNamed(dig(pod, "spec", "containers"), "postgres")["volumeMounts"] = nil
	check("stuck for another reason")
	delete(api.crs, "clusters")
	check("no Cluster was read")
}

func dropCron(api *fakeAPI, spec DatabaseSpec) {
	delete(dig(api.apps[key("argocd", spec.ID)], "spec", "source", "helm", "valuesObject", "postgresql", "extensions").(map[string]any), cronOption)
	markApplied(api, spec.ID)
	api.apps[key("argocd", spec.ID)]["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"}
}

// A change over a read that another request has made stale is refused by the API server's revision.
func TestPostgresOptionsRefuseAStaleRead(t *testing.T) {
	s, api, spec := optionsFixture(t, "0.8.0")
	s.api = revisionAPI{copyReadAPI{api}}
	s.optionUse = func(context.Context, ConnInfo, *x509.CertPool, string, []string) ([]string, []string, error) {
		api.apps[key("argocd", spec.ID)]["metadata"].(map[string]any)["resourceVersion"] = "newer"
		return []string{"app"}, nil, nil
	}
	want := wantOptions(t, map[string]any{"options": map[string]any{"pg_cron": true}, "confirm": true})
	if changed, _, err := s.SetPostgresOptions(t.Context(), spec.ProjectID, spec.ID, want); !isConflict(err) || changed || len(api.ops) != 0 {
		t.Fatalf("changed %t, %v, wrote %v", changed, err, api.ops)
	}
}

func TestPostgresOptionStates(t *testing.T) {
	on := func(t *testing.T) (*Service, *fakeAPI, DatabaseSpec, map[string]any) {
		s, api, spec := optionsFixture(t, "0.8.0")
		pg := appValues(api.apps[key("argocd", spec.ID)])["postgresql"].(map[string]any)
		cron := cronPackage()
		pg["queryStatistics"], pg["pgaudit"], pg["extensions"] = true, true, map[string]any{"postgis": gisPackage(), "pg_cron": cron}
		settleOptions(t, api, spec)
		return s, api, spec, cron
	}
	good := optionWriter{Audit: true, PostGIS: true, Cron: true, CronDatabase: "reports", CronRuns: true}
	catalog := []Extension{{Name: "pg_stat_statements", InstalledVersion: "1.12"}, {Name: "pgaudit", InstalledVersion: "18.1"},
		{Name: "postgis", DefaultVersion: "3.7.1"}, {Name: "postgis_raster", DefaultVersion: "3.7.1"}, {Name: "pg_cron", DefaultVersion: "1.6"}}
	ready := map[string]string{"queryStatistics": "available", "pgaudit": "available", "postgis": "available", "pg_cron": "available"}
	each := func(state string) map[string]string {
		out := map[string]string{}
		for name := range ready {
			out[name] = state
		}
		return out
	}
	with := func(name, state string) map[string]string {
		out := maps.Clone(ready)
		out[name] = state
		return out
	}
	pod := func(api *fakeAPI, spec DatabaseSpec) map[string]any {
		return api.pods[key(NamespaceFor(spec.ProjectID), spec.ID+"-3")]
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, api *fakeAPI, spec DatabaseSpec, cron map[string]any, w *optionWriter, list []Extension) string // the statistics
		row    map[string]string
		want   map[string]string
	}{
		"ready": {row: map[string]string{"queryStatistics": "APPLIED", "pgaudit": "APPLIED", "postgis": "APPLIED", "pg_cron": "APPLIED"}, want: ready},
		"a missing replica": {change: func(_ *testing.T, api *fakeAPI, spec DatabaseSpec, _ map[string]any, _ *optionWriter, _ []Extension) string {
			delete(api.pods, key(NamespaceFor(spec.ProjectID), spec.ID+"-3"))
			return "available"
		}, row: map[string]string{"postgis": "APPLYING", "pgaudit": "APPLYING"}, want: each("applying")},
		"another package on a replica": {change: func(_ *testing.T, api *fakeAPI, spec DatabaseSpec, _ map[string]any, _ *optionWriter, _ []Extension) string {
			spec2 := pod(api, spec)["spec"].(map[string]any)
			spec2["volumes"] = []any{map[string]any{"name": "ext-postgis", "image": map[string]any{"reference": "registry.example.org/other"}},
				map[string]any{"name": "ext-pg-cron", "image": map[string]any{"reference": cronImage}}}
			return "available"
		}, row: map[string]string{"postgis": "APPLYING", "pg_cron": "APPLIED"}, want: with("postgis", "applying")},
		"a machine that cannot get the package": {change: func(_ *testing.T, api *fakeAPI, spec DatabaseSpec, _ map[string]any, _ *optionWriter, _ []Extension) string {
			pod(api, spec)["status"] = map[string]any{"containerStatuses": []any{map[string]any{"name": "postgres", "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}}}}}
			return "available"
		}, row: map[string]string{"postgis": "FAILED"}, want: each("applying")},
		"bootstrap cannot pull the package": {change: func(_ *testing.T, api *fakeAPI, spec DatabaseSpec, _ map[string]any, _ *optionWriter, _ []Extension) string {
			pod(api, spec)["status"] = initPullFailure("bootstrap-controller")
			return "available"
		}, row: map[string]string{"pg_cron": "FAILED"}, want: each("applying")},
		"a replica join job cannot pull the package": {change: func(_ *testing.T, api *fakeAPI, spec DatabaseSpec, _ map[string]any, _ *optionWriter, _ []Extension) string {
			job := pod(api, spec)
			job["metadata"].(map[string]any)["labels"] = map[string]any{"cnpg.io/cluster": spec.ID, "app.kubernetes.io/instance": spec.ID, "cnpg.io/jobRole": "join"}
			job["status"] = initPullFailure("bootstrap-controller")
			return "available"
		}, row: map[string]string{"pg_cron": "FAILED"}, want: each("applying")},
		"libraries that are not loaded": {change: func(_ *testing.T, _ *fakeAPI, _ DatabaseSpec, _ map[string]any, w *optionWriter, _ []Extension) string {
			*w = optionWriter{}
			return "unavailable"
		}, row: map[string]string{"pgaudit": "APPLIED"}, want: each("unavailable")},
		"another SQL version": {change: func(_ *testing.T, _ *fakeAPI, _ DatabaseSpec, _ map[string]any, _ *optionWriter, list []Extension) string {
			list[1].InstalledVersion, list[2].DefaultVersion, list[4].InstalledVersion = "17.1", "3.6.0", "1.5"
			return "available"
		}, want: map[string]string{"queryStatistics": "available", "pgaudit": "unavailable", "postgis": "unavailable", "pg_cron": "unavailable"}},
		"another cron database": {change: func(_ *testing.T, _ *fakeAPI, _ DatabaseSpec, _ map[string]any, w *optionWriter, _ []Extension) string {
			w.CronDatabase = "app"
			return "available"
		}, want: with("pg_cron", "unavailable")},
		"a restore that is paused": {change: func(t *testing.T, api *fakeAPI, spec DatabaseSpec, cron map[string]any, w *optionWriter, _ []Extension) string {
			cron["paused"], w.CronRuns = true, false
			settleOptions(t, api, spec)
			return "available"
		}, row: map[string]string{"pg_cron": "PAUSED", "postgis": "APPLIED"}, want: with("pg_cron", "paused")},
		"a pause that the writer has not read": {change: func(t *testing.T, api *fakeAPI, spec DatabaseSpec, cron map[string]any, _ *optionWriter, _ []Extension) string {
			cron["paused"] = true
			settleOptions(t, api, spec)
			return "available"
		}, want: with("pg_cron", "applying")},
	} {
		t.Run(name, func(t *testing.T) {
			s, api, spec, cron := on(t)
			writer, list, statistics := good, slices.Clone(catalog), "available"
			if tc.change != nil {
				statistics = tc.change(t, api, spec, cron, &writer, list)
			}
			rows, err := s.SyncProvider("r", spec.ProjectID).List(t.Context())
			if err != nil || len(rows) != 1 {
				t.Fatalf("%d rows, %v", len(rows), err)
			}
			row := rows[0].Data["database"].(map[string]any)["postgresql_options"].(map[string]any)
			for option, want := range tc.row {
				if got := digStr(row, option, "status"); got != want {
					t.Errorf("%s of the resource: %s, want %s", option, got, want)
				}
			}
			app := api.apps[key("argocd", spec.ID)]
			applied := optionsApplied(app, api.crs["clusters"][key(NamespaceFor(spec.ProjectID), spec.ID)], slices.Collect(maps.Values(api.pods)))
			result := Extensions{Database: "reports", cronDatabase: "reports", Extensions: list, Options: optionStates(appValues(app), applied, writer, statistics, list)}
			if !reflect.DeepEqual(result.Options, tc.want) {
				t.Errorf("states %v, want %v", result.Options, tc.want)
			}
			for _, option := range []string{postgisOption, cronOption} {
				_, err := result.changeOrder(option, true, nil)
				if ready := tc.want[option] == "available"; ready != (err == nil) {
					t.Errorf("enable %s while %s: %v", option, tc.want[option], err)
				}
			}
			for _, option := range []string{auditOption, "postgis_raster"} {
				if _, err := result.changeOrder(option, true, nil); err == nil {
					t.Errorf("%s can be enabled", option)
				}
			}
			result.Database = "app"
			if _, err := result.changeOrder(cronOption, true, nil); err == nil {
				t.Error("pg_cron can be enabled in a logical database that it does not serve")
			}
		})
	}
}

// optionProbe is a writer that answers with an error.
type optionProbe struct{ err error }

func (p optionProbe) QueryRow(context.Context, string, ...any) pgx.Row { return p }
func (p optionProbe) Scan(...any) error                                { return p.err }

func TestOptionsAreNotReadyWithoutAnAnswer(t *testing.T) {
	session := extensionSession{result: &Extensions{Extensions: []Extension{{Name: "postgis", DefaultVersion: "3.7.1"}}},
		values:         map[string]any{"engine": EnginePostgreSQL, "postgresql": map[string]any{"extensions": map[string]any{"postgis": gisPackage()}}},
		optionsApplied: func(context.Context) map[string]bool { return map[string]bool{postgisOption: true} }}
	if got := session.options(t.Context(), optionProbe{errors.New("closed")}); got[postgisOption] != "unavailable" {
		t.Errorf("states %v", got)
	}
	session.values = map[string]any{"engine": EnginePostgreSQL}
	if got := session.options(t.Context(), nil); got != nil {
		t.Errorf("asked a writer that has no option: %v", got)
	}
}
