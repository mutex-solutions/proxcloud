package dbaas

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// markApplied writes what ArgoCD reports once the cluster holds the database as its Application has it now, with the
// sync in its history. JSON on the wire: a copy, never the same map.
func markApplied(api *fakeAPI, id string) {
	app := api.apps[key("argocd", id)]
	source := plainJSON(dig(app, "spec", "source"))
	app["status"] = map[string]any{
		"sync":    map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": source}},
		"history": []any{map[string]any{"id": 0.0, "deployStartedAt": "2026-08-01T00:00:00Z", "source": source}},
	}
}

func isConflict(err error) bool {
	var refused *httpx.HTTPError
	return errors.As(err, &refused) && refused.Status == 409
}

// UPGRADE and SET_PARAMETERS wait for an earlier change; the others do not.
func TestActionsWaitForAnEarlierChange(t *testing.T) {
	ctx, id := t.Context(), "pc-d-aaaa1111"
	type change = func(values map[string]any)
	version := func(v map[string]any) { v["engineVersion"] = "18" }
	size := func(v map[string]any) { v["resources"] = map[string]any{"cpu": 4, "memoryGi": 8} }
	params := func(v map[string]any) {
		v["postgresql"] = map[string]any{"parameters": map[string]any{"max_connections": "200"}}
	}
	for _, tc := range []struct {
		name                  string
		pending               []change
		status                string // sync status, "" = Synced
		upgrade, params, size bool   // taken
	}{
		{"nothing waits", nil, "", true, true, true},
		{"written, not compared yet", []change{version}, "", false, false, true},
		{"parameters wait", []change{params}, "", false, false, true},
		{"parameters and a version wait", []change{params, version}, "", false, false, true},
		{"a size waits", []change{size}, "", false, false, true},
		{"compared, not on the cluster", nil, "OutOfSync", false, false, true},
		{"synced, then changed by an operator", nil, "OutOfSync, last sync succeeded", true, true, true},
	} {
		for action, taken := range map[string]bool{"UPGRADE": tc.upgrade, "SET_PARAMETERS": tc.params, "RESIZE": tc.size, "RESTART": true, "SCALE_REPLICAS": true} {
			api := newFakeAPI()
			s := NewWithAPI(api, testConfig(), "svc-dbaas")
			spec := testSpec(EnginePostgreSQL, "17")
			spec.ID = id
			if _, err := s.CreateDatabase(ctx, spec); err != nil {
				t.Fatal(err)
			}
			markApplied(api, id)
			app := api.apps[key("argocd", id)]
			for _, c := range tc.pending {
				c(dig(app, "spec", "source", "helm", "valuesObject").(map[string]any))
			}
			if tc.status != "" {
				var succeeded bool
				dig(app, "status", "sync").(map[string]any)["status"], _, succeeded = strings.Cut(tc.status, ", ")
				if succeeded {
					app["status"].(map[string]any)["operationState"] = map[string]any{"phase": "Succeeded",
						"syncResult": map[string]any{"source": plainJSON(dig(app, "spec", "source"))}}
				}
			}
			applies := len(api.ops)
			err := s.PatchDatabaseAction(ctx, id, action, func(values map[string]any) error {
				values["postgresql"] = map[string]any{"parameters": map[string]any{"work_mem": "8MB"}}
				return nil
			})
			if (len(api.ops) > applies) != taken || (err == nil) != taken || !taken && !isConflict(err) {
				t.Errorf("%s: %s: %v, want taken %t", tc.name, action, err, taken)
			}
		}
	}

}

// Parameters the operator refuses are taken back whatever else was changed since, and only by the ones applied last.
func TestRefusedParametersAreTakenBack(t *testing.T) {
	ctx := t.Context()
	for name, applied := range map[string]map[string]string{"some": {"max_connections": "200"}, "none": {}, "never synced": nil} {
		api := newFakeAPI()
		s := NewWithAPI(api, testConfig(), "svc-dbaas")
		spec := testSpec(EnginePostgreSQL, "17")
		if _, err := s.CreateDatabase(ctx, spec); err != nil {
			t.Fatal(err)
		}
		values := func() map[string]any { return appValues(api.apps[key("argocd", spec.ID)]) }
		set := func(params map[string]string) error { return s.SetParameters(ctx, spec.ID, EnginePostgreSQL, params) }
		if applied != nil {
			markApplied(api, spec.ID)
			if err := set(applied); err != nil {
				t.Fatal(name, err)
			}
			markApplied(api, spec.ID)
		}
		values()["postgresql"] = map[string]any{"parameters": map[string]any{"shared_buffers": "9999GB"}}
		if err := s.PatchDatabaseAction(ctx, spec.ID, "RESTART", func(v map[string]any) error { v["restartedAt"] = "2026-12-23T10:00:00Z"; return nil }); err != nil {
			t.Fatal(name, err)
		}
		if err := s.SetChartVersion(ctx, spec.ID, "0.6.2"); err != nil {
			t.Fatal(name, err)
		}
		want, _ := json.Marshal(applied)
		if applied == nil {
			want = []byte("{}")
		}
		if err := set(map[string]string{"max_connections": "300"}); !isConflict(err) || !strings.Contains(err.Error(), "applied last: "+string(want)) {
			t.Errorf("%s: other parameters: %v", name, err)
		}
		if err := set(applied); err != nil || digStr(values(), "postgresql", "parameters", "max_connections") != applied["max_connections"] || digStr(values(), "restartedAt") == "" {
			t.Errorf("%s: back: %v with %v", name, err, values())
		}
	}
}

