package dbaas

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	gisImage  = "registry.example.org/postgis:3.7.1@sha256:" + strings.Repeat("a", 64)
	cronImage = "registry.example.org/pg-cron@sha256:" + strings.Repeat("b", 64)
)

func gisPackage() map[string]any { return map[string]any{"sqlVersion": "3.7.1", "image": gisImage} }
func cronPackage() map[string]any {
	return map[string]any{"sqlVersion": "1.6", "image": cronImage, "database": "reports"}
}

func TestChartMountsPostgresPackages(t *testing.T) {
	spec := testSpec(EnginePostgreSQL, "18")
	cfg := postgresTestConfig("0.8.0")
	cfg.NodeSelector = map[string]string{"pool": "db"}
	render := func(set map[string]any, restore bool) map[string]any {
		values := BuildValues(cfg, spec)
		for key, value := range set {
			values["postgresql"].(map[string]any)[key] = value
		}
		if restore {
			values["restore"] = restoreValues(cfg, spec.ID, spec.ProjectID, RestoreSource{SourceID: "pc-d-00000001"})
		}
		cluster, _ := postgresCluster(t, values)
		return cluster
	}
	plain := render(nil, false)
	if dig(plain, "spec", "postgresql", "extensions") != nil || dig(plain, "spec", "postgresql", "shared_preload_libraries") != nil {
		t.Fatalf("a database without packages mounts some: %v", dig(plain, "spec", "postgresql"))
	}
	gis := map[string]any{"name": "postgis", "image": map[string]any{"reference": gisImage}, "ld_library_path": []any{"system"}, "env": []any{
		map[string]any{"name": "GDAL_DATA", "value": "${image_root}/share/gdal"}, map[string]any{"name": "PROJ_DATA", "value": "${image_root}/share/proj"},
	}}
	cron := map[string]any{"name": "pg_cron", "image": map[string]any{"reference": cronImage}}
	for _, tc := range []struct {
		name       string
		extensions map[string]any
		want       []any
	}{
		{"postgis", map[string]any{"postgis": gisPackage()}, []any{gis}},
		{"pg_cron", map[string]any{"pg_cron": cronPackage()}, []any{cron}},
		{"both", map[string]any{"postgis": gisPackage(), "pg_cron": cronPackage()}, []any{cron, gis}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A setting of the customer does not win over the scheduler's.
			cluster := render(map[string]any{"extensions": tc.extensions, "queryStatistics": true, "pgaudit": true,
				"parameters": map[string]any{"cron.max_running_jobs": "1000", "work_mem": "8MB"}}, false)
			pg := dig(cluster, "spec", "postgresql").(map[string]any)
			if !reflect.DeepEqual(pg["extensions"], tc.want) {
				t.Errorf("extensions = %s, want %s", asJSON(t, pg["extensions"]), asJSON(t, tc.want))
			}
			params := pg["parameters"].(map[string]any)
			if params["pg_stat_statements.max"] != "5000" || params["pgaudit.log"] != "ddl,role" || params["work_mem"] != "8MB" {
				t.Errorf("the other settings are lost: %v", params)
			}
			if tc.extensions["pg_cron"] == nil {
				if pg["shared_preload_libraries"] != nil || params["cron.database_name"] != nil {
					t.Errorf("pg_cron is loaded without its package: %v", pg)
				}
			} else {
				for key, want := range map[string]string{"cron.database_name": "reports", "cron.max_running_jobs": "5",
					"cron.use_background_workers": "on", "cron.launch_active_jobs": "on", "cron.log_statement": "off"} {
					if params[key] != want {
						t.Errorf("%s = %v, want %s", key, params[key], want)
					}
				}
				// CloudNativePG adds the libraries of its own two; naming them here would load them twice.
				if !reflect.DeepEqual(pg["shared_preload_libraries"], []any{"pg_cron"}) {
					t.Errorf("shared_preload_libraries = %v", pg["shared_preload_libraries"])
				}
			}
			if got := dig(cluster, "spec", "affinity", "nodeSelector"); !reflect.DeepEqual(got, map[string]any{"pool": "db", "kubernetes.io/arch": "amd64"}) {
				t.Errorf("nodeSelector = %v", got)
			}
			if dig(cluster, "spec", "imageName") != dig(plain, "spec", "imageName") || dig(cluster, "metadata", "annotations", "kubectl.kubernetes.io/restartedAt") != nil {
				t.Error("a package changes the image or asks for a second restart")
			}
		})
	}
	for _, tc := range []struct {
		paused  any
		restore bool
		want    string
	}{{nil, false, "on"}, {true, false, "off"}, {nil, true, "off"}, {true, true, "off"}, {false, true, "on"}} {
		pkg := cronPackage()
		if tc.paused != nil {
			pkg["paused"] = tc.paused
		}
		cluster := render(map[string]any{"extensions": map[string]any{"pg_cron": pkg}}, tc.restore)
		if got := dig(cluster, "spec", "postgresql", "parameters", "cron.launch_active_jobs"); got != tc.want {
			t.Errorf("paused %v, restored %t: launch_active_jobs = %v, want %s", tc.paused, tc.restore, got, tc.want)
		}
	}
}

