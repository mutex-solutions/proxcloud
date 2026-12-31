package project

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
)

func TestDatabaseExtensionActions(t *testing.T) {
	for engine := range dbaas.Capabilities {
		h, a, p, es, cr := readInvariantFixture(engine, 1, false)
		for _, action := range []string{"LIST_EXTENSIONS", "ENABLE_EXTENSION", "DISABLE_EXTENSION", "GET_QUERY_STATISTICS"} {
			data := map[string]any{"database": "app"}
			if action == "ENABLE_EXTENSION" || action == "DISABLE_EXTENSION" {
				data["name"] = "vector"
			}
			code, text := http.StatusBadRequest, "does not support "+action
			if engine == dbaas.EnginePostgreSQL {
				code, text = http.StatusConflict, "until the database is ready"
			}
			w := callReadInvariantAction(t, h, p, es, cr, action, data)
			if w.Code != code || !strings.Contains(w.Body.String(), text) || a.applies != 0 {
				t.Errorf("%s: %s: %d %s", engine, action, w.Code, w.Body)
			}
		}
	}
}

func TestDatabaseExtensionsRejectInvalidData(t *testing.T) {
	h, a, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
	for _, tc := range []struct {
		action string
		data   map[string]any
	}{
		{"LIST_EXTENSIONS", map[string]any{"database": true}},
		{"ENABLE_EXTENSION", map[string]any{"name": "vector"}},
		{"ENABLE_EXTENSION", map[string]any{"database": "app", "name": "earthdistance", "dependencies": true}},
		{"ENABLE_EXTENSION", map[string]any{"database": "app", "name": "earthdistance", "dependencies": []any{"cube", "cube"}}},
		{"DISABLE_EXTENSION", map[string]any{"database": "app"}},
		{"DISABLE_EXTENSION", map[string]any{"database": "app", "name": "vector", "cascade": true}},
		{"GET_QUERY_STATISTICS", map[string]any{}},
		{"GET_QUERY_STATISTICS", map[string]any{"database": "app", "limit": 1000}},
		{"GET_QUERY_STATISTICS", map[string]any{"database": "bad\x00database"}},
	} {
		w := callReadInvariantAction(t, h, p, es, cr, tc.action, tc.data)
		if w.Code != http.StatusBadRequest || a.applies != 0 {
			t.Errorf("%s %v: %d %s", tc.action, tc.data, w.Code, w.Body)
		}
	}
	markDatabaseApplied(a.app)
	p.ID = "different"
	for _, action := range []string{"LIST_EXTENSIONS", "GET_QUERY_STATISTICS"} {
		if w := callReadInvariantAction(t, h, p, es, cr, action, map[string]any{"database": "app"}); w.Code != http.StatusNotFound {
			t.Fatalf("%s, other project: %d %s", action, w.Code, w.Body)
		}
	}
}

// The fixture has no server, and no Secret to sign in with.
func (a *readInvariantAPI) GetSecretData(context.Context, string, string) (map[string][]byte, error) {
	return nil, nil
}

func TestUnmanagedDatabaseUserActions(t *testing.T) {
	for engine := range dbaas.Capabilities {
		h, a, p, es, cr := readInvariantFixture(engine, 1, false)
		for action, data := range map[string]map[string]any{"LIST_UNMANAGED_USERS": {}, "REMOVE_UNMANAGED_USER": {"username": "old"}} {
			code, text := http.StatusBadRequest, "does not support "+action
			if engine == dbaas.EnginePostgreSQL {
				code, text = http.StatusServiceUnavailable, "could not reach the database"
			}
			if w := callReadInvariantAction(t, h, p, es, cr, action, data); w.Code != code || !strings.Contains(w.Body.String(), text) || a.applies != 0 {
				t.Errorf("%s: %s: %d %s", engine, action, w.Code, w.Body)
			}
		}
	}
	h, _, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
	for _, data := range []map[string]any{{}, {"username": 1}, {"username": ""}} {
		if w := callReadInvariantAction(t, h, p, es, cr, "REMOVE_UNMANAGED_USER", data); w.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", data, w.Code, w.Body)
		}
	}
	p.ID = "different"
	if w := callReadInvariantAction(t, h, p, es, cr, "LIST_UNMANAGED_USERS", nil); w.Code != http.StatusNotFound {
		t.Errorf("other project: %d %s", w.Code, w.Body)
	}
}