// syncedOn is an Application pinned to the last of charts, after one successful sync with each.
func syncedOn(values map[string]any, charts ...string) map[string]any {
	source := func(chart string) map[string]any {
		return map[string]any{"targetRevision": chart, "helm": map[string]any{"valuesObject": values}}
	}
	history := []any{}
	for _, chart := range charts {
		history = append(history, map[string]any{"source": plainJSON(source(chart))})
	}
	spec := source(charts[len(charts)-1])
	return map[string]any{"spec": map[string]any{"source": spec}, "status": map[string]any{"history": history,
		"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": plainJSON(spec)}}}}
}

// A replicated MariaDB is not restarted, by nobody, before a sync with chart 0.6.2 succeeded: until then its app user may
// write on the old primary. From then on a database that is down is never held. The autoscale tick is such a restart too.
func TestReplicatedMariaDBIsNotRestarted(t *testing.T) {
	ctx := t.Context()
	pin := func(chart string) func(map[string]any) {
		return func(app map[string]any) { dig(app, "spec", "source").(map[string]any)["targetRevision"] = chart }
	}
	health := func(status string) func(map[string]any) {
		return func(app map[string]any) { app["status"].(map[string]any)["health"] = map[string]any{"status": status} }
	}
	for _, tc := range []struct {
		name, engine string
		charts       []string
		instances    any
		change       func(app map[string]any)
		held         bool
	}{
		{"old chart", EngineMariaDB, []string{"0.6.1"}, 3, nil, true},
		{"two instances", EngineMariaDB, []string{"0.6.1"}, float64(2), nil, true},
		{"chart not readable", EngineMariaDB, []string{"unknown"}, 3, nil, true},
		{"one instance", EngineMariaDB, []string{"0.6.1"}, 1, nil, false},
		{"another engine", EnginePostgreSQL, []string{"0.6.1"}, 3, nil, false},
		{"scale down waits", EngineMariaDB, []string{"0.6.1"}, 3, func(app map[string]any) { appValues(app)["instances"] = 1 }, true},
		{"new chart pinned, not applied", EngineMariaDB, []string{"0.6.1"}, 3, pin("0.6.2"), true},
		{"old chart pinned again", EngineMariaDB, []string{"0.6.2"}, 3, pin("0.6.1"), true},
		{"new chart applied", EngineMariaDB, []string{"0.6.1", "0.6.2"}, 3, health("Healthy"), false},
		{"new chart applied, its first change does not come up", EngineMariaDB, []string{"0.6.1", "0.6.2"}, 3, health("Progressing"), false},
		{"made on the new chart, down", EngineMariaDB, []string{"0.6.2"}, 3, health("Progressing"), false},
		{"never applied", EngineMariaDB, []string{"0.6.2"}, 3, func(app map[string]any) { delete(app, "status") }, true},
	} {
		setup := func() (*fakeAPI, *Service, DatabaseSpec) {
			api := newFakeAPI()
			s := NewWithAPI(api, testConfig(), "svc-dbaas")
			spec := testSpec(tc.engine, testConfig().Engines[tc.engine].Versions[0])
			if _, err := s.CreateDatabase(ctx, spec); err != nil {
				t.Fatal(err)
			}
			app := api.apps[key("argocd", spec.ID)]
			values := appValues(app)
			values["instances"], values["autoscale"] = tc.instances, map[string]any{"enabled": true, "maxCpu": 8, "maxMemoryGi": 16, "maxStorageGi": 500}
			synced := syncedOn(values, tc.charts...)
			dig(app, "spec", "source").(map[string]any)["targetRevision"] = digStr(synced, "spec", "source", "targetRevision")
			app["status"] = synced["status"]
			// The source ArgoCD applied is the whole one here.
			source := plainJSON(dig(app, "spec", "source"))
			dig(app, "status", "sync").(map[string]any)["comparedTo"] = map[string]any{"source": source}
			history := dig(app, "status", "history").([]any)
			history[len(history)-1] = map[string]any{"source": source}
			bindVolumes(api, spec.ID, "20Gi")
			if tc.change != nil {
				tc.change(app)
			}
			return api, s, spec
		}
		for _, action := range []string{"RESTART", "RESIZE", "SET_PARAMETERS", "UPGRADE", "SCALE_REPLICAS"} {
			_, s, spec := setup()
			held := tc.held && action != "SCALE_REPLICAS"
			err := s.PatchDatabaseAction(ctx, spec.ID, action, func(map[string]any) error { return nil })
			if (isConflict(err) && strings.Contains(err.Error(), "can lose writes")) != held || !held && err != nil {
				t.Errorf("%s: %s: %v, want held %t", tc.name, action, err, held)
			}
		}
		// The tick leaves CPU and memory alone, and still grows the disk.
		api, s, spec := setup()
		api.vpas[key(NamespaceFor(spec.ProjectID), AutoscaleVPAName(spec.ID))] = map[string]any{"status": map[string]any{"recommendation": map[string]any{
			"containerRecommendations": []any{map[string]any{"target": map[string]any{"cpu": "4", "memory": "8Gi"}}}}}}
		full := func(context.Context, string) (map[string]float64, error) {
			return map[string]float64{spec.ID: 0.9}, nil
		}
		cpu := intAt(dig(appValues(api.apps[key("argocd", spec.ID)]), "resources").(map[string]any), "cpu")
		n, err := s.AutoscaleTick(ctx, spec.ProjectID, full)
		grown := intAt(dig(appValues(api.apps[key("argocd", spec.ID)]), "resources").(map[string]any), "cpu") > cpu
		if err != nil || n != 1 || grown == tc.held {
			t.Errorf("%s: autoscale: %d changed (%v), CPU grown %t, want %t", tc.name, n, err, grown, !tc.held)
		}
	}
}

