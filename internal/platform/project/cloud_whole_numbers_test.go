package project

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestWholeField(t *testing.T) {
	for _, c := range []struct {
		in   any
		want int
		ok   bool
	}{
		{nil, 0, true}, {float64(10), 10, true}, {10.0, 10, true}, {float64(-1), -1, true}, {7, 7, true},
		{1.5, 0, false}, {0.5, 0, false}, {"2", 0, false}, {true, 0, false}, {1e300, 0, false}, {math.NaN(), 0, false}, {math.Inf(1), 0, false},
	} {
		n, herr := wholeField(c.in, "x")
		if n != c.want || (herr == nil) != c.ok || herr != nil && (herr.Status != http.StatusBadRequest || herr.Msg != "x must be a whole number") {
			t.Errorf("%v: %d %v", c.in, n, herr)
		}
	}
}

// Every request that takes a whole number answers 400 with the field's name to any other value, before it asks a
// backend anything.
func TestRequestsRefuseANumberThatIsNotWhole(t *testing.T) {
	h := &Handler{}
	proj := &Project{ID: "p1"}
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "sandbox"}}
	cr := &cloud.CloudResource{ExternalID: "x"}
	post := func() *http.Request { return httptest.NewRequest(http.MethodPost, "/", nil) }
	sh := &Handler{sandboxFor: func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(execCluster{}, sandbox.Config{}, "svc"), nil
	}}
	db, _, dbProj, dbES, dbCR := readInvariantFixture(dbaas.EnginePostgreSQL, 3, false)

	for _, c := range []struct {
		name, field string
		call        func(w http.ResponseWriter, v any)
	}{
		{"volume create", "sizeGiB", func(w http.ResponseWriter, v any) {
			h.pveCreateVolume(w, post(), nil, proj, es, map[string]any{"sizeGiB": v})
		}},
		{"volume create, size", "size", func(w http.ResponseWriter, v any) {
			h.pveCreateVolume(w, post(), nil, proj, es, map[string]any{"size": v})
		}},
		{"share create", "sizeGb", func(w http.ResponseWriter, v any) {
			h.shareCreate(w, post(), nil, proj, es, providers.CreateRequest{Type: cloud.TypeShare, Data: map[string]any{"sizeGb": v}})
		}},
		{"share extend", "sizeGb", func(w http.ResponseWriter, v any) {
			h.shareAction(w, post(), proj, es, cr, "EXTEND", map[string]any{"sizeGb": v})
		}},
		{"zone record", "ttl", func(w http.ResponseWriter, v any) {
			h.zoneAction(w, post(), nil, proj, cr, "SET_RECORD", map[string]any{"ttl": v})
		}},
		{"sandbox timeout", "timeoutSeconds", func(w http.ResponseWriter, v any) {
			h.sandboxAction(w, post(), proj, es, cr, "SET_TIMEOUT", map[string]any{"timeoutSeconds": v})
		}},
		{"sandbox exec", "timeoutSeconds", func(w http.ResponseWriter, v any) {
			sh.sandboxExec(w, post(), proj, es, cr, map[string]any{"cmd": "true", "timeoutSeconds": v})
		}},
		{"sandbox logs", "tailLines", func(w http.ResponseWriter, v any) {
			sh.sandboxLogs(w, post(), proj, es, cr, map[string]any{"tailLines": v})
		}},
		{"database logs", "lines", func(w http.ResponseWriter, v any) {
			db.dbaasAction(w, post(), dbProj, dbES, dbCR, "GET_LOGS", map[string]any{"lines": v})
		}},
		{"bucket quota bytes", "maxSizeBytes", func(w http.ResponseWriter, v any) {
			h.bucketSettingsAction(w, post(), proj, "svc", "b", "SET_QUOTA", map[string]any{"maxSizeBytes": v})
		}},
		{"bucket quota objects", "maxObjects", func(w http.ResponseWriter, v any) {
			h.bucketSettingsAction(w, post(), proj, "svc", "b", "SET_QUOTA", map[string]any{"maxObjects": v})
		}},
	} {
		for _, v := range []any{1.5, "2", 1e300} {
			w := httptest.NewRecorder()
			c.call(w, v)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), c.field+" must be a whole number") {
				t.Errorf("%s %v: %d %s", c.name, v, w.Code, w.Body)
			}
		}
	}

	for _, key := range []string{"deleteAfterDays", "rolloverGiB", "rolloverDays"} {
		_, err := dbaasIndexPoliciesFromData(map[string]any{"policies": []any{map[string]any{"name": "p", key: 1.5}}})
		if err == nil || !strings.Contains(err.Error(), "policies."+key+" must be a whole number") {
			t.Errorf("%s: %v", key, err)
		}
	}
}
