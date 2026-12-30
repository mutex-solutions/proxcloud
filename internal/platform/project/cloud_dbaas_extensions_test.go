package project

import (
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