// The offer table: which site takes three instances on which chart of the database, and the placement written.
func TestSetInstances(t *testing.T) {
	const zone, host = "topology.kubernetes.io/zone", "kubernetes.io/hostname"
	nodes3 := Config{ZoneKey: zone, AntiAffinity: AntiAffinityRequired, Machines: 1} // machines are not asked there
	machines3 := Config{ZoneKey: host, AntiAffinity: AntiAffinityPreferred, Machines: 3}
	small := Config{ZoneKey: host, AntiAffinity: AntiAffinityPreferred, Machines: 2}
	pool := map[string]any{"node-role": "database"}
	scale := func(cfg Config, values map[string]any, chart string, n int) (map[string]any, error) {
		api := newFakeAPI()
		app := syncedOn(values, chart)
		app["metadata"] = map[string]any{"name": "pc-d-1", "labels": map[string]any{LabelManagedBy: ManagedByValue}}
		api.apps[key("argocd", "pc-d-1")] = app
		cfg.ArgoNamespace = "argocd"
		err := NewWithAPI(api, cfg, "svc-dbaas").SetInstances(t.Context(), "pc-d-1", n, func(map[string]any) error { return nil })
		return appValues(api.apps[key("argocd", "pc-d-1")]), err
	}
	for _, tc := range []struct {
		name     string
		cfg      Config
		chart    string
		from, to int
		want     map[string]any // the scheduling block after it; nil = refused
	}{
		{"three nodes, older chart", nodes3, "0.5.3", 1, 3, map[string]any{"zoneKey": zone}},
		{"three nodes", nodes3, "0.6.2", 1, 3, map[string]any{"zoneKey": zone, "antiAffinity": "required"}},
		{"three machines, older chart", machines3, "0.5.3", 1, 3, map[string]any{"zoneKey": host}},
		{"three machines", machines3, "0.6.2", 1, 3, map[string]any{"zoneKey": host, "antiAffinity": "preferred"}},
		{"fewer of both, older chart", small, "0.6.1", 1, 3, nil},
		{"machines not known, older chart", Config{ZoneKey: host, AntiAffinity: AntiAffinityPreferred}, "0.5.3", 1, 3, nil},
		{"fewer of both", small, "0.6.2", 1, 3, map[string]any{"zoneKey": host, "antiAffinity": "preferred"}},
		{"back to one is never refused, nothing moves", small, "0.5.3", 3, 1, map[string]any{}},
		{"two on two machines", small, "0.5.3", 1, 2, map[string]any{"zoneKey": host}},
		{"no placement configured", Config{}, "0.5.3", 1, 3, map[string]any{}},
	} {
		values, err := scale(tc.cfg, map[string]any{"engine": EnginePostgreSQL, "instances": float64(tc.from), "scheduling": map[string]any{"nodeSelector": pool}}, tc.chart, tc.to)
		if tc.want == nil {
			if !isConflict(err) || values["instances"] != float64(tc.from) || len(values["scheduling"].(map[string]any)) != 1 {
				t.Errorf("%s: %v with %v, want 409 and nothing changed", tc.name, err, values)
			}
			continue
		}
		tc.want["nodeSelector"] = pool
		if err != nil || values["instances"] != tc.to || !reflect.DeepEqual(values["scheduling"], tc.want) {
			t.Errorf("%s: %v with %v, want %v", tc.name, err, values, tc.want)
		}
	}

	// A placement the provider no longer has goes: the chart's default is back, and so is what the customer is told.
	stale := func() map[string]any {
		return map[string]any{"engine": EnginePostgreSQL, "instances": 1, "scheduling": map[string]any{"zoneKey": host, "antiAffinity": "preferred", "nodeSelector": pool}}
	}
	if values, err := scale(Config{}, stale(), "0.6.2", 3); err != nil || !reflect.DeepEqual(values["scheduling"], map[string]any{"nodeSelector": pool}) {
		t.Errorf("placement no longer configured: %v with %v", err, values)
	}
	only := stale()
	delete(only["scheduling"].(map[string]any), "nodeSelector")
	if values, err := scale(Config{}, only, "0.6.2", 3); err != nil || values["scheduling"] != nil {
		t.Errorf("nothing configured: %v with %v", err, values)
	}

	// A database without a scheduling block gets one, and a replicated MariaDB that must not be restarted keeps its own.
	if values, err := scale(machines3, map[string]any{"engine": EngineMariaDB, "instances": 1}, "0.6.1", 3); err != nil || digStr(values, "scheduling", "zoneKey") != host {
		t.Errorf("no block before: %v with %v", err, values)
	}
	three := func() map[string]any {
		return map[string]any{"engine": EngineMariaDB, "instances": 3, "scheduling": map[string]any{"zoneKey": zone}}
	}
	if _, err := scale(machines3, three(), "0.6.1", 5); err == nil {
		t.Error("five instances on three machines were taken on an older chart")
	}
	if values, err := scale(Config{ZoneKey: host}, three(), "0.6.1", 5); err != nil || digStr(values, "scheduling", "zoneKey") != zone {
		t.Errorf("the placement of a replicated MariaDB changed: %v with %v", err, values)
	}
	if values, err := scale(Config{ZoneKey: host}, three(), "0.6.2", 5); err != nil || digStr(values, "scheduling", "zoneKey") != host {
		t.Errorf("replicated MariaDB on 0.6.2: %v with %v", err, values)
	}
}