func TestChartRefusesUnfitPostgresPackages(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	with := func(pkg map[string]any, key string, value any) map[string]any {
		pkg[key] = value
		return pkg
	}
	for name, tc := range map[string]struct {
		engine, major, base, arch string
		extensions                map[string]any
	}{
		"debian 11":        {EnginePostgreSQL, "18", "", "", map[string]any{"postgis": gisPackage()}},
		"other major":      {EnginePostgreSQL, "17", "trixie", "", map[string]any{"postgis": gisPackage()}},
		"other engine":     {EngineFerretDB, "2.5", "", "", map[string]any{"pg_cron": cronPackage()}},
		"other CPU":        {EnginePostgreSQL, "18", "trixie", "arm64", map[string]any{"postgis": gisPackage()}},
		"unknown package":  {EnginePostgreSQL, "18", "trixie", "", map[string]any{"vector": gisPackage()}},
		"tag only":         {EnginePostgreSQL, "18", "trixie", "", map[string]any{"postgis": with(gisPackage(), "image", "registry.example.org/postgis:3.7.1")}},
		"no image":         {EnginePostgreSQL, "18", "trixie", "", map[string]any{"postgis": map[string]any{"sqlVersion": "3.7.1"}}},
		"other version":    {EnginePostgreSQL, "18", "trixie", "", map[string]any{"pg_cron": with(cronPackage(), "sqlVersion", "1.5")}},
		"two databases":    {EnginePostgreSQL, "18", "trixie", "", map[string]any{"pg_cron": with(cronPackage(), "database", "app,reports")}},
		"paused as a word": {EnginePostgreSQL, "18", "trixie", "", map[string]any{"pg_cron": with(cronPackage(), "paused", "no")}},
	} {
		values := BuildValues(testConfig(), testSpec(tc.engine, tc.major))
		values["postgresql"] = map[string]any{"osBase": tc.base, "extensions": tc.extensions}
		if tc.arch != "" {
			values["scheduling"] = map[string]any{"nodeSelector": map[string]any{"kubernetes.io/arch": tc.arch}}
		}
		cmd := exec.CommandContext(t.Context(), helm, "template", "t", chartDir, "-f", "-")
		cmd.Stdin = strings.NewReader(asJSON(t, values))
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "postgresql.extensions") {
			t.Errorf("%s rendered: %v: %s", name, err, out)
		}
	}
}

