package project

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestDatabaseBackupPolicyServiceDTO(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*dbaas.Config)
		policy string
	}{
		{"pg17", func(c *dbaas.Config) {}, "platform-db-v1"},
		{"pg18", func(c *dbaas.Config) {
			c.Engines[dbaas.EnginePostgreSQL] = dbaas.EngineOffer{Versions: []string{"18"}}
		}, "platform-db-v1"},
		{"external", func(c *dbaas.Config) { c.Backup.PlatformManaged = false }, ""},
		{"no store", func(c *dbaas.Config) { c.Backup = dbaas.BackupConfig{} }, ""},
		{"incomplete store", func(c *dbaas.Config) { c.Backup.Bucket = "" }, "unavailable"},
		{"fenced managed", func(c *dbaas.Config) { c.EgressFence = true }, "platform-db-v1"},
		{"fenced external", func(c *dbaas.Config) { c.EgressFence, c.Backup.PlatformManaged = true, false }, ""},
		{"no versions", func(c *dbaas.Config) { c.Engines[dbaas.EnginePostgreSQL] = dbaas.EngineOffer{} }, "unavailable"},
		{"mixed", func(c *dbaas.Config) { c.Engines[dbaas.EngineMariaDB] = dbaas.EngineOffer{Versions: []string{"11.8"}} }, "platform-db-v1"},
		{"not postgres", func(c *dbaas.Config) {
			c.Engines = map[string]dbaas.EngineOffer{dbaas.EngineMySQL: {Versions: []string{"8.4"}}}
		}, "platform-db-v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dbaas.Config{
				Kubeconfig: "fixture", ChartRepo: "fixture.invalid/charts", ChartVersion: "1.0.0",
				Engines: map[string]dbaas.EngineOffer{dbaas.EnginePostgreSQL: {Versions: []string{"17"}}},
				Backup: dbaas.BackupConfig{PlatformManaged: true, Endpoint: "https://backup.invalid", Bucket: "private-bucket",
					Prefix: "projects", InternalStoreNamespace: "objectstore-internal", AccessKey: "fixture-access", SecretKey: "fixture-secret"},
			}
			tc.change(&cfg)
			dto := map[string]any{}
			projectDatabaseBackup(dto, cfg)
			want := map[string]any{"databaseBackupConfigured": cfg.Backup.Enabled()}
			if tc.policy != "" {
				want["databaseBackupPolicy"] = tc.policy
			}
			if !reflect.DeepEqual(dto, want) {
				t.Fatal("unexpected service backup contract or private field")
			}
		})
	}
}

// The actual service-list adapter does not opt in. Even a matching store,
// name and raw flags must still describe an ordinary external provider.
func TestDatabaseBackupPolicyNoRawOptIn(t *testing.T) {
	es := &externalservice.ExternalService{ID: "fixture", Type: "CLOUD", Name: "platform-db-v1", Config: map[string]any{
		"provider": "dbaas", "databaseBackupPolicy": "platform-db-v1",
		"database": map[string]any{
			"engines": map[string]any{"postgresql": map[string]any{"versions": []any{"17", "18"}}},
			"backup": map[string]any{
				"endpoint": "https://backup.invalid", "bucket": "private-bucket", "token": "private-token",
				"platformManaged": true, "policy": "platform-db-v1",
			},
		},
	}}
	dto := externalServiceDto(es)
	if _, ok := dto["databasePlacementNote"]; ok {
		t.Error("a location without a placement says something about one")
	}
	es.Config["database"].(map[string]any)["scheduling"] = map[string]any{"zoneKey": "kubernetes.io/hostname", "antiAffinity": "preferred", "machines": float64(1)}
	if note, _ := externalServiceDto(es)["databasePlacementNote"].(string); !strings.Contains(note, "stop together") {
		t.Errorf("databasePlacementNote = %q", note)
	}
	// Only an older chart limits a new database, and what the engine offers stays: a database on a newer chart may scale.
	for chart, want := range map[string]any{"0.6.1": 1, "0.6.2": nil} {
		es.Config["argocd"] = map[string]any{"chartVersion": chart}
		if got := externalServiceDto(es)["databaseMaxNewReplicas"]; got != want {
			t.Errorf("databaseMaxNewReplicas on chart %s = %v, want %v", chart, got, want)
		}
	}
	for chart, want := range map[string]any{"0.7.4": nil, "0.7.5": []string{"18"}} {
		es.Config["argocd"] = map[string]any{"chartVersion": chart}
		got := externalServiceDto(es)["databaseEngines"].(map[string]any)["postgresql"].(map[string]any)["queryStatisticsVersions"]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("query statistics offer on chart %s = %v, want %v", chart, got, want)
		}
	}
	// How much data MariaDB can have for its backups to work: only of that engine, and only where there is a store.
	database := es.Config["database"].(map[string]any)
	database["engines"].(map[string]any)["mariadb"] = map[string]any{"versions": []any{"11.8"}}
	said := func(engine string) any {
		return externalServiceDto(es)["databaseEngines"].(map[string]any)[engine].(map[string]any)["backupDataGiB"]
	}
	for staging, want := range map[float64]any{0: 4, 20: 4, 80: 16, 3: 1} {
		database["mariadbStagingGi"] = staging
		if got := said("mariadb"); got != want {
			t.Errorf("backupDataGiB with %v GiB for the copies = %v, want %v", staging, got, want)
		}
	}
	if got := said("postgresql"); got != nil {
		t.Errorf("backupDataGiB of postgresql = %v", got)
	}
	store := database["backup"]
	delete(database, "backup")
	if got := said("mariadb"); got != nil {
		t.Errorf("backupDataGiB without a store = %v", got)
	}
	database["backup"] = store
	if _, ok := dto["databaseBackupPolicy"]; ok || dto["databaseBackupConfigured"] != true {
		t.Fatal("raw configuration opted into the managed policy or disabled a legacy store")
	}
	wire, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"backup.invalid", "private-bucket", "private-token", "platformManaged"} {
		if strings.Contains(string(wire), private) {
			t.Fatal("provider details reached the service DTO")
		}
	}
}

