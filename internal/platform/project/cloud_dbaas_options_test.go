package project

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const optionImage = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@sha256:0"

type optionAPI struct {
	*readInvariantAPI
	pods, clusters, backups []map[string]any
	stale                   bool
}

func (a *optionAPI) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return a.pods, nil
}

func (a *optionAPI) ListCRs(_ context.Context, _, _, plural, _, _ string) ([]map[string]any, error) {
	return map[string][]map[string]any{"clusters": a.clusters, "backups": a.backups}[plural], nil
}

func (a *optionAPI) GetSecretData(context.Context, string, string) (map[string][]byte, error) {
	return nil, fmt.Errorf("the database is away")
}

func (a *optionAPI) MergePatchCR(ctx context.Context, group, version, plural, ns, name string, patch map[string]any) (map[string]any, error) {
	if a.stale {
		return nil, &kamajik8s.APIError{Status: 409, Message: "the object has been modified"}
	}
	return a.readInvariantAPI.MergePatchCR(ctx, group, version, plural, ns, name, patch)
}

func optionFixture() (*Handler, *optionAPI, *Project, *externalservice.ExternalService, *cloud.CloudResource) {
	h, read, p, es, cr := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
	values := readInvariantValues(read.app)
	values["engineVersion"], values["backup"] = "18", map[string]any{"enabled": true}
	values["postgresql"] = map[string]any{"osBase": "trixie", "parameters": map[string]any{"work_mem": "8MB"}}
	read.app["spec"].(map[string]any)["source"].(map[string]any)["targetRevision"] = "0.8.0"
	markDatabaseApplied(read.app)
	api := &optionAPI{readInvariantAPI: read,
		pods: []map[string]any{{
			"metadata": map[string]any{"name": cr.ExternalID + "-1", "labels": map[string]any{"cnpg.io/cluster": cr.ExternalID, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": "primary"}},
			"spec":     map[string]any{"containers": []any{map[string]any{"name": "postgres", "image": optionImage}}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
				"containerStatuses": []any{map[string]any{"name": "postgres", "imageID": "sha256:1", "state": map[string]any{"running": map[string]any{}}}}},
		}},
		clusters: []map[string]any{{"metadata": map[string]any{"name": cr.ExternalID}, "status": map[string]any{"phase": "Cluster in healthy state", "readyInstances": 1.0}}},
		backups: []map[string]any{{"metadata": map[string]any{"name": cr.ExternalID + "-b1", "creationTimestamp": "2026-12-30T00:00:00Z"},
			"spec": map[string]any{"cluster": map[string]any{"name": cr.ExternalID}}, "status": map[string]any{"phase": "completed"}}},
	}
	was, _ := h.dbaasFor(es)
	cfg := was.Config()
	cfg.PostgresRuntime = map[string]dbaas.PostgresRuntimeOption{"pgaudit": {SQLVersion: "18.1"}}
	svc := dbaas.NewWithAPI(api, cfg, "service")
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) { return svc, nil }
	return h, api, p, es, cr
}

func TestDatabaseOptionsChangeOnce(t *testing.T) {
	h, api, p, es, cr := optionFixture()
	want := copyReadInvariantApp(api.app)["spec"].(map[string]any)
	data := map[string]any{"options": map[string]any{"queryStatistics": true, "pgaudit": true}, "confirm": true}
	for _, result := range []string{`"result":"UPDATING"`, `"result":"UNCHANGED"`} {
		w := callReadInvariantAction(t, h, p, es, cr, "SET_POSTGRESQL_OPTIONS", data)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), result) || api.applies != 1 {
			t.Fatalf("want %s: %d %s, %d writes", result, w.Code, w.Body, api.applies)
		}
	}
	pg := readInvariantValues(map[string]any{"spec": want})["postgresql"].(map[string]any)
	pg["queryStatistics"], pg["pgaudit"] = true, true
	if !reflect.DeepEqual(api.app["spec"], any(want)) {
		t.Errorf("the change touched another setting: %v", api.app["spec"])
	}
}

func TestDatabaseOptionsRefusedWithoutAWrite(t *testing.T) {
	both := map[string]any{"options": map[string]any{"queryStatistics": true, "pgaudit": true}, "confirm": true}
	for name, tc := range map[string]struct {
		code   int
		action string
		data   map[string]any
		change func(api *optionAPI)
	}{
		"not confirmed":  {code: 400, data: map[string]any{"options": both["options"]}},
		"unknown option": {code: 400, data: map[string]any{"options": map[string]any{"postgis_raster": true}, "confirm": true}},
		"an image":       {code: 400, data: map[string]any{"options": both["options"], "image": "registry.example/other", "confirm": true}},
		"not offered":    {code: 409, data: map[string]any{"options": map[string]any{"postgis": true}, "confirm": true}},
		"stale":          {code: 409, change: func(api *optionAPI) { api.stale = true }},
		"busy":           {code: 409, change: func(api *optionAPI) { readInvariantValues(api.app)["restartedAt"] = "now" }},
		"no backup":      {code: 409, change: func(api *optionAPI) { api.backups = nil }},
		"no ready pod":   {code: 409, change: func(api *optionAPI) { api.pods = nil }},
		"an old chart": {code: 409, change: func(api *optionAPI) {
			api.app["spec"].(map[string]any)["source"].(map[string]any)["targetRevision"] = "0.7.4"
			markDatabaseApplied(api.app)
		}},
		"other engine":    {code: 400, change: func(api *optionAPI) { readInvariantValues(api.app)["engine"] = dbaas.EngineFerretDB }},
		"parameter route": {code: 400, action: "SET_PARAMETERS", data: map[string]any{"parameters": map[string]any{"pgaudit.log": "all"}}},
		"unsafe removal": {code: 409, data: map[string]any{"options": map[string]any{"postgis": false}, "confirm": true}, change: func(api *optionAPI) {
			readInvariantValues(api.app)["postgresql"].(map[string]any)["extensions"] = map[string]any{"postgis": map[string]any{"sqlVersion": "3.7.1", "image": "registry.example/postgis@sha256:" + strings.Repeat("a", 64)}}
			markDatabaseApplied(api.app)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, api, p, es, cr := optionFixture()
			if tc.change != nil {
				tc.change(api)
			}
			action, data := tc.action, tc.data
			if action == "" {
				action = "SET_POSTGRESQL_OPTIONS"
			}
			if data == nil {
				data = both
			}
			if w := callReadInvariantAction(t, h, p, es, cr, action, data); w.Code != tc.code || api.applies != 0 {
				t.Errorf("%d %s, %d writes, want %d", w.Code, w.Body, api.applies, tc.code)
			}
		})
	}
}