// runtimeSource is a running PostgreSQL 18 database with a history of ArgoCD syncs, the last of which is what it has now.
// A state is what it loads: "" nothing, or a tag of the two package pins.
func runtimeSource(t *testing.T, api *fakeAPI, cfg Config, states ...string) DatabaseSpec {
	t.Helper()
	spec := testSpec(EnginePostgreSQL, "18")
	spec.ID = "pc-d-00000001"
	app := BuildApplication(cfg, spec, "svc", "", BuildValues(cfg, spec))
	applyLive(t, api, app)
	app = api.apps[key(cfg.ArgoNamespace, spec.ID)]
	pg := appValues(app)["postgresql"].(map[string]any)
	var history []any
	for i, digit := range states {
		delete(pg, "extensions")
		delete(pg, "pgaudit")
		if digit != "" {
			pg["pgaudit"], pg["extensions"] = true, runtimePins(digit)
		}
		start := runtimeDay(i + 1)
		history = append(history, runtimeSync(app, i, start))
	}
	app["status"] = map[string]any{"history": history}
	return spec
}

func runtimeSync(app map[string]any, id int, start time.Time) map[string]any {
	return map[string]any{"id": float64(id), "deployStartedAt": start.Format(time.RFC3339),
		"deployedAt": start.Add(6 * time.Hour).Format(time.RFC3339), "source": plainJSON(dig(app, "spec", "source"))}
}

// forgetSyncs drops the oldest syncs of a source, as ArgoCD does.
func forgetSyncs(app map[string]any, n int) {
	status := app["status"].(map[string]any)
	status["history"] = status["history"].([]any)[n:]
}

func setRuntimeRecord(app map[string]any, record string) {
	dig(app, "metadata", "annotations").(map[string]any)[runtimeHistoryAnnotation] = record
}

func runtimePins(digit string) map[string]any {
	image := "registry.example.org/pkg@sha256:" + strings.Repeat(digit, 64)
	return map[string]any{"postgis": map[string]any{"sqlVersion": "3.7.1", "image": image},
		"pg_cron": map[string]any{"sqlVersion": "1.6", "image": image, "database": "app", "paused": false}}
}

func runtimeDay(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }

func TestRestoreTakesTheRuntimeOfItsTime(t *testing.T) {
	// The location sells none of it any more, and runs a newer chart.
	cfg := postgresTestConfig("0.8.1")
	hour := func(day, hour int) string {
		return runtimeDay(day).Add(time.Duration(hour) * time.Hour).Format(time.RFC3339)
	}
	for _, tc := range []struct {
		name, target string
		states       []string
		want         string // the digit of the pins, "" for none
	}{
		{"before the first use", hour(1, 1), []string{"", "a", "a"}, ""},
		{"before all that is known", "2026-11-01T00:00:00Z", []string{"", "a"}, ""},
		// The sync ends hours after the instances had the package.
		{"while the sync still ran", hour(2, 1), []string{"", "a"}, "a"},
		{"the pins of that time", hour(2, 1), []string{"", "a", "c"}, "a"},
		{"after a new pin", hour(3, 1), []string{"", "a", "c"}, "c"},
		{"before it was taken out", hour(2, 23), []string{"", "a", ""}, "a"},
		{"after it was taken out", hour(3, 1), []string{"", "a", ""}, ""},
		{"the latest state", "", []string{"", "a", "c"}, "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, recorded := range []bool{false, true} { // ArgoCD's history, then the record alone
				api := newFakeAPI()
				svc := NewWithAPI(api, cfg, "svc")
				source := runtimeSource(t, api, postgresTestConfig("0.8.0"), tc.states...)
				if recorded {
					if err := svc.PatchDatabaseValues(t.Context(), source.ID, func(map[string]any) error { return nil }); err != nil {
						t.Fatal(err)
					}
					app := api.apps[key(cfg.ArgoNamespace, source.ID)]
					delete(app, "status")
					markLive(api, source.ID)
					if err := svc.SetChartVersion(t.Context(), source.ID, "0.8.1"); err != nil {
						t.Fatal(err)
					}
				}
				target := testSpec(EnginePostgreSQL, "18")
				target.RestoreFrom = &RestoreSource{SourceID: source.ID, TargetTime: tc.target, Runtime: map[string]any{"pgaudit": true}}
				_, err := svc.CreateDatabase(t.Context(), target)
				if err != nil {
					t.Fatalf("recorded %t: %v", recorded, err)
				}
				restored := api.apps[key(cfg.ArgoNamespace, target.ID)]
				want := map[string]any{"osBase": PostgresOSBase}
				if tc.want != "" {
					pins := runtimePins(tc.want)
					pins["pg_cron"].(map[string]any)["paused"] = true
					want["pgaudit"], want["extensions"] = true, pins
				}
				if got := plainJSON(appValues(restored)["postgresql"]); !reflect.DeepEqual(got, want) {
					t.Errorf("recorded %t: values.postgresql = %s, want %s", recorded, asJSON(t, got), asJSON(t, want))
				}
				if own, err := runtimeHistory(restored); err != nil || len(own.Epochs) != 1 || own.LastSync != -1 {
					t.Errorf("recorded %t: the copy does not start its own record: %v %v", recorded, own, err)
				}
				cluster, _ := postgresCluster(t, appValues(restored))
				if tc.want != "" && dig(cluster, "spec", "postgresql", "parameters", "cron.launch_active_jobs") != "off" {
					t.Error("the jobs of the source run in the copy")
				}
			}
		})
	}
}