func TestPostgresRuntimeOffers(t *testing.T) {
	const config = `{"provider":"dbaas","argocd":{"chartVersion":"0.8.0"},"database":{"engines":{
		"postgresql":{"versions":["17","18"],"runtime":{
			"profile":"pg18-standard-trixie-amd64","pgaudit":true,
			"imageVolume":{"kubernetesVersion":"1.35.0","containerRuntime":"containerd://2.1.0"},
			"postgis":{"sqlVersion":"3.7.1","image":"registry.example.org/postgis@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"pg_cron":{"sqlVersion":"1.6","image":"registry.example.org/cron@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			"vector":true,"env":{"EXAMPLE":"private-value"}
		}},"mariadb":{"versions":["11.8"]}}}}`
	all := map[string]string{"pgaudit": "18.1", "postgis": "3.7.1", "pg_cron": "1.6"}
	audit := map[string]string{"pgaudit": "18.1"}
	withoutGIS := map[string]string{"pgaudit": "18.1", "pg_cron": "1.6"}
	for _, tc := range []struct {
		name, old, replacement string
		want                   map[string]string
	}{
		{"qualified", "", "", all},
		{"old chart", "0.8.0", "0.7.6", nil},
		{"range", "0.8.0", "0.8.x", nil},
		{"closed", `"versions":`, `"closed":true,"versions":`, nil},
		{"other engine", `"postgresql"`, `"ferretdb"`, nil},
		{"other major", `,"18"`, "", nil},
		{"absent", `"runtime"`, `"unused"`, nil},
		{"wrong profile", "trixie", "bookworm", nil},
		{"placement conflict", `"engines":`, `"scheduling":{"nodeSelector":{"kubernetes.io/arch":"arm64"}},"engines":`, nil},
		{"old kube", `"1.35.0"`, `"1.32.0","featureGate":true`, audit},
		{"gate missing", "1.35.0", "1.34.1", audit},
		{"gate enabled", `"1.35.0"`, `"v1.33.0","featureGate":true`, all},
		{"gate off", `"1.35.0"`, `"1.36.8","featureGate":false`, audit},
		{"old runtime", "2.1.0", "2.0.9", audit},
		{"missing runtime", "containerRuntime", "unused", audit},
		{"cri-o", "containerd://2.1.0", "cri-o://1.31.0", all},
		{"old cri-o", "containerd://2.1.0", "cri-o://1.30.9", audit},
		{"mutable image", "@sha256:" + strings.Repeat("a", 64), ":latest", withoutGIS},
		{"invalid digest", "aaaaaaaa", "x", withoutGIS},
		{"wrong SQL version", "3.7.1", "3.7.0", withoutGIS},
		{"subset", `"pgaudit":true`, `"pgaudit":false`, map[string]string{"postgis": "3.7.1", "pg_cron": "1.6"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := &externalservice.ExternalService{Type: "CLOUD"}
			if err := json.Unmarshal([]byte(strings.Replace(config, tc.old, tc.replacement, 1)), &es.Config); err != nil {
				t.Fatal(err)
			}
			pins := es.DbaasConfig().PostgresRuntime
			if len(pins) != len(tc.want) {
				t.Fatalf("decoded %d options, want %v", len(pins), tc.want)
			}
			for name, version := range tc.want {
				if pin := pins[name]; pin.SQLVersion != version || (pin.Image == "") != (name == "pgaudit") {
					t.Errorf("wrong pin for %s", name)
				}
			}
			dto := externalServiceDto(es)
			for engine, offer := range dto["databaseEngines"].(map[string]any) {
				var want any
				if engine == "postgresql" && len(tc.want) > 0 {
					want = map[string]map[string]string{"18": tc.want}
				}
				if got := offer.(map[string]any)["runtimeOptions"]; !reflect.DeepEqual(got, want) {
					t.Errorf("%s runtimeOptions: got %v, want %v", engine, got, want)
				}
			}
			wire, err := json.Marshal(dto)
			if err != nil || strings.Contains(string(wire), "registry.example.org") || strings.Contains(string(wire), "private-value") || strings.Contains(string(wire), "containerd") {
				t.Error("invalid DTO or private runtime configuration exposed")
			}
		})
	}
}

