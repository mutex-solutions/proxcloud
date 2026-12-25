package project

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// What a MariaDB database does not take is refused before anything is written, with the way that is there.
func TestDbaasMariaDBRefusals(t *testing.T) {
	remove := map[string]any{"databases": []any{}, "users": []any{}}
	for _, tc := range []struct {
		action string
		data   map[string]any
		text   string
	}{
		{"SCALE_REPLICAS", map[string]any{"replicas": float64(1)}, "copy the data into it with a dump"},
		{"UPGRADE", map[string]any{"version": "fixture"}, "stays on its version"},
		{"MANAGE_ACCESS", map[string]any{"databases": []any{}, "users": []any{}, "backupFirst": true}, "Make a dump first, or take a backup and wait until it is completed"},
	} {
		h, a, p, es, cr := readInvariantFixture(dbaas.EngineMariaDB, 3, false)
		markDatabaseApplied(a.app)
		if w := callReadInvariantAction(t, h, p, es, cr, tc.action, tc.data); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.text) || a.applies != 0 || a.secretWrites != 0 {
			t.Errorf("%s: %d %s, %d applies", tc.action, w.Code, w.Body, a.applies)
		}
	}
	// The engine that is there when the change is written decides, not the one read before it.
	h, a, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 3, false)
	a.beforeSecondRead = func(app map[string]any) { readInvariantValues(app)["engine"] = dbaas.EngineMariaDB }
	if w := callReadInvariantAction(t, h, p, es, cr, "SCALE_REPLICAS", map[string]any{"replicas": float64(1)}); w.Code != http.StatusBadRequest || a.applies != 0 {
		t.Errorf("scaled on a stale engine: %d %s", w.Code, w.Body)
	}
	// Without the safety backup the change goes through, and another engine takes the two together.
	h, a, p, es, cr = readInvariantFixture(dbaas.EngineMariaDB, 3, false)
	if w := callReadInvariantAction(t, h, p, es, cr, "MANAGE_ACCESS", remove); w.Code != http.StatusOK || a.applies != 1 {
		t.Errorf("MANAGE_ACCESS: %d %s", w.Code, w.Body)
	}
	h, a, p, es, cr = readInvariantFixture(dbaas.EnginePostgreSQL, 3, false)
	readInvariantValues(a.app)["backup"] = map[string]any{"enabled": true}
	if w := callReadInvariantAction(t, h, p, es, cr, "MANAGE_ACCESS", map[string]any{"databases": []any{}, "users": []any{}, "backupFirst": true}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"backupStarted":true`) {
		t.Errorf("PostgreSQL with a safety backup: %d %s", w.Code, w.Body)
	}
}

// The lists of MANAGE_ACCESS are the whole new state. With expected they replace only the state the caller had read, and
// what another request added since stays, whenever it came.
func TestDbaasAccessExpected(t *testing.T) {
	names := func(list ...string) []any {
		out := []any{}
		for _, name := range list {
			out = append(out, map[string]any{"name": name})
		}
		return out
	}
	alice := func(may ...any) []any { return []any{map[string]any{"name": "alice", "databases": may}} }
	for _, tc := range []struct {
		name           string
		databases      []any // in place when the request comes
		users          []any
		meanwhile      func(values map[string]any) // between the first read of the request and its write
		expected       any
		code, attempts int
	}{
		{"what was read", names("orders", "kept"), alice("orders", "kept"), nil, map[string]any{"databases": names("kept", "orders"), "users": alice("kept", "orders")}, 200, 1},
		{"a database more", names("orders", "kept", "new"), alice("orders", "kept"), nil, map[string]any{"databases": names("orders", "kept"), "users": alice("orders", "kept")}, 409, 0},
		{"a user more", names("orders", "kept"), alice("orders", "kept"), nil, map[string]any{"databases": names("orders", "kept")}, 409, 0},
		{"another grant", names("orders", "kept"), alice("orders"), nil, map[string]any{"databases": names("orders", "kept"), "users": alice("orders", "kept")}, 409, 0},
		{"a database more, right before the write", names("orders", "kept"), alice("orders", "kept"), func(values map[string]any) { values["databases"] = names("orders", "kept", "new") },
			map[string]any{"databases": names("orders", "kept"), "users": alice("orders", "kept")}, 409, 0},
		{"no list", names("orders", "kept"), nil, nil, "orders", 400, 0},
		{"no names", names("orders", "kept"), nil, nil, map[string]any{"databases": []any{"orders"}}, 400, 0},
	} {
		h, a, p, es, cr := readInvariantFixture(dbaas.EngineMariaDB, 1, false)
		values := readInvariantValues(a.app)
		values["databases"], values["users"] = tc.databases, tc.users
		if tc.meanwhile != nil {
			// The engine, the users and the values to change are read one after the other: the last one is the write's.
			a.beforeRead = func(n int, app map[string]any) {
				if n == 3 {
					tc.meanwhile(readInvariantValues(app))
				}
			}
		}
		w := callReadInvariantAction(t, h, p, es, cr, "MANAGE_ACCESS", map[string]any{"databases": names("kept"), "users": alice("kept"), "expected": tc.expected})
		if w.Code != tc.code || a.applies != tc.attempts {
			t.Errorf("%s: %d %s, %d applies", tc.name, w.Code, w.Body, a.applies)
		}
	}
	// Nothing at all is written: no password for the new user bob, and no safety backup of another engine.
	for _, engine := range []string{dbaas.EngineMariaDB, dbaas.EnginePostgreSQL} {
		h, a, p, es, cr := readInvariantFixture(engine, 1, false)
		values := readInvariantValues(a.app)
		values["databases"], values["backup"] = names("orders", "new"), map[string]any{"enabled": true}
		w := callReadInvariantAction(t, h, p, es, cr, "MANAGE_ACCESS", map[string]any{"databases": []any{}, "users": names("bob"),
			"expected": map[string]any{"databases": names("orders")}, "backupFirst": engine != dbaas.EngineMariaDB})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "nothing was removed or changed") || a.applies != 0 || a.secretWrites != 0 {
			t.Errorf("%s: %d %s, %d applies, %d secrets", engine, w.Code, w.Body, a.applies, a.secretWrites)
		}
	}
}

// Every retention a MariaDB database cannot have on the platform's store is refused with the limit it has there, also
// the ones that no engine takes.
func TestDbaasMariaDBRetention(t *testing.T) {
	h, a, p, es, cr := readInvariantFixture(dbaas.EngineMariaDB, 1, false)
	svc, _ := h.dbaasFor(es)
	cfg := svc.Config()
	cfg.Backup = dbaas.BackupConfig{PlatformManaged: true, Endpoint: "https://backup.invalid", Bucket: "cnpg-backups"}
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(a, cfg, "service"), nil
	}
	for _, days := range []any{float64(0), float64(31), "7"} {
		w := callReadInvariantAction(t, h, p, es, cr, "SET_BACKUP", map[string]any{"schedule": "0 2 * * *", "retentionDays": days})
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "from 1 to 7") || !strings.Contains(w.Body.String(), `"mariadb_backup"`) || a.applies != 0 {
			t.Errorf("%v days: %d %s", days, w.Code, w.Body)
		}
	}
}

// A change over a stale read answers 409 on a provider without a backup store too, whatever the action.
func TestDbaasStaleChangeIsAConflict(t *testing.T) {
	h, base, p, es, cr := readInvariantFixture(dbaas.EngineValkey, 1, false)
	svc, _ := h.dbaasFor(es)
	a := &retentionAPI{readInvariantAPI: base, beforeApply: func(app map[string]any) { app["metadata"].(map[string]any)["resourceVersion"] = "18" }}
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(a, svc.Config(), "service"), nil
	}
	w := callReadInvariantAction(t, h, p, es, cr, "RESIZE", map[string]any{"cpu": float64(4), "memoryGiB": float64(8)})
	if w.Code != http.StatusConflict || a.attempts != 1 || a.applies != 0 || strings.Contains(w.Body.String(), "private") {
		t.Errorf("a stale resize: %d %s, %d applies", w.Code, w.Body, a.applies)
	}
}

// An engine that is off sale stays in the service's catalog, marked, with every version an existing database can have.
func TestDbaasClosedEngine(t *testing.T) {
	h, a, p, _, _ := readInvariantFixture(dbaas.EngineMariaDB, 1, false)
	es := &externalservice.ExternalService{ID: "service", Config: map[string]any{"provider": "dbaas", "database": map[string]any{"mariadbStagingGi": float64(80),
		"engines": map[string]any{"mariadb": map[string]any{"versions": []any{"11.8"}, "default": "11.8", "replicas": []any{float64(1), float64(3)}, "closed": true}}}}}
	cfg := es.DbaasConfig()
	if !cfg.Engines[dbaas.EngineMariaDB].Closed || cfg.MariaDBStagingGi != 80 {
		t.Fatalf("not read off the provider: %+v, %d", cfg.Engines, cfg.MariaDBStagingGi)
	}
	entry := externalServiceDto(es)["databaseEngines"].(map[string]any)["mariadb"].(map[string]any)
	if entry["closed"] != true || strings.Join(entry["retiredVersions"].([]string), " ") != "10.6 10.11 11.4" || strings.Join(entry["versions"].([]string), " ") != "11.8" {
		t.Errorf("databaseEngines.mariadb = %v", entry)
	}
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(a, cfg, "service"), nil
	}
	w := httptest.NewRecorder()
	h.dbaasCreate(w, httptest.NewRequest(http.MethodPost, "/fixture", nil), nil, p, es, providers.CreateRequest{Type: cloud.TypeDatabaseCluster, Data: map[string]any{
		"name": "fixture", "engine": "mariadb", "version": "11.8", "replicas": float64(1), "cpu": float64(2), "memoryGiB": float64(4), "storageGiB": float64(20)}})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not offered for new databases") || a.applies != 0 || a.secretWrites != 0 {
		t.Errorf("a new database: %d %s", w.Code, w.Body)
	}
}