// A postgresql or ferretdb database on an older chart takes the provider's when it gets more instances: with the old one its
// primary would restart in place (chart 0.6.2 renders the switchover), and instances could not share a machine. Every other
// database keeps its pin.
func TestSetInstancesTakesTheChart(t *testing.T) {
	for _, tc := range []struct {
		name, engine, pin, provider string
		from, to                    int
		want                        string
	}{
		{"postgresql", EnginePostgreSQL, "0.5.3", "0.6.2", 1, 3, "0.6.2"},
		{"ferretdb", EngineFerretDB, "0.5.3", "0.6.2", 1, 3, "0.6.2"},
		{"fewer instances", EnginePostgreSQL, "0.5.3", "0.6.2", 3, 1, "0.5.3"},
		{"the provider's chart has no switchover", EnginePostgreSQL, "0.5.3", "0.6.1", 1, 3, "0.5.3"},
		{"the first chart with the images of today", EnginePostgreSQL, "0.5.1", "0.6.2", 1, 3, "0.6.2"},
		{"a chart with older images: the operator refuses image and parameters in one change", EnginePostgreSQL, "0.5.0", "0.6.3", 1, 3, "0.5.0"},
		{"on a chart with it", EnginePostgreSQL, "0.6.2", "0.6.3", 1, 3, "0.6.2"},
		{"no backups, so the newer chart brings no limit of the log", EnginePostgreSQL, "0.6.2", "0.6.4", 1, 3, "0.6.2"},
		{"mariadb, whose pods a newer chart restarts", EngineMariaDB, "0.5.3", "0.6.2", 1, 3, "0.5.3"},
	} {
		api := newFakeAPI()
		values := map[string]any{"engine": tc.engine, "instances": float64(tc.from)}
		app := syncedOn(values, tc.pin)
		app["metadata"] = map[string]any{"name": "pc-d-1", "namespace": "argocd", "uid": "u", "resourceVersion": "7",
			"labels": map[string]any{LabelManagedBy: ManagedByValue, LabelService: "svc-dbaas"}}
		api.apps[key("argocd", "pc-d-1")] = app
		cfg := Config{ArgoNamespace: "argocd", ChartVersion: tc.provider, ZoneKey: "kubernetes.io/hostname", AntiAffinity: AntiAffinityPreferred, Machines: 1}
		if tc.want != "0.6.2" {
			cfg.Machines = 3 // an older chart needs them
		}
		err := NewWithAPI(api, cfg, "svc-dbaas").SetInstances(t.Context(), "pc-d-1", tc.to, func(map[string]any) error { return nil })
		after := api.apps[key("argocd", "pc-d-1")]
		if got := digStr(after, "spec", "source", "targetRevision"); err != nil || got != tc.want || appValues(after)["instances"] != tc.to {
			t.Errorf("%s: chart %s with %v (%v), want %s", tc.name, got, appValues(after), err, tc.want)
		}
		if soft := digStr(appValues(after), "scheduling", "antiAffinity"); tc.to > tc.from && (soft == AntiAffinityPreferred) != chartAtLeast(tc.want, haChart) {
			t.Errorf("%s: antiAffinity %q on chart %s", tc.name, soft, tc.want)
		}
	}
}