// A target in a time that neither the record nor the syncs cover is refused, whatever the database had before and after.
func TestRuntimeHistoryKnowsWhatItCovers(t *testing.T) {
	at := func(day int) string { return runtimeDay(day).Add(time.Hour).Format(time.RFC3339) }
	patch := func(t *testing.T, api *fakeAPI, source DatabaseSpec) {
		t.Helper()
		if err := NewWithAPI(api, postgresTestConfig("0.8.0"), "svc").PatchDatabaseValues(t.Context(), source.ID, func(values map[string]any) error {
			values["resources"] = map[string]any{"cpu": 4, "memoryGi": 8}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		markLive(api, source.ID)
	}
	pin := func(app map[string]any, digit string) {
		appValues(app)["postgresql"].(map[string]any)["extensions"] = runtimePins(digit)
	}
	sync := func(app map[string]any, id, day int) {
		status := app["status"].(map[string]any)
		status["history"] = append(status["history"].([]any), runtimeSync(app, id, runtimeDay(day)))
	}
	for _, tc := range []struct {
		name, chart string
		states      []string
		change      func(t *testing.T, api *fakeAPI, source DatabaseSpec, app map[string]any)
		want        map[string]string // target -> the digit of the pins, "refused"
	}{
		{"dropped syncs of a database that was created without packages", "0.8.0", []string{"", "a", "", ""}, func(t *testing.T, _ *fakeAPI, _ DatabaseSpec, app map[string]any) {
			forgetSyncs(app, 2)
		}, map[string]string{at(1): "refused", at(2): "refused", at(3): "", "": ""}},
		{"dropped syncs without any record", "0.8.0", []string{"", "a", "", ""}, func(t *testing.T, _ *fakeAPI, _ DatabaseSpec, app map[string]any) {
			forgetSyncs(app, 2)
			setRuntimeRecord(app, "")
		}, map[string]string{at(2): "refused", at(3): ""}},
		{"dropped syncs on a chart that knows no packages", "0.7.6", []string{"", "", ""}, func(t *testing.T, _ *fakeAPI, _ DatabaseSpec, app map[string]any) {
			forgetSyncs(app, 1)
			setRuntimeRecord(app, "")
		}, map[string]string{at(1): "", at(3): ""}},
		{"neither a record nor syncs, on such a chart", "0.7.6", nil, func(t *testing.T, _ *fakeAPI, _ DatabaseSpec, app map[string]any) {
			setRuntimeRecord(app, "")
		}, map[string]string{at(1): ""}},
		{"neither a record nor syncs", "0.8.0", nil, func(t *testing.T, _ *fakeAPI, _ DatabaseSpec, app map[string]any) {
			setRuntimeRecord(app, "")
		}, map[string]string{at(1): "refused", "": ""}},
		{"dropped syncs after the record", "0.8.0", []string{"", "a"}, func(t *testing.T, api *fakeAPI, source DatabaseSpec, app map[string]any) {
			patch(t, api, source)
			app = api.apps[key("argocd", source.ID)]
			app["status"] = map[string]any{"history": []any{}}
			sync(app, 5, 6)
		}, map[string]string{at(1): "", at(4): "refused", at(6): "a"}},
		{"a pin that never reached the database", "0.8.0", []string{"a"}, func(t *testing.T, api *fakeAPI, source DatabaseSpec, app map[string]any) {
			status := app["status"]
			pin(app, "b")
			patch(t, api, source)
			app = api.apps[key("argocd", source.ID)]
			app["status"] = status
			pin(app, "a")
			sync(app, 1, 8)
		}, map[string]string{at(4): "a", at(8): "a"}},
		{"a pin whose sync was ended", "0.8.0", []string{"a"}, func(t *testing.T, api *fakeAPI, source DatabaseSpec, app map[string]any) {
			history := dig(app, "status", "history")
			pin(app, "b")
			app["status"].(map[string]any)["operationState"] = map[string]any{"phase": "Running", "startedAt": runtimeDay(3).Format(time.RFC3339),
				"syncResult": map[string]any{"source": plainJSON(dig(app, "spec", "source"))}}
			patch(t, api, source)
			app = api.apps[key("argocd", source.ID)]
			app["status"] = map[string]any{"history": history}
			pin(app, "a")
			sync(app, 1, 8)
		}, map[string]string{at(2): "a", at(4): "refused", at(8): "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, cfg := newFakeAPI(), postgresTestConfig("0.8.0")
			source := runtimeSource(t, api, postgresTestConfig(tc.chart), tc.states...)
			tc.change(t, api, source, api.apps[key("argocd", source.ID)])
			for targetTime, want := range tc.want {
				target := testSpec(EnginePostgreSQL, "18")
				target.RestoreFrom = &RestoreSource{SourceID: source.ID, TargetTime: targetTime}
				api.ops = nil
				delete(api.apps, key("argocd", target.ID)) // the last round's
				_, err := NewWithAPI(api, cfg, "svc").CreateDatabase(t.Context(), target)
				if want == "refused" {
					if !isConflict(err) || len(api.ops) != 0 {
						t.Errorf("%q: %v, wrote %v", targetTime, err, api.ops)
					}
					continue
				}
				if err != nil {
					t.Errorf("%q: %v", targetTime, err)
					continue
				}
				image, expected := digStr(appValues(api.apps[key("argocd", target.ID)]), "postgresql", "extensions", "postgis", "image"), ""
				if want != "" {
					expected = digStr(runtimePins(want), "postgis", "image")
				}
				if image != expected {
					t.Errorf("%q: image %q, want %q", targetTime, image, expected)
				}
			}
		})
	}
}

func TestRestoreRefusesABrokenRuntimeRecord(t *testing.T) {
	const day2, day4 = `"since":"2026-12-02T00:00:00Z"`, `"since":"2026-12-04T00:00:00Z"`
	record := func(epochs string) string {
		return `{"lastSync":1,"lastSyncAt":"2026-12-04T00:00:00Z","epochs":[` + epochs + `]}`
	}
	cron := func(database string) string {
		return `"runtime":{"extensions":{"pg_cron":{"sqlVersion":"1.6","image":"` + cronImage + `","database":` + database + `}}}`
	}
	for name, tc := range map[string]struct {
		record string
		ok     bool
	}{
		"complete":              {record(`{"runtime":{}},{` + day2 + `,` + cron(`"reports"`) + `},{` + day4 + `,"runtime":{}}`), true},
		"cut off":               {`{`, false},
		"no epochs":             {`{"lastSync":-1,"epochs":[]}`, false},
		"no last sync":          {`{"epochs":[{"runtime":{}}]}`, false},
		"no runtime":            {record(`{"runtime":{}},{` + day2 + `},{` + day4 + `,"runtime":{}}`), false},
		"no runtime, not asked": {record(`{},{` + day2 + `,"runtime":{}},{` + day4 + `,"runtime":{}}`), false},
		"no time":               {record(`{"runtime":{}},{` + cron(`"reports"`) + `},{` + day4 + `,"runtime":{}}`), false},
		"wrong order":           {record(`{"runtime":{}},{` + day4 + `,"runtime":{}},{` + day2 + `,` + cron(`"reports"`) + `}`), false},
		"unknown and known":     {record(`{"runtime":{}},{` + day2 + `,"unknown":true,"runtime":{}},{` + day4 + `,"runtime":{}}`), false},
		"another setting":       {record(`{"runtime":{}},{` + day2 + `,"runtime":{"superuserAccess":true}},{` + day4 + `,"runtime":{}}`), false},
		"a word for true":       {record(`{"runtime":{}},{` + day2 + `,"runtime":{"pgaudit":"yes"}},{` + day4 + `,"runtime":{}}`), false},
		"two cron databases":    {record(`{"runtime":{}},{` + day2 + `,` + cron(`"app,reports"`) + `},{` + day4 + `,"runtime":{}}`), false},
		"a number for a name":   {record(`{"runtime":{}},{` + day2 + `,` + cron(`7`) + `},{` + day4 + `,"runtime":{}}`), false},
	} {
		t.Run(name, func(t *testing.T) {
			api, cfg := newFakeAPI(), postgresTestConfig("0.8.0")
			source := runtimeSource(t, api, cfg)
			setRuntimeRecord(api.apps[key("argocd", source.ID)], tc.record)
			target := testSpec(EnginePostgreSQL, "18")
			target.RestoreFrom = &RestoreSource{SourceID: source.ID, TargetTime: "2026-12-03T00:00:00Z"}
			api.ops = nil
			_, err := NewWithAPI(api, cfg, "svc").CreateDatabase(t.Context(), target)
			if tc.ok && err != nil || !tc.ok && (!isConflict(err) || len(api.ops) != 0) {
				t.Fatalf("%v, wrote %v", err, api.ops)
			}
		})
	}
}

func TestRestoreNeedsMachinesForThePackages(t *testing.T) {
	for name, tc := range map[string]struct {
		place   func(cfg *Config)
		state   string
		refused bool
	}{
		"arm64": {func(cfg *Config) { cfg.NodeSelector = map[string]string{"kubernetes.io/arch": "arm64"} }, "a", true},
		"arm64 namespace": {func(cfg *Config) {
			cfg.NamespacePlacement.NodeSelector = map[string]string{"kubernetes.io/arch": "arm64"}
		}, "a", true},
		"other system": {func(cfg *Config) { cfg.NodeSelector = map[string]string{"kubernetes.io/os": "windows"} }, "a", true},
		"amd64":        {func(cfg *Config) { cfg.NodeSelector = map[string]string{"kubernetes.io/arch": "amd64"} }, "a", false},
		"no package":   {func(cfg *Config) { cfg.NodeSelector = map[string]string{"kubernetes.io/arch": "arm64"} }, "", false},
	} {
		api, cfg := newFakeAPI(), postgresTestConfig("0.8.0")
		source := runtimeSource(t, api, cfg, tc.state)
		tc.place(&cfg)
		target := testSpec(EnginePostgreSQL, "18")
		target.RestoreFrom = &RestoreSource{SourceID: source.ID}
		api.ops = nil
		_, err := NewWithAPI(api, cfg, "svc").CreateDatabase(t.Context(), target)
		if tc.refused && (!isConflict(err) || len(api.ops) != 0) || !tc.refused && err != nil {
			t.Errorf("%s: %v, wrote %v", name, err, api.ops)
		}
	}
}

func TestRestoreRefusesAnUnfitRuntime(t *testing.T) {
	for name, tc := range map[string]struct {
		chart  string
		target string
		change func(app map[string]any)
	}{
		"an older chart": {chart: "0.7.6"},
		"a tag instead of a digest": {change: func(app map[string]any) {
			dig(app, "spec", "source", "helm", "valuesObject", "postgresql", "extensions", "postgis").(map[string]any)["image"] = "registry.example.org/pkg:latest"
		}},
		"an unknown package": {change: func(app map[string]any) {
			dig(app, "spec", "source", "helm", "valuesObject", "postgresql", "extensions").(map[string]any)["other"] = gisPackage()
		}},
		"no sync since the creation": {target: "2026-12-05T00:00:00Z", change: func(app map[string]any) { delete(app, "status") }},
		"changed after the last known sync": {target: "2026-12-05T00:00:00Z", change: func(app map[string]any) {
			delete(dig(app, "spec", "source", "helm", "valuesObject", "postgresql").(map[string]any), "extensions")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			api, cfg := newFakeAPI(), postgresTestConfig("0.8.0")
			source := runtimeSource(t, api, cfg, "", "a")
			if tc.change != nil {
				tc.change(api.apps[key(cfg.ArgoNamespace, source.ID)])
			}
			if tc.chart != "" {
				cfg = postgresTestConfig(tc.chart)
			}
			target := testSpec(EnginePostgreSQL, "18")
			target.RestoreFrom = &RestoreSource{SourceID: source.ID, TargetTime: tc.target}
			api.ops = nil
			if _, err := NewWithAPI(api, cfg, "svc").CreateDatabase(t.Context(), target); !isConflict(err) || len(api.ops) != 0 {
				t.Fatalf("%v, wrote %v", err, api.ops)
			}
		})
	}
}

func TestPostgresPackagesStayOnOtherChanges(t *testing.T) {
	ctx, cfg := t.Context(), postgresTestConfig("0.8.1")
	for name, change := range map[string]func(svc *Service, id string) error{
		"another pin": func(svc *Service, id string) error {
			return svc.PatchDatabaseValues(ctx, id, func(values map[string]any) error {
				values["postgresql"].(map[string]any)["extensions"] = runtimePins("c")
				return nil
			})
		},
		"audit off": func(svc *Service, id string) error {
			return svc.PatchDatabaseValues(ctx, id, func(values map[string]any) error {
				delete(values["postgresql"].(map[string]any), "pgaudit")
				return nil
			})
		},
		"another major": func(svc *Service, id string) error {
			return svc.PatchDatabaseValues(ctx, id, func(values map[string]any) error {
				values["engineVersion"] = "19"
				return nil
			})
		},
		"a chart without mounts": func(svc *Service, id string) error {
			return svc.PatchDatabaseApp(ctx, id, func(app map[string]any) error {
				dig(app, "spec", "source").(map[string]any)["targetRevision"] = "0.7.6"
				return nil
			})
		},
	} {
		api := newFakeAPI()
		source := runtimeSource(t, api, postgresTestConfig("0.8.0"), "a")
		api.ops = nil
		if err := change(NewWithAPI(api, cfg, "svc"), source.ID); !isConflict(err) || len(api.ops) != 0 {
			t.Errorf("%s: %v, wrote %v", name, err, api.ops)
		}
	}

	api := newFakeAPI()
	svc := NewWithAPI(api, cfg, "svc")
	source := runtimeSource(t, api, postgresTestConfig("0.8.0"), "a")
	markApplied(api, source.ID)
	if err := svc.SetParameters(ctx, source.ID, EnginePostgreSQL, map[string]string{"work_mem": "8MB"}); err != nil {
		t.Fatal(err)
	}
	markLive(api, source.ID)
	if err := svc.SetChartVersion(ctx, source.ID, "0.8.1"); err != nil {
		t.Fatal(err)
	}
	if got := plainJSON(dig(appValues(api.apps[key(cfg.ArgoNamespace, source.ID)]), "postgresql", "extensions")); !reflect.DeepEqual(got, runtimePins("a")) {
		t.Errorf("the pins changed: %v", got)
	}
}