func TestDatabaseExtensionCreateOffersDoNotSellOperatorPilot(t *testing.T) {
	postgres := map[string]any{"versions": []any{"17", "18"}}
	maria := map[string]any{"versions": []any{"11.8"}, "localesPlugin": true}
	es := &externalservice.ExternalService{ID: "fixture", Type: "CLOUD", Config: map[string]any{
		"provider": "dbaas", "argocd": map[string]any{"chartVersion": "0.7.6"},
		"database": map[string]any{"engines": map[string]any{"postgresql": postgres, "mariadb": maria}},
	}}
	entries := func() map[string]any { return externalServiceDto(es)["databaseEngines"].(map[string]any) }
	for engine, entry := range entries() {
		p := entry.(map[string]any)
		wantStats := engine == "postgresql"
		if got := reflect.DeepEqual(p["queryStatisticsVersions"], []string{"18"}); got != wantStats || (!wantStats && p["queryStatisticsVersions"] != nil) {
			t.Errorf("unexpected query statistics offer for %s: %v", engine, p)
		}
		encoded, err := json.Marshal(p)
		if err != nil || strings.Contains(strings.ToLower(string(encoded)), "locales") || strings.Contains(string(encoded), "prewarm") {
			t.Errorf("unexpected create offer for %s: %q, %v", engine, encoded, err)
		}
	}
	es.Config["argocd"].(map[string]any)["chartVersion"] = "0.8.0"
	maria["versions"] = []any{"11.4", "11.8"}
	want := map[string][]string{"11.8": {"locales", "metadata_lock_info", "query_response_time"}}
	if got := entries()["mariadb"].(map[string]any)["pluginProfiles"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("MariaDB plugin profiles = %v, want %v", got, want)
	}
	placement := map[string]any{"nodeSelector": map[string]any{"kubernetes.io/arch": "arm64"}}
	for _, target := range []struct {
		block map[string]any
		key   string
	}{{es.Config, "namespacePlacement"}, {es.Config["database"].(map[string]any), "scheduling"}} {
		target.block[target.key] = placement
		if got := entries()["mariadb"].(map[string]any)["pluginProfiles"]; got != nil {
			t.Errorf("%s on arm64 advertises profiles: %v", target.key, got)
		}
		delete(target.block, target.key)
	}
	maria["closed"] = true
	if got := entries()["mariadb"].(map[string]any)["pluginProfiles"]; got != nil {
		t.Fatalf("closed MariaDB advertises profiles: %v", got)
	}

	postgres["closed"] = true
	if offer := entries()["postgresql"].(map[string]any); offer["closed"] != true || offer["queryStatisticsVersions"] != nil {
		t.Errorf("closed PostgreSQL must not offer query statistics at create: %v", offer)
	}
}