// With backups the chart moves only while the database's own block is on the platform's store. The marker alone does not say
// it: it stays when the provider goes to an operator's store and back. On one machine the kept chart is a refusal.
func TestSetInstancesTakesTheChartWithBackups(t *testing.T) {
	config := func(platform bool) Config {
		cfg := platformRetentionFixture()
		cfg.ChartVersion, cfg.AntiAffinity, cfg.Machines = "0.5.3", AntiAffinityPreferred, 1
		if !platform {
			cfg.Backup = BackupConfig{Endpoint: "https://operator.invalid", Bucket: "operator-store", AccessKey: "fixture-only", SecretKey: "fixture-only"}
		}
		return cfg
	}
	for _, tc := range []struct {
		name           string
		pin, provider  string
		created        bool // on the platform's store, else on the operator's
		marker         string
		operatorBackup bool // SET_BACKUP while the provider has the operator's store
		now            bool // the provider has the platform's store
		moves          bool
	}{
		{"platform's store", "0.5.3", "0.6.2", true, platformBackupPolicy, false, true, true},
		{"platform's store, marked by an older release", "0.5.3", "0.6.2", true, legacyPlatformBackupPolicy, false, true, true},
		{"operator's store", "0.5.3", "0.6.2", false, "", false, false, false},
		{"operator's store, the platform's came later", "0.5.3", "0.6.2", false, "", false, true, false},
		{"platform's store, the operator's came later", "0.5.3", "0.6.2", true, platformBackupPolicy, true, false, false},
		{"platform's store, moved to the operator's, the platform's is back", "0.5.3", "0.6.2", true, platformBackupPolicy, true, true, false},
		// One instance at the platform upgrade, which writes the limit of the log only where there are several.
		{"a chart without the limit of the log", "0.6.3", "0.6.4", true, platformBackupPolicy, false, true, true},
		{"a chart with the limit", "0.6.4", "0.7.0", true, platformBackupPolicy, false, true, false},
	} {
		api, spec := newFakeAPI(), testSpec(EnginePostgreSQL, "17")
		made := config(tc.created)
		made.ChartVersion = tc.pin
		if _, err := NewWithAPI(api, made, "svc").CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(tc.name, err)
		}
		if tc.marker != "" {
			api.apps[key("argocd", spec.ID)]["metadata"].(map[string]any)["annotations"].(map[string]any)[backupPolicyAnnotation] = tc.marker
		}
		if tc.operatorBackup {
			if err := NewWithAPI(api, config(false), "svc").SetBackup(t.Context(), spec.ProjectID, spec.ID, BackupSpec{RetentionDays: 7}); err != nil {
				t.Fatal(tc.name, err)
			}
		}
		meta := api.apps[key("argocd", spec.ID)]["metadata"].(map[string]any)
		meta["uid"], meta["resourceVersion"] = "u", "7"
		cfg := config(tc.now)
		cfg.ChartVersion = tc.provider
		err := NewWithAPI(api, cfg, "svc").SetInstances(t.Context(), spec.ID, 3, func(map[string]any) error { return nil })
		after := api.apps[key("argocd", spec.ID)]
		pin, n := digStr(after, "spec", "source", "targetRevision"), intAt(appValues(after), "instances")
		refused := !tc.moves && !chartAtLeast(tc.pin, haChart) // the kept chart takes no three instances on one machine
		if tc.moves && pin != tc.provider || !tc.moves && pin != tc.pin || refused != isConflict(err) || (err == nil) != (n == 3) {
			t.Errorf("%s: chart %s, %d instances (%v), want the chart to move: %t", tc.name, pin, n, err, tc.moves)
		}
	}
}

// A create carries the placement of the provider's chart, and a value the chart would refuse never leaves the provider.
func TestCreatePlacement(t *testing.T) {
	cfg := testConfig()
	cfg.ZoneKey, cfg.AntiAffinity, cfg.Machines = "kubernetes.io/hostname", AntiAffinityPreferred, 1
	spec := testSpec(EnginePostgreSQL, "17")
	spec.Replicas = 3
	cfg.ChartVersion = "0.6.1"
	if _, has := BuildValues(cfg, spec)["scheduling"].(map[string]any)["antiAffinity"]; has {
		t.Error("antiAffinity went to a chart that does not read it")
	}
	if err := spec.Validate(cfg); err == nil || !strings.Contains(err.Error(), "need 3 database machines") {
		t.Errorf("three instances on one machine, chart 0.6.1: %v", err)
	}
	cfg.ChartVersion = "0.6.2"
	if got := digStr(BuildValues(cfg, spec), "scheduling", "antiAffinity"); got != AntiAffinityPreferred {
		t.Errorf("antiAffinity = %q", got)
	}
	if err := spec.Validate(cfg); err != nil {
		t.Errorf("three instances on one machine, chart 0.6.2: %v", err)
	}
	if note := cfg.PlacementNote(); !strings.Contains(note, "stop together") {
		t.Errorf("note = %q", note)
	}
	cfg.AntiAffinity = "soft"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "antiAffinity") {
		t.Errorf("antiAffinity soft: %v", err)
	}
}

// Chart 0.7.0 restarts a MariaDB by its own update, before it changes the grant with which `app` writes on a read-only
// server. So several instances take it only once a sync with 0.6.2 to 0.6.4 has succeeded; the pin alone is not enough.
func TestReplicatedMariaDBTakesChart070AfterTheGrant(t *testing.T) {
	for _, tc := range []struct {
		name, engine string
		applied      []string
		pin, to      string
		instances    int
		held         bool
	}{
		{"straight from 0.5.3", EngineMariaDB, []string{"0.5.3"}, "0.5.3", "0.7.0", 3, true},
		{"to a later one", EngineMariaDB, []string{"0.5.3"}, "0.5.3", "0.7.1", 2, true},
		{"to a build of it", EngineMariaDB, []string{"0.6.1"}, "0.6.1", "0.7.0+build.2", 3, true},
		{"0.6.2 pinned, its sync has not succeeded", EngineMariaDB, []string{"0.5.3"}, "0.6.2", "0.7.0", 3, true},
		{"0.6.2 applied", EngineMariaDB, []string{"0.5.3", "0.6.2"}, "0.6.2", "0.7.0", 3, false},
		{"made on 0.6.4", EngineMariaDB, []string{"0.6.4"}, "0.6.4", "0.7.0", 3, false},
		{"the step before it", EngineMariaDB, []string{"0.5.3"}, "0.5.3", "0.6.4", 3, false},
		{"on 0.7.0, whose sync has not succeeded", EngineMariaDB, []string{"0.6.4"}, "0.7.0", "0.7.1", 3, false},
		{"one instance", EngineMariaDB, []string{"0.5.3"}, "0.5.3", "0.7.0", 1, false},
		{"another engine", EnginePostgreSQL, []string{"0.5.3"}, "0.5.3", "0.7.0", 3, false},
	} {
		api, spec := newFakeAPI(), testSpec(tc.engine, testConfig().Engines[tc.engine].Versions[0])
		s := NewWithAPI(api, testConfig(), "svc-dbaas")
		if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		app := api.apps[key("argocd", spec.ID)]
		appValues(app)["instances"] = tc.instances
		mariaDBReady(api, spec, tc.instances)
		app["status"] = syncedOn(appValues(app), tc.applied...)["status"]
		dig(app, "spec", "source").(map[string]any)["targetRevision"] = tc.pin
		err := s.SetChartVersion(t.Context(), spec.ID, tc.to)
		want := tc.to
		if tc.held {
			want = tc.pin
		}
		if (isConflict(err) && strings.Contains(err.Error(), "0.6.2, 0.6.3 or 0.6.4")) != tc.held || !tc.held && err != nil ||
			digStr(api.apps[key("argocd", spec.ID)], "spec", "source", "targetRevision") != want {
			t.Errorf("%s: %v, want held %t", tc.name, err, tc.held)
		}
	}
}

