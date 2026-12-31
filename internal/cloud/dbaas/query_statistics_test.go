package dbaas

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestQueryStatisticsOffer(t *testing.T) {
	for _, tc := range []struct {
		engine, version, chart string
		want                   bool
	}{
		{EnginePostgreSQL, "18", "0.7.5", true},
		{EnginePostgreSQL, "18", "0.7.5-rc.1", true},
		{EnginePostgreSQL, "18", "0.7.4", false},
		{EnginePostgreSQL, "18", "0.7.x", false},
		{EnginePostgreSQL, "17", "0.7.5", false},
		{EngineFerretDB, "18", "0.7.5", false},
	} {
		if got := SupportsQueryStatistics(tc.engine, tc.version, tc.chart); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
}

func TestQueryStatisticsCreateAndChart(t *testing.T) {
	for _, instances := range []int{1, 3} {
		cfg := postgresTestConfig("0.7.5")
		api := newFakeAPI()
		svc := NewWithAPI(api, cfg, "svc")
		spec := testSpec(EnginePostgreSQL, "18")
		spec.Replicas = instances
		old, _ := postgresCluster(t, BuildValues(cfg, spec))
		spec.QueryStatistics = true
		row, err := svc.CreateDatabase(t.Context(), spec)
		if err != nil || dig(row, "database", "query_statistics") != true {
			t.Fatalf("create: %v, %v", row, err)
		}
		values := appValues(api.apps[key(cfg.ArgoNamespace, spec.ID)])
		cluster, _ := postgresCluster(t, values)
		params := func(d map[string]any) map[string]any {
			return dig(d, "spec", "postgresql", "parameters").(map[string]any)
		}
		if !queryStatistics(values) || params(cluster)["pg_stat_statements.max"] != "5000" || params(old)["pg_stat_statements.max"] != nil {
			t.Fatalf("instances %d: unexpected parameters on=%v off=%v", instances, params(cluster), params(old))
		}
		delete(params(cluster), "pg_stat_statements.max")
		if asJSON(t, old) != asJSON(t, cluster) {
			t.Fatalf("instances %d: the opt-in changed another cluster field", instances)
		}
	}

	api := newFakeAPI()
	for _, tc := range []struct{ version, chart string }{{"18", "0.7.4"}, {"17", "0.7.5"}} {
		spec := testSpec(EnginePostgreSQL, tc.version)
		spec.QueryStatistics = true
		if _, err := NewWithAPI(api, postgresTestConfig(tc.chart), "svc").CreateDatabase(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "queryStatistics") || len(api.ops) != 0 {
			t.Fatalf("unsupported create %+v: %v; wrote %v", tc, err, api.ops)
		}
	}
}

func TestChartManagedPostgresPreloads(t *testing.T) {
	spec := testSpec(EnginePostgreSQL, "18")
	spec.Replicas, spec.StorageGiB = 3, 20
	values := BuildValues(postgresTestConfig("0.8.0"), spec)
	pg := values["postgresql"].(map[string]any)
	pg["parameters"] = map[string]string{"max_connections": "300"}
	base, _ := postgresCluster(t, values)
	for _, stats := range []bool{false, true} {
		for _, audit := range []bool{false, true} {
			pg["queryStatistics"], pg["pgaudit"] = stats, audit
			cluster, _ := postgresCluster(t, values)
			params := dig(cluster, "spec", "postgresql", "parameters").(map[string]any)
			if params["max_connections"] != "300" || params[slotLimitParam] != "5120MB" || params["tcp_keepalives_idle"] != "60" {
				t.Fatalf("lost parameters: %v", params)
			}
			for key, value := range map[string]string{
				"pg_stat_statements.max": "5000", "pgaudit.log": "ddl,role", "pgaudit.log_statement": "off",
				"pgaudit.log_parameter": "off", "pgaudit.log_client": "off",
			} {
				enabled := audit
				if key == "pg_stat_statements.max" {
					enabled = stats
				}
				if got, present := params[key]; present != enabled || present && got != value {
					t.Errorf("stats=%t audit=%t: unexpected %s=%v", stats, audit, key, got)
				}
				delete(params, key)
			}
			if asJSON(t, cluster) != asJSON(t, base) {
				t.Errorf("stats=%t audit=%t changed more than the managed GUCs", stats, audit)
			}
		}
	}
}

func TestChartRejectsUnsupportedPGAudit(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	for _, tc := range []struct {
		engine, major, base string
		enabled             any
	}{
		{EnginePostgreSQL, "18", "trixie", "true"},
		{EnginePostgreSQL, "18", "", true},
		{EnginePostgreSQL, "17", "trixie", true},
		{EngineFerretDB, "2.5", "", true},
	} {
		values := BuildValues(testConfig(), testSpec(tc.engine, tc.major))
		values["postgresql"] = map[string]any{"pgaudit": tc.enabled, "osBase": tc.base}
		cmd := exec.CommandContext(t.Context(), helm, "template", "t", chartDir, "-f", "-")
		cmd.Stdin = strings.NewReader(asJSON(t, values))
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "postgresql.pgaudit") {
			t.Errorf("expected pgaudit refusal for %+v, got %v: %s", tc, err, out)
		}
	}
}

