//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Spike V8: the operator sees how many rules and set entries the site's shared firewall file holds, with the line
// above which the provider page warns. Reading it needs admin:service:read, and it is a Proxmox provider's.
func TestAdminFirewallFileSize(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{
			"/api2/json/cluster/firewall/rules":     `[{"pos":0}]`,
			"/api2/json/cluster/firewall/groups":    `[{"group":"g1","comment":"st:p1:web"}]`,
			"/api2/json/cluster/firewall/groups/g1": `[{"pos":0},{"pos":1}]`,
			"/api2/json/cluster/firewall/ipset":     `[{"name":"s1"}]`,
			"/api2/json/cluster/firewall/ipset/s1":  `[{"cidr":"10.0.0.1"},{"cidr":"10.0.0.2"},{"cidr":"10.0.0.3"}]`,
		}[r.URL.Path]
		if body == "" || r.Method != http.MethodGet {
			t.Errorf("unexpected PVE call %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		_, _ = w.Write([]byte(`{"data":` + body + `}`))
	}))
	defer fake.Close()
	db := freshPG(t)
	es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, es, "", "", "")
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(pve.Config{APIURL: fake.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	})
	r := chi.NewRouter()
	h.Routes(r)
	for _, doc := range []pgdoc.M{
		{"_id": "pve", "name": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "proxmox"}},
		{"_id": "k8s", "name": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji", "region": "r1"}},
	} {
		mustInsert(t, db, "externalService", doc)
	}
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "support-sub", "role": "SUPPORT"}) // admin:service:read
	get := func(sub, service string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/admin/service/"+service+"/firewall-size", nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, body := get("nobody", "pve"); code != http.StatusForbidden {
		t.Fatalf("without admin:service:read: %d %s", code, body)
	}
	if code, body := get("support-sub", "k8s"); code != http.StatusBadRequest {
		t.Fatalf("a Kubernetes provider: %d %s, want 400", code, body)
	}
	code, body := get("support-sub", "pve")
	var env struct {
		Data struct{ Lines, WarnAbove int } `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil || env.Data.Lines != 1+2+3 || env.Data.WarnAbove != 5000 {
		t.Fatalf("the firewall file: %d %s, want 6 lines and the line at 5000", code, body)
	}
}