// mariaDBReady gives the database's MariaDB object that many ready instances. errno are the numbers of the error of its last
// replica, of the connection and of a statement.
func mariaDBReady(api *fakeAPI, spec DatabaseSpec, n int, errno ...int64) {
	replicas := map[string]any{spec.ID + "-1": map[string]any{"lastIOErrno": int64(0), "lastSQLErrno": int64(0)}}
	if len(errno) == 2 {
		replicas[spec.ID+"-2"] = map[string]any{"lastIOErrno": errno[0], "lastSQLErrno": errno[1]}
	}
	ns := NamespaceFor(spec.ProjectID)
	api.crs = map[string]map[string]map[string]any{"mariadbs": {
		key(ns, "pc-d-sibling"): {"metadata": map[string]any{"name": "pc-d-sibling", "namespace": ns}, "status": map[string]any{"replicas": 3}},
		key(ns, spec.ID):        {"metadata": map[string]any{"name": spec.ID, "namespace": ns}, "status": map[string]any{"replicas": n, "replication": map[string]any{"replicas": replicas}}}}}
}

// The two changes that bring a MariaDB the repair of a replica together with settings that restart it (the move to chart
// 0.7.0, backups turned on there) wait until every instance is ready and none has an error: right after one the replica still
// counts as ready, and nothing repairs it yet on an older chart. An earlier chart and one instance are not asked.
func TestMariaDBWithAnInstanceAwayIsNotRestarted(t *testing.T) {
	move := func(to string) func(s *Service, spec DatabaseSpec) error {
		return func(s *Service, spec DatabaseSpec) error { return s.SetChartVersion(t.Context(), spec.ID, to) }
	}
	backups := func(s *Service, spec DatabaseSpec) error {
		return s.SetBackup(t.Context(), spec.ProjectID, spec.ID, BackupSpec{Enabled: true, Schedule: "0 5 * * *"})
	}
	const away, broken = "instances of this MariaDB database are ready", "cannot follow the primary, and this change restarts"
	for _, tc := range []struct {
		name, chart      string
		off              bool // made without backups
		change           func(s *Service, spec DatabaseSpec) error
		instances, ready int
		errno            []int64
		held             string
	}{
		{"to 0.7.0, one away", "0.6.4", false, move("0.7.0"), 3, 2, nil, away},
		{"to 0.7.0, none ready", "0.6.4", false, move("0.7.0"), 3, 0, nil, away},
		{"to 0.7.0, all ready", "0.6.4", false, move("0.7.0"), 3, 3, nil, ""},
		{"to 0.7.0, one instance that is away", "0.6.4", false, move("0.7.0"), 1, 0, nil, ""},
		{"to a build of 0.7.0, one away", "0.6.4", false, move("0.7.0+build.2"), 3, 2, nil, away},
		{"to 0.6.4, one away", "0.6.2", false, move("0.6.4"), 3, 2, nil, ""},
		{"from 0.7.0, one away", "0.7.0", false, move("0.7.1"), 3, 2, nil, ""},
		{"to 0.7.0, a statement failed on one", "0.6.4", false, move("0.7.0"), 3, 3, []int64{0, 1062}, broken},
		{"to 0.7.0, one needs a log that is gone", "0.6.4", false, move("0.7.0"), 3, 3, []int64{1236, 0}, broken},
		{"to 0.7.0, one waits for the primary", "0.6.4", false, move("0.7.0"), 3, 3, []int64{2003, 0}, ""},
		{"to 0.6.4, a statement failed on one", "0.6.2", false, move("0.6.4"), 3, 3, []int64{0, 1062}, ""},
		{"backups on, one away", "0.7.0", true, backups, 3, 2, nil, away},
		{"backups on, one away, a build of 0.7.0", "0.7.0+build.2", true, backups, 3, 2, nil, away},
		{"backups on, all ready", "0.7.0", true, backups, 3, 3, nil, ""},
		{"backups on, a statement failed on one", "0.7.0", true, backups, 3, 3, []int64{0, 1062}, broken},
		{"backups on, one away, 0.6.4", "0.6.4", true, backups, 3, 2, nil, ""},
		{"another schedule, one away", "0.7.0", false, backups, 3, 2, nil, ""},
	} {
		for _, platform := range []bool{true, false} { // the platform's store and an operator's own
			svc, api, spec, values := mariaDB(t, tc.chart, func(cfg *Config) { cfg.Backup.PlatformManaged = platform })
			values()["instances"] = tc.instances
			if tc.off {
				delete(values(), "backup")
				if platform {
					delete(dig(api.apps[key("argocd", spec.ID)], "metadata", "annotations").(map[string]any), backupPolicyAnnotation)
				}
			}
			markApplied(api, spec.ID)
			mariaDBReady(api, spec, tc.ready, tc.errno...)
			before := asJSON(t, dig(api.apps[key("argocd", spec.ID)], "spec"))
			err := tc.change(svc, spec)
			// The Backups tab shows the sentence of a refusal that has a reason, and says "refresh" for one without.
			if held := isConflict(err) && refusalReason(err) == "mariadb_not_ready" && strings.Contains(err.Error(), tc.held); held != (tc.held != "") || !held && err != nil {
				t.Errorf("%s, platform store %t: %v, want %q", tc.name, platform, err, tc.held)
			}
			if changed := asJSON(t, dig(api.apps[key("argocd", spec.ID)], "spec")) != before; changed == (tc.held != "") {
				t.Errorf("%s, platform store %t: changed %t", tc.name, platform, changed)
			}
		}
	}
}