func TestQueryStatisticsPreservedOnMutations(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		api, cfg := newFakeAPI(), postgresTestConfig("0.7.5")
		spec := testSpec(EnginePostgreSQL, "18")
		spec.QueryStatistics = enabled
		applyLive(t, api, BuildApplication(cfg, spec, "svc", "", BuildValues(cfg, spec)))
		svc := NewWithAPI(api, cfg, "svc")
		api.ops = nil
		err := svc.PatchDatabaseValues(t.Context(), spec.ID, func(values map[string]any) error {
			values["postgresql"].(map[string]any)["queryStatistics"] = !enabled
			return nil
		})
		if !isConflict(err) || len(api.ops) != 0 {
			t.Fatalf("opt-in %v: mutation = %v, wrote %v", enabled, err, api.ops)
		}
		// fakeAPI returns the same map by reference, unlike a real GET.
		applyLive(t, api, BuildApplication(cfg, spec, "svc", "", BuildValues(cfg, spec)))
		api.ops = nil
		if enabled {
			for _, action := range []func() error{
				func() error { return svc.SetChartVersion(t.Context(), spec.ID, "0.7.4") },
				func() error {
					return svc.PatchDatabaseValues(t.Context(), spec.ID, func(values map[string]any) error {
						values["engineVersion"] = "19"
						return nil
					})
				},
			} {
				if err := action(); !isConflict(err) || len(api.ops) != 0 {
					t.Fatalf("incompatible platform/engine change: %v; wrote %v", err, api.ops)
				}
				applyLive(t, api, BuildApplication(cfg, spec, "svc", "", BuildValues(cfg, spec)))
				api.ops = nil
			}
		}
		markApplied(api, spec.ID)
		if err := svc.SetParameters(t.Context(), spec.ID, EnginePostgreSQL, map[string]string{"work_mem": "8MB"}); err != nil {
			t.Fatal(err)
		}
		markApplied(api, spec.ID)
		if err := svc.SetChartVersion(t.Context(), spec.ID, "0.7.6"); err != nil {
			t.Fatal(err)
		}
		if got := queryStatistics(appValues(api.apps[key(cfg.ArgoNamespace, spec.ID)])); got != enabled {
			t.Fatalf("tuning or re-pin changed intent: got %v, want %v", got, enabled)
		}
	}
}