// A new version that has not reached the cluster holds the next chart of a database of several instances, and not that of a
// MariaDB: the chart is what repairs one whose sync failed.
func TestImageThatWaitsDoesNotHoldMariaDB(t *testing.T) {
	for engine, held := range map[string]bool{EngineMariaDB: false, EngineMySQL: true, EnginePostgreSQL: true} {
		api, spec := newFakeAPI(), testSpec(engine, testConfig().Engines[engine].Versions[0])
		s := NewWithAPI(api, testConfig(), "svc-dbaas")
		if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		app := api.apps[key("argocd", spec.ID)]
		appValues(app)["instances"] = 3
		app["status"] = syncedOn(appValues(app), "0.6.3")["status"]
		source := dig(app, "spec", "source").(map[string]any)
		source["targetRevision"] = "0.6.4"
		app["status"].(map[string]any)["operationState"] = map[string]any{"phase": "Failed", "syncResult": map[string]any{"source": plainJSON(source)}}
		if err := s.SetChartVersion(t.Context(), spec.ID, "0.6.5"); (refusalReason(err) == "version_waits") != held || !held && err != nil {
			t.Errorf("%s: %v, want held %t", engine, err, held)
		}
	}
}

// Between the error of a replica and the start of its repair nothing restarts a MariaDB or grows its volumes, whoever asks:
// the operator would end neither. Nor while another replica is being repaired, when the error of this one is too young for
// that repair. Everything else is taken then, and every change once the repair has begun, while another change is on its way, while nothing repairs the replica, and while a database is down for another reason: the change can be
// what repairs it.
func TestMariaDBRepairIsNotStoppedByARestart(t *testing.T) {
	ctx := t.Context()
	set := func(action string, mutate func(v map[string]any)) func(s *Service, spec DatabaseSpec) error {
		return func(s *Service, spec DatabaseSpec) error {
			return s.PatchDatabaseAction(ctx, spec.ID, action, func(v map[string]any) error { mutate(v); return nil })
		}
	}
	parameters := func(value string) func(s *Service, spec DatabaseSpec) error {
		return func(s *Service, spec DatabaseSpec) error {
			return s.SetParameters(ctx, spec.ID, EngineMariaDB, map[string]string{"max_connections": value})
		}
	}
	restarts := map[string]func(s *Service, spec DatabaseSpec) error{
		"RESTART":        set("RESTART", func(v map[string]any) { v["restartedAt"] = "2026-12-25T00:00:00Z" }),
		"RESIZE":         set("RESIZE", func(v map[string]any) { v["resources"] = map[string]any{"cpu": 7, "memoryGi": 9} }),
		"SET_PARAMETERS": parameters("300"),
		"RESIZE_STORAGE": func(s *Service, spec DatabaseSpec) error {
			return s.ResizeStorage(ctx, spec.ProjectID, spec.ID, 900)
		},
		"bump-chart": func(s *Service, spec DatabaseSpec) error { return s.SetChartVersion(ctx, spec.ID, "0.7.1") },
		"the autoscale tick": func(s *Service, spec DatabaseSpec) error {
			_, err := s.AutoscaleTick(ctx, spec.ProjectID, nil)
			return err
		},
	}
	others := map[string]func(s *Service, spec DatabaseSpec) error{
		"the parameters it has": parameters("200"),
		"SET_BACKUP": func(s *Service, spec DatabaseSpec) error {
			return s.SetBackup(ctx, spec.ProjectID, spec.ID, BackupSpec{Enabled: true, Schedule: "0 5 * * *", RetentionDays: 6})
		},
		"MANAGE_ACCESS": func(s *Service, spec DatabaseSpec) error {
			_, err := s.SetAccess(ctx, spec.ProjectID, spec.ID, EngineMariaDB, []DBDatabase{{Name: "shop"}}, nil, nil, nil)
			return err
		},
	}
	for _, tc := range []struct {
		name     string
		io, sql  int64
		recovery any // spec.replication.replica.recovery
		repaired string
		updated  string
		ready    int64
		held     bool
		minutes  int // how old the error is, 0: older than the five minutes
	}{
		{"a statement failed", 0, 1062, map[string]any{"enabled": true}, "", "True", 2, true, 1},
		{"it failed while the instance still counts as ready", 0, 1062, map[string]any{"enabled": true}, "True", "True", 3, true, 1},
		{"it is about to be repaired", 0, 1062, map[string]any{"enabled": true}, "", "True", 2, true, 0},
		{"the primary has the log no longer", 1236, 0, map[string]any{"enabled": true}, "", "", 2, true, 1},
		{"the repair has begun", 0, 1062, map[string]any{"enabled": true}, "False", "True", 2, false, 0},
		{"another replica is repaired, and the error of this one is young", 0, 1062, map[string]any{"enabled": true}, "False", "True", 1, true, 4},
		{"the same with an error that is not of a statement", 1593, 0, map[string]any{"enabled": true}, "False", "True", 1, true, 4},
		{"another replica is repaired, and this one needs no five minutes", 1236, 0, map[string]any{"enabled": true}, "False", "True", 1, false, 1},
		{"another replica is repaired, and this one only lost the primary", 2003, 0, map[string]any{"enabled": true}, "False", "True", 1, false, 1},
		{"another replica is repaired, and a change is on its way", 0, 1062, map[string]any{"enabled": true}, "False", "False", 1, false, 4},
		{"a replica that was just repaired", 0, 0, map[string]any{"enabled": true}, "False", "True", 2, false, 1},
		{"a change is on its way", 0, 1062, map[string]any{"enabled": true}, "", "False", 2, false, 1},
		{"nothing repairs it", 0, 1062, nil, "", "True", 2, false, 1},
		{"the repair is off", 0, 1062, map[string]any{"enabled": false}, "", "True", 2, false, 1},
		{"the primary does not answer", 2003, 0, map[string]any{"enabled": true}, "", "True", 0, false, 1},
		{"down after a bad parameter", 0, 0, map[string]any{"enabled": true}, "", "True", 2, false, 1},
		{"all well", 0, 0, map[string]any{"enabled": true}, "True", "True", 3, false, 0},
	} {
		for changes, held := range map[*map[string]func(s *Service, spec DatabaseSpec) error]bool{&restarts: tc.held, &others: false} {
			for name, change := range *changes {
				svc, api, spec, values := mariaDB(t, "0.7.0", nil)
				values()["instances"] = 3
				values()["mariadb"] = map[string]any{"parameters": map[string]any{"max_connections": "200"}}
				values()["autoscale"] = map[string]any{"enabled": true, "maxCpu": 7, "maxMemoryGi": 9}
				ns := NamespaceFor(spec.ProjectID)
				api.vpas[key(ns, AutoscaleVPAName(spec.ID))] = map[string]any{"status": map[string]any{"recommendation": map[string]any{
					"containerRecommendations": []any{map[string]any{"target": map[string]any{"cpu": "7", "memory": "9Gi"}}}}}}
				markApplied(api, spec.ID)
				mariaDBReady(api, spec, 3)
				since := time.Now().Add(-time.Duration(cmp.Or(tc.minutes, 6)) * time.Minute).UTC().Format(time.RFC3339) // as the operator writes it
				object := func(id string, io, sql int64) map[string]any {
					conditions := []any{map[string]any{"type": "Ready", "status": "False"}}
					for name, status := range map[string]string{"ReplicaRecovered": tc.repaired, "Updated": tc.updated} {
						if status != "" {
							conditions = append(conditions, map[string]any{"type": name, "status": status})
						}
					}
					return map[string]any{"metadata": map[string]any{"name": id, "namespace": ns},
						"spec": map[string]any{"replication": map[string]any{"enabled": true, "replica": map[string]any{"recovery": tc.recovery}}},
						"status": map[string]any{"replicas": tc.ready, "conditions": conditions, "replication": map[string]any{"replicas": map[string]any{
							id + "-1": map[string]any{"lastIOErrno": int64(0), "lastSQLErrno": int64(0)},
							id + "-2": map[string]any{"lastIOErrno": io, "lastSQLErrno": sql, "lastErrorTransitionTime": since}}}}}
				}
				// The broken one beside it is another database, and holds nothing.
				api.crs["mariadbs"] = map[string]map[string]any{key(ns, spec.ID): object(spec.ID, tc.io, tc.sql), key(ns, "pc-d-sibling"): object("pc-d-sibling", 0, 1062)}
				before := asJSON(t, dig(api.apps[key("argocd", spec.ID)], "spec"))
				err := change(svc, spec)
				if got := err != nil && strings.Contains(err.Error(), spec.ID+"-2 of this MariaDB database cannot follow"); got != held || !got && err != nil || got && name != "the autoscale tick" && !isConflict(err) {
					t.Errorf("%s, %s: %v, want held %t", tc.name, name, err, held)
				}
				if changed := asJSON(t, dig(api.apps[key("argocd", spec.ID)], "spec")) != before; changed == (held || name == "the parameters it has") {
					t.Errorf("%s, %s: changed %t", tc.name, name, changed)
				}
			}
		}
	}
}