func TestQueryStatisticsRestore(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		api, cfg := newFakeAPI(), postgresTestConfig("0.7.5")
		svc := NewWithAPI(api, cfg, "svc")
		source := testSpec(EnginePostgreSQL, "18")
		source.ID, source.QueryStatistics = "pc-d-00000001", enabled
		applyLive(t, api, BuildApplication(cfg, source, "svc", "", BuildValues(cfg, source)))
		target := testSpec(EnginePostgreSQL, "18")
		target.RestoreFrom = &RestoreSource{SourceID: source.ID, TargetTime: "2026-12-20T09:30:00Z", Runtime: map[string]any{"queryStatistics": !enabled}}
		row, err := svc.CreateDatabase(t.Context(), target)
		if err != nil || (dig(row, "database", "query_statistics") == true) != enabled {
			t.Fatalf("restore enabled %v: %v %v", enabled, row, err)
		}
		values := appValues(api.apps[key(cfg.ArgoNamespace, target.ID)])
		if queryStatistics(values) != enabled || dig(values, "restore", "targetTime") != target.RestoreFrom.TargetTime {
			t.Errorf("restore values %v", values)
		}
		api.ops = nil
		target.ID = "pc-d-00000003"
		target.QueryStatistics = true
		if _, err := svc.CreateDatabase(t.Context(), target); err == nil || !strings.Contains(err.Error(), "inherited") || len(api.ops) != 0 {
			t.Fatalf("restore accepts an override: %v; wrote %v", err, api.ops)
		}
		target.QueryStatistics = false
		if enabled {
			_, err := NewWithAPI(api, postgresTestConfig("0.7.4"), "svc").CreateDatabase(t.Context(), target)
			if !isConflict(err) || !strings.Contains(err.Error(), "query statistics") || len(api.ops) != 0 {
				t.Fatalf("restore into old chart: %v; wrote %v", err, api.ops)
			}
		}
	}
}

func TestQueryStatisticsLimitsAndResponse(t *testing.T) {
	q := queryStatisticsSQL(`odd " schema`)
	if !strings.Contains(q, `"odd "" schema"."pg_stat_statements"(false)`) || !strings.Contains(q, "db.oid = s.dbid AND db.datname = pg_catalog.current_database()") ||
		!strings.Contains(q, "LIMIT $1") || queryStatisticsLimit != 10 {
		t.Fatalf("unbounded or incorrectly scoped sample: %s", q)
	}
	result := StatementStatistic{QueryID: "-9223372036854775808", Calls: "9007199254740993", TotalExecMS: 42, MeanExecMS: 0.1}
	got, err := json.Marshal(result)
	if err != nil || string(got) != `{"queryId":"-9223372036854775808","calls":"9007199254740993","totalExecMs":42,"meanExecMs":0.1}` {
		t.Errorf("response contract: %s (%v)", got, err)
	}
}

func TestReadQueryStatisticsRequiresOptIn(t *testing.T) {
	svc, api, _, spec := oldDatabase(t)
	_, err := svc.ReadQueryStatistics(t.Context(), spec.ProjectID, spec.ID, map[string]any{"database": "app"})
	if !isConflict(err) || !strings.Contains(err.Error(), "not enabled") || len(api.ops) != 0 {
		t.Fatalf("non-opted-in cluster: %v; operations: %v", err, api.ops)
	}
}

func TestQueryStatisticsAvailabilityUsesLiveCatalog(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		configured, permitted bool
		installed, want       string
	}{
		{"no opt-in even with SQL objects", false, true, "1.12", ""},
		{"waiting for installed objects", true, false, "", "unavailable"},
		{"loaded and installed but no access", true, false, "1.12", "unavailable"},
		{"native writer function ready for login", true, true, "1.12", "available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := []Extension{{Name: "pg_stat_statements", InstalledVersion: tc.installed, StatisticsReady: tc.permitted}}
			if got := queryStatisticsOffer(tc.configured, entries); got != tc.want {
				t.Errorf("availability = %q, want %q", got, tc.want)
			}
		})
	}
	if !strings.Contains(extensionSQL, "EXISTS ("+queryStatisticsSchemaSQL+")") {
		t.Fatal("discovery and sampling must use the same SQL metadata check")
	}
	for _, required := range []string{"has_schema_privilege(n.oid, 'USAGE')", "has_function_privilege(p.oid, 'EXECUTE')", "pg_stat_statements.track", "pg_stat_statements_1_12", "NOT pg_catalog.pg_is_in_recovery()"} {
		if !strings.Contains(queryStatisticsSchemaSQL, required) {
			t.Errorf("the shared check omits %q", required)
		}
	}
	for _, required := range []string{"NOT datistemplate", "datallowconn", "datconnlimit <> -2", "has_database_privilege(oid, 'CONNECT')"} {
		if !strings.Contains(extensionDatabasesSQL, required) {
			t.Errorf("the database picker omits %q", required)
		}
	}
}
